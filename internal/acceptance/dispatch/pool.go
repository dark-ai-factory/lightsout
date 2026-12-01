// Copyright 2026 The Lightsout Authors
// SPDX-License-Identifier: Apache-2.0

// Package dispatch is the production [acceptance.Dispatcher] and [acceptance.Admission]: a bounded pool of workers
// that run [acceptance.Runner] jobs (PIP-3, SEC-6).
//
// The pool admits a run only while a worker is free, and an admission reserves that worker until the caller releases
// it, so concurrent admissions cannot oversubscribe the pool and a grant never waits for a runner and expires
// unopened. Dispatch consumes no reservation: a dispatched job counts through the queue or in flight, and the
// reservation of the pass that dispatched it is released when that pass ends. The reservation TTL only covers a pass
// that crashed. The pool is
// idempotent by (RunID, Attempt), defers while the installation is halted, and is a [halt.Fencer]: a fence cancels the
// jobs in flight and drops the queue. It never retries a job: the runner releases an attempt it opened and recorded
// nothing for, an unopened one is sent again by the scheduler on its next pass (the queue does not survive a fence, the
// end of Run or a restart), and the scheduler decides what happens next (PIP-15, P6). It logs static messages and public identifiers only; a runner's error text may
// hold private content (SEC-11).
package dispatch

import (
	"context"
	"errors"
	"fmt"
	"log/slog"
	"sync"
	"time"

	"golang.org/x/sync/errgroup"

	"github.com/elliott-davis/lightsout/internal/acceptance"
	"github.com/elliott-davis/lightsout/internal/halt"
	"github.com/elliott-davis/lightsout/internal/holdout"
	"github.com/elliott-davis/lightsout/internal/loop"
)

// Errors.
var (
	// ErrBusy is wrapped by the error [Pool.Admit] returns when a run cannot start now.
	ErrBusy = errors.New("dispatch: no runner is free")
	// ErrClosed says the pool is not running. [Pool.Dispatch] defers on it.
	ErrClosed = errors.New("dispatch: the pool is not running")
	// ErrQueueFull says the queue is full. [Pool.Dispatch] defers on it.
	ErrQueueFull = errors.New("dispatch: the queue is full")
)

// Runner runs one job. *acceptance.Runner is one.
type Runner interface {
	Run(ctx context.Context, job acceptance.Job) error
}

// Halt reads the halt state. *halt.Gate is one.
type Halt interface {
	HaltedNow(ctx context.Context) (bool, error)
}

// Deps are the pool's collaborators. All are required.
type Deps struct {
	Runner Runner
	Halt   Halt
	Logger *slog.Logger
	// Clock times reservations. Default time.Now.
	Clock func() time.Time
}

// Config configures a [Pool].
type Config struct {
	// Workers is how many jobs run at once. Default 2.
	Workers int
	// Queue is how many jobs wait for a worker. Default 64.
	Queue int
	// RetryAfter is how long a deferred dispatch waits. Default 30s.
	RetryAfter time.Duration
	// ReserveTTL is how long an admission holds its slot if its caller never releases it. It is a crash backstop only:
	// a pass releases its reservation when it ends, and the TTL must outlast a grant pass. Default 2m.
	ReserveTTL time.Duration
}

// Defaults.
const (
	DefaultWorkers    = 2
	DefaultQueue      = 64
	DefaultRetryAfter = 30 * time.Second
	DefaultReserveTTL = 2 * time.Minute
)

var (
	_ acceptance.Dispatcher   = (*Pool)(nil)
	_ acceptance.Admission    = (*Pool)(nil)
	_ halt.Fencer             = (*Pool)(nil)
	_ acceptance.RunnerHealth = (*Pool)(nil)
)

type jobKey struct {
	run     string
	attempt int
}

// Pool is a bounded pool of runner workers. It is safe for concurrent use.
type Pool struct {
	d   Deps
	cfg Config

	mu       sync.Mutex
	started  bool
	running  bool
	queue    []acceptance.Job
	reserved map[uint64]time.Time // expiry of each live admission, by token
	nextTok  uint64
	queued   map[jobKey]bool
	inflight map[jobKey]context.CancelFunc
	notify   chan struct{}
	ready    chan struct{}
	// lastStart is the latest start time (on the pool's clock) of a job whose runner returned nil: it recorded an
	// outcome (see [Pool.RecordedSince]).
	lastStart time.Time
}

