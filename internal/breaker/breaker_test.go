// Copyright 2026 The Lightsout Authors
// SPDX-License-Identifier: Apache-2.0

package breaker

import (
	"context"
	"errors"
	"log/slog"
	"math"
	"slices"
	"strconv"
	"strings"
	"sync"
	"testing"

	"github.com/google/go-cmp/cmp"

	"github.com/elliott-davis/lightsout/internal/audit"
	"github.com/elliott-davis/lightsout/internal/cost"
	"github.com/elliott-davis/lightsout/internal/gate"
	"github.com/elliott-davis/lightsout/internal/intake"
	"github.com/elliott-davis/lightsout/internal/runrecord"
	"github.com/elliott-davis/lightsout/internal/store"
)

func usage(tokens int64) runrecord.Totals {
	return runrecord.Totals{All: runrecord.Usage{Tokens: tokens}}
}

// failN observes n distinct failures of ci on headA.
func (r *rig) failN(n int) {
	r.t.Helper()
	for i := 1; i <= n; i++ {
		r.mustObserve(decide(headA, fail("ci", i)))
	}
}

func TestNew_RefusesMissingDeps(t *testing.T) { // COST-4
	t.Parallel()
	r := newRig(t, testTimers)
	good := r.b.d
	for name, mut := range map[string]func(d *Deps){
		"store":   func(d *Deps) { d.Store = nil },
		"install": func(d *Deps) { d.Install = nil },
		"plans":   func(d *Deps) { d.Plans = nil },
		"spend":   func(d *Deps) { d.Spend = nil },
		"halt":    func(d *Deps) { d.Halt = nil },
		"pager":   func(d *Deps) { d.Pager = nil },
		"stopper": func(d *Deps) { d.Stopper = nil },
		"clock":   func(d *Deps) { d.Clock = nil },
		"logger":  func(d *Deps) { d.Logger = nil },
		"id":      func(d *Deps) { d.Identity = "" },
		"version": func(d *Deps) { d.BuildVersion = "" },
	} {
		d := good
		mut(&d)
		if _, err := New(d); err == nil {
			t.Errorf("New accepted a nil or empty %s", name)
		}
	}
}

func TestBreaker_SameGateTripEndToEnd(t *testing.T) { // COST-4
	t.Parallel()
	r := newRig(t, testTimers) // N = 4
	r.failN(3)
	if r.status().Tripped() {
		t.Fatal("tripped before N failures")
	}
	st := r.mustObserve(decide(headA, fail("ci", 4)))
	if !st.Tripped() || st.Trip.Reasons[0] != ReasonSameGate || st.Trip.Count != 4 || st.Trip.Limit != 4 {
		t.Fatalf("status = %+v, want a same-gate trip at 4", st)
	}
	if !st.Stopped || !st.Escalated {
		t.Errorf("Stopped = %v, Escalated = %v, want both", st.Stopped, st.Escalated)
	}
	id := rowID(testRepo, testNode)
	stops, delivered := r.stopper.snapshot()
	wantStop := []StopRequest{{Key: "breaker-stop:" + id + tripSuffix, Subject: audit.Subject{Kind: audit.SubjectChange, Repo: string(testRepo), ID: testNode}, Reason: ReasonSameGate}}
	if diff := cmp.Diff(wantStop, stops); diff != "" || delivered != 1 {
		t.Errorf("stop calls (-want +got):\n%s\ndelivered %d", diff, delivered)
	}
	pages, delivered := r.pager.snapshot()
	wantPage := []Page{{Key: "breaker-page:" + id + tripSuffix, Repo: testRepo, Change: testNode, Feature: testFeature, PR: testNumber, Reason: ReasonSameGate}}
	if diff := cmp.Diff(wantPage, pages); diff != "" || delivered != 1 {
		t.Errorf("page calls (-want +got):\n%s\ndelivered %d", diff, delivered)
	}
	es := r.auditsOf("breaker-tripped")
	if len(es) != 1 {
		t.Fatalf("breaker-tripped records = %d, want 1", len(es))
	}
	e := es[0]
	got := struct {
		Actor    audit.Actor
		Template string
		Subject  audit.Subject
		Action   audit.Action
		Outcome  string
		Attrs    map[string]string
	}{e.Actor, e.TemplateVersion, e.Subject, e.Action, e.Outcome, e.Attrs}
	want := got
	want.Actor = audit.Actor{Kind: audit.ActorFactory, ID: "lightsout-breaker"}
	want.Template = "test-1"
	want.Subject = audit.Subject{Kind: audit.SubjectChange, Repo: string(testRepo), ID: testNode}
	want.Action = audit.ActionStateTransition
	want.Outcome = "ok"
	want.Attrs = map[string]string{
		"reason": "same-gate-failures", "reasons": "same-gate-failures", "limit": "4", "count": "4", "head": headA,
		"iterations": "1", "no_progress": "1", "feature": testFeature, "pr": "7",
		"gate_producer": "github-app:1", "gate_workflow": "123/.github/workflows/ci.yml", "gate_check": "ci", "flakes": "0",
		"run_id": "run1", "run_attempt": "4", "job_id": "job4",
		"est_tokens": "1000", "est_gpu_seconds": "100", "est_ci_minutes": "10",
		"spent_tokens": "0", "spent_gpu_seconds": "0", "spent_ci_seconds": "0",
	}
	if diff := cmp.Diff(want, got); diff != "" {
		t.Errorf("breaker-tripped record (-want +got):\n%s", diff)
	}
	if n := len(r.auditsOf("breaker-stopped")); n != 1 {
		t.Errorf("breaker-stopped records = %d, want 1", n)
	}
	if n := len(r.auditsOf("breaker-escalated")); n != 1 {
		t.Errorf("breaker-escalated records = %d, want 1", n)
	}
}

