// Copyright 2026 The Lightsout Authors
// SPDX-License-Identifier: Apache-2.0

package holdouttest

import (
	"errors"
	"slices"
	"testing"
	"time"

	"github.com/elliott-davis/lightsout/internal/audit"
	"github.com/elliott-davis/lightsout/internal/holdout"
	"github.com/elliott-davis/lightsout/internal/store"
)

// openCalls are the two runner entry points the halt fences.
func openCalls(e *env, rr holdout.RunRecord) map[string]func(cred holdout.Credential, runID string, attempt int) (*holdout.Reader, error) {
	return map[string]func(holdout.Credential, string, int) (*holdout.Reader, error){
		callOpen: func(cred holdout.Credential, runID string, attempt int) (*holdout.Reader, error) {
			return e.store.Open(e.ctx(), cred, runID, attempt)
		},
		callOpenPinned: func(cred holdout.Credential, runID string, attempt int) (*holdout.Reader, error) {
			return e.store.OpenPinned(e.ctx(), cred, runID, attempt, jobPinsOf(rr))
		},
	}
}

// wantUnopened asserts attempt 1 of run-1 was neither opened nor released, and nothing was opened on the audit chain.
func (e *env) wantUnopened() {
	e.t.Helper()
	if a := e.result(e.t).Attempts[0]; a.Opened || a.Released != "" || a.Recorded {
		e.t.Errorf("attempt 1 = %+v, want unopened, unreleased and unrecorded", a)
	}
	if slices.ContainsFunc(e.entries(), func(en audit.Entry) bool {
		return en.Target == targetOpen && en.Outcome != outcomeDenied && en.Outcome != outcomeRefused
	}) {
		e.t.Error("a successful holdout.open entry exists")
	}
}

func (s scenarios) openHaltedOpensNothing(t *testing.T) { // SEC-6
	t.Parallel()
	for _, name := range []string{callOpen, callOpenPinned} {
		t.Run(name, func(t *testing.T) {
			t.Parallel()
			e := newEnv(t, s.nb)
			rev := e.active()
			rr := runRecord(rev, run1, asg1)
			e.grant(rev, run1, asg1)
			call := openCalls(e, rr)[name]
			e.halt.set(true, nil)
			rd, err := call(credRunnerA, run1, 1)
			if !errors.Is(err, holdout.ErrHalted) || errors.Is(err, holdout.ErrDenied) {
				t.Fatalf("%s = %v, want ErrHalted and not ErrDenied", name, err)
			}
			if rd != nil {
				t.Error("a reader came back with the refusal")
			}
			e.wantUnopened()
			if got := reasonsOf(e.entries(), targetOpen, outcomeDenied); !slices.Equal(got, []string{reasonHalted}) {
				t.Errorf("denied reasons = %v, want [halted]", got)
			}
			// No attempt was burned: after the resume the same credential opens the same attempt.
			e.halt.set(false, nil)
			if rd, err = call(credRunnerA, run1, 1); err != nil || rd == nil {
				t.Fatalf("%s after the resume = %v, %v", name, rd, err)
			}
			if a := e.result(t).Attempts[0]; !a.Opened {
				t.Errorf("attempt 1 = %+v, want opened after the resume", a)
			}
		})
	}
}

func (s scenarios) openHaltReadFailsClosed(t *testing.T) { // SEC-6
	t.Parallel()
	for name, herr := range map[string]error{namePlainError: errors.New("halt row unreadable"), reasonRetry: store.ErrRetry} {
		t.Run(name, func(t *testing.T) {
			t.Parallel()
			for _, entry := range []string{callOpen, callOpenPinned} {
				t.Run(entry, func(t *testing.T) {
					t.Parallel()
					e := newEnv(t, s.nb)
					rev := e.active()
					rr := runRecord(rev, run1, asg1)
					e.grant(rev, run1, asg1)
					e.halt.set(false, herr)
					rd, err := openCalls(e, rr)[entry](credRunnerA, run1, 1)
					if !errors.Is(err, holdout.ErrHalted) || errors.Is(err, holdout.ErrDenied) {
						t.Fatalf("%s = %v, want ErrHalted and not ErrDenied", entry, err)
					}
					if rd != nil {
						t.Error("a reader came back with the refusal")
					}
					e.wantUnopened()
					if got := reasonsOf(e.entries(), targetOpen, outcomeDenied); !slices.Equal(got, []string{reasonHaltUnknown}) {
						t.Errorf("denied reasons = %v, want [halt-unknown]", got)
					}
				})
			}
		})
	}
}

