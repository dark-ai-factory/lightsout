// Copyright 2026 The Lightsout Authors
// SPDX-License-Identifier: Apache-2.0

package quota

import (
	"context"
	"errors"
	"fmt"
	"log/slog"
	"sync"
	"time"

	"golang.org/x/sync/errgroup"

	"github.com/elliott-davis/lightsout/internal/audit"
	"github.com/elliott-davis/lightsout/internal/forge"
	"github.com/elliott-davis/lightsout/internal/runtime"
)

// Launcher starts sessions. It is satisfied by [runtime.Launcher].
type Launcher interface {
	Start(ctx context.Context, req runtime.StartRequest) (*runtime.Session, error)
}

// ErrHalted is the cause of a start refused or undone because the installation is halted (SEC-6).
var ErrHalted = errors.New("scheduler: installation halted")

// postLaunchFenceTimeout bounds the fence read after a launch, which runs detached from the caller's context.
const postLaunchFenceTimeout = 5 * time.Second

// Fence says whether new work may start (SEC-6). HaltedNow reports whether the installation is halted, and an error
// when the answer is unknown, so the scheduler can tell a halt from a failed read. It is satisfied by the halt
// package's gate, which this package does not import.
type Fence interface {
	HaltedNow(ctx context.Context) (bool, error)
}

// SchedulerDeps are the collaborators of a Scheduler. All are required.
type SchedulerDeps struct {
	Quota    *Quota
	Launcher Launcher
	// Fence is checked before a slot is taken and again after the launch (SEC-6).
	Fence Fence
	// Sleep waits d or until ctx is done, in which case it returns ctx's error.
	Sleep  func(ctx context.Context, d time.Duration) error
	Logger *slog.Logger
}

// SchedulerConfig tunes a Scheduler. A zero value takes its default.
type SchedulerConfig struct {
	// StopRetryBase and StopRetryMax bound the exponential backoff between stop attempts. Defaults 1s and 1m.
	StopRetryBase time.Duration
	StopRetryMax  time.Duration
	// ShutdownStopAttempts is how many immediate stop attempts a session gets once Run's context is done. Default 3.
	ShutdownStopAttempts int
	// DetachTimeout bounds a release that must finish after its caller's context is gone. Default 5s.
	DetachTimeout time.Duration
}

// Scheduler starts sessions under the team quota (COST-2) and owns them afterwards: it pumps their events, renews
// their lease, retries the stop until it succeeds, and releases the slot only after the runtime confirmed the stop.
// A caller that starts sessions through the Launcher directly gets none of that.
type Scheduler struct {
	d   SchedulerDeps
	cfg SchedulerConfig

	mu       sync.Mutex
	idle     *sync.Cond // signalled when inFlight drops
	ran      bool       // Run was called
	running  bool       // Run is serving and not shutting down
	closed   chan struct{}
	inFlight int
	adopt    chan *Running // unbuffered: a send completes only when the owner took the session
	owned    map[*Running]struct{}
}

// NewScheduler returns a Scheduler.
func NewScheduler(d SchedulerDeps, cfg SchedulerConfig) (*Scheduler, error) {
	switch {
	case d.Quota == nil:
		return nil, errors.New("new scheduler: nil quota")
	case d.Launcher == nil:
		return nil, errors.New("new scheduler: nil launcher")
	case d.Fence == nil:
		return nil, errors.New("new scheduler: nil fence")
	case d.Sleep == nil:
		return nil, errors.New("new scheduler: nil sleep")
	case d.Logger == nil:
		return nil, errors.New("new scheduler: nil logger")
	case cfg.StopRetryBase < 0 || cfg.StopRetryMax < 0 || cfg.ShutdownStopAttempts < 0 || cfg.DetachTimeout < 0:
		return nil, errors.New("new scheduler: negative config value")
	}
	if cfg.StopRetryBase == 0 {
		cfg.StopRetryBase = time.Second
	}
	if cfg.StopRetryMax == 0 {
		cfg.StopRetryMax = time.Minute
	}
	if cfg.ShutdownStopAttempts == 0 {
		cfg.ShutdownStopAttempts = 3
	}
	if cfg.DetachTimeout == 0 {
		cfg.DetachTimeout = 5 * time.Second
	}
	if cfg.StopRetryMax < cfg.StopRetryBase {
		return nil, errors.New("new scheduler: stop retry max is under the base")
	}
	s := &Scheduler{d: d, cfg: cfg, closed: make(chan struct{}), adopt: make(chan *Running), owned: map[*Running]struct{}{}}
	s.idle = sync.NewCond(&s.mu)
	return s, nil
}

