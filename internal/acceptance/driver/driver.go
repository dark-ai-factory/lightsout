// Copyright 2026 The Lightsout Authors
// SPDX-License-Identifier: Apache-2.0

// Package driver is the production [acceptance.Driver]: it provisions an environment that runs the candidate with its
// feature switch served on, then runs the private tests against it layer by layer (PIP-3, PIP-15, AGT-2).
//
// The [Layered] driver runs outside the candidate's sandbox and sees private bindings and files, but it hands the
// environment public pins only. It separates a candidate that does not serve ([ErrCandidateDown], recorded as
// "candidate-unavailable", which charges the coder) from a platform that failed ([acceptance.ErrDriverUnavailable],
// which records nothing). It never returns, logs or wraps a port's error text: that text may hold private content
// (SEC-11).
//
// Attribution of the report deadline: a deadline reached once the environment is up, with at least
// [Deps.MinTestBudget] of test time, is the candidate's "timeout". Earlier, or with any other cause (a fence, a
// shutdown, a foreign deadline), it is unavailable and records nothing.
package driver

import (
	"context"
	"errors"
	"fmt"
	"log/slog"
	"maps"
	"slices"
	"time"

	"github.com/elliott-davis/lightsout/internal/acceptance"
	"github.com/elliott-davis/lightsout/internal/acceptance/candidates"
	"github.com/elliott-davis/lightsout/internal/candidate"
	"github.com/elliott-davis/lightsout/internal/forge"
	"github.com/elliott-davis/lightsout/internal/holdout"
)

// ErrCandidateDown says the candidate is not serving. An adapter returns it only when its own platform is healthy and
// the candidate process failed to start, crashed or refused connections. Every other failure is a platform failure.
// Misclassifying a platform failure as ErrCandidateDown would charge the coder, so an adapter that is unsure must not
// return it.
var ErrCandidateDown = errors.New("driver: the candidate is not serving")

// Spec is what an environment is provisioned from. It is public only, and nothing private may ever be added to it
// (AGT-2): the environment runs the candidate, which the coder's code controls.
type Spec struct {
	Repo           forge.RepoID
	RunID          string
	Attempt        int
	CandidateSHA   string
	ArtifactDigest string
	Switch         acceptance.SwitchConfig
}

// Environment is a running candidate. The [Spec] it is provisioned from is public only, but executors send private case
// inputs to the candidate at [Environment.Endpoint]. An adapter must therefore keep these invariants: the environment
// has no network egress (SEC-1); the candidate's stdout, logs and artifacts never reach a coder-, PR- or
// issue-visible surface (AGT-2, PIP-15); and Endpoint is an address the adapter assigns inside the sandbox network,
// never one the candidate declares.
type Environment interface {
	// Endpoint is where the candidate serves, as the executors address it.
	Endpoint() string
	// Teardown stops the candidate and frees what it held. It must honor ctx: a call that ignores ctx holds a pool
	// worker until restart, and the scheduler pages the owner once a dead run has waited AdmissionWait for admission
	// (WI-24ce).
	Teardown(ctx context.Context) error
}

// Environments provisions an environment for a spec. The spec is public only; the candidate runs sandboxed inside the
// environment, and receives private case inputs from the executors at Endpoint, so the [Environment] invariants bind
// every adapter. The production adapter is follow-up WI-24cb.
type Environments interface {
	// Provision must honor ctx: a call that ignores ctx holds a pool worker until restart, and the scheduler pages
	// the owner once a dead run has waited AdmissionWait for admission (WI-24ce). It must bound the candidate's
	// readiness itself and return [ErrCandidateDown] when the candidate does not come up: a Provision that reaches
	// the deadline is a platform failure. The readiness bound must leave at least [Deps.MinTestBudget] before
	// [acceptance.DriverInput.Deadline]; if it does not, a slow-to-ready candidate is classed unavailable, not charged. Environment resources must be named uniquely per (RunID, Attempt), because
	// one attempt's teardown can overlap the next attempt's provision on another worker.
	Provision(ctx context.Context, s Spec) (Environment, error)
}

// ExecInput is what an executor gets: the endpoint, the bindings of its layer and the reader of the private files.
// It is private and stays outside the environment.
type ExecInput struct {
	Endpoint string
	Bindings []holdout.Binding
	Reader   *holdout.Reader
}