// openAs calls Open, or OpenPinned with the run record's own pins, for the named run.
func openAs(e *env, pinned bool, cred holdout.Credential, runID string, attempt int, rr holdout.RunRecord) error {
	var err error
	if pinned {
		_, err = e.store.OpenPinned(e.ctx(), cred, runID, attempt, jobPinsOf(rr))
	} else {
		_, err = e.store.Open(e.ctx(), cred, runID, attempt)
	}
	return err
}

// refusalCase is one refusal that must come before the halt read.
type refusalCase struct {
	name  string
	want  string
	setup func(e *env, rev holdout.Revision, rr holdout.RunRecord)
	call  func(e *env, rr holdout.RunRecord, pinned bool) error
}

// wantRefusalBeforeHaltRead halts after the setup, makes the call and expects the case's denial without a halt read.
func wantRefusalBeforeHaltRead(t *testing.T, nb NewBackend, c refusalCase, entry string) {
	t.Helper()
	e := newEnv(t, nb)
	rev := e.active()
	rr := runRecord(rev, run1, asg1)
	e.grant(rev, run1, asg1)
	c.setup(e, rev, rr)
	e.halt.set(true, nil) // the halt lands after the setup
	shared0, now0 := e.halt.counts()
	err := c.call(e, rr, entry == callOpenPinned)
	if !errors.Is(err, holdout.ErrDenied) || errors.Is(err, holdout.ErrHalted) {
		t.Fatalf("%s = %v, want ErrDenied and not ErrHalted", entry, err)
	}
	got := reasonsOf(e.entries(), targetOpen, outcomeDenied)
	if len(got) == 0 || got[len(got)-1] != c.want {
		t.Errorf("denied reasons = %v, want last %q", got, c.want)
	}
	if shared, now := e.halt.counts(); shared != shared0 || now != now0 {
		t.Errorf("the refusal read the halt state %d and %d times", shared-shared0, now-now0)
	}
}

