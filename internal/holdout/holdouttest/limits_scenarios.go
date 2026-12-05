// Copyright 2026 The Lightsout Authors
// SPDX-License-Identifier: Apache-2.0

package holdouttest

import (
	"errors"
	"strconv"
	"strings"
	"testing"

	"github.com/google/go-cmp/cmp"

	"github.com/elliott-davis/lightsout/internal/holdout"
)

const targetStatus = "holdout.status"

// fill proposes and rejects n revisions, so the suite holds n more revisions and no head.
func (e *env) fill(n int) {
	e.t.Helper()
	have, _ := e.revisionCount()
	for i := range n {
		e.reject(e.propose(e.successor("", "fill-"+strconv.Itoa(have+i))))
	}
}

// okEntriesOf counts the ok audit entries of a target.
func (e *env) okEntriesOf(target string) int {
	n := 0
	entries := e.entries()
	for i := range entries {
		if entries[i].Target == target && entries[i].Outcome == outcomeOK {
			n++
		}
	}
	return n
}

// An owner raise reopens a suite closed at its base limit, a Correction of a frozen head included (PIP-15, INT-9).
func (s scenarios) proposeLimitRaiseReopensCorrection(t *testing.T) { // PIP-15, INT-9
	t.Parallel()
	e := newEnv(t, s.nb)
	e.fill(holdout.BaseRevisionLimit - 1)
	rev := e.active()
	e.failRun(rev, run1, asg1, credRunnerA)
	if n, _ := e.revisionCount(); n != holdout.BaseRevisionLimit {
		t.Fatalf("setup: %d revisions, want %d", n, holdout.BaseRevisionLimit)
	}
	if _, err := e.store.Propose(e.ctx(), "qe", capCorrection(e, rev)); !errors.Is(err, holdout.ErrLimit) {
		t.Fatalf("correction at the base limit: %v, want ErrLimit", err)
	}
	st, err := e.store.Status(e.ctx(), credScheduler, suite)
	if err != nil || !st.AtLimit || st.Limit != holdout.BaseRevisionLimit {
		t.Fatalf("status at the base limit: %+v, %v; want a suite at its limit", st, err)
	}
	e.limits.Set(suite, holdout.BaseRevisionLimit+holdout.RevisionRaiseStep)
	corr, err := e.store.Propose(e.ctx(), "qe", capCorrection(e, rev))
	if err != nil {
		t.Fatalf("correction after the raise: %v", err)
	}
	if n, head := e.revisionCount(); n != holdout.BaseRevisionLimit+1 || head != corr {
		t.Errorf("after the raise: %d revisions, head %q; want %d, %q", n, head, holdout.BaseRevisionLimit+1, corr)
	}
	if st, err = e.store.Status(e.ctx(), credScheduler, suite); err != nil || st.AtLimit || st.Limit != 48 || st.Head != corr {
		t.Errorf("status after the raise: %+v, %v", st, err)
	}
}

// A limit the source reports outside [BaseRevisionLimit, MaxRevisions] fails closed: an error that is not ErrLimit,
// nothing stored and no ok entry (INT-6, SEC-1).
func (s scenarios) limitOutOfRangeFailsClosed(t *testing.T) { // INT-6, SEC-1
	t.Parallel()
	for _, bad := range []int{holdout.BaseRevisionLimit - 1, holdout.MaxRevisions + 1} {
		t.Run(strconv.Itoa(bad), func(t *testing.T) {
			t.Parallel()
			e := newEnv(t, s.nb)
			e.fill(holdout.BaseRevisionLimit)
			e.limits.Set(suite, bad)
			e.assertLimitFailsClosed(nil)
		})
	}
}

func (s scenarios) limitErrorFailsClosed(t *testing.T) { // INT-6, SEC-1
	t.Parallel()
	e := newEnv(t, s.nb)
	e.fill(holdout.BaseRevisionLimit)
	boom := errors.New("limits unavailable")
	e.limits.SetErr(boom)
	e.assertLimitFailsClosed(boom)
}