func TestBreaker_SameHeadRerunFailureCounts_ReplayDoesNot(t *testing.T) { // COST-4
	t.Parallel()
	r := newRig(t, timers{same: 2})
	ctx := t.Context()
	first := decide(headA, failed("ci", "run1", "1", "job1"))
	r.mustObserve(first)
	r.mustObserve(first) // an identical redelivery
	if err := r.b.Allow(ctx, r.change); err != nil {
		t.Fatalf("Allow after one failure and its replay = %v, want nil", err)
	}
	if g := r.status().Gates; len(g) != 1 || g[0].Streak != 1 {
		t.Fatalf("gates = %+v, want one gate with a streak of 1", g)
	}
	r.mustObserve(decide(headA, failed("ci", "run1", "2", "job2"))) // a rerun of the same run and gate on the same head
	err := r.b.Allow(ctx, r.change)
	var te *TrippedError
	if !errors.As(err, &te) || !errors.Is(err, ErrTripped) {
		t.Fatalf("Allow = %v, want a *TrippedError wrapping ErrTripped", err)
	}
	if te.Status.Trip.Reasons[0] != ReasonSameGate {
		t.Errorf("reason = %v", te.Status.Trip.Reasons)
	}
	if err := r.b.Settle(ctx, r.change); err != nil {
		t.Fatal(err)
	}
	if n := len(r.auditsOf("breaker-tripped")); n != 1 {
		t.Errorf("breaker-tripped records = %d, want 1", n)
	}
	if stops, _ := r.stopper.snapshot(); len(stops) != 1 {
		t.Errorf("StopChange calls = %d, want 1", len(stops))
	}
	if pages, _ := r.pager.snapshot(); len(pages) != 1 {
		t.Errorf("Page calls = %d, want 1", len(pages))
	}
}

func TestBreaker_NoProgressTrips(t *testing.T) { // COST-7
	t.Parallel()
	r := newRig(t, testTimers) // K = 3
	for i, h := range []string{headA, headB} {
		st := r.mustObserve(decide(h, fail("ci", i)))
		if st.Tripped() {
			t.Fatalf("tripped after %d iterations", i+1)
		}
	}
	st := r.mustObserve(decide(headC, fail("ci", 9)))
	if !st.Tripped() || st.Trip.Reasons[0] != ReasonNoProgress || st.Trip.Count != 3 || st.Trip.Limit != 3 {
		t.Fatalf("status = %+v, want a no-progress trip at 3", st)
	}
	es := r.auditsOf("breaker-tripped")
	if len(es) != 1 || es[0].Attrs["reason"] != "no-progress" || es[0].Attrs["no_progress"] != "3" || es[0].Attrs["iterations"] != "3" {
		t.Errorf("tripped records = %+v", es)
	}
	if _, ok := es[0].Attrs["gate_check"]; ok {
		t.Error("a no-progress trip names a gate")
	}
}

func TestBreaker_SpendTripThroughObserve(t *testing.T) { // COST-7
	t.Parallel()
	r := newRig(t, testTimers) // F = 3, estimate 1000 tokens
	r.spend.set(usage(3000), nil)
	if st := r.mustObserve(decide(headA, passing("ci"))); st.Tripped() {
		t.Fatal("tripped at exactly F times the estimate")
	}
	r.spend.set(usage(3001), nil)
	st := r.mustObserve(decide(headA, passing("ci")))
	if !st.Tripped() || st.Trip.Reasons[0] != ReasonSpend || st.Trip.Factor != 3 || st.Trip.PlanRevision != "plan-rev-1" ||
		!cmp.Equal(st.Trip.Over, []cost.Dimension{cost.DimTokens}) {
		t.Fatalf("status = %+v", st.Trip)
	}
	es := r.auditsOf("breaker-tripped")
	if len(es) != 1 {
		t.Fatalf("tripped records = %d, want 1", len(es))
	}
	a := es[0].Attrs
	if a["reason"] != "spend-over-estimate" || a["over"] != "tokens" || a["factor"] != "3" || a["plan_revision"] != "plan-rev-1" ||
		a["est_tokens"] != "1000" || a["spent_tokens"] != "3001" {
		t.Errorf("attrs = %v", a)
	}
}

func TestBreaker_SpendCountsFailedAttempts(t *testing.T) { // COST-7
	t.Parallel()
	r := newRig(t, testTimers)
	// Every token was spent by failed attempts, and they still count.
	r.spend.set(runrecord.Totals{All: runrecord.Usage{Tokens: 5000}, Failed: runrecord.Usage{Tokens: 5000}}, nil)
	if err := r.b.Allow(t.Context(), r.change); !errors.Is(err, ErrTripped) {
		t.Fatalf("Allow = %v, want ErrTripped", err)
	}
}

func TestBreaker_SupersededUnsettledHeadCounted(t *testing.T) { // COST-7
	t.Parallel()
	r := newRig(t, timers{same: 100, noProgress: 5, factor: 3}) // K = 5
	heads := []string{headA, headB, headC, headD, headE}
	for i, h := range heads {
		st := r.mustObserve(decide(h, pending("ci")))
		if st.Tripped() || st.NoProgress != i {
			t.Fatalf("head %d: status = %+v, want NoProgress %d and no trip: a head counts once it is superseded", i+1, st, i)
		}
	}
	// The observation that supersedes the fifth head is the fifth superseded head.
	st := r.mustObserve(decide(headA, pending("ci")))
	if !st.Tripped() || st.Trip.Reasons[0] != ReasonNoProgress || st.Trip.Count != 5 || st.NoProgress != 5 {
		t.Fatalf("status = %+v, want a no-progress trip at 5", st)
	}
	var te *TrippedError
	if err := r.b.Allow(t.Context(), r.change); !errors.As(err, &te) {
		t.Errorf("Allow = %v, want *TrippedError", err)
	}
}

func TestBreaker_SupersededHeadWithProgressAddsNothing(t *testing.T) { // COST-7
	t.Parallel()
	r := newRig(t, timers{same: 100, noProgress: 5, factor: 3})
	r.mustObserve(decide(headA, passing("ci"), pending("unit"))) // ci passes for the first time
	st := r.mustObserve(decide(headB, pending("ci")))
	if st.NoProgress != 0 {
		t.Errorf("NoProgress = %d, want 0 for a superseded head that made progress", st.NoProgress)
	}
}

func TestBreaker_CheckTripsOnSpend(t *testing.T) { // COST-7
	t.Parallel()
	r := newRig(t, testTimers)
	if err := r.b.Allow(t.Context(), r.change); err != nil {
		t.Fatalf("Allow with no spend = %v", err)
	}
	if r.rowCount() != 0 {
		t.Error("a check that tripped nothing created a row")
	}
	r.spend.set(usage(3001), nil)
	err := r.b.Allow(t.Context(), r.change)
	var te *TrippedError
	if !errors.As(err, &te) || !errors.Is(err, ErrTripped) {
		t.Fatalf("Allow = %v, want *TrippedError", err)
	}
	if !te.Status.Stopped || !te.Status.Escalated {
		t.Errorf("status = %+v, want stopped and escalated", te.Status)
	}
	if n := len(r.auditsOf("breaker-tripped")); n != 1 {
		t.Errorf("tripped records = %d, want 1", n)
	}
	// Allow again: still tripped, nothing more is written or sent.
	if err := r.b.Allow(t.Context(), r.change); !errors.Is(err, ErrTripped) {
		t.Fatalf("second Allow = %v", err)
	}
	if n := len(r.audits()); n != 3 {
		t.Errorf("audit records = %d, want tripped, stopped and escalated", n)
	}
}

