// Copyright 2026 The Lightsout Authors
// SPDX-License-Identifier: Apache-2.0

// Package loop is the event loop (NFR-5): it leases work items, runs their handlers and writes each outcome in one
// fenced transaction.
//
// The loop owns the transaction. A [Handler] re-reads forge state outside it and returns an [Outcome]; the loop runs
// the outcome's apply function and the item's completion in a single [store.Store.Tx], so the state change, the
// grant's consumed decision and its audit entry commit together with the completion, and the whole transaction is
// fenced by the lease generation. An expired holder's completion fails with [store.ErrLeaseLost] and rolls
// everything back, so a takeover produces exactly one effect.
//
// What happens after a failure comes from typed errors only (see [Loop] and the disposition rules): never from
// error text. Each disposition is written in its own fenced transaction.
package loop

import (
	"context"
	"errors"
	"fmt"
	"log/slog"
	"maps"
	"slices"
	"time"

	"golang.org/x/sync/errgroup"

	"github.com/elliott-davis/lightsout/internal/store"
)

// Config is the loop's tuning. Zero values mean the defaults noted.
type Config struct {
	// Owner names this loop's leases. Required.
	Owner string
	// Workers is how many items run at once. Default 4.
	Workers int
	// LeaseBatch caps how many items one lease call takes. It is also capped by the number of idle workers, so the
	// loop leases only what can start now. Default Workers.
	LeaseBatch int
	// LeaseTTL is how long a lease lasts. Default 1 minute.
	LeaseTTL time.Duration
	// Reserve is how long before a lease expires the handler's context ends, leaving time to reschedule or
	// dead-letter. Default LeaseTTL/5. It must be less than LeaseTTL.
	Reserve time.Duration
	// PollInterval is how long the loop waits when no work is ready. Default 1 second.
	PollInterval time.Duration
	// BackoffBase and BackoffMax bound the exponential retry delay, before jitter. Defaults 1 s and 5 minutes.
	BackoffBase, BackoffMax time.Duration
	// MaxRetryAfter caps a forge's requested retry delay. Default 1 hour.
	MaxRetryAfter time.Duration
	// MaxAttempts is how many times an item may run before a retry becomes a dead letter. Default 10.
	MaxAttempts int
}

func (c Config) withDefaults() (Config, error) {
	if c.Owner == "" {
		return c, errors.New("loop: no lease owner")
	}
	if c.Workers < 0 || c.LeaseBatch < 0 || c.LeaseTTL < 0 || c.Reserve < 0 || c.PollInterval < 0 || c.BackoffBase < 0 ||
		c.BackoffMax < 0 || c.MaxRetryAfter < 0 || c.MaxAttempts < 0 {
		return c, errors.New("loop: negative configuration value")
	}
	def := func(v *time.Duration, d time.Duration) {
		if *v == 0 {
			*v = d
		}
	}
	if c.Workers == 0 {
		c.Workers = 4
	}
	if c.LeaseBatch == 0 {
		c.LeaseBatch = c.Workers
	}
	c.LeaseBatch = min(c.LeaseBatch, c.Workers)
	def(&c.LeaseTTL, time.Minute)
	def(&c.Reserve, c.LeaseTTL/5)
	def(&c.PollInterval, time.Second)
	def(&c.BackoffBase, time.Second)
	def(&c.BackoffMax, 5*time.Minute)
	def(&c.MaxRetryAfter, time.Hour)
	if c.MaxAttempts == 0 {
		c.MaxAttempts = 10
	}
	if c.Reserve >= c.LeaseTTL {
		return c, errors.New("loop: reserve must be shorter than the lease TTL")
	}
	if c.BackoffMax < c.BackoffBase {
		return c, errors.New("loop: backoff max below base")
	}
	return c, nil
}

// Deps are the loop's explicit dependencies. All are required.
type Deps struct {
	Store store.Store
	// Now is the clock. It must agree with the store's own clock, which fences leases.
	Now func() time.Time
	// Sleep waits d or until ctx is done, returning ctx's error then. It is injected so tests never sleep.
	Sleep func(ctx context.Context, d time.Duration) error
	// Jitter returns a number in [0, 1). It is injected so tests are deterministic.
	Jitter func() float64
	Logger *slog.Logger
	// Handlers maps a work kind to its handler.
	Handlers map[string]Handler
	// Tasks run periodically for the life of Run (the repair scan is one).
	Tasks []Task
}

