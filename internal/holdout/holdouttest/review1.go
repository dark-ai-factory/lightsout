// Copyright 2026 The Lightsout Authors
// SPDX-License-Identifier: Apache-2.0

package holdouttest

import (
	"context"
	"errors"
	"fmt"
	"slices"
	"strconv"
	"strings"
	"sync"
	"testing"
	"time"
	"unicode/utf8"

	"github.com/google/go-cmp/cmp"

	"github.com/elliott-davis/lightsout/internal/audit"
	"github.com/elliott-davis/lightsout/internal/holdout"
)

// failRun grants, opens and records a failure for SC-1.
func (e *env) failRun(rev holdout.Revision, runID, asg string, cred holdout.Credential) {
	e.t.Helper()
	g := e.grant(rev, runID, asg)
	if _, err := e.store.Open(e.ctx(), cred, runID, g.Attempt); err != nil {
		e.t.Fatalf("open: %v", err)
	}
	if err := e.store.RecordOutcome(e.ctx(), cred, runID, g.Attempt, failOut([]string{sc1})); err != nil {
		e.t.Fatalf("record: %v", err)
	}
}

func (e *env) successor(parent holdout.Revision, content string) holdout.Bundle {
	return e.successor2(parent, intentV1, content)
}

func (e *env) successor2(parent holdout.Revision, intent, content string) holdout.Bundle {
	b := bundle(parent, intent)
	b.Files[0].Bytes = []byte(content)
	return b
}

func (e *env) reject(rev holdout.Revision) {
	e.t.Helper()
	_, err := e.store.Review(e.ctx(), credReviewer, holdout.ReviewRequest{
		Suite: suite, Revision: rev, IntentRevision: intentV1, Verdict: holdout.VerdictReject,
		Mismatched: []string{sc1}, Reason: "unblock",
	})
	if err != nil {
		e.t.Fatal(err)
	}
}

// Freeze bypass 1 (item 1): a plain successor proposed before the failure must not be approved after it.
func (s scenarios) freezeBypassPreProposedSuccessor(t *testing.T) { // INT-9, PIP-15
	t.Parallel()
	e := newEnv(t, s.nb)
	a := e.active()
	// The attempt is granted and opened before the proposal (a proposed head takes no new grant), and fails after it.
	g := e.grant(a, run1, asg1)
	if _, err := e.store.Open(e.ctx(), credRunnerA, run1, g.Attempt); err != nil {
		t.Fatalf("open: %v", err)
	}
	b := e.propose(e.successor(a, "weakened assertion"))
	if err := e.store.RecordOutcome(e.ctx(), credRunnerA, run1, g.Attempt, failOut([]string{sc1})); err != nil {
		t.Fatalf("record: %v", err)
	}

	if err := e.review(credReviewer, b, intentV1); !errors.Is(err, holdout.ErrFrozen) {
		t.Fatalf("approve plain successor of frozen revision: %v, want ErrFrozen", err)
	}
	rb, _ := e.store.Read(e.ctx(), "qe", suite, b)
	if rb.Status != holdout.StatusProposed {
		t.Fatalf("successor status %q", rb.Status)
	}
	// The way out: reject the stuck proposal, then a correction citing the failed run.
	e.reject(b)
	corr := e.successor(a, "corrected")
	corr.Correction = &holdout.Correction{Replaces: a, FailedRun: run1, Reason: reasonAssertionWrong}
	c := e.propose(corr)
	if err := e.review(credReviewer, c, intentV1); err != nil {
		t.Fatalf("approve correction: %v", err)
	}
}

// A correction proposed against an unfrozen parent and approved later is also refused if its citation no longer
// holds: the gate re-runs failedRunRecorded at approval.
func (s scenarios) freezeBypassFailureAfterSupersedeAttempt(t *testing.T) { // INT-9, PIP-15
	t.Parallel()
	e := newEnv(t, s.nb)
	a := e.active()
	e.grant(a, run1, asg1)
	if _, err := e.store.Open(e.ctx(), credRunnerA, run1, 1); err != nil {
		t.Fatal(err)
	}
	b := e.propose(e.successor(a, "weakened"))
	// The opened attempt could still fail, so the successor cannot be approved yet.
	if err := e.review(credReviewer, b, intentV1); !errors.Is(err, holdout.ErrState) {
		t.Fatalf("approve while an attempt is in flight: %v, want ErrState", err)
	}
	if err := e.store.RecordOutcome(e.ctx(), credRunnerA, run1, 1, failOut([]string{sc1})); err != nil {
		t.Fatal(err)
	}
	if err := e.review(credReviewer, b, intentV1); !errors.Is(err, holdout.ErrFrozen) {
		t.Fatalf("approve after the failure: %v, want ErrFrozen", err)
	}
	ra, _ := e.store.Read(e.ctx(), "qe", suite, a)
	if ra.Status != holdout.StatusFrozen {
		t.Fatalf("a status %q", ra.Status)
	}
}

// The wedge: a runner opens an attempt and dies. The attempt blocks a successor until its report deadline, then it
// is abandoned, audited once, and no longer blocks.
func (s scenarios) wedgedAttemptUnblocksAfterReportDeadline(t *testing.T) { // INT-9, PIP-15
	t.Parallel()
	e := newEnv(t, s.nb)
	a := e.active()
	e.grant(a, run1, asg1)
	if _, err := e.store.Open(e.ctx(), credRunnerA, run1, 1); err != nil {
		t.Fatal(err)
	}
	e.intents.set(approved(intentV2)) // the revision is stale, so no new grant can be issued to replace the runner
	next := e.propose(e.successor2(a, intentV2, "for the new intent"))
	if err := e.review(credReviewer, next, intentV2); !errors.Is(err, holdout.ErrState) {
		t.Fatalf("while the attempt could still report: %v", err)
	}
	*e.now = e.now.Add(29 * time.Minute)
	if err := e.review(credReviewer, next, intentV2); !errors.Is(err, holdout.ErrState) {
		t.Fatalf("just before the deadline: %v", err)
	}
	*e.now = e.now.Add(time.Minute) // exactly at ReportBy
	if err := e.review(credReviewer, next, intentV2); err != nil {
		t.Fatalf("after the deadline: %v", err)
	}
	n := 0
	allEntries := e.entries()
	for i := range allEntries {
		en := &allEntries[i]
		if en.Target == targetAbandoned {
			n++
		}
	}
	if n != 1 {
		t.Errorf("%d abandoned audit entries, want 1", n)
	}
}

