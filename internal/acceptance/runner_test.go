// Copyright 2026 The Lightsout Authors
// SPDX-License-Identifier: Apache-2.0

package acceptance_test

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"log/slog"
	"slices"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"github.com/google/go-cmp/cmp"

	"github.com/elliott-davis/lightsout/internal/acceptance"
	"github.com/elliott-davis/lightsout/internal/forge"
	"github.com/elliott-davis/lightsout/internal/holdout"
	"github.com/elliott-davis/lightsout/internal/loop"
	"github.com/elliott-davis/lightsout/internal/store"
)

func TestRunner_CoderCredentialDenied(t *testing.T) { // SEC-11, AGT-2
	t.Parallel()
	r := newRig(t)
	v := r.startedRun()
	job := r.disp.all()[0]
	ctx := t.Context()
	// A coder that got hold of the runner's assignment is still not a runner.
	r.creds.coder.Store(true)
	if err := r.runner.Run(ctx, job); !errors.Is(err, holdout.ErrDenied) {
		t.Fatalf("Run with a coder credential: %v", err)
	}
	for _, cred := range []holdout.Credential{"coder", "pr-reviewer", "coder-runner:" + holdout.Credential(job.Assignment)} {
		if _, err := r.ho.Open(ctx, cred, job.RunID, 1); !errors.Is(err, holdout.ErrDenied) {
			t.Errorf("%s Open: %v", cred, err)
		}
		if err := r.ho.RecordOutcome(ctx, cred, job.RunID, 1, holdout.Outcome{Passed: true}); !errors.Is(err, holdout.ErrDenied) {
			t.Errorf("%s RecordOutcome: %v", cred, err)
		}
		if _, err := r.ho.RunResult(ctx, cred, job.RunID); !errors.Is(err, holdout.ErrDenied) {
			t.Errorf("%s RunResult: %v", cred, err)
		}
		if _, err := r.ho.SettleRun(ctx, cred, job.RunID); !errors.Is(err, holdout.ErrDenied) {
			t.Errorf("%s SettleRun: %v", cred, err)
		}
	}
	// Nothing was opened or recorded: the run is where it was.
	if got := r.row(); got.State != "running" || got.Current.RunID != v.Current.RunID {
		t.Errorf("row = %+v", got)
	}
	if res, err := r.ho.RunResult(ctx, "scheduler", job.RunID); err != nil || res.Final || res.Attempts[0].Opened {
		t.Errorf("result = %+v, %v", res, err)
	}
}

func TestRunner_DriverErrorNotEchoed(t *testing.T) { // SEC-11
	t.Parallel()
	r := newRig(t)
	r.startedRun()
	r.driver.script(driverStep{err: fmt.Errorf("the suite %s failed at tests/%s_test.go", canary, canary)})
	err := r.runLatest()
	if !errors.Is(err, acceptance.ErrDriver) || errors.Unwrap(err) != nil || strings.Contains(err.Error(), canary) {
		t.Fatalf("error = %v, want the bare ErrDriver", err)
	}
	mustNotContain(t, "the log", r.logs.String(), canary)
	mustContain(t, "the log", r.logs.String(), "acceptance_driver_failed")
	res, rerr := r.ho.RunResult(t.Context(), "scheduler", r.disp.all()[0].RunID)
	if rerr != nil || !res.Final || res.Passed || !slices.Equal(res.FailedScenarios, []string{"persist", "toggle"}) {
		t.Fatalf("result = %+v, %v", res, rerr)
	}
	for id, sy := range res.Symptoms {
		if sy != holdout.SymptomError {
			t.Errorf("symptom of %s = %q", id, sy)
		}
	}
}

func TestRunner_MalformedReportRecordsNothing(t *testing.T) { // PIP-15
	t.Parallel()
	for name, rep := range map[string]acceptance.Report{
		"an unknown scenario":       {Scenarios: []acceptance.ScenarioReport{{ScenarioID: "ghost", Passed: true}}},
		"a duplicate scenario":      {Scenarios: []acceptance.ScenarioReport{{ScenarioID: "toggle", Passed: true}, {ScenarioID: "toggle", Passed: true}}},
		"a pass with a symptom":     {Scenarios: []acceptance.ScenarioReport{{ScenarioID: "toggle", Passed: true, Symptom: holdout.SymptomError}}},
		"a failure with no symptom": {Scenarios: []acceptance.ScenarioReport{{ScenarioID: "toggle"}}},
		"a free-text symptom":       {Scenarios: []acceptance.ScenarioReport{{ScenarioID: "toggle", Symptom: holdout.Symptom("CANARY text")}}},
	} {
		t.Run(name, func(t *testing.T) {
			t.Parallel()
			r := newRig(t)
			r.startedRun()
			r.driver.script(driverStep{report: rep})
			if err := r.runLatest(); !errors.Is(err, acceptance.ErrBadReport) {
				t.Fatalf("error = %v, want ErrBadReport", err)
			}
			res, err := r.ho.RunResult(t.Context(), "scheduler", r.disp.all()[0].RunID)
			if err != nil || res.Final || res.Attempts[0].Recorded || !res.Attempts[0].Opened {
				t.Fatalf("result = %+v, %v; want an opened attempt with nothing recorded", res, err)
			}
		})
	}
}

func TestRunner_MissingScenarioIsNotRun(t *testing.T) { // PIP-15
	t.Parallel()
	r := newRig(t)
	r.startedRun()
	r.finishRun(driverStep{report: acceptance.Report{Scenarios: []acceptance.ScenarioReport{{ScenarioID: "persist", Passed: true}}}})
	v := r.wantState("repairing")
	got := map[string]string{}
	for _, x := range v.Current.Results {
		got[x.ScenarioID] = fmt.Sprintf("%v/%s", x.Passed, x.Symptom)
	}
	if got["toggle"] != "false/not-run" || got["persist"] != "true/" {
		t.Errorf("results = %v", got)
	}
}

// running is a halt reader that never halts.
type running struct{}

func (running) HaltedNow(context.Context) (bool, error) { return false, nil }

// recordingStore wraps the holdout store to count calls and fail RecordOutcome.
type recordingStore struct {
	acceptance.RunnerStore
	opens, records atomic.Int64
	failFirst      int64
	failWith       error
}

