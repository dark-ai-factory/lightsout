// Copyright 2026 The Lightsout Authors
// SPDX-License-Identifier: Apache-2.0

package acceptance_test

import (
	"errors"
	"slices"
	"strconv"
	"strings"
	"testing"
	"time"

	"github.com/google/go-cmp/cmp"

	"github.com/elliott-davis/lightsout/internal/acceptance"
	"github.com/elliott-davis/lightsout/internal/forge"
	"github.com/elliott-davis/lightsout/internal/holdout"
	"github.com/elliott-davis/lightsout/internal/intake"
	"github.com/elliott-davis/lightsout/internal/loop"
	"github.com/elliott-davis/lightsout/internal/specplan"
)

const candidatePagedText = "Acceptance is still waiting: no merged build with a verified artifact and the switch on has become available, so the owner was paged. The run starts when one is available. The feature stays dark.\n"

// waitingRig is a rig whose feature is merged and has no candidate.
func waitingRig(t *testing.T) *rig {
	t.Helper()
	r := newRig(t)
	r.mergeAll()
	r.cands.set(acceptance.Candidate{}, acceptance.ErrCandidateUnavailable)
	return r
}

func (r *rig) candidatePageKey(since time.Time) string {
	return "acceptance-page:candidate-unavailable:" + r.issue.NodeID + "@" + string(r.repo) + "#" + strconv.Itoa(r.issue.Number) + ":" + strconv.FormatInt(since.UnixNano(), 10)
}

// candidatePagedReceipts are the bodies of the candidate-paged receipts.
func (r *rig) candidatePagedReceipts() []string {
	var out []string
	cs := r.comments()
	for i := range cs {
		if strings.Contains(cs[i].Body, "candidate-paged-") {
			out = append(out, cs[i].Body)
		}
	}
	return out
}

func (r *rig) candidatePagedAudits() []map[string]string {
	var out []map[string]string
	es := r.acceptanceAudit("")
	for i := range es {
		if es[i].Attrs["basis"] == "candidate-wait-paged" {
			out = append(out, es[i].Attrs)
		}
	}
	return out
}

func (r *rig) wantNoCandidatePage() {
	r.t.Helper()
	if n := len(r.pager.all()); n != 0 {
		r.t.Errorf("%d pages, want none", n)
	}
	if n := len(r.candidatePagedReceipts()); n != 0 {
		r.t.Errorf("%d candidate-paged receipts, want none", n)
	}
	if n := len(r.candidatePagedAudits()); n != 0 {
		r.t.Errorf("%d candidate-wait-paged records, want none", n)
	}
}

func (r *rig) wantOneCandidatePage(since time.Time) {
	r.t.Helper()
	want := acceptance.Page{
		Key: r.candidatePageKey(since), Repo: r.repo, Issue: r.issue.Number, Feature: r.issue.NodeID,
		Reason: acceptance.ReasonCandidateUnavailable,
	}
	if diff := cmp.Diff([]acceptance.Page{want}, r.pager.all()); diff != "" {
		r.t.Errorf("pages (-want +got):\n%s", diff)
	}
	if want.Reason != "acceptance-candidate-unavailable" {
		r.t.Errorf("reason = %q", want.Reason)
	}
	scope := r.issue.NodeID + "@" + string(r.repo) + "#" + strconv.Itoa(r.issue.Number)
	wantBody := acceptance.MarkerLine(scope, "candidate-paged-"+strconv.FormatInt(since.UnixNano(), 10)) + "\n" + candidatePagedText
	if diff := cmp.Diff([]string{wantBody}, r.candidatePagedReceipts()); diff != "" {
		r.t.Errorf("receipts (-want +got):\n%s", diff)
	}
	a := r.candidatePagedAudits()
	if len(a) != 1 || a[0]["wait_reason"] != "candidate-unavailable" || a[0]["waiting_since"] != since.Format(time.RFC3339Nano) {
		r.t.Errorf("candidate-wait-paged records = %v, want one for the wait since %v", a, since)
	}
}

