// Copyright 2026 The Lightsout Authors
// SPDX-License-Identifier: Apache-2.0

package holdouttest

import (
	"errors"
	"slices"
	"testing"

	"github.com/google/go-cmp/cmp"

	"github.com/elliott-davis/lightsout/internal/holdout"
)

// staleMarkIsPermanentOnReapproval pins the corrected residual in docs/design/holdouts.md: a revision a write path marked
// stale never revives, while an unmarked active or a frozen revision becomes eligible again when the intent returns.
func (s scenarios) staleMarkIsPermanentOnReapproval(t *testing.T) { // INT-9
	t.Parallel()
	t.Run("marked stale stays stale", s.markedStaleStaysStale)
	t.Run("unmarked active revision returns", s.unmarkedActiveReturns)
	t.Run("frozen revision is never marked", s.frozenNeverMarked)
	t.Run("pending edit never marks", s.pendingEditNeverMarks)
}

// statusOf returns the suite's Status, failing the test on error.
func (e *env) statusOf() holdout.SuiteStatus {
	e.t.Helper()
	st, err := e.store.Status(e.ctx(), credScheduler, suite)
	if err != nil {
		e.t.Fatalf("status: %v", err)
	}
	return st
}

// reasonStaleIntent is the audit reason of a write path that refuses because the approved intent moved or is absent.
const reasonStaleIntent = "stale"

func (s scenarios) markedStaleStaysStale(t *testing.T) {
	t.Parallel()
	cases := []markStaleCase{
		{"IssueGrant", func(e *env, rev holdout.Revision, _ holdout.Grant) error {
			_, err := e.store.IssueGrant(e.ctx(), credScheduler, runRecord(rev, run2, asg2))
			return err
		}, holdout.ErrStaleIntent, nil},
		{"Open", func(e *env, _ holdout.Revision, g holdout.Grant) error {
			_, err := e.store.Open(e.ctx(), credRunnerA, run1, g.Attempt)
			return err
		}, holdout.ErrDenied, []string{reasonStaleIntent}},
		{"AttestCoverage", func(e *env, rev holdout.Revision, _ holdout.Grant) error {
			return e.store.AttestCoverage(e.ctx(), credReviewer, holdout.CoverageRequest{Suite: suite, Revision: rev, Disclosed: []string{caseA}})
		}, holdout.ErrStaleIntent, nil},
	}
	moves := []struct {
		name  string
		state holdout.IntentState
	}{
		{"moved", approved(intentV2)},
		{"absent", holdout.IntentState{}},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			for _, move := range moves {
				t.Run(move.name, func(t *testing.T) {
					t.Parallel()
					s.markedStaleAfterMove(t, tc, move.state)
				})
			}
		})
	}
}

// markStaleCase is one write path that marks a stale revision.
type markStaleCase struct {
	name string
	// mark makes the first write-path call after the intent moved; g was issued before the move.
	mark func(e *env, rev holdout.Revision, g holdout.Grant) error
	want error
	// firstOpenReasons is what the marking call itself audits for Open.
	firstOpenReasons []string
}