func (s *recordingStore) OpenPinned(ctx context.Context, c holdout.Credential, id string, n int, want holdout.JobPins) (*holdout.Reader, error) {
	s.opens.Add(1)
	return s.RunnerStore.OpenPinned(ctx, c, id, n, want)
}

func (s *recordingStore) RecordOutcome(ctx context.Context, c holdout.Credential, id string, n int, out holdout.Outcome) error {
	if s.records.Add(1) <= s.failFirst {
		return s.failWith
	}
	return s.RunnerStore.RecordOutcome(ctx, c, id, n, out)
}

func (r *rig) runnerOn(rs acceptance.RunnerStore, halt acceptance.Halt) *acceptance.Runner {
	r.t.Helper()
	rn, err := acceptance.NewRunner(acceptance.RunnerDeps{
		Store: rs, Driver: r.driver, Waker: acceptance.StoreWaker{Store: r.st, Forge: forgeName}, Credentials: r.creds, Halt: halt, Clock: r.now,
		Logger: slog.New(slog.NewJSONHandler(r.logs, nil)),
	})
	if err != nil {
		r.t.Fatal(err)
	}
	return rn
}

func TestRunner_RecordOutcomeRetriedInProcess(t *testing.T) { // PIP-15
	t.Parallel()
	t.Run("one transient fault then success", func(t *testing.T) {
		t.Parallel()
		r := newRig(t)
		r.startedRun()
		rs := &recordingStore{RunnerStore: r.ho, failFirst: 1, failWith: errors.New("connection reset")}
		r.driver.script(allPass())
		if err := r.runnerOn(rs, running{}).Run(t.Context(), r.disp.all()[0]); err != nil {
			t.Fatal(err)
		}
		if rs.opens.Load() != 1 || rs.records.Load() != 2 {
			t.Errorf("%d opens and %d records, want 1 and 2 (Open is one-shot)", rs.opens.Load(), rs.records.Load())
		}
		r.mustReread()
		r.wantState("passed")
	})
	t.Run("a denial is not retried", func(t *testing.T) {
		t.Parallel()
		r := newRig(t)
		r.startedRun()
		rs := &recordingStore{RunnerStore: r.ho, failFirst: 10, failWith: holdout.ErrDenied}
		r.driver.script(allPass())
		if err := r.runnerOn(rs, running{}).Run(t.Context(), r.disp.all()[0]); !errors.Is(err, holdout.ErrDenied) {
			t.Fatalf("error = %v", err)
		}
		if rs.records.Load() != 1 {
			t.Errorf("%d record attempts after a denial, want 1", rs.records.Load())
		}
	})
	t.Run("a persistent fault gives up after three", func(t *testing.T) {
		t.Parallel()
		r := newRig(t)
		r.startedRun()
		rs := &recordingStore{RunnerStore: r.ho, failFirst: 10, failWith: errors.New("down")}
		r.driver.script(allPass())
		if err := r.runnerOn(rs, running{}).Run(t.Context(), r.disp.all()[0]); err == nil {
			t.Fatal("no error")
		}
		if rs.records.Load() != 3 {
			t.Errorf("%d record attempts, want 3", rs.records.Load())
		}
	})
}

func TestRunner_HaltedDoesNotOpen(t *testing.T) { // SEC-6
	t.Parallel()
	r := newRig(t)
	r.startedRun()
	rs := &recordingStore{RunnerStore: r.ho}
	r.halt.halted.Store(true)
	err := r.runnerOn(rs, r.halt).Run(t.Context(), r.disp.all()[0])
	if !errors.Is(err, acceptance.ErrHalted) || !errors.Is(err, loop.ErrHalted) {
		t.Fatalf("error = %v", err)
	}
	if rs.opens.Load() != 0 || r.driver.calls != 0 {
		t.Errorf("%d opens and %d driver calls while halted", rs.opens.Load(), r.driver.calls)
	}
	// After the resume the attempt is still openable: nothing was spent.
	r.halt.halted.Store(false)
	r.driver.script(allPass())
	if err = r.runnerOn(rs, r.halt).Run(t.Context(), r.disp.all()[0]); err != nil {
		t.Fatal(err)
	}
}

func TestRunner_DriverSeesBindingsOnly(t *testing.T) { // SEC-11
	t.Parallel()
	r := newRig(t)
	r.startedRun()
	r.driver.script(allPass())
	if err := r.runLatest(); err != nil {
		t.Fatal(err)
	}
	if len(r.driver.saw) != 1 || len(r.driver.saw[0].Bindings) != 2 || r.driver.saw[0].Job.RunID == "" {
		t.Fatalf("driver input = %+v", r.driver.saw)
	}
}

type rowCase struct {
	name    string
	id      func(r *rig) string
	payload func(r *rig) string
	schema  int
}

func strictCases() []rowCase {
	feature := func(r *rig) string { return "f:" + r.issue.NodeID }
	ledger := func(r *rig) string { return acceptance.LedgerRowID(r.issue.NodeID, r.repo, r.issue.Number) }
	open := func(r *rig) string { return "open:" + string(r.repo) }
	ledgerJSON := func(repo string, issue int, extra string, v int) string {
		return fmt.Sprintf(`{"v":%d,"repo":%q,"issue":%d,"overflow":false,"entries":[]%s}`, v, repo, issue, extra)
	}
	return []rowCase{
		{"feature row, an unknown member", feature, func(r *rig) string { return featureJSON(r, `,"extra":1`, 1) }, 1},
		{"feature row, an unknown member of carried", feature, func(r *rig) string {
			return strings.Replace(featureJSON(r, ``, 1), `"carried":null`, `"carried":[{"repo":"x","pr":1,"extra":1}]`, 1)
		}, 1},
		{"feature row, a wrong payload version", feature, func(r *rig) string { return featureJSON(r, ``, 2) }, 1},
		{"feature row, a wrong schema version", feature, func(r *rig) string { return featureJSON(r, ``, 1) }, 2},
		{"merge ledger, an unknown member", ledger, func(r *rig) string {
			return ledgerJSON(string(r.repo), r.issue.Number, `,"extra":1`, 1)
		}, 1},
		{"merge ledger, a wrong payload version", ledger, func(r *rig) string { return ledgerJSON(string(r.repo), r.issue.Number, ``, 2) }, 1},
		{"merge ledger, another place's repository", ledger, func(r *rig) string { return ledgerJSON("other/repo", r.issue.Number, ``, 1) }, 1},
		{"merge ledger, another place's issue", ledger, func(r *rig) string { return ledgerJSON(string(r.repo), r.issue.Number+7, ``, 1) }, 1},
		{"open set, an unknown member", open, func(*rig) string { return `{"v":1,"entries":[],"extra":1}` }, 1},
		{"open set, a wrong payload version", open, func(*rig) string { return `{"v":2,"entries":[]}` }, 1},
		{"open set, entries out of order", open, func(*rig) string {
			return `{"v":1,"entries":[{"number":5,"after":"2026-11-21T12:00:00Z"},{"number":3,"after":"2026-11-21T12:00:00Z"}]}`
		}, 1},
	}
}

