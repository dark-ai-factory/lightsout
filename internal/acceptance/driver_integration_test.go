// Copyright 2026 The Lightsout Authors
// SPDX-License-Identifier: Apache-2.0

package acceptance_test

import (
	"context"
	"errors"
	"io/fs"
	"log/slog"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/elliott-davis/lightsout/internal/acceptance"
	"github.com/elliott-davis/lightsout/internal/acceptance/candidates"
	"github.com/elliott-davis/lightsout/internal/acceptance/driver"
	"github.com/elliott-davis/lightsout/internal/forge"
	"github.com/elliott-davis/lightsout/internal/forge/gittree"
	"github.com/elliott-davis/lightsout/internal/holdout"
)

type fixedTrees struct{ fsys fs.FS }

func (f fixedTrees) Tree(context.Context, forge.RepoID, string) (fs.FS, error) { return f.fsys, nil }

type stubEnvironment struct{}

func (stubEnvironment) Endpoint() string               { return "http://candidate.invalid" }
func (stubEnvironment) Teardown(context.Context) error { return nil }

type stubEnvironments struct{ err error }

func (s stubEnvironments) Provision(context.Context, driver.Spec) (driver.Environment, error) {
	if s.err != nil {
		return nil, s.err
	}
	return stubEnvironment{}, nil
}

type stubExecutor struct{}

func (stubExecutor) Run(_ context.Context, in driver.ExecInput) ([]acceptance.ScenarioReport, error) {
	var out []acceptance.ScenarioReport
	for _, b := range in.Bindings {
		out = append(out, acceptance.ScenarioReport{ScenarioID: b.ScenarioID, Passed: true})
	}
	return out, nil
}

// layeredRig makes the rig's candidates real: a tree that defines the feature switch, a candidate whose switch
// configuration digest is the one the layered driver computes, and a runner over a layered driver with the given
// environments.
func layeredRig(t *testing.T, envs driver.Environments) (*rig, *acceptance.Runner) {
	t.Helper()
	return layeredRigWith(t, envs, stubExecutor{}, nil)
}

// layeredRigWith is layeredRig with the given executor, and a waker wrapper when w is not nil.
func layeredRigWith(t *testing.T, envs driver.Environments, ex driver.Executor, w *countingWaker) (*rig, *acceptance.Runner) {
	t.Helper()
	return layeredRigMargin(t, envs, ex, w, 0)
}

// layeredTrees serves a tree that defines the feature switch for every commit.
func layeredTrees(t *testing.T) fixedTrees {
	t.Helper()
	const flags = `{"$schema":"https://flagd.dev/schema/v0/flags.json","flags":{"dark-mode":{"state":"ENABLED","variants":{"on":true,"off":false},"defaultVariant":"off"}}}`
	tree, err := gittree.New([]gittree.Entry{{Path: "src/flagd/flags.flagd.json", Mode: gittree.ModeBlob, Data: []byte(flags)}}, gittree.Limits{})
	if err != nil {
		t.Fatal(err)
	}
	return fixedTrees{tree}
}

// layeredCandidate is the candidate at sha with the switch configuration digest the layered driver computes.
func layeredCandidate(t *testing.T, r *rig, trees fixedTrees, sha string) acceptance.Candidate {
	t.Helper()
	cfg, err := candidates.SwitchConfigAt(t.Context(), trees, r.repo, sha, "dark-mode")
	if err != nil {
		t.Fatal(err)
	}
	text, err := cfg.Canonical()
	if err != nil {
		t.Fatal(err)
	}
	return acceptance.Candidate{
		SHA: sha, ArtifactDigest: candidateOf(sha).ArtifactDigest, SwitchConfigDigest: acceptance.SwitchConfigDigest(text), SwitchConfig: text,
	}
}

// layeredRigMargin is layeredRigWith with the runner's record margin.
func layeredRigMargin(t *testing.T, envs driver.Environments, ex driver.Executor, w *countingWaker, margin time.Duration) (*rig, *acceptance.Runner) {
	t.Helper()
	return layeredRigBound(t, envs, ex, w, margin, driver.LayerBound{ScenarioTimeout: time.Nanosecond})
}

