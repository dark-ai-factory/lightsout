// Copyright 2026 The Lightsout Authors
// SPDX-License-Identifier: Apache-2.0

package holdouttest

import (
	"context"
	"maps"
	"slices"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/google/go-cmp/cmp"

	"github.com/elliott-davis/lightsout/internal/audit"
	"github.com/elliott-davis/lightsout/internal/holdout"
	"github.com/elliott-davis/lightsout/internal/store"
)

// flushProbe watches one probed Store and checks the backend contract's rule that the flush of the buffered audit
// entries is the last step of a write function (NFR-4, INT-6): after the first audit append inside the function
// there is no more I/O (backend transaction, intent source, limits, halt state, verifier) and no change to the
// state. A backend may stage the records and a later step could then fail after the Store believed the write
// done, or a later change to the state could pair a different state with the entry. The probe is for sequential
// calls: it tracks one function at a time.
type flushProbe struct {
	mu       sync.Mutex
	cur      *holdout.State
	inFn     bool
	flushed  bool
	snapshot holdout.State
	targets  map[string]bool // flushed by the function being watched
	calls    [][]string
	problems []string
}

func newFlushProbe() *flushProbe { return &flushProbe{} }

// begin starts watching one write function, which works on st.
func (p *flushProbe) begin(st *holdout.State) {
	p.mu.Lock()
	defer p.mu.Unlock()
	p.cur, p.inFn, p.flushed, p.snapshot, p.targets = st, true, false, holdout.State{}, map[string]bool{}
}

// end stops watching the function. If it flushed, the state it leaves must equal the state at the first flush.
func (p *flushProbe) end(st *holdout.State) {
	p.mu.Lock()
	defer p.mu.Unlock()
	if p.inFn && p.flushed {
		if diff := cmp.Diff(p.snapshot, st.Clone()); diff != "" {
			p.problems = append(p.problems, "the state changed after the flush (-at flush +at end):\n"+diff)
		}
	}
	if p.inFn {
		p.calls = append(p.calls, slices.Sorted(maps.Keys(p.targets)))
	}
	p.cur, p.inFn, p.flushed, p.targets = nil, false, false, nil
}

// flush records an audit append inside the function. The first one snapshots the state.
func (p *flushProbe) flush(target string) {
	p.mu.Lock()
	defer p.mu.Unlock()
	if !p.inFn {
		return
	}
	if !p.flushed {
		p.flushed = true
		p.snapshot = p.cur.Clone()
	}
	p.targets[target] = true
}

// event records a use of an I/O collaborator inside the function. After the flush it is a problem.
func (p *flushProbe) event(what string) {
	p.mu.Lock()
	defer p.mu.Unlock()
	if p.inFn && p.flushed {
		p.problems = append(p.problems, what+" after the flush")
	}
}

// txEvent is the observe hook of a probed transaction. Append is the flush itself and is seen by the append hook,
// which knows the record's target.
func (p *flushProbe) txEvent(method string) {
	if method == "Append" {
		return
	}
	p.event("WriteTx." + method)
}

func (p *flushProbe) txHooks() txHooks {
	return txHooks{
		observe: p.txEvent,
		append: func(ctx context.Context, r audit.Record, next func(context.Context, audit.Record) (audit.Entry, error)) (audit.Entry, error) {
			p.flush(r.Target)
			return next(ctx, r)
		},
	}
}

// seen returns the problems found so far.
func (p *flushProbe) seen() []string {
	p.mu.Lock()
	defer p.mu.Unlock()
	return slices.Clone(p.problems)
}

// takeCalls returns, for each write function that ran since the last call, the targets it flushed, and clears the
// log. A scenario calls it after each Store operation, so the result holds only that operation's functions.
func (p *flushProbe) takeCalls() [][]string {
	p.mu.Lock()
	defer p.mu.Unlock()
	calls := p.calls
	p.calls = nil
	return calls
}

// flushLastBackend probes the write functions of the backend it wraps. View and SuiteOfRun pass through.
type flushLastBackend struct {
	holdout.Backend
	p *flushProbe
}

