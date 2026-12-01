// Copyright 2026 The Lightsout Authors
// SPDX-License-Identifier: Apache-2.0

package holdout_test

import (
	"errors"
	"slices"
	"testing"
	"time"

	"github.com/elliott-davis/lightsout/internal/audit"
	"github.com/elliott-davis/lightsout/internal/holdout"
	"github.com/elliott-davis/lightsout/internal/holdout/memholdout"
	"github.com/elliott-davis/lightsout/internal/store"
)

// openCalls are the two runner entry points the halt fences.
func openCalls(e *env, rr holdout.RunRecord) map[string]func(cred holdout.Credential, runID string, attempt int) (*holdout.Reader, error) {
	return map[string]func(holdout.Credential, string, int) (*holdout.Reader, error){
		"Open": func(cred holdout.Credential, runID string, attempt int) (*holdout.Reader, error) {
			return e.store.Open(e.ctx(), cred, runID, attempt)
		},
		"OpenPinned": func(cred holdout.Credential, runID string, attempt int) (*holdout.Reader, error) {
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
		return en.Target == "holdout.open" && en.Outcome != "denied" && en.Outcome != "refused"
	}) {
		e.t.Error("a successful holdout.open entry exists")
	}
}

func TestOpen_HaltedOpensNothing(t *testing.T) { // SEC-6
	t.Parallel()
	for _, name := range []string{"Open", "OpenPinned"} {
		t.Run(name, func(t *testing.T) {
			t.Parallel()
			e := newEnv(t)
			rev := e.active()
			rr := runRecord(rev, "run-1", "asg-1")
			e.grant(rev, "run-1", "asg-1")
			call := openCalls(e, rr)[name]
			e.halt.set(true, nil)
			rd, err := call("runner-a", "run-1", 1)
			if !errors.Is(err, holdout.ErrHalted) || errors.Is(err, holdout.ErrDenied) {
				t.Fatalf("%s = %v, want ErrHalted and not ErrDenied", name, err)
			}
			if rd != nil {
				t.Error("a reader came back with the refusal")
			}
			e.wantUnopened()
			if got := reasonsOf(e.entries(), "holdout.open", "denied"); !slices.Equal(got, []string{"halted"}) {
				t.Errorf("denied reasons = %v, want [halted]", got)
			}
			// No attempt was burned: after the resume the same credential opens the same attempt.
			e.halt.set(false, nil)
			if rd, err = call("runner-a", "run-1", 1); err != nil || rd == nil {
				t.Fatalf("%s after the resume = %v, %v", name, rd, err)
			}
			if a := e.result(t).Attempts[0]; !a.Opened {
				t.Errorf("attempt 1 = %+v, want opened after the resume", a)
			}
		})
	}
}

