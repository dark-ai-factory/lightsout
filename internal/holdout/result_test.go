// Copyright 2026 The Lightsout Authors
// SPDX-License-Identifier: Apache-2.0

package holdout_test

import (
	"errors"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/google/go-cmp/cmp"

	"github.com/elliott-davis/lightsout/internal/holdout"
)

func TestRecordOutcome_SymptomsValidated(t *testing.T) { // PIP-15
	t.Parallel()
	mm := holdout.SymptomMismatch
	for _, tc := range []struct {
		name string
		out  holdout.Outcome
		ok   bool
	}{
		{"valid", holdout.Outcome{FailedScenarios: []string{"SC-1", "SC-2"}, Symptoms: map[string]holdout.Symptom{"SC-1": mm, "SC-2": holdout.SymptomTimeout}}, true},
		{"missing a symptom", holdout.Outcome{FailedScenarios: []string{"SC-1", "SC-2"}, Symptoms: map[string]holdout.Symptom{"SC-1": mm}}, false},
		{"no symptoms at all", holdout.Outcome{FailedScenarios: []string{"SC-1"}}, false},
		{"extra key", holdout.Outcome{FailedScenarios: []string{"SC-1"}, Symptoms: map[string]holdout.Symptom{"SC-1": mm, "SC-2": mm}}, false},
		{"key outside the failed set", holdout.Outcome{FailedScenarios: []string{"SC-1"}, Symptoms: map[string]holdout.Symptom{"SC-2": mm}}, false},
		{"unknown symptom", holdout.Outcome{FailedScenarios: []string{"SC-1"}, Symptoms: map[string]holdout.Symptom{"SC-1": "CANARY free text"}}, false},
		{"symptoms on a pass", holdout.Outcome{Passed: true, Symptoms: map[string]holdout.Symptom{"SC-1": mm}}, false},
		{"failure with no failed ids", holdout.Outcome{}, false},
		{"failure with no failed ids but a symptom", holdout.Outcome{Symptoms: map[string]holdout.Symptom{"SC-1": mm}}, false},
		{"pass", holdout.Outcome{Passed: true}, true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			e := newEnv(t)
			rev := e.active()
			e.grant(rev, "run-1", "asg-1")
			if _, err := e.store.Open(e.ctx(), "runner-a", "run-1", 1); err != nil {
				t.Fatal(err)
			}
			err := e.store.RecordOutcome(e.ctx(), "runner-a", "run-1", 1, tc.out)
			if tc.ok != (err == nil) || !tc.ok && !errors.Is(err, holdout.ErrDenied) {
				t.Fatalf("RecordOutcome = %v, want ok=%v", err, tc.ok)
			}
			if !tc.ok {
				return
			}
			res, err := e.store.RunResult(e.ctx(), "scheduler", "run-1")
			if err != nil {
				t.Fatal(err)
			}
			if d := cmp.Diff(tc.out.Symptoms, res.Symptoms); d != "" {
				t.Errorf("symptoms (-want +got):\n%s", d)
			}
		})
	}
}

// twoAttempts grants and opens attempt 1 (runner-a), then grants and opens attempt 2 (runner-b), which fences 1.
func twoAttempts(t *testing.T, e *env) {
	t.Helper()
	rev := e.active()
	e.grant(rev, "run-1", "asg-1")
	if _, err := e.store.Open(e.ctx(), "runner-a", "run-1", 1); err != nil {
		t.Fatal(err)
	}
	e.grant(rev, "run-1", "asg-2")
	if _, err := e.store.Open(e.ctx(), "runner-b", "run-1", 2); err != nil {
		t.Fatal(err)
	}
}

func (e *env) result(t *testing.T) holdout.RunResult {
	t.Helper()
	res, err := e.store.RunResult(e.ctx(), "scheduler", "run-1")
	if err != nil {
		t.Fatal(err)
	}
	return res
}