// Running is a session the Scheduler owns. It does not expose the session itself, so nothing else can pump or stop it
// behind the owner's back.
type Running struct {
	sess *runtime.Session
	k    *keeper

	mu      sync.Mutex
	cancel  context.CancelFunc // cancels the pump; set by the owner
	stopped bool               // Stop was called
	halted  bool               // the session was stopped because the installation is halted (SEC-6)
	err     error

	done chan struct{}
}

// ID returns the runtime's session ID.
func (r *Running) ID() runtime.SessionID { return r.sess.ID() }

// Grant returns the session's quota grant, as last renewed.
func (r *Running) Grant() Grant { return r.k.Grant() }

// BindChange moves the session's subject from its issue to the change its work produced (AGT-6).
func (r *Running) BindChange(ctx context.Context, change audit.Subject) error {
	return r.sess.BindChange(ctx, change)
}

// Stop asks the owner to end the session: it cancels the event pump, which stops the session fail-closed. The owner
// then retries the stop until it succeeds and releases the slot. Stop returns at once; wait on [Running.Done].
func (r *Running) Stop() {
	r.mu.Lock()
	defer r.mu.Unlock()
	r.stopped = true
	if r.cancel != nil {
		r.cancel()
	}
}

// Done is closed when the owner has finished: the session stopped, and its slot was released or left to expire.
func (r *Running) Done() <-chan struct{} { return r.done }

// Err returns how the session ended: the pump's error joined with the last stop error and any error releasing the slot.
// It is valid after Done.
func (r *Running) Err() error {
	r.mu.Lock()
	defer r.mu.Unlock()
	return r.err
}

// Run serves until ctx is done, then waits for every Start in flight and for every owner to finish. A launch in flight
// is cancelled at shutdown, so a hanging runtime call cannot block Run; its Start releases the slot and returns the
// error. A second call is an error. It returns nil on a clean shutdown.
func (s *Scheduler) Run(ctx context.Context) error {
	s.mu.Lock()
	if s.ran {
		s.mu.Unlock()
		return errors.New("scheduler: Run was already called")
	}
	s.ran, s.running = true, true
	s.mu.Unlock()

	g, gctx := errgroup.WithContext(ctx)
	quit := make(chan struct{})
	g.Go(func() error {
		for {
			select {
			case r := <-s.adopt:
				g.Go(func() error {
					s.own(gctx, r)
					return nil
				})
			case <-quit:
				return nil
			}
		}
	})
	<-ctx.Done()
	s.mu.Lock()
	s.running = false
	close(s.closed)
	for s.inFlight > 0 {
		s.idle.Wait()
	}
	s.mu.Unlock()
	close(quit)
	if err := g.Wait(); err != nil {
		return fmt.Errorf("scheduler: %w", err)
	}
	return nil
}

func (s *Scheduler) detached(ctx context.Context) (context.Context, context.CancelFunc) {
	return context.WithTimeout(context.WithoutCancel(ctx), s.cfg.DetachTimeout)
}

// release gives the slot back on a context that outlives ctx.
func (s *Scheduler) release(ctx context.Context, g Grant) error {
	rctx, cancel := s.detached(ctx)
	defer cancel()
	return s.d.Quota.Release(rctx, g)
}

// stopBounded tries to stop sess up to ShutdownStopAttempts times, at once. Session.Stop detaches from ctx itself.
func (s *Scheduler) stopBounded(ctx context.Context, sess *runtime.Session) error {
	var err error
	for range s.cfg.ShutdownStopAttempts {
		if err = sess.Stop(ctx); err == nil {
			return nil
		}
	}
	return err
}

