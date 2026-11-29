// Copyright 2026 The Lightsout Authors
// SPDX-License-Identifier: Apache-2.0

package breaker

import (
	"context"
	"errors"
	"log/slog"
	"os"
	"slices"
	"strconv"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/elliott-davis/lightsout/internal/audit"
	"github.com/elliott-davis/lightsout/internal/contract"
	"github.com/elliott-davis/lightsout/internal/cost"
	"github.com/elliott-davis/lightsout/internal/forge"
	"github.com/elliott-davis/lightsout/internal/gate"
	"github.com/elliott-davis/lightsout/internal/halt"
	"github.com/elliott-davis/lightsout/internal/install"
	"github.com/elliott-davis/lightsout/internal/intake"
	"github.com/elliott-davis/lightsout/internal/runrecord"
	"github.com/elliott-davis/lightsout/internal/specplan"
	"github.com/elliott-davis/lightsout/internal/store"
	"github.com/elliott-davis/lightsout/internal/store/memstore"
)

// The real services satisfy the ports.
var (
	_ Plans = (*intake.Service)(nil)
	_ Spend = (*cost.Meter)(nil)
	_ Halt  = (*halt.Gate)(nil)
)

const (
	testRepo    = forge.RepoID("repo-1")
	testNode    = "PR_node1"
	testFeature = "I_feature1"
	testPlanPR  = "pr-1"
	testNumber  = 7
	headA       = "aaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaa"
	headB       = "bbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbb"
	headC       = "cccccccccccccccccccccccccccccccccccccccc"
	headD       = "dddddddddddddddddddddddddddddddddddddddd"
	headE       = "eeeeeeeeeeeeeeeeeeeeeeeeeeeeeeeeeeeeeeee"
	fixturePath = "../install/testdata/valid.yaml"
)

var epoch = time.Date(2026, 11, 28, 12, 0, 0, 0, time.UTC)

// tripSuffix is the part of the stop and page keys that names the trip: every trip in the rig happens at epoch.
var tripSuffix = ":" + strconv.FormatInt(epoch.UnixMicro(), 10)

func testChange() Change {
	return Change{Repo: testRepo, Node: testNode, Number: testNumber, Feature: testFeature, PlanPR: testPlanPR}
}

// timers are non-default on purpose: nothing may depend on the defaults.
type timers struct{ same, noProgress, factor int }

var testTimers = timers{same: 4, noProgress: 3, factor: 3}

func installWith(t *testing.T, tm timers) *install.Config {
	t.Helper()
	data, err := os.ReadFile(fixturePath)
	if err != nil {
		t.Fatal(err)
	}
	doc := string(data)
	old := "timers:\n  reviewRounds: 3\n  sameGateFailures: 3\n"
	if strings.Count(doc, old) != 1 {
		t.Fatal("the install fixture changed")
	}
	repl := "timers:\n  reviewRounds: 3\n  sameGateFailures: " + strconv.Itoa(tm.same) + "\n"
	if tm.noProgress > 0 {
		repl += "  noProgressIterations: " + strconv.Itoa(tm.noProgress) + "\n"
	}
	if tm.factor > 0 {
		repl += "  spendOverEstimateFactor: " + strconv.Itoa(tm.factor) + "\n"
	}
	cfg, err := install.Parse([]byte(strings.Replace(doc, old, repl, 1)))
	if err != nil {
		t.Fatalf("parse install fixture: %v", err)
	}
	return cfg
}

// ---- decision builders ----

func gref(check string) contract.GateRef {
	return contract.GateRef{ProducerID: "github-app:1", WorkflowID: "123/.github/workflows/ci.yml", WorkflowRevision: "rev-1", CheckID: check}
}

func gkey(check string) contract.GateKey { return gref(check).Key() }

type verdict struct {
	check     string
	mandatory bool
	disp      gate.Disposition
	reason    gate.Reason
	run, att  string
	job       string
	revision  string
	at        time.Time
}

// passing is a pass with no completion time yet: the rig and the stepper stamp it (see stamper), so that a test that
// does not care about times still sees its passes in call order, without any state shared between tests.
func passing(check string) verdict {
	return verdict{check: check, mandatory: true, disp: gate.Pass}
}

// stamper gives the passes of a decision that have no completion time one later than every earlier one it stamped. They
// all lie before the test clock (epoch), which clamps later times. It belongs to one test.
type stamper struct{ n int64 }

func (s *stamper) stamp(d gate.Decision) gate.Decision {
	d.Obligations = slices.Clone(d.Obligations)
	for i := range d.Obligations {
		if o := &d.Obligations[i]; o.Disposition == gate.Pass && o.Completed.IsZero() {
			s.n++
			o.Completed = epoch.Add(-48*time.Hour + time.Duration(s.n)*time.Second)
		}
	}
	return d
}

