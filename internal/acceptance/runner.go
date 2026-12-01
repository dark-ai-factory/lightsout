// Copyright 2026 The Lightsout Authors
// SPDX-License-Identifier: Apache-2.0

package acceptance

import (
	"context"
	"errors"
	"fmt"
	"log/slog"
	"slices"
	"time"

	"github.com/elliott-davis/lightsout/internal/holdout"
	"github.com/elliott-davis/lightsout/internal/loop"
)

// ErrHalted is returned by [Runner.Run] while the installation is halted: nothing was opened (SEC-6).
var ErrHalted = loop.ErrHalted

// recordAttempts is how many times the runner tries to record an outcome. Open is one-shot, so a transient store
// failure must not lose a run that already finished.
const recordAttempts = 3

// DefaultRecordMargin is how long before the report deadline the runner stops the driver, so the outcome can still be
// recorded. It is the [RunnerDeps.RecordMargin] default.
const DefaultRecordMargin = 30 * time.Second

// MinRecordWindow is the least part of RecordMargin left for the post-driver halt read and the record tries, after the
// executor's return grace.
const MinRecordWindow = 10 * time.Second

// releaseTimeout bounds the release of an attempt and the wake that follows it. It runs detached from the job's
// context, which a fence or a shutdown has already cancelled (SEC-6).
const releaseTimeout = 10 * time.Second

// RunnerDeps are the runner's collaborators. All but RecordMargin are required.
type RunnerDeps struct {
	Store       RunnerStore
	Driver      Driver
	Waker       Waker
	Credentials RunnerCredentials
	// Halt is read before the attempt is opened and again after the driver returns (SEC-6).
	Halt Halt
	// Clock is compared with the attempt's report deadline to bound the driver.
	Clock func() time.Time
	// RecordMargin is how long before the report deadline the driver's context ends. Zero means
	// [DefaultRecordMargin]. It must be less than MaxRunDuration and at least the executor's return grace plus MinRecordWindow; see driver.Layered.CheckBudget.
	RecordMargin time.Duration
	Logger       *slog.Logger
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
	case d.Halt == nil:
		return nil, errors.New("acceptance: nil runner halt")
	case d.Clock == nil:
		return nil, errors.New("acceptance: nil runner clock")
	case d.Logger == nil:
		return nil, errors.New("acceptance: nil logger")
	case d.RecordMargin < 0:
		return nil, errors.New("acceptance: negative record margin")
	}
	if d.RecordMargin == 0 {
		d.RecordMargin = DefaultRecordMargin
	}
	return &Runner{d: d}, nil
}