// Start takes a slot for the request, launches the session and hands it to an owner. A request over its team's quota
// returns a *QueuedError, which Start does not wait out: ask again later with the same request ID. A request ID that
// already holds a slot, on any team, is [ErrInUse], and nothing is launched or released for it, so the first session is not
// disturbed. The slot is released if the launch fails, and only after the runtime confirmed a stop otherwise.
func (s *Scheduler) Start(ctx context.Context, req runtime.StartRequest) (*Running, error) {
	s.mu.Lock()
	if !s.running {
		s.mu.Unlock()
		return nil, ErrNotRunning
	}
	s.inFlight++
	s.mu.Unlock()
	defer func() {
		s.mu.Lock()
		s.inFlight--
		s.idle.Broadcast()
		s.mu.Unlock()
	}()

	if err := req.Validate(); err != nil {
		return nil, err
	}
	// A halted installation starts nothing: no slot is taken and nothing is launched (SEC-6).
	halted, err := s.d.Fence.HaltedNow(ctx)
	if err != nil {
		return nil, fmt.Errorf("start session: read halt state: %w", err)
	}
	if halted {
		return nil, fmt.Errorf("start session: %w", ErrHalted)
	}
	grant, err := s.d.Quota.AcquireSession(ctx, forge.RepoID(req.Subject.Repo), req.RequestID)
	if errors.Is(err, ErrHeldElsewhere) {
		return nil, ErrInUse
	}
	if err != nil {
		return nil, err
	}
	if !grant.New {
		return nil, ErrInUse
	}
	// The lease keeper renews the slot from here until the owner releases it, so a slow launch keeps its slot. A lease
	// lost or lapsing mid-launch cancels the launch.
	k := s.newKeeper(ctx, grant)
	lctx, cancelLaunch := k.bind(ctx)
	sess, err := s.launch(lctx, req)
	cancelLaunch()
	if err != nil {
		k.stop()
		if rerr := s.release(ctx, k.Grant()); rerr != nil {
			return nil, errors.Join(err, fmt.Errorf("release after failed launch: %w", rerr))
		}
		return nil, err
	}
	run := &Running{sess: sess, k: k, done: make(chan struct{})}
	// A halt that committed while the launch ran must not leave a session behind: the check before the launch passed,
	// so the session exists, and nothing else would stop it until the next fence tick. The read runs detached from
	// the caller, which may be gone by now (the launcher may cancel it), so a cancelled caller is not mistaken for a
	// halt. A halted answer stops the session as halted. A failed read is the ordinary fail-closed stop: the owner
	// stops the session, but nothing says it was halted (SEC-6, AGT-6).
	fctx, cancelFence := context.WithTimeout(context.WithoutCancel(ctx), postLaunchFenceTimeout)
	halted, ferr := s.d.Fence.HaltedNow(fctx)
	cancelFence()
	switch {
	case ferr != nil:
		cause := fmt.Errorf("start session: read halt state: %w", ferr)
		run.stopped = true
		s.register(run)
		select {
		case s.adopt <- run:
			return nil, cause
		case <-s.closed:
			s.unregister(run)
			return nil, s.abandon(ctx, sess, k, cause)
		}
	case halted:
		// Best effort: the owner retries the stop. Halt runs detached too.
		hctx, cancelHalt := s.detached(ctx)
		herr := sess.Halt(hctx)
		cancelHalt()
		if herr != nil {
			s.d.Logger.WarnContext(ctx, "session_halt_failed", "error_type", fmt.Sprintf("%T", herr))
		}
		// A failed halt is not marked halted, so [Scheduler.Fence] tries it again; the owner is told to stop either way.
		run.stopped, run.halted = true, herr == nil
		cause := fmt.Errorf("start session: %w", ErrHalted)
		s.register(run)
		select {
		case s.adopt <- run:
			return nil, cause
		case <-s.closed:
			s.unregister(run)
			return nil, s.abandon(ctx, sess, k, cause)
		}
	}
	// A caller that is already gone does not get a race between its ctx and the owner taking the session. A lease
	// that tripped during the launch means the slot may be gone: the owner stops the session.
	cause := ctx.Err()
	if cause == nil {
		cause = k.leaseErr()
	}
	if cause == nil {
		s.register(run)
		select {
		case s.adopt <- run:
			return run, nil
		case <-s.closed:
			s.unregister(run)
			return nil, s.abandon(ctx, sess, k, ErrNotRunning)
		case <-ctx.Done():
			s.unregister(run)
			cause = ctx.Err()
		}
	}
	// The session is launched but could not be handed over as a healthy one. An owner still stops it, with backoff
	// and under Run's context, and releases the slot after the runtime confirmed. The hand-off waits on the owner or
	// on shutdown only, not on ctx, which is done or is about to be.
	// A Fence from an earlier snapshot may still hold run and call Stop, so the write takes run.mu (SEC-6).
	run.mu.Lock()
	run.stopped = true
	run.mu.Unlock()
	s.register(run)
	select {
	case s.adopt <- run:
		return nil, cause
	case <-s.closed:
		s.unregister(run)
		return nil, s.abandon(ctx, sess, k, cause)
	}
}

// register makes r visible to [Scheduler.Fence] before its owner goroutine exists, so a fence tick that follows
// Start's return cannot miss it. The owner removes it when the session ends; Start removes it if no owner took it.
func (s *Scheduler) register(r *Running) {
	s.mu.Lock()
	s.owned[r] = struct{}{}
	s.mu.Unlock()
}

func (s *Scheduler) unregister(r *Running) {
	s.mu.Lock()
	delete(s.owned, r)
	s.mu.Unlock()
}

