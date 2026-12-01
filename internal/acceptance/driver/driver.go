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
	Switch         candidates.SwitchConfig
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
	// the owner once a dead run has waited AdmissionWait for admission (WI-24ce).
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
// by the report deadline.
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
	// TeardownTimeout bounds an environment's teardown, which runs even when the run was cancelled. Default 3m.
	TeardownTimeout time.Duration
}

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
// configuration is not the one granted, is [acceptance.ErrJobMismatch], and a report outside its layer is
// [acceptance.ErrBadReport]. A candidate that is not serving is a report of "candidate-unavailable" and a nil error.
func (l *Layered) Run(ctx context.Context, in acceptance.DriverInput, rd *holdout.Reader) (acceptance.Report, error) {
	layers := map[string][]holdout.Binding{}
	for _, b := range in.Bindings {
		layers[b.Layer] = append(layers[b.Layer], b)
	}
	names := slices.Sorted(maps.Keys(layers))
	for _, name := range names {
		if _, ok := l.d.Executors[name]; !ok {
			l.d.Logger.ErrorContext(ctx, "acceptance_driver_layer_unknown")
			return acceptance.Report{}, fmt.Errorf("a binding names a layer with no executor: %w", acceptance.ErrDriverUnavailable)
		}
	}
	job := in.Job
	cfg, err := candidates.SwitchConfigAt(ctx, l.d.Trees, job.Repo, job.CandidateSHA, job.SwitchKey)
	switch {
	case errors.Is(err, candidates.ErrNotServable):
		return acceptance.Report{}, fmt.Errorf("the switch cannot be served on: %w", acceptance.ErrJobMismatch)
	case err != nil:
		l.d.Logger.ErrorContext(ctx, "acceptance_driver_config_failed")
		return acceptance.Report{}, fmt.Errorf("read the switch configuration: %w", acceptance.ErrDriverUnavailable)
	}
	digest, err := cfg.Digest()
	switch {
	case err != nil:
		l.d.Logger.ErrorContext(ctx, "acceptance_driver_config_failed")
		return acceptance.Report{}, fmt.Errorf("digest the switch configuration: %w", acceptance.ErrDriverUnavailable)
	case digest != job.SwitchConfigDigest:
		return acceptance.Report{}, fmt.Errorf("the switch configuration is not the granted one: %w", acceptance.ErrJobMismatch)
	}

	if ctx.Err() != nil {
		return acceptance.Report{}, fmt.Errorf("the run was cancelled: %w", acceptance.ErrDriverUnavailable)
	}
	env, err := l.d.Environments.Provision(ctx, Spec{
		Repo: job.Repo, RunID: job.RunID, Attempt: job.Attempt, CandidateSHA: job.CandidateSHA,
		ArtifactDigest: job.ArtifactDigest, Switch: cfg,
	})
	if errors.Is(err, ErrCandidateDown) {
		return downReport(in.Bindings), nil
	}
	if err != nil {
		l.d.Logger.ErrorContext(ctx, "acceptance_driver_provision_failed")
		return acceptance.Report{}, fmt.Errorf("provision the environment: %w", acceptance.ErrDriverUnavailable)
	}
	defer func() {
		// The environment is torn down even when the run was cancelled, or it would leak.
		// It is bounded too, so a hung adapter cannot hold the worker (SEC-6, P6).
		tctx, cancel := context.WithTimeout(context.WithoutCancel(ctx), l.d.TeardownTimeout)
		defer cancel()
		if terr := env.Teardown(tctx); terr != nil {
			l.d.Logger.ErrorContext(ctx, "acceptance_environment_teardown_failed")
		}
	}()

	var out acceptance.Report
	for _, name := range names {
		if ctx.Err() != nil {
			return acceptance.Report{}, fmt.Errorf("the run was cancelled: %w", acceptance.ErrDriverUnavailable)
		}
		bs := layers[name]
		reports, rerr := l.d.Executors[name].Run(ctx, ExecInput{Endpoint: env.Endpoint(), Bindings: bs, Reader: rd})
		switch {
		case errors.Is(rerr, ErrCandidateDown):
			out.Scenarios = append(out.Scenarios, downReport(bs).Scenarios...)
			continue
		case rerr != nil:
			l.d.Logger.ErrorContext(ctx, "acceptance_driver_executor_failed")
			return acceptance.Report{}, fmt.Errorf("an executor failed: %w", acceptance.ErrDriverUnavailable)
		}
		for _, sr := range reports {
			if !slices.ContainsFunc(bs, func(b holdout.Binding) bool { return b.ScenarioID == sr.ScenarioID }) {
				return acceptance.Report{}, acceptance.ErrBadReport
			}
		}
		out.Scenarios = append(out.Scenarios, reports...)
	}
	return out, nil
}

// downReport fails every scenario with "candidate-unavailable".
func downReport(bs []holdout.Binding) acceptance.Report {
	var rep acceptance.Report
	for _, b := range bs {
		rep.Scenarios = append(rep.Scenarios, acceptance.ScenarioReport{ScenarioID: b.ScenarioID, Symptom: holdout.SymptomUnavailable})
	}
	return rep
}
