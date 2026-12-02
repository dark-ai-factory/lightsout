// Copyright 2026 The Lightsout Authors
// SPDX-License-Identifier: Apache-2.0

package holdouttest

import (
	"context"
	"errors"
	"slices"
	"sync"
	"testing"
	"time"

	"github.com/elliott-davis/lightsout/internal/audit"
	"github.com/elliott-davis/lightsout/internal/holdout"
	"github.com/elliott-davis/lightsout/internal/store"
)

// fakeHalt is a scripted halt state that counts its reads.
type fakeHalt struct {
	mu     sync.Mutex
	halted bool
	err    error
	shared int
	now    int
	reader store.SharedReader
}

func (f *fakeHalt) set(halted bool, err error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.halted, f.err = halted, err
}

func (f *fakeHalt) counts() (shared, now int) {
	f.mu.Lock()
	defer f.mu.Unlock()
	return f.shared, f.now
}

func (f *fakeHalt) HaltedShared(_ context.Context, r store.SharedReader) (bool, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.shared++
	f.reader = r
	return f.halted, f.err
}

func (f *fakeHalt) HaltedNow(context.Context) (bool, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.now++
	return f.halted, f.err
}

// opened returns an env with run-1 granted to asg-1 and opened by runner-a.
func openedEnv(t *testing.T, nb NewBackend) (*env, holdout.Revision) {
	t.Helper()
	e := newEnv(t, nb)
	rev := e.active()
	e.grant(rev, run1, asg1)
	if _, err := e.store.Open(e.ctx(), credRunnerA, run1, 1); err != nil {
		t.Fatal(err)
	}
	return e, rev
}

// recordedNothing asserts that attempt 1 of run-1 is opened without an outcome and the revision is not frozen.
func (e *env) recordedNothing(rev holdout.Revision) {
	e.t.Helper()
	res := e.result(e.t)
	if a := res.Attempts[0]; !a.Opened || a.Recorded {
		e.t.Errorf("attempt 1 = %+v, want opened and not recorded", a)
	}
	r, err := e.store.Read(e.ctx(), "qe", suite, rev)
	if err != nil {
		e.t.Fatal(err)
	}
	if r.Status != holdout.StatusActive {
		e.t.Errorf("revision status = %q, want active", r.Status)
	}
	if got := successes(e.entries()); len(got) != 0 {
		e.t.Errorf("record-outcome success entries = %d, want none", len(got))
	}
}

func successes(entries []audit.Entry) []audit.Entry {
	var out []audit.Entry
	for i := range entries {
		en := entries[i]
		if en.Target == "holdout.record-outcome" && en.Outcome != outcomeDenied && en.Outcome != outcomeRefused {
			out = append(out, en)
		}
	}
	return out
}

func (s scenarios) recordOutcomeHaltedRecordsNothing(t *testing.T) { // SEC-6
	t.Parallel()
	for name, out := range map[string]holdout.Outcome{
		namePass:  {Passed: true},
		"failure": failOut([]string{sc1}),
	} {
		t.Run(name, func(t *testing.T) {
			t.Parallel()
			e, rev := openedEnv(t, s.nb)
			e.halt.set(true, nil) // the halt lands after Open
			err := e.store.RecordOutcome(e.ctx(), credRunnerA, run1, 1, out)
			if !errors.Is(err, holdout.ErrHalted) || errors.Is(err, holdout.ErrDenied) {
				t.Fatalf("RecordOutcome = %v, want ErrHalted and not ErrDenied", err)
			}
			e.recordedNothing(rev)
			if got := reasonsOf(e.entries(), "holdout.record-outcome", outcomeDenied); !slices.Equal(got, []string{reasonHalted}) {
				t.Errorf("denied reasons = %v, want [halted]", got)
			}
		})
	}
}

func (s scenarios) recordOutcomeHaltReadFailsClosed(t *testing.T) { // SEC-6
	t.Parallel()
	for name, herr := range map[string]error{
		namePlainError: errors.New("halt row unreadable"),
		reasonRetry:    store.ErrRetry,
	} {
		t.Run(name, func(t *testing.T) {
			t.Parallel()
			e, rev := openedEnv(t, s.nb)
			e.halt.set(false, herr)
			err := e.store.RecordOutcome(e.ctx(), credRunnerA, run1, 1, holdout.Outcome{Passed: true})
			if !errors.Is(err, holdout.ErrHalted) || errors.Is(err, holdout.ErrDenied) {
				t.Fatalf("RecordOutcome = %v, want ErrHalted", err)
			}
			e.recordedNothing(rev)
			if got := reasonsOf(e.entries(), "holdout.record-outcome", outcomeDenied); !slices.Equal(got, []string{reasonHaltUnknown}) {
				t.Errorf("denied reasons = %v, want [halt-unknown]", got)
			}
		})
	}
}