// Task is a periodic job. Run's errors are logged and the task runs again after Every.
type Task struct {
	Name  string
	Every time.Duration
	Run   func(ctx context.Context) error
}

// Loop runs work items.
type Loop struct {
	d   Deps // a private copy: nothing the caller changes after New reaches the loop
	cfg Config
}

// New returns a loop.
func New(d Deps, cfg Config) (*Loop, error) {
	switch {
	case d.Store == nil:
		return nil, errors.New("loop: nil store")
	case d.Now == nil:
		return nil, errors.New("loop: nil clock")
	case d.Sleep == nil:
		return nil, errors.New("loop: nil sleep")
	case d.Jitter == nil:
		return nil, errors.New("loop: nil jitter source")
	case d.Logger == nil:
		return nil, errors.New("loop: nil logger")
	}
	c, err := cfg.withDefaults()
	if err != nil {
		return nil, err
	}
	for kind, h := range d.Handlers {
		if h.Handle == nil {
			return nil, fmt.Errorf("loop: handler for %q has no Handle", kind)
		}
	}
	for _, t := range d.Tasks {
		if t.Name == "" || t.Run == nil || t.Every <= 0 {
			return nil, errors.New("loop: a task needs a name, a function and a positive interval")
		}
	}
	d.Handlers = maps.Clone(d.Handlers)
	d.Tasks = slices.Clone(d.Tasks)
	return &Loop{d: d, cfg: c}, nil
}

// Run leases and runs work until ctx is done. It owns every goroutine it starts and returns only after they have
// finished: on cancellation it stops leasing and drains, so each in-flight item is still written (or its lease
// left to expire) within its own lease deadline. It returns nil on a clean stop.
func (l *Loop) Run(ctx context.Context) error {
	g, gctx := errgroup.WithContext(ctx)
	slots := make(chan struct{}, l.cfg.Workers) // one token per busy or about-to-be-busy worker
	g.Go(func() error {
		l.dispatch(gctx, g, slots)
		return nil
	})
	for _, t := range l.d.Tasks {
		g.Go(func() error {
			l.runTask(gctx, t)
			return nil
		})
	}
	return g.Wait()
}

func (l *Loop) runTask(ctx context.Context, t Task) {
	for ctx.Err() == nil {
		if err := t.Run(ctx); err != nil && ctx.Err() == nil {
			l.d.Logger.ErrorContext(ctx, "task_failed", "task", t.Name, "error_type", errType(err))
		}
		if l.d.Sleep(ctx, t.Every) != nil {
			return
		}
	}
}

// dispatch leases whatever can start now (at most the idle workers) and starts one goroutine per lease in g.
func (l *Loop) dispatch(ctx context.Context, g *errgroup.Group, slots chan struct{}) {
	for ctx.Err() == nil {
		select {
		case slots <- struct{}{}:
		case <-ctx.Done():
			return
		}
		n := 1
	more:
		for n < l.cfg.LeaseBatch {
			select {
			case slots <- struct{}{}:
				n++
			default:
				break more
			}
		}
		leases, err := l.d.Store.Lease(ctx, l.cfg.Owner, n, l.cfg.LeaseTTL)
		for range n - len(leases) {
			<-slots
		}
		if err != nil {
			if ctx.Err() == nil {
				l.d.Logger.ErrorContext(ctx, "lease_failed", "error", err)
			}
			if l.d.Sleep(ctx, l.cfg.PollInterval) != nil {
				return
			}
			continue
		}
		for _, ls := range leases {
			g.Go(func() error {
				defer func() { <-slots }()
				l.process(ctx, ls)
				return nil
			})
		}
		if len(leases) < n && l.d.Sleep(ctx, l.cfg.PollInterval) != nil {
			return
		}
	}
}