// A fenced attempt's failure still lands and freezes the revision; it cannot report a pass; and nothing is reported
// after the deadline.
func (s scenarios) fencedAttemptMayStillReportAFailure(t *testing.T) { // INT-9, PIP-15
	t.Parallel()
	e := newEnv(t, s.nb)
	a := e.active()
	e.grant(a, run1, asg1)
	if _, err := e.store.Open(e.ctx(), credRunnerA, run1, 1); err != nil {
		t.Fatal(err)
	}
	e.grant(a, run1, asg2) // fences attempt 1, which is still opened
	next := e.propose(e.successor(a, "weakened"))
	if err := e.review(credReviewer, next, intentV1); !errors.Is(err, holdout.ErrState) {
		t.Fatalf("fencing must not unblock: %v", err)
	}
	if err := e.store.RecordOutcome(e.ctx(), credRunnerA, run1, 1, holdout.Outcome{Passed: true}); !errors.Is(err, holdout.ErrDenied) {
		t.Fatalf("fenced pass: %v", err)
	}
	if err := e.store.RecordOutcome(e.ctx(), credRunnerA, run1, 1, failOut([]string{sc1})); err != nil {
		t.Fatalf("fenced failure: %v", err)
	}
	if err := e.review(credReviewer, next, intentV1); !errors.Is(err, holdout.ErrFrozen) {
		t.Fatalf("approve after the fenced failure: %v, want ErrFrozen", err)
	}
	if ra, _ := e.store.Read(e.ctx(), "qe", suite, a); ra.Status != holdout.StatusFrozen {
		t.Fatalf("status %q", ra.Status)
	}
	txt := e.auditText()
	if !strings.Contains(txt, "fenced-pass") {
		t.Error("fenced pass reason not audited")
	}
}

func (s scenarios) lateOutcomeRefused(t *testing.T) { // PIP-15
	t.Parallel()
	e := newEnv(t, s.nb)
	a := e.active()
	e.grant(a, run1, asg1)
	if _, err := e.store.Open(e.ctx(), credRunnerA, run1, 1); err != nil {
		t.Fatal(err)
	}
	*e.now = e.now.Add(30 * time.Minute) // exactly the report deadline
	if err := e.store.RecordOutcome(e.ctx(), credRunnerA, run1, 1, failOut([]string{sc1})); !errors.Is(err, holdout.ErrDenied) {
		t.Fatalf("late failure: %v", err)
	}
	if !strings.Contains(e.auditText(), reasonLate) {
		t.Error("late reason not audited")
	}
	next := e.propose(e.successor(a, "next"))
	if err := e.review(credReviewer, next, intentV1); err != nil {
		t.Fatalf("an abandoned attempt blocks nothing: %v", err)
	}
}

func (s scenarios) passedAttemptDoesNotBlock(t *testing.T) { // INT-9
	t.Parallel()
	e := newEnv(t, s.nb)
	a := e.active()
	e.grant(a, run1, asg1)
	if _, err := e.store.Open(e.ctx(), credRunnerA, run1, 1); err != nil {
		t.Fatal(err)
	}
	if err := e.store.RecordOutcome(e.ctx(), credRunnerA, run1, 1, holdout.Outcome{Passed: true}); err != nil {
		t.Fatal(err)
	}
	next := e.propose(e.successor(a, "next"))
	if err := e.review(credReviewer, next, intentV1); err != nil {
		t.Fatal(err)
	}
}

func (s scenarios) maxRunDurationRequired(t *testing.T) { // PIP-15
	t.Parallel()
	e := newEnv(t, s.nb)
	_, err := holdout.New(holdout.Config{
		AllowNonDurable: true,
		LayerCaps:       LayerCaps(), Limits: FixedLimits(holdout.BaseRevisionLimit), Halt: running{}, Backend: e.backend, Verifier: fakeVerifier{m: workloads}, Intents: e.intents, Issues: e.issues, Audit: e.audit,
		Clock: func() time.Time { return *e.now },
	})
	if err == nil {
		t.Fatal("a store without a report deadline was accepted")
	}
}

// Assignment reuse (item 2).
func (s scenarios) assignmentReuseDefeatedAndRunnersAreBound(t *testing.T) { // INT-6, SEC-11
	t.Parallel()
	e := newEnv(t, s.nb)
	rev := e.active()
	e.grant(rev, run1, asg1)
	if _, err := e.store.Open(e.ctx(), credRunnerA, run1, 1); err != nil {
		t.Fatal(err)
	}
	// The scheduler cannot reuse an assignment for a replacement attempt or for another run.
	if _, err := e.store.IssueGrant(e.ctx(), credScheduler, runRecord(rev, run1, asg1)); !errors.Is(err, holdout.ErrConflict) {
		t.Errorf("reused assignment for a replacement: %v", err)
	}
	if _, err := e.store.IssueGrant(e.ctx(), credScheduler, runRecord(rev, "run-9", asg1)); !errors.Is(err, holdout.ErrConflict) {
		t.Errorf("reused assignment for another run: %v", err)
	}
	g2 := e.grant(rev, run1, asg2)
	// The fenced credential cannot open the new attempt, with a different assignment or with the same session.
	if _, err := e.store.Open(e.ctx(), credRunnerA, run1, g2.Attempt); !errors.Is(err, holdout.ErrDenied) {
		t.Errorf("fenced credential opened the next attempt: %v", err)
	}
	if _, err := e.store.Open(e.ctx(), "runner-s1", run1, g2.Attempt); !errors.Is(err, holdout.ErrDenied) {
		t.Errorf("session that opened attempt 1 opened attempt 2: %v", err)
	}
	if !strings.Contains(e.auditText(), reasonSession) {
		t.Error("session denial reason not audited")
	}
	if _, err := e.store.Open(e.ctx(), credRunnerB, run1, g2.Attempt); err != nil {
		t.Errorf("the right runner: %v", err)
	}
	// The attempt is bound to the session that opened it: the same assignment with another session cannot record.
	other := holdout.Credential("runner:asg-2")
	if err := e.store.RecordOutcome(e.ctx(), other, run1, g2.Attempt, holdout.Outcome{Passed: true}); !errors.Is(err, holdout.ErrDenied) {
		t.Errorf("another session recorded the outcome: %v", err)
	}
}