// assertLimitFailsClosed expects Propose and Status to fail with an error that is not ErrLimit (and wraps want, if
// set), storing nothing and writing no ok entry.
func (e *env) assertLimitFailsClosed(want error) {
	e.t.Helper()
	n, head := e.revisionCount()
	okPropose, okStatus := e.okEntriesOf(targetPropose), e.okEntriesOf(targetStatus)
	_, perr := e.store.Propose(e.ctx(), "qe", e.successor("", "next"))
	_, serr := e.store.Status(e.ctx(), credScheduler, suite)
	for name, err := range map[string]error{"propose": perr, "status": serr} {
		switch {
		case err == nil:
			e.t.Errorf("%s: no error", name)
		case errors.Is(err, holdout.ErrLimit), errors.Is(err, holdout.ErrDenied):
			e.t.Errorf("%s: %v, want a plain failure", name, err)
		case want != nil && !errors.Is(err, want):
			e.t.Errorf("%s: %v does not wrap %v", name, err, want)
		}
	}
	if n2, head2 := e.revisionCount(); n2 != n || head2 != head {
		e.t.Errorf("state changed: %d revisions, head %q; want %d, %q", n2, head2, n, head)
	}
	if got := e.okEntriesOf(targetPropose); got != okPropose {
		e.t.Errorf("ok propose entries = %d, want %d", got, okPropose)
	}
	if got := e.okEntriesOf(targetStatus); got != okStatus {
		e.t.Errorf("ok status entries = %d, want %d", got, okStatus)
	}
}

// Below the base limit nothing is read: the limit cannot be lower than the base.
func (s scenarios) noLimitReadBelowBase(t *testing.T) { // PIP-15
	t.Parallel()
	e := newEnv(t, s.nb)
	e.fill(holdout.BaseRevisionLimit - 1)
	if _, err := e.store.Status(e.ctx(), credScheduler, suite); err != nil {
		t.Fatal(err)
	}
	e.propose(e.successor("", "last-below-base"))
	if got := e.limits.Calls(); got != 0 {
		t.Fatalf("limit reads below the base = %d, want 0", got)
	}
	if _, err := e.store.Status(e.ctx(), credScheduler, suite); err != nil {
		t.Fatal(err)
	}
	if got := e.limits.Calls(); got != 1 {
		t.Errorf("limit reads at the base = %d, want 1", got)
	}
}

func (s scenarios) statusReportsLimit(t *testing.T) { // PIP-15, INT-9
	t.Parallel()
	e := newEnv(t, s.nb)
	check := func(name string, wantLimit int, wantAt bool) {
		t.Helper()
		st, err := e.store.Status(e.ctx(), credScheduler, suite)
		if err != nil || st.Limit != wantLimit || st.AtLimit != wantAt {
			t.Errorf("%s: %+v, %v; want limit %d, at limit %v", name, st, err, wantLimit, wantAt)
		}
	}
	check("empty", holdout.BaseRevisionLimit, false)
	e.fill(holdout.BaseRevisionLimit - 1)
	check("one below the base", holdout.BaseRevisionLimit, false)
	e.fill(1)
	check("at the base", holdout.BaseRevisionLimit, true)
	e.limits.Set(suite, holdout.BaseRevisionLimit+holdout.RevisionRaiseStep)
	check("raised", holdout.BaseRevisionLimit+holdout.RevisionRaiseStep, false)
}

// A caller that may not read the status reads no limit (SEC-11).
func (s scenarios) statusDeniedReadsNoLimit(t *testing.T) { // SEC-11
	t.Parallel()
	e := newEnv(t, s.nb)
	e.fill(holdout.BaseRevisionLimit)
	for _, cred := range []holdout.Credential{credCoder, credRunnerA, credHuman, credQEOther, credUnknown} {
		if _, err := e.store.Status(e.ctx(), cred, suite); !errors.Is(err, holdout.ErrDenied) {
			t.Errorf("%s: %v, want ErrDenied", cred, err)
		}
	}
	if got := e.limits.Calls(); got != 0 {
		t.Errorf("limit reads by denied callers = %d, want 0", got)
	}
}