func TestState_StrictDecode(t *testing.T) { // PIP-3
	t.Parallel()
	for _, tc := range strictCases() {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			r := newRig(t)
			row := store.Row{Kind: store.KindAcceptance, ID: tc.id(r), Repo: string(r.repo), SchemaVersion: tc.schema, Payload: json.RawMessage(tc.payload(r))}
			if err := r.st.Tx(t.Context(), func(ctx context.Context, tx store.Txn) error {
				_, err := tx.Put(ctx, row, 0, "")
				return err
			}); err != nil {
				t.Fatal(err)
			}
			r.mergePRNoObserve(101, sha1)
			// Every path that reads the row refuses it.
			for what, err := range r.readersOf(tc.name) {
				if err == nil {
					t.Errorf("%s accepted the row", what)
				}
			}
			// And none writes over it.
			got, _ := r.rowRaw(row.ID)
			var gotAny, wantAny any
			if err := json.Unmarshal(got.Payload, &gotAny); err != nil {
				t.Fatal(err)
			}
			if err := json.Unmarshal([]byte(tc.payload(r)), &wantAny); err != nil {
				t.Fatal(err)
			}
			if d := cmp.Diff(wantAny, gotAny); d != "" || got.Version != 1 {
				t.Errorf("the row was overwritten (version %d): %s", got.Version, d)
			}
		})
	}
}

// readersOf runs every reader of the row the case planted and returns each one's error: the re-read and the function
// it returns, the merge observation, and the poll.
func (r *rig) readersOf(name string) map[string]error {
	out := map[string]error{}
	fn, err := r.fn()
	if err == nil {
		err = r.apply(fn)
	}
	out["RereadAcceptance"] = err
	switch {
	case strings.HasPrefix(name, "feature"):
		// Only the re-read reads the feature row.
	case strings.HasPrefix(name, "merge ledger"):
		out["MergeObserved"] = r.svc.MergeObserved(r.t.Context(), r.repo, mergeOfFeature(r, 101, sha1))
	default:
		out["MergeObserved"] = r.svc.MergeObserved(r.t.Context(), r.repo, mergeOfFeature(r, 101, sha1))
		out["the poll"] = r.svc.Task().Run(r.t.Context())
	}
	return out
}

func featureJSON(r *rig, extra string, v int) string {
	return fmt.Sprintf(`{"v":%d,"node":%q,"repo":%q,"issue":%d,"switch_key":"","state":"waiting","wait_reason":"","seq":0,"repairs":0,"refunded":null,`+
		`"pinned":"","intent_revision":"","passed_plan_revision":"","paged":null,"offenders":null,"carried":null,"carried_overflow":false,`+
		`"observed_run":"","current":null,"history":null%s}`,
		v, r.issue.NodeID, string(r.repo), r.issue.Number, extra)
}

// mergePRNoObserve records a merge in verify's rows only.
func (r *rig) mergePRNoObserve(pr int, commit string) {
	r.merges.mu.Lock()
	defer r.merges.mu.Unlock()
	r.merges.by[pr] = mergeRecordOf(commit, r.now())
}

// countingWaker counts the wakes and forwards to the real waker.
type countingWaker struct {
	acceptance.Waker
	wakes atomic.Int64
}

func (w *countingWaker) Wake(ctx context.Context, repo forge.RepoID, issue int) error {
	w.wakes.Add(1)
	return w.Waker.Wake(ctx, repo, issue)
}

// commitThenFailStore makes the real record, then reports a transient failure on its first call.
type commitThenFailStore struct {
	acceptance.RunnerStore
	records atomic.Int64
}

func (s *commitThenFailStore) RecordOutcome(ctx context.Context, c holdout.Credential, id string, n int, out holdout.Outcome) error {
	err := s.RunnerStore.RecordOutcome(ctx, c, id, n, out)
	if s.records.Add(1) == 1 && err == nil {
		return errors.New("connection reset after commit")
	}
	return err
}

func (r *rig) runnerWith(rs acceptance.RunnerStore, w acceptance.Waker) *acceptance.Runner {
	r.t.Helper()
	rn, err := acceptance.NewRunner(acceptance.RunnerDeps{
		Store: rs, Driver: r.driver, Waker: w, Credentials: r.creds, Halt: r.halt, Clock: r.now, Logger: slog.New(slog.NewJSONHandler(r.logs, nil)),
	})
	if err != nil {
		r.t.Fatal(err)
	}
	return rn
}

func TestRunner_RetryAfterCommittedRecordWakes(t *testing.T) { // P6, PIP-15
	t.Parallel()
	r := newRig(t)
	r.startedRun()
	rs := &commitThenFailStore{RunnerStore: r.ho}
	w := &countingWaker{Waker: acceptance.StoreWaker{Store: r.st, Forge: forgeName}}
	r.driver.script(allPass())
	err := r.runnerWith(rs, w).Run(t.Context(), r.disp.all()[0])
	if !errors.Is(err, acceptance.ErrOutcomeUncertain) || errors.Is(err, holdout.ErrDenied) {
		t.Fatalf("error = %v, want ErrOutcomeUncertain and not a denial", err)
	}
	if w.wakes.Load() != 1 {
		t.Errorf("%d wakes, want 1", w.wakes.Load())
	}
	res, rerr := r.ho.RunResult(t.Context(), "scheduler", r.disp.all()[0].RunID)
	if rerr != nil || !res.Final || !res.Passed {
		t.Fatalf("result = %+v, %v; want the committed outcome", res, rerr)
	}
	// The scheduler reads the committed outcome from the store.
	r.mustReread()
	r.wantState("passed")
}