// Executor runs the bindings of one layer. It runs outside the environment. It bounds each scenario itself and reports
// "timeout" or "candidate-unavailable" as per-scenario symptoms. It returns [ErrCandidateDown] when the candidate stops
// serving altogether, and any other error only for its own infrastructure. It must honor ctx, which the runner bounds
// by the report deadline. Once ctx ends it must return within a few seconds, and it may return the reports in hand
// together with ctx.Err(): the halt read and
// the record must also fit inside the runner's RecordMargin (30s by default), or the store refuses the record as late.
// After the report deadline, the unreported scenarios of the interrupted layer are "timeout", and later layers are
// "not-run". A scenario cut short because ctx ended must be left unreported, or reported as "timeout" or
// "candidate-unavailable", never as "behavior-mismatch" or a pass.
type Executor interface {
	Run(ctx context.Context, in ExecInput) ([]acceptance.ScenarioReport, error)
}

// Deps are the driver's collaborators. All are required, and Executors must not be empty.
type Deps struct {
	Trees        candidate.TreeReader
	Environments Environments
	// Executors maps a binding layer, such as "go-integration", to its executor.
	Executors map[string]Executor
	Logger    *slog.Logger
	// TeardownTimeout bounds an environment's teardown, which runs even when the run was cancelled. It runs through
	// the [acceptance.Cleanup] after the outcome is recorded. Default 3m.
	TeardownTimeout time.Duration
	// Clock reads the time on the runner's clock, to compare with [acceptance.DriverInput.Deadline].
	Clock func() time.Time
	// MinTestBudget is the least test time the executors must have had for a report-deadline overrun to be charged
	// to the candidate. Zero means [DefaultMinTestBudget].
	MinTestBudget time.Duration
}

// DefaultMinTestBudget is the budget floor when [Deps.MinTestBudget] is zero.
const DefaultMinTestBudget = 2 * time.Minute

// DefaultTeardownTimeout is the teardown bound when [Deps.TeardownTimeout] is zero.
const DefaultTeardownTimeout = 3 * time.Minute

// Layered runs the bindings layer by layer in one environment. It implements [acceptance.Driver].
type Layered struct {
	d Deps
}

var _ acceptance.Driver = (*Layered)(nil)

// New returns a layered driver.
func New(d Deps) (*Layered, error) {
	switch {
	case d.Trees == nil:
		return nil, errors.New("driver: nil trees")
	case d.Environments == nil:
		return nil, errors.New("driver: nil environments")
	case len(d.Executors) == 0:
		return nil, errors.New("driver: no executors")
	case d.Logger == nil:
		return nil, errors.New("driver: nil logger")
	case d.TeardownTimeout < 0:
		return nil, errors.New("driver: negative teardown timeout")
	case d.Clock == nil:
		return nil, errors.New("driver: nil clock")
	case d.MinTestBudget < 0:
		return nil, errors.New("driver: negative minimum test budget")
	}
	if d.MinTestBudget == 0 {
		d.MinTestBudget = DefaultMinTestBudget
	}
	if d.TeardownTimeout == 0 {
		d.TeardownTimeout = DefaultTeardownTimeout
	}
	for _, ex := range d.Executors {
		if ex == nil {
			return nil, errors.New("driver: nil executor")
		}
	}
	d.Executors = maps.Clone(d.Executors)
	return &Layered{d: d}, nil
}