func (s scenarios) openRefusalBeforeHaltRead(t *testing.T) { // NFR-5
	t.Parallel()
	open := func(cred holdout.Credential, attempt int) func(e *env, rr holdout.RunRecord, pinned bool) error {
		return func(e *env, rr holdout.RunRecord, pinned bool) error {
			return openAs(e, pinned, cred, run1, attempt, rr)
		}
	}
	mustOpen := func(e *env, cred holdout.Credential, attempt int) {
		e.t.Helper()
		if _, err := e.store.Open(e.ctx(), cred, run1, attempt); err != nil {
			e.t.Fatal(err)
		}
	}
	cases := []refusalCase{
		{reasonReused, reasonReused, func(e *env, _ holdout.Revision, _ holdout.RunRecord) { mustOpen(e, credRunnerA, 1) }, open(credRunnerA, 1)},
		{reasonReleased, reasonReleased, func(e *env, _ holdout.Revision, rr holdout.RunRecord) {
			bad := jobPinsOf(rr)
			bad.Issue++
			if _, err := e.store.OpenPinned(e.ctx(), credRunnerA, run1, 1, bad); !errors.Is(err, holdout.ErrDenied) {
				e.t.Fatal(err)
			}
		}, open(credRunnerA, 1)},
		{reasonExpired, reasonExpired, func(e *env, _ holdout.Revision, _ holdout.RunRecord) { *e.now = e.now.Add(time.Hour + time.Minute) }, open(credRunnerA, 1)},
		{reasonUnusable, reasonUnusable, func(e *env, rev holdout.Revision, _ holdout.RunRecord) {
			next := e.propose(e.successor(rev, "next"))
			if err := e.review(credReviewer, next, intentV1); err != nil {
				e.t.Fatal(err)
			}
		}, open(credRunnerA, 1)},
		{reasonSession, reasonSession, func(e *env, rev holdout.Revision, _ holdout.RunRecord) {
			mustOpen(e, credRunnerA, 1)
			e.grant(rev, run1, asg2)
		}, open("runner-s1", 2)},
		{reasonFenced, reasonFenced, func(e *env, rev holdout.Revision, _ holdout.RunRecord) { e.grant(rev, run1, asg2) }, open(credRunnerA, 1)},
		{reasonAssignment, reasonAssignment, func(*env, holdout.Revision, holdout.RunRecord) {}, open(credRunnerB, 1)},
		{nameUnknownRun, reasonUnknown, func(*env, holdout.Revision, holdout.RunRecord) {}, func(e *env, rr holdout.RunRecord, pinned bool) error {
			return openAs(e, pinned, credRunnerA, "run-missing", 1, rr)
		}},
		{"stale intent", "stale", func(e *env, _ holdout.Revision, _ holdout.RunRecord) { e.intents.set(approved(intentV2)) }, open(credRunnerA, 1)},
		{"pending intent", reasonPending, func(e *env, _ holdout.Revision, _ holdout.RunRecord) {
			e.intents.set(holdout.IntentState{Approved: intentV1, Pending: true, ScenarioIDs: []string{sc1, sc2}})
		}, open(credRunnerA, 1)},
	}
	for _, c := range cases {
		t.Run(c.name, func(t *testing.T) {
			t.Parallel()
			for _, entry := range []string{callOpen, callOpenPinned} {
				t.Run(entry, func(t *testing.T) {
					t.Parallel()
					wantRefusalBeforeHaltRead(t, s.nb, c, entry)
				})
			}
		})
	}
	t.Run(reasonPins, func(t *testing.T) {
		t.Parallel()
		e := newEnv(t, s.nb)
		rev := e.active()
		rr := runRecord(rev, run1, asg1)
		e.grant(rev, run1, asg1)
		e.halt.set(true, nil)
		shared0, now0 := e.halt.counts()
		bad := jobPinsOf(rr)
		bad.Issue++
		if _, err := e.store.OpenPinned(e.ctx(), credRunnerA, run1, 1, bad); !errors.Is(err, holdout.ErrDenied) || errors.Is(err, holdout.ErrHalted) {
			t.Fatalf("OpenPinned = %v, want ErrDenied and not ErrHalted", err)
		}
		if got := reasonsOf(e.entries(), targetOpen, outcomeDenied); !slices.Equal(got, []string{reasonPins}) {
			t.Errorf("denied reasons = %v, want [pins]", got)
		}
		if a := e.result(t).Attempts[0]; a.Opened || a.Released != holdout.ReleasePins {
			t.Errorf("attempt 1 = %+v, want unopened and released with cause pins", a)
		}
		if shared, now := e.halt.counts(); shared != shared0 || now != now0 {
			t.Errorf("the refusal read the halt state %d and %d times", shared-shared0, now-now0)
		}
	})
}