// launch runs the Launcher with ctx, which it also cancels when Run shuts down, so a launch that hangs cannot hold Run
// open. Its one goroutine ends before launch returns.
func (s *Scheduler) launch(ctx context.Context, req runtime.StartRequest) (*runtime.Session, error) {
	lctx, cancel := context.WithCancel(ctx)
	defer cancel()
	finished := make(chan struct{})
	joined := make(chan struct{})
	go func() {
		defer close(joined)
		select {
		case <-s.closed:
			cancel()
		case <-finished:
		}
	}()
	sess, err := s.d.Launcher.Start(lctx, req)
	close(finished)
	<-joined
	return sess, err
}

// abandon stops a session that no owner took, at once and a bounded number of times, releases the slot if the stop
// succeeded, and returns cause joined with what failed. Run is shutting down, so nobody is left to retry. It ends the
// lease keeper, which the owner would have.
func (s *Scheduler) abandon(ctx context.Context, sess *runtime.Session, k *keeper, cause error) error {
	serr := s.stopBounded(ctx, sess)
	k.stop()
	if serr != nil {
		return errors.Join(cause, serr)
	}
	if rerr := s.release(ctx, k.Grant()); rerr != nil {
		return errors.Join(cause, fmt.Errorf("release: %w", rerr))
	}
	return cause
}

// own runs a session to its end. gctx is Run's: it ends when the factory shuts down. The lease keeper came with the
// session from Start and keeps renewing while a stop is retried: the slot must not lapse under a session that may
// still run. The pump ends when the lease keeper trips.
func (s *Scheduler) own(gctx context.Context, r *Running) {
	k := r.k
	pctx, cancelPump := k.bind(gctx)
	defer cancelPump()
	r.mu.Lock()
	r.cancel = cancelPump
	if r.stopped {
		cancelPump()
	}
	r.mu.Unlock()

	perr := r.sess.Pump(pctx)
	cancelPump()
	serr := s.stopWithRetry(gctx, r.sess)
	// Renewal ends before the release, so a late Renew cannot extend a slot that was just given back.
	k.stop()

	g := k.Grant()
	var rerr error
	if serr == nil {
		if rerr = s.release(gctx, g); rerr != nil {
			rerr = fmt.Errorf("release slot: %w", rerr)
			s.d.Logger.ErrorContext(gctx, "quota_release_failed", "resource", string(g.Resource), "error", rerr.Error())
		}
	} else {
		s.d.Logger.ErrorContext(gctx, "session_stop_abandoned", "resource", string(g.Resource), "team", string(g.Team), "error", serr.Error())
	}
	r.mu.Lock()
	r.err = errors.Join(perr, serr, rerr)
	r.mu.Unlock()
	s.mu.Lock()
	delete(s.owned, r)
	s.mu.Unlock()
	close(r.done)
}

// stopWithRetry stops sess until the runtime confirms. While gctx is alive it backs off between tries. Once gctx is
// done it makes at most ShutdownStopAttempts more tries, at once.
func (s *Scheduler) stopWithRetry(gctx context.Context, sess *runtime.Session) error {
	delay := s.cfg.StopRetryBase
	for {
		err := sess.Stop(gctx)
		if err == nil {
			return nil
		}
		if gctx.Err() != nil {
			return s.stopBounded(gctx, sess)
		}
		if serr := s.d.Sleep(gctx, delay); serr != nil {
			return s.stopBounded(gctx, sess)
		}
		delay = min(delay*2, s.cfg.StopRetryMax)
	}
}

// Fence stops every session this scheduler owns that was not yet stopped for a halt (SEC-6). It implements
// halt.Fencer. Each session is halted concurrently: [runtime.Session.Halt] stops it with the reason "halted" and,
// once that succeeded, it is marked halted so a later call skips it. Whether or not the halt succeeded, the session's
// owner is then told to stop, which ends the pump and retries the stop with backoff, and releases the slot after the
// runtime confirmed it. A halt that failed is tried again by the next call. It returns the joined halt errors, nil
// with nothing owned.
func (s *Scheduler) Fence(ctx context.Context) error {
	s.mu.Lock()
	snap := make([]*Running, 0, len(s.owned))
	for r := range s.owned {
		snap = append(snap, r)
	}
	s.mu.Unlock()
	var (
		emu  sync.Mutex
		errs []error
		g    errgroup.Group
	)
	for _, r := range snap {
		r.mu.Lock()
		done := r.halted
		r.mu.Unlock()
		if done {
			continue
		}
		g.Go(func() error {
			if err := r.sess.Halt(ctx); err != nil {
				emu.Lock()
				errs = append(errs, err)
				emu.Unlock()
			} else {
				r.mu.Lock()
				r.halted = true
				r.mu.Unlock()
			}
			r.Stop()
			return nil
		})
	}
	_ = g.Wait()
	return errors.Join(errs...)
}