// markedStaleAfterMove runs tc against a fresh env whose intent moved to state, then checks the mark survives re-approval.
func (s scenarios) markedStaleAfterMove(t *testing.T, tc markStaleCase, state holdout.IntentState) {
	t.Helper()
	e := newEnv(t, s.nb)
	rev := e.active()
	g := e.grant(rev, run1, asg1)
	e.intents.set(state)
	if err := tc.mark(e, rev, g); !errors.Is(err, tc.want) {
		t.Fatalf("%s after the intent moved: %v, want %v", tc.name, err, tc.want)
	}
	if got := e.storedState().Revisions[rev].Status; got != holdout.StatusStale {
		t.Fatalf("stored status %q, want stale (the refusal commits the mark)", got)
	}
	if got := reasonsOf(e.entries(), targetOpen, outcomeDenied); !slices.Equal(got, tc.firstOpenReasons) {
		t.Fatalf("open denial reasons after the mark %v, want %v", got, tc.firstOpenReasons)
	}
	e.intents.set(approved(intentV1))
	if st := e.statusOf(); st.Status != holdout.StatusStale || st.Eligible {
		t.Errorf("status after re-approval = %q eligible=%v, want stale and not eligible", st.Status, st.Eligible)
	}
	if _, err := e.store.IssueGrant(e.ctx(), credScheduler, runRecord(rev, "run-3", asg2)); !errors.Is(err, holdout.ErrState) {
		t.Errorf("grant after re-approval: %v, want ErrState", err)
	}
	if _, err := e.store.Open(e.ctx(), credRunnerA, run1, g.Attempt); !errors.Is(err, holdout.ErrDenied) {
		t.Errorf("open after re-approval: %v, want ErrDenied", err)
	}
	want := append(slices.Clone(tc.firstOpenReasons), reasonUnusable)
	if got := reasonsOf(e.entries(), targetOpen, outcomeDenied); !slices.Equal(got, want) {
		t.Errorf("open denial reasons %v, want %v", got, want)
	}
	req := holdout.CoverageRequest{Suite: suite, Revision: rev, Disclosed: []string{caseA}}
	if err := e.store.AttestCoverage(e.ctx(), credReviewer, req); !errors.Is(err, holdout.ErrState) {
		t.Errorf("attest after re-approval: %v, want ErrState", err)
	}
}

func (s scenarios) unmarkedActiveReturns(t *testing.T) {
	t.Parallel()
	e := newEnv(t, s.nb)
	rev := e.active()
	before := e.statusOf()
	e.intents.set(approved(intentV2))
	if st := e.statusOf(); st.Status != holdout.StatusStale || st.Eligible {
		t.Errorf("status while moved = %q eligible=%v, want stale and not eligible", st.Status, st.Eligible)
	}
	read, err := e.store.Read(e.ctx(), "qe", suite, rev)
	if err != nil {
		t.Fatalf("read: %v", err)
	}
	if read.Status != holdout.StatusStale {
		t.Errorf("read status %q, want stale", read.Status)
	}
	if got := e.storedState().Revisions[rev].Status; got != holdout.StatusActive {
		t.Fatalf("stored status %q, want active (Status and Read never mark)", got)
	}
	e.intents.set(holdout.IntentState{})
	if st := e.statusOf(); st.Status != holdout.StatusStale || st.Eligible {
		t.Errorf("status while absent = %q eligible=%v, want stale and not eligible", st.Status, st.Eligible)
	}
	if got := e.storedState().Revisions[rev].Status; got != holdout.StatusActive {
		t.Fatalf("stored status %q after absent, want active (Status never marks)", got)
	}
	e.intents.set(approved(intentV1))
	if d := cmp.Diff(before, e.statusOf()); d != "" {
		t.Errorf("status after the intent returned differs (-before +after):\n%s", d)
	}
	g := e.grant(rev, run1, asg1)
	if _, err := e.store.Open(e.ctx(), credRunnerA, run1, g.Attempt); err != nil {
		t.Errorf("open after the intent returned: %v", err)
	}
}