func TestBreaker_AllowFailsClosedOnReadError(t *testing.T) { // COST-7
	t.Parallel()
	boom := errors.New("boom")
	for name, breakIt := range map[string]func(r *rig){
		"plan":    func(r *rig) { r.plans.set(intake.PlanView{}, boom) },
		"spend":   func(r *rig) { r.spend.set(runrecord.Totals{}, boom) },
		"install": func(r *rig) { r.inst.set(nil, boom) },
	} {
		t.Run(name, func(t *testing.T) {
			t.Parallel()
			r := newRig(t, testTimers)
			breakIt(r)
			err := r.b.Allow(t.Context(), r.change)
			if err == nil || errors.Is(err, ErrTripped) || !errors.Is(err, boom) {
				t.Fatalf("Allow = %v, want the read error", err)
			}
			if r.rowCount() != 0 {
				t.Error("a failed read wrote a row")
			}
		})
	}
}

func TestBreaker_NoPlanSkipsSpend(t *testing.T) { // COST-7
	t.Parallel()
	noPlan := goodPlan()
	noPlan.Plan = nil
	notStanding := goodPlan()
	notStanding.Standing = false
	for name, set := range map[string]func(p *fakePlans){
		"stale draft":  func(p *fakePlans) { p.set(intake.PlanView{}, intake.ErrStaleDraft) },
		"nil plan":     func(p *fakePlans) { p.set(noPlan, nil) },
		"not standing": func(p *fakePlans) { p.set(notStanding, nil) },
	} {
		t.Run(name, func(t *testing.T) {
			t.Parallel()
			r := newRig(t, testTimers)
			set(r.plans)
			r.spend.set(usage(1_000_000), nil)
			if err := r.b.Allow(t.Context(), r.change); err != nil {
				t.Fatalf("Allow = %v, want nil with no plan to compare to", err)
			}
			if r.spend.count() != 0 {
				t.Error("the spend was read without a plan")
			}
			// Gate counting still works.
			r.failN(4)
			if !r.status().Tripped() {
				t.Error("COST-4 did not trip without a plan")
			}
		})
	}
}

func TestBreaker_UnboundChangeIsErrNotBound(t *testing.T) { // COST-7
	t.Parallel()
	r := newRig(t, timers{same: 2})
	v := goodPlan()
	v.Bindings = []intake.Binding{{PR: "pr-2", Change: "PR_other", Number: testNumber + 1}} // none names this change
	r.plans.set(v, nil)
	if _, err := r.observe(decide(headA, fail("ci", 1))); !errors.Is(err, ErrNotBound) {
		t.Errorf("Observe = %v, want ErrNotBound", err)
	}
	if err := r.b.Allow(t.Context(), r.change); !errors.Is(err, ErrNotBound) {
		t.Errorf("Allow = %v, want ErrNotBound", err)
	}
	if g := r.status().Gates; len(g) != 1 || g[0].Streak != 1 {
		t.Fatalf("gates = %+v: the failure was not counted for an unbound change", g)
	}
	// Failures keep accumulating and trip, each call still reporting that the spend could not be checked.
	st, err := r.observe(decide(headA, fail("ci", 2)))
	if !errors.Is(err, ErrNotBound) || !st.Tripped() || st.Trip.Reasons[0] != ReasonSameGate || !st.Stopped {
		t.Errorf("Observe = %+v, %v, want a settled same-gate trip and ErrNotBound", st, err)
	}
	if err := r.b.Allow(t.Context(), r.change); !errors.Is(err, ErrTripped) {
		t.Errorf("Allow after the trip = %v, want ErrTripped", err)
	}
}

func TestBreaker_DecisionForAnotherChangeIsInvalid(t *testing.T) { // COST-4
	t.Parallel()
	r := newRig(t, testTimers)
	otherRepo := decide(headA, fail("ci", 1))
	otherRepo.Repo = "repo-2"
	otherPR := decide(headA, fail("ci", 1))
	otherPR.PR = testNumber + 1
	badHead := decide("ABC", fail("ci", 1))
	for name, d := range map[string]gate.Decision{"repo": otherRepo, "pr": otherPR, "head": badHead} {
		if _, err := r.observe(d); !errors.Is(err, ErrInvalid) {
			t.Errorf("%s: Observe = %v, want ErrInvalid", name, err)
		}
	}
	bad := r.change
	bad.Feature = "has space"
	if _, err := r.b.Observe(t.Context(), Observation{Change: bad, Gate: decide(headA)}); !errors.Is(err, ErrInvalid) {
		t.Errorf("a bad change: Observe = %v, want ErrInvalid", err)
	}
	if r.plans.count() != 0 || r.spend.count() != 0 || r.rowCount() != 0 {
		t.Error("an invalid observation reached a port or the store")
	}
}

func TestChange_Validate(t *testing.T) { // COST-4
	t.Parallel()
	good := testChange()
	if err := good.Validate(); err != nil {
		t.Fatal(err)
	}
	for name, mut := range map[string]func(c *Change){
		"no repo":        func(c *Change) { c.Repo = "" },
		"no node":        func(c *Change) { c.Node = "" },
		"node space":     func(c *Change) { c.Node = "a b" },
		"node long":      func(c *Change) { c.Node = strings.Repeat("n", 257) },
		"node non-ASCII": func(c *Change) { c.Node = "né" },
		"no feature":     func(c *Change) { c.Feature = "" },
		"feature long":   func(c *Change) { c.Feature = strings.Repeat("f", 257) },
		"no plan PR":     func(c *Change) { c.PlanPR = "" },
		"plan PR long":   func(c *Change) { c.PlanPR = strings.Repeat("p", 65) },
		"number 0":       func(c *Change) { c.Number = 0 },
	} {
		c := good
		mut(&c)
		if err := c.Validate(); !errors.Is(err, ErrInvalid) {
			t.Errorf("%s: Validate = %v, want ErrInvalid", name, err)
		}
	}
}