// Run implements [acceptance.Driver]. It returns only sentinels, possibly wrapped with fixed text: a layer with no
// executor or a platform failure is [acceptance.ErrDriverUnavailable], a job whose switch cannot be served on, or whose
// pinned configuration is not the job's or the tree's, is [acceptance.ErrJobMismatch], and a report outside its layer is
// [acceptance.ErrBadReport]. A candidate that is not serving is a report of "candidate-unavailable" and a nil error.
//
// Once an environment is provisioned, every normal return, error or not, hands its teardown to the runner as the
// [acceptance.Cleanup], which runs after the outcome is recorded or the attempt released. Only a panic tears down
// inline. A report deadline (cause [acceptance.ErrReportDeadline]) reached after the environment is up with at least
// [Deps.MinTestBudget] of test time is the candidate's: the interrupted layer's unreported scenarios are "timeout" and
// later layers are left out, which the runner records as "not-run". Otherwise:
//   - a complete report whose last-returning layer has no error and no timeout, candidate-unavailable or unexpected-error symptom is
//     returned whatever the budget;
//   - an executor's partial reports returned with an error after the report deadline are kept and checked against
//     their layer;
//   - [ErrCandidateDown] after the report deadline is treated like any other late error: its reports are kept and
//     checked, and the layer is interrupted;
//   - any other too-soon deadline, or any other cause, is unavailable.
func (l *Layered) Run(ctx context.Context, in acceptance.DriverInput, rd *holdout.Reader) (acceptance.Report, acceptance.Cleanup, error) {
	layers := map[string][]holdout.Binding{}
	for _, b := range in.Bindings {
		layers[b.Layer] = append(layers[b.Layer], b)
	}
	names := slices.Sorted(maps.Keys(layers))
	for _, name := range names {
		if _, ok := l.d.Executors[name]; !ok {
			l.d.Logger.ErrorContext(ctx, "acceptance_driver_layer_unknown")
			return acceptance.Report{}, nil, fmt.Errorf("a binding names a layer with no executor: %w", acceptance.ErrDriverUnavailable)
		}
	}
	job := in.Job
	// The pinned text is the holdout store's, but the driver does not trust that it is the job's or the tree's: it
	// checks the digest, the SHA and the key, then re-derives the configuration and requires the same bytes (PIP-3,
	// SEC-10). All of it happens before anything is provisioned.
	if acceptance.SwitchConfigDigest(in.SwitchConfig) != job.SwitchConfigDigest {
		return acceptance.Report{}, nil, fmt.Errorf("the pinned switch configuration is not the granted one: %w", acceptance.ErrJobMismatch)
	}
	pinned, err := acceptance.ParseSwitchConfig(in.SwitchConfig)
	if err != nil || pinned.SHA != job.CandidateSHA || pinned.Feature != job.SwitchKey {
		return acceptance.Report{}, nil, fmt.Errorf("the pinned switch configuration is not for this job: %w", acceptance.ErrJobMismatch)
	}
	cfg, err := candidates.SwitchConfigAt(ctx, l.d.Trees, job.Repo, job.CandidateSHA, job.SwitchKey)
	switch {
	case errors.Is(err, candidates.ErrNotServable):
		return acceptance.Report{}, nil, fmt.Errorf("the switch cannot be served on: %w", acceptance.ErrJobMismatch)
	case err != nil:
		l.d.Logger.ErrorContext(ctx, "acceptance_driver_config_failed")
		return acceptance.Report{}, nil, fmt.Errorf("read the switch configuration: %w", acceptance.ErrDriverUnavailable)
	}
	if text, cerr := cfg.Canonical(); cerr != nil || text != in.SwitchConfig {
		return acceptance.Report{}, nil, fmt.Errorf("the tree does not define the pinned switch configuration: %w", acceptance.ErrJobMismatch)
	}

	if ctx.Err() != nil {
		return acceptance.Report{}, nil, fmt.Errorf("the run was cancelled: %w", acceptance.ErrDriverUnavailable)
	}
	env, err := l.d.Environments.Provision(ctx, Spec{
		Repo: job.Repo, RunID: job.RunID, Attempt: job.Attempt, CandidateSHA: job.CandidateSHA,
		ArtifactDigest: job.ArtifactDigest, Switch: cfg,
	})
	if errors.Is(err, ErrCandidateDown) {
		if ctx.Err() != nil {
			// A provision that ran into the deadline or a fence is a platform failure, whatever it returned (PIP-15, P6).
			return acceptance.Report{}, nil, fmt.Errorf("the run was cancelled: %w", acceptance.ErrDriverUnavailable)
		}
		return downReport(in.Bindings), nil, nil
	}
	if err != nil {
		l.d.Logger.ErrorContext(ctx, "acceptance_driver_provision_failed")
		return acceptance.Report{}, nil, fmt.Errorf("provision the environment: %w", acceptance.ErrDriverUnavailable)
	}
	// The environment is torn down even when the run was cancelled, or it would leak. A normal return hands the
	// teardown to the runner; only a panic tears down here.
	handed := false
	defer func() {
		if !handed {
			l.teardown(ctx, env)
		}
	}()
	rep, err := l.runLayers(ctx, in, rd, env, names, layers)
	handed = true
	return rep, func(c context.Context) { l.teardown(c, env) }, err
}

// teardown stops the environment on a context detached from ctx and bounded by [Deps.TeardownTimeout], so a hung
// adapter cannot hold the worker (SEC-6, P6).
func (l *Layered) teardown(ctx context.Context, env Environment) {
	tctx, cancel := context.WithTimeout(context.WithoutCancel(ctx), l.d.TeardownTimeout)
	defer cancel()
	if terr := env.Teardown(tctx); terr != nil {
		l.d.Logger.ErrorContext(ctx, "acceptance_environment_teardown_failed")
	}
}