// New returns a pool. It does nothing until [Pool.Run].
func New(d Deps, cfg Config) (*Pool, error) {
	switch {
	case d.Runner == nil:
		return nil, errors.New("dispatch: nil runner")
	case d.Halt == nil:
		return nil, errors.New("dispatch: nil halt")
	case d.Logger == nil:
		return nil, errors.New("dispatch: nil logger")
	case cfg.Workers < 0 || cfg.Queue < 0 || cfg.RetryAfter < 0 || cfg.ReserveTTL < 0:
		return nil, errors.New("dispatch: negative configuration")
	}
	if cfg.Workers == 0 {
		cfg.Workers = DefaultWorkers
	}
	if cfg.Queue == 0 {
		cfg.Queue = DefaultQueue
	}
	if cfg.RetryAfter == 0 {
		cfg.RetryAfter = DefaultRetryAfter
	}
	if cfg.ReserveTTL == 0 {
		cfg.ReserveTTL = DefaultReserveTTL
	}
	if d.Clock == nil {
		d.Clock = time.Now
	}
	return &Pool{
		d: d, cfg: cfg, reserved: map[uint64]time.Time{}, queued: map[jobKey]bool{}, inflight: map[jobKey]context.CancelFunc{}, notify: make(chan struct{}, 1), ready: make(chan struct{}),
	}, nil
}

// Run starts the workers and returns after ctx is done and every worker has exited. A second call is an error.
func (p *Pool) Run(ctx context.Context) error {
	p.mu.Lock()
	if p.started {
		p.mu.Unlock()
		return errors.New("dispatch: Run was already called")
	}
	p.started, p.running = true, true
	close(p.ready)
	p.mu.Unlock()

	var g errgroup.Group
	for range p.cfg.Workers {
		g.Go(func() error {
			p.work(ctx)
			return nil
		})
	}
	err := g.Wait()

	p.mu.Lock()
	p.running = false
	p.queue, p.queued = nil, map[jobKey]bool{}
	p.mu.Unlock()
	return err
}

// Ready returns a channel that is closed once [Pool.Run] accepts jobs.
func (p *Pool) Ready() <-chan struct{} { return p.ready }

// Admit implements [acceptance.Admission]: nil means a job dispatched now would start promptly, and the slot is
// reserved until the returned release is called or [Config.ReserveTTL] passes (P6). release is idempotent and safe
// after a fence or the TTL.
func (p *Pool) Admit(ctx context.Context) (func(), error) {
	if err := p.haltErr(ctx); err != nil {
		return nil, errors.Join(ErrBusy, err)
	}
	p.mu.Lock()
	defer p.mu.Unlock()
	if !p.running {
		return nil, fmt.Errorf("%w: %w", ErrBusy, ErrClosed)
	}
	now := p.d.Clock()
	p.expire(now)
	if len(p.queue)+len(p.inflight)+len(p.reserved) >= p.cfg.Workers {
		return nil, fmt.Errorf("%w: every worker is taken", ErrBusy)
	}
	p.nextTok++
	tok := p.nextTok
	p.reserved[tok] = now.Add(p.cfg.ReserveTTL)
	return func() {
		p.mu.Lock()
		delete(p.reserved, tok)
		p.mu.Unlock()
	}, nil
}

// expire drops reservations past their TTL. The caller holds the lock.
func (p *Pool) expire(now time.Time) {
	for tok, exp := range p.reserved {
		if !exp.After(now) {
			delete(p.reserved, tok)
		}
	}
}

// Dispatch implements [acceptance.Dispatcher]. It queues the job and returns at once. A job already queued or in flight
// is not queued again. While the installation is halted, the pool is not running or the queue is full, it returns a
// deferral that counts no attempt.
func (p *Pool) Dispatch(ctx context.Context, job acceptance.Job) error {
	if err := p.haltErr(ctx); err != nil {
		return &loop.RetryError{Deferred: true, Err: err}
	}
	key := jobKey{job.RunID, job.Attempt}
	p.mu.Lock()
	defer p.mu.Unlock()
	switch {
	case !p.running:
		return &loop.RetryError{After: p.cfg.RetryAfter, Deferred: true, Err: ErrClosed}
	case p.queued[key]:
		return nil
	case p.inflight[key] != nil:
		return nil
	case len(p.queue) >= p.cfg.Queue:
		return &loop.RetryError{After: p.cfg.RetryAfter, Deferred: true, Err: ErrQueueFull}
	}
	// A reservation is the admitting pass's until it releases it, so Dispatch consumes none: the job counts through the
	// queue from here on. A job with no reservation (an adopted attempt whose grant already exists) is queued all the
	// same.
	p.queue = append(p.queue, job)
	p.queued[key] = true
	p.signal()
	return nil
}