func (s scenarios) recordOutcomeRefusalBeforeHaltRead(t *testing.T) { // NFR-5
	t.Parallel()
	pass := holdout.Outcome{Passed: true}
	cases := []struct {
		name   string
		reason string
		cred   holdout.Credential
		number int
		setup  func(e *env, rev holdout.Revision)
	}{
		{"replay of a recorded attempt", "recorded", credRunnerA, 1, func(e *env, _ holdout.Revision) {
			if err := e.store.RecordOutcome(e.ctx(), credRunnerA, run1, 1, pass); err != nil {
				e.t.Fatal(err)
			}
		}},
		{"foreign session", reasonSession, "runner:asg-1", 1, func(*env, holdout.Revision) {}},
		{"at the report deadline", reasonLate, credRunnerA, 1, func(e *env, _ holdout.Revision) { *e.now = e.now.Add(31 * time.Minute) }},
		{"pass on a fenced attempt", "fenced-pass", credRunnerA, 1, func(e *env, rev holdout.Revision) { e.grant(rev, run1, asg2) }},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			e, rev := openedEnv(t, s.nb)
			tc.setup(e, rev)
			e.halt.set(true, nil)
			sharedBefore, nowBefore := e.halt.counts()
			err := e.store.RecordOutcome(e.ctx(), tc.cred, run1, tc.number, pass)
			if !errors.Is(err, holdout.ErrDenied) || errors.Is(err, holdout.ErrHalted) {
				t.Fatalf("RecordOutcome = %v, want ErrDenied", err)
			}
			if got := reasonsOf(e.entries(), "holdout.record-outcome", outcomeDenied); len(got) == 0 || got[len(got)-1] != tc.reason {
				t.Errorf("denied reasons = %v, want last %q", got, tc.reason)
			}
			if shared, now := e.halt.counts(); shared != sharedBefore || now != nowBefore {
				t.Errorf("halt reads = %d, %d, want none for the refused call", shared-sharedBefore, now-nowBefore)
			}
		})
	}
}

// rowsBackend hands Update's function a WriteTx that is also a RowsTx and has no Auditor, whatever the backend's own
// transaction offers.
type rowsBackend struct {
	holdout.Backend
	reader store.SharedReader
}

type sentinelRowsTx struct {
	holdout.WriteTx
	reader store.SharedReader
}

func (t sentinelRowsTx) Rows() store.SharedReader { return t.reader }

func (b rowsBackend) Update(ctx context.Context, s holdout.SuiteID, fn func(*holdout.State, holdout.WriteTx) error) error {
	return b.Backend.Update(ctx, s, func(st *holdout.State, tx holdout.WriteTx) error {
		return fn(st, sentinelRowsTx{WriteTx: tx, reader: b.reader})
	})
}

type sentinelReader struct{}

func (*sentinelReader) GetForShare(context.Context, store.Kind, string) (store.Row, error) {
	return store.Row{}, errors.New("sentinel")
}