func TestBreaker_ErrorDecisionFoldsOnlyItsFailures(t *testing.T) { // COST-4
	t.Parallel()
	r := newRig(t, testTimers)
	d := decide(headA, fail("ci", 1), passing("unit"))
	d.Disposition = gate.Error
	st := r.mustObserve(d)
	if st.Tripped() || st.Iterations != 1 || st.NoProgress != 0 {
		t.Errorf("status = %+v: an error decision must move the head to seq 1 and nothing else", st)
	}
	if len(st.Gates) != 1 || st.Gates[0].Key != gkey("ci") || st.Gates[0].Streak != 1 {
		t.Errorf("gates = %+v, want only the failure of ci", st.Gates)
	}
	if len(r.audits()) != 0 {
		t.Error("an error decision wrote an audit record")
	}
}

func TestBreaker_LimitsReadFreshFromInstall(t *testing.T) { // COST-4
	t.Parallel()
	r := newRig(t, testTimers) // N = 4
	r.failN(1)
	r.inst.set(installWith(t, timers{same: 2}), nil)
	st := r.mustObserve(decide(headA, fail("ci", 2)))
	if !st.Tripped() || st.Trip.Limit != 2 {
		t.Fatalf("status = %+v, want a trip at the new limit of 2", st.Trip)
	}
}

func TestBreaker_DefaultNoProgressIsFive(t *testing.T) { // COST-7
	t.Parallel()
	r := newRig(t, timers{same: 100})
	heads := []string{headA, headB, headC, headD, headE}
	for i, h := range heads[:4] {
		if st := r.mustObserve(decide(h, fail("ci", i))); st.Tripped() {
			t.Fatalf("tripped after %d iterations", i+1)
		}
	}
	st := r.mustObserve(decide(heads[4], fail("ci", 4)))
	if !st.Tripped() || st.Trip.Limit != 5 {
		t.Fatalf("status = %+v, want a trip at 5", st.Trip)
	}
}

func TestBreaker_DefaultSpendFactorIsFive(t *testing.T) { // COST-7
	t.Parallel()
	r := newRig(t, timers{same: 100})
	r.spend.set(usage(5000), nil)
	if err := r.b.Allow(t.Context(), r.change); err != nil {
		t.Fatal(err)
	}
	r.spend.set(usage(5001), nil)
	if err := r.b.Allow(t.Context(), r.change); !errors.Is(err, ErrTripped) {
		t.Fatalf("Allow = %v, want ErrTripped", err)
	}
}

func TestBreaker_SettleRetriesFailedStopAndPage(t *testing.T) { // COST-4
	t.Parallel()
	r := newRig(t, timers{same: 1})
	r.stopper.failN, r.pager.failN = 1, 1
	st, err := r.observe(decide(headA, fail("ci", 1)))
	if err == nil || !strings.Contains(err.Error(), "stop change") || !strings.Contains(err.Error(), "page owner") {
		t.Fatalf("Observe err = %v, want both failures", err)
	}
	if !st.Tripped() || st.Stopped || st.Escalated {
		t.Fatalf("status = %+v, want a committed trip, not stopped, not escalated", st)
	}
	if got := r.status(); !got.Tripped() {
		t.Fatal("the trip was not committed")
	}
	// Any later observation settles again.
	pend := decide(headA, fail("ci", 1))
	pend.Disposition = gate.Pending
	st = r.mustObserve(pend)
	if !st.Stopped || !st.Escalated {
		t.Fatalf("status = %+v, want settled", st)
	}
	stops, delivered := r.stopper.snapshot()
	if len(stops) != 2 || delivered != 1 || stops[0].Key != stops[1].Key {
		t.Errorf("stop calls = %d (delivered %d), want 2 with one key", len(stops), delivered)
	}
	pages, delivered := r.pager.snapshot()
	if len(pages) != 2 || delivered != 1 || pages[0].Key != pages[1].Key {
		t.Errorf("page calls = %d (delivered %d), want 2 with one key", len(pages), delivered)
	}
	for _, target := range []string{"breaker-tripped", "breaker-stopped", "breaker-escalated"} {
		if n := len(r.auditsOf(target)); n != 1 {
			t.Errorf("%s records = %d, want 1", target, n)
		}
	}
	if err := r.b.Settle(t.Context(), r.change); err != nil {
		t.Fatal(err)
	}
	if stops, _ = r.stopper.snapshot(); len(stops) != 2 {
		t.Error("a settled change was stopped again")
	}
}

func TestBreaker_PageDeferredWhileHaltedStopIsNot(t *testing.T) { // COST-4, SEC-6
	t.Parallel()
	r := newRig(t, timers{same: 1})
	r.halt.set(true, nil)
	st := r.mustObserve(decide(headA, fail("ci", 1)))
	if !st.Stopped || st.Escalated {
		t.Fatalf("status = %+v, want stopped and not yet escalated", st)
	}
	if pages, _ := r.pager.snapshot(); len(pages) != 0 {
		t.Fatalf("paged %d times while halted", len(pages))
	}
	r.halt.set(false, errors.New("halt state unreadable"))
	if err := r.b.Settle(t.Context(), r.change); err == nil {
		t.Fatal("Settle hid a halt read error")
	}
	if pages, _ := r.pager.snapshot(); len(pages) != 0 {
		t.Fatal("paged while the halt state was unknown")
	}
	r.halt.set(false, nil)
	if err := r.b.Settle(t.Context(), r.change); err != nil {
		t.Fatal(err)
	}
	if pages, delivered := r.pager.snapshot(); len(pages) != 1 || delivered != 1 {
		t.Errorf("pages = %d after the resume, want 1", len(pages))
	}
	if !r.status().Escalated {
		t.Error("not escalated after the resume")
	}
}

func TestBreaker_CorruptRowFailsClosed(t *testing.T) { // COST-4
	t.Parallel()
	r := newRig(t, testTimers)
	err := r.st.Tx(t.Context(), func(ctx context.Context, tx store.Txn) error {
		_, err := tx.Put(ctx, store.Row{
			Kind: store.KindBreaker, ID: rowID(testRepo, testNode), Repo: string(testRepo), SchemaVersion: 1,
			Payload: []byte(`{"v":2}`),
		}, 0, "")
		return err
	})
	if err != nil {
		t.Fatal(err)
	}
	if _, err := r.observe(decide(headA, fail("ci", 1))); !errors.Is(err, ErrCorrupt) {
		t.Errorf("Observe = %v, want ErrCorrupt", err)
	}
	if err := r.b.Allow(t.Context(), r.change); !errors.Is(err, ErrCorrupt) || errors.Is(err, ErrTripped) {
		t.Errorf("Allow = %v, want ErrCorrupt (and not a clean pass)", err)
	}
	if _, err := r.b.Status(t.Context(), r.change); !errors.Is(err, ErrCorrupt) {
		t.Errorf("Status = %v, want ErrCorrupt", err)
	}
	if err := r.b.Settle(t.Context(), r.change); !errors.Is(err, ErrCorrupt) {
		t.Errorf("Settle = %v, want ErrCorrupt", err)
	}
}