func TestScheduler_CandidateWaitPagesOwnerAfterBound(t *testing.T) { // PIP-15, P6 (AC1)
	t.Parallel()
	r := waitingRig(t)
	t0 := r.now()
	r.mustReread()
	if v := r.wantState("waiting"); v.WaitReason != "candidate-unavailable" || v.CandidateWait == nil || v.CandidateWait.Since != t0.Format(time.RFC3339Nano) {
		t.Fatalf("row = %+v, want a candidate wait since t0", v)
	}
	r.clock.Advance(acceptance.DefaultCandidateWait - time.Second)
	r.mustReread()
	r.wantNoCandidatePage()
	if v := r.wantState("waiting"); v.WaitReason != "candidate-unavailable" {
		t.Errorf("wait reason = %q", v.WaitReason)
	}
	r.clock.Advance(time.Second)
	r.mustReread()
	r.wantOneCandidatePage(t0)
	v := r.wantState("waiting")
	if v.WaitReason != "candidate-unavailable" || v.CandidateWait == nil || !v.CandidateWait.Paged {
		t.Errorf("row = %+v, want waiting, candidate-unavailable, paged", v)
	}
	if after, ok := r.openAfter(r.issue.Number); !ok || !after.Equal(r.now().Add(time.Minute)) {
		t.Errorf("open-set entry due %v (%v), want now + PollEvery", after, ok)
	}
	if pg := r.pager.all()[0]; pg.RunRef != "" || pg.Detail != "" {
		t.Errorf("page = %+v, want no run reference and no detail", pg)
	}
}

func TestScheduler_CandidateWaitPagesOnce(t *testing.T) { // P6 (AC2)
	t.Parallel()
	r := waitingRig(t)
	t0 := r.now()
	r.mustReread()
	r.clock.Advance(acceptance.DefaultCandidateWait)
	r.mustReread()
	r.wantOneCandidatePage(t0)
	for range 5 {
		r.clock.Advance(time.Minute)
		r.mustReread()
	}
	r.wantOneCandidatePage(t0)
}

func TestScheduler_CandidateWaitRunsWhenCandidateArrives(t *testing.T) { // PIP-3, P6 (AC3)
	t.Parallel()
	r := waitingRig(t)
	t0 := r.now()
	r.mustReread()
	r.clock.Advance(acceptance.DefaultCandidateWait)
	r.mustReread()
	r.cands.set(candidateOf(sha3), nil)
	r.clock.Advance(time.Minute)
	r.mustReread()
	v := r.wantState("running")
	if v.CandidateWait != nil {
		t.Errorf("candidate wait = %+v, want it cleared", v.CandidateWait)
	}
	r.wantOneCandidatePage(t0)
}

func TestScheduler_CandidateFoundResetsWaitClock(t *testing.T) { // P6 (AC4)
	t.Parallel()
	r := waitingRig(t)
	r.mustReread()
	r.clock.Advance(5 * time.Hour)
	r.mustReread()
	r.wantNoCandidatePage()
	r.cands.set(candidateOf(sha3), nil)
	r.mustReread()
	if v := r.wantState("running"); v.CandidateWait != nil {
		t.Fatalf("candidate wait = %+v, want it cleared", v.CandidateWait)
	}
	// A new plan revision wants a new run, and no candidate is available for it.
	r.cands.set(acceptance.Candidate{}, acceptance.ErrCandidateUnavailable)
	r.plans.edit(func(v *intake.PlanView) {
		v.Revision = "plan-r2"
		v.Committed.PlanRevision = "plan-r2"
	})
	r.finishRun(allPass())
	r.mustReread()
	t1 := r.now()
	v := r.row()
	if v.WaitReason != "candidate-unavailable" || v.CandidateWait == nil || v.CandidateWait.Since != t1.Format(time.RFC3339Nano) {
		t.Fatalf("row = %+v, want a fresh wait since %v", v, t1)
	}
	r.clock.Advance(acceptance.DefaultCandidateWait - time.Second) // 6h from the first episode's start is long past
	r.mustReread()
	r.wantNoCandidatePage()
	r.clock.Advance(time.Second)
	r.mustReread()
	r.wantOneCandidatePage(t1)
}

