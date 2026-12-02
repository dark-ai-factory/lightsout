// Copyright 2026 The Lightsout Authors
// SPDX-License-Identifier: Apache-2.0

package holdout_test

import (
	"errors"
	"testing"
	"time"

	"github.com/google/go-cmp/cmp"

	"github.com/elliott-davis/lightsout/internal/holdout"
)

func TestIssueGrant_SuccessorPendingRefusesReplacementAndNewRuns(t *testing.T) { // PIP-15, INT-9
	t.Parallel()
	e := newEnv(t)
	a := e.active()
	e.grant(a, "run-1", "asg-1")
	if _, err := e.store.Open(e.ctx(), "runner-a", "run-1", 1); err != nil {
		t.Fatal(err)
	}
	b := e.propose(e.successor(a, "next"))

	for name, rr := range map[string]holdout.RunRecord{
		"replacement attempt": runRecord(a, "run-1", "asg-2"),
		"new run":             runRecord(a, "run-2", "asg-3"),
	} {
		_, err := e.store.IssueGrant(e.ctx(), "scheduler", rr)
		if !errors.Is(err, holdout.ErrSuccessorPending) || !errors.Is(err, holdout.ErrState) {
			t.Errorf("%s: got %v, want ErrSuccessorPending wrapping ErrState", name, err)
		}
	}
	got := reasonsOf(e.entries(), "holdout.issue-grant", "refused")
	if diff := cmp.Diff([]string{"successor-pending", "successor-pending"}, got); diff != "" {
		t.Errorf("refusal reasons (-want +got):\n%s", diff)
	}
	res, err := e.store.RunResult(e.ctx(), "scheduler", "run-1")
	if err != nil {
		t.Fatal(err)
	}
	if len(res.Attempts) != 1 {
		t.Errorf("run-1 has %d attempts, want 1", len(res.Attempts))
	}

	// Approval waits for exactly one report window: the starvation is gone.
	if err := e.review("reviewer", b, intentV1); !errors.Is(err, holdout.ErrState) {
		t.Fatalf("approve before the report deadline: %v, want ErrState", err)
	}
	*e.now = e.now.Add(30 * time.Minute)
	if err := e.review("reviewer", b, intentV1); err != nil {
		t.Fatalf("approve after the report deadline: %v", err)
	}
}

func TestIssueGrant_AllowedAgainAfterSuccessorRejected(t *testing.T) { // INT-9
	t.Parallel()
	e := newEnv(t)
	a := e.active()
	b := e.propose(e.successor(a, "next"))
	if _, err := e.store.IssueGrant(e.ctx(), "scheduler", runRecord(a, "run-1", "asg-1")); !errors.Is(err, holdout.ErrSuccessorPending) {
		t.Fatalf("while proposed: %v, want ErrSuccessorPending", err)
	}
	e.reject(b)
	e.grant(a, "run-1", "asg-1")
}

func TestIssueGrant_CorrectionPendingRefusesFrozenParent(t *testing.T) { // INT-9, PIP-15
	t.Parallel()
	e := newEnv(t)
	a := e.active()
	e.failRun(a, "run-1", "asg-1", "runner-a")
	corr := e.successor(a, "corrected")
	corr.Correction = &holdout.Correction{Replaces: a, FailedRun: "run-1", Reason: "assertion was wrong"}
	e.propose(corr)
	if _, err := e.store.IssueGrant(e.ctx(), "scheduler", runRecord(a, "run-2", "asg-2")); !errors.Is(err, holdout.ErrSuccessorPending) {
		t.Fatalf("got %v, want ErrSuccessorPending", err)
	}
}

func TestIssueGrant_GrantBeforeProposalStillOpens(t *testing.T) { // PIP-15
	t.Parallel()
	e := newEnv(t)
	a := e.active()
	e.grant(a, "run-1", "asg-1")
	b := e.propose(e.successor(a, "next"))
	if _, err := e.store.Open(e.ctx(), "runner-a", "run-1", 1); err != nil {
		t.Fatalf("open of an attempt granted before the proposal: %v", err)
	}
	if err := e.review("reviewer", b, intentV1); !errors.Is(err, holdout.ErrState) {
		t.Fatalf("approve before the report deadline: %v, want ErrState", err)
	}
	*e.now = e.now.Add(30 * time.Minute)
	if err := e.review("reviewer", b, intentV1); err != nil {
		t.Fatalf("approve after the report deadline: %v", err)
	}
}