func (s scenarios) recordOutcomeHaltReadInWriteTx(t *testing.T) { // SEC-6, NFR-5
	t.Parallel()
	t.Run("a RowsTx is read through its own reader", func(t *testing.T) {
		t.Parallel()
		e := newEnv(t, s.nb)
		sentinel := &sentinelReader{}
		e.store = e.storeOn(e.wrap(rowsBackend{Backend: e.raw, reader: sentinel}))
		rev := e.active()
		e.grant(rev, run1, asg1)
		if _, err := e.store.Open(e.ctx(), credRunnerA, run1, 1); err != nil {
			t.Fatal(err)
		}
		shared0, now0 := e.halt.counts() // Open reads the halt state too
		if err := e.store.RecordOutcome(e.ctx(), credRunnerA, run1, 1, holdout.Outcome{Passed: true}); err != nil {
			t.Fatal(err)
		}
		shared, now := e.halt.counts()
		shared, now = shared-shared0, now-now0
		if shared != 1 || now != 0 {
			t.Errorf("HaltedShared calls = %d, HaltedNow calls = %d, want 1 and 0", shared, now)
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
		if _, err := e.store.Open(e.ctx(), credRunnerA, run1, 1); err != nil {
			t.Fatal(err)
		}
		shared0, now0 := e.halt.counts() // Open reads the halt state too
		if err := e.store.RecordOutcome(e.ctx(), credRunnerA, run1, 1, holdout.Outcome{Passed: true}); err != nil {
			t.Fatal(err)
		}
		if shared, now := e.halt.counts(); shared-shared0 != 0 || now-now0 != 1 {
			t.Errorf("HaltedShared calls = %d, HaltedNow calls = %d, want 0 and 1", shared-shared0, now-now0)
		}
	})
}

func (s scenarios) recordOutcomeDurableWithoutRowsTxFailsClosed(t *testing.T) { // SEC-6
	t.Parallel()
	e := newEnv(t, s.nb)
	inner := plainBackend{Backend: e.backend}
	e.store = e.storeOn(inner) // setup store: the plain backend serves rows
	rev := e.active()
	e.grant(rev, run1, asg1)
	if _, err := e.store.Open(e.ctx(), credRunnerA, run1, 1); err != nil {
		t.Fatal(err)
	}
	b := durableWrap{inner}
	shared0, now0 := e.halt.counts() // the setup Open's reads
	strict, err := holdout.New(holdout.Config{
		LayerCaps: LayerCaps(), Limits: FixedLimits(holdout.BaseRevisionLimit), Halt: e.halt, Backend: b, Verifier: fakeVerifier{m: workloads}, Intents: e.intents, Issues: e.issues, Audit: e.audit,
		Clock: func() time.Time { return *e.now }, GrantTTL: time.Hour, MaxRunDuration: 30 * time.Minute,
	})
	if err != nil {
		t.Fatal(err)
	}
	if err = strict.RecordOutcome(e.ctx(), credRunnerA, run1, 1, holdout.Outcome{Passed: true}); !errors.Is(err, holdout.ErrHalted) || errors.Is(err, holdout.ErrDenied) {
		t.Fatalf("RecordOutcome = %v, want ErrHalted (not ErrDenied)", err)
	}
	e.recordedNothing(rev)
	if got := reasonsOf(e.entries(), "holdout.record-outcome", outcomeDenied); !slices.Equal(got, []string{reasonHaltUnknown}) {
		t.Errorf("denied reasons = %v, want [halt-unknown]", got)
	}
	if shared, now := e.halt.counts(); shared != shared0 || now != now0 {
		t.Errorf("halt reads = %d, %d, want none", shared-shared0, now-now0)
	}
}

func (s scenarios) recordOutcomeDurableBackendWithoutRowsTxFailsClosedEvenWithAllowNonDurable(t *testing.T) { // SEC-6
	t.Parallel()
	e := newEnv(t, s.nb)
	inner := plainBackend{Backend: e.backend}
	e.store = e.storeOn(inner)
	rev := e.active()
	e.grant(rev, run1, asg1)
	if _, err := e.store.Open(e.ctx(), credRunnerA, run1, 1); err != nil {
		t.Fatal(err)
	}
	b := durableWrap{inner}
	shared0, now0 := e.halt.counts() // the setup Open's reads
	lax, err := holdout.New(holdout.Config{
		AllowNonDurable: true,
		LayerCaps:       LayerCaps(), Limits: FixedLimits(holdout.BaseRevisionLimit), Halt: e.halt, Backend: b, Verifier: fakeVerifier{m: workloads}, Intents: e.intents, Issues: e.issues, Audit: e.audit,
		Clock: func() time.Time { return *e.now }, GrantTTL: time.Hour, MaxRunDuration: 30 * time.Minute,
	})
	if err != nil {
		t.Fatal(err)
	}
	if err = lax.RecordOutcome(e.ctx(), credRunnerA, run1, 1, holdout.Outcome{Passed: true}); !errors.Is(err, holdout.ErrHalted) || errors.Is(err, holdout.ErrDenied) {
		t.Fatalf("RecordOutcome = %v, want ErrHalted (not ErrDenied)", err)
	}
	e.recordedNothing(rev)
	if got := reasonsOf(e.entries(), "holdout.record-outcome", outcomeDenied); !slices.Equal(got, []string{reasonHaltUnknown}) {
		t.Errorf("denied reasons = %v, want [halt-unknown]", got)
	}
	if shared, now := e.halt.counts(); shared != shared0 || now != now0 {
		t.Errorf("halt reads = %d, %d, want none (HaltedNow must not be called)", shared-shared0, now-now0)
	}
}