func TestScheduler_HaltedCandidateWaitNeverPages(t *testing.T) { // SEC-6, P6 (AC5)
	t.Parallel()
	r := waitingRig(t)
	t0 := r.now()
	r.mustReread()
	r.clock.Advance(acceptance.DefaultCandidateWait + time.Hour)
	r.halt.halted.Store(true)
	before := r.snap()
	_, err := r.fn()
	var re *loop.RetryError
	if !errors.As(err, &re) || !re.Deferred || !errors.Is(err, loop.ErrHalted) {
		t.Fatalf("error = %v, want a halt deferral", err)
	}
	if got := r.snap(); got != before {
		t.Errorf("a deferral changed state:\nbefore %+v\nafter  %+v", before, got)
	}
	r.wantNoCandidatePage()
	if v := r.row(); v.CandidateWait == nil || v.CandidateWait.Paged {
		t.Errorf("candidate wait = %+v, want unpaged", v.CandidateWait)
	}
	r.halt.halted.Store(false)
	r.mustReread()
	r.wantOneCandidatePage(t0)
}

func TestScheduler_CandidateWaitPagerErrorRetries(t *testing.T) { // P6 (AC6)
	t.Parallel()
	r := waitingRig(t)
	t0 := r.now()
	r.mustReread()
	r.clock.Advance(acceptance.DefaultCandidateWait)
	r.pager.fail.Store(true)
	before := r.snap()
	if _, err := r.fn(); err == nil {
		t.Fatal("a failed page was not an error")
	}
	if got := r.snap(); got != before {
		t.Errorf("a failed page changed state:\nbefore %+v\nafter  %+v", before, got)
	}
	if v := r.row(); v.CandidateWait == nil || v.CandidateWait.Paged {
		t.Errorf("candidate wait = %+v, want unpaged", v.CandidateWait)
	}
	r.wantNoCandidatePage()
	r.pager.fail.Store(false)
	r.mustReread()
	r.wantOneCandidatePage(t0)
}

func TestScheduler_CandidateWaitClosedIssueResetsClock(t *testing.T) { // P6, PIP-15 (AC7)
	t.Parallel()
	r := waitingRig(t)
	r.mustReread()
	r.clock.Advance(time.Hour)
	if err := r.fg.SetIssueState(t.Context(), r.repo, r.issue.Number, forge.IssueClosed); err != nil {
		t.Fatal(err)
	}
	r.mustReread()
	if v := r.row(); v.CandidateWait != nil {
		t.Fatalf("candidate wait = %+v, want it cleared by the close", v.CandidateWait)
	}
	r.clock.Advance(6 * time.Hour)
	if err := r.fg.SetIssueState(t.Context(), r.repo, r.issue.Number, forge.IssueOpen); err != nil {
		t.Fatal(err)
	}
	t1 := r.now()
	r.mustReread()
	r.wantNoCandidatePage()
	if v := r.row(); v.CandidateWait == nil || v.CandidateWait.Since != t1.Format(time.RFC3339Nano) {
		t.Fatalf("candidate wait = %+v, want a fresh episode since %v", v.CandidateWait, t1)
	}
	r.clock.Advance(acceptance.DefaultCandidateWait)
	r.mustReread()
	r.wantOneCandidatePage(t1)
}

func TestScheduler_CandidateWaitSurvivesOtherWaits(t *testing.T) { // P6 (AC8)
	t.Parallel()
	r := waitingRig(t)
	t0 := r.now()
	r.mustReread()
	r.clock.Advance(time.Hour)
	// The suite is not eligible for a while: no candidate is asked for, and the wait clock is neither reset nor started.
	r.intents.set(holdout.IntentState{Approved: "intent-2", ScenarioIDs: []string{"persist", "toggle"}})
	r.plans.edit(func(v *intake.PlanView) { v.Intent.Revision = "intent-2" })
	calls := len(r.cands.calls())
	r.mustReread()
	if v := r.row(); v.WaitReason != "suite-not-eligible" || v.CandidateWait == nil || v.CandidateWait.Since != t0.Format(time.RFC3339Nano) {
		t.Fatalf("row = %+v, want suite-not-eligible and the wait since t0", v)
	}
	r.clock.Advance(acceptance.DefaultCandidateWait) // past t0 + 6h
	r.mustReread()
	if n := len(r.cands.calls()); n != calls {
		t.Fatalf("%d candidate calls while the suite was not eligible", n-calls)
	}
	r.wantNoCandidatePage()
	r.intents.set(holdout.IntentState{Approved: "intent-1", ScenarioIDs: []string{"persist", "toggle"}})
	r.plans.edit(func(v *intake.PlanView) { v.Intent.Revision = "intent-1" })
	r.mustReread()
	r.wantOneCandidatePage(t0)
}