func TestRunResult_Finality(t *testing.T) { // PIP-3, PIP-15
	t.Parallel()
	pass := holdout.Outcome{Passed: true}
	t.Run("a fenced opened attempt inside its deadline blocks a pass until it fails", func(t *testing.T) {
		t.Parallel()
		e := newEnv(t)
		twoAttempts(t, e)
		if err := e.store.RecordOutcome(e.ctx(), "runner-b", "run-1", 2, pass); err != nil {
			t.Fatal(err)
		}
		if res := e.result(t); res.Final || res.Passed || res.Settleable {
			t.Fatalf("pass with a live fenced attempt: %+v", res)
		}
		if err := e.store.RecordOutcome(e.ctx(), "runner-a", "run-1", 1, failOut([]string{"SC-2"})); err != nil {
			t.Fatal(err)
		}
		res := e.result(t)
		if !res.Final || res.Passed || !slices.Equal(res.FailedScenarios, []string{"SC-2"}) || res.Symptoms["SC-2"] != holdout.SymptomMismatch {
			t.Fatalf("after the fenced failure: %+v", res)
		}
	})
	t.Run("an unopened fenced attempt never blocks", func(t *testing.T) {
		t.Parallel()
		e := newEnv(t)
		rev := e.active()
		e.grant(rev, "run-1", "asg-1")
		e.grant(rev, "run-1", "asg-2")
		if _, err := e.store.Open(e.ctx(), "runner-b", "run-1", 2); err != nil {
			t.Fatal(err)
		}
		if err := e.store.RecordOutcome(e.ctx(), "runner-b", "run-1", 2, pass); err != nil {
			t.Fatal(err)
		}
		if res := e.result(t); !res.Final || !res.Passed || res.Settleable {
			t.Fatalf("unopened fenced attempt: %+v", res)
		}
	})
	t.Run("an opened attempt with no outcome is not final", func(t *testing.T) {
		t.Parallel()
		e := newEnv(t)
		twoAttempts(t, e)
		res := e.result(t)
		if res.Final || res.Passed || len(res.Attempts) != 2 || res.Record.CandidateSHA == "" || len(res.Scenarios) != 2 {
			t.Fatalf("no outcome yet: %+v", res)
		}
	})
}

func TestRunResult_SettleMakesPassFinal(t *testing.T) { // PIP-3
	t.Parallel()
	e := newEnv(t)
	twoAttempts(t, e)
	if err := e.store.RecordOutcome(e.ctx(), "runner-b", "run-1", 2, holdout.Outcome{Passed: true}); err != nil {
		t.Fatal(err)
	}
	*e.now = e.now.Add(31 * time.Minute)
	if res := e.result(t); res.Final || !res.Settleable {
		t.Fatalf("past the deadline: %+v", res)
	}
	res, err := e.store.SettleRun(e.ctx(), "scheduler", "run-1")
	if err != nil {
		t.Fatal(err)
	}
	if !res.Final || !res.Passed || res.Settleable || !res.Attempts[0].Abandoned {
		t.Fatalf("after settle: %+v", res)
	}
	if !strings.Contains(e.auditText(), "holdout.abandoned") || !strings.Contains(e.auditText(), "holdout.settle-run") {
		t.Error("settle left no audit entries")
	}
}

func TestSettleRun_LateFailureRefusedAfterSettle(t *testing.T) { // PIP-3, SEC-11
	t.Parallel()
	e := newEnv(t)
	twoAttempts(t, e)
	if err := e.store.RecordOutcome(e.ctx(), "runner-b", "run-1", 2, holdout.Outcome{Passed: true}); err != nil {
		t.Fatal(err)
	}
	*e.now = e.now.Add(31 * time.Minute)
	if _, err := e.store.SettleRun(e.ctx(), "scheduler", "run-1"); err != nil {
		t.Fatal(err)
	}
	*e.now = e.now.Add(-20 * time.Minute) // a stepped-back clock: before the deadline again
	if err := e.store.RecordOutcome(e.ctx(), "runner-a", "run-1", 1, failOut([]string{"SC-1"})); !errors.Is(err, holdout.ErrDenied) {
		t.Fatalf("late failure after settle: %v", err)
	}
	if !strings.Contains(e.auditText(), "late") {
		t.Error("the late refusal was not audited with reason late")
	}
	st, err := e.store.Status(e.ctx(), "scheduler", suite)
	if err != nil {
		t.Fatal(err)
	}
	if st.Status != holdout.StatusActive {
		t.Errorf("the revision is %q, want it not frozen", st.Status)
	}
	if res := e.result(t); !res.Final || !res.Passed {
		t.Errorf("the settled pass changed: %+v", res)
	}
}