func TestOpen_HaltReadFailsClosed(t *testing.T) { // SEC-6
	t.Parallel()
	for name, herr := range map[string]error{"plain error": errors.New("halt row unreadable"), "retry": store.ErrRetry} {
		t.Run(name, func(t *testing.T) {
			t.Parallel()
			for _, entry := range []string{"Open", "OpenPinned"} {
				t.Run(entry, func(t *testing.T) {
					t.Parallel()
					e := newEnv(t)
					rev := e.active()
					rr := runRecord(rev, "run-1", "asg-1")
					e.grant(rev, "run-1", "asg-1")
					e.halt.set(false, herr)
					rd, err := openCalls(e, rr)[entry]("runner-a", "run-1", 1)
					if !errors.Is(err, holdout.ErrHalted) || errors.Is(err, holdout.ErrDenied) {
						t.Fatalf("%s = %v, want ErrHalted and not ErrDenied", entry, err)
					}
					if rd != nil {
						t.Error("a reader came back with the refusal")
					}
					e.wantUnopened()
					if got := reasonsOf(e.entries(), "holdout.open", "denied"); !slices.Equal(got, []string{"halt-unknown"}) {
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
func wantRefusalBeforeHaltRead(t *testing.T, c refusalCase, entry string) {
	t.Helper()
	e := newEnv(t)
	rev := e.active()
	rr := runRecord(rev, "run-1", "asg-1")
	e.grant(rev, "run-1", "asg-1")
	c.setup(e, rev, rr)
	e.halt.set(true, nil) // the halt lands after the setup
	shared0, now0 := e.halt.counts()
	err := c.call(e, rr, entry == "OpenPinned")
	if !errors.Is(err, holdout.ErrDenied) || errors.Is(err, holdout.ErrHalted) {
		t.Fatalf("%s = %v, want ErrDenied and not ErrHalted", entry, err)
	}
	got := reasonsOf(e.entries(), "holdout.open", "denied")
	if len(got) == 0 || got[len(got)-1] != c.want {
		t.Errorf("denied reasons = %v, want last %q", got, c.want)
	}
	if shared, now := e.halt.counts(); shared != shared0 || now != now0 {
		t.Errorf("the refusal read the halt state %d and %d times", shared-shared0, now-now0)
	}
}

func TestOpen_RefusalBeforeHaltRead(t *testing.T) { // NFR-5
	t.Parallel()
	open := func(cred holdout.Credential, attempt int) func(e *env, rr holdout.RunRecord, pinned bool) error {
		return func(e *env, rr holdout.RunRecord, pinned bool) error {
			return openAs(e, pinned, cred, "run-1", attempt, rr)
		}
	}
	mustOpen := func(e *env, cred holdout.Credential, attempt int) {
		e.t.Helper()
		if _, err := e.store.Open(e.ctx(), cred, "run-1", attempt); err != nil {
			e.t.Fatal(err)
		}
	}
	cases := []refusalCase{
		{"reused", "reused", func(e *env, _ holdout.Revision, _ holdout.RunRecord) { mustOpen(e, "runner-a", 1) }, open("runner-a", 1)},
		{"released", "released", func(e *env, _ holdout.Revision, rr holdout.RunRecord) {
			bad := jobPinsOf(rr)
			bad.Issue++
			if _, err := e.store.OpenPinned(e.ctx(), "runner-a", "run-1", 1, bad); !errors.Is(err, holdout.ErrDenied) {
				e.t.Fatal(err)
			}
		}, open("runner-a", 1)},
		{"expired", "expired", func(e *env, _ holdout.Revision, _ holdout.RunRecord) { *e.now = e.now.Add(time.Hour + time.Minute) }, open("runner-a", 1)},
		{"unusable", "unusable", func(e *env, rev holdout.Revision, _ holdout.RunRecord) {
			next := e.propose(e.successor(rev, "next"))
			if err := e.review("reviewer", next, intentV1); err != nil {
				e.t.Fatal(err)
			}
		}, open("runner-a", 1)},
		{"session", "session", func(e *env, rev holdout.Revision, _ holdout.RunRecord) {
			mustOpen(e, "runner-a", 1)
			e.grant(rev, "run-1", "asg-2")
		}, open("runner-s1", 2)},
		{"fenced", "fenced", func(e *env, rev holdout.Revision, _ holdout.RunRecord) { e.grant(rev, "run-1", "asg-2") }, open("runner-a", 1)},
		{"assignment", "assignment", func(*env, holdout.Revision, holdout.RunRecord) {}, open("runner-b", 1)},
		{"unknown run", "unknown", func(*env, holdout.Revision, holdout.RunRecord) {}, func(e *env, rr holdout.RunRecord, pinned bool) error {
			return openAs(e, pinned, "runner-a", "run-missing", 1, rr)
		}},
		{"stale intent", "stale", func(e *env, _ holdout.Revision, _ holdout.RunRecord) { e.intents.set(approved(intentV2)) }, open("runner-a", 1)},
		{"pending intent", "pending", func(e *env, _ holdout.Revision, _ holdout.RunRecord) {
			e.intents.set(holdout.IntentState{Approved: intentV1, Pending: true, ScenarioIDs: []string{"SC-1", "SC-2"}})
		}, open("runner-a", 1)},
	}
	for _, c := range cases {
		t.Run(c.name, func(t *testing.T) {
			t.Parallel()
			for _, entry := range []string{"Open", "OpenPinned"} {
				t.Run(entry, func(t *testing.T) {
					t.Parallel()
					wantRefusalBeforeHaltRead(t, c, entry)
				})
			}
		})
	}
	t.Run("pins", func(t *testing.T) {
		t.Parallel()
		e := newEnv(t)
		rev := e.active()
		rr := runRecord(rev, "run-1", "asg-1")
		e.grant(rev, "run-1", "asg-1")
		e.halt.set(true, nil)
		shared0, now0 := e.halt.counts()
		bad := jobPinsOf(rr)
		bad.Issue++
		if _, err := e.store.OpenPinned(e.ctx(), "runner-a", "run-1", 1, bad); !errors.Is(err, holdout.ErrDenied) || errors.Is(err, holdout.ErrHalted) {
			t.Fatalf("OpenPinned = %v, want ErrDenied and not ErrHalted", err)
		}
		if got := reasonsOf(e.entries(), "holdout.open", "denied"); !slices.Equal(got, []string{"pins"}) {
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

func TestOpen_HaltReadInWriteTx(t *testing.T) { // SEC-6, NFR-5
	t.Parallel()
	t.Run("a RowsTx is read through its own reader", func(t *testing.T) {
		t.Parallel()
		e := newEnv(t)
		sentinel := &sentinelReader{}
		e.store = e.storeOn(rowsBackend{Backend: memholdout.New(), reader: sentinel})
		rev := e.active()
		e.grant(rev, "run-1", "asg-1")
		shared0, now0 := e.halt.counts()
		if _, err := e.store.Open(e.ctx(), "runner-a", "run-1", 1); err != nil {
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
	t.Run("plain memholdout falls back to HaltedNow", func(t *testing.T) {
		t.Parallel()
		e := newEnv(t)
		rev := e.active()
		e.grant(rev, "run-1", "asg-1")
		shared0, now0 := e.halt.counts()
		if _, err := e.store.Open(e.ctx(), "runner-a", "run-1", 1); err != nil {
			t.Fatal(err)
		}
		if shared, now := e.halt.counts(); shared-shared0 != 0 || now-now0 != 1 {
			t.Errorf("HaltedShared calls = %d, HaltedNow calls = %d, want 0 and 1", shared-shared0, now-now0)
		}
	})
}

func TestOpen_DurableWithoutRowsTxFailsClosed(t *testing.T) { // SEC-6
	t.Parallel()
	for name, requireDurable := range map[string]bool{"with RequireDurable": true, "without RequireDurable": false} {
		t.Run(name, func(t *testing.T) {
			t.Parallel()
			e := newEnv(t)
			inner := memholdout.New()
			e.store = e.storeOn(inner) // setup store: the plain backend serves rows
			rev := e.active()
			e.grant(rev, "run-1", "asg-1")
			shared0, now0 := e.halt.counts()
			st, err := holdout.New(holdout.Config{
				Halt: e.halt, Backend: durableWrap{inner}, Verifier: fakeVerifier{m: workloads}, Intents: e.intents, Audit: e.audit,
				Clock: func() time.Time { return *e.now }, GrantTTL: time.Hour, MaxRunDuration: 30 * time.Minute, RequireDurable: requireDurable,
			})
			if err != nil {
				t.Fatal(err)
			}
			rr := runRecord(rev, "run-1", "asg-1")
			refusals := 0
			for entry, call := range map[string]func() (*holdout.Reader, error){
				"Open":       func() (*holdout.Reader, error) { return st.Open(e.ctx(), "runner-a", "run-1", 1) },
				"OpenPinned": func() (*holdout.Reader, error) { return st.OpenPinned(e.ctx(), "runner-a", "run-1", 1, jobPinsOf(rr)) },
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
				if got := reasonsOf(e.entries(), "holdout.open", "denied"); !slices.Equal(got, slices.Repeat([]string{"halt-unknown"}, refusals)) {
					t.Errorf("%s: denied reasons = %v, want %d x halt-unknown", entry, got, refusals)
				}
			}
			if shared, now := e.halt.counts(); shared != shared0 || now != now0 {
				t.Errorf("halt reads = %d, %d, want none", shared-shared0, now-now0)
			}
		})
	}
}