// passedAt is a pass of ci by the execution run/attempt/job, completed at at.
func passedAt(run, attempt, job string, at time.Time) verdict {
	return verdict{check: "ci", mandatory: true, disp: gate.Pass, run: run, att: attempt, job: job, at: at}
}

// failedAt is a failure of ci by attempt and job of run1, completed at at.
func failedAt(attempt, job string, at time.Time) verdict {
	v := failed("ci", "run1", attempt, job)
	v.at = at
	return v
}

func failed(check, run, attempt, job string) verdict {
	return verdict{check: check, mandatory: true, disp: gate.Blocked, reason: gate.ReasonFailed, run: run, att: attempt, job: job}
}

func pending(check string) verdict {
	return verdict{check: check, mandatory: true, disp: gate.Pending, reason: gate.ReasonPending}
}

func other(r gate.Reason) verdict {
	return verdict{check: "ci", mandatory: true, disp: gate.Blocked, reason: r}
}

func advisory(v verdict) verdict { v.mandatory = false; return v }

// decide builds a decision whose disposition is the worst of the mandatory verdicts.
func decide(head string, vs ...verdict) gate.Decision {
	d := gate.Decision{Target: gate.Target{Forge: "github", Repo: testRepo, PR: testNumber, HeadSHA: head, CandidateSHA: head}, Disposition: gate.Pass}
	rank := map[gate.Disposition]int{gate.Pass: 0, gate.Pending: 1, gate.Blocked: 2, gate.Error: 3}
	for i := range vs {
		v := &vs[i]
		g := gref(v.check)
		if v.revision != "" {
			g.WorkflowRevision = v.revision
		}
		d.Obligations = append(d.Obligations, gate.ObligationResult{
			Gate: g, Name: v.check, Mandatory: v.mandatory, Disposition: v.disp, Reason: v.reason,
			RunID: v.run, RunAttempt: v.att, JobID: v.job, Completed: v.at,
		})
		if v.mandatory && rank[v.disp] > rank[d.Disposition] {
			d.Disposition = v.disp
		}
	}
	return d
}

// ---- fakes ----

type source struct {
	mu  sync.Mutex
	cfg *install.Config
	err error
}

func (s *source) Current(context.Context) (*install.Config, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.cfg, s.err
}

func (s *source) set(cfg *install.Config, err error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.cfg, s.err = cfg, err
}

type fakePlans struct {
	mu    sync.Mutex
	view  intake.PlanView
	err   error
	calls int
}

func (f *fakePlans) Plan(context.Context, string) (intake.PlanView, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.calls++
	return f.view, f.err
}

func (f *fakePlans) set(v intake.PlanView, err error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.view, f.err = v, err
}

func (f *fakePlans) count() int {
	f.mu.Lock()
	defer f.mu.Unlock()
	return f.calls
}

type fakeSpend struct {
	mu     sync.Mutex
	totals runrecord.Totals
	err    error
	calls  int
}

func (f *fakeSpend) Feature(context.Context, string) (runrecord.Totals, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.calls++
	return f.totals, f.err
}

func (f *fakeSpend) set(t runrecord.Totals, err error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.totals, f.err = t, err
}

func (f *fakeSpend) count() int {
	f.mu.Lock()
	defer f.mu.Unlock()
	return f.calls
}

type fakeHalt struct {
	mu     sync.Mutex
	halted bool
	err    error
}

func (f *fakeHalt) HaltedNow(context.Context) (bool, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	return f.halted, f.err
}

func (f *fakeHalt) set(halted bool, err error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.halted, f.err = halted, err
}

// fakePager records calls, fails the first failN, and delivers once per key.
type fakePager struct {
	mu        sync.Mutex
	calls     []Page
	delivered map[string]Page
	failN     int
}

func (f *fakePager) Page(_ context.Context, p Page) error {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.calls = append(f.calls, p)
	if f.failN > 0 {
		f.failN--
		return errors.New("pager down")
	}
	if f.delivered == nil {
		f.delivered = map[string]Page{}
	}
	f.delivered[p.Key] = p
	return nil
}

func (f *fakePager) snapshot() (calls []Page, delivered int) {
	f.mu.Lock()
	defer f.mu.Unlock()
	return append([]Page(nil), f.calls...), len(f.delivered)
}

type fakeStopper struct {
	mu        sync.Mutex
	calls     []StopRequest
	delivered map[string]StopRequest
	failN     int
}

func (f *fakeStopper) StopChange(_ context.Context, r StopRequest) error {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.calls = append(f.calls, r)
	if f.failN > 0 {
		f.failN--
		return errors.New("stopper down")
	}
	if f.delivered == nil {
		f.delivered = map[string]StopRequest{}
	}
	f.delivered[r.Key] = r
	return nil
}