// Run runs one job. A [holdout.ErrDenied] from the store (an expired, fenced or reused attempt, a foreign credential)
// is returned as it is. So is a job whose pinned fields differ from the grant: the holdout store refuses it before the
// attempt is opened. [ErrJobMismatch] now comes from the post-Open defence-in-depth check or from the driver's
// switch-key binding. A malformed report, from the driver or found by the runner, is [ErrBadReport].
// An attempt the driver could not run (infrastructure, a panic, an error after the deadline other than [ErrBadReport] or
// [ErrJobMismatch], which keep their own result) is [ErrDriverUnavailable], and one cut
// short by a halt, a fence or a shutdown is [ErrHalted]. All of these record nothing. Once the attempt is open, the
// runner releases it (cause unavailable, or fenced for a halt, a fence or a shutdown) and wakes the scheduler, so the
// attempt stops holding the run and the scheduler decides at once; a release that fails is logged and the attempt
// falls back to its deadline (PIP-15, SEC-6, P6). Nothing is released before the attempt is opened, after a credential
// error or a denial from the store, or when the outcome is uncertain. A driver error of any other kind is [ErrDriver], with no
// cause, after every bound scenario was recorded as failed with the symptom "unexpected-error". A halt the store
// observes at record time (the halt landed after the post-driver check) is [ErrHalted] too, joined with
// [holdout.ErrHalted]: nothing was recorded, the store has released the attempt fenced, and the scheduler is woken (SEC-6).
// A halt the store observes at Open is [ErrHalted] joined with [holdout.ErrHalted] as well: nothing is opened, released or
// woken, and the scheduler re-dispatches the unopened attempt after the resume (SEC-6).
//
// The driver's context ends with cause [ErrReportDeadline] at DriverInput.Deadline. A nil-error report is recorded even
// after that (the store refuses it as late past ReportBy); an error after it is [ErrDriverUnavailable], except [ErrJobMismatch]
// and [ErrBadReport], which keep their own result. The driver's
// [Cleanup] runs once, last, after the record or release and the wake, on every path.
func (r *Runner) Run(ctx context.Context, job Job) error {
	halted, err := r.d.Halt.HaltedNow(ctx)
	if err != nil {
		return errors.Join(ErrHalted, fmt.Errorf("read halt state: %w", err))
	}
	if halted {
		return ErrHalted
	}
	cred, err := r.d.Credentials.RunnerCredential(ctx, job.Repo, job.Assignment)
	if err != nil {
		return fmt.Errorf("runner credential: %w", err)
	}
	rd, err := r.d.Store.OpenPinned(ctx, cred, job.RunID, job.Attempt, holdout.JobPins{
		Repo: job.Repo, Issue: job.Issue, CandidateSHA: job.CandidateSHA, ArtifactDigest: job.ArtifactDigest,
		SwitchConfigDigest: job.SwitchConfigDigest, SwitchKey: job.SwitchKey,
	})
	if err != nil {
		if errors.Is(err, holdout.ErrHalted) {
			// The store refused the open on a halt: nothing was opened, so there is nothing to release and nothing to wake (SEC-6).
			r.d.Logger.ErrorContext(ctx, "acceptance_run_halted")
			return errors.Join(ErrHalted, err)
		}
		r.releaseAfterOpenError(ctx, cred, job, err)
		return err
	}
	// The job is untrusted until it matches what the holdout store granted (SEC-10).
	pins, suite := rd.Pins(), rd.Suite()
	// Defence in depth: the store already compared these fields in the Open transaction. RunID is checked because
	// the reader was selected by job.RunID.
	if job.RunID != pins.RunID || job.Repo != suite.Repo || job.Issue != suite.Issue || job.CandidateSHA != pins.CandidateSHA ||
		job.ArtifactDigest != pins.ArtifactDigest || job.SwitchConfigDigest != pins.SwitchConfigDigest ||
		job.SwitchKey != pins.SwitchKey {
		r.d.Logger.ErrorContext(ctx, "acceptance_job_mismatch")
		// Release what was opened, named by the store's own values: the job is untrusted here.
		r.release(ctx, cred, Job{RunID: pins.RunID, Attempt: job.Attempt, Repo: suite.Repo, Issue: suite.Issue}, holdout.ReleaseUnavailable)
		return ErrJobMismatch
	}
	// Every field is taken from the pins except Attempt and Assignment, which Open already authenticated. The switch
	// key and the canonical configuration come from the store's record, so the driver never sees the job's claim.
	in := DriverInput{
		Job: Job{
			RunID: pins.RunID, Attempt: job.Attempt, Assignment: job.Assignment, Repo: suite.Repo, Issue: suite.Issue,
			SwitchKey: pins.SwitchKey, CandidateSHA: pins.CandidateSHA, ArtifactDigest: pins.ArtifactDigest,
			SwitchConfigDigest: pins.SwitchConfigDigest,
		},
		SwitchConfig: pins.SwitchConfig,
		Bindings:     rd.Bindings(),
	}
	ids := make([]string, 0, len(in.Bindings))
	for _, b := range in.Bindings {
		ids = append(ids, b.ScenarioID)
	}
	slices.Sort(ids)
	remaining := rd.ReportBy().Sub(r.d.Clock()) - r.d.RecordMargin
	if remaining <= 0 {
		r.d.Logger.ErrorContext(ctx, "acceptance_no_time_left")
		r.release(ctx, cred, job, holdout.ReleaseUnavailable)
		return ErrDriverUnavailable
	}
	in.Deadline = rd.ReportBy().Add(-r.d.RecordMargin)
	dctx, cancel := context.WithTimeoutCause(ctx, remaining, ErrReportDeadline)
	defer cancel()
	report, cleanup, derr := runDriver(dctx, r.d.Driver, in, rd)
	// Cleanup runs last, after the record or release and the wake, so teardown cannot void a report or delay a release.
	defer r.cleanup(ctx, cleanup)
	// A fence or shutdown (the parent context) or a halt means the run was cut short: record nothing (SEC-6).
	if ctx.Err() != nil {
		r.d.Logger.ErrorContext(ctx, "acceptance_run_halted")
		r.release(ctx, cred, job, holdout.ReleaseFenced)
		return ErrHalted
	}
	halted, herr := r.d.Halt.HaltedNow(ctx)
	if herr != nil || halted {
		r.d.Logger.ErrorContext(ctx, "acceptance_run_halted")
		r.release(ctx, cred, job, holdout.ReleaseFenced)
		if herr != nil {
			return errors.Join(ErrHalted, fmt.Errorf("read halt state: %w", herr))
		}
		return ErrHalted
	}
	if errors.Is(derr, ErrJobMismatch) {
		r.d.Logger.ErrorContext(ctx, "acceptance_job_mismatch")
		r.release(ctx, cred, job, holdout.ReleaseUnavailable)
		return ErrJobMismatch
	}
	// A report the driver found malformed is a platform fault, like one outcomeOf rejects: nothing is recorded, the
	// attempt is released and the scheduler woken, and the coder is not charged (PIP-15, P6).
	if errors.Is(derr, ErrBadReport) {
		r.d.Logger.ErrorContext(ctx, "acceptance_bad_report")
		r.release(ctx, cred, job, holdout.ReleaseUnavailable)
		return ErrBadReport
	}
	if errors.Is(derr, ErrDriverUnavailable) || (derr != nil && dctx.Err() != nil) {
		r.d.Logger.ErrorContext(ctx, "acceptance_driver_unavailable")
		r.release(ctx, cred, job, holdout.ReleaseUnavailable)
		return ErrDriverUnavailable
	}
	if derr != nil {
		// Static message only: the error text may hold private content (SEC-11).
		r.d.Logger.ErrorContext(ctx, "acceptance_driver_failed")
		out := failAll(ids, holdout.SymptomError)
		// The scheduler is woken even when the record failed: it reads the outcome from the holdout store (P6).
		rerr := r.record(ctx, cred, job, out)
		if errors.Is(rerr, ErrHalted) {
			r.d.Logger.ErrorContext(ctx, "acceptance_run_halted")
			r.releaseAfterHalt(ctx, cred, job)
			return rerr
		}
		werr := r.wake(ctx, job)
		if rerr != nil || werr != nil {
			return errors.Join(rerr, werr)
		}
		return ErrDriver
	}
	out, err := outcomeOf(ids, report)
	if err != nil {
		r.release(ctx, cred, job, holdout.ReleaseUnavailable)
		return err
	}
	rerr := r.record(ctx, cred, job, out)
	if errors.Is(rerr, ErrHalted) {
		r.d.Logger.ErrorContext(ctx, "acceptance_run_halted")
		r.releaseAfterHalt(ctx, cred, job)
		return rerr
	}
	werr := r.wake(ctx, job)
	if rerr != nil || werr != nil {
		return errors.Join(rerr, werr)
	}
	return nil
}