// The limit is read after the snapshot of the suite, so a raise that lands in between shows (never a stale
// AtLimit with an old limit).
func (s scenarios) statusLimitReadAfterSnapshot(t *testing.T) { // PIP-15
	t.Parallel()
	e := newEnv(t, s.nb)
	e.fill(holdout.BaseRevisionLimit)
	e.limits.OnCall = func(holdout.SuiteID) { e.limits.Set(suite, 48) }
	st, err := e.store.Status(e.ctx(), credScheduler, suite)
	if err != nil {
		t.Fatal(err)
	}
	if st.Limit != 48 || st.AtLimit {
		t.Errorf("status = limit %d, at limit %v; want 48, false", st.Limit, st.AtLimit)
	}
	if st.AtLimit && st.Limit == holdout.BaseRevisionLimit {
		t.Error("AtLimit reported with a stale limit")
	}
}

// Stuck means no revision can be added and none awaits review: only an owner raise moves the suite.
func (s scenarios) stuckPredicate(t *testing.T) { // PIP-15, P6
	t.Parallel()
	last := holdout.BaseRevisionLimit - 1
	stuck := func(t *testing.T, e *env) bool {
		t.Helper()
		st, err := e.store.Status(e.ctx(), credScheduler, suite)
		if err != nil || !st.AtLimit {
			t.Fatalf("status: %+v, %v; want a suite at its limit", st, err)
		}
		return st.Stuck()
	}
	t.Run("proposed head", func(t *testing.T) {
		t.Parallel()
		e := newEnv(t, s.nb)
		e.fill(last)
		e.propose(e.successor("", "pending"))
		if stuck(t, e) {
			t.Error("a head awaiting review is stuck")
		}
	})
	t.Run("rejected head", func(t *testing.T) {
		t.Parallel()
		e := newEnv(t, s.nb)
		e.fill(last + 1)
		if !stuck(t, e) {
			t.Error("a rejected suite at its limit is not stuck")
		}
	})
	t.Run("eligible head", func(t *testing.T) {
		t.Parallel()
		e := newEnv(t, s.nb)
		e.fill(last)
		e.active()
		if stuck(t, e) {
			t.Error("an eligible head is stuck")
		}
	})
	t.Run("frozen head", func(t *testing.T) {
		t.Parallel()
		e := newEnv(t, s.nb)
		e.fill(last)
		e.failRun(e.active(), run1, asg1, credRunnerA)
		if stuck(t, e) { // a frozen head is still eligible for a retry, so only a correction (not a run) is closed
			t.Error("a frozen, eligible head at the limit is stuck")
		}
	})
	t.Run("stale head", func(t *testing.T) {
		t.Parallel()
		e := newEnv(t, s.nb)
		e.fill(last)
		e.active()
		e.intents.set(approved(intentV2))
		if !stuck(t, e) {
			t.Error("a stale head at the limit is not stuck")
		}
	})
}