func (s scenarios) openHaltReadInWriteTx(t *testing.T) { // SEC-6, NFR-5
	t.Parallel()
	t.Run("a RowsTx is read through its own reader", func(t *testing.T) {
		t.Parallel()
		e := newEnv(t, s.nb)
		sentinel := &sentinelReader{}
		e.store = e.storeOn(e.wrap(rowsBackend{Backend: e.raw, reader: sentinel}))
		rev := e.active()
		e.grant(rev, run1, asg1)
		shared0, now0 := e.halt.counts()
		if _, err := e.store.Open(e.ctx(), credRunnerA, run1, 1); err != nil {
			t.Fatal(err)
		}
		shared, now := e.halt.counts()
		if shared-shared0 != 1 || now-now0 != 0 {
			t.Errorf("HaltedShared calls = %d, HaltedNow calls = %d, want 1 and 0", shared-shared0, now-now0)
		}
		e.halt.mu.Lock()
		defer e.halt.mu.Unlock()
		if e.halt.reader != store.SharedReader(sentinel) {
			t.Errorf("HaltedShared got reader %v, want the write transaction's", e.halt.reader)
		}
	})
	t.Run("a plain transaction falls back to HaltedNow", func(t *testing.T) {
		t.Parallel()
		e := newEnv(t, s.nb)
		e.store = e.storeOn(plainBackend{Backend: e.backend})
		rev := e.active()
		e.grant(rev, run1, asg1)
		shared0, now0 := e.halt.counts()
		if _, err := e.store.Open(e.ctx(), credRunnerA, run1, 1); err != nil {
			t.Fatal(err)
		}
		if shared, now := e.halt.counts(); shared-shared0 != 0 || now-now0 != 1 {
			t.Errorf("HaltedShared calls = %d, HaltedNow calls = %d, want 0 and 1", shared-shared0, now-now0)
		}
	})
}

func (s scenarios) openDurableWithoutRowsTxFailsClosed(t *testing.T) { // SEC-6
	t.Parallel()
	for name, requireDurable := range map[string]bool{"durable required": true, "non-durable allowed": false} {
		t.Run(name, func(t *testing.T) {
			t.Parallel()
			e := newEnv(t, s.nb)
			inner := plainBackend{Backend: e.backend}
			e.store = e.storeOn(inner) // setup store: the plain backend serves rows
			rev := e.active()
			e.grant(rev, run1, asg1)
			shared0, now0 := e.halt.counts()
			st, err := holdout.New(holdout.Config{
				LayerCaps: LayerCaps(), Limits: FixedLimits(holdout.BaseRevisionLimit), Halt: e.halt, Backend: durableWrap{inner}, Verifier: fakeVerifier{m: workloads}, Intents: e.intents, Issues: e.issues, Audit: e.audit,
				Clock: func() time.Time { return *e.now }, GrantTTL: time.Hour, MaxRunDuration: 30 * time.Minute, AllowNonDurable: !requireDurable,
			})
			if err != nil {
				t.Fatal(err)
			}
			rr := runRecord(rev, run1, asg1)
			refusals := 0
			for entry, call := range map[string]func() (*holdout.Reader, error){
				callOpen:       func() (*holdout.Reader, error) { return st.Open(e.ctx(), credRunnerA, run1, 1) },
				callOpenPinned: func() (*holdout.Reader, error) { return st.OpenPinned(e.ctx(), credRunnerA, run1, 1, jobPinsOf(rr)) },
			} {
				rd, err := call()
				if !errors.Is(err, holdout.ErrHalted) || errors.Is(err, holdout.ErrDenied) {
					t.Fatalf("%s = %v, want ErrHalted (not ErrDenied)", entry, err)
				}
				if rd != nil {
					t.Errorf("%s: a reader came back with the refusal", entry)
				}
				e.wantUnopened()
				refusals++
				if got := reasonsOf(e.entries(), targetOpen, outcomeDenied); !slices.Equal(got, slices.Repeat([]string{reasonHaltUnknown}, refusals)) {
					t.Errorf("%s: denied reasons = %v, want %d x halt-unknown", entry, got, refusals)
				}
			}
			if shared, now := e.halt.counts(); shared != shared0 || now != now0 {
				t.Errorf("halt reads = %d, %d, want none", shared-shared0, now-now0)
			}
		})
	}
}