// frozenNeverMarked pins that a frozen-after-failure revision is refused but never marked stale when the approved intent
// moved or is absent, and is eligible again when the intent returns. INT-9
func (s scenarios) frozenNeverMarked(t *testing.T) {
	t.Parallel()
	for _, move := range []struct {
		name  string
		state holdout.IntentState
	}{
		{"moved", approved(intentV2)},
		{"absent", holdout.IntentState{}},
	} {
		t.Run(move.name, func(t *testing.T) {
			t.Parallel()
			e := newEnv(t, s.nb)
			rev := e.active()
			e.failRun(rev, run1, asg1, credRunnerA)
			if got := e.storedState().Revisions[rev].Status; got != holdout.StatusFrozen {
				t.Fatalf("stored status %q, want frozen", got)
			}
			before := e.statusOf()
			e.intents.set(move.state)
			if _, err := e.store.IssueGrant(e.ctx(), credScheduler, runRecord(rev, run2, asg2)); !errors.Is(err, holdout.ErrStaleIntent) {
				t.Fatalf("grant after the intent %s: %v, want ErrStaleIntent", move.name, err)
			}
			if got := e.storedState().Revisions[rev].Status; got != holdout.StatusFrozen {
				t.Fatalf("stored status %q, want frozen (never marked stale)", got)
			}
			if st := e.statusOf(); st.Status != holdout.StatusFrozen || st.Eligible {
				t.Errorf("status while %s = %q eligible=%v, want frozen and not eligible", move.name, st.Status, st.Eligible)
			}
			e.intents.set(approved(intentV1))
			if d := cmp.Diff(before, e.statusOf()); d != "" {
				t.Errorf("status after the intent returned differs (-before +after):\n%s", d)
			}
			if _, err := e.store.IssueGrant(e.ctx(), credScheduler, runRecord(rev, run2, asg2)); err != nil {
				t.Errorf("grant after the intent returned: %v", err)
			}
		})
	}
}

// pendingEditNeverMarks pins that a pending edit with no approved intent refuses each write path without marking the
// revision stale, so re-approving the same intent revision restores it. INT-9
func (s scenarios) pendingEditNeverMarks(t *testing.T) {
	t.Parallel()
	cases := []struct {
		name string
		call func(e *env, rev holdout.Revision, g holdout.Grant) error
		want error
		// openReasons is what the refusal audits for Open.
		openReasons []string
	}{
		{"IssueGrant", func(e *env, rev holdout.Revision, _ holdout.Grant) error {
			_, err := e.store.IssueGrant(e.ctx(), credScheduler, runRecord(rev, run2, asg2))
			return err
		}, holdout.ErrIntentPending, nil},
		{"Open", func(e *env, _ holdout.Revision, g holdout.Grant) error {
			_, err := e.store.Open(e.ctx(), credRunnerA, run1, g.Attempt)
			return err
		}, holdout.ErrDenied, []string{reasonPending}},
		{"AttestCoverage", func(e *env, rev holdout.Revision, _ holdout.Grant) error {
			return e.store.AttestCoverage(e.ctx(), credReviewer, holdout.CoverageRequest{Suite: suite, Revision: rev, Disclosed: []string{caseA}})
		}, holdout.ErrIntentPending, nil},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			e := newEnv(t, s.nb)
			rev := e.active()
			g := e.grant(rev, run1, asg1)
			e.intents.set(holdout.IntentState{Pending: true})
			if err := tc.call(e, rev, g); !errors.Is(err, tc.want) {
				t.Fatalf("%s with a pending edit and no approved intent: %v, want %v", tc.name, err, tc.want)
			}
			if got := reasonsOf(e.entries(), targetOpen, outcomeDenied); !slices.Equal(got, tc.openReasons) {
				t.Errorf("open denial reasons %v, want %v", got, tc.openReasons)
			}
			if got := e.storedState().Revisions[rev].Status; got != holdout.StatusActive {
				t.Fatalf("stored status %q, want active (a pending edit never marks)", got)
			}
			e.intents.set(approved(intentV1))
			if st := e.statusOf(); !st.Eligible {
				t.Errorf("status after re-approval = %q eligible=%v, want eligible", st.Status, st.Eligible)
			}
			if _, err := e.store.Open(e.ctx(), credRunnerA, run1, g.Attempt); err != nil {
				t.Errorf("open after re-approval: %v", err)
			}
			if _, err := e.store.IssueGrant(e.ctx(), credScheduler, runRecord(rev, run2, asg2)); err != nil {
				t.Errorf("grant for a fresh run after re-approval: %v", err)
			}
		})
	}
}
