// Copyright 2026 The Lightsout Authors
// SPDX-License-Identifier: Apache-2.0

package holdout_test

import (
	"context"
	"errors"
	"slices"
	"sync"
	"testing"
	"time"

	"github.com/elliott-davis/lightsout/internal/audit"
	"github.com/elliott-davis/lightsout/internal/holdout"
	"github.com/elliott-davis/lightsout/internal/holdout/memholdout"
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
func openedEnv(t *testing.T) (*env, holdout.Revision) {
	t.Helper()
	e := newEnv(t)
	rev := e.active()
	e.grant(rev, "run-1", "asg-1")
	if _, err := e.store.Open(e.ctx(), "runner-a", "run-1", 1); err != nil {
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
		if en.Target == "holdout.record-outcome" && en.Outcome != "denied" && en.Outcome != "refused" {
			out = append(out, en)
		}
	}
	return out
}

func TestRecordOutcome_HaltedRecordsNothing(t *testing.T) { // SEC-6
	t.Parallel()
	for name, out := range map[string]holdout.Outcome{
		"pass":    {Passed: true},
		"failure": failOut([]string{"SC-1"}),
	} {
		t.Run(name, func(t *testing.T) {
			t.Parallel()
			e, rev := openedEnv(t)
			e.halt.set(true, nil) // the halt lands after Open
			err := e.store.RecordOutcome(e.ctx(), "runner-a", "run-1", 1, out)
			if !errors.Is(err, holdout.ErrHalted) || errors.Is(err, holdout.ErrDenied) {
				t.Fatalf("RecordOutcome = %v, want ErrHalted and not ErrDenied", err)
			}
			e.recordedNothing(rev)
			if got := reasonsOf(e.entries(), "holdout.record-outcome", "denied"); !slices.Equal(got, []string{"halted"}) {
				t.Errorf("denied reasons = %v, want [halted]", got)
			}
		})
	}
}

func TestRecordOutcome_HaltRefusalLeavesAttemptRecordable(t *testing.T) { // SEC-6
	t.Parallel()
	e, _ := openedEnv(t)
	e.halt.set(true, nil)
	if err := e.store.RecordOutcome(e.ctx(), "runner-a", "run-1", 1, holdout.Outcome{Passed: true}); !errors.Is(err, holdout.ErrHalted) {
		t.Fatalf("halted RecordOutcome = %v", err)
	}
	e.halt.set(false, nil)
	if err := e.store.RecordOutcome(e.ctx(), "runner-a", "run-1", 1, holdout.Outcome{Passed: true}); err != nil {
		t.Fatalf("RecordOutcome after the halt cleared = %v", err)
	}
	if a := e.result(t).Attempts[0]; !a.Recorded || !a.Passed {
		t.Errorf("attempt = %+v, want a recorded pass", a)
	}
}

func TestRecordOutcome_HaltReadFailsClosed(t *testing.T) { // SEC-6
	t.Parallel()
	for name, herr := range map[string]error{
		"plain error": errors.New("halt row unreadable"),
		"retry":       store.ErrRetry,
	} {
		t.Run(name, func(t *testing.T) {
			t.Parallel()
			e, rev := openedEnv(t)
			e.halt.set(false, herr)
			err := e.store.RecordOutcome(e.ctx(), "runner-a", "run-1", 1, holdout.Outcome{Passed: true})
			if !errors.Is(err, holdout.ErrHalted) || errors.Is(err, holdout.ErrDenied) {
				t.Fatalf("RecordOutcome = %v, want ErrHalted", err)
			}
			e.recordedNothing(rev)
			if got := reasonsOf(e.entries(), "holdout.record-outcome", "denied"); !slices.Equal(got, []string{"halt-unknown"}) {
				t.Errorf("denied reasons = %v, want [halt-unknown]", got)
			}
		})
	}
}

func TestRecordOutcome_RefusalBeforeHaltRead(t *testing.T) { // NFR-5
	t.Parallel()
	pass := holdout.Outcome{Passed: true}
	cases := []struct {
		name   string
		reason string
		cred   holdout.Credential
		number int
		setup  func(e *env, rev holdout.Revision)
	}{
		{"replay of a recorded attempt", "recorded", "runner-a", 1, func(e *env, _ holdout.Revision) {
			if err := e.store.RecordOutcome(e.ctx(), "runner-a", "run-1", 1, pass); err != nil {
				e.t.Fatal(err)
			}
		}},
		{"foreign session", "session", "runner:asg-1", 1, func(*env, holdout.Revision) {}},
		{"at the report deadline", "late", "runner-a", 1, func(e *env, _ holdout.Revision) { *e.now = e.now.Add(31 * time.Minute) }},
		{"pass on a fenced attempt", "fenced-pass", "runner-a", 1, func(e *env, rev holdout.Revision) { e.grant(rev, "run-1", "asg-2") }},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			e, rev := openedEnv(t)
			tc.setup(e, rev)
			e.halt.set(true, nil)
			sharedBefore, nowBefore := e.halt.counts()
			err := e.store.RecordOutcome(e.ctx(), tc.cred, "run-1", tc.number, pass)
			if !errors.Is(err, holdout.ErrDenied) || errors.Is(err, holdout.ErrHalted) {
				t.Fatalf("RecordOutcome = %v, want ErrDenied", err)
			}
			if got := reasonsOf(e.entries(), "holdout.record-outcome", "denied"); len(got) == 0 || got[len(got)-1] != tc.reason {
				t.Errorf("denied reasons = %v, want last %q", got, tc.reason)
			}
			if shared, now := e.halt.counts(); shared != sharedBefore || now != nowBefore {
				t.Errorf("halt reads = %d, %d, want none for the refused call", shared-sharedBefore, now-nowBefore)
			}
		})
	}
}