// Step leases up to the configured batch of items that can start now, runs them concurrently and waits for all of
// them. It returns how many it ran. Run is Step in a loop that never waits for a slow item before leasing the next;
// Step exists for tests and one-shot tools.
func (l *Loop) Step(ctx context.Context) (int, error) {
	leases, err := l.d.Store.Lease(ctx, l.cfg.Owner, l.cfg.LeaseBatch, l.cfg.LeaseTTL)
	if err != nil {
		return 0, fmt.Errorf("lease work: %w", err)
	}
	var g errgroup.Group
	for _, ls := range leases {
		g.Go(func() error {
			l.process(ctx, ls)
			return nil
		})
	}
	_ = g.Wait()
	return len(leases), nil
}

// process runs one leased item to a disposition. The handler's context is detached from ctx's cancellation, so a
// shutdown drains it, and ends Reserve before the lease expires.
func (l *Loop) process(ctx context.Context, ls store.Lease) {
	log := l.d.Logger.With("work_key", ls.Key, "work_kind", ls.Kind, "attempts", ls.Attempts, "generation", ls.Generation)
	base := context.WithoutCancel(ctx)
	budget := ls.Expires.Sub(l.d.Now()) - l.cfg.Reserve
	if budget <= 0 {
		// The lease is nearly gone: another holder will take the item. Acting now could only be fenced out.
		log.WarnContext(ctx, "lease_too_short")
		return
	}
	hctx, cancel := context.WithTimeout(base, budget)
	out, err := l.runHandler(hctx, ls.WorkItem)
	cancel()
	if err == nil {
		if !out.valid() {
			err = Permanent(ReasonNoOutcome, nil)
		} else if err = l.write(base, ls, out); err == nil {
			log.DebugContext(ctx, "work_completed")
			return
		}
	}
	l.dispose(base, log, ls, err)
}

// runHandler calls the handler for item's kind. A panic is a permanent failure of the item, so a poison item cannot
// crash-loop the process.
func (l *Loop) runHandler(ctx context.Context, item store.WorkItem) (out Outcome, err error) {
	h, ok := l.d.Handlers[item.Kind]
	if !ok {
		// Another binary version may handle it: retry with backoff, and dead-letter only when attempts run out.
		return Outcome{}, fmt.Errorf("no handler for work kind %q", item.Kind)
	}
	err = l.guard(ctx, "handle", func() error {
		var herr error
		out, herr = h.Handle(ctx, item)
		return herr
	})
	return out, err
}

// txContext bounds a transaction by what is left of the lease.
func (l *Loop) txContext(ctx context.Context, ls store.Lease) (context.Context, context.CancelFunc, bool) {
	left := ls.Expires.Sub(l.d.Now())
	if left <= 0 {
		return nil, nil, false
	}
	c, cancel := context.WithTimeout(ctx, left)
	return c, cancel, true
}

// write runs the outcome's apply function and the completion in one transaction, or the fallback and the
// completion in another if the apply was refused.
func (l *Loop) write(ctx context.Context, ls store.Lease, out Outcome) error {
	tctx, cancel, ok := l.txContext(ctx, ls)
	if !ok {
		return store.ErrLeaseLost
	}
	defer cancel()
	err := l.complete(tctx, ls, out.apply)
	if err != nil && errors.Is(err, ErrRefused) && out.fallback != nil {
		l.d.Logger.InfoContext(ctx, "work_refused", "work_key", ls.Key)
		err = l.complete(tctx, ls, out.fallback)
	}
	return err
}

func (l *Loop) complete(ctx context.Context, ls store.Lease, apply func(context.Context, store.Txn) error) error {
	return l.d.Store.Tx(ctx, func(ctx context.Context, tx store.Txn) error {
		if apply != nil {
			if err := l.guard(ctx, "apply", func() error { return apply(ctx, tx) }); err != nil {
				return err
			}
		}
		return tx.Complete(ctx, ls)
	})
}

// guard runs a handler-supplied callback. A panic becomes a permanent failure of the item (and the transaction the
// callback ran in rolls back, because an error is returned), so a poison item cannot crash the process: a panic in a
// goroutine started by an errgroup is not recovered by it.
func (l *Loop) guard(ctx context.Context, what string, fn func() error) (err error) {
	defer func() {
		if r := recover(); r != nil {
			l.d.Logger.ErrorContext(ctx, "handler_panicked", "callback", what, "panic_type", fmt.Sprintf("%T", r))
			err = Permanent(ReasonPanic, nil)
		}
	}()
	return fn()
}

func errType(err error) string { return fmt.Sprintf("%T", err) }