func (b flushLastBackend) Update(ctx context.Context, s holdout.SuiteID, fn func(*holdout.State, holdout.WriteTx) error) error {
	return b.Backend.Update(ctx, s, func(st *holdout.State, tx holdout.WriteTx) error {
		b.p.begin(st)
		err := fn(st, wrapTx(tx, b.p.txHooks()))
		b.p.end(st)
		return err
	})
}

// probeAuditor sees appends to the configured auditor. Inside a function that is a flush: a backend whose
// transaction is not an Auditor takes the success entries there.
type probeAuditor struct {
	inner holdout.Auditor
	p     *flushProbe
}

func (a probeAuditor) Append(ctx context.Context, r audit.Record) (audit.Entry, error) {
	a.p.flush(r.Target)
	return a.inner.Append(ctx, r)
}

type probeIntents struct {
	inner holdout.IntentSource
	p     *flushProbe
}

func (i probeIntents) Current(ctx context.Context, s holdout.SuiteID) (holdout.IntentState, error) {
	i.p.event("IntentSource.Current")
	return i.inner.Current(ctx, s)
}

type probeIssues struct {
	inner holdout.IssueNodes
	p     *flushProbe
}

func (i probeIssues) IssueNode(ctx context.Context, s holdout.SuiteID) (string, bool, error) {
	i.p.event("IssueNodes.IssueNode")
	return i.inner.IssueNode(ctx, s)
}

type probeLimits struct {
	inner holdout.RevisionLimits
	p     *flushProbe
}

func (l probeLimits) Limit(ctx context.Context, s holdout.SuiteID) (int, error) {
	l.p.event("RevisionLimits.Limit")
	return l.inner.Limit(ctx, s)
}

type probeHalt struct {
	inner holdout.HaltState
	p     *flushProbe
}

func (h probeHalt) HaltedShared(ctx context.Context, r store.SharedReader) (bool, error) {
	h.p.event("HaltState.HaltedShared")
	return h.inner.HaltedShared(ctx, r)
}

func (h probeHalt) HaltedNow(ctx context.Context) (bool, error) {
	h.p.event("HaltState.HaltedNow")
	return h.inner.HaltedNow(ctx)
}

type probeVerifier struct {
	inner holdout.Verifier
	p     *flushProbe
}

func (v probeVerifier) Verify(ctx context.Context, c holdout.Credential) (holdout.Workload, error) {
	v.p.event("Verifier.Verify")
	return v.inner.Verify(ctx, c)
}

// wrapConfig puts the probe in front of every collaborator of c.
func (p *flushProbe) wrapConfig(c *holdout.Config) {
	c.Audit = probeAuditor{inner: c.Audit, p: p}
	c.Intents = probeIntents{inner: c.Intents, p: p}
	c.Issues = probeIssues{inner: c.Issues, p: p}
	c.Limits = probeLimits{inner: c.Limits, p: p}
	c.Halt = probeHalt{inner: c.Halt, p: p}
	c.Verifier = probeVerifier{inner: c.Verifier, p: p}
}

// probedStore returns a Store over e's collaborators whose every write function the probe watches.
func (e *env) probedStore(p *flushProbe) *holdout.Store {
	return e.storeWith(e.wrap(flushLastBackend{Backend: e.top, p: p}), p.wrapConfig)
}

