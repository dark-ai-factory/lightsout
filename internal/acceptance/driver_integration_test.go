// Copyright 2026 The Lightsout Authors
// SPDX-License-Identifier: Apache-2.0

package acceptance_test

import (
	"context"
	"errors"
	"io/fs"
	"log/slog"
	"sync/atomic"
	"testing"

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
	r := newRig(t)
	const flags = `{"$schema":"https://flagd.dev/schema/v0/flags.json","flags":{"dark-mode":{"state":"ENABLED","variants":{"on":true,"off":false},"defaultVariant":"off"}}}`
	tree, err := gittree.New([]gittree.Entry{{Path: "src/flagd/flags.flagd.json", Mode: gittree.ModeBlob, Data: []byte(flags)}}, gittree.Limits{})
	if err != nil {
		t.Fatal(err)
	}
	trees := fixedTrees{tree}
	cfg, err := candidates.SwitchConfigAt(t.Context(), trees, r.repo, sha3, "dark-mode")
	if err != nil {
		t.Fatal(err)
	}
	digest, err := cfg.Digest()
	if err != nil {
		t.Fatal(err)
	}
	r.cands.cand = acceptance.Candidate{SHA: sha3, ArtifactDigest: candidateOf(sha3).ArtifactDigest, SwitchConfigDigest: digest}
	d, err := driver.New(driver.Deps{
		Trees: trees, Environments: envs, Executors: map[string]driver.Executor{"go-integration": ex},
		Logger: slog.New(slog.NewJSONHandler(r.logs, nil)),
	})
	if err != nil {
		t.Fatal(err)
	}
	var waker acceptance.Waker = acceptance.StoreWaker{Store: r.st, Forge: forgeName}
	if w != nil {
		w.Waker = waker
		waker = w
	}
	rn := r.runnerFor(d, r.ho, waker, r.halt, 0)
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
			// The store does not pin the switch key, so the attempt is opened; the runner releases it as unavailable, so
			// the scheduler pages after its backoff instead of at ReportBy (WI-24cj, WI-24ca).
			if err := rn.Run(t.Context(), job); !errors.Is(err, acceptance.ErrJobMismatch) {
				t.Fatalf("error = %v, want ErrJobMismatch", err)
			}
			if n := execs.Load(); n != 0 {
				t.Errorf("%d executor runs for a swapped switch key", n)
			}
			if n := w.wakes.Load(); n != 1 {
				t.Errorf("%d wakes, want 1 (the release wakes)", n)
			}
			r.wantOpenedNotRecorded(jobs[0])
			r.mustReread()
			if q, qerr := r.svc.Qualification(t.Context(), r.repo, r.issue.Number); qerr != nil || q.Passed {
				t.Errorf("qualification = %+v, %v; want not passed", q, qerr)
			}
		})
	}
}