// runDriver calls the driver and turns a panic into [ErrDriverUnavailable]. The panic value is discarded: it may hold
// private text (SEC-11).
func runDriver(ctx context.Context, d Driver, in DriverInput, rd *holdout.Reader) (rep Report, c Cleanup, err error) {
	defer func() {
		if recover() != nil {
			rep, c, err = Report{}, nil, fmt.Errorf("driver panicked: %w", ErrDriverUnavailable)
		}
	}()
	return d.Run(ctx, in, rd)
}

// cleanup calls the driver's Cleanup on a context detached from the job's, which a fence or a shutdown may have
// cancelled. A panic is contained and its value discarded: it may hold private text (SEC-11).
func (r *Runner) cleanup(ctx context.Context, c Cleanup) {
	if c == nil {
		return
	}
	defer func() {
		if recover() != nil {
			r.d.Logger.ErrorContext(ctx, "acceptance_driver_cleanup_panicked")
		}
	}()
	c(context.WithoutCancel(ctx))
}

// release ends an opened attempt the runner will record nothing for, then wakes the scheduler so it need not wait for the
// attempt's deadline (PIP-15, P6). It runs detached from ctx, which a fence or a shutdown has cancelled, and bounded by
// [releaseTimeout]. A failure is logged with a static message (the error text may hold private content, SEC-11), and
// nothing is woken: the attempt falls back to its deadline. It reports whether the release succeeded.
func (r *Runner) release(ctx context.Context, cred holdout.Credential, job Job, cause holdout.ReleaseCause) bool {
	return r.releaseWith(ctx, cred, job, cause, false)
}