// Public IDs only (item 3).
func (s scenarios) rejectAcceptsOnlyApprovedPublicIDs(t *testing.T) { // INT-9, AGT-2
	t.Parallel()
	e := newEnv(t, s.nb)
	rev := e.propose(bundle("", intentV1))
	req := holdout.ReviewRequest{
		Suite: suite, Revision: rev, IntentRevision: intentV1, Verdict: holdout.VerdictReject,
		Mismatched: []string{sc1}, Reason: "assertion does not match",
	}
	for name, mut := range map[string]func(*holdout.ReviewRequest){
		"private case id": func(r *holdout.ReviewRequest) { r.Mismatched = []string{caseA2} },
		"unknown id":      func(r *holdout.ReviewRequest) { r.Mismatched = []string{"rejects-qty-over-9999"} },
		"no reason":       func(r *holdout.ReviewRequest) { r.Reason = "" },
		"control reason":  func(r *holdout.ReviewRequest) { r.Reason = "a\x00b" },
		"long reason":     func(r *holdout.ReviewRequest) { r.Reason = strings.Repeat("x", 3000) },
		"too many ids": func(r *holdout.ReviewRequest) {
			r.Mismatched = make([]string, holdout.MaxScenarios+1)
		},
	} {
		r := req
		mut(&r)
		if _, err := e.store.Review(e.ctx(), credReviewer, r); !errors.Is(err, holdout.ErrInvalid) {
			t.Errorf("%s: %v, want ErrInvalid", name, err)
		}
	}
	res, err := e.store.Review(e.ctx(), credReviewer, req)
	if err != nil || strings.Join(res.Mismatched, ",") != sc1 {
		t.Fatalf("%v %+v", err, res)
	}
	if strings.Contains(e.auditText(), caseA2) {
		t.Error("private case id reached the audit log")
	}
}

func (s scenarios) mismatchErrorDoesNotEchoBundleOnlyIDs(t *testing.T) { // INT-9, AGT-2
	t.Parallel()
	e := newEnv(t, s.nb)
	b := bundle("", intentV1)
	b.Scenarios[0].ScenarioID = "hidden-negative-qty-case" // not an approved scenario
	rev := e.propose(b)
	err := e.review(credReviewer, rev, intentV1)
	var mm *holdout.MismatchError
	if !errors.As(err, &mm) {
		t.Fatalf("got %v", err)
	}
	if strings.Contains(err.Error(), "hidden-negative-qty-case") {
		t.Errorf("error echoes a bundle-only id: %v", err)
	}
	if mm.Extra != 1 || strings.Join(mm.ScenarioIDs, ",") != sc2 {
		t.Errorf("mismatch %+v", mm)
	}
}

// Attestation rules (items 4, 8, 17).
func (s scenarios) attestationIndependentMonotonicAndCarriedForward(t *testing.T) { // INT-7
	t.Parallel()
	e := newEnv(t, s.nb)
	rev := e.active()
	req := holdout.CoverageRequest{Suite: suite, Revision: rev, Disclosed: []string{caseA}}
	for _, cred := range []holdout.Credential{credRevSamePrincipal, credRevSameSession} {
		if err := e.store.AttestCoverage(e.ctx(), cred, req); !errors.Is(err, holdout.ErrNotIndependent) {
			t.Errorf("%s self-attest: %v", cred, err)
		}
	}
	if err := e.store.AttestCoverage(e.ctx(), credReviewer, req); err != nil {
		t.Fatal(err)
	}
	req.Disclosed = nil
	if err := e.store.AttestCoverage(e.ctx(), credReviewer, req); !errors.Is(err, holdout.ErrDisclosureRegression) {
		t.Errorf("overwrite with fewer disclosures: %v", err)
	}
	req.Disclosed = []string{caseB}
	if err := e.store.AttestCoverage(e.ctx(), credReviewer, req); !errors.Is(err, holdout.ErrDisclosureRegression) {
		t.Errorf("replacing the disclosure set: %v", err)
	}

	// Requalification: the successor needs an attestation covering the suite's disclosures.
	next := e.propose(e.successor(rev, "successor"))
	if err := e.review(credReviewer, next, intentV1); err != nil {
		t.Fatal(err)
	}
	if _, err := e.store.IssueGrant(e.ctx(), credScheduler, runRecord(next, run1, asg1)); !errors.Is(err, holdout.ErrNotAttested) {
		t.Fatalf("grant without attestation: %v, want ErrNotAttested", err)
	}
	if err := e.store.AttestCoverage(e.ctx(), credReviewer, holdout.CoverageRequest{Suite: suite, Revision: next}); !errors.Is(err, holdout.ErrDisclosureRegression) {
		t.Errorf("successor attestation dropping case-a: %v", err)
	}
	if err := e.store.AttestCoverage(e.ctx(), credReviewer, holdout.CoverageRequest{Suite: suite, Revision: next, Disclosed: []string{caseA}}); err != nil {
		t.Fatal(err)
	}
	e.grant(next, run1, asg1)
}

func (s scenarios) attestCoverageOnUnusableRevisionRefused(t *testing.T) { // INT-7
	t.Parallel()
	e := newEnv(t, s.nb)
	rev := e.propose(bundle("", intentV1)) // proposed, not approved
	err := e.store.AttestCoverage(e.ctx(), credReviewer, holdout.CoverageRequest{Suite: suite, Revision: rev})
	if !errors.Is(err, holdout.ErrState) {
		t.Fatalf("got %v", err)
	}
}

func (s scenarios) attestationBounds(t *testing.T) { // INT-7
	t.Parallel()
	e := newEnv(t, s.nb)
	rev := e.active()
	for name, d := range map[string][]string{
		"long id":  {strings.Repeat("x", 300)},
		"bad char": {"case a"},
		"too many": slices.Repeat([]string{"a"}, holdout.MaxScenarios*(holdout.MaxPrivateCases+1)+1),
	} {
		err := e.store.AttestCoverage(e.ctx(), credReviewer, holdout.CoverageRequest{Suite: suite, Revision: rev, Disclosed: d})
		if !errors.Is(err, holdout.ErrInvalid) {
			t.Errorf("%s: %v", name, err)
		}
	}
}