// layeredRigBound is layeredRigMargin with the layer bound the driver sizes the suite from.
func layeredRigBound(t *testing.T, envs driver.Environments, ex driver.Executor, w *countingWaker, margin time.Duration, bound driver.LayerBound) (*rig, *acceptance.Runner) {
	t.Helper()
	// A runner margin leaves the driver almost no time, so the budget floor is lowered to match.
	var minBudget time.Duration
	if margin > 0 {
		minBudget = time.Nanosecond
	}
	r := newRig(t)
	trees := layeredTrees(t)
	r.cands.cand = layeredCandidate(t, r, trees, sha3)
	d, err := driver.New(driver.Deps{
		Trees: trees, Environments: envs, Executors: map[string]driver.Executor{"go-integration": ex},
		Bounds: map[string]driver.LayerBound{"go-integration": bound}, ProvisionTimeout: time.Nanosecond,
		Logger: slog.New(slog.NewJSONHandler(r.logs, nil)), Clock: r.now, MinTestBudget: minBudget,
	})
	if err != nil {
		t.Fatal(err)
	}
	var waker acceptance.Waker = acceptance.StoreWaker{Store: r.st, Forge: forgeName}
	if w != nil {
		w.Waker = waker
		waker = w
	}
	rn := r.runnerFor(d, r.ho, waker, r.halt, margin)
	return r, rn
}

func TestRunnerDriver_CandidateFaultVersusPlatformFault(t *testing.T) { // PIP-15, P6
	t.Parallel()
	t.Run("a candidate that is not serving is the coder's failure", func(t *testing.T) {
		t.Parallel()
		r, rn := layeredRig(t, stubEnvironments{err: driver.ErrCandidateDown})
		r.startedRun()
		jobs := r.disp.all()
		if err := rn.Run(t.Context(), jobs[len(jobs)-1]); err != nil {
			t.Fatal(err)
		}
		res, err := r.ho.RunResult(t.Context(), "scheduler", jobs[0].RunID)
		if err != nil || !res.Final || res.Passed || len(res.FailedScenarios) != 2 {
			t.Fatalf("result = %+v, %v; want a final failure of both scenarios", res, err)
		}
		for id, sy := range res.Symptoms {
			if sy != holdout.SymptomUnavailable {
				t.Errorf("symptom of %s = %q, want candidate-unavailable", id, sy)
			}
		}
		r.mustReread()
		v := r.wantState("repairing")
		if v.Repairs != 1 || len(r.repairs.all()) != 1 {
			t.Errorf("repairs = %d, requests = %d, want one of each", v.Repairs, len(r.repairs.all()))
		}
	})
	t.Run("a platform outage records nothing", func(t *testing.T) {
		t.Parallel()
		r, rn := layeredRig(t, stubEnvironments{err: errors.New("the provisioner is down")})
		r.startedRun()
		jobs := r.disp.all()
		if err := rn.Run(t.Context(), jobs[len(jobs)-1]); !errors.Is(err, acceptance.ErrDriverUnavailable) {
			t.Fatalf("error = %v, want ErrDriverUnavailable", err)
		}
		r.wantOpenedNotRecorded(jobs[0])
		r.mustReread()
		if v := r.wantState("running"); v.Repairs != 0 || len(r.repairs.all()) != 0 {
			t.Errorf("repairs = %d, requests = %d, want none", v.Repairs, len(r.repairs.all()))
		}
	})
	t.Run("a healthy platform passes", func(t *testing.T) {
		t.Parallel()
		r, rn := layeredRig(t, stubEnvironments{})
		r.startedRun()
		jobs := r.disp.all()
		if err := rn.Run(t.Context(), jobs[len(jobs)-1]); err != nil {
			t.Fatal(err)
		}
		r.mustReread()
		r.wantState("passed")
	})
}

type funcExecutor func(ctx context.Context, in driver.ExecInput) ([]acceptance.ScenarioReport, error)

func (f funcExecutor) Run(ctx context.Context, in driver.ExecInput) ([]acceptance.ScenarioReport, error) {
	return f(ctx, in)
}

func TestRunnerDriver_ReportOutsideLayerChargesNobody(t *testing.T) { // PIP-15, P6, SEC-11
	t.Parallel()
	w := &countingWaker{}
	ex := funcExecutor(func(context.Context, driver.ExecInput) ([]acceptance.ScenarioReport, error) {
		return []acceptance.ScenarioReport{{ScenarioID: "not-a-bound-scenario", Passed: true}}, nil
	})
	r, rn := layeredRigWith(t, stubEnvironments{}, ex, w)
	r.startedRun()
	jobs := r.disp.all()
	if err := rn.Run(t.Context(), jobs[len(jobs)-1]); !errors.Is(err, acceptance.ErrBadReport) {
		t.Fatalf("error = %v, want ErrBadReport", err)
	}
	if n := w.wakes.Load(); n != 1 {
		t.Errorf("%d wakes after a bad report, want 1 (the release wakes)", n)
	}
	r.wantOpenedNotRecorded(jobs[0])
	r.mustReread()
	if v := r.wantState("running"); v.Repairs != 0 || len(r.repairs.all()) != 0 {
		t.Errorf("repairs = %d, requests = %d, want none", v.Repairs, len(r.repairs.all()))
	}
}

