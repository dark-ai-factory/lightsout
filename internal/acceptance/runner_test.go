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
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/google/go-cmp/cmp"

	"github.com/elliott-davis/lightsout/internal/acceptance"
	"github.com/elliott-davis/lightsout/internal/acceptance/acceptancetest"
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
	relMu          sync.Mutex
	rels           []releaseCall
}

// releaseCall is one ReleaseAttempt the runner made.
type releaseCall struct {
	RunID   string
	Attempt int
	Cause   holdout.ReleaseCause
}

func (s *recordingStore) ReleaseAttempt(ctx context.Context, c holdout.Credential, id string, n int, cause holdout.ReleaseCause) error {
	s.relMu.Lock()
	s.rels = append(s.rels, releaseCall{id, n, cause})
	s.relMu.Unlock()
	return s.RunnerStore.ReleaseAttempt(ctx, c, id, n, cause)
}

// releases returns the ReleaseAttempt calls so far.
func (s *recordingStore) releases() []releaseCall {
	s.relMu.Lock()
	defer s.relMu.Unlock()
	return slices.Clone(s.rels)
}

// wantReleases checks the causes of the ReleaseAttempt calls, all for the job's attempt.
func (s *recordingStore) wantReleases(t *testing.T, job acceptance.Job, causes ...holdout.ReleaseCause) {
	t.Helper()
	var want []releaseCall
	for _, c := range causes {
		want = append(want, releaseCall{job.RunID, job.Attempt, c})
	}
	if diff := cmp.Diff(want, s.releases()); diff != "" {
		t.Errorf("releases (-want +got):\n%s", diff)
	}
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

func (f funcDriver) Run(ctx context.Context, in acceptance.DriverInput, rd *holdout.Reader) (acceptance.Report, acceptance.Cleanup, error) {
	rep, err := f(ctx, in, rd)
	return rep, nil, err
}

// cleanupDriver is a driver that also returns a Cleanup.
type cleanupDriver func(ctx context.Context, in acceptance.DriverInput, rd *holdout.Reader) (acceptance.Report, acceptance.Cleanup, error)

func (f cleanupDriver) Run(ctx context.Context, in acceptance.DriverInput, rd *holdout.Reader) (acceptance.Report, acceptance.Cleanup, error) {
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
	// The refusal ended the attempt: the store released it (pins), so the granted job can no longer open it, and the
	// scheduler moves on to attempt 2 after its backoff instead of waiting for the grant to expire (PIP-15, P6).
	good := r.disp.all()[0]
	if err := rn.Run(t.Context(), good); !errors.Is(err, holdout.ErrDenied) {
		t.Fatalf("the granted job after a pins release: %v, want a denial", err)
	}
	if res, rerr := r.testResult(good); rerr != nil || res.Attempts[0].Released != holdout.ReleasePins || res.Attempts[0].Opened {
		t.Errorf("result = %+v, %v; want the attempt released pins and never opened", res, rerr)
	}
	if w.wakes.Load() != 0 {
		t.Errorf("%d wakes after open denials, want 0", w.wakes.Load())
	}
	r.clock.Advance(acceptance.DefaultRetryBackoff + time.Second)
	r.mustReread()
	next := r.disp.unique()
	if len(next) != 2 || next[1].Attempt != 2 {
		t.Fatalf("dispatched %+v, want attempts 1 and 2", next)
	}
	r.driver.script(allPass())
	if err := rn.Run(t.Context(), next[1]); err != nil {
		t.Fatalf("attempt 2: %v", err)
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

func (s otherRunStore) ReleaseAttempt(ctx context.Context, _ holdout.Credential, _ string, attempt int, cause holdout.ReleaseCause) error {
	return s.RunnerStore.ReleaseAttempt(ctx, s.cred, s.runID, attempt, cause)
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
	otherCfg, _ := acceptancetest.SwitchConfig(t, job.CandidateSHA, job.SwitchKey)
	g, err := r.ho.IssueGrant(t.Context(), "scheduler", holdout.RunRecord{
		RunID: otherRun, Suite: r.suite, SuiteRevision: r.rev, IntentRevision: intentV1,
		CandidateSHA: job.CandidateSHA, ArtifactDigest: job.ArtifactDigest, SwitchConfigDigest: job.SwitchConfigDigest,
		SwitchKey: job.SwitchKey, SwitchConfig: otherCfg, Assignment: otherAsg,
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
	if r.driver.calls != 0 || rs.records.Load() != 0 || w.wakes.Load() != 1 {
		t.Errorf("%d driver calls, %d records, %d wakes after a swapped run ID, want 0, 0 and 1", r.driver.calls, rs.records.Load(), w.wakes.Load())
	}
	// What was opened is released, named by the store's own values, never the job's.
	if diff := cmp.Diff([]releaseCall{{otherRun, g.Attempt, holdout.ReleaseUnavailable}}, rs.releases()); diff != "" {
		t.Errorf("releases (-want +got):\n%s", diff)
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

func TestRunner_SwappedSwitchKeyRefused(t *testing.T) { // PIP-15, SEC-10, P6
	t.Parallel()
	testSwappedJobRefused(t, func(j *acceptance.Job) { j.SwitchKey = "other-switch" })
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
		"switch key":           func(j *acceptance.Job) { j.SwitchKey = "other-switch" },
	}
	for name, swap := range cases {
		t.Run(name, func(t *testing.T) {
			t.Parallel()
			r := newRig(t)
			r.startedRun()
			job := r.disp.all()[0]
			truePins := holdout.JobPins{
				Repo: job.Repo, Issue: job.Issue, CandidateSHA: job.CandidateSHA, ArtifactDigest: job.ArtifactDigest,
				SwitchConfigDigest: job.SwitchConfigDigest, SwitchKey: job.SwitchKey,
			}
			swap(&job)
			w := &countingWaker{Waker: acceptance.StoreWaker{Store: r.st, Forge: forgeName}}
			rs := &recordingStore{RunnerStore: truePinsStore{RunnerStore: r.ho, pins: truePins}}
			err := r.runnerFor(r.driver, rs, w, running{}, 0).Run(t.Context(), job)
			if !errors.Is(err, acceptance.ErrJobMismatch) {
				t.Fatalf("error = %v, want ErrJobMismatch", err)
			}
			if r.driver.calls != 0 || rs.records.Load() != 0 || w.wakes.Load() != 1 {
				t.Errorf("%d driver calls, %d records, %d wakes after a swapped %s, want 0, 0 and 1", r.driver.calls, rs.records.Load(), w.wakes.Load(), name)
			}
			mustLogNoJobAttrs(t, r.logs.String(), job)
			r.wantOpenedNotRecorded(job)
			wantAttemptReleased(t, r, r.disp.all()[0], holdout.ReleaseUnavailable)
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
	if rs.records.Load() != 0 || w.wakes.Load() != 1 {
		t.Errorf("%d records and %d wakes after a panic, want 0 and 1", rs.records.Load(), w.wakes.Load())
	}
	rs.wantReleases(t, job, holdout.ReleaseUnavailable)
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
	if rs.records.Load() != 0 || w.wakes.Load() != 1 {
		t.Errorf("%d records and %d wakes after a halt, want 0 and 1", rs.records.Load(), w.wakes.Load())
	}
	rs.wantReleases(t, job, holdout.ReleaseFenced)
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
	if rs.records.Load() != 0 || w.wakes.Load() != 1 {
		t.Errorf("%d records and %d wakes after a cancellation, want 0 and 1", rs.records.Load(), w.wakes.Load())
	}
	rs.wantReleases(t, job, holdout.ReleaseFenced)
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
	if rs.records.Load() != 0 || w.wakes.Load() != 1 {
		t.Errorf("%d records and %d wakes after an unreadable halt state, want 0 and 1", rs.records.Load(), w.wakes.Load())
	}
	rs.wantReleases(t, job, holdout.ReleaseFenced)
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
			if rs.records.Load() != 0 || w.wakes.Load() != 1 {
				t.Errorf("%d records and %d wakes, want 0 and 1", rs.records.Load(), w.wakes.Load())
			}
			rs.wantReleases(t, job, holdout.ReleaseUnavailable)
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
	if rs.records.Load() != 0 || w.wakes.Load() != 1 {
		t.Errorf("%d records and %d wakes, want 0 and 1", rs.records.Load(), w.wakes.Load())
	}
	rs.wantReleases(t, job, holdout.ReleaseUnavailable)
	r.wantOpenedNotRecorded(job)
	r.mustReread()
	if v := r.wantState("running"); v.Repairs != 0 || len(r.repairs.all()) != 0 {
		t.Errorf("repairs = %d, requests = %d, want none", v.Repairs, len(r.repairs.all()))
	}
	mustContain(t, "the log", r.logs.String(), "acceptance_bad_report")
	mustNotContain(t, "the log", r.logs.String(), canary)
}

func TestRunner_DeadlineBoundsHungDriver(t *testing.T) { // P6, PIP-15
	// A driver that returns an error after its deadline is unavailable: nothing is recorded.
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
	rs.wantReleases(t, job, holdout.ReleaseUnavailable)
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
	rs.wantReleases(t, job, holdout.ReleaseUnavailable)
	mustContain(t, "the log", r.logs.String(), "acceptance_no_time_left")
	mustNotContain(t, "the log", r.logs.String(), "acceptance_driver_unavailable")
}

// wantAttemptReleased checks the holdout store's view: the job's attempt is opened, recorded nothing and released with
// the cause.
func wantAttemptReleased(t *testing.T, r *rig, job acceptance.Job, cause holdout.ReleaseCause) {
	t.Helper()
	res, err := r.ho.RunResult(t.Context(), "scheduler", job.RunID)
	if err != nil {
		t.Fatal(err)
	}
	a := res.Attempts[job.Attempt-1]
	if !a.Opened || a.Recorded || a.Released != cause {
		t.Errorf("attempt = %+v, want opened, not recorded, released %q", a, cause)
	}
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

func TestRunner_StoreHaltRefusalNoRetryReleases(t *testing.T) { // SEC-6, PIP-15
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
	if rs.records.Load() != 1 || w.wakes.Load() != 1 {
		t.Errorf("%d record calls and %d wakes, want 1 and 1 (the release wakes)", rs.records.Load(), w.wakes.Load())
	}
	wantAttemptReleased(t, r, r.disp.all()[0], holdout.ReleaseFenced)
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
	if rs.records.Load() != 2 || w.wakes.Load() != 1 {
		t.Errorf("%d record calls and %d wakes, want 2 and 1 (the release wakes)", rs.records.Load(), w.wakes.Load())
	}
	wantAttemptReleased(t, r, r.disp.all()[0], holdout.ReleaseFenced)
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

// relStore is a runner store with hooks for the release tests. It records every call, and forwards a release to the
// real store only when forward is set.
type relStore struct {
	acceptance.RunnerStore
	openErr    error
	recordErrs []error // the first calls to RecordOutcome fail with these; later ones go to the real store
	releaseErr error
	forward    bool
	afterOpen  func() // when set, OpenPinned calls the real store, then runs this and fails with context.Canceled

	opens, records atomic.Int64
	mu             sync.Mutex
	rels           []releaseCall
	releaseCtxErr  error // ctx.Err() as ReleaseAttempt saw it
}

func (s *relStore) OpenPinned(ctx context.Context, c holdout.Credential, id string, n int, want holdout.JobPins) (*holdout.Reader, error) {
	s.opens.Add(1)
	if s.openErr != nil {
		return nil, s.openErr
	}
	rd, err := s.RunnerStore.OpenPinned(ctx, c, id, n, want)
	if err == nil && s.afterOpen != nil {
		s.afterOpen()
		return nil, context.Canceled
	}
	return rd, err
}

func (s *relStore) RecordOutcome(ctx context.Context, c holdout.Credential, id string, n int, out holdout.Outcome) error {
	if i := int(s.records.Add(1)) - 1; i < len(s.recordErrs) {
		return s.recordErrs[i]
	}
	return s.RunnerStore.RecordOutcome(ctx, c, id, n, out)
}

func (s *relStore) ReleaseAttempt(ctx context.Context, c holdout.Credential, id string, n int, cause holdout.ReleaseCause) error {
	s.mu.Lock()
	s.rels = append(s.rels, releaseCall{id, n, cause})
	s.releaseCtxErr = ctx.Err()
	s.mu.Unlock()
	if s.releaseErr != nil {
		return s.releaseErr
	}
	if s.forward {
		return s.RunnerStore.ReleaseAttempt(ctx, c, id, n, cause)
	}
	return nil
}

func (s *relStore) releases() []releaseCall {
	s.mu.Lock()
	defer s.mu.Unlock()
	return slices.Clone(s.rels)
}

func TestRunner_ReleasesWhenRecordingNothing(t *testing.T) { // PIP-15, P6, SEC-6
	t.Parallel()
	unavailable := func(context.Context, acceptance.DriverInput, *holdout.Reader) (acceptance.Report, error) {
		return acceptance.Report{}, acceptance.ErrDriverUnavailable
	}
	cases := []struct {
		name      string
		store     *relStore
		driver    func(r *rig, cancel context.CancelFunc) funcDriver
		useHalt   bool // the runner reads the rig's halt state
		margin    time.Duration
		wantErr   error
		wantCause holdout.ReleaseCause
		records   int64
		noWake    bool // the release was refused as not opened: nothing changed, so nothing is woken
	}{
		{
			name: "the open failed without a denial", store: &relStore{openErr: errors.New("connection reset"), forward: true},
			driver:  func(*rig, context.CancelFunc) funcDriver { return unavailable },
			wantErr: nil, wantCause: holdout.ReleaseUnavailable, noWake: true,
		},
		{
			name: "no time left for the driver", store: &relStore{forward: true}, margin: 31 * time.Minute,
			driver:  func(*rig, context.CancelFunc) funcDriver { return unavailable },
			wantErr: acceptance.ErrDriverUnavailable, wantCause: holdout.ReleaseUnavailable,
		},
		{
			name: "the driver is unavailable", store: &relStore{forward: true},
			driver:  func(*rig, context.CancelFunc) funcDriver { return unavailable },
			wantErr: acceptance.ErrDriverUnavailable, wantCause: holdout.ReleaseUnavailable,
		},
		{
			name: "the driver panics", store: &relStore{forward: true},
			driver: func(*rig, context.CancelFunc) funcDriver {
				return func(context.Context, acceptance.DriverInput, *holdout.Reader) (acceptance.Report, error) {
					panic("boom")
				}
			},
			wantErr: acceptance.ErrDriverUnavailable, wantCause: holdout.ReleaseUnavailable,
		},
		{
			name: "the driver finds a job mismatch", store: &relStore{forward: true},
			driver: func(*rig, context.CancelFunc) funcDriver {
				return func(context.Context, acceptance.DriverInput, *holdout.Reader) (acceptance.Report, error) {
					return acceptance.Report{}, acceptance.ErrJobMismatch
				}
			},
			wantErr: acceptance.ErrJobMismatch, wantCause: holdout.ReleaseUnavailable,
		},
		{
			name: "the driver reports a malformed report", store: &relStore{forward: true},
			driver: func(*rig, context.CancelFunc) funcDriver {
				return func(context.Context, acceptance.DriverInput, *holdout.Reader) (acceptance.Report, error) {
					return acceptance.Report{}, acceptance.ErrBadReport
				}
			},
			wantErr: acceptance.ErrBadReport, wantCause: holdout.ReleaseUnavailable,
		},
		{
			name: "the runner rejects the report", store: &relStore{forward: true},
			driver: func(*rig, context.CancelFunc) funcDriver {
				return func(context.Context, acceptance.DriverInput, *holdout.Reader) (acceptance.Report, error) {
					return acceptance.Report{Scenarios: []acceptance.ScenarioReport{{ScenarioID: "ghost", Passed: true}}}, nil
				}
			},
			wantErr: acceptance.ErrBadReport, wantCause: holdout.ReleaseUnavailable,
		},
		{
			name: "the job was cancelled", store: &relStore{forward: true},
			driver: func(_ *rig, cancel context.CancelFunc) funcDriver {
				return func(context.Context, acceptance.DriverInput, *holdout.Reader) (acceptance.Report, error) {
					cancel()
					return allPass().report, nil
				}
			},
			wantErr: acceptance.ErrHalted, wantCause: holdout.ReleaseFenced,
		},
		{
			name: "a halt landed during the driver", store: &relStore{forward: true}, useHalt: true,
			driver: func(r *rig, _ context.CancelFunc) funcDriver {
				return func(context.Context, acceptance.DriverInput, *holdout.Reader) (acceptance.Report, error) {
					r.halt.halted.Store(true)
					return allPass().report, nil
				}
			},
			wantErr: acceptance.ErrHalted, wantCause: holdout.ReleaseFenced,
		},
		{
			name: "the halt state became unreadable", store: &relStore{forward: true}, useHalt: true,
			driver: func(r *rig, _ context.CancelFunc) funcDriver {
				return func(context.Context, acceptance.DriverInput, *holdout.Reader) (acceptance.Report, error) {
					r.halt.unreadable.Store(true)
					return allPass().report, nil
				}
			},
			wantErr: acceptance.ErrHalted, wantCause: holdout.ReleaseFenced,
		},
		{
			name: "the store refused the record on a halt", store: &relStore{forward: true, recordErrs: []error{holdout.ErrHalted}},
			driver: func(*rig, context.CancelFunc) funcDriver {
				return func(context.Context, acceptance.DriverInput, *holdout.Reader) (acceptance.Report, error) {
					return allPass().report, nil
				}
			},
			wantErr: holdout.ErrHalted, wantCause: holdout.ReleaseFenced, records: 1,
		},
		{
			name: "the store refused the failAll record on a halt", store: &relStore{forward: true, recordErrs: []error{holdout.ErrHalted}},
			driver: func(*rig, context.CancelFunc) funcDriver {
				return func(context.Context, acceptance.DriverInput, *holdout.Reader) (acceptance.Report, error) {
					return acceptance.Report{}, errors.New("the driver crashed")
				}
			},
			wantErr: holdout.ErrHalted, wantCause: holdout.ReleaseFenced, records: 1,
		},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			r := newRig(t)
			r.startedRun()
			job := r.disp.all()[0]
			tc.store.RunnerStore = r.ho
			w := &countingWaker{Waker: acceptance.StoreWaker{Store: r.st, Forge: forgeName}}
			var halt acceptance.Halt = running{}
			if tc.useHalt {
				halt = r.halt
			}
			ctx, cancel := context.WithCancel(t.Context())
			defer cancel()
			err := r.runnerFor(tc.driver(r, cancel), tc.store, w, halt, tc.margin).Run(ctx, job)
			if tc.wantErr == nil {
				if err == nil || !strings.Contains(err.Error(), "connection reset") {
					t.Errorf("error = %v, want the open error unchanged", err)
				}
			} else if !errors.Is(err, tc.wantErr) {
				t.Errorf("error = %v, want %v", err, tc.wantErr)
			}
			if diff := cmp.Diff([]releaseCall{{job.RunID, job.Attempt, tc.wantCause}}, tc.store.releases()); diff != "" {
				t.Errorf("releases (-want +got):\n%s", diff)
			}
			wantWakes := int64(1)
			if tc.noWake {
				wantWakes = 0
				mustNotContain(t, "the log", r.logs.String(), "acceptance_release_failed")
			}
			if n := w.wakes.Load(); n != wantWakes {
				t.Errorf("%d wakes, want %d after the release", n, wantWakes)
			}
			if n := tc.store.records.Load(); n != tc.records {
				t.Errorf("%d records, want %d", n, tc.records)
			}
		})
	}
}

type failingCreds struct{}

func (failingCreds) RunnerCredential(context.Context, forge.RepoID, string) (holdout.Credential, error) {
	return "", errors.New("no credential")
}

func TestRunner_DoesNotReleaseBeforeOpenOrWhenUncertain(t *testing.T) { // P6
	t.Parallel()
	cases := []struct {
		name   string
		store  *relStore
		driver driverStep
		prep   func(r *rig)
		creds  acceptance.RunnerCredentials
		want   func(err error) bool
		wakes  int64
	}{
		{name: "halted at entry", store: &relStore{}, prep: func(r *rig) { r.halt.halted.Store(true) }, want: func(err error) bool { return errors.Is(err, acceptance.ErrHalted) }},
		{name: "a credential error", store: &relStore{}, creds: failingCreds{}, want: func(err error) bool { return err != nil }},
		{name: "an open denial", store: &relStore{openErr: holdout.ErrDenied}, want: func(err error) bool { return errors.Is(err, holdout.ErrDenied) }},
		{
			name: "an uncertain outcome", store: &relStore{recordErrs: []error{errors.New("connection reset"), holdout.ErrDenied}}, driver: allPass(),
			want: func(err error) bool { return errors.Is(err, acceptance.ErrOutcomeUncertain) }, wakes: 1,
		},
		{
			name: "the failAll path that recorded", store: &relStore{}, driver: driverStep{err: errors.New("the driver crashed")},
			want: func(err error) bool { return errors.Is(err, acceptance.ErrDriver) }, wakes: 1,
		},
		{
			name: "another record error", store: &relStore{recordErrs: []error{holdout.ErrInvalid}}, driver: allPass(),
			want: func(err error) bool { return errors.Is(err, holdout.ErrInvalid) }, wakes: 1,
		},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			r := newRig(t)
			r.startedRun()
			job := r.disp.all()[0]
			tc.store.RunnerStore = r.ho
			tc.store.forward = true
			if tc.prep != nil {
				tc.prep(r)
			}
			r.driver.script(tc.driver)
			w := &countingWaker{Waker: acceptance.StoreWaker{Store: r.st, Forge: forgeName}}
			creds := tc.creds
			if creds == nil {
				creds = r.creds
			}
			rn, err := acceptance.NewRunner(acceptance.RunnerDeps{
				Store: tc.store, Driver: r.driver, Waker: w, Credentials: creds, Halt: r.halt, Clock: r.now,
				Logger: slog.New(slog.NewJSONHandler(r.logs, nil)),
			})
			if err != nil {
				t.Fatal(err)
			}
			if err = rn.Run(t.Context(), job); !tc.want(err) {
				t.Errorf("error = %v", err)
			}
			if rels := tc.store.releases(); len(rels) != 0 {
				t.Errorf("releases = %+v, want none", rels)
			}
			if n := w.wakes.Load(); n != tc.wakes {
				t.Errorf("%d wakes, want %d", n, tc.wakes)
			}
		})
	}
}

func TestRunner_ReleaseRunsAfterCancel(t *testing.T) { // SEC-6
	t.Parallel()
	r := newRig(t)
	r.startedRun()
	job := r.disp.all()[0]
	rs := &relStore{RunnerStore: r.ho, forward: true}
	w := &countingWaker{Waker: acceptance.StoreWaker{Store: r.st, Forge: forgeName}}
	ctx, cancel := context.WithCancel(t.Context())
	defer cancel()
	d := funcDriver(func(ctx context.Context, _ acceptance.DriverInput, _ *holdout.Reader) (acceptance.Report, error) {
		cancel()
		<-ctx.Done()
		return acceptance.Report{}, ctx.Err()
	})
	if err := r.runnerFor(d, rs, w, running{}, 0).Run(ctx, job); !errors.Is(err, acceptance.ErrHalted) {
		t.Fatalf("error = %v, want ErrHalted", err)
	}
	rs.mu.Lock()
	seen := rs.releaseCtxErr
	rs.mu.Unlock()
	if len(rs.releases()) != 1 || seen != nil {
		t.Errorf("%d releases, context error at the release = %v; want one release on a live context", len(rs.releases()), seen)
	}
	wantAttemptReleased(t, r, job, holdout.ReleaseFenced)
	if w.wakes.Load() != 1 {
		t.Errorf("%d wakes, want 1", w.wakes.Load())
	}
}

func TestRunner_OpenCommittedThenCancelledReleasesFenced(t *testing.T) { // PIP-15, SEC-6
	t.Parallel()
	r := newRig(t)
	r.startedRun()
	job := r.disp.all()[0]
	ctx, cancel := context.WithCancel(t.Context())
	defer cancel()
	rs := &relStore{RunnerStore: r.ho, forward: true, afterOpen: cancel}
	w := &countingWaker{Waker: acceptance.StoreWaker{Store: r.st, Forge: forgeName}}
	d := funcDriver(func(context.Context, acceptance.DriverInput, *holdout.Reader) (acceptance.Report, error) {
		return allPass().report, nil
	})
	err := r.runnerFor(d, rs, w, running{}, 0).Run(ctx, job)
	if !errors.Is(err, context.Canceled) {
		t.Fatalf("error = %v, want the open error unchanged", err)
	}
	if diff := cmp.Diff([]releaseCall{{job.RunID, job.Attempt, holdout.ReleaseFenced}}, rs.releases()); diff != "" {
		t.Errorf("releases (-want +got):\n%s", diff)
	}
	wantAttemptReleased(t, r, job, holdout.ReleaseFenced)
	if n := w.wakes.Load(); n != 1 {
		t.Errorf("%d wakes, want 1", n)
	}
}

func TestRunner_HaltRefusalWakesWhenRepeatReleaseFails(t *testing.T) { // SEC-6, P6
	t.Parallel()
	r := newRig(t)
	r.startedRun()
	job := r.disp.all()[0]
	rs := &relStore{RunnerStore: r.ho, recordErrs: []error{holdout.ErrHalted}, releaseErr: errors.New("connection reset")}
	w := &countingWaker{Waker: acceptance.StoreWaker{Store: r.st, Forge: forgeName}}
	d := funcDriver(func(context.Context, acceptance.DriverInput, *holdout.Reader) (acceptance.Report, error) {
		return allPass().report, nil
	})
	if err := r.runnerFor(d, rs, w, running{}, 0).Run(t.Context(), job); !errors.Is(err, acceptance.ErrHalted) {
		t.Fatalf("error = %v, want ErrHalted", err)
	}
	if n := w.wakes.Load(); n != 1 {
		t.Errorf("%d wakes, want 1: the store released the attempt when it refused the record", n)
	}
}

func TestRunner_ReleaseFailureLoggedStatically(t *testing.T) { // SEC-11
	t.Parallel()
	r := newRig(t)
	r.startedRun()
	job := r.disp.all()[0]
	rs := &relStore{RunnerStore: r.ho, releaseErr: errors.New("the store said " + canary)}
	w := &countingWaker{Waker: acceptance.StoreWaker{Store: r.st, Forge: forgeName}}
	d := funcDriver(func(context.Context, acceptance.DriverInput, *holdout.Reader) (acceptance.Report, error) {
		return acceptance.Report{}, acceptance.ErrDriverUnavailable
	})
	err := r.runnerFor(d, rs, w, running{}, 0).Run(t.Context(), job)
	if !errors.Is(err, acceptance.ErrDriverUnavailable) || strings.Contains(err.Error(), canary) {
		t.Fatalf("error = %v, want the original class without the canary", err)
	}
	mustContain(t, "the log", r.logs.String(), "acceptance_release_failed")
	mustNotContain(t, "the log", r.logs.String(), canary)
	if n := w.wakes.Load(); n != 0 {
		t.Errorf("%d wakes after a failed release, want none", n)
	}
}

// deadlineMargin leaves the driver 100ms before the report deadline, which is 30 minutes after the open.
const deadlineMargin = 30*time.Minute - 100*time.Millisecond

func timeouts(in acceptance.DriverInput) acceptance.Report {
	var rep acceptance.Report
	for _, b := range in.Bindings {
		rep.Scenarios = append(rep.Scenarios, acceptance.ScenarioReport{ScenarioID: b.ScenarioID, Symptom: holdout.SymptomTimeout})
	}
	return rep
}

func TestRunner_ReportAfterDriverDeadlineIsRecorded(t *testing.T) { // PIP-15, P6
	t.Parallel()
	r := newRig(t)
	r.startedRun()
	job := r.disp.all()[0]
	rs := &recordingStore{RunnerStore: r.ho}
	w := &countingWaker{Waker: acceptance.StoreWaker{Store: r.st, Forge: forgeName}}
	d := funcDriver(func(ctx context.Context, in acceptance.DriverInput, rd *holdout.Reader) (acceptance.Report, error) {
		<-ctx.Done()
		if !errors.Is(context.Cause(ctx), acceptance.ErrReportDeadline) {
			t.Errorf("cause = %v, want ErrReportDeadline", context.Cause(ctx))
		}
		if want := rd.ReportBy().Add(-deadlineMargin); !in.Deadline.Equal(want) {
			t.Errorf("deadline = %v, want ReportBy less the margin %v", in.Deadline, want)
		}
		return timeouts(in), nil
	})
	if err := r.runnerFor(d, rs, w, running{}, deadlineMargin).Run(t.Context(), job); err != nil {
		t.Fatalf("Run = %v, want nil", err)
	}
	if rs.records.Load() != 1 || w.wakes.Load() != 1 {
		t.Errorf("%d records and %d wakes, want 1 and 1", rs.records.Load(), w.wakes.Load())
	}
	rs.wantReleases(t, job)
	res, err := r.testResult(job)
	if err != nil || !res.Final || res.Passed {
		t.Fatalf("result = %+v, %v; want a final failure", res, err)
	}
	for id, sy := range res.Symptoms {
		if sy != holdout.SymptomTimeout {
			t.Errorf("symptom of %s = %q, want timeout", id, sy)
		}
	}
	if len(res.Symptoms) == 0 {
		t.Error("no symptoms recorded")
	}
}

// cleanupProbe records what the runner had done when a Cleanup ran.
type cleanupProbe struct {
	calls                atomic.Int32
	records, wakes, rels int64
	ctxErr               error
}

func (p *cleanupProbe) cleanup(rs *recordingStore, w *countingWaker) acceptance.Cleanup {
	return func(ctx context.Context) {
		p.calls.Add(1)
		p.records, p.wakes, p.rels, p.ctxErr = rs.records.Load(), w.wakes.Load(), int64(len(rs.releases())), ctx.Err()
	}
}

func TestRunner_CleanupRunsAfterRecordAndWake(t *testing.T) { // PIP-15, P6
	t.Parallel()
	r := newRig(t)
	r.startedRun()
	job := r.disp.all()[0]
	rs := &recordingStore{RunnerStore: r.ho}
	w := &countingWaker{Waker: acceptance.StoreWaker{Store: r.st, Forge: forgeName}}
	var p cleanupProbe
	d := cleanupDriver(func(context.Context, acceptance.DriverInput, *holdout.Reader) (acceptance.Report, acceptance.Cleanup, error) {
		return allPass().report, p.cleanup(rs, w), nil
	})
	if err := r.runnerFor(d, rs, w, running{}, 0).Run(t.Context(), job); err != nil {
		t.Fatal(err)
	}
	if n := p.calls.Load(); n != 1 {
		t.Fatalf("cleanup ran %d times, want 1", n)
	}
	if p.records != 1 || p.wakes != 1 || p.ctxErr != nil {
		t.Errorf("at cleanup: %d records, %d wakes, ctx error %v; want 1, 1, nil", p.records, p.wakes, p.ctxErr)
	}
}

func TestRunner_CleanupRunsOnEveryPath(t *testing.T) { // P6, SEC-6
	t.Parallel()
	cases := []struct {
		name    string
		margin  time.Duration
		useHalt bool
		// drive is the driver body; cancel cancels the job's context.
		drive func(r *rig, ctx context.Context, in acceptance.DriverInput, cancel context.CancelFunc) (acceptance.Report, error)
	}{
		{name: "unavailable", drive: func(*rig, context.Context, acceptance.DriverInput, context.CancelFunc) (acceptance.Report, error) {
			return acceptance.Report{}, acceptance.ErrDriverUnavailable
		}},
		{name: "job mismatch", drive: func(*rig, context.Context, acceptance.DriverInput, context.CancelFunc) (acceptance.Report, error) {
			return acceptance.Report{}, acceptance.ErrJobMismatch
		}},
		{name: "bad report", drive: func(*rig, context.Context, acceptance.DriverInput, context.CancelFunc) (acceptance.Report, error) {
			return acceptance.Report{}, acceptance.ErrBadReport
		}},
		{name: "malformed report", drive: func(*rig, context.Context, acceptance.DriverInput, context.CancelFunc) (acceptance.Report, error) {
			return acceptance.Report{Scenarios: []acceptance.ScenarioReport{{ScenarioID: "ghost", Passed: true}}}, nil
		}},
		{name: "generic error", drive: func(*rig, context.Context, acceptance.DriverInput, context.CancelFunc) (acceptance.Report, error) {
			return acceptance.Report{}, errors.New("the driver crashed")
		}},
		{name: "parent cancel", drive: func(_ *rig, _ context.Context, _ acceptance.DriverInput, cancel context.CancelFunc) (acceptance.Report, error) {
			cancel()
			return allPass().report, nil
		}},
		{name: "halt after the driver", useHalt: true, drive: func(r *rig, _ context.Context, _ acceptance.DriverInput, _ context.CancelFunc) (acceptance.Report, error) {
			r.halt.halted.Store(true)
			return allPass().report, nil
		}},
		{name: "error after the deadline", margin: deadlineMargin, drive: func(_ *rig, ctx context.Context, _ acceptance.DriverInput, _ context.CancelFunc) (acceptance.Report, error) {
			<-ctx.Done()
			return acceptance.Report{}, ctx.Err()
		}},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			r := newRig(t)
			r.startedRun()
			job := r.disp.all()[0]
			rs := &recordingStore{RunnerStore: r.ho}
			w := &countingWaker{Waker: acceptance.StoreWaker{Store: r.st, Forge: forgeName}}
			ctx, cancel := context.WithCancel(t.Context())
			defer cancel()
			var p cleanupProbe
			d := cleanupDriver(func(dctx context.Context, in acceptance.DriverInput, _ *holdout.Reader) (acceptance.Report, acceptance.Cleanup, error) {
				rep, err := tc.drive(r, dctx, in, cancel)
				return rep, p.cleanup(rs, w), err
			})
			var halt acceptance.Halt = running{}
			if tc.useHalt {
				halt = r.halt
			}
			_ = r.runnerFor(d, rs, w, halt, tc.margin).Run(ctx, job)
			if n := p.calls.Load(); n != 1 {
				t.Fatalf("cleanup ran %d times, want 1", n)
			}
			if p.records+p.rels < 1 || p.wakes != 1 || p.ctxErr != nil {
				t.Errorf("at cleanup: %d records, %d releases, %d wakes, ctx error %v; want an outcome, 1 wake, nil", p.records, p.rels, p.wakes, p.ctxErr)
			}
		})
	}
}

func TestRunner_CleanupPanicIsContained(t *testing.T) { // SEC-11
	t.Parallel()
	r := newRig(t)
	r.startedRun()
	job := r.disp.all()[0]
	rs := &recordingStore{RunnerStore: r.ho}
	w := &countingWaker{Waker: acceptance.StoreWaker{Store: r.st, Forge: forgeName}}
	d := cleanupDriver(func(context.Context, acceptance.DriverInput, *holdout.Reader) (acceptance.Report, acceptance.Cleanup, error) {
		return allPass().report, func(context.Context) { panic("teardown said " + canary) }, nil
	})
	if err := r.runnerFor(d, rs, w, running{}, 0).Run(t.Context(), job); err != nil {
		t.Fatalf("Run = %v, want its normal result", err)
	}
	if rs.records.Load() != 1 {
		t.Errorf("%d records, want 1", rs.records.Load())
	}
	mustContain(t, "the log", r.logs.String(), "acceptance_driver_cleanup_panicked")
	mustNotContain(t, "the log", r.logs.String(), canary)
}

func TestRunner_DriverErrorAfterDeadlineDoesNotLeak(t *testing.T) { // SEC-11
	t.Parallel()
	r := newRig(t)
	r.startedRun()
	job := r.disp.all()[0]
	rs := &recordingStore{RunnerStore: r.ho}
	d := funcDriver(func(ctx context.Context, _ acceptance.DriverInput, _ *holdout.Reader) (acceptance.Report, error) {
		<-ctx.Done()
		return acceptance.Report{}, fmt.Errorf("the platform said %s: %w", canary, ctx.Err())
	})
	err := r.runnerFor(d, rs, acceptance.StoreWaker{Store: r.st, Forge: forgeName}, running{}, deadlineMargin).Run(t.Context(), job)
	if !errors.Is(err, acceptance.ErrDriverUnavailable) || strings.Contains(err.Error(), canary) {
		t.Fatalf("error = %v, want ErrDriverUnavailable without the canary", err)
	}
	rs.wantReleases(t, job, holdout.ReleaseUnavailable)
	if rs.records.Load() != 0 {
		t.Errorf("%d records", rs.records.Load())
	}
	mustNotContain(t, "the log", r.logs.String(), canary)
}

func TestRunner_FenceAfterReportRecordsNothing(t *testing.T) { // SEC-6
	t.Parallel()
	for name, tc := range map[string]struct {
		margin time.Duration
		wait   bool
	}{
		"before the driver's deadline": {},
		"after the driver's deadline":  {margin: deadlineMargin, wait: true},
	} {
		t.Run(name, func(t *testing.T) {
			t.Parallel()
			r := newRig(t)
			r.startedRun()
			job := r.disp.all()[0]
			rs := &recordingStore{RunnerStore: r.ho}
			w := &countingWaker{Waker: acceptance.StoreWaker{Store: r.st, Forge: forgeName}}
			ctx, cancel := context.WithCancel(t.Context())
			defer cancel()
			d := funcDriver(func(dctx context.Context, in acceptance.DriverInput, _ *holdout.Reader) (acceptance.Report, error) {
				if tc.wait {
					<-dctx.Done()
				}
				cancel()
				return timeouts(in), nil
			})
			err := r.runnerFor(d, rs, w, running{}, tc.margin).Run(ctx, job)
			if !errors.Is(err, acceptance.ErrHalted) {
				t.Fatalf("error = %v, want ErrHalted", err)
			}
			if rs.records.Load() != 0 {
				t.Errorf("%d records after a fence", rs.records.Load())
			}
			rs.wantReleases(t, job, holdout.ReleaseFenced)
			r.wantOpenedNotRecorded(job)
		})
	}
}

func TestRunner_LateBadReportAndJobMismatchKeepTheirResult(t *testing.T) { // PIP-15, P6
	t.Parallel()
	for _, tc := range []struct {
		name    string
		err     error
		wantLog string
	}{
		{"bad report", acceptance.ErrBadReport, "acceptance_bad_report"},
		{"job mismatch", acceptance.ErrJobMismatch, "acceptance_job_mismatch"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			r := newRig(t)
			r.startedRun()
			job := r.disp.all()[0]
			rs := &recordingStore{RunnerStore: r.ho}
			w := &countingWaker{Waker: acceptance.StoreWaker{Store: r.st, Forge: forgeName}}
			d := funcDriver(func(ctx context.Context, _ acceptance.DriverInput, _ *holdout.Reader) (acceptance.Report, error) {
				<-ctx.Done()
				if !errors.Is(context.Cause(ctx), acceptance.ErrReportDeadline) {
					t.Errorf("cause = %v, want ErrReportDeadline", context.Cause(ctx))
				}
				return acceptance.Report{}, fmt.Errorf("%s: %w", canary, tc.err)
			})
			err := r.runnerFor(d, rs, w, running{}, deadlineMargin).Run(t.Context(), job)
			if !errors.Is(err, tc.err) || strings.Contains(err.Error(), canary) {
				t.Fatalf("error = %v, want %v", err, tc.err)
			}
			logs := r.logs.String()
			if !strings.Contains(logs, tc.wantLog) {
				t.Errorf("no %s in the log:\n%s", tc.wantLog, logs)
			}
			if strings.Contains(logs, "acceptance_driver_unavailable") {
				t.Errorf("the late error was logged as unavailable:\n%s", logs)
			}
			if rs.records.Load() != 0 || w.wakes.Load() != 1 {
				t.Errorf("%d records and %d wakes, want 0 and 1", rs.records.Load(), w.wakes.Load())
			}
			rs.wantReleases(t, job, holdout.ReleaseUnavailable)
			r.wantOpenedNotRecorded(job)
		})
	}
}