// Retry after outcome (item 5).
func (s scenarios) noReplacementAttemptAfterAnOutcome(t *testing.T) { // INT-7, PIP-15
	t.Parallel()
	for name, out := range map[string]holdout.Outcome{
		namePass: {Passed: true},
		"fail":   failOut([]string{sc1}),
	} {
		t.Run(name, func(t *testing.T) {
			t.Parallel()
			e := newEnv(t, s.nb)
			rev := e.active()
			e.grant(rev, run1, asg1)
			if _, err := e.store.Open(e.ctx(), credRunnerA, run1, 1); err != nil {
				t.Fatal(err)
			}
			if err := e.store.RecordOutcome(e.ctx(), credRunnerA, run1, 1, out); err != nil {
				t.Fatal(err)
			}
			if _, err := e.store.IssueGrant(e.ctx(), credScheduler, runRecord(rev, run1, asg2)); !errors.Is(err, holdout.ErrConflict) {
				t.Fatalf("replacement after %s: %v", name, err)
			}
			e.grant(rev, run2, "asg-3") // a rerun is a new run
		})
	}
}

// Audit accuracy and global uniqueness (item 6).
type startGate struct {
	holdout.Backend
	wg *sync.WaitGroup
}

func (g startGate) Update(ctx context.Context, s holdout.SuiteID, fn func(*holdout.State, holdout.WriteTx) error) error {
	g.wg.Done()
	g.wg.Wait() // both writers are inside Update before either commits
	return g.Backend.Update(ctx, s, fn)
}

func (s scenarios) grantAuditMatchesWhatIsStored(t *testing.T) { // INT-7, NFR-4
	t.Parallel()
	t.Run("same run id", func(t *testing.T) {
		t.Parallel()
		grantRace(t, s.nb, func(int) string { return "run-dup" }, func(i int) string { return []string{"asg-p", "asg-q"}[i] })
	})
	t.Run("same assignment", func(t *testing.T) {
		t.Parallel()
		grantRace(t, s.nb, func(i int) string { return []string{"run-x", "run-y"}[i] }, func(int) string { return "asg-same" })
	})
}

// approveIn proposes and approves a first revision of s with the matching QE and reviewer credentials.
func (e *env) approveIn(s holdout.SuiteID, qe, rev holdout.Credential) holdout.Revision {
	e.t.Helper()
	b := bundle("", intentV1)
	b.Suite = s
	r, err := e.store.Propose(e.ctx(), qe, b)
	if err != nil {
		e.t.Fatal(err)
	}
	req := holdout.ReviewRequest{Suite: s, Revision: r, IntentRevision: intentV1, Verdict: holdout.VerdictApprove}
	if _, err = e.store.Review(e.ctx(), rev, req); err != nil {
		e.t.Fatal(err)
	}
	return r
}

// grantRace issues two grants for two suites at the same time and checks that exactly one is stored and audited.
func grantRace(t *testing.T, nb NewBackend, runID, assignment func(i int) string) {
	t.Helper()
	e := newEnv(t, nb)
	suites := []holdout.SuiteID{suite, suite8}
	revs := []holdout.Revision{e.approveIn(suite, "qe", credReviewer), e.approveIn(suite8, credQE8, credReviewer8)}
	var wg sync.WaitGroup
	wg.Add(2)
	st := e.storeOn(e.wrap(startGate{Backend: e.backend, wg: &wg}))
	errs := make([]error, 2)
	var done sync.WaitGroup
	for i := range suites {
		done.Add(1)
		go func() {
			defer done.Done()
			rr := runRecord(revs[i], runID(i), assignment(i))
			rr.Suite = suites[i]
			_, errs[i] = st.IssueGrant(e.ctx(), credScheduler, rr)
		}()
	}
	done.Wait()
	oks, stored := 0, 0
	entries := e.entries()
	for i := range entries {
		if en := &entries[i]; en.Target == "holdout.issue-grant" && en.Outcome == "ok" {
			oks++
		}
	}
	for _, gerr := range errs {
		if gerr == nil {
			stored++
		} else if !errors.Is(gerr, holdout.ErrConflict) {
			t.Errorf("loser: %v", gerr)
		}
	}
	if stored != 1 || oks != 1 {
		t.Fatalf("stored grants %d, ok audit entries %d, errors %v; want 1 and 1", stored, oks, errs)
	}
}

// Suite-scoped assignments (item 7).
func (s scenarios) qeAndReviewerNeedThisSuitesAssignment(t *testing.T) { // INT-6, SEC-11
	t.Parallel()
	e := newEnv(t, s.nb)
	rev := e.active()
	before := e.backend.calls.Load()
	for _, cred := range []holdout.Credential{credQE8, credQESibling, credReviewer8} {
		if _, err := e.store.Read(e.ctx(), cred, suite, rev); !errors.Is(err, holdout.ErrDenied) {
			t.Errorf("%s read: %v", cred, err)
		}
		if _, err := e.store.Status(e.ctx(), cred, suite); !errors.Is(err, holdout.ErrDenied) {
			t.Errorf("%s status: %v", cred, err)
		}
		if _, err := e.store.LeakCheck(e.ctx(), cred, holdout.LeakRequest{Suite: suite, Revision: rev}); !errors.Is(err, holdout.ErrDenied) {
			t.Errorf("%s leak: %v", cred, err)
		}
	}
	if _, err := e.store.Propose(e.ctx(), credQE8, bundle("", intentV1)); !errors.Is(err, holdout.ErrDenied) {
		t.Errorf("propose: %v", err)
	}
	if _, err := e.store.Review(e.ctx(), credReviewer8, holdout.ReviewRequest{Suite: suite, Revision: rev, IntentRevision: intentV1, Verdict: holdout.VerdictApprove}); !errors.Is(err, holdout.ErrDenied) {
		t.Errorf("review: %v", err)
	}
	if err := e.store.AttestCoverage(e.ctx(), credReviewer8, holdout.CoverageRequest{Suite: suite, Revision: rev}); !errors.Is(err, holdout.ErrDenied) {
		t.Errorf("attest: %v", err)
	}
	if n := e.backend.calls.Load() - before; n != 0 {
		t.Errorf("denials read the backend %d times", n)
	}
	if got := suite.Assignment(); got != "suite:github:1#7" {
		t.Errorf("canonical assignment %q", got)
	}
}

