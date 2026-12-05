// Copyright 2026 The Lightsout Authors
// SPDX-License-Identifier: Apache-2.0

package holdouttest

import (
	"context"
	"errors"
	"fmt"
	"strings"
	"sync"
	"testing"

	"github.com/google/go-cmp/cmp"

	"github.com/elliott-davis/lightsout/internal/holdout"
)

const intentCanary = "intent-source-canary-21i"

// noCanary fails the test if any audit entry carries the intent source's error text.
func (e *env) noCanary() {
	e.t.Helper()
	entries := e.entries()
	for i := range entries {
		if strings.Contains(fmt.Sprintf("%+v", entries[i]), intentCanary) {
			e.t.Errorf("audit entry %d carries the intent source's error text", entries[i].Seq)
		}
	}
}

// A failing intent source is an error, never a stored status or a not-eligible report: Status fails closed with
// ErrIntentUnavailable, returns nothing, writes no ok entry and one refusal, and keeps the error text out of the
// audit log. An empty suite consults no intent source (INT-9, NFR-4).
func (s scenarios) statusIntentFailureIsAnError(t *testing.T) { // INT-9, NFR-4
	t.Parallel()
	for _, tc := range []struct {
		name  string
		setup func(t *testing.T) *env
	}{
		{"eligible active head", s.setupEligibleHead},
		{"proposed head", s.setupProposedHead},
		{"active head after a rejection", s.setupRejectedHead},
		{"unattestable head at the limit", s.setupUnattestableHead},
	} {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			e := tc.setup(t)
			okBefore := e.okCount(targetStatus)
			refBefore := reasonsOf(e.entries(), targetStatus, outcomeRefused)
			e.intents.fail(errors.New(intentCanary))
			got, err := e.store.Status(e.ctx(), credScheduler, suite)
			if !errors.Is(err, holdout.ErrIntentUnavailable) || errors.Is(err, holdout.ErrDenied) {
				t.Fatalf("status: %v, want ErrIntentUnavailable and not ErrDenied", err)
			}
			if diff := cmp.Diff(holdout.SuiteStatus{}, got); diff != "" {
				t.Errorf("status result (-want +got):\n%s", diff)
			}
			if n := e.okCount(targetStatus); n != okBefore {
				t.Errorf("ok status entries = %d, want %d", n, okBefore)
			}
			want := append(append([]string(nil), refBefore...), "intent-unavailable")
			if diff := cmp.Diff(want, reasonsOf(e.entries(), targetStatus, outcomeRefused)); diff != "" {
				t.Errorf("refusal reasons (-want +got):\n%s", diff)
			}
			e.noCanary()
		})
	}
	t.Run("empty suite", func(t *testing.T) {
		t.Parallel()
		e := newEnv(t, s.nb)
		e.intents.fail(errors.New(intentCanary))
		calls := e.intents.calls.Load()
		st, err := e.store.Status(e.ctx(), credScheduler, suite)
		if err != nil || st.Head != "" || !st.NeedsSuccessor {
			t.Fatalf("empty suite: %+v, %v; want no head and NeedsSuccessor", st, err)
		}
		if n := e.intents.calls.Load(); n != calls {
			t.Errorf("intent source calls = %d, want %d", n, calls)
		}
	})
}

// The setups of statusIntentFailureIsAnError are methods, not closures, so that function names no backend factory: its
// parallel subtests each open their own backend, and the parent opens none (INT-6, SEC-11).

func (s scenarios) setupEligibleHead(t *testing.T) *env {
	t.Helper()
	e := newEnv(t, s.nb)
	e.active()
	return e
}

func (s scenarios) setupProposedHead(t *testing.T) *env {
	t.Helper()
	e := newEnv(t, s.nb)
	e.propose(bundle("", intentV1))
	return e
}