func TestBreaker_FlakeAudited(t *testing.T) { // COST-4
	t.Parallel()
	r := newRig(t, testTimers)
	r.mustObserve(decide(headA, failed("ci", "run1", "1", "job1")))
	r.mustObserve(decide(headA, passing("ci")))
	r.mustObserve(decide(headA, passing("ci")))
	es := r.auditsOf("breaker-gate-flake")
	if len(es) != 1 {
		t.Fatalf("flake records = %d, want 1", len(es))
	}
	want := map[string]string{
		"head": headA, "iterations": "1", "no_progress": "0", "feature": testFeature, "pr": "7",
		"gate_producer": "github-app:1", "gate_workflow": "123/.github/workflows/ci.yml", "gate_check": "ci", "flakes": "1",
	}
	if diff := cmp.Diff(want, es[0].Attrs); diff != "" {
		t.Errorf("flake attrs (-want +got):\n%s", diff)
	}
	if g := r.status().Gates; len(g) != 1 || g[0].Flakes != 1 || !g[0].Passed || g[0].Streak != 0 {
		t.Errorf("gates = %+v", g)
	}
}

func TestBreaker_TrippedIsTerminal(t *testing.T) { // COST-4
	t.Parallel()
	r := newRig(t, timers{same: 1})
	r.mustObserve(decide(headA, fail("ci", 1)))
	n := len(r.audits())
	st := r.mustObserve(decide(headB, passing("ci")))
	if !st.Tripped() || st.Gates[0].Passed {
		t.Errorf("a pass changed a tripped change: %+v", st)
	}
	if len(r.audits()) != n {
		t.Error("a tripped change wrote more audit records")
	}
}

func TestBreaker_StatusOfUnknownChangeIsZero(t *testing.T) { // COST-4
	t.Parallel()
	r := newRig(t, testTimers)
	if diff := cmp.Diff(Status{Change: r.change}, r.status()); diff != "" {
		t.Errorf("status (-want +got):\n%s", diff)
	}
}

func TestBreaker_StatusIsADeepCopy(t *testing.T) { // COST-4
	t.Parallel()
	r := newRig(t, timers{same: 1})
	r.mustObserve(decide(headA, fail("ci", 1)))
	a := r.status()
	a.Gates[0].Streak = 99
	a.Trip.Reasons[0] = "x"
	b := r.status()
	if b.Gates[0].Streak != 1 || b.Trip.Reasons[0] != ReasonSameGate {
		t.Errorf("a caller changed the state: %+v", b)
	}
}

func TestBreaker_LogsNothingOnSuccess(t *testing.T) { // COST-7
	t.Parallel()
	var sink strings.Builder
	r := newRig(t, testTimers)
	r.b.d.Logger = slog.New(slog.NewTextHandler(&sink, &slog.HandlerOptions{Level: slog.LevelDebug}))
	r.plans.set(intake.PlanView{}, intake.ErrStaleDraft)
	if err := r.b.Allow(t.Context(), r.change); err != nil {
		t.Fatal(err)
	}
	if got := strings.TrimSpace(sink.String()); !strings.HasSuffix(got, "msg=breaker_spend_skipped") {
		t.Errorf("log = %q, want only the static breaker_spend_skipped message", got)
	}
}

func TestBreaker_HeadSeqIsRequired(t *testing.T) { // COST-4
	t.Parallel()
	r := newRig(t, testTimers)
	if _, err := r.observeSeq(0, decide(headA, fail("ci", 1))); !errors.Is(err, ErrInvalid) {
		t.Errorf("Observe with HeadSeq 0 = %v, want ErrInvalid", err)
	}
	if r.rowCount() != 0 {
		t.Error("an invalid observation wrote a row")
	}
}

func TestBreaker_SameSeqOtherCommitIsInvalidAndWritesNothing(t *testing.T) { // COST-4
	t.Parallel()
	r := newRig(t, testTimers)
	if _, err := r.observeSeq(1, decide(headA, fail("ci", 1))); err != nil {
		t.Fatal(err)
	}
	before := r.audits()
	if _, err := r.observeSeq(1, decide(headB, fail("ci", 2))); !errors.Is(err, ErrInvalid) {
		t.Fatalf("Observe = %v, want ErrInvalid", err)
	}
	if st := r.status(); st.Gates[0].Streak != 1 || len(r.audits()) != len(before) {
		t.Errorf("the state moved: %+v", st)
	}
}

func TestBreaker_ForcePushBackToASeenHeadCounts(t *testing.T) { // COST-4
	t.Parallel()
	r := newRig(t, timers{same: 2})
	r.mustObserve(decide(headA, pending("ci")))
	r.mustObserve(decide(headB, pending("ci")))
	st := r.mustObserve(decide(headA, fail("ci", 1))) // the rig sends the next generation for A again
	if st.Iterations != 3 {
		t.Fatalf("iterations = %d, want 3", st.Iterations)
	}
	if st := r.mustObserve(decide(headA, fail("ci", 2))); !st.Tripped() {
		t.Error("failures on the re-pushed head did not trip")
	}
}

func TestBreaker_PendingDecisionStillChecksSpend(t *testing.T) { // COST-7
	t.Parallel()
	r := newRig(t, testTimers)
	r.spend.set(usage(3001), nil)
	st := r.mustObserve(decide(headA, pending("ci")))
	if !st.Tripped() || st.Trip.Reasons[0] != ReasonSpend {
		t.Fatalf("status = %+v, want a spend trip on a pending decision", st.Trip)
	}
}