func TestRunner_SwappedSwitchKeyRefusedByProductionDriver(t *testing.T) { // PIP-3, SEC-10
	t.Parallel()
	for _, key := range []string{"other-switch", "dark-mode "} {
		t.Run(key, func(t *testing.T) {
			t.Parallel()
			var execs atomic.Int64
			ex := funcExecutor(func(context.Context, driver.ExecInput) ([]acceptance.ScenarioReport, error) {
				execs.Add(1)
				return nil, nil
			})
			w := &countingWaker{}
			r, rn := layeredRigWith(t, stubEnvironments{}, ex, w)
			r.startedRun()
			jobs := r.disp.all()
			job := jobs[len(jobs)-1]
			job.SwitchKey = key
			// The store pins the switch key (WI-24cj): OpenPinned refuses the job as pins before the attempt opens, so the
			// production driver never sees it. The driver's own checks are covered by its package tests.
			if err := rn.Run(t.Context(), job); !errors.Is(err, holdout.ErrDenied) {
				t.Fatalf("error = %v, want ErrDenied", err)
			}
			if n := execs.Load(); n != 0 {
				t.Errorf("%d executor runs for a swapped switch key", n)
			}
			r.wantUnopened(jobs[0])
			r.mustReread()
			if q, qerr := r.svc.Qualification(t.Context(), r.repo, r.issue.Number); qerr != nil || q.Passed {
				t.Errorf("qualification = %+v, %v; want not passed", q, qerr)
			}
		})
	}
}

func TestRunnerDriver_StalledCandidateIsARepairNotAPage(t *testing.T) { // PIP-15, P6
	t.Parallel()
	r, rn, started := stalledRig(t, stubEnvironments{}, nil)
	r.startedRun()
	job := r.disp.all()[0]
	err := rn.Run(t.Context(), job)
	wantStalled(t, started)
	if err != nil {
		t.Fatalf("Run = %v, want nil", err)
	}
	res, err := r.testResult(job)
	if err != nil || !res.Final || res.Passed || len(res.FailedScenarios) != 2 {
		t.Fatalf("result = %+v, %v; want a final failure of both scenarios", res, err)
	}
	for id, sy := range res.Symptoms {
		if sy != holdout.SymptomTimeout {
			t.Errorf("symptom of %s = %q, want timeout", id, sy)
		}
	}
	if res.Revision != r.rev {
		t.Errorf("suite revision = %q, want the frozen %q", res.Revision, r.rev)
	}
	r.mustReread()
	v := r.wantState("repairing")
	if v.Repairs != 1 {
		t.Errorf("repairs = %d, want 1", v.Repairs)
	}
	reqs := r.repairs.all()
	if len(reqs) != 1 || len(reqs[0].Failures) == 0 {
		t.Fatalf("repair requests = %+v, want one", reqs)
	}
	for _, f := range reqs[0].Failures {
		if f.Symptom != "the scenario did not finish in time" {
			t.Errorf("feedback symptom = %q, want the timeout text", f.Symptom)
		}
	}
	if pages := r.pager.all(); len(pages) != 0 {
		t.Errorf("pages = %+v, want none", pages)
	}
	if res.Attempts[0].Released != "" {
		t.Errorf("the attempt was released (%q), want it recorded", res.Attempts[0].Released)
	}
}

// stallBudget is the driver's time before the report deadline in stalledRig. The runner's real-time timer must not
// fire before runLayers starts, even on a loaded machine, so the stall is the executor's and not provisioning's.
const stallBudget = 2 * time.Second

// stalledRig is a layered rig whose executor blocks until the driver's deadline, which the margin makes stallBudget.
// The returned flag is set when the executor started, so a test can tell a deadline that fired first.
func stalledRig(t *testing.T, envs driver.Environments, w *countingWaker) (*rig, *acceptance.Runner, *atomic.Bool) {
	t.Helper()
	started := &atomic.Bool{}
	ex := funcExecutor(func(ctx context.Context, _ driver.ExecInput) ([]acceptance.ScenarioReport, error) {
		started.Store(true)
		<-ctx.Done()
		return nil, ctx.Err()
	})
	r, rn := layeredRigMargin(t, envs, ex, w, 30*time.Minute-stallBudget)
	return r, rn, started
}