func (s scenarios) setupRejectedHead(t *testing.T) *env {
	t.Helper()
	e := newEnv(t, s.nb)
	e.reject(e.propose(bundle("", intentV1)))
	n := bundle("", intentV1)
	n.Files[0].Bytes = []byte("second")
	if err := e.review(credReviewer, e.propose(n), intentV1); err != nil {
		t.Fatal(err)
	}
	return e
}

func (s scenarios) setupUnattestableHead(t *testing.T) *env {
	t.Helper()
	e, _ := s.unattestableAtLimit(t)
	return e
}

// Read fails closed the same way: no private byte leaves the store and no ok entry is written (INT-6, INT-9).
func (s scenarios) readIntentFailureIsAnError(t *testing.T) { // INT-6, INT-9
	t.Parallel()
	e := newEnv(t, s.nb)
	rev := e.active()
	okBefore := e.okCount(targetRead)
	refBefore := reasonsOf(e.entries(), targetRead, outcomeRefused)
	e.intents.fail(errors.New(intentCanary))
	got, err := e.store.Read(e.ctx(), "qe", suite, rev)
	if !errors.Is(err, holdout.ErrIntentUnavailable) {
		t.Fatalf("read: %v, want ErrIntentUnavailable", err)
	}
	if diff := cmp.Diff(holdout.RevisionView{}, got); diff != "" {
		t.Errorf("read result (-want +got):\n%s", diff)
	}
	if n := e.okCount(targetRead); n != okBefore {
		t.Errorf("ok read entries = %d, want %d", n, okBefore)
	}
	want := append(append([]string(nil), refBefore...), "intent-unavailable")
	if diff := cmp.Diff(want, reasonsOf(e.entries(), targetRead, outcomeRefused)); diff != "" {
		t.Errorf("refusal reasons (-want +got):\n%s", diff)
	}
	e.noCanary()
}

// recordingIntents wraps an intent source and records every suite it is asked about.
type recordingIntents struct {
	holdout.IntentSource
	mu     sync.Mutex
	suites []holdout.SuiteID
}

func (r *recordingIntents) Current(ctx context.Context, id holdout.SuiteID) (holdout.IntentState, error) {
	r.mu.Lock()
	r.suites = append(r.suites, id)
	r.mu.Unlock()
	return r.IntentSource.Current(ctx, id)
}

func (r *recordingIntents) asked() []holdout.SuiteID {
	r.mu.Lock()
	defer r.mu.Unlock()
	return append([]holdout.SuiteID(nil), r.suites...)
}