// lateStore lets the report deadline pass and the scheduler settle the run before the record reaches the store.
type lateStore struct {
	acceptance.RunnerStore
	late func(ctx context.Context)
}

func (s *lateStore) RecordOutcome(ctx context.Context, c holdout.Credential, id string, n int, out holdout.Outcome) error {
	s.late(ctx)
	return s.RunnerStore.RecordOutcome(ctx, c, id, n, out)
}

func TestRunner_DeniedRecordStillWakes(t *testing.T) { // P6
	t.Parallel()
	r := newRig(t)
	r.startedRun()
	job := r.disp.all()[0]
	rs := &lateStore{RunnerStore: r.ho, late: func(ctx context.Context) {
		r.clock.Advance(2 * time.Hour)
		if _, err := r.ho.SettleRun(ctx, "scheduler", job.RunID); err != nil {
			t.Errorf("settle: %v", err)
		}
	}}
	w := &countingWaker{Waker: acceptance.StoreWaker{Store: r.st, Forge: forgeName}}
	r.driver.script(allPass())
	err := r.runnerWith(rs, w).Run(t.Context(), job)
	if !errors.Is(err, holdout.ErrDenied) || errors.Is(err, acceptance.ErrOutcomeUncertain) {
		t.Fatalf("error = %v, want a bare denial", err)
	}
	if w.wakes.Load() != 1 {
		t.Errorf("%d wakes after a denied record, want 1", w.wakes.Load())
	}
}

// invalidStore refuses every record permanently.
type invalidStore struct {
	acceptance.RunnerStore
	records atomic.Int64
}

func (s *invalidStore) RecordOutcome(context.Context, holdout.Credential, string, int, holdout.Outcome) error {
	s.records.Add(1)
	return holdout.ErrInvalid
}

func TestRunner_DriverFailureRecordFailsStillWakes(t *testing.T) { // P6, PIP-15
	t.Parallel()
	t.Run("transient failure after the commit, then a refused retry", func(t *testing.T) {
		t.Parallel()
		r := newRig(t)
		r.startedRun()
		job := r.disp.all()[0]
		rs := &commitThenFailStore{RunnerStore: r.ho}
		w := &countingWaker{Waker: acceptance.StoreWaker{Store: r.st, Forge: forgeName}}
		r.driver.script(driverStep{err: errors.New("the driver crashed")})
		err := r.runnerWith(rs, w).Run(t.Context(), job)
		if !errors.Is(err, acceptance.ErrOutcomeUncertain) || errors.Is(err, acceptance.ErrDriver) {
			t.Fatalf("error = %v, want ErrOutcomeUncertain", err)
		}
		if n := w.wakes.Load(); n != 1 {
			t.Errorf("%d wakes, want 1", n)
		}
		res, rerr := r.ho.RunResult(t.Context(), "scheduler", job.RunID)
		if rerr != nil || !res.Final || res.Passed {
			t.Fatalf("result = %+v, %v; want a final failure", res, rerr)
		}
		if diff := cmp.Diff(res.Scenarios, res.FailedScenarios); diff != "" {
			t.Errorf("failed scenarios (-bound +failed):\n%s", diff)
		}
		for _, id := range res.Scenarios {
			if res.Symptoms[id] != holdout.SymptomError {
				t.Errorf("symptom of %s = %q, want %q", id, res.Symptoms[id], holdout.SymptomError)
			}
		}
	})
	t.Run("permanent record failure", func(t *testing.T) {
		t.Parallel()
		r := newRig(t)
		r.startedRun()
		rs := &invalidStore{RunnerStore: r.ho}
		w := &countingWaker{Waker: acceptance.StoreWaker{Store: r.st, Forge: forgeName}}
		r.driver.script(driverStep{err: errors.New("the driver crashed")})
		err := r.runnerWith(rs, w).Run(t.Context(), r.disp.all()[0])
		if !errors.Is(err, holdout.ErrInvalid) || errors.Is(err, acceptance.ErrDriver) {
			t.Fatalf("error = %v, want ErrInvalid and not ErrDriver", err)
		}
		if n := w.wakes.Load(); n != 1 {
			t.Errorf("%d wakes, want 1", n)
		}
	})
}

// funcDriver is a driver that runs a function.
type funcDriver func(ctx context.Context, in acceptance.DriverInput, rd *holdout.Reader) (acceptance.Report, error)

func (f funcDriver) Run(ctx context.Context, in acceptance.DriverInput, rd *holdout.Reader) (acceptance.Report, error) {
	return f(ctx, in, rd)
}

// runnerFor builds a runner over the rig's store with the given driver, store, waker, halt reader and record margin.
func (r *rig) runnerFor(d acceptance.Driver, rs acceptance.RunnerStore, w acceptance.Waker, h acceptance.Halt, margin time.Duration) *acceptance.Runner {
	r.t.Helper()
	rn, err := acceptance.NewRunner(acceptance.RunnerDeps{
		Store: rs, Driver: d, Waker: w, Credentials: r.creds, Halt: h, Clock: r.now, RecordMargin: margin,
		Logger: slog.New(slog.NewJSONHandler(r.logs, nil)),
	})
	if err != nil {
		r.t.Fatal(err)
	}
	return rn
}

// wantOpenedNotRecorded checks that the attempt was opened and nothing was recorded.
func (r *rig) wantOpenedNotRecorded(job acceptance.Job) {
	r.t.Helper()
	res, err := r.ho.RunResult(r.t.Context(), "scheduler", job.RunID)
	if err != nil || res.Final || !res.Attempts[0].Opened || res.Attempts[0].Recorded {
		r.t.Fatalf("result = %+v, %v; want an opened attempt with nothing recorded", res, err)
	}
}

// wantUnopened checks that the job's attempt was never opened or recorded and the run is not final.
func (r *rig) wantUnopened(job acceptance.Job) {
	r.t.Helper()
	res, err := r.testResult(job)
	if err != nil || res.Final || res.Attempts[0].Opened || res.Attempts[0].Recorded {
		r.t.Fatalf("result = %+v, %v; want an unopened attempt with nothing recorded", res, err)
	}
}

func (r *rig) testResult(job acceptance.Job) (holdout.RunResult, error) {
	r.t.Helper()
	return r.ho.RunResult(r.t.Context(), "scheduler", job.RunID)
}