func TestNew_CandidateWaitConfig(t *testing.T) { // P6 (AC9)
	t.Parallel()
	t.Run("negative is rejected", func(t *testing.T) {
		t.Parallel()
		r := newRig(t)
		cfg := r.cfg
		cfg.CandidateWait = -time.Second
		_, err := acceptance.New(r.deps, cfg)
		if err == nil || !strings.Contains(err.Error(), "negative configuration") {
			t.Fatalf("error = %v, want the negative configuration", err)
		}
	})
	for _, tc := range []struct {
		name string
		cfg  func(*acceptance.Config)
		wait time.Duration
	}{
		{"zero means 6h", nil, 6 * time.Hour},
		{"custom 10m", func(c *acceptance.Config) { c.CandidateWait = 10 * time.Minute }, 10 * time.Minute},
	} {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			r := newRigCfg(t, nil, tc.cfg)
			r.mergeAll()
			r.cands.set(acceptance.Candidate{}, acceptance.ErrCandidateUnavailable)
			r.mustReread()
			r.clock.Advance(tc.wait - time.Second)
			r.mustReread()
			if n := len(r.pager.all()); n != 0 {
				t.Fatalf("%d pages before the bound", n)
			}
			r.clock.Advance(time.Second)
			r.mustReread()
			if n := len(r.pager.all()); n != 1 {
				t.Errorf("%d pages at the bound, want 1", n)
			}
		})
	}
}

// replanAddPR makes the plan a revision that also has pull request c (number 103). The new revision is not handed off
// until handOff is called.
func (r *rig) replanAddPR(rev string) {
	r.t.Helper()
	r.plans.edit(func(v *intake.PlanView) {
		plan := *v.Plan
		plan.PRs = append(slices.Clone(plan.PRs), specplan.PR{ID: "c"})
		v.Plan = &plan
		v.Bindings = append(slices.Clone(v.Bindings), intake.Binding{PR: "c", Change: "chg-c", Number: 103})
		v.Revision = rev
	})
}

func (r *rig) handOff(rev string) {
	r.t.Helper()
	r.plans.edit(func(v *intake.PlanView) { v.Committed.PlanRevision = rev })
}

func TestScheduler_CandidateWaitMergeSetChangeStartsFreshEpisode(t *testing.T) { // P6, PIP-15
	t.Parallel()
	r := waitingRig(t)
	r.mustReread()
	r.clock.Advance(10 * time.Minute)
	r.replanAddPR("plan-r2")
	r.mustReread()
	if v := r.wantState("waiting"); v.WaitReason != "plan-not-ready" {
		t.Fatalf("row = %+v, want plan-not-ready", v)
	}
	r.clock.Advance(72 * time.Hour)
	r.handOff("plan-r2")
	r.mergePR(103, "c", strings.Repeat("9", 40), true)
	r.mustReread()
	r.wantNoCandidatePage()
	t1 := r.now()
	if v := r.wantState("waiting"); v.CandidateWait == nil || v.CandidateWait.Since != t1.Format(time.RFC3339Nano) || v.CandidateWait.Paged {
		t.Fatalf("row = %+v, want a fresh unpaged episode since %v", v, t1)
	}
	r.clock.Advance(acceptance.DefaultCandidateWait - time.Second)
	r.mustReread()
	r.wantNoCandidatePage()
	r.clock.Advance(time.Second)
	r.mustReread()
	r.wantOneCandidatePage(t1)
}

