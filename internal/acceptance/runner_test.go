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

	"github.com/google/go-cmp/cmp"

	"github.com/elliott-davis/lightsout/internal/acceptance"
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

// recordingStore wraps the holdout store to count calls and fail RecordOutcome.
type recordingStore struct {
	acceptance.RunnerStore
	opens, records atomic.Int64
	failFirst      int64
	failWith       error
}

func (s *recordingStore) Open(ctx context.Context, c holdout.Credential, id string, n int) (*holdout.Reader, error) {
	s.opens.Add(1)
	return s.RunnerStore.Open(ctx, c, id, n)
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
		Store: rs, Driver: r.driver, Waker: acceptance.StoreWaker{Store: r.st, Forge: forgeName}, Credentials: r.creds, Halt: halt,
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
		if err := r.runnerOn(rs, nil).Run(t.Context(), r.disp.all()[0]); err != nil {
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
		if err := r.runnerOn(rs, nil).Run(t.Context(), r.disp.all()[0]); !errors.Is(err, holdout.ErrDenied) {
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
		if err := r.runnerOn(rs, nil).Run(t.Context(), r.disp.all()[0]); err == nil {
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
	ledger := func(r *rig) string { return "m:" + r.issue.NodeID }
	open := func(r *rig) string { return "open:" + string(r.repo) }
	return []rowCase{
		{"feature row, an unknown member", feature, func(r *rig) string { return featureJSON(r, `,"extra":1`, 1) }, 1},
		{"feature row, a wrong payload version", feature, func(r *rig) string { return featureJSON(r, ``, 2) }, 1},
		{"feature row, a wrong schema version", feature, func(r *rig) string { return featureJSON(r, ``, 1) }, 2},
		{"merge ledger, an unknown member", ledger, func(*rig) string { return `{"v":1,"overflow":false,"entries":[],"extra":1}` }, 1},
		{"merge ledger, a wrong payload version", ledger, func(*rig) string { return `{"v":2,"overflow":false,"entries":[]}` }, 1},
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
		`"pinned":"","intent_revision":"","passed_plan_revision":"","paged":null,"offenders":null,"current":null,"history":null%s}`,
		v, r.issue.NodeID, string(r.repo), r.issue.Number, extra)
}

// mergePRNoObserve records a merge in verify's rows only.
func (r *rig) mergePRNoObserve(pr int, commit string) {
	r.merges.mu.Lock()
	defer r.merges.mu.Unlock()
	r.merges.by[pr] = mergeRecordOf(commit, r.now())
}