func (f *fakeStopper) snapshot() (calls []StopRequest, delivered int) {
	f.mu.Lock()
	defer f.mu.Unlock()
	return append([]StopRequest(nil), f.calls...), len(f.delivered)
}

// ---- the rig ----

type rig struct {
	t       *testing.T
	st      store.Store
	b       *Breaker
	inst    *source
	plans   *fakePlans
	spend   *fakeSpend
	halt    *fakeHalt
	pager   *fakePager
	stopper *fakeStopper
	change  Change

	// seqMu guards head and seq, which number the heads observe sends: a new head is the next generation.
	seqMu sync.Mutex
	head  string
	seq   uint64
	clock stamper
}

func goodPlan() intake.PlanView {
	return intake.PlanView{
		Node: testFeature, Repo: testRepo, Number: 1, Revision: "plan-rev-1", Plan: &specplan.Plan{}, Standing: true,
		Bindings: []intake.Binding{{PR: testPlanPR, Change: testNode, Number: testNumber}},
		Estimate: specplan.Estimate{Tokens: 1000, GPUSeconds: 100, CIMinutes: 10},
	}
}

func newRig(t *testing.T, tm timers) *rig {
	t.Helper()
	return newRigOn(t, tm, func(t *testing.T) store.Store {
		t.Helper()
		st, err := memstore.New(func() time.Time { return epoch })
		if err != nil {
			t.Fatal(err)
		}
		t.Cleanup(func() { _ = st.Close() })
		return st
	})
}

func newRigOn(t *testing.T, tm timers, mk func(*testing.T) store.Store) *rig {
	t.Helper()
	r := &rig{
		t: t, st: mk(t), inst: &source{cfg: installWith(t, tm)}, plans: &fakePlans{view: goodPlan()}, spend: &fakeSpend{},
		halt: &fakeHalt{}, pager: &fakePager{}, stopper: &fakeStopper{}, change: testChange(),
	}
	b, err := New(Deps{
		Store: r.st, Install: r.inst, Plans: r.plans, Spend: r.spend, Halt: r.halt, Pager: r.pager, Stopper: r.stopper,
		Clock: func() time.Time { return epoch }, Logger: slog.New(slog.DiscardHandler), Identity: "lightsout-breaker", BuildVersion: "test-1",
	})
	if err != nil {
		t.Fatal(err)
	}
	r.b = b
	return r
}

func (r *rig) observe(d gate.Decision) (Status, error) {
	r.t.Helper()
	r.seqMu.Lock()
	if d.HeadSHA != r.head {
		r.head = d.HeadSHA
		r.seq++
	}
	seq := r.seq
	r.seqMu.Unlock()
	return r.observeSeq(seq, d)
}

func (r *rig) observeSeq(seq uint64, d gate.Decision) (Status, error) {
	r.t.Helper()
	r.seqMu.Lock()
	d = r.clock.stamp(d)
	r.seqMu.Unlock()
	return r.b.Observe(r.t.Context(), Observation{Change: r.change, Gate: d, HeadSeq: seq})
}

func (r *rig) mustObserve(d gate.Decision) Status {
	r.t.Helper()
	st, err := r.observe(d)
	if err != nil {
		r.t.Fatalf("Observe: %v", err)
	}
	return st
}

func (r *rig) status() Status {
	r.t.Helper()
	st, err := r.b.Status(r.t.Context(), r.change)
	if err != nil {
		r.t.Fatalf("Status: %v", err)
	}
	return st
}

// audits are the breaker's audit entries.
func (r *rig) audits() []audit.Entry {
	r.t.Helper()
	es, err := r.st.Decisions().Read(r.t.Context(), 1, 1000)
	if err != nil {
		r.t.Fatal(err)
	}
	var out []audit.Entry
	for i := range es {
		if strings.HasPrefix(es[i].Target, "breaker-") {
			out = append(out, es[i])
		}
	}
	return out
}

func (r *rig) auditsOf(target string) []audit.Entry {
	r.t.Helper()
	var out []audit.Entry
	all := r.audits()
	for i := range all {
		if all[i].Target == target {
			out = append(out, all[i])
		}
	}
	return out
}

func (r *rig) rowCount() int {
	r.t.Helper()
	n := 0
	err := r.st.Tx(r.t.Context(), func(ctx context.Context, tx store.Txn) error {
		if _, err := tx.Get(ctx, store.KindBreaker, rowID(r.change.Repo, r.change.Node)); err == nil {
			n = 1
		} else if !errors.Is(err, store.ErrNotFound) {
			return err
		}
		return nil
	})
	if err != nil {
		r.t.Fatal(err)
	}
	return n
}

func forgeRepo(s string) forge.RepoID { return forge.RepoID(s) }