func TestScheduler_CandidateWaitSameSetReplanKeepsEpisode(t *testing.T) { // P6, PIP-15
	t.Parallel()
	r := waitingRig(t)
	t0 := r.now()
	r.mustReread()
	r.clock.Advance(5 * time.Hour)
	// A replan that changes only the revision. There is no new PR, so the merge set stays the same.
	r.plans.edit(func(v *intake.PlanView) { v.Revision = "plan-r2"; v.Committed.PlanRevision = "plan-r2" })
	r.mustReread()
	v := r.wantState("waiting")
	if v.WaitReason != "candidate-unavailable" || v.CandidateWait == nil || v.CandidateWait.Since != t0.Format(time.RFC3339Nano) || v.CandidateWait.Paged {
		t.Fatalf("row = %+v, want the original unpaged episode since %v", v, t0)
	}
	r.wantNoCandidatePage()
	r.clock.Advance(acceptance.DefaultCandidateWait - 5*time.Hour - time.Second)
	r.mustReread()
	r.wantNoCandidatePage()
	r.clock.Advance(time.Second)
	r.mustReread()
	r.wantOneCandidatePage(t0) // the page fires at the original bound, keyed on t0
	// A further same-set replan after the page must not page again or start a fresh episode.
	r.plans.edit(func(v *intake.PlanView) { v.Revision = "plan-r3"; v.Committed.PlanRevision = "plan-r3" })
	r.clock.Advance(time.Minute)
	r.mustReread()
	v = r.wantState("waiting")
	if v.CandidateWait == nil || v.CandidateWait.Since != t0.Format(time.RFC3339Nano) || !v.CandidateWait.Paged {
		t.Fatalf("row = %+v, want the original paged episode since %v", v, t0)
	}
	r.wantOneCandidatePage(t0)
}

func TestScheduler_CandidateWaitMergeSetChangeAfterPage(t *testing.T) { // P6, PIP-15
	t.Parallel()
	r := waitingRig(t)
	t0 := r.now()
	r.mustReread()
	r.clock.Advance(acceptance.DefaultCandidateWait)
	r.mustReread()
	r.wantOneCandidatePage(t0)
	r.replanAddPR("plan-r2")
	r.handOff("plan-r2")
	r.mergePR(103, "c", strings.Repeat("9", 40), true)
	r.clock.Advance(time.Minute)
	t1 := r.now()
	r.mustReread()
	if v := r.wantState("waiting"); v.CandidateWait == nil || v.CandidateWait.Since != t1.Format(time.RFC3339Nano) || v.CandidateWait.Paged {
		t.Fatalf("row = %+v, want a fresh unpaged episode since %v", v, t1)
	}
	r.clock.Advance(acceptance.DefaultCandidateWait - time.Second)
	r.mustReread()
	if n := len(r.pager.all()); n != 1 {
		t.Fatalf("%d pages before the new episode's bound, want 1", n)
	}
	r.clock.Advance(time.Second)
	r.mustReread()
	pages := r.pager.all()
	if len(pages) != 2 || pages[0].Key != r.candidatePageKey(t0) || pages[1].Key != r.candidatePageKey(t1) {
		t.Fatalf("pages = %+v, want one per episode (%v, %v)", pages, t0, t1)
	}
	if n := len(r.candidatePagedReceipts()); n != 2 {
		t.Errorf("%d candidate-paged receipts, want 2", n)
	}
	if n := len(r.candidatePagedAudits()); n != 2 {
		t.Errorf("%d candidate-wait-paged records, want 2", n)
	}
}

func TestScheduler_CandidateFoundButGrantRefusedResetsWaitClock(t *testing.T) { // P6, PIP-15
	t.Parallel()
	r := waitingRig(t)
	r.mustReread()
	r.clock.Advance(5 * time.Hour)
	r.cands.set(candidateOf(sha3), nil)
	r.hc.failGrant = func(int64) error { return holdout.ErrNotAttested }
	r.mustReread()
	v := r.wantState("waiting")
	if v.WaitReason != "not-attested" || v.CandidateWait != nil {
		t.Fatalf("row = %+v, want not-attested and no candidate wait", v)
	}
	r.wantNoCandidatePage()
	r.hc.failGrant = nil
	r.cands.set(acceptance.Candidate{}, acceptance.ErrCandidateUnavailable)
	r.clock.Advance(time.Minute)
	t1 := r.now()
	r.mustReread()
	if v := r.row(); v.CandidateWait == nil || v.CandidateWait.Since != t1.Format(time.RFC3339Nano) {
		t.Fatalf("row = %+v, want a fresh episode since %v", v, t1)
	}
	r.clock.Advance(2 * time.Hour) // t0 + 6h has passed, t1 + 6h has not
	r.mustReread()
	r.wantNoCandidatePage()
	r.clock.Advance(acceptance.DefaultCandidateWait - 2*time.Hour)
	r.mustReread()
	r.wantOneCandidatePage(t1)
}