func testSwappedJobRefused(t *testing.T, swap func(j *acceptance.Job)) {
	t.Helper()
	r := newRig(t)
	r.startedRun()
	job := r.disp.all()[0]
	swap(&job)
	w := &countingWaker{Waker: acceptance.StoreWaker{Store: r.st, Forge: forgeName}}
	rs := &recordingStore{RunnerStore: r.ho}
	rn := r.runnerFor(r.driver, rs, w, running{}, 0)
	deniedBefore := len(r.denials())
	err := rn.Run(t.Context(), job)
	if !errors.Is(err, holdout.ErrDenied) {
		t.Fatalf("error = %v, want ErrDenied", err)
	}
	var reasons []string
	newDenials := r.denials()[deniedBefore:]
	for i := range newDenials {
		en := &newDenials[i]
		if en.Target != "holdout.open" {
			continue
		}
		if en.Decision != nil {
			reasons = append(reasons, en.Decision.Reason)
		} else {
			reasons = append(reasons, en.Attrs["reason"])
		}
	}
	if !slices.Equal(reasons, []string{"pins"}) {
		t.Errorf("new holdout.open denial reasons = %v, want [pins]", reasons)
	}
	if r.driver.calls != 0 || rs.records.Load() != 0 || w.wakes.Load() != 0 || rs.opens.Load() != 1 {
		t.Errorf("%d driver calls, %d records, %d wakes, %d opens after a mismatched job", r.driver.calls, rs.records.Load(), w.wakes.Load(), rs.opens.Load())
	}
	mustLogNoJobValues(t, r.logs.String(), job)
	r.wantUnopened(job)
	r.mustReread()
	if q, qerr := r.svc.Qualification(t.Context(), r.repo, r.issue.Number); qerr != nil || q.Passed {
		t.Errorf("qualification = %+v, %v; want not passed", q, qerr)
	}
	// Production does not re-send a job for the same attempt (the Pool dedupes and the scheduler waits for
	// ExpiresAt, WI-24ca). This shows only that the grant stays redeemable.
	r.driver.script(allPass())
	good := r.disp.all()[0]
	if err := rn.Run(t.Context(), good); err != nil {
		t.Fatalf("the granted job after a refused one: %v", err)
	}
	if res, rerr := r.testResult(good); rerr != nil || !res.Attempts[0].Opened || !res.Attempts[0].Recorded {
		t.Errorf("result = %+v, %v; want the attempt opened and recorded", res, rerr)
	}
	if w.wakes.Load() != 1 {
		t.Errorf("%d wakes after the granted job, want 1", w.wakes.Load())
	}
	r.mustReread()
	if q, qerr := r.svc.Qualification(t.Context(), r.repo, r.issue.Number); qerr != nil || !q.Passed {
		t.Errorf("qualification = %+v, %v; want passed", q, qerr)
	}
}

// mustLogNoJobAttrs checks that the acceptance_job_mismatch record carries no job attributes: it is a bare message.
func mustLogNoJobAttrs(t *testing.T, logs string, job acceptance.Job) {
	t.Helper()
	found := false
	for line := range strings.SplitSeq(strings.TrimSpace(logs), "\n") {
		var rec map[string]any
		if err := json.Unmarshal([]byte(line), &rec); err != nil {
			t.Fatalf("log line %q is not JSON: %v", line, err)
		}
		if rec["msg"] != "acceptance_job_mismatch" {
			continue
		}
		found = true
		for k := range rec {
			if k != "time" && k != "level" && k != "msg" {
				t.Errorf("acceptance_job_mismatch carries attribute %q", k)
			}
		}
	}
	if !found {
		t.Error("no acceptance_job_mismatch record")
	}
	mustLogNoJobValues(t, logs, job)
}

// mustLogNoJobValues checks that no job value appears in the log.
func mustLogNoJobValues(t *testing.T, logs string, job acceptance.Job) {
	t.Helper()
	for _, v := range []string{job.RunID, job.CandidateSHA, job.ArtifactDigest, job.SwitchConfigDigest, job.SwitchKey} {
		if v != "" && strings.Contains(logs, v) {
			t.Errorf("the log contains the job value %q", v)
		}
	}
}

// otherRunStore opens another run's reader whatever run the caller asks for.
type otherRunStore struct {
	acceptance.RunnerStore
	cred  holdout.Credential
	runID string
}

func (s otherRunStore) OpenPinned(ctx context.Context, _ holdout.Credential, _ string, attempt int, want holdout.JobPins) (*holdout.Reader, error) {
	return s.RunnerStore.OpenPinned(ctx, s.cred, s.runID, attempt, want)
}

// TestRunner_SwappedRunIDRefused exercises the post-Open defence in depth: OpenPinned is redirected to other-run,
// whose pins match the job's, so the store opens it and the runner's RunID comparison refuses it.
func TestRunner_SwappedRunIDRefused(t *testing.T) { // PIP-3, SEC-10
	t.Parallel()
	r := newRig(t)
	r.startedRun()
	job := r.disp.all()[0]
	const otherRun, otherAsg = "other-run", "other-asg"
	g, err := r.ho.IssueGrant(t.Context(), "scheduler", holdout.RunRecord{
		RunID: otherRun, Suite: r.suite, SuiteRevision: r.rev, IntentRevision: intentV1,
		CandidateSHA: job.CandidateSHA, ArtifactDigest: job.ArtifactDigest, SwitchConfigDigest: job.SwitchConfigDigest, Assignment: otherAsg,
	})
	if err != nil {
		t.Fatal(err)
	}
	cred, err := r.creds.RunnerCredential(t.Context(), job.Repo, otherAsg)
	if err != nil {
		t.Fatal(err)
	}
	w := &countingWaker{Waker: acceptance.StoreWaker{Store: r.st, Forge: forgeName}}
	rs := &recordingStore{RunnerStore: otherRunStore{RunnerStore: r.ho, cred: cred, runID: otherRun}}
	job.Attempt = g.Attempt
	err = r.runnerFor(r.driver, rs, w, running{}, 0).Run(t.Context(), job)
	if !errors.Is(err, acceptance.ErrJobMismatch) {
		t.Fatalf("error = %v, want ErrJobMismatch", err)
	}
	if r.driver.calls != 0 || rs.records.Load() != 0 || w.wakes.Load() != 0 {
		t.Errorf("%d driver calls, %d records, %d wakes after a swapped run ID", r.driver.calls, rs.records.Load(), w.wakes.Load())
	}
	mustContain(t, "the log", r.logs.String(), "acceptance_job_mismatch")
	mustLogNoJobAttrs(t, r.logs.String(), job)
}