func TestBreaker_SettleDoesNotDependOnTheInputs(t *testing.T) { // COST-4
	t.Parallel()
	r := newRig(t, timers{same: 1})
	r.stopper.failN = 1
	if _, err := r.observe(decide(headA, fail("ci", 1))); err == nil {
		t.Fatal("Observe hid the failed stop")
	}
	boom := errors.New("boom")
	r.inst.set(nil, boom)
	r.plans.set(intake.PlanView{}, boom)
	r.spend.set(runrecord.Totals{}, boom)
	pend := decide(headA, pending("ci"))
	for name, call := range map[string]func() error{
		"Observe": func() error { _, err := r.observe(pend); return err },
		"Check":   func() error { _, err := r.b.Check(t.Context(), r.change); return err },
		"Allow":   func() error { return r.b.Allow(t.Context(), r.change) },
	} {
		if err := call(); errors.Is(err, boom) {
			t.Errorf("%s depended on the install, plan or spend: %v", name, err)
		}
	}
	if n := len(r.auditsOf("breaker-stopped")); n != 1 {
		t.Errorf("breaker-stopped records = %d, want 1", n)
	}
	if st := r.status(); !st.Stopped || !st.Escalated {
		t.Errorf("status = %+v, want settled", st)
	}
	if _, delivered := r.stopper.snapshot(); delivered != 1 {
		t.Errorf("stops delivered = %d, want 1", delivered)
	}
}

func TestBreaker_SpendReadFailureStillCountsTheDecision(t *testing.T) { // COST-4, COST-7
	t.Parallel()
	boom := errors.New("boom")
	for name, breakIt := range map[string]func(r *rig){
		"spend": func(r *rig) { r.spend.set(runrecord.Totals{}, boom) },
		"plan":  func(r *rig) { r.plans.set(intake.PlanView{}, boom) },
	} {
		t.Run(name, func(t *testing.T) {
			t.Parallel()
			r := newRig(t, timers{same: 2})
			breakIt(r)
			if _, err := r.observe(decide(headA, fail("ci", 1))); !errors.Is(err, boom) {
				t.Fatalf("first Observe = %v, want the read error", err)
			}
			st, err := r.observe(decide(headA, fail("ci", 2)))
			if !errors.Is(err, boom) {
				t.Fatalf("second Observe = %v, want the read error", err)
			}
			if !st.Tripped() || st.Trip.Reasons[0] != ReasonSameGate || !st.Stopped || !st.Escalated {
				t.Errorf("status = %+v, want a settled same-gate trip", st)
			}
		})
	}
}

func TestBreaker_InstallReadFailureFoldsNothing(t *testing.T) { // COST-4
	t.Parallel()
	r := newRig(t, testTimers)
	boom := errors.New("boom")
	r.inst.set(nil, boom)
	if _, err := r.observe(decide(headA, fail("ci", 1))); !errors.Is(err, boom) {
		t.Fatalf("Observe = %v, want the install error", err)
	}
	if r.rowCount() != 0 {
		t.Error("a decision was folded without known limits")
	}
}

func TestBreaker_AllowAppliesLoweredLimits(t *testing.T) { // COST-4, COST-7
	t.Parallel()
	t.Run("same gate", func(t *testing.T) {
		t.Parallel()
		r := newRig(t, testTimers) // N = 4
		r.failN(3)
		if err := r.b.Allow(t.Context(), r.change); err != nil {
			t.Fatalf("Allow under the limit = %v", err)
		}
		r.inst.set(installWith(t, timers{same: 3}), nil)
		err := r.b.Allow(t.Context(), r.change)
		var te *TrippedError
		if !errors.As(err, &te) || te.Status.Trip.Reasons[0] != ReasonSameGate || te.Status.Trip.Count != 3 || te.Status.Trip.Limit != 3 {
			t.Fatalf("Allow = %v, want a same-gate TrippedError at 3", err)
		}
		if n := len(r.auditsOf("breaker-tripped")); n != 1 {
			t.Errorf("tripped records = %d, want 1", n)
		}
		if st := r.status(); !st.Stopped || st.Gates[0].Streak != 3 || st.Iterations != 1 {
			t.Errorf("status = %+v: the check changed a counter or did not settle", st)
		}
	})
	t.Run("no progress", func(t *testing.T) {
		t.Parallel()
		r := newRig(t, timers{same: 100, noProgress: 3})
		r.mustObserve(decide(headA, fail("ci", 1)))
		r.mustObserve(decide(headB, fail("ci", 2)))
		r.inst.set(installWith(t, timers{same: 100, noProgress: 2}), nil)
		err := r.b.Allow(t.Context(), r.change)
		var te *TrippedError
		if !errors.As(err, &te) || te.Status.Trip.Reasons[0] != ReasonNoProgress || te.Status.NoProgress != 2 {
			t.Fatalf("Allow = %v, want a no-progress TrippedError", err)
		}
	})
}

func TestBreaker_BindingMustNameThisChange(t *testing.T) { // COST-7, SEC-1
	t.Parallel()
	wrongNode := goodPlan()
	wrongNode.Bindings = []intake.Binding{{PR: "pr-2", Change: "PR_other", Number: testNumber + 1}}
	for name, v := range map[string]intake.PlanView{"another change": wrongNode} {
		t.Run(name, func(t *testing.T) {
			t.Parallel()
			r := newRig(t, testTimers)
			r.plans.set(v, nil)
			if err := r.b.Allow(t.Context(), r.change); !errors.Is(err, ErrNotBound) {
				t.Errorf("Allow = %v, want ErrNotBound", err)
			}
			if _, err := r.b.Check(t.Context(), r.change); !errors.Is(err, ErrNotBound) {
				t.Errorf("Check = %v, want ErrNotBound", err)
			}
			if r.spend.count() != 0 {
				t.Error("the spend of an unbound change was read")
			}
		})
	}
}

func TestBreaker_PageUsesTheStoredDestination(t *testing.T) { // COST-4
	t.Parallel()
	r := newRig(t, timers{same: 1})
	r.pager.failN = 1
	if _, err := r.observe(decide(headA, fail("ci", 1))); err == nil {
		t.Fatal("Observe hid the failed page")
	}
	other := r.change
	other.Feature, other.Number, other.PlanPR = "I_other", 99, "pr-9"
	if err := r.b.Settle(t.Context(), other); err != nil {
		t.Fatal(err)
	}
	pages, delivered := r.pager.snapshot()
	if len(pages) != 2 || delivered != 1 {
		t.Fatalf("page calls = %d delivered %d, want 2 and 1", len(pages), delivered)
	}
	if pages[1].Feature != testFeature || pages[1].PR != testNumber || pages[1].Change != testNode {
		t.Errorf("page = %+v, want the feature and number stored with the trip", pages[1])
	}
	if a := r.auditsOf("breaker-escalated")[0].Attrs; a["feature"] != testFeature || a["pr"] != "7" {
		t.Errorf("escalated attrs = %v, want the stored destination", a)
	}
}