func TestScheduler_CandidateWaitReceiptFailureRetriesSamePage(t *testing.T) { // P6
	t.Parallel()
	r := waitingRig(t)
	t0 := r.now()
	r.mustReread()
	r.clock.Advance(acceptance.DefaultCandidateWait)
	r.fg.failComment.Store(true)
	if err := r.reread(); err == nil {
		t.Fatal("a failed receipt was not an error")
	}
	if v := r.row(); v.CandidateWait == nil || v.CandidateWait.Paged || v.CandidateWait.Since != t0.Format(time.RFC3339Nano) {
		t.Fatalf("candidate wait = %+v, want unpaged since t0", v.CandidateWait)
	}
	r.mustReread()
	pages := r.pager.all()
	if len(pages) == 0 || len(pages) > 2 {
		t.Fatalf("%d pages, want one or two", len(pages))
	}
	for _, pg := range pages {
		if pg.Key != r.candidatePageKey(t0) {
			t.Errorf("page key = %q, want %q", pg.Key, r.candidatePageKey(t0))
		}
	}
	if n := len(r.candidatePagedReceipts()); n != 1 {
		t.Errorf("%d candidate-paged receipts, want 1", n)
	}
	if n := len(r.candidatePagedAudits()); n != 1 {
		t.Errorf("%d candidate-wait-paged records, want 1", n)
	}
	if v := r.row(); v.CandidateWait == nil || !v.CandidateWait.Paged {
		t.Fatalf("candidate wait = %+v, want paged", v.CandidateWait)
	}
	before := len(pages)
	r.mustReread()
	if n := len(r.pager.all()); n != before {
		t.Errorf("%d pages after a third pass, want %d", n, before)
	}
	if n := len(r.candidatePagedReceipts()); n != 1 {
		t.Errorf("%d candidate-paged receipts after a third pass, want 1", n)
	}
	if n := len(r.candidatePagedAudits()); n != 1 {
		t.Errorf("%d candidate-wait-paged records after a third pass, want 1", n)
	}
}

func TestScheduler_TransferClearsCandidateWait(t *testing.T) { // P6
	t.Parallel()
	r := waitingRig(t)
	r.mustReread()
	if v := r.wantState("waiting"); v.CandidateWait == nil {
		t.Fatalf("row = %+v, want a candidate wait", v)
	}
	r.clock.Advance(5 * time.Hour)
	b := r.otherRepo()
	moved := r.transfer(r.repo, r.issue.Number, b)
	r.readyAt(b, moved)
	r.cands.set(acceptance.Candidate{}, acceptance.ErrCandidateUnavailable)
	r.mustRereadAt(b, moved.Number) // the reset writes a fresh row
	if v := r.row(); v.CandidateWait != nil {
		t.Fatalf("candidate wait = %+v at the new place, want none", v.CandidateWait)
	}
	r.clock.Advance(time.Hour)
	r.mustRereadAt(b, moved.Number)
	r.mustRereadAt(b, moved.Number)
	t1 := r.now()
	v := r.row()
	if v.CandidateWait == nil || v.CandidateWait.Since != t1.Format(time.RFC3339Nano) {
		t.Fatalf("row = %+v, want a fresh episode since %v", v, t1)
	}
	r.wantNoCandidatePage()
	r.clock.Advance(acceptance.DefaultCandidateWait - time.Second)
	r.mustRereadAt(b, moved.Number)
	r.wantNoCandidatePage()
}