// rowsBackend hands Update's function a WriteTx that is also a RowsTx.
type rowsBackend struct {
	holdout.Backend
	reader store.SharedReader
}

type rowsTx struct {
	holdout.WriteTx
	reader store.SharedReader
}

func (t rowsTx) Rows() store.SharedReader { return t.reader }

func (b rowsBackend) Update(ctx context.Context, s holdout.SuiteID, fn func(*holdout.State, holdout.WriteTx) error) error {
	return b.Backend.Update(ctx, s, func(st *holdout.State, tx holdout.WriteTx) error {
		return fn(st, rowsTx{WriteTx: tx, reader: b.reader})
	})
}

type sentinelReader struct{}

func (*sentinelReader) GetForShare(context.Context, store.Kind, string) (store.Row, error) {
	return store.Row{}, errors.New("sentinel")
}

func TestRecordOutcome_HaltReadInWriteTx(t *testing.T) { // SEC-6, NFR-5
	t.Parallel()
	t.Run("a RowsTx is read through its own reader", func(t *testing.T) {
		t.Parallel()
		e := newEnv(t)
		sentinel := &sentinelReader{}
		e.store = e.storeOn(rowsBackend{Backend: memholdout.New(), reader: sentinel})
		rev := e.active()
		e.grant(rev, "run-1", "asg-1")
		if _, err := e.store.Open(e.ctx(), "runner-a", "run-1", 1); err != nil {
			t.Fatal(err)
		}
		if err := e.store.RecordOutcome(e.ctx(), "runner-a", "run-1", 1, holdout.Outcome{Passed: true}); err != nil {
			t.Fatal(err)
		}
		shared, now := e.halt.counts()
		if shared != 1 || now != 0 {
			t.Errorf("HaltedShared calls = %d, HaltedNow calls = %d, want 1 and 0", shared, now)
		}
		e.halt.mu.Lock()
		defer e.halt.mu.Unlock()
		if e.halt.reader != store.SharedReader(sentinel) {
			t.Errorf("HaltedShared got reader %v, want the write transaction's", e.halt.reader)
		}
	})
	t.Run("plain memholdout falls back to HaltedNow", func(t *testing.T) {
		t.Parallel()
		e, _ := openedEnv(t)
		if err := e.store.RecordOutcome(e.ctx(), "runner-a", "run-1", 1, holdout.Outcome{Passed: true}); err != nil {
			t.Fatal(err)
		}
		if shared, now := e.halt.counts(); shared != 0 || now != 1 {
			t.Errorf("HaltedShared calls = %d, HaltedNow calls = %d, want 0 and 1", shared, now)
		}
	})
}