func TestRunner_SwappedCandidateSHARefused(t *testing.T) { // PIP-3, PIP-15, SEC-10, P6
	t.Parallel()
	testSwappedJobRefused(t, func(j *acceptance.Job) { j.CandidateSHA = strings.Repeat("e", 40) })
}

func TestRunner_SwappedArtifactDigestRefused(t *testing.T) { // PIP-3, PIP-15, SEC-10, P6
	t.Parallel()
	testSwappedJobRefused(t, func(j *acceptance.Job) { j.ArtifactDigest = "sha256:" + strings.Repeat("9", 64) })
}

func TestRunner_SwappedSwitchConfigDigestRefused(t *testing.T) { // PIP-3, PIP-15, SEC-10, P6
	t.Parallel()
	testSwappedJobRefused(t, func(j *acceptance.Job) { j.SwitchConfigDigest = "sha256:" + strings.Repeat("9", 64) })
}

func TestRunner_SwappedRepoRefused(t *testing.T) { // PIP-15, SEC-10, P6
	t.Parallel()
	testSwappedJobRefused(t, func(j *acceptance.Job) { j.Repo = forge.RepoID("other/repo") })
}

func TestRunner_SwappedIssueRefused(t *testing.T) { // PIP-15, SEC-10, P6
	t.Parallel()
	testSwappedJobRefused(t, func(j *acceptance.Job) { j.Issue++ })
}

// truePinsStore ignores the pins the caller claims and sends the run record's real ones, so the store opens the
// attempt and only the runner's own comparison can refuse the job.
type truePinsStore struct {
	acceptance.RunnerStore
	pins holdout.JobPins
}

func (s truePinsStore) OpenPinned(ctx context.Context, c holdout.Credential, id string, n int, _ holdout.JobPins) (*holdout.Reader, error) {
	return s.RunnerStore.OpenPinned(ctx, c, id, n, s.pins)
}

// TestRunner_PostOpenJobBindingRefusesEachField exercises the post-Open defence in depth for every pinned field.
func TestRunner_PostOpenJobBindingRefusesEachField(t *testing.T) { // PIP-3, SEC-10
	t.Parallel()
	cases := map[string]func(j *acceptance.Job){
		"repo":                 func(j *acceptance.Job) { j.Repo = forge.RepoID("other/repo") },
		"issue":                func(j *acceptance.Job) { j.Issue++ },
		"candidate sha":        func(j *acceptance.Job) { j.CandidateSHA = strings.Repeat("e", 40) },
		"artifact digest":      func(j *acceptance.Job) { j.ArtifactDigest = "sha256:" + strings.Repeat("9", 64) },
		"switch config digest": func(j *acceptance.Job) { j.SwitchConfigDigest = "sha256:" + strings.Repeat("9", 64) },
	}
	for name, swap := range cases {
		t.Run(name, func(t *testing.T) {
			t.Parallel()
			r := newRig(t)
			r.startedRun()
			job := r.disp.all()[0]
			truePins := holdout.JobPins{
				Repo: job.Repo, Issue: job.Issue, CandidateSHA: job.CandidateSHA, ArtifactDigest: job.ArtifactDigest,
				SwitchConfigDigest: job.SwitchConfigDigest,
			}
			swap(&job)
			w := &countingWaker{Waker: acceptance.StoreWaker{Store: r.st, Forge: forgeName}}
			rs := &recordingStore{RunnerStore: truePinsStore{RunnerStore: r.ho, pins: truePins}}
			err := r.runnerFor(r.driver, rs, w, running{}, 0).Run(t.Context(), job)
			if !errors.Is(err, acceptance.ErrJobMismatch) {
				t.Fatalf("error = %v, want ErrJobMismatch", err)
			}
			if r.driver.calls != 0 || rs.records.Load() != 0 || w.wakes.Load() != 0 {
				t.Errorf("%d driver calls, %d records, %d wakes after a swapped %s", r.driver.calls, rs.records.Load(), w.wakes.Load(), name)
			}
			mustLogNoJobAttrs(t, r.logs.String(), job)
			r.wantOpenedNotRecorded(job)
		})
	}
}

// TestRunner_DriverGetsTheGrantedJob checks that the driver receives the granted job unchanged. Swapped pins are
// covered by the swap tests.
func TestRunner_DriverGetsTheGrantedJob(t *testing.T) { // PIP-3
	t.Parallel()
	r := newRig(t)
	r.startedRun()
	job := r.disp.all()[0]
	r.driver.script(allPass())
	if err := r.runLatest(); err != nil {
		t.Fatal(err)
	}
	if diff := cmp.Diff(job, r.driver.saw[0].Job); diff != "" {
		t.Errorf("driver job (-granted +got):\n%s", diff)
	}
}

func TestNewRunner_RequiresHaltAndClock(t *testing.T) { // SEC-6
	t.Parallel()
	r := newRig(t)
	base := acceptance.RunnerDeps{
		Store: r.ho, Driver: r.driver, Waker: acceptance.StoreWaker{Store: r.st, Forge: forgeName}, Credentials: r.creds,
		Halt: r.halt, Clock: r.now, Logger: slog.New(slog.DiscardHandler),
	}
	if _, err := acceptance.NewRunner(base); err != nil {
		t.Fatal(err)
	}
	noHalt := base
	noHalt.Halt = nil
	if _, err := acceptance.NewRunner(noHalt); err == nil {
		t.Error("a runner with no halt reader was accepted")
	}
	noClock := base
	noClock.Clock = nil
	if _, err := acceptance.NewRunner(noClock); err == nil {
		t.Error("a runner with no clock was accepted")
	}
}

