// Copyright 2026 The Lightsout Authors
// SPDX-License-Identifier: Apache-2.0

package holdouttest

import (
	"errors"
	"testing"
	"time"

	"github.com/google/go-cmp/cmp"

	"github.com/elliott-davis/lightsout/internal/holdout"
)

func (s scenarios) issueGrantSuccessorPendingRefusesReplacementAndNewRuns(t *testing.T) { // PIP-15, INT-9
	t.Parallel()
	e := newEnv(t, s.nb)
	a := e.active()
	e.grant(a, run1, asg1)
	if _, err := e.store.Open(e.ctx(), credRunnerA, run1, 1); err != nil {
		t.Fatal(err)
	}
	b := e.propose(e.successor(a, "next"))

	for name, runID := range map[string]string{"replacement attempt": run1, "new run": run2} {
		assignment := asg2
		if runID == run2 {
			assignment = "asg-3"
		}
		_, err := e.store.IssueGrant(e.ctx(), credScheduler, runRecord(a, runID, assignment))
		if !errors.Is(err, holdout.ErrSuccessorPending) || !errors.Is(err, holdout.ErrState) {
			t.Errorf("%s: got %v, want ErrSuccessorPending wrapping ErrState", name, err)
		}
	}
	got := reasonsOf(e.entries(), "holdout.issue-grant", outcomeRefused)
	if diff := cmp.Diff([]string{"successor-pending", "successor-pending"}, got); diff != "" {
		t.Errorf("refusal reasons (-want +got):\n%s", diff)
	}
	res, err := e.store.RunResult(e.ctx(), credScheduler, run1)
	if err != nil {
		t.Fatal(err)
	}
	if len(res.Attempts) != 1 {
		t.Errorf("run-1 has %d attempts, want 1", len(res.Attempts))
	}

	// Approval waits for exactly one report window: the starvation is gone.
	if err := e.review(credReviewer, b, intentV1); !errors.Is(err, holdout.ErrState) {
		t.Fatalf("approve before the report deadline: %v, want ErrState", err)
	}
	*e.now = e.now.Add(30 * time.Minute)
	if err := e.review(credReviewer, b, intentV1); err != nil {
		t.Fatalf("approve after the report deadline: %v", err)
	}
}

func (s scenarios) issueGrantAllowedAgainAfterSuccessorRejected(t *testing.T) { // INT-9
	t.Parallel()
	e := newEnv(t, s.nb)
	a := e.active()
	b := e.propose(e.successor(a, "next"))
	if _, err := e.store.IssueGrant(e.ctx(), credScheduler, runRecord(a, run1, asg1)); !errors.Is(err, holdout.ErrSuccessorPending) {
		t.Fatalf("while proposed: %v, want ErrSuccessorPending", err)
	}
	e.reject(b)
	e.grant(a, run1, asg1)
}

func (s scenarios) issueGrantCorrectionPendingRefusesFrozenParent(t *testing.T) { // INT-9, PIP-15
	t.Parallel()
	e := newEnv(t, s.nb)
	a := e.active()
	e.failRun(a, run1, asg1, credRunnerA)
	corr := e.successor(a, "corrected")
	corr.Correction = &holdout.Correction{Replaces: a, FailedRun: run1, Reason: reasonAssertionWrong}
	e.propose(corr)
	if _, err := e.store.IssueGrant(e.ctx(), credScheduler, runRecord(a, run2, asg2)); !errors.Is(err, holdout.ErrSuccessorPending) {
		t.Fatalf("got %v, want ErrSuccessorPending", err)
	}
}

func (s scenarios) issueGrantGrantBeforeProposalStillOpens(t *testing.T) { // PIP-15
	t.Parallel()
	e := newEnv(t, s.nb)
	a := e.active()
	e.grant(a, run1, asg1)
	b := e.propose(e.successor(a, "next"))
	if _, err := e.store.Open(e.ctx(), credRunnerA, run1, 1); err != nil {
		t.Fatalf("open of an attempt granted before the proposal: %v", err)
	}
	if err := e.review(credReviewer, b, intentV1); !errors.Is(err, holdout.ErrState) {
		t.Fatalf("approve before the report deadline: %v, want ErrState", err)
	}
	*e.now = e.now.Add(30 * time.Minute)
	if err := e.review(credReviewer, b, intentV1); err != nil {
		t.Fatalf("approve after the report deadline: %v", err)
	}
}
