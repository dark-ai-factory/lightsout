// Copyright 2026 The Lightsout Authors
// SPDX-License-Identifier: Apache-2.0

package acceptance

import (
	"context"
	"errors"
	"fmt"
	"log/slog"
	"slices"

	"github.com/elliott-davis/lightsout/internal/holdout"
	"github.com/elliott-davis/lightsout/internal/loop"
)

// ErrHalted is returned by [Runner.Run] while the installation is halted: nothing was opened (SEC-6).
var ErrHalted = loop.ErrHalted

// recordAttempts is how many times the runner tries to record an outcome. Open is one-shot, so a transient store
// failure must not lose a run that already finished.
const recordAttempts = 3

// RunnerDeps are the runner's collaborators. All but Halt are required.
type RunnerDeps struct {
	Store       RunnerStore
	Driver      Driver
	Waker       Waker
	Credentials RunnerCredentials
	// Halt is optional: nil means unfenced.
	Halt   Halt
	Logger *slog.Logger
}

// Runner opens the suite for one attempt, drives the private tests and records the public outcome (PIP-3, PIP-15).
//
// The Runner and the Driver run outside the candidate's sandbox. Candidate code never sees the Reader, a credential or
// the runner's output (AGT-2, SEC-11): the only things that leave are scenario IDs, pass flags and symptoms from the
// closed set, recorded through the holdout store. The Runner never logs the Reader, a file, a binding or a report, and
// never echoes a driver's error.
type Runner struct {
	d RunnerDeps
}

// NewRunner returns a runner.
func NewRunner(d RunnerDeps) (*Runner, error) {
	switch {
	case d.Store == nil:
		return nil, errors.New("acceptance: nil runner store")
	case d.Driver == nil:
		return nil, errors.New("acceptance: nil driver")
	case d.Waker == nil:
		return nil, errors.New("acceptance: nil waker")
	case d.Credentials == nil:
		return nil, errors.New("acceptance: nil runner credentials")
	case d.Logger == nil:
		return nil, errors.New("acceptance: nil logger")
	}
	return &Runner{d: d}, nil
}

// Run runs one job. A [holdout.ErrDenied] from Open (an expired, fenced or reused attempt, a foreign credential) is
// returned as it is. A malformed report is [ErrBadReport] and records nothing; a failed driver is [ErrDriver], with no
// cause, after every bound scenario was recorded as failed with the symptom "unexpected-error".
func (r *Runner) Run(ctx context.Context, job Job) error {
	if r.d.Halt != nil {
		halted, err := r.d.Halt.HaltedNow(ctx)
		if err != nil {
			return errors.Join(ErrHalted, fmt.Errorf("read halt state: %w", err))
		}
		if halted {
			return ErrHalted
		}
	}
	cred, err := r.d.Credentials.RunnerCredential(ctx, job.Repo, job.Assignment)
	if err != nil {
		return fmt.Errorf("runner credential: %w", err)
	}
	rd, err := r.d.Store.Open(ctx, cred, job.RunID, job.Attempt)
	if err != nil {
		return err
	}
	bindings := rd.Bindings()
	ids := make([]string, 0, len(bindings))
	for _, b := range bindings {
		ids = append(ids, b.ScenarioID)
	}
	slices.Sort(ids)
	report, derr := r.d.Driver.Run(ctx, DriverInput{Job: job, Bindings: bindings}, rd)
	if derr != nil {
		// Static message only: the error text may hold private content (SEC-11).
		r.d.Logger.ErrorContext(ctx, "acceptance_driver_failed")
		out := failAll(ids, holdout.SymptomError)
		// The scheduler is woken even when the record failed: it reads the outcome from the holdout store (P6).
		rerr := r.record(ctx, cred, job, out)
		werr := r.wake(ctx, job)
		if rerr != nil || werr != nil {
			return errors.Join(rerr, werr)
		}
		return ErrDriver
	}
	out, err := outcomeOf(ids, report)
	if err != nil {
		return err
	}
	rerr := r.record(ctx, cred, job, out)
	werr := r.wake(ctx, job)
	if rerr != nil || werr != nil {
		return errors.Join(rerr, werr)
	}
	return nil
}

func (r *Runner) wake(ctx context.Context, job Job) error {
	if err := r.d.Waker.Wake(ctx, job.Repo, job.Issue); err != nil {
		return fmt.Errorf("wake acceptance: %w", err)
	}
	return nil
}

// record stores the outcome, trying again on a transient failure without waiting (the attempt can be opened once).
// When a retry is refused after a transient failure, the earlier attempt may have committed, so the refusal says
// nothing about the outcome: it is [ErrOutcomeUncertain], not a denial (P6, PIP-15).
func (r *Runner) record(ctx context.Context, cred holdout.Credential, job Job, out holdout.Outcome) error {
	var err error
	transient := false
	for range recordAttempts {
		err = r.d.Store.RecordOutcome(ctx, cred, job.RunID, job.Attempt, out)
		if err == nil {
			return nil
		}
		refused := errors.Is(err, holdout.ErrDenied) || errors.Is(err, holdout.ErrConflict)
		if refused && transient {
			return ErrOutcomeUncertain
		}
		if refused || errors.Is(err, holdout.ErrInvalid) {
			break
		}
		transient = true
	}
	return err
}

// failAll is a failure of every bound scenario with one symptom.
func failAll(ids []string, sy holdout.Symptom) holdout.Outcome {
	out := holdout.Outcome{FailedScenarios: slices.Clone(ids), Symptoms: map[string]holdout.Symptom{}}
	for _, id := range ids {
		out.Symptoms[id] = sy
	}
	return out
}

// outcomeOf checks a driver's report against the bound scenarios and builds the outcome. An unknown or duplicate ID, a
// pass with a symptom and a failure without a defined symptom make the report malformed. A bound scenario the driver
// did not report failed with "not-run".
func outcomeOf(ids []string, rep Report) (holdout.Outcome, error) {
	seen := map[string]bool{}
	out := holdout.Outcome{Passed: true, Symptoms: map[string]holdout.Symptom{}}
	for _, sr := range rep.Scenarios {
		if !slices.Contains(ids, sr.ScenarioID) || seen[sr.ScenarioID] {
			return holdout.Outcome{}, ErrBadReport
		}
		seen[sr.ScenarioID] = true
		switch {
		case sr.Passed && sr.Symptom != "":
			return holdout.Outcome{}, ErrBadReport
		case sr.Passed:
		case !sr.Symptom.Valid():
			return holdout.Outcome{}, ErrBadReport
		default:
			out.Passed = false
			out.FailedScenarios = append(out.FailedScenarios, sr.ScenarioID)
			out.Symptoms[sr.ScenarioID] = sr.Symptom
		}
	}
	for _, id := range ids {
		if !seen[id] {
			out.Passed = false
			out.FailedScenarios = append(out.FailedScenarios, id)
			out.Symptoms[id] = holdout.SymptomNotRun
		}
	}
	slices.Sort(out.FailedScenarios)
	if out.Passed {
		out.Symptoms = nil
	}
	return out, nil
}