func (s scenarios) leakCheckByReviewer(t *testing.T) { // INT-7
	t.Parallel()
	e := newEnv(t, s.nb)
	rev := e.active()
	got, _ := e.store.Read(e.ctx(), "qe", suite, rev)
	rep, err := e.store.LeakCheck(e.ctx(), credReviewer, holdout.LeakRequest{
		Suite: suite, Revision: rev,
		Files: []holdout.PublicFile{{Path: "x_test.go", Bytes: got.Bundle.Files[0].Bytes}},
	})
	if err != nil || len(rep.Findings) != 1 {
		t.Fatalf("%v %+v", err, rep)
	}
}

// Status for the hand-off gate (item 10, 14).
func (s scenarios) status(t *testing.T) { // INT-9
	t.Parallel()
	e := newEnv(t, s.nb)
	st, err := e.store.Status(e.ctx(), credScheduler, suite)
	if err != nil || st.Head != "" || st.Eligible {
		t.Fatalf("empty suite: %v %+v", err, st)
	}
	rev := e.propose(bundle("", intentV1))
	st, _ = e.store.Status(e.ctx(), credScheduler, suite)
	if st.Head != rev || st.Status != holdout.StatusProposed || st.Eligible || st.Parent != "" {
		t.Fatalf("proposed: %+v", st)
	}
	e.reject(rev)
	st, _ = e.store.Status(e.ctx(), credScheduler, suite)
	if st.Head != "" || strings.Join(st.Blocking, ",") != sc1 {
		t.Fatalf("after reject: %+v", st)
	}
	n := bundle("", intentV1)
	n.Files[0].Bytes = []byte("second")
	rev2 := e.propose(n)
	if err := e.review(credReviewer, rev2, intentV1); err != nil {
		t.Fatal(err)
	}
	st, _ = e.store.Status(e.ctx(), "qe", suite)
	if st.Head != rev2 || st.Status != holdout.StatusActive || !st.Eligible || len(st.Blocking) != 0 {
		t.Fatalf("active: %+v", st)
	}
	// A proposed successor reports its parent (PIP-15).
	succ := e.propose(e.successor(rev2, "child"))
	st, _ = e.store.Status(e.ctx(), credScheduler, suite)
	if st.Head != succ || st.Status != holdout.StatusProposed || st.Parent != rev2 {
		t.Fatalf("proposed successor: %+v", st)
	}
	e.reject(succ)
	// Staleness is reported at read time, without any call having marked the revision.
	e.intents.set(approved(intentV2))
	st, _ = e.store.Status(e.ctx(), credReviewer, suite)
	if st.Status != holdout.StatusStale || st.Eligible {
		t.Fatalf("stale: %+v", st)
	}
	if got, _ := e.store.Read(e.ctx(), "qe", suite, rev2); got.Status != holdout.StatusStale {
		t.Fatalf("read reports %q", got.Status)
	}
	e.intents.set(holdout.IntentState{Approved: intentV1, Pending: true, ScenarioIDs: []string{sc1, sc2}})
	if st, _ = e.store.Status(e.ctx(), credScheduler, suite); st.Eligible || st.Status != holdout.StatusActive {
		t.Fatalf("pending: %+v", st)
	}
}

func (s scenarios) statusDeniedUniformly(t *testing.T) { // SEC-11, INT-9
	t.Parallel()
	e := newEnv(t, s.nb)
	e.active()
	before := e.backend.calls.Load()
	for _, cred := range []holdout.Credential{credCoder, credPRReviewer, "ci", credHuman, credRunnerA, reasonUnknown, credQEOther, credQE8} {
		if _, err := e.store.Status(e.ctx(), cred, suite); err != holdout.ErrDenied { //nolint:errorlint // the very same sentinel
			t.Errorf("%s: %v", cred, err)
		}
	}
	if n := e.backend.calls.Load() - before; n != 0 {
		t.Errorf("%d backend calls", n)
	}
}

// Runner denial reasons, backend errors, no existence oracle (items 11, 12, 17).
func (s scenarios) runnerDenialReasonsAreAudited(t *testing.T) { // SEC-11
	t.Parallel()
	e := newEnv(t, s.nb)
	rev := e.active()
	e.grant(rev, run1, asg1)
	e.grant(rev, run2, asg2)
	denied := func(cred holdout.Credential, run string, attempt int) {
		t.Helper()
		if _, err := e.store.Open(e.ctx(), cred, run, attempt); err != holdout.ErrDenied { //nolint:errorlint // the very same sentinel
			t.Fatalf("%s %s %d: %v", cred, run, attempt, err)
		}
	}
	denied(credRunnerA, "nope", 1) // unknown
	denied(credRunnerA, run1, 0)   // unknown (attempt out of range)
	denied(credRunnerA, run1, 2)   // unknown
	denied(credRunnerB, run1, 1)   // assignment
	if _, err := e.store.Open(e.ctx(), credRunnerA, run1, 1); err != nil {
		t.Fatal(err)
	}
	denied(credRunnerA, run1, 1) // reused
	e.grant(rev, run1, "asg-3")  // fences attempt 1... but attempt 1 has no outcome yet
	denied(credRunnerA, run1, 1) // fenced
	// unusable: supersede the revision while run-2 is unopened. run-1's opened attempt must pass its report deadline.
	*e.now = e.now.Add(31 * time.Minute)
	next := e.propose(e.successor(rev, "next"))
	if err := e.review(credReviewer, next, intentV1); err != nil {
		t.Fatal(err)
	}
	denied(credRunnerB, run2, 1) // unusable
	e.grant(next, "run-3", "asg-4")
	e.intents.set(holdout.IntentState{Approved: intentV1, Pending: true, ScenarioIDs: []string{sc1, sc2}})
	denied("runner:asg-4", "run-3", 1) // pending
	e.intents.set(approved(intentV2))
	denied("runner:asg-4", "run-3", 1) // stale
	*e.now = e.now.Add(3 * time.Hour)
	denied("runner:asg-4", "run-3", 1) // expired (revision is stale too, but the earlier check wins)

	txt := e.auditText()
	for _, want := range []string{reasonUnknown, reasonAssignment, reasonReused, reasonFenced, reasonUnusable, reasonPending, "stale", reasonExpired} {
		if !strings.Contains(txt, want) {
			t.Errorf("audit lacks reason %q", want)
		}
	}
}