func TestBreaker_LongPlanRevisionStillTrips(t *testing.T) { // COST-7
	t.Parallel()
	r := newRig(t, testTimers)
	v := goodPlan()
	v.Revision = strings.Repeat("r", 600)
	r.plans.set(v, nil)
	r.spend.set(usage(3001), nil)
	err := r.b.Allow(t.Context(), r.change)
	var te *TrippedError
	if !errors.As(err, &te) {
		t.Fatalf("Allow = %v, want a committed spend trip, not an unreadable row", err)
	}
	if rev := te.Status.Trip.PlanRevision; !strings.HasPrefix(rev, "sha256:") || len(rev) > maxKeyField {
		t.Errorf("plan revision = %q, want a digest", rev)
	}
	if _, err := r.b.Status(t.Context(), r.change); err != nil {
		t.Errorf("the row does not read back: %v", err)
	}
}

// failingReads is a store whose nth Tx call fails.
type failingReads struct {
	store.Store
	mu     sync.Mutex
	n      int
	failAt int
}

func (f *failingReads) Tx(ctx context.Context, fn func(context.Context, store.Txn) error) error {
	f.mu.Lock()
	f.n++
	fail := f.failAt != 0 && f.n == f.failAt
	f.mu.Unlock()
	if fail {
		return errors.New("store down")
	}
	return f.Store.Tx(ctx, fn)
}

func TestBreaker_SettleReportsAFailedStatusReRead(t *testing.T) { // COST-4
	t.Parallel()
	r := newRig(t, timers{same: 1})
	r.mustObserve(decide(headA, fail("ci", 1))) // settled
	fs := &failingReads{Store: r.st, failAt: 3}
	r.b.d.Store = fs
	// Observe reads the row (1), Settle reads it (2) and finds nothing to do, then the status is read again (3).
	st, err := r.observe(decide(headA, pending("ci")))
	if err == nil || !strings.Contains(err.Error(), "store down") {
		t.Fatalf("Observe = %v, want the failed re-read", err)
	}
	if !st.Tripped() {
		t.Errorf("status = %+v, want the last known status with the error", st)
	}
}

func TestBreaker_RunAttributesAreBounded(t *testing.T) { // COST-4
	t.Parallel()
	for name, run := range map[string]string{"long": strings.Repeat("r", 5000), "not UTF-8": "run\xff\xfe"} {
		t.Run(name, func(t *testing.T) {
			t.Parallel()
			r := newRig(t, testTimers)
			r.mustObserve(decide(headA, failed("ci", "run1", "1", "job1")))
			r.mustObserve(decide(headA, passedAt(run, "1", "job2", stepAt(1))))
			es := r.auditsOf("breaker-gate-flake")
			if len(es) != 1 {
				t.Fatalf("flake records = %d, want 1", len(es))
			}
			if _, ok := es[0].Attrs["run_id"]; ok {
				t.Errorf("the flake record carries the unbounded run ID: %v", es[0].Attrs)
			}
			if es[0].Attrs["job_id"] != "job2" {
				t.Errorf("attrs = %v, want the valid job ID kept", es[0].Attrs)
			}
		})
	}
}

// ---- identity contradictions, capacity and corrupt trips ----

func TestBreaker_GateListCapacityStillTripsAndFoldsTheFailure(t *testing.T) { // COST-4, SEC-11
	t.Parallel()
	r := newRig(t, testTimers) // N = 4
	var vs []verdict
	for i := range maxGates {
		vs = append(vs, passing("gate"+strconv.Itoa(i)))
	}
	r.mustObserve(decide(headA, vs...))
	// A new head names a 257th gate next to a failure of an existing one: the new key must not hide the failure.
	st, err := r.observe(decide(headB, fail("gate0", 1), passing("gate256")))
	if err != nil {
		t.Fatalf("Observe = %v, want the trip carried out and no error", err)
	}
	if !st.Tripped() || !slices.Contains(st.Trip.Reasons, ReasonCapacity) {
		t.Fatalf("status = %+v, want a state-capacity trip", st.Trip)
	}
	if i := slices.IndexFunc(st.Gates, func(g GateStatus) bool { return g.Key == gkey("gate0") }); i < 0 || st.Gates[i].Streak != 1 {
		t.Errorf("gates = %+v, want the failure of gate0 folded in the same call", st.Gates)
	}
	if len(st.Gates) != maxGates {
		t.Errorf("gates = %d, want %d", len(st.Gates), maxGates)
	}
	var te *TrippedError
	if err := r.b.Allow(t.Context(), r.change); !errors.As(err, &te) || errors.Is(err, ErrStateFull) {
		t.Errorf("Allow = %v, want *TrippedError", err)
	}
}

func TestBreaker_IdentityContradictingThePlanFoldsNothing(t *testing.T) { // COST-4, COST-7, SEC-1
	t.Parallel()
	anotherRepo := goodPlan()
	anotherRepo.Repo = "repo-2"
	samePRAndNumber := goodPlan() // binds PR_node1, not PR_B
	sameNode := goodPlan()
	sameNode.Bindings = []intake.Binding{{PR: "pr-9", Change: "PR_B", Number: 99}} // binds PR_B to another plan PR and number
	for name, v := range map[string]intake.PlanView{"binds another node": samePRAndNumber, "another repository": anotherRepo, "node bound elsewhere": sameNode} {
		t.Run(name, func(t *testing.T) {
			t.Parallel()
			r := newRig(t, timers{same: 1, noProgress: 1, factor: 3}) // N = 1: anything folded would trip
			r.change.Node = "PR_B"
			r.plans.set(v, nil)
			st, err := r.observe(decide(headA, fail("ci", 1)))
			if !errors.Is(err, ErrInvalid) {
				t.Fatalf("Observe = %+v, %v, want ErrInvalid", st, err)
			}
			if r.rowCount() != 0 || len(r.audits()) != 0 {
				t.Error("a contradicting identity wrote a row or an audit record")
			}
			stops, _ := r.stopper.snapshot()
			pages, _ := r.pager.snapshot()
			if len(stops) != 0 || len(pages) != 0 {
				t.Errorf("stops = %v pages = %v, want none", stops, pages)
			}
			if r.spend.count() != 0 {
				t.Error("the spend was read for a contradicting identity")
			}
		})
	}
}