func TestRunner_DriverPanicRecordsNothing(t *testing.T) { // SEC-11, PIP-15
	t.Parallel()
	r := newRig(t)
	r.startedRun()
	job := r.disp.all()[0]
	rs := &recordingStore{RunnerStore: r.ho}
	w := &countingWaker{Waker: acceptance.StoreWaker{Store: r.st, Forge: forgeName}}
	d := funcDriver(func(context.Context, acceptance.DriverInput, *holdout.Reader) (acceptance.Report, error) {
		panic("the suite failed at " + canary)
	})
	err := r.runnerFor(d, rs, w, running{}, 0).Run(t.Context(), job)
	if !errors.Is(err, acceptance.ErrDriverUnavailable) || strings.Contains(err.Error(), canary) {
		t.Fatalf("error = %v, want ErrDriverUnavailable without the panic value", err)
	}
	if rs.records.Load() != 0 || w.wakes.Load() != 0 {
		t.Errorf("%d records and %d wakes after a panic", rs.records.Load(), w.wakes.Load())
	}
	r.wantOpenedNotRecorded(job)
	r.mustReread()
	if v := r.wantState("running"); v.Repairs != 0 {
		t.Errorf("repairs = %d after a panic", v.Repairs)
	}
	mustNotContain(t, "the log", r.logs.String(), canary)
	mustContain(t, "the log", r.logs.String(), "acceptance_driver_unavailable")
}

func TestRunner_HaltDuringDriverRecordsNothing(t *testing.T) { // SEC-6
	t.Parallel()
	r := newRig(t)
	r.startedRun()
	job := r.disp.all()[0]
	rs := &recordingStore{RunnerStore: r.ho}
	w := &countingWaker{Waker: acceptance.StoreWaker{Store: r.st, Forge: forgeName}}
	d := funcDriver(func(context.Context, acceptance.DriverInput, *holdout.Reader) (acceptance.Report, error) {
		r.halt.halted.Store(true)
		return allPass().report, nil
	})
	err := r.runnerFor(d, rs, w, r.halt, 0).Run(t.Context(), job)
	if !errors.Is(err, acceptance.ErrHalted) {
		t.Fatalf("error = %v, want ErrHalted", err)
	}
	if rs.records.Load() != 0 || w.wakes.Load() != 0 {
		t.Errorf("%d records and %d wakes after a halt", rs.records.Load(), w.wakes.Load())
	}
	r.wantOpenedNotRecorded(job)
}

func TestRunner_CanceledDuringDriverRecordsNothing(t *testing.T) { // SEC-6
	t.Parallel()
	r := newRig(t)
	r.startedRun()
	job := r.disp.all()[0]
	rs := &recordingStore{RunnerStore: r.ho}
	w := &countingWaker{Waker: acceptance.StoreWaker{Store: r.st, Forge: forgeName}}
	ctx, cancel := context.WithCancel(t.Context())
	defer cancel()
	d := funcDriver(func(context.Context, acceptance.DriverInput, *holdout.Reader) (acceptance.Report, error) {
		cancel()
		return allPass().report, nil
	})
	err := r.runnerFor(d, rs, w, running{}, 0).Run(ctx, job)
	if !errors.Is(err, acceptance.ErrHalted) {
		t.Fatalf("error = %v, want ErrHalted", err)
	}
	if rs.records.Load() != 0 || w.wakes.Load() != 0 {
		t.Errorf("%d records and %d wakes after a cancellation", rs.records.Load(), w.wakes.Load())
	}
	r.wantOpenedNotRecorded(job)
}

func TestRunner_HaltReadErrorAfterDriverRecordsNothing(t *testing.T) { // SEC-6
	t.Parallel()
	r := newRig(t)
	r.startedRun()
	job := r.disp.all()[0]
	rs := &recordingStore{RunnerStore: r.ho}
	w := &countingWaker{Waker: acceptance.StoreWaker{Store: r.st, Forge: forgeName}}
	d := funcDriver(func(context.Context, acceptance.DriverInput, *holdout.Reader) (acceptance.Report, error) {
		r.halt.unreadable.Store(true)
		return allPass().report, nil
	})
	err := r.runnerFor(d, rs, w, r.halt, 0).Run(t.Context(), job)
	if !errors.Is(err, acceptance.ErrHalted) {
		t.Fatalf("error = %v, want ErrHalted", err)
	}
	if rs.records.Load() != 0 || w.wakes.Load() != 0 {
		t.Errorf("%d records and %d wakes after an unreadable halt state", rs.records.Load(), w.wakes.Load())
	}
	r.wantOpenedNotRecorded(job)
}

func TestRunner_DriverUnavailableRecordsNothing(t *testing.T) { // PIP-15, P6
	t.Parallel()
	for name, derr := range map[string]error{
		"unavailable":  fmt.Errorf("the platform said %s: %w", canary, acceptance.ErrDriverUnavailable),
		"job mismatch": fmt.Errorf("%s: %w", canary, acceptance.ErrJobMismatch),
	} {
		t.Run(name, func(t *testing.T) {
			t.Parallel()
			r := newRig(t)
			r.startedRun()
			job := r.disp.all()[0]
			rs := &recordingStore{RunnerStore: r.ho}
			w := &countingWaker{Waker: acceptance.StoreWaker{Store: r.st, Forge: forgeName}}
			d := funcDriver(func(context.Context, acceptance.DriverInput, *holdout.Reader) (acceptance.Report, error) {
				return acceptance.Report{}, derr
			})
			err := r.runnerFor(d, rs, w, running{}, 0).Run(t.Context(), job)
			if !errors.Is(err, errors.Unwrap(derr)) || strings.Contains(err.Error(), canary) {
				t.Fatalf("error = %v", err)
			}
			if rs.records.Load() != 0 || w.wakes.Load() != 0 {
				t.Errorf("%d records and %d wakes", rs.records.Load(), w.wakes.Load())
			}
			r.wantOpenedNotRecorded(job)
			r.mustReread()
			if v := r.wantState("running"); v.Repairs != 0 {
				t.Errorf("repairs = %d", v.Repairs)
			}
			mustNotContain(t, "the log", r.logs.String(), canary)
			if errors.Is(derr, acceptance.ErrJobMismatch) {
				mustContain(t, "the log", r.logs.String(), "acceptance_job_mismatch") // SEC-10
				mustNotContain(t, "the log", r.logs.String(), "acceptance_driver_unavailable")
			}
		})
	}
}