// A stored record whose bundle names another suite than the one the call was authorized for is a corrupt backend, and
// every operation that acts on it refuses with ErrConflict before any intent lookup, file read, state change or ok
// audit entry (INT-9, SEC-1). The positive control keeps the recorder check from being vacuous.
func (s scenarios) mismatchedStoredSuiteFailsClosed(t *testing.T) { // INT-9, SEC-1
	t.Parallel()
	other := holdout.SuiteID{Repo: suite.Repo, Issue: suite.Issue + 1}
	tamper := func(e *env) (*holdout.Store, *recordingIntents) {
		rec := &recordingIntents{IntentSource: e.intents}
		bad := e.storeWith(e.wrap(faultBackend{Backend: e.backend, state: func(st *holdout.State) {
			st.Revisions[st.Head].Bundle.Suite = other
		}}), func(c *holdout.Config) { c.Intents = rec })
		return bad, rec
	}
	t.Run("positive control: status asks once about the authorized suite", func(t *testing.T) {
		t.Parallel()
		e := newEnv(t, s.nb)
		e.active()
		rec := &recordingIntents{IntentSource: e.intents}
		ok := e.storeWith(e.top, func(c *holdout.Config) { c.Intents = rec })
		if _, err := ok.Status(e.ctx(), credScheduler, suite); err != nil {
			t.Fatal(err)
		}
		if diff := cmp.Diff([]holdout.SuiteID{suite}, rec.asked()); diff != "" {
			t.Errorf("intent lookups (-want +got):\n%s", diff)
		}
	})
	for _, tc := range []struct {
		name     string
		proposed bool // the case needs a proposed head, not an active one
		target   string
		call     func(e *env, bad *holdout.Store, rev holdout.Revision) (zero bool, err error)
	}{
		{"status of the head", false, targetStatus, func(e *env, bad *holdout.Store, _ holdout.Revision) (bool, error) {
			got, err := bad.Status(e.ctx(), credScheduler, suite)
			return cmp.Equal(holdout.SuiteStatus{}, got), err
		}},
		{"read", false, targetRead, func(e *env, bad *holdout.Store, rev holdout.Revision) (bool, error) {
			got, err := bad.Read(e.ctx(), "qe", suite, rev)
			return cmp.Equal(holdout.RevisionView{}, got), err
		}},
		{"review approve", true, targetReview, func(e *env, bad *holdout.Store, rev holdout.Revision) (bool, error) {
			got, err := bad.Review(e.ctx(), credReviewer, holdout.ReviewRequest{
				Suite: suite, Revision: rev, IntentRevision: intentV1, Verdict: holdout.VerdictApprove,
			})
			return cmp.Equal(holdout.ReviewResult{}, got), err
		}},
		{"review reject", true, targetReview, func(e *env, bad *holdout.Store, rev holdout.Revision) (bool, error) {
			got, err := bad.Review(e.ctx(), credReviewer, holdout.ReviewRequest{
				Suite: suite, Revision: rev, IntentRevision: intentV1, Verdict: holdout.VerdictReject,
				Reason: "does not match", Mismatched: []string{sc1},
			})
			return cmp.Equal(holdout.ReviewResult{}, got), err
		}},
		{"issue grant", false, targetIssueGrant, func(e *env, bad *holdout.Store, rev holdout.Revision) (bool, error) {
			got, err := bad.IssueGrant(e.ctx(), credScheduler, runRecord(rev, run1, asg1))
			return cmp.Equal(holdout.Grant{}, got), err
		}},
		{"open", false, targetOpen, func(e *env, bad *holdout.Store, rev holdout.Revision) (bool, error) {
			e.grant(rev, run1, asg1) // issued through the untampered store
			rd, err := bad.Open(e.ctx(), credRunnerA, run1, 1)
			return rd == nil, err
		}},
		{"attest coverage", false, targetAttest, func(e *env, bad *holdout.Store, rev holdout.Revision) (bool, error) {
			err := bad.AttestCoverage(e.ctx(), credReviewer, holdout.CoverageRequest{Suite: suite, Revision: rev, Disclosed: []string{caseA}})
			return true, err
		}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			e := newEnv(t, s.nb)
			var rev holdout.Revision
			if tc.proposed {
				rev = e.propose(bundle("", intentV1))
			} else {
				rev = e.active()
			}
			before, err := e.store.Read(e.ctx(), "qe", suite, rev)
			if err != nil {
				t.Fatal(err)
			}
			bad, rec := tamper(e)
			okBefore := e.okCount(tc.target)
			zero, err := tc.call(e, bad, rev)
			if !errors.Is(err, holdout.ErrConflict) {
				t.Fatalf("%s: %v, want ErrConflict", tc.name, err)
			}
			if !zero {
				t.Errorf("%s returned a non-zero result", tc.name)
			}
			if got := rec.asked(); len(got) != 0 {
				t.Errorf("%s asked the intent source about %+v, want no lookup", tc.name, got)
			}
			if n := e.okCount(tc.target); n != okBefore {
				t.Errorf("ok %s entries = %d, want %d", tc.target, n, okBefore)
			}
			after, err := e.store.Read(e.ctx(), "qe", suite, rev)
			if err != nil {
				t.Fatal(err)
			}
			if after.Status != before.Status {
				t.Errorf("stored status = %q, want %q", after.Status, before.Status)
			}
		})
	}
}