// wantStalled fails the test with a precise message when the executor never started.
func wantStalled(t *testing.T, started *atomic.Bool) {
	t.Helper()
	if !started.Load() {
		t.Fatal("deadline fired before the layers started")
	}
}

// blockingEnv blocks in Teardown until it is released or its context ends.
type blockingEnv struct {
	entered chan struct{}
	release chan struct{}
	calls   atomic.Int32
}

func (e *blockingEnv) Endpoint() string { return "http://candidate.invalid" }

func (e *blockingEnv) Teardown(ctx context.Context) error {
	if e.calls.Add(1) == 1 {
		close(e.entered)
	}
	select {
	case <-e.release:
	case <-ctx.Done():
	}
	return nil
}

type blockingEnvs struct{ env *blockingEnv }

func (b blockingEnvs) Provision(context.Context, driver.Spec) (driver.Environment, error) {
	return b.env, nil
}

func TestRunnerDriver_TeardownAfterRecord(t *testing.T) { // PIP-15, P6
	t.Parallel()
	for _, tc := range []struct {
		name string
		ex   driver.Executor
		// wantOutcome checks the store while Teardown is blocked.
		wantOutcome func(t *testing.T, r *rig, job acceptance.Job)
	}{
		{"a recorded outcome", stubExecutor{}, func(t *testing.T, r *rig, job acceptance.Job) {
			t.Helper()
			res, err := r.testResult(job)
			if err != nil || !res.Final || !res.Passed {
				t.Errorf("result = %+v, %v; want a final pass recorded before the teardown", res, err)
			}
		}},
		{"an executor failure", funcExecutor(func(context.Context, driver.ExecInput) ([]acceptance.ScenarioReport, error) {
			return nil, errors.New("the executor failed")
		}), func(t *testing.T, r *rig, job acceptance.Job) {
			t.Helper()
			wantAttemptReleased(t, r, job, holdout.ReleaseUnavailable)
		}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			env := &blockingEnv{entered: make(chan struct{}), release: make(chan struct{})}
			var once sync.Once
			unblock := func() { once.Do(func() { close(env.release) }) }
			defer unblock()
			w := &countingWaker{}
			r, rn := layeredRigWith(t, blockingEnvs{env}, tc.ex, w)
			r.startedRun()
			job := r.disp.all()[0]
			done := make(chan error, 1)
			go func() { done <- rn.Run(t.Context(), job) }()
			select {
			case <-env.entered:
			case <-time.After(30 * time.Second):
				t.Fatal("the teardown never started")
			}
			tc.wantOutcome(t, r, job)
			if n := w.wakes.Load(); n != 1 {
				t.Errorf("%d wakes while the teardown is blocked, want 1", n)
			}
			select {
			case err := <-done:
				t.Fatalf("Run returned (%v) while the teardown was blocked: the worker is not held", err)
			default:
			}
			unblock()
			select {
			case rerr := <-done:
				t.Logf("Run = %v", rerr)
			case <-time.After(30 * time.Second):
				t.Fatal("Run did not return after the teardown was released")
			}
			if n := env.calls.Load(); n != 1 {
				t.Errorf("%d teardowns, want 1", n)
			}
		})
	}
}

func TestRunnerDriver_StalledCandidateEveryRoundHitsRepairCap(t *testing.T) { // PIP-15, P6
	t.Parallel()
	r, rn, started := stalledRig(t, stubEnvironments{}, nil)
	r.startedRun()
	stall := func() {
		t.Helper()
		jobs := r.disp.all()
		started.Store(false)
		err := rn.Run(t.Context(), jobs[len(jobs)-1])
		wantStalled(t, started)
		if err != nil {
			t.Fatalf("Run = %v", err)
		}
		r.mustReread()
	}
	repairMerge := func(pr int, sha string) {
		t.Helper()
		r.cands.cand = layeredCandidate(t, r, layeredTrees(t), sha)
		r.repairMerge(pr, sha)
		r.mustReread()
		r.wantState("running")
	}
	stall()
	r.wantState("repairing")
	repairMerge(103, sha4)
	stall()
	r.wantState("repairing")
	if len(r.pager.all()) != 0 {
		t.Fatal("paged before the limit")
	}
	repairMerge(104, strings.Repeat("9", 40))
	stall()
	v := r.wantState("blocked")
	if v.WaitReason != "repair-cap" || v.Repairs != 2 {
		t.Fatalf("row = %+v", v)
	}
	pages := r.pager.all()
	if len(pages) != 1 || pages[0].Reason != acceptance.ReasonRepairCap {
		t.Fatalf("pages = %+v, want one repair-cap page", pages)
	}
	// Every failure was a timeout, which is what a stalled test platform looks like: the page and the receipt say so,
	// and no runner-unavailable page is sent.
	if pages[0].Detail != acceptance.PageDetailAllTimeouts {
		t.Errorf("page detail = %q, want %q", pages[0].Detail, acceptance.PageDetailAllTimeouts)
	}
	var blocked string
	for _, c := range r.comments() {
		if strings.Contains(c.Body, ":blocked -->") {
			blocked = c.Body
		}
	}
	if !strings.Contains(blocked, "Every failure was a scenario that did not finish in time.") || !strings.Contains(blocked, "check the runners") {
		t.Errorf("blocked receipt lacks the timeout sentence:\n%s", blocked)
	}
}