func (s scenarios) expiryBoundary(t *testing.T) { // INT-6
	t.Parallel()
	e := newEnv(t, s.nb)
	rev := e.active()
	g := e.grant(rev, run1, asg1)
	e.grant(rev, run2, asg2)
	*e.now = g.ExpiresAt.Add(-time.Nanosecond)
	if _, err := e.store.Open(e.ctx(), credRunnerA, run1, 1); err != nil {
		t.Fatalf("just before expiry: %v", err)
	}
	*e.now = g.ExpiresAt
	if _, err := e.store.Open(e.ctx(), credRunnerB, run2, 1); !errors.Is(err, holdout.ErrDenied) {
		t.Fatalf("exactly at expiry: %v", err)
	}
}

type failingRunIndex struct{ holdout.Backend }

func (failingRunIndex) SuiteOfRun(context.Context, string) (holdout.SuiteID, bool, error) {
	return holdout.SuiteID{}, false, errors.New("database down")
}

func (s scenarios) backendErrorsAreNotDenials(t *testing.T) { // SEC-11, NFR-4
	t.Parallel()
	t.Run("run lookup fails", s.backendErrorsRunLookupFails)
	t.Run("cancelled caller", func(t *testing.T) {
		t.Parallel()
		e := newEnv(t, s.nb)
		cctx, cancel := context.WithCancel(t.Context())
		cancel()
		if _, err := e.store.Open(cctx, credRunnerA, run1, 1); !errors.Is(err, context.Canceled) || errors.Is(err, holdout.ErrDenied) {
			t.Fatalf("Open err = %v, want context.Canceled and not ErrDenied", err)
		}
		if got := reasonsOf(e.entries(), targetOpen, outcomeDenied); len(got) != 1 {
			t.Errorf("denied holdout.open entries = %v, want one", got)
		}
	})
}

func (s scenarios) backendErrorsRunLookupFails(t *testing.T) { // SEC-11, NFR-4
	t.Parallel()
	e := newEnv(t, s.nb)
	st := e.storeOn(e.wrap(failingRunIndex{e.backend}))
	pins := jobPinsOf(runRecord(e.active(), run1, asg1))
	calls := []struct {
		name, target, session string
		call                  func() error
	}{
		{callOpen, targetOpen, sessionR1, func() error { _, err := st.Open(e.ctx(), credRunnerA, run1, 1); return err }},
		{callOpenPinned, targetOpen, sessionR1, func() error { _, err := st.OpenPinned(e.ctx(), credRunnerA, run1, 1, pins); return err }},
		{"RecordOutcome", "holdout.record-outcome", sessionR1, func() error {
			return st.RecordOutcome(e.ctx(), credRunnerA, run1, 1, holdout.Outcome{})
		}},
		{"ReleaseAttempt", "holdout.release-attempt", sessionR1, func() error {
			return st.ReleaseAttempt(e.ctx(), credRunnerA, run1, 1, holdout.ReleaseFenced)
		}},
		{"RunResult", targetRunResultFull, sessionSched, func() error { _, err := st.RunResult(e.ctx(), credScheduler, run1); return err }},
		{"SettleRun", "holdout.settle-run", sessionSched, func() error { _, err := st.SettleRun(e.ctx(), credScheduler, run1); return err }},
	}
	seen := map[string]int{}
	for _, c := range calls {
		seen[c.target]++
		if err := c.call(); err == nil || errors.Is(err, holdout.ErrDenied) {
			t.Errorf("%s: %v", c.name, err)
		}
		// A failed lookup is audited as a denial with the install-level subject, which reveals nothing about the run.
		// Open and OpenPinned share one target, so the count after each call is cumulative.
		reasons := reasonsOf(e.entries(), c.target, outcomeDenied)
		if want := slices.Repeat([]string{reasonError}, seen[c.target]); !slices.Equal(reasons, want) {
			t.Errorf("%s denied reasons = %v, want %v", c.name, reasons, want)
		}
		denied := deniedFor(e.entries(), c.target)
		for i := range denied {
			if denied[i].Subject != (audit.Subject{Kind: audit.SubjectInstall, ID: "holdout"}) {
				t.Errorf("%s subject = %+v, want the install subject", c.name, denied[i].Subject)
			}
			// The entry carries the caller's session (quoted by the store) and nothing else: no run id (an existence oracle) and no
			// backend error text (SEC-1).
			wantAttrs := map[string]string{"session": strconv.Quote(c.session)}
			if diff := cmp.Diff(wantAttrs, denied[i].Attrs); diff != "" {
				t.Errorf("%s attrs (-want +got):\n%s", c.name, diff)
			}
			dump := fmt.Sprintf("%+v", denied[i])
			for _, leak := range []string{run1, "database down"} {
				if strings.Contains(dump, leak) {
					t.Errorf("%s entry contains %q: %s", c.name, leak, dump)
				}
			}
		}
	}
}

func (s scenarios) runnerLookupHasNoExistenceOracle(t *testing.T) { // SEC-11, INT-6
	t.Parallel()
	e := newEnv(t, s.nb)
	rev := e.active()
	e.grant(rev, run2, asg2)
	count := func(cred holdout.Credential, run string) (total, suites int64, err error) {
		t0, s0 := e.backend.calls.Load(), e.backend.suites.Load()
		_, err = e.store.Open(e.ctx(), cred, run, 1)
		return e.backend.calls.Load() - t0, e.backend.suites.Load() - s0, err
	}
	nCross, sCross, err1 := count(credRunnerOther, run2) // exists, another repo
	nNone, sNone, err2 := count(credRunnerOther, "run-none")
	if err1 != holdout.ErrDenied || err2 != holdout.ErrDenied { //nolint:errorlint // the very same sentinel
		t.Fatalf("errors %v %v", err1, err2)
	}
	if sCross != 0 || sNone != 0 {
		t.Errorf("cross-repo or unknown runner read suite state: %d %d", sCross, sNone)
	}
	if nCross != nNone || nCross != 1 {
		t.Errorf("lookup cost differs: existing %d, unknown %d", nCross, nNone)
	}
	// Denials go to the configured auditor, so they sit on one chain and are ordered within it.
	denials := deniedFor(e.entries(), targetOpen)
	if len(denials) < 2 {
		t.Fatalf("want at least two open denials, got %d", len(denials))
	}
	last, prev := denials[len(denials)-1], denials[len(denials)-2]
	if last.Subject != prev.Subject {
		t.Errorf("audit subjects differ: %+v vs %+v", prev.Subject, last.Subject)
	}
}