// RecordedSince implements [acceptance.RunnerHealth]: it reports whether a job that started after since ran to a
// recorded outcome (its runner returned nil). A job that started before since is not evidence, even if it finished
// later: the runner may have been healthy only for a job already in flight when the outage began. A job that failed,
// was released unavailable or recorded nothing is not evidence either. The pool's clock must be the clock the holdout
// store stamps since from (P6).
func (p *Pool) RecordedSince(_ context.Context, since time.Time) (bool, error) {
	p.mu.Lock()
	defer p.mu.Unlock()
	return !p.lastStart.IsZero() && p.lastStart.After(since), nil
}

// Fence implements [halt.Fencer]: it cancels every job in flight and drops the queue. It is idempotent and calls
// nothing outside the pool. A cancelled job records nothing (the runner checks its context after the driver) and
// releases its attempt as fenced; a job that was only queued is dropped, and the scheduler sends its unopened attempt
// again on a later pass.
func (p *Pool) Fence(ctx context.Context) error {
	p.mu.Lock()
	n := len(p.queue) + len(p.inflight)
	p.queue, p.queued, p.reserved = nil, map[jobKey]bool{}, map[uint64]time.Time{}
	for _, cancel := range p.inflight {
		cancel()
	}
	p.mu.Unlock()
	if n > 0 {
		p.d.Logger.WarnContext(ctx, "acceptance_dispatch_fenced", "jobs", n)
	}
	return nil
}

// haltErr is nil while the installation runs, and otherwise an error wrapping [loop.ErrHalted].
func (p *Pool) haltErr(ctx context.Context) error {
	halted, err := p.d.Halt.HaltedNow(ctx)
	switch {
	case err != nil:
		return errors.Join(loop.ErrHalted, fmt.Errorf("read halt state: %w", err))
	case halted:
		return loop.ErrHalted
	}
	return nil
}

// signal wakes a worker. The caller holds the lock.
func (p *Pool) signal() {
	select {
	case p.notify <- struct{}{}:
	default:
	}
}

func (p *Pool) work(ctx context.Context) {
	for {
		job, jctx, done, ok := p.next(ctx)
		if !ok {
			return
		}
		p.runJob(jctx, job)
		done()
	}
}

// next takes the next queued job, registers it as in flight and returns the context it runs in. done unregisters it.
func (p *Pool) next(ctx context.Context) (acceptance.Job, context.Context, func(), bool) {
	for {
		p.mu.Lock()
		if len(p.queue) > 0 {
			job := p.queue[0]
			p.queue = p.queue[1:]
			key := jobKey{job.RunID, job.Attempt}
			delete(p.queued, key)
			jctx, cancel := context.WithCancel(ctx)
			p.inflight[key] = cancel
			if len(p.queue) > 0 {
				p.signal()
			}
			p.mu.Unlock()
			return job, jctx, func() {
				p.mu.Lock()
				delete(p.inflight, key)
				p.mu.Unlock()
				cancel()
			}, true
		}
		p.mu.Unlock()
		select {
		case <-ctx.Done():
			return acceptance.Job{}, nil, nil, false
		case <-p.notify:
		}
	}
}

func (p *Pool) runJob(ctx context.Context, job acceptance.Job) {
	attrs := []any{"run_id", job.RunID, "attempt", job.Attempt}
	if err := p.haltErr(ctx); err != nil {
		p.d.Logger.WarnContext(ctx, "acceptance_job_dropped", attrs...)
		return
	}
	started := p.d.Clock()
	err := p.d.Runner.Run(ctx, job)
	if err == nil {
		p.mu.Lock()
		if started.After(p.lastStart) {
			p.lastStart = started
		}
		p.mu.Unlock()
		return
	}
	// Never the error text, and never a retry: the runner released the attempt if it recorded nothing (SEC-11, P6).
	p.d.Logger.ErrorContext(ctx, "acceptance_run_failed", append(attrs, "class", classOf(err))...)
}

// classOf names a runner error by a fixed class. An outcome-uncertain error is checked before a denial: the scheduler
// reads the committed outcome from the holdout store (WI-24df).
func classOf(err error) string {
	switch {
	case errors.Is(err, acceptance.ErrOutcomeUncertain):
		return "outcome-uncertain"
	case errors.Is(err, acceptance.ErrHalted):
		return "halted"
	case errors.Is(err, holdout.ErrDenied):
		return "denied"
	case errors.Is(err, acceptance.ErrBadReport):
		return "bad-report"
	case errors.Is(err, acceptance.ErrDriverUnavailable):
		return "driver-unavailable"
	case errors.Is(err, acceptance.ErrJobMismatch):
		return "job-mismatch"
	case errors.Is(err, acceptance.ErrDriver):
		return "driver"
	}
	return "other"
}
