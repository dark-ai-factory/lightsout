// Copyright 2026 The Lightsout Authors
// SPDX-License-Identifier: Apache-2.0

package holdouttest

import (
	"context"
	"errors"
	"fmt"
	"strings"
	"testing"

	"github.com/elliott-davis/lightsout/internal/audit"
	"github.com/elliott-davis/lightsout/internal/holdout"
)

const (
	targetPropose       = "holdout.propose"
	targetReview        = "holdout.review"
	targetIssueGrant    = "holdout.issue-grant"
	targetOpen          = "holdout.open"
	targetRead          = "holdout.read"
	targetAbandoned     = "holdout.abandoned"
	targetLeakCheck     = "holdout.leak-check"
	targetRunResultFull = "holdout.run-result"

	outcomeOK      = "ok"
	outcomeRefused = "refused"
)

// lyingBackend reports every run ID and assignment as free, so the Store's own checks pass and only the commit can
// notice a conflict. Its transaction keeps the backend's capabilities.
type lyingBackend struct{ holdout.Backend }

func (b lyingBackend) Update(ctx context.Context, s holdout.SuiteID, fn func(*holdout.State, holdout.WriteTx) error) error {
	hooks := txHooks{
		runSuite: func(string) (holdout.SuiteID, bool) { return holdout.SuiteID{}, false },
		bound:    func(string) bool { return false },
	}
	return b.Backend.Update(ctx, s, func(st *holdout.State, tx holdout.WriteTx) error {
		return fn(st, wrapTx(tx, hooks))
	})
}

// stagedAuditPairsWithState checks that a committed write has exactly its success entries and a refused or failed
// write has none (NFR-4, INT-6): the audit trail and the state commit or roll back together.
func (s scenarios) stagedAuditPairsWithState(t *testing.T) { // NFR-4, INT-6
	t.Parallel()
	e := newEnv(t, s.nb)
	for _, problem := range checkStagedAudit(e, s.nb) {
		t.Error(problem)
	}
}

// stagedProbe counts the audit entries each call adds, keyed by "target outcome".
type stagedProbe struct {
	e        *env
	problems []string
}

func (p *stagedProbe) problemf(format string, args ...any) {
	p.problems = append(p.problems, fmt.Sprintf(format, args...))
}

// added runs call and returns the entries it added to the chains, keyed by target and outcome, plus the new entries.
func (p *stagedProbe) added(call func()) (map[string]int, []audit.Entry) {
	p.e.t.Helper()
	before := countByKey(p.e.entries())
	call()
	all := p.e.entries()
	n := map[string]int{}
	var fresh []audit.Entry
	seen := map[string]int{}
	for i := range all {
		k := all[i].Target + " " + all[i].Outcome
		seen[k]++
		if seen[k] > before[k] {
			n[k]++
			fresh = append(fresh, all[i])
		}
	}
	return n, fresh
}

func countByKey(entries []audit.Entry) map[string]int {
	out := map[string]int{}
	for i := range entries {
		out[entries[i].Target+" "+entries[i].Outcome]++
	}
	return out
}

func okTotal(n map[string]int) int {
	total := 0
	for k, v := range n {
		if strings.HasSuffix(k, " "+outcomeOK) {
			total += v
		}
	}
	return total
}

// wantOneOK records a problem unless added holds exactly one ok entry, for target.
func (p *stagedProbe) wantOneOK(what, target string, added map[string]int) {
	if got := added[target+" "+outcomeOK]; got != 1 || okTotal(added) != 1 {
		p.problemf("%s: added ok entries %v, want exactly one %s", what, added, target)
	}
}

// wantNoOK records a problem when added holds any ok entry.
func (p *stagedProbe) wantNoOK(what string, added map[string]int) {
	if n := okTotal(added); n != 0 {
		p.problemf("%s: added %d ok entries %v, want none", what, n, added)
	}
}

// checkStagedAudit runs the staged-audit cases over e's backend and returns the problems it found.
func checkStagedAudit(e *env, _ NewBackend) []string {
	e.t.Helper()
	p := &stagedProbe{e: e}
	first := p.committedWrites()
	p.backendReadFault()
	p.auditFailure(first)
	// The commit-time failure only exists for a transaction that commits its entries with the state; memholdout
	// flushes its entries before its own checks, a documented residual, and skips this case. The backend declares
	// which kind it is, and the probe must agree, so a wrong declaration cannot skip the case unnoticed.
	audits := txAudits(e.t, e.raw)
	if audits != e.b.TxAuditor {
		p.problemf("backend declares TxAuditor=%t but its write transaction is an Auditor: %t", e.b.TxAuditor, audits)
	}
	if audits {
		p.commitTimeConflict()
	} else {
		e.t.Log("the backend's write transaction is not an Auditor: the commit-time failure case does not apply")
	}
	return p.problems
}

// committedWrites covers (a) and (b): committed writes have exactly one success entry each and a visible state, and a
// refused write has none. It returns the active revision.
func (p *stagedProbe) committedWrites() holdout.Revision {
	e, ctx := p.e, p.e.ctx()
	var first holdout.Revision
	added, _ := p.added(func() { first = e.propose(bundle("", intentV1)) })
	p.wantOneOK("propose", targetPropose, added)

	var rerr error
	added, _ = p.added(func() { rerr = e.review(credRevSamePrincipal, first, intentV1) })
	if !errors.Is(rerr, holdout.ErrNotIndependent) {
		p.problemf("review by the author's principal: %v, want ErrNotIndependent", rerr)
	}
	p.wantNoOK("refused review", added)
	if got := added[targetReview+" "+outcomeRefused]; got != 1 {
		p.problemf("refused review: added %v, want exactly one %s refused entry", added, targetReview)
	}
	p.wantStatus("after the refused review", first, holdout.StatusProposed)

	added, _ = p.added(func() { rerr = e.review(credReviewer, first, intentV1) })
	if rerr != nil {
		p.problemf("review: %v", rerr)
	}
	p.wantOneOK("review", targetReview, added)
	p.wantStatus("after the review", first, holdout.StatusActive)

	var gerr error
	added, _ = p.added(func() { _, gerr = e.store.IssueGrant(ctx, credScheduler, runRecord(first, run1, asg1)) })
	if gerr != nil {
		p.problemf("issue grant %s: %v", run1, gerr)
	}
	p.wantOneOK("issue grant", targetIssueGrant, added)
	p.wantRunOwner("after the grant", run1, suite)
	return first
}