func (s scenarios) refusalForInvalidSuiteIsAudited(t *testing.T) { // NFR-4
	t.Parallel()
	e := newEnv(t, s.nb)
	e.active()
	total := len(e.entries())
	before := len(deniedFor(e.entries(), targetRead))
	bad := holdout.SuiteID{Repo: repo, Issue: 0}
	if _, err := e.store.Read(e.ctx(), "qe-bad", bad, "sha256:"+holdout.Revision(strings.Repeat("1", 64))); !errors.Is(err, holdout.ErrInvalid) {
		t.Fatalf("got %v", err)
	}
	denied := deniedFor(e.entries(), targetRead)
	if len(denied) != before+1 || len(e.entries()) != total+1 {
		t.Fatalf("refusal not audited exactly once: %d -> %d denied holdout.read entries, %d -> %d entries overall",
			before, len(denied), total, len(e.entries()))
	}
	if d := denied[len(denied)-1].Decision; d == nil || d.Reason != reasonInvalid {
		t.Errorf("refusal decision = %+v, want reason %q", d, reasonInvalid)
	}
}

func (s scenarios) refusalsAreAudited(t *testing.T) { // NFR-4
	t.Parallel()
	e := newEnv(t, s.nb)
	rev := e.active()
	b := bundle("", intentV1) // wrong parent
	b.Files[0].Bytes = []byte("again")
	if _, err := e.store.Propose(e.ctx(), "qe", b); !errors.Is(err, holdout.ErrConflict) {
		t.Fatal(err)
	}
	_ = rev
	txt := e.auditText()
	if !strings.Contains(txt, outcomeRefused) || !strings.Contains(txt, "conflict") {
		t.Error("refusal not audited")
	}
}

// Outcome bounds (item 15).
func (s scenarios) outcomeBounds(t *testing.T) { // PIP-15
	t.Parallel()
	e := newEnv(t, s.nb)
	rev := e.active()
	e.grant(rev, run1, asg1)
	if _, err := e.store.Open(e.ctx(), credRunnerA, run1, 1); err != nil {
		t.Fatal(err)
	}
	big := make([]string, 200000)
	for i := range big {
		big[i] = sc1
	}
	if err := e.store.RecordOutcome(e.ctx(), credRunnerA, run1, 1, holdout.Outcome{FailedScenarios: big}); !errors.Is(err, holdout.ErrDenied) {
		t.Fatalf("huge list: %v", err)
	}
	if err := e.store.RecordOutcome(e.ctx(), credRunnerA, run1, 1, failOut([]string{sc2, sc1, sc2})); err != nil {
		t.Fatal(err)
	}
	_ = e.backend.View(e.ctx(), suite, func(st *holdout.State, _ holdout.ReadTx) error {
		got := st.Runs[run1].Attempts[0].Outcome.FailedScenarios
		if !slices.Equal(got, []string{sc1, sc2}) {
			t.Errorf("stored %v", got)
		}
		return nil
	})
}

// Path rules (item 15).
func (s scenarios) proposeRejectsCollidingPaths(t *testing.T) { // INT-6
	t.Parallel()
	for name, paths := range map[string][2]string{
		"file vs dir":   {"tests", "tests/x.go"},
		"case fold":     {"tests/A.go", "tests/a.go"},
		"nfc vs nfd":    {"tests/é.go", "tests/é.go"},
		"git dir":       {".git/hooks/pre-commit", okFile},
		"nested git":    {"a/.git/config", okFile},
		"git case":      {".GIT/config", okFile},
		"git file":      {"sub/.git", okFile},
		"nfd alone":     {"tests/é.go", okFile},
		"dir case fold": {"Tests/x.go", "tests"},
	} {
		t.Run(name, func(t *testing.T) {
			t.Parallel()
			e := newEnv(t, s.nb)
			b := bundle("", intentV1)
			b.Files[0].Path, b.Files[1].Path = paths[0], paths[1]
			if _, err := e.store.Propose(e.ctx(), "qe", b); !errors.Is(err, holdout.ErrInvalid) {
				t.Fatalf("got %v, want ErrInvalid", err)
			}
		})
	}
	t.Run("modes", func(t *testing.T) {
		e := newEnv(t, s.nb)
		b := bundle("", intentV1)
		b.Files[1].Mode = 0o755 // a fixture must not be executable
		if _, err := e.store.Propose(e.ctx(), "qe", b); !errors.Is(err, holdout.ErrInvalid) {
			t.Errorf("executable fixture: %v", err)
		}
		b = bundle("", intentV1)
		b.Files[0].Mode = 0o755 // a test may be
		if _, err := e.store.Propose(e.ctx(), "qe", b); err != nil {
			t.Errorf("executable test: %v", err)
		}
	})
	if !utf8.ValidString("é") {
		t.Fatal("unreachable")
	}
}

func (s scenarios) proposeBounds(t *testing.T) { // INT-6
	t.Parallel()
	e := newEnv(t, s.nb)
	b := bundle("", intentV1)
	for i := range 257 {
		b.Scenarios[0].Private = append(b.Scenarios[0].Private, "pc-"+strings.Repeat("x", 1)+string(rune('a'+i%26))+string(rune('a'+i/26)))
	}
	if _, err := e.store.Propose(e.ctx(), "qe", b); !errors.Is(err, holdout.ErrInvalid) {
		t.Errorf("MaxPrivateCases: %v", err)
	}
	big := bundle("", intentV1)
	big.Files = nil
	for i := range 16 {
		big.Files = append(big.Files, holdout.File{Path: "f/" + string(rune('a'+i)), Mode: 0o644, Kind: holdout.KindFixture, Bytes: make([]byte, holdout.MaxFileBytes)})
	}
	big.Files = append(big.Files, holdout.File{Path: "f/z", Mode: 0o644, Kind: holdout.KindFixture, Bytes: []byte{1}})
	if _, err := e.store.Propose(e.ctx(), "qe", big); !errors.Is(err, holdout.ErrInvalid) {
		t.Errorf("MaxBundleBytes: %v", err)
	}
	many := bundle("", intentV1)
	many.Scenarios = nil
	for i := range holdout.MaxScenarios + 1 {
		many.Scenarios = append(many.Scenarios, holdout.Binding{
			ScenarioID: "S" + string(rune('a'+i%26)) + string(rune('a'+i/26)), Layer: "go", Entry: "e" + string(rune('a'+i%26)) + string(rune('a'+i/26)),
		})
	}
	if _, err := e.store.Propose(e.ctx(), "qe", many); !errors.Is(err, holdout.ErrInvalid) {
		t.Errorf("MaxScenarios: %v", err)
	}
}