func TestRunResult_DeniedBeforeRead(t *testing.T) { // SEC-11, AGT-2
	t.Parallel()
	e := newEnv(t)
	twoAttempts(t, e)
	calls := map[string]func(holdout.Credential, string) error{
		"run-result": func(c holdout.Credential, id string) error {
			_, err := e.store.RunResult(e.ctx(), c, id)
			return err
		},
		"settle-run": func(c holdout.Credential, id string) error {
			_, err := e.store.SettleRun(e.ctx(), c, id)
			return err
		},
	}
	for op, call := range calls {
		for _, cred := range []holdout.Credential{"coder", "pr-review", "qe", "reviewer", "runner-a", "unknown-credential", ""} {
			before := e.backend.calls.Load()
			errExisting, errMissing := call(cred, "run-1"), call(cred, "run-missing")
			if !errors.Is(errExisting, holdout.ErrDenied) || errExisting != errMissing { //nolint:errorlint // identity is the point: the very same sentinel
				t.Errorf("%s/%s: errors %v and %v, want the same ErrDenied", op, cred, errExisting, errMissing)
			}
			if n := e.backend.calls.Load() - before; n != 0 {
				t.Errorf("%s/%s: a denied caller caused %d backend calls", op, cred, n)
			}
		}
		if !strings.Contains(e.auditText(), "holdout."+op) {
			t.Errorf("%s: denials were not audited", op)
		}
	}
}

func TestRunResult_OtherRepoIsNotFound(t *testing.T) { // SEC-11
	t.Parallel()
	e := newEnv(t)
	twoAttempts(t, e)
	for _, id := range []string{"run-1", "run-missing"} {
		if _, err := e.store.RunResult(e.ctx(), "sched-other", id); !errors.Is(err, holdout.ErrNotFound) {
			t.Errorf("RunResult %s: %v", id, err)
		}
		if _, err := e.store.SettleRun(e.ctx(), "sched-other", id); !errors.Is(err, holdout.ErrNotFound) {
			t.Errorf("SettleRun %s: %v", id, err)
		}
	}
	if !strings.Contains(e.auditText(), "holdout.run-result") || !strings.Contains(e.auditText(), "holdout.settle-run") {
		t.Error("the refusals were not audited")
	}
}

func TestReader_BindingsAreCopies(t *testing.T) { // PIP-15
	t.Parallel()
	e := newEnv(t)
	rev := e.active()
	e.grant(rev, "run-1", "asg-1")
	rd, err := e.store.Open(e.ctx(), "runner-a", "run-1", 1)
	if err != nil {
		t.Fatal(err)
	}
	b := rd.Bindings()
	if len(b) != 2 || b[0].ScenarioID != "SC-1" || b[0].Entry != "case-a" || !slices.Equal(b[0].Private, []string{"case-a2", "case-a3"}) {
		t.Fatalf("bindings = %+v", b)
	}
	b[0].Entry, b[0].Private[0] = "x", "x"
	if again := rd.Bindings(); again[0].Entry != "case-a" || again[0].Private[0] != "case-a2" {
		t.Error("Bindings aliases the reader")
	}
}

// deniedLines counts audit entries that name op and a denied outcome.
func deniedLines(e *env, op string) int {
	n := 0
	for _, l := range strings.Split(e.auditText(), "\n") {
		if strings.Contains(l, "holdout."+op) && strings.Contains(strings.ToLower(l), "denied") {
			n++
		}
	}
	return n
}

func TestSchedulerRun_UnknownRunIsNotADenial(t *testing.T) { // SEC-11, PIP-3
	t.Parallel()
	e := newEnv(t)
	twoAttempts(t, e)
	if _, err := e.store.RunResult(e.ctx(), "scheduler", "run-missing"); !errors.Is(err, holdout.ErrNotFound) {
		t.Fatalf("RunResult of an unknown run: %v", err)
	}
	if _, err := e.store.SettleRun(e.ctx(), "scheduler", "run-missing"); !errors.Is(err, holdout.ErrNotFound) {
		t.Fatalf("SettleRun of an unknown run: %v", err)
	}
	for _, op := range []string{"run-result", "settle-run"} {
		if n := deniedLines(e, op); n != 0 {
			t.Errorf("%s: an unknown run wrote %d denied records", op, n)
		}
	}
	// A run in another repository is still a denial, with the same error.
	if _, err := e.store.RunResult(e.ctx(), "sched-other", "run-1"); !errors.Is(err, holdout.ErrNotFound) {
		t.Fatalf("RunResult of another repo's run: %v", err)
	}
	if _, err := e.store.SettleRun(e.ctx(), "sched-other", "run-1"); !errors.Is(err, holdout.ErrNotFound) {
		t.Fatalf("SettleRun of another repo's run: %v", err)
	}
	for _, op := range []string{"run-result", "settle-run"} {
		if n := deniedLines(e, op); n != 1 {
			t.Errorf("%s: another repo's run wrote %d denied records, want 1", op, n)
		}
	}
}