func (p *stagedProbe) wantStatus(when string, rev holdout.Revision, want holdout.Status) {
	p.e.t.Helper()
	if v, err := p.e.store.Read(p.e.ctx(), "qe", suite, rev); err != nil || v.Status != want {
		p.problemf("%s: status %q, err %v, want %s", when, v.Status, err, want)
	}
}

// wantRunOwner records a problem unless the backend says suite owns the run; a zero suite means no owner.
func (p *stagedProbe) wantRunOwner(when, runID string, want holdout.SuiteID) {
	p.e.t.Helper()
	got, ok, err := p.e.raw.SuiteOfRun(p.e.ctx(), runID)
	if err != nil || (ok && got != want) || (!ok && want != (holdout.SuiteID{})) {
		p.problemf("%s: SuiteOfRun(%s) = %v, %v, %v, want %v", when, runID, got, ok, err, want)
	}
}

// backendReadFault covers (d): Open fails after the Store read the grant, because the blobs are missing.
func (p *stagedProbe) backendReadFault() {
	e := p.e
	missing := e.faultStore(faultBackend{Backend: e.backend, files: func(holdout.Revision, []holdout.File, bool) ([]holdout.File, bool) {
		return nil, false
	}})
	var oerr error
	added, fresh := p.added(func() { _, oerr = missing.Open(e.ctx(), credRunnerA, run1, 1) })
	if oerr == nil {
		p.problemf("open with a missing blob succeeded")
	}
	p.wantNoOK("open with a missing blob", added)
	if !slicesContainsTarget(fresh, targetOpen) {
		p.problemf("open with a missing blob: no %s entry of any other outcome, added %v", targetOpen, added)
	}
	if res, err := e.store.RunResult(e.ctx(), credScheduler, run1); err != nil || len(res.Attempts) != 1 || res.Attempts[0].Opened {
		p.problemf("after the failed open: attempt 1 is opened or unreadable (%+v, %v)", res.Attempts, err)
	}
}

// auditFailure covers (c): a grant whose audit append fails is neither stored nor audited, and can be issued again.
func (p *stagedProbe) auditFailure(rev holdout.Revision) {
	e, ctx := p.e, p.e.ctx()
	var gerr error
	e.audit.fail.Store(true)
	added, fresh := p.added(func() { _, gerr = e.store.IssueGrant(ctx, credScheduler, runRecord(rev, run2, asg2)) })
	e.audit.fail.Store(false)
	if !errors.Is(gerr, holdout.ErrAudit) {
		p.problemf("issue grant with a failing audit log: %v, want ErrAudit", gerr)
	}
	for i := range fresh {
		if fresh[i].Target == targetIssueGrant && fresh[i].Outcome == outcomeOK && strings.Contains(fmt.Sprintf("%+v", fresh[i]), run2) {
			p.problemf("an ok issue-grant entry names %s although the grant failed", run2)
		}
	}
	p.wantNoOK("issue grant with a failing audit log", added)
	p.wantRunOwner("after the failed grant", run2, holdout.SuiteID{})
	if _, err := e.store.IssueGrant(ctx, credScheduler, runRecord(rev, run2, asg2)); err != nil {
		p.problemf("issue grant %s again: %v", run2, err)
	}
}

// commitTimeConflict covers (e): suite 7 owns run-1, and a store over a backend that reports every run ID as free
// asks suite 8 for it. Only the commit can refuse, and the entry staged with the state must go with it.
func (p *stagedProbe) commitTimeConflict() {
	e := p.e
	rev8 := e.approveIn(suite8, credQE8, credReviewer8)
	liar := e.storeOn(e.wrap(lyingBackend{Backend: e.backend}))
	rr := runRecord(rev8, run1, "asg-e")
	rr.Suite = suite8
	var gerr error
	added, fresh := p.added(func() { _, gerr = liar.IssueGrant(e.ctx(), credScheduler, rr) })
	if !errors.Is(gerr, holdout.ErrConflict) {
		p.problemf("issue grant over a stolen run ID: %v, want ErrConflict", gerr)
	}
	refused := 0
	for i := range fresh {
		en := &fresh[i]
		if en.Target != targetIssueGrant || en.Subject.ID != NodeOf(suite8) {
			continue
		}
		switch {
		case en.Outcome == outcomeOK:
			p.problemf("an ok issue-grant entry names suite 8 although its commit failed: %+v", *en)
		case en.Outcome == outcomeRefused && en.Attrs["reason"] == "conflict":
			refused++
		}
	}
	if refused != 1 {
		p.problemf("refused conflict entries for suite 8 = %d, want exactly one (added %v)", refused, added)
	}
	p.wantRunOwner("after the conflicting commit", run1, suite)
}

func slicesContainsTarget(entries []audit.Entry, target string) bool {
	for i := range entries {
		if entries[i].Target == target {
			return true
		}
	}
	return false
}