// flushIsTheLastStepOfEveryWrite drives every Store operation that writes through the shared run helpers, and
// checks that each one flushes its audit entries as the last step of the backend function (NFR-4, INT-6): no I/O
// and no state change after the first audit append. After each Store call it also requires that call's own
// success target(s) to have been flushed by at least one of the write functions that call ran (a call may run a
// View and an Update). A function of another call does not count, so a call that silently flushed nothing cannot
// pass on the strength of an earlier one.
func (s scenarios) flushIsTheLastStepOfEveryWrite(t *testing.T) { // NFR-4, INT-6
	t.Parallel()
	e := newEnv(t, s.nb)
	p := newFlushProbe()
	ps := e.probedStore(p)
	ctx := e.ctx()
	must := func(what string, err error) {
		t.Helper()
		if err != nil {
			t.Fatalf("%s: %v", what, err)
		}
	}
	// flushed requires every target to have been flushed by a write function of the Store call just made.
	flushed := func(what string, targets ...string) {
		t.Helper()
		if missing := missingTargets(p.takeCalls(), targets); len(missing) > 0 {
			t.Errorf("%s: no write function flushed %s", what, strings.Join(missing, ", "))
		}
	}
	const (
		runner3 holdout.Credential = "runner:asg-3"
		runner4 holdout.Credential = "runner:asg-4"
	)

	// Propose, then reject it, then propose another and approve it: both review paths.
	first, err := ps.Propose(ctx, "qe", bundle("", intentV1))
	must("propose", err)
	flushed("propose", targetPropose)
	_, err = ps.Review(ctx, credReviewer, holdout.ReviewRequest{
		Suite: suite, Revision: first, IntentRevision: intentV1, Verdict: holdout.VerdictReject,
		Mismatched: []string{sc1}, Reason: "coverage gap",
	})
	must("review reject", err)
	flushed("review reject", targetReview)
	b2 := bundle("", intentV1)
	b2.Files[0].Bytes = []byte("package b // second " + secret)
	rev, err := ps.Propose(ctx, "qe", b2)
	must("propose again", err)
	flushed("propose again", targetPropose)
	_, err = ps.Review(ctx, credReviewer, holdout.ReviewRequest{Suite: suite, Revision: rev, IntentRevision: intentV1, Verdict: holdout.VerdictApprove})
	must("review approve", err)
	flushed("review approve", targetReview)
	must("attest coverage", ps.AttestCoverage(ctx, credReviewer, holdout.CoverageRequest{Suite: suite, Revision: rev}))
	flushed("attest coverage", "holdout.attest-coverage")

	grant := func(runID, asg string) {
		t.Helper()
		_, gerr := ps.IssueGrant(ctx, credScheduler, runRecord(rev, runID, asg))
		must("issue grant "+runID, gerr)
		flushed("issue grant "+runID, targetIssueGrant)
	}

	// A passed run: open, then record the outcome.
	grant(run1, asg1)
	_, err = ps.Open(ctx, credRunnerA, run1, 1)
	must("open", err)
	flushed("open", targetOpen)
	must("record outcome", ps.RecordOutcome(ctx, credRunnerA, run1, 1, holdout.Outcome{Passed: true}))
	flushed("record outcome", "holdout.record-outcome")

	// A pins mismatch releases the attempt in the same write (the release path).
	grant(run2, asg2)
	bad := jobPinsOf(runRecord(rev, run2, asg2))
	bad.SwitchKey = "other-feature"
	if _, err = ps.OpenPinned(ctx, credRunnerB, run2, 1, bad); err != holdout.ErrDenied { //nolint:errorlint // identity is the point: the bare sentinel
		t.Fatalf("open pinned with bad pins = %v, want the bare ErrDenied", err)
	}
	flushed("open pinned with bad pins", "holdout.released")

	// An opened attempt the runner releases.
	grant("run-3", "asg-3")
	_, err = ps.Open(ctx, runner3, "run-3", 1)
	must("open run-3", err)
	flushed("open run-3", targetOpen)
	must("release attempt", ps.ReleaseAttempt(ctx, runner3, "run-3", 1, holdout.ReleaseFenced))
	flushed("release attempt", "holdout.release-attempt")

	// An opened attempt nobody reports on: settled once its report deadline has passed, which abandons it.
	grant("run-4", "asg-4")
	_, err = ps.Open(ctx, runner4, "run-4", 1)
	must("open run-4", err)
	flushed("open run-4", targetOpen)
	*e.now = e.now.Add(time.Hour)
	_, err = ps.SettleRun(ctx, credScheduler, "run-4")
	must("settle run", err)
	flushed("settle run", "holdout.settle-run", targetAbandoned)

	for _, problem := range p.seen() {
		t.Error(problem)
	}
}

// missingTargets returns the wanted targets that no function of calls flushed.
func missingTargets(calls [][]string, want []string) []string {
	return slices.DeleteFunc(slices.Clone(want), func(w string) bool {
		return slices.ContainsFunc(calls, func(c []string) bool { return slices.Contains(c, w) })
	})
}