// releaseMaybeUnopened is [Runner.release] for an Open that returned an error: the open may not have committed, and
// then the store refuses the release as not opened. That refusal is expected: it is logged at debug level, and nothing
// is woken, because nothing changed.
func (r *Runner) releaseMaybeUnopened(ctx context.Context, cred holdout.Credential, job Job, cause holdout.ReleaseCause) {
	r.releaseWith(ctx, cred, job, cause, true)
}

// releaseAfterOpenError ends the attempt after an Open that failed. The store may have committed the open without
// handing us a reader, so it is released, or it would hold the run until its deadline. A denial opened nothing, so
// there is nothing to release. If the context ended, the cut was a fence or a shutdown, not a fault of the runner.
func (r *Runner) releaseAfterOpenError(ctx context.Context, cred holdout.Credential, job Job, err error) {
	if errors.Is(err, holdout.ErrDenied) {
		return
	}
	cause := holdout.ReleaseUnavailable
	if ctx.Err() != nil {
		cause = holdout.ReleaseFenced
	}
	r.releaseMaybeUnopened(ctx, cred, job, cause)
}

// releaseAfterHalt releases fenced after the store refused a record as halted. The store has already released the
// attempt fenced in its refusal transaction, so a repeat may fail, but the scheduler is woken either way (SEC-6, P6).
func (r *Runner) releaseAfterHalt(ctx context.Context, cred holdout.Credential, job Job) {
	if r.release(ctx, cred, job, holdout.ReleaseFenced) {
		return
	}
	wctx, cancel := context.WithTimeout(context.WithoutCancel(ctx), releaseTimeout)
	defer cancel()
	if err := r.wake(wctx, job); err != nil {
		r.d.Logger.ErrorContext(wctx, "acceptance_wake_failed", "run_id", job.RunID, "attempt", job.Attempt)
	}
}

func (r *Runner) releaseWith(ctx context.Context, cred holdout.Credential, job Job, cause holdout.ReleaseCause, mayBeUnopened bool) bool {
	rctx, cancel := context.WithTimeout(context.WithoutCancel(ctx), releaseTimeout)
	defer cancel()
	if err := r.d.Store.ReleaseAttempt(rctx, cred, job.RunID, job.Attempt, cause); err != nil {
		if mayBeUnopened && errors.Is(err, holdout.ErrDenied) {
			r.d.Logger.DebugContext(rctx, "acceptance_release_not_opened", "run_id", job.RunID, "attempt", job.Attempt)
			return false
		}
		r.d.Logger.ErrorContext(rctx, "acceptance_release_failed", "run_id", job.RunID, "attempt", job.Attempt, "cause", string(cause))
		return false
	}
	if err := r.wake(rctx, job); err != nil {
		r.d.Logger.ErrorContext(rctx, "acceptance_wake_failed", "run_id", job.RunID, "attempt", job.Attempt)
	}
	return true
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
		// The store checks every other refusal, including 'recorded', before the halt, so ErrHalted proves nothing was
		// recorded even after a transient try: an earlier try that committed would have been refused as recorded.
		// So it is a clean halt, not uncertain, and is not retried (PIP-15, P6).
		if errors.Is(err, holdout.ErrHalted) {
			return errors.Join(ErrHalted, err)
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