func TestRunnerDriver_PlatformDownReleasedUnavailable(t *testing.T) { // PIP-15, P6
	t.Parallel()
	ex := funcExecutor(func(context.Context, driver.ExecInput) ([]acceptance.ScenarioReport, error) {
		return nil, errors.Join(driver.ErrPlatformDown, errors.New("probe: the cluster does not answer"))
	})
	w := &countingWaker{}
	r, rn := layeredRigWith(t, stubEnvironments{}, ex, w)
	r.startedRun()
	job := r.disp.all()[0]
	if err := rn.Run(t.Context(), job); !errors.Is(err, acceptance.ErrDriverUnavailable) {
		t.Fatalf("Run = %v, want ErrDriverUnavailable", err)
	}
	wantAttemptReleased(t, r, job, holdout.ReleaseUnavailable)
	if res, err := r.testResult(job); err != nil || res.Final || len(res.Symptoms) != 0 {
		t.Errorf("result = %+v, %v; want nothing recorded", res, err)
	}
	r.mustReread()
	if v := r.wantState("running"); v.Repairs != 0 || len(r.repairs.all()) != 0 {
		t.Errorf("repairs = %d, requests = %d, want none", v.Repairs, len(r.repairs.all()))
	}
	if strings.Contains(r.logs.String(), "does not answer") {
		t.Error("the executor's error text reached the log")
	}
}

func TestRunnerDriver_OversizedSuiteIsReleasedUnavailable(t *testing.T) { // PIP-15, P6
	t.Parallel()
	// Two scenarios at 10m each in one layer cannot fit the stallBudget window, so the executor's stall past the
	// deadline is the platform's sizing fault: the attempt is released and nothing is charged.
	started := &atomic.Bool{}
	ex := funcExecutor(func(ctx context.Context, _ driver.ExecInput) ([]acceptance.ScenarioReport, error) {
		started.Store(true)
		<-ctx.Done()
		return nil, ctx.Err()
	})
	w := &countingWaker{}
	r, rn := layeredRigBound(t, stubEnvironments{}, ex, w, 30*time.Minute-stallBudget, driver.LayerBound{ScenarioTimeout: 10 * time.Minute, Parallelism: 1})
	r.startedRun()
	job := r.disp.all()[0]
	err := rn.Run(t.Context(), job)
	wantStalled(t, started)
	if !errors.Is(err, acceptance.ErrDriverUnavailable) {
		t.Fatalf("Run = %v, want ErrDriverUnavailable", err)
	}
	wantAttemptReleased(t, r, job, holdout.ReleaseUnavailable)
	res, rerr := r.testResult(job)
	if rerr != nil || res.Final || len(res.FailedScenarios) != 0 || len(res.Symptoms) != 0 {
		t.Errorf("result = %+v, %v; want no outcome and no scenario result", res, rerr)
	}
	for _, line := range []string{"acceptance_suite_budget_short", "acceptance_driver_deadline_too_soon"} {
		if !strings.Contains(r.logs.String(), line) {
			t.Errorf("no %s in the log:\n%s", line, r.logs.String())
		}
	}
	r.mustReread()
	if v := r.wantState("running"); v.Repairs != 0 || len(r.repairs.all()) != 0 {
		t.Errorf("repairs = %d, requests = %d, want none", v.Repairs, len(r.repairs.all()))
	}
	if pages := r.pager.all(); len(pages) != 0 {
		t.Errorf("pages = %+v, want none", pages)
	}
}