// runLayers runs the layers in order in env and attributes a report deadline (see [Layered.Run]).
func (l *Layered) runLayers(ctx context.Context, in acceptance.DriverInput, rd *holdout.Reader, env Environment, names []string, layers map[string][]holdout.Binding) (acceptance.Report, error) {
	if ctx.Err() != nil {
		// The deadline or a fence passed while the platform was provisioning.
		return acceptance.Report{}, fmt.Errorf("the run was cancelled: %w", acceptance.ErrDriverUnavailable)
	}
	chargeable := !in.Deadline.IsZero() && in.Deadline.Sub(l.d.Clock()) >= l.d.MinTestBudget
	overran := func() bool { return errors.Is(context.Cause(ctx), acceptance.ErrReportDeadline) }
	var out acceptance.Report
	var interrupted []holdout.Binding
	// tainted is set when the layer that returned after the deadline took effect may have been cut short by it.
	tainted := false
	for _, name := range names {
		if overran() {
			break
		}
		if ctx.Err() != nil {
			return acceptance.Report{}, fmt.Errorf("the run was cancelled: %w", acceptance.ErrDriverUnavailable)
		}
		bs := layers[name]
		reports, rerr := l.d.Executors[name].Run(ctx, ExecInput{Endpoint: env.Endpoint(), Bindings: bs, Reader: rd})
		late := overran()
		if late {
			tainted = deadlineMayHaveCut(reports, rerr)
		}
		switch {
		case rerr != nil && late:
			// The partial reports in hand stay, whatever the error (a "down" after the deadline proves nothing about
			// the candidate); the layer check below still applies to them.
		case errors.Is(rerr, ErrCandidateDown):
			out.Scenarios = append(out.Scenarios, downReport(bs).Scenarios...)
			continue
		case rerr != nil:
			l.d.Logger.ErrorContext(ctx, "acceptance_driver_executor_failed")
			return acceptance.Report{}, fmt.Errorf("an executor failed: %w", acceptance.ErrDriverUnavailable)
		}
		if outsideLayer(reports, bs) {
			return acceptance.Report{}, acceptance.ErrBadReport
		}
		out.Scenarios = append(out.Scenarios, reports...)
		if late {
			interrupted = bs
			break
		}
	}
	if ctx.Err() != nil && !overran() {
		// A fence or a foreign deadline ended the last layer.
		return acceptance.Report{}, fmt.Errorf("the run was cancelled: %w", acceptance.ErrDriverUnavailable)
	}
	if !overran() {
		return out, nil
	}
	if !tainted && allReported(in.Bindings, out) {
		// Every scenario reported, and the last-returning layer had no error and no timeout or candidate-unavailable
		// symptom the deadline could have caused, so the report is genuine whatever the budget.
		return out, nil
	}
	if !chargeable {
		l.d.Logger.ErrorContext(ctx, "acceptance_driver_deadline_too_soon")
		return acceptance.Report{}, fmt.Errorf("the report deadline came too soon to charge the candidate: %w", acceptance.ErrDriverUnavailable)
	}
	l.d.Logger.ErrorContext(ctx, "acceptance_driver_deadline_overrun", "run_id", in.Job.RunID, "attempt", in.Job.Attempt)
	for _, b := range interrupted {
		if !slices.ContainsFunc(out.Scenarios, func(sr acceptance.ScenarioReport) bool { return sr.ScenarioID == b.ScenarioID }) {
			out.Scenarios = append(out.Scenarios, acceptance.ScenarioReport{ScenarioID: b.ScenarioID, Symptom: holdout.SymptomTimeout})
		}
	}
	return out, nil
}

// deadlineMayHaveCut says whether a layer that returned after the report deadline took effect may have been cut short:
// it returned an error, or a symptom the deadline itself produces.
func deadlineMayHaveCut(reports []acceptance.ScenarioReport, rerr error) bool {
	return rerr != nil || slices.ContainsFunc(reports, func(sr acceptance.ScenarioReport) bool {
		return sr.Symptom == holdout.SymptomTimeout || sr.Symptom == holdout.SymptomUnavailable || sr.Symptom == holdout.SymptomError
	})
}

// outsideLayer says whether any report names a scenario that is not bound in the layer bs.
func outsideLayer(reports []acceptance.ScenarioReport, bs []holdout.Binding) bool {
	return slices.ContainsFunc(reports, func(sr acceptance.ScenarioReport) bool {
		return !slices.ContainsFunc(bs, func(b holdout.Binding) bool { return b.ScenarioID == sr.ScenarioID })
	})
}

// allReported says whether rep holds a report for every binding.
func allReported(bs []holdout.Binding, rep acceptance.Report) bool {
	return !slices.ContainsFunc(bs, func(b holdout.Binding) bool {
		return !slices.ContainsFunc(rep.Scenarios, func(sr acceptance.ScenarioReport) bool { return sr.ScenarioID == b.ScenarioID })
	})
}

// downReport fails every scenario with "candidate-unavailable".
func downReport(bs []holdout.Binding) acceptance.Report {
	var rep acceptance.Report
	for _, b := range bs {
		rep.Scenarios = append(rep.Scenarios, acceptance.ScenarioReport{ScenarioID: b.ScenarioID, Symptom: holdout.SymptomUnavailable})
	}
	return rep
}