func TestRecordOutcome_DurableWithoutRowsTxFailsClosed(t *testing.T) { // SEC-6
	t.Parallel()
	e := newEnv(t)
	b := durableWrap{memholdout.New()}
	e.store = e.storeOn(b) // setup store: not RequireDurable
	rev := e.active()
	e.grant(rev, "run-1", "asg-1")
	if _, err := e.store.Open(e.ctx(), "runner-a", "run-1", 1); err != nil {
		t.Fatal(err)
	}
	strict, err := holdout.New(holdout.Config{
		Halt: e.halt, Backend: b, Verifier: fakeVerifier{m: workloads}, Intents: e.intents, Audit: e.audit,
		Clock: func() time.Time { return *e.now }, GrantTTL: time.Hour, MaxRunDuration: 30 * time.Minute, RequireDurable: true,
	})
	if err != nil {
		t.Fatal(err)
	}
	if err = strict.RecordOutcome(e.ctx(), "runner-a", "run-1", 1, holdout.Outcome{Passed: true}); !errors.Is(err, holdout.ErrHalted) || errors.Is(err, holdout.ErrDenied) {
		t.Fatalf("RecordOutcome = %v, want ErrHalted (not ErrDenied)", err)
	}
	e.recordedNothing(rev)
	if got := reasonsOf(e.entries(), "holdout.record-outcome", "denied"); !slices.Equal(got, []string{"halt-unknown"}) {
		t.Errorf("denied reasons = %v, want [halt-unknown]", got)
	}
	if shared, now := e.halt.counts(); shared != 0 || now != 0 {
		t.Errorf("halt reads = %d, %d, want none", shared, now)
	}
}

func TestRecordOutcome_DurableBackendWithoutRowsTxFailsClosedWithoutFlag(t *testing.T) { // SEC-6
	t.Parallel()
	e := newEnv(t)
	b := durableWrap{memholdout.New()}
	e.store = e.storeOn(b)
	rev := e.active()
	e.grant(rev, "run-1", "asg-1")
	if _, err := e.store.Open(e.ctx(), "runner-a", "run-1", 1); err != nil {
		t.Fatal(err)
	}
	lax, err := holdout.New(holdout.Config{
		Halt: e.halt, Backend: b, Verifier: fakeVerifier{m: workloads}, Intents: e.intents, Audit: e.audit,
		Clock: func() time.Time { return *e.now }, GrantTTL: time.Hour, MaxRunDuration: 30 * time.Minute,
	})
	if err != nil {
		t.Fatal(err)
	}
	if err = lax.RecordOutcome(e.ctx(), "runner-a", "run-1", 1, holdout.Outcome{Passed: true}); !errors.Is(err, holdout.ErrHalted) || errors.Is(err, holdout.ErrDenied) {
		t.Fatalf("RecordOutcome = %v, want ErrHalted (not ErrDenied)", err)
	}
	e.recordedNothing(rev)
	if got := reasonsOf(e.entries(), "holdout.record-outcome", "denied"); !slices.Equal(got, []string{"halt-unknown"}) {
		t.Errorf("denied reasons = %v, want [halt-unknown]", got)
	}
	if shared, now := e.halt.counts(); shared != 0 || now != 0 {
		t.Errorf("halt reads = %d, %d, want none (HaltedNow must not be called)", shared, now)
	}
}

func TestNew_RequiresHalt(t *testing.T) { // SEC-6
	t.Parallel()
	cfg := holdout.Config{
		Backend: memholdout.New(), Verifier: fakeVerifier{m: workloads}, Intents: &fakeIntents{}, Audit: &recordingAudit{},
		Clock: time.Now, MaxRunDuration: time.Minute,
	}
	if _, err := holdout.New(cfg); err == nil {
		t.Fatal("New without a halt state succeeded")
	}
	cfg.Halt = running{}
	if _, err := holdout.New(cfg); err != nil {
		t.Fatalf("New with a halt state: %v", err)
	}
}
