// Copyright 2026 The Lightsout Authors
// SPDX-License-Identifier: Apache-2.0

package acceptance

import (
	"context"
	"errors"
	"fmt"
	"log/slog"
	"time"

	"github.com/elliott-davis/lightsout/internal/loop"
	"github.com/elliott-davis/lightsout/internal/store"
	"github.com/elliott-davis/lightsout/internal/verify"
)

// Defaults.
const (
	DefaultMaxAttempts = 3
	DefaultPollEvery   = time.Minute
	DefaultHaltRecheck = 30 * time.Second
	// DefaultMaxFencedAttempts is how many halt-, fence- or shutdown-ended attempts of one run are not charged.
	DefaultMaxFencedAttempts = 10
	// DefaultRetryBackoff is the wait before the next attempt after the first charged early release.
	DefaultRetryBackoff = time.Minute
	// DefaultAdmissionWait is how long a dead run's next attempt, or a run waiting to start through grant, may be refused
	// admission before the owner is paged.
	DefaultAdmissionWait = 2 * time.Hour
	// DefaultCandidateWait is how long a feature may wait for a candidate before the owner is paged, the same as
	// union's artifact timeout.
	DefaultCandidateWait = 6 * time.Hour
	// DefaultRunnerRecheck is how often a runner-unavailable block with automatic lifts left looks for evidence.
	DefaultRunnerRecheck = 5 * time.Minute
	// DefaultMaxRunnerLifts is how many times a runner-unavailable block lifts by itself per incident.
	DefaultMaxRunnerLifts = 2
	// DefaultMaxRefunds is how many INT-9 suite corrections per approved intent revision get the repair round back.
	DefaultMaxRefunds = 3
)

// Config configures a [Service].
type Config struct {
	// Forge is the forge name, such as "github".
	Forge string
	// FactoryActorID is the forge ID of the factory's own account, whose comments are the receipts.
	FactoryActorID string
	// BuildVersion is the factory's build version, for the audit log (a factory actor needs one).
	BuildVersion string
	// Repairs is how many repairs a feature gets before it is blocked: install timers.acceptanceRepairs (PIP-15). It
	// must be at least 1.
	Repairs int
	// MaxAttempts is how many charged attempts one run gets when its runner dies. Default 3.
	MaxAttempts int
	// PollEvery is how often the poll task looks at the open set, and how long a waiting feature waits. Default 1m.
	PollEvery time.Duration
	// HaltRecheck is how long a re-read deferred by a halt waits. Default 30s.
	HaltRecheck time.Duration
	// MaxFencedAttempts is how many attempts of one run may end in a halt, a fence or a shutdown without counting
	// toward MaxAttempts; past it they count. Zero means the default 10; the allowance cannot be switched off.
	MaxFencedAttempts int
	// RetryBackoff is the wait before the next attempt after a charged early release, doubled for each charged
	// attempt, at most an hour. Default 1m.
	RetryBackoff time.Duration
	// AdmissionWait bounds two things before the owner is paged: a dead run's next attempt, counted from when it was
	// due (as before), and a run that waits to start through grant, counted from the first observed non-halt refusal.
	// That clock survives other waits, restarts on a halt only while unpaged, restarts when a paged episode has had no
	// refusal for more than AdmissionWait, and ends when admission succeeds, a run starts or the issue closes. The page
	// means admission has been refused for AdmissionWait, because the pool is wedged or starved under sustained load
	// (admission is not FIFO). The run keeps waiting and is not blocked. It must exceed MaxRunDuration +
	// TeardownTimeout + RecordMargin, with headroom for queue depth (WI-24b sets it). New also refuses a value not
	// above twice PollEvery, as minimum headroom and not a guarantee: the acceptance-poll task sleeps PollEvery after
	// each run and only enqueues a reread, so on a continuous wedge two refusals can come up to about 2*PollEvery plus
	// the poll's runtime and the reread latency apart. Size it well above that (the defaults are 1m/2h). A gap longer
	// than AdmissionWait restarts a paged episode, which then pages once more. Zero means the default 2h.
	AdmissionWait time.Duration
	// CandidateWait is how long a feature may wait for a candidate before the owner is paged. It is counted from the
	// first unavailable answer after the last candidate was found; the page does not block, and the run starts when a
	// candidate qualifies. Zero means the default 6h.
	CandidateWait time.Duration
	// RunnerRecheck is how often a runner-unavailable block with automatic lifts left looks for evidence that a runner
	// records a result again. Default 5m.
	RunnerRecheck time.Duration
	// MaxRunnerLifts is how many times a runner-unavailable block lifts by itself before only an operator (or a
	// transfer) gets the feature out. The count resets on an operator clear, a finalized run of the feature or a
	// transfer. Zero means the default 2; a negative value is an error.
	MaxRunnerLifts int
	// MaxRefunds is how many INT-9 suite corrections per approved intent revision get the repair round of the run they
	// correct back. Past it a correction still reruns, but the round counts toward Repairs, so a fail, correct, fail
	// loop reaches the cap and pages the owner (PIP-15, P6). Zero means the default 3. At most 32.
	MaxRefunds int
}