// A head that is ineligible for a transient reason needs no new revision, so the suite at its limit is not stuck. It
// becomes stuck once the approved intent moves on and only a successor can follow.
func (s scenarios) stuckNeedsSuccessor(t *testing.T) { // PIP-15, INT-9, P6
	t.Parallel()
	last := holdout.BaseRevisionLimit - 1
	status := func(t *testing.T, e *env) holdout.SuiteStatus {
		t.Helper()
		st, err := e.store.Status(e.ctx(), credScheduler, suite)
		if err != nil || !st.AtLimit {
			t.Fatalf("status: %+v, %v; want a suite at its limit", st, err)
		}
		return st
	}
	t.Run("pending edit over the same approved intent", func(t *testing.T) {
		t.Parallel()
		e := newEnv(t, s.nb)
		e.fill(last)
		e.active()
		e.intents.set(holdout.IntentState{Approved: intentV1, Pending: true, ScenarioIDs: []string{sc1, sc2}})
		if st := status(t, e); st.Eligible || st.Stuck() || st.NeedsSuccessor {
			t.Errorf("pending edit: %+v, want ineligible, not stuck", st)
		}
	})
	t.Run("pending edit with no approved intent", func(t *testing.T) { // the production source's shape
		t.Parallel()
		e := newEnv(t, s.nb)
		e.fill(last)
		e.active()
		e.intents.set(holdout.IntentState{Pending: true})
		if st := status(t, e); st.Eligible || st.NeedsSuccessor || st.Stuck() {
			t.Errorf("pending edit, no approved intent: %+v, want ineligible, not stuck", st)
		}
	})
	t.Run("intent source error", func(t *testing.T) { // INT-9: an error, never a stored status
		t.Parallel()
		e := newEnv(t, s.nb)
		e.fill(last)
		e.active()
		e.intents.fail(errors.New("intent source down"))
		if _, err := e.store.Status(e.ctx(), credScheduler, suite); !errors.Is(err, holdout.ErrIntentUnavailable) {
			t.Errorf("status with a failing intent source: %v, want ErrIntentUnavailable", err)
		}
	})
	t.Run("missing attestation", func(t *testing.T) {
		t.Parallel()
		e := newEnv(t, s.nb)
		e.fill(last - 1)
		a := e.active()
		if err := e.store.AttestCoverage(e.ctx(), credReviewer, holdout.CoverageRequest{Suite: suite, Revision: a, Disclosed: []string{caseA}}); err != nil {
			t.Fatal(err)
		}
		next := e.propose(e.successor(a, "successor"))
		if err := e.review(credReviewer, next, intentV1); err != nil {
			t.Fatal(err)
		}
		if st := status(t, e); st.Head != next || st.Eligible || st.Stuck() || st.NeedsSuccessor {
			t.Errorf("missing attestation: %+v, want ineligible, not stuck", st)
		}
	})
	t.Run("unattestable head", s.unattestableHead)
	t.Run("approved intent moved", func(t *testing.T) {
		t.Parallel()
		e := newEnv(t, s.nb)
		e.fill(last)
		e.active()
		e.intents.set(approved(intentV2))
		if st := status(t, e); st.Status != holdout.StatusStale || !st.NeedsSuccessor || !st.Stuck() {
			t.Errorf("moved intent: %+v, want stale and stuck", st)
		}
	})
}

func (s scenarios) suiteStatus(t *testing.T, e *env) holdout.SuiteStatus {
	t.Helper()
	st, err := e.store.Status(e.ctx(), credScheduler, suite)
	if err != nil || !st.AtLimit {
		t.Fatalf("status: %+v, %v; want a suite at its limit", st, err)
	}
	return st
}

// unattestableAtLimit returns an env at the revision limit whose head is approved but can never be attested: its
// scenario binds only cases an earlier attestation already disclosed.
func (s scenarios) unattestableAtLimit(t *testing.T) (*env, holdout.Revision) {
	t.Helper()
	last := holdout.BaseRevisionLimit - 1
	e := newEnv(t, s.nb)
	e.fill(last - 1)
	a := e.active()
	// A keeps case-a3 undisclosed, so this attestation stands.
	if err := e.store.AttestCoverage(e.ctx(), credReviewer, holdout.CoverageRequest{Suite: suite, Revision: a, Disclosed: []string{caseA, caseA2}}); err != nil {
		t.Fatal(err)
	}
	// B binds SC-1 to cases that are all disclosed already, so no attestation of B can pass coverage.
	b := e.successor(a, "unattestable")
	b.Scenarios[1].Private = []string{caseA2}
	next := e.propose(b)
	if err := e.review(credReviewer, next, intentV1); err != nil {
		t.Fatal(err)
	}
	var ce *holdout.CoverageError
	err := e.store.AttestCoverage(e.ctx(), credReviewer, holdout.CoverageRequest{Suite: suite, Revision: next, Disclosed: []string{caseA, caseA2}})
	if !errors.As(err, &ce) {
		t.Fatalf("attest B: %v, want a coverage error", err)
	}
	return e, next
}