// Corrections citing the wrong failure (item 17).
func (s scenarios) correctionMustCiteThisRevisionsFailedRun(t *testing.T) { // INT-9
	t.Parallel()
	e := newEnv(t, s.nb)
	a := e.active()
	e.failRun(a, run1, asg1, credRunnerA)
	c1 := bundle(a, intentV1)
	c1.Files[0].Bytes = []byte("c1")
	c1.Correction = &holdout.Correction{Replaces: a, FailedRun: run1, Reason: correctionReason}
	rev1 := e.propose(c1)
	if err := e.review(credReviewer, rev1, intentV1); err != nil {
		t.Fatal(err)
	}
	// A passed run of the new revision does not unfreeze anything and cannot be cited.
	g := e.grant(rev1, run2, asg2)
	if _, err := e.store.Open(e.ctx(), credRunnerB, run2, g.Attempt); err != nil {
		t.Fatal(err)
	}
	if err := e.store.RecordOutcome(e.ctx(), credRunnerB, run2, g.Attempt, holdout.Outcome{Passed: true}); err != nil {
		t.Fatal(err)
	}
	e.failRun(rev1, "run-3", "asg-3", "runner:asg-3")
	for name, run := range map[string]string{"older revision's failure": run1, "a passed run": run2} {
		c2 := bundle(rev1, intentV1)
		c2.Files[0].Bytes = []byte("c2-" + name)
		c2.Correction = &holdout.Correction{Replaces: rev1, FailedRun: run, Reason: correctionReason}
		if _, err := e.store.Propose(e.ctx(), "qe", c2); !errors.Is(err, holdout.ErrBadCorrection) {
			t.Errorf("%s: %v", name, err)
		}
	}
	good := bundle(rev1, intentV1)
	good.Files[0].Bytes = []byte("c2-good")
	good.Correction = &holdout.Correction{Replaces: rev1, FailedRun: "run-3", Reason: correctionReason}
	e.propose(good)
}

func (s scenarios) openAfterSupersedeDenied(t *testing.T) { // INT-9
	t.Parallel()
	e := newEnv(t, s.nb)
	a := e.active()
	e.grant(a, run1, asg1)
	b := e.propose(e.successor(a, "n"))
	if err := e.review(credReviewer, b, intentV1); err != nil {
		t.Fatal(err)
	}
	if _, err := e.store.Open(e.ctx(), credRunnerA, run1, 1); !errors.Is(err, holdout.ErrDenied) {
		t.Fatalf("opened a superseded revision: %v", err)
	}
}

// Blobs (item 16): file bytes are not in the transaction state, and tampering releases nothing.
type tamperBackend struct{ holdout.Backend }

func (b tamperBackend) View(ctx context.Context, s holdout.SuiteID, fn func(*holdout.State, holdout.ReadTx) error) error {
	return b.Backend.View(ctx, s, func(st *holdout.State, tx holdout.ReadTx) error {
		return fn(st, wrapReadTx(tx, func(_ holdout.Revision, f []holdout.File, ok bool) ([]holdout.File, bool) {
			if ok {
				f[0].Bytes = []byte("tampered")
			}
			return f, ok
		}))
	})
}

func (s scenarios) fileBlobsAreSeparateAndChecked(t *testing.T) { // INT-6
	t.Parallel()
	e := newEnv(t, s.nb)
	rev := e.active()
	_ = e.backend.View(e.ctx(), suite, func(st *holdout.State, _ holdout.ReadTx) error {
		rec := st.Revisions[rev]
		if len(rec.Bundle.Files) != 0 || len(rec.Files) != 2 || rec.Files[0].SHA256 == "" {
			t.Errorf("state holds file bytes or lacks metadata: %+v", rec.Files)
		}
		return nil
	})
	st := e.storeOn(e.wrap(tamperBackend{e.backend}))
	got, err := st.Read(e.ctx(), "qe", suite, rev)
	if err == nil || got.Bundle.Files != nil {
		t.Fatalf("tampered blob released: %v", err)
	}
}

func (s scenarios) replacementMustKeepThePinnedInputs(t *testing.T) { // INT-7
	t.Parallel()
	e := newEnv(t, s.nb)
	rev := e.active()
	e.grant(rev, run1, asg1)
	for name, mut := range map[string]func(*holdout.RunRecord){
		"candidate": func(r *holdout.RunRecord) { r.CandidateSHA = strings.Repeat("d", 40) },
		"artifact":  func(r *holdout.RunRecord) { r.ArtifactDigest = "sha256:" + strings.Repeat("e", 64) },
		"switches":  func(r *holdout.RunRecord) { r.SwitchConfigDigest = "sha256:" + strings.Repeat("f", 64) },
		"key":       func(r *holdout.RunRecord) { r.SwitchKey = "feature-b" },
		"config":    func(r *holdout.RunRecord) { r.SwitchConfig = `{"v":2}` },
	} {
		rr := runRecord(rev, run1, "asg-"+name)
		mut(&rr)
		if _, err := e.store.IssueGrant(e.ctx(), credScheduler, rr); !errors.Is(err, holdout.ErrConflict) {
			t.Errorf("%s: %v", name, err)
		}
	}
	if g := e.grant(rev, run1, asg2); g.Attempt != 2 {
		t.Errorf("same pins: attempt %d", g.Attempt)
	}
}

func (s scenarios) rejectedBundleCannotBeProposedAgain(t *testing.T) { // INT-9
	t.Parallel()
	e := newEnv(t, s.nb)
	b := bundle("", intentV1)
	rev := e.propose(b)
	e.reject(rev)
	if _, err := e.store.Propose(e.ctx(), "qe", b); !errors.Is(err, holdout.ErrConflict) {
		t.Fatalf("re-proposing a rejected revision: %v", err)
	}
	if n := e.okCount("holdout.propose"); n != 1 {
		t.Fatalf("%d ok propose entries, want 1: a refused proposal must leave no ok entry", n)
	}
}