func TestBreaker_EmptyBindingsFoldThenErrNotBound(t *testing.T) { // COST-4, COST-7
	t.Parallel()
	r := newRig(t, timers{same: 1})
	v := goodPlan()
	v.Bindings = nil
	r.plans.set(v, nil)
	st, err := r.observe(decide(headA, fail("ci", 1)))
	if !errors.Is(err, ErrNotBound) || errors.Is(err, ErrInvalid) {
		t.Fatalf("Observe err = %v, want ErrNotBound", err)
	}
	if !st.Tripped() || !st.Stopped {
		t.Errorf("status = %+v, want the failure folded and the trip settled", st)
	}
}

func TestBreaker_TripOfAnotherChangeIsCorrupt(t *testing.T) { // COST-4, SEC-1
	t.Parallel()
	r := newRig(t, testTimers)
	s := state{V: stateVersion, Trip: &tripState{
		Reasons: []string{"same-gate-failures"}, At: epoch, Feature: testFeature, Number: testNumber, Node: "PR_A",
	}}
	raw := mustEncode(t, &s)
	r.change.Node = "PR_B"
	err := r.st.Tx(t.Context(), func(ctx context.Context, tx store.Txn) error {
		_, err := tx.Put(ctx, store.Row{
			Kind: store.KindBreaker, ID: rowID(testRepo, "PR_B"), Repo: string(testRepo), SchemaVersion: 1, Payload: raw,
		}, 0, "")
		return err
	})
	if err != nil {
		t.Fatal(err)
	}
	if err := r.b.Settle(t.Context(), r.change); !errors.Is(err, ErrCorrupt) {
		t.Errorf("Settle = %v, want ErrCorrupt", err)
	}
	if err := r.b.Allow(t.Context(), r.change); !errors.Is(err, ErrCorrupt) || errors.Is(err, ErrTripped) {
		t.Errorf("Allow = %v, want ErrCorrupt: it fails closed", err)
	}
	if _, err := r.observe(decide(headA, fail("ci", 1))); !errors.Is(err, ErrCorrupt) {
		t.Errorf("Observe = %v, want ErrCorrupt", err)
	}
	stops, _ := r.stopper.snapshot()
	pages, _ := r.pager.snapshot()
	if len(stops) != 0 || len(pages) != 0 {
		t.Errorf("stops = %v pages = %v, want none for a row that is not the change's", stops, pages)
	}
}

func TestBreaker_PullRequestNumberBound(t *testing.T) { // COST-4
	t.Parallel()
	r := newRig(t, timers{same: 1})
	tooBig := int(int64(math.MaxInt32) + 1)
	r.change.Number = tooBig
	d := decide(headA, fail("ci", 1))
	d.PR = tooBig
	if _, err := r.observe(d); !errors.Is(err, ErrInvalid) {
		t.Errorf("Observe with number %d = %v, want ErrInvalid", tooBig, err)
	}
	if err := r.b.Allow(t.Context(), r.change); !errors.Is(err, ErrInvalid) {
		t.Errorf("Allow with number %d = %v, want ErrInvalid", tooBig, err)
	}
	if r.rowCount() != 0 {
		t.Error("an invalid number wrote a row")
	}
	// The largest number is accepted, and its trip can be committed.
	r.change.Number = math.MaxInt32
	v := goodPlan()
	v.Bindings = []intake.Binding{{PR: testPlanPR, Change: testNode, Number: math.MaxInt32}}
	r.plans.set(v, nil)
	d.PR = math.MaxInt32
	st, err := r.observe(d)
	if err != nil || !st.Tripped() || !st.Stopped {
		t.Fatalf("Observe = %+v, %v, want a committed and settled trip", st, err)
	}
	if err := r.b.Allow(t.Context(), r.change); !errors.Is(err, ErrTripped) {
		t.Errorf("Allow = %v, want ErrTripped", err)
	}
}

func TestBreaker_FlakeAuditNamesTheDecisionsHead(t *testing.T) { // COST-4
	t.Parallel()
	r := newRig(t, testTimers)
	if _, err := r.observeSeq(2, decide(headB, failed("ci", "run1", "1", "job1"))); err != nil {
		t.Fatal(err)
	}
	if _, err := r.observeSeq(1, decide(headA, failed("ci", "run1", "2", "job2"))); err != nil { // stale
		t.Fatal(err)
	}
	if _, err := r.observeSeq(2, decide(headB, passing("ci"))); err != nil {
		t.Fatal(err)
	}
	es := r.auditsOf("breaker-gate-flake")
	if len(es) != 1 || es[0].Attrs["head"] != headB {
		t.Fatalf("flake records = %+v, want one for head B", es)
	}
	// Redeliveries of the older head add nothing.
	for _, d := range []gate.Decision{decide(headA, failed("ci", "run1", "2", "job2")), decide(headA, passing("ci"))} {
		if _, err := r.observeSeq(1, d); err != nil {
			t.Fatal(err)
		}
	}
	if n := len(r.auditsOf("breaker-gate-flake")); n != 1 {
		t.Errorf("flake records = %d after replays of the older head, want 1", n)
	}
}

func TestBreaker_AllowKeepsTheTripWhenSettlingFails(t *testing.T) { // COST-4, COST-7
	t.Parallel()
	cases := map[string]struct {
		setup func(r *rig)
		want  string
	}{
		"pager":   {func(r *rig) { r.pager.failN = 1000 }, "pager down"},
		"stopper": {func(r *rig) { r.stopper.failN = 1000 }, "stopper down"},
		"halt":    {func(r *rig) { r.halt.set(false, errors.New("halt state unreadable")) }, "halt state unreadable"},
	}
	for name, tc := range cases {
		t.Run(name, func(t *testing.T) {
			t.Parallel()
			r := newRig(t, timers{same: 1})
			tc.setup(r)
			if _, err := r.observe(decide(headA, fail("ci", 1))); err == nil {
				t.Fatal("Observe hid the settle failure")
			}
			err := r.b.Allow(t.Context(), r.change)
			var te *TrippedError
			if !errors.As(err, &te) || !errors.Is(err, ErrTripped) {
				t.Fatalf("Allow = %v, want a TrippedError", err)
			}
			if !strings.Contains(err.Error(), tc.want) {
				t.Errorf("Allow = %q, want the settle error %q kept", err, tc.want)
			}
		})
	}
}