// An approved head whose scenario binds only cases already disclosed can never be attested, so only a successor
// helps, whatever the intent state, including during a pending edit (PIP-15, INT-9). A failing intent source is
// an error, not a status (INT-9).
func (s scenarios) unattestableHead(t *testing.T) { // PIP-15, INT-9
	t.Parallel()
	for _, tc := range []struct {
		name   string
		tamper func(e *env)
	}{
		{"current intent", func(*env) {}},
		{"pending edit without approved intent", func(e *env) { e.intents.set(holdout.IntentState{Pending: true}) }},
		{"pending edit with approved intent", func(e *env) {
			e.intents.set(holdout.IntentState{Approved: intentV1, Pending: true, ScenarioIDs: []string{sc1, sc2}})
		}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			e, next := s.unattestableAtLimit(t)
			tc.tamper(e)
			st := s.suiteStatus(t, e)
			if st.Head != next || !st.AtLimit || st.Eligible || !st.NeedsSuccessor || !st.Stuck() {
				t.Errorf("unattestable head: %+v, want ineligible and stuck", st)
			}
		})
	}
	t.Run("intent source error", func(t *testing.T) {
		t.Parallel()
		e, _ := s.unattestableAtLimit(t)
		e.intents.fail(errors.New("intent source down"))
		if _, err := e.store.Status(e.ctx(), credScheduler, suite); !errors.Is(err, holdout.ErrIntentUnavailable) {
			t.Errorf("status with a failing intent source: %v, want ErrIntentUnavailable", err)
		}
	})
}

// HeadNumber is the head's depth in its Parent chain: public, stable per revision, never derived from the private bundle (INT-9, SEC-11).
func (s scenarios) statusHeadNumberIsStablePerRevision(t *testing.T) { // INT-9, SEC-11
	t.Parallel()
	status := func(t *testing.T, e *env) holdout.SuiteStatus {
		t.Helper()
		st, err := e.store.Status(e.ctx(), credScheduler, suite)
		if err != nil {
			t.Fatal(err)
		}
		return st
	}
	t.Run("revision chain", func(t *testing.T) {
		t.Parallel()
		e := newEnv(t, s.nb)
		if st := status(t, e); st.HeadNumber != 0 || st.Head != "" {
			t.Fatalf("empty suite: head %q number %d, want none", st.Head, st.HeadNumber)
		}
		rev := e.active()
		if st := status(t, e); st.HeadNumber != 1 || st.Head != rev {
			t.Fatalf("after the first revision: head %q number %d, want %q and 1", st.Head, st.HeadNumber, rev)
		}
		e.failRun(rev, run1, asg1, credRunnerA)
		corr := e.propose(capCorrection(e, rev))
		if st := status(t, e); st.HeadNumber != 2 || st.Head != corr {
			t.Fatalf("after a correction: head %q number %d, want %q and 2", st.Head, st.HeadNumber, corr)
		}
		// A rejected proposal is not counted: the head returns to its parent, which keeps its number.
		e.reject(corr)
		if st := status(t, e); st.Head != rev || st.HeadNumber != 1 {
			t.Fatalf("after the rejection: head %q number %d, want %q and 1", st.Head, st.HeadNumber, rev)
		}
		again := capCorrection(e, rev)
		again.Files[0].Bytes = []byte("corrected again") // the rejected bundle's content address is not reusable
		corr2 := e.propose(again)
		if st := status(t, e); st.HeadNumber != 2 || st.Head != corr2 {
			t.Fatalf("after the next proposal: head %q number %d, want %q and 2", st.Head, st.HeadNumber, corr2)
		}
	})
	// Rejected root revisions are leaves: the active one after them is number 1, whatever the limit.
	t.Run("rejected roots", func(t *testing.T) {
		t.Parallel()
		f := newEnv(t, s.nb)
		f.fill(holdout.BaseRevisionLimit - 1)
		if st := status(t, f); st.HeadNumber != 0 {
			t.Fatalf("a suite of rejected revisions has head number %d, want 0", st.HeadNumber)
		}
		last := f.active()
		if st := status(t, f); !st.AtLimit || st.HeadNumber != 1 || st.Head != last {
			t.Errorf("at the limit: head %q number %d limit %d at limit %v", st.Head, st.HeadNumber, st.Limit, st.AtLimit)
		}
	})
}