func TestRunner_DriverBadReportRecordsNothing(t *testing.T) { // PIP-15, P6, SEC-11
	t.Parallel()
	r := newRig(t)
	r.startedRun()
	job := r.disp.all()[0]
	rs := &recordingStore{RunnerStore: r.ho}
	w := &countingWaker{Waker: acceptance.StoreWaker{Store: r.st, Forge: forgeName}}
	d := funcDriver(func(context.Context, acceptance.DriverInput, *holdout.Reader) (acceptance.Report, error) {
		return acceptance.Report{}, fmt.Errorf("%s: %w", canary, acceptance.ErrBadReport)
	})
	err := r.runnerFor(d, rs, w, running{}, 0).Run(t.Context(), job)
	if !errors.Is(err, acceptance.ErrBadReport) || strings.Contains(err.Error(), canary) {
		t.Fatalf("error = %v, want ErrBadReport", err)
	}
	if rs.records.Load() != 0 || w.wakes.Load() != 0 {
		t.Errorf("%d records and %d wakes", rs.records.Load(), w.wakes.Load())
	}
	r.wantOpenedNotRecorded(job)
	r.mustReread()
	if v := r.wantState("running"); v.Repairs != 0 || len(r.repairs.all()) != 0 {
		t.Errorf("repairs = %d, requests = %d, want none", v.Repairs, len(r.repairs.all()))
	}
	mustContain(t, "the log", r.logs.String(), "acceptance_bad_report")
	mustNotContain(t, "the log", r.logs.String(), canary)
}

func TestRunner_DeadlineBoundsHungDriver(t *testing.T) { // P6
	t.Parallel()
	r := newRig(t)
	r.startedRun()
	job := r.disp.all()[0]
	rs := &recordingStore{RunnerStore: r.ho}
	d := funcDriver(func(ctx context.Context, _ acceptance.DriverInput, _ *holdout.Reader) (acceptance.Report, error) {
		<-ctx.Done()
		return acceptance.Report{}, ctx.Err()
	})
	// The report deadline is 30 minutes after the open, so a margin of 30 minutes less 1ms leaves 1ms.
	err := r.runnerFor(d, rs, acceptance.StoreWaker{Store: r.st, Forge: forgeName}, running{}, 30*time.Minute-time.Millisecond).Run(t.Context(), job)
	if !errors.Is(err, acceptance.ErrDriverUnavailable) {
		t.Fatalf("error = %v, want ErrDriverUnavailable", err)
	}
	if rs.records.Load() != 0 {
		t.Errorf("%d records after a deadline", rs.records.Load())
	}
	r.wantOpenedNotRecorded(job)
}

func TestRunner_NoTimeLeftSkipsDriver(t *testing.T) { // P6
	t.Parallel()
	r := newRig(t)
	r.startedRun()
	job := r.disp.all()[0]
	rs := &recordingStore{RunnerStore: r.ho}
	err := r.runnerFor(r.driver, rs, acceptance.StoreWaker{Store: r.st, Forge: forgeName}, running{}, 31*time.Minute).Run(t.Context(), job)
	if !errors.Is(err, acceptance.ErrDriverUnavailable) {
		t.Fatalf("error = %v, want ErrDriverUnavailable", err)
	}
	if r.driver.calls != 0 || rs.records.Load() != 0 {
		t.Errorf("%d driver calls and %d records with no time left", r.driver.calls, rs.records.Load())
	}
	mustContain(t, "the log", r.logs.String(), "acceptance_driver_unavailable")
}

// scriptedStore returns the scripted errors from RecordOutcome, one per call, then the last one.
type scriptedStore struct {
	acceptance.RunnerStore
	errs    []error
	records atomic.Int64
}

func (s *scriptedStore) RecordOutcome(context.Context, holdout.Credential, string, int, holdout.Outcome) error {
	i := int(s.records.Add(1)) - 1
	return s.errs[min(i, len(s.errs)-1)]
}

func TestRunner_StoreHaltRefusalNoRetryNoWake(t *testing.T) { // SEC-6
	t.Parallel()
	r := newRig(t)
	r.startedRun()
	rs := &scriptedStore{RunnerStore: r.ho, errs: []error{holdout.ErrHalted}}
	w := &countingWaker{Waker: acceptance.StoreWaker{Store: r.st, Forge: forgeName}}
	r.driver.script(allPass())
	err := r.runnerWith(rs, w).Run(t.Context(), r.disp.all()[0])
	if !errors.Is(err, acceptance.ErrHalted) || !errors.Is(err, holdout.ErrHalted) {
		t.Fatalf("error = %v, want ErrHalted and holdout.ErrHalted", err)
	}
	if rs.records.Load() != 1 || w.wakes.Load() != 0 {
		t.Errorf("%d record calls and %d wakes, want 1 and 0", rs.records.Load(), w.wakes.Load())
	}
}

func TestRunner_StoreHaltAfterTransientIsCleanHalt(t *testing.T) { // SEC-6, P6
	t.Parallel()
	r := newRig(t)
	r.startedRun()
	rs := &scriptedStore{RunnerStore: r.ho, errs: []error{errors.New("connection reset"), holdout.ErrHalted}}
	w := &countingWaker{Waker: acceptance.StoreWaker{Store: r.st, Forge: forgeName}}
	r.driver.script(allPass())
	err := r.runnerWith(rs, w).Run(t.Context(), r.disp.all()[0])
	if !errors.Is(err, acceptance.ErrHalted) || errors.Is(err, acceptance.ErrOutcomeUncertain) {
		t.Fatalf("error = %v, want ErrHalted and not ErrOutcomeUncertain", err)
	}
	if rs.records.Load() != 2 || w.wakes.Load() != 0 {
		t.Errorf("%d record calls and %d wakes, want 2 and 0", rs.records.Load(), w.wakes.Load())
	}
}

func TestRunner_DeniedAfterTransientIsUncertain(t *testing.T) { // P6
	t.Parallel()
	r := newRig(t)
	r.startedRun()
	rs := &scriptedStore{RunnerStore: r.ho, errs: []error{errors.New("connection reset"), holdout.ErrDenied}}
	w := &countingWaker{Waker: acceptance.StoreWaker{Store: r.st, Forge: forgeName}}
	r.driver.script(allPass())
	err := r.runnerWith(rs, w).Run(t.Context(), r.disp.all()[0])
	if !errors.Is(err, acceptance.ErrOutcomeUncertain) {
		t.Fatalf("error = %v, want ErrOutcomeUncertain", err)
	}
	if rs.records.Load() != 2 || w.wakes.Load() != 1 {
		t.Errorf("%d record calls and %d wakes, want 2 and 1", rs.records.Load(), w.wakes.Load())
	}
}