// Deps are the scheduler's collaborators. All are required.
type Deps struct {
	Store       store.Store
	Forge       Forge
	Plans       Plans
	Intents     Intents
	Merges      Merges
	Holdouts    Holdouts
	Credentials Credentials
	Candidates  Candidates
	Dispatcher  Dispatcher
	Admission   Admission
	Repairs     Repairs
	Pager       Pager
	Halt        HaltState
	// RunnerHealth says whether a runner recorded a result since a time. A *dispatch.Pool is one.
	RunnerHealth RunnerHealth
	Repos        RepoSource
	// PassObservers are told, in the pass transaction, of each feature that passed for good. They are optional.
	PassObservers []PassObserver
	Clock         func() time.Time
	Logger        *slog.Logger
}

// Service is the acceptance scheduler. It is safe for concurrent use.
type Service struct {
	d   Deps
	cfg Config
}

var (
	_ verify.MergeObserver    = (*Service)(nil)
	_ loop.AcceptanceRereader = (*Service)(nil)
)

// New returns the scheduler.
func New(d Deps, cfg Config) (*Service, error) {
	switch {
	case d.Store == nil:
		return nil, errors.New("acceptance: nil store")
	case d.Forge == nil:
		return nil, errors.New("acceptance: nil forge")
	case d.Plans == nil:
		return nil, errors.New("acceptance: nil plans")
	case d.Intents == nil:
		return nil, errors.New("acceptance: nil intents")
	case d.Merges == nil:
		return nil, errors.New("acceptance: nil merges")
	case d.Holdouts == nil:
		return nil, errors.New("acceptance: nil holdouts")
	case d.Credentials == nil:
		return nil, errors.New("acceptance: nil credentials")
	case d.Candidates == nil:
		return nil, errors.New("acceptance: nil candidates")
	case d.Dispatcher == nil:
		return nil, errors.New("acceptance: nil dispatcher")
	case d.Admission == nil:
		return nil, errors.New("acceptance: nil admission")
	case d.Repairs == nil:
		return nil, errors.New("acceptance: nil repairs")
	case d.Pager == nil:
		return nil, errors.New("acceptance: nil pager")
	case d.Halt == nil:
		return nil, errors.New("acceptance: nil halt")
	case d.RunnerHealth == nil:
		return nil, errors.New("acceptance: nil runner health")
	case d.Repos == nil:
		return nil, errors.New("acceptance: nil repo source")
	case d.Clock == nil:
		return nil, errors.New("acceptance: nil clock")
	case d.Logger == nil:
		return nil, errors.New("acceptance: nil logger")
	case cfg.Forge == "" || cfg.FactoryActorID == "" || cfg.BuildVersion == "":
		return nil, errors.New("acceptance: a forge, a factory actor ID and a build version are required")
	case cfg.Repairs < 1:
		return nil, errors.New("acceptance: repairs must be at least 1")
	case cfg.MaxAttempts < 0 || cfg.PollEvery < 0 || cfg.HaltRecheck < 0 || cfg.MaxFencedAttempts < 0 || cfg.RetryBackoff < 0 || cfg.AdmissionWait < 0 || cfg.CandidateWait < 0 || cfg.RunnerRecheck < 0 || cfg.MaxRunnerLifts < 0 || cfg.MaxRefunds < 0:
		return nil, errors.New("acceptance: negative configuration")
	case cfg.MaxRefunds > maxRefunds:
		return nil, fmt.Errorf("acceptance: max refunds %d is over %d", cfg.MaxRefunds, maxRefunds)
	}
	if cfg.MaxAttempts == 0 {
		cfg.MaxAttempts = DefaultMaxAttempts
	}
	if cfg.PollEvery == 0 {
		cfg.PollEvery = DefaultPollEvery
	}
	if cfg.HaltRecheck == 0 {
		cfg.HaltRecheck = DefaultHaltRecheck
	}
	if cfg.MaxFencedAttempts == 0 {
		cfg.MaxFencedAttempts = DefaultMaxFencedAttempts
	}
	if cfg.RetryBackoff == 0 {
		cfg.RetryBackoff = DefaultRetryBackoff
	}
	if cfg.AdmissionWait == 0 {
		cfg.AdmissionWait = DefaultAdmissionWait
	}
	if cfg.CandidateWait == 0 {
		cfg.CandidateWait = DefaultCandidateWait
	}
	if cfg.RunnerRecheck == 0 {
		cfg.RunnerRecheck = DefaultRunnerRecheck
	}
	if cfg.MaxRefunds == 0 {
		cfg.MaxRefunds = DefaultMaxRefunds
	}
	if cfg.MaxRunnerLifts == 0 {
		cfg.MaxRunnerLifts = DefaultMaxRunnerLifts
	}
	if cfg.AdmissionWait-cfg.PollEvery <= cfg.PollEvery {
		return nil, fmt.Errorf("acceptance: AdmissionWait (%v) must exceed twice PollEvery (%v)", cfg.AdmissionWait, cfg.PollEvery)
	}
	return &Service{d: d, cfg: cfg}, nil
}

// guard is the halt rule (SEC-6): called before every external write. While the installation is halted, or the state
// cannot be read, it returns a deferral that does not count as an attempt, and the caller makes no further effect.
// Otherwise it returns the halt revision it read, which changes on every halt or resume transition.
func (s *Service) guard(ctx context.Context) (revision string, err error) {
	halted, rev, err := s.d.Halt.StateNow(ctx)
	if err != nil {
		return "", &loop.RetryError{After: s.cfg.HaltRecheck, Deferred: true, Err: errors.Join(loop.ErrHalted, fmt.Errorf("read halt state: %w", err))}
	}
	if halted {
		return "", &loop.RetryError{After: s.cfg.HaltRecheck, Deferred: true, Err: loop.ErrHalted}
	}
	return rev, nil
}