// A Parent chain the walk cannot follow (dangling parent, cycle, missing head record) is a corrupt backend: Status
// fails closed with ErrConflict, before any intent lookup and without an ok audit entry (INT-9, SEC-11). The positive
// control keeps the assertions from being vacuous.
func (s scenarios) statusBrokenParentChainFailsClosed(t *testing.T) { // INT-9, SEC-11
	t.Parallel()
	// twoRevisions returns an env whose head is a correction (number 2) of the first revision.
	twoRevisions := func(e *env) (root, head holdout.Revision) {
		root = e.active()
		e.failRun(root, run1, asg1, credRunnerA)
		return root, e.propose(capCorrection(e, root))
	}
	for _, tc := range []struct {
		name   string
		tamper func(st *holdout.State, root holdout.Revision)
		want   int // 0: the status must fail closed
	}{
		{"positive control: untampered chain", nil, 2},
		{"dangling parent", func(st *holdout.State, _ holdout.Revision) {
			st.Revisions[st.Head].Bundle.Parent = holdout.Revision("sha256:" + strings.Repeat("e", 64))
		}, 0},
		{"parent cycle", func(st *holdout.State, root holdout.Revision) {
			st.Revisions[root].Bundle.Parent = st.Head
		}, 0},
		{"missing head record", func(st *holdout.State, _ holdout.Revision) {
			delete(st.Revisions, st.Head)
		}, 0},
	} {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			e := newEnv(t, s.nb)
			root, _ := twoRevisions(e)
			rec := &recordingIntents{IntentSource: e.intents}
			bad := e.storeWith(e.wrap(faultBackend{Backend: e.backend, state: func(st *holdout.State) {
				if tc.tamper != nil {
					tc.tamper(st, root)
				}
			}}), func(c *holdout.Config) { c.Intents = rec })
			before := e.okCount(targetStatus)
			got, err := bad.Status(e.ctx(), credScheduler, suite)
			if tc.want != 0 {
				if err != nil || got.HeadNumber != tc.want {
					t.Fatalf("status: number %d, err %v, want number %d", got.HeadNumber, err, tc.want)
				}
				if e.okCount(targetStatus) != before+1 || len(rec.asked()) != 1 {
					t.Errorf("positive control: ok entries %d (was %d), intent lookups %d", e.okCount(targetStatus), before, len(rec.asked()))
				}
				return
			}
			if !errors.Is(err, holdout.ErrConflict) {
				t.Errorf("status: %v, want ErrConflict", err)
			}
			if !cmp.Equal(holdout.SuiteStatus{}, got) {
				t.Errorf("status returned data: %+v", got)
			}
			if n := e.okCount(targetStatus); n != before {
				t.Errorf("ok status entries %d, want %d", n, before)
			}
			if asked := rec.asked(); len(asked) != 0 {
				t.Errorf("intent lookups %v, want none", asked)
			}
		})
	}
}
