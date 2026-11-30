// Copyright 2026 The Lightsout Authors
// SPDX-License-Identifier: Apache-2.0

package quota

import (
	"bytes"
	"context"
	"errors"
	"log/slog"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/elliott-davis/lightsout/internal/catalog/catalogtest"

	"github.com/elliott-davis/lightsout/internal/harness/harnesstest"

	"github.com/elliott-davis/lightsout/internal/audit"
	"github.com/elliott-davis/lightsout/internal/install"
	"github.com/elliott-davis/lightsout/internal/install/installtest"
	"github.com/elliott-davis/lightsout/internal/runtime"
	"github.com/elliott-davis/lightsout/internal/runtime/fake"
	"github.com/elliott-davis/lightsout/internal/store"
)

var fixtureRoles = []string{"coder", "pr-reviewer", "security-reviewer", "payments-specialist"}

// genuineStore holds the signed pass record of every fixture role.
func genuineStore(t *testing.T, cfg *install.Config) *installtest.Store {
	t.Helper()
	signer := installtest.NewSigner("q1", "fixture")
	st := installtest.NewStore()
	for _, name := range fixtureRoles {
		r, ok := cfg.Role(name)
		if !ok {
			t.Fatalf("fixture lacks role %s", name)
		}
		data, _ := installtest.Encode(signer.Record(r.TupleDigest(), install.ResultPass))
		st.Put(data)
	}
	return st
}

// ctlSleep is a Sleep that blocks until the test releases it, or ctx is done.
type ctlSleep struct {
	mu      sync.Mutex
	chans   map[time.Duration]chan struct{}
	started map[time.Duration]int
}

func newCtlSleep() *ctlSleep {
	return &ctlSleep{chans: map[time.Duration]chan struct{}{}, started: map[time.Duration]int{}}
}

func (c *ctlSleep) ch(d time.Duration) chan struct{} {
	c.mu.Lock()
	defer c.mu.Unlock()
	if c.chans[d] == nil {
		c.chans[d] = make(chan struct{})
	}
	return c.chans[d]
}

func (c *ctlSleep) Sleep(ctx context.Context, d time.Duration) error {
	ch := c.ch(d)
	c.mu.Lock()
	c.started[d]++
	c.mu.Unlock()
	select {
	case <-ch:
		return nil
	case <-ctx.Done():
		return ctx.Err()
	}
}

// release lets one sleeper of duration d go, once it is sleeping.
func (c *ctlSleep) release(t *testing.T, d time.Duration) {
	t.Helper()
	select {
	case c.ch(d) <- struct{}{}:
	case <-time.After(5 * time.Second):
		t.Fatalf("nobody slept %v", d)
	}
}

func (c *ctlSleep) count(d time.Duration) int {
	c.mu.Lock()
	defer c.mu.Unlock()
	return c.started[d]
}

// eventually polls cond for up to 5s.
func eventually(t *testing.T, what string, cond func() bool) {
	t.Helper()
	deadline := time.Now().Add(5 * time.Second)
	for !cond() {
		if time.Now().After(deadline) {
			t.Fatalf("timed out waiting for %s", what)
		}
		time.Sleep(time.Millisecond)
	}
}

const (
	renewSleep = DefaultSessionLease / 3
	retrySleep = DefaultSessionLease / 12 // the renewer's wait after a failed attempt
	stopBase   = time.Second
)

// sched is a Scheduler over a rig's Quota, with its own fake runtime and launcher.
type sched struct {
	t       *testing.T
	r       *rig
	rt      *fake.Runtime
	log     *audit.Log
	s       *Scheduler
	sl      *ctlSleep
	fence   *switchFence
	cancel  context.CancelFunc
	runDone chan error
	// runReturned is set just before Run's result is sent on runDone.
	runReturned atomic.Bool
}

type launcherFunc func(context.Context, runtime.StartRequest) (*runtime.Session, error)

func (f launcherFunc) Start(ctx context.Context, req runtime.StartRequest) (*runtime.Session, error) {
	return f(ctx, req)
}

// switchFence is a Fence that tests flip: set(err) with an error halts it, set(nil) resumes it. readErr makes the
// read fail instead, and hook runs at the start of every read. Reads honor ctx, as the store's do.
type switchFence struct {
	mu      sync.Mutex
	halted  bool
	readErr error
	hook    func(ctx context.Context, call int)
	checks  int
}

func (f *switchFence) HaltedNow(ctx context.Context) (bool, error) {
	f.mu.Lock()
	f.checks++
	n, hook := f.checks, f.hook
	f.mu.Unlock()
	if hook != nil {
		hook(ctx, n)
	}
	if err := ctx.Err(); err != nil {
		return false, err
	}
	f.mu.Lock()
	defer f.mu.Unlock()
	return f.halted, f.readErr
}

func (f *switchFence) set(err error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.halted = err != nil
}

func (f *switchFence) setReadErr(err error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.readErr = err
}

func (f *switchFence) setHook(h func(ctx context.Context, call int)) {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.hook = h
}

// newSched builds a Scheduler on q, but does not run it. wrap, if set, wraps the launcher.
func newSched(t *testing.T, r *rig, q *Quota, rt *fake.Runtime, wrap func(Launcher) Launcher) *sched {
	t.Helper()
	log, err := audit.New(audit.NewMemory(), r.clk.Now)
	if err != nil {
		t.Fatal(err)
	}
	r.src.mu.Lock()
	cfg := r.src.cfg
	r.src.mu.Unlock()
	l, err := runtime.NewLauncher(runtime.Config{
		Templates: catalogtest.Source(t),
		Runtime:   rt, Install: r.src, Qualifications: genuineStore(t, cfg), Audit: log,
		Identity: "spiffe://factory/launcher", BuildVersion: "factory-test-1", Harness: harnesstest.Sandbox(t),
	})
	if err != nil {
		t.Fatal(err)
	}
	var launcher Launcher = l
	if wrap != nil {
		launcher = wrap(launcher)
	}
	sl := newCtlSleep()
	fence := &switchFence{}
	s, err := NewScheduler(SchedulerDeps{Quota: q, Launcher: launcher, Fence: fence, Sleep: sl.Sleep, Logger: nopLogger()}, SchedulerConfig{})
	if err != nil {
		t.Fatal(err)
	}
	return &sched{t: t, r: r, rt: rt, log: log, s: s, sl: sl, fence: fence}
}

// run starts the Scheduler's Run. The test's cleanup cancels it and waits.
func (s *sched) run() {
	s.t.Helper()
	ctx, cancel := context.WithCancel(s.t.Context())
	s.cancel = cancel
	s.runDone = make(chan error, 1)
	go func() {
		err := s.s.Run(ctx)
		s.runReturned.Store(true)
		s.runDone <- err
	}()
	eventually(s.t, "the scheduler to run", func() bool {
		s.s.mu.Lock()
		defer s.s.mu.Unlock()
		return s.s.running
	})
	s.t.Cleanup(func() {
		cancel()
		select {
		case err := <-s.runDone:
			if err != nil {
				s.t.Errorf("Run = %v", err)
			}
		case <-time.After(10 * time.Second):
			s.t.Error("Run did not return")
		}
	})
}

func (s *sched) stopRun() error {
	s.t.Helper()
	s.cancel()
	select {
	case err := <-s.runDone:
		s.runDone <- err
		return err
	case <-time.After(10 * time.Second):
		s.t.Fatal("Run did not return")
		return nil
	}
}

func req(id, repo string) runtime.StartRequest {
	return runtime.StartRequest{RequestID: id, Role: "coder", Subject: audit.Subject{Kind: audit.SubjectIssue, Repo: repo, ID: "I_kwDOAbCd12"}, Task: harnesstest.TaskPtr()}
}

func newRigSched(t *testing.T) (*rig, *sched) {
	t.Helper()
	r := newRig(t, memStore, Config{})
	return r, newSched(t, r, r.q, &fake.Runtime{}, nil)
}

func waitDone(t *testing.T, run *Running) {
	t.Helper()
	select {
	case <-run.Done():
	case <-time.After(10 * time.Second):
		t.Fatal("the session did not finish")
	}
}

func (r *rig) holders() int {
	r.t.Helper()
	return len(r.team().Holders)
}

func TestScheduler_StartBeforeRunIsNotRunning(t *testing.T) { // COST-2
	t.Parallel()
	_, s := newRigSched(t)
	if _, err := s.s.Start(t.Context(), req("req-1", "111")); !errors.Is(err, ErrNotRunning) {
		t.Fatalf("Start = %v, want ErrNotRunning", err)
	}
	s.run()
	if err := s.s.Run(t.Context()); err == nil {
		t.Fatal("a second Run succeeded")
	}
}

func TestScheduler_StartLaunchesOwnsAndReleases(t *testing.T) { // COST-2, AGT-6
	t.Parallel()
	r, s := newRigSched(t)
	s.run()
	run, err := s.s.Start(t.Context(), req("req-1", "111"))
	if err != nil {
		t.Fatal(err)
	}
	if g := run.Grant(); !g.New && g.Gen == 0 || g.Team != teamA || run.ID() == "" {
		t.Fatalf("grant = %+v", g)
	}
	if n := len(s.rt.Starts()); n != 1 || r.holders() != 1 {
		t.Fatalf("starts = %d, holders = %d", n, r.holders())
	}
	if err := s.rt.Emit(run.ID(), runtime.Event{Kind: runtime.ToolCall, Target: "t", Outcome: "ok"}); err != nil {
		t.Fatal(err)
	}
	if err := s.rt.End(run.ID()); err != nil {
		t.Fatal(err)
	}
	waitDone(t, run)
	if run.Err() != nil {
		t.Errorf("Err = %v", run.Err())
	}
	if r.holders() != 0 {
		t.Error("the slot was not released when the session ended")
	}
	es, _ := s.log.Read(t.Context(), 1, 1000)
	var reasons []string
	for _, e := range es {
		if e.Target == "session-stopped" {
			reasons = append(reasons, e.Attrs["reason"]+"/"+e.Outcome)
		}
	}
	if len(reasons) != 1 || reasons[0] != "stream-ended/ok" {
		t.Errorf("session-stopped entries = %v", reasons)
	}
}

func TestScheduler_OverQuotaQueuesWithoutLaunching(t *testing.T) { // COST-2
	t.Parallel()
	r, s := newRigSched(t)
	s.run()
	first, err := s.s.Start(t.Context(), req("req-1", "111"))
	if err != nil {
		t.Fatal(err)
	}
	_, err = s.s.Start(t.Context(), req("req-2", "112"))
	wantQueued(t, err, 1)
	if n := len(s.rt.Starts()); n != 1 {
		t.Fatalf("starts = %d, want 1: a queued request must not launch", n)
	}
	first.Stop()
	waitDone(t, first)
	second, err := s.s.Start(t.Context(), req("req-2", "112"))
	if err != nil {
		t.Fatalf("second Start after the slot freed: %v", err)
	}
	second.Stop()
	waitDone(t, second)
	if r.holders() != 0 {
		t.Error("slots leaked")
	}
}

func TestScheduler_DuplicateRequestIDDoesNotLaunchOrRelease(t *testing.T) { // COST-2
	t.Parallel()
	r := newRig(t, memStore, Config{})
	a := newSched(t, r, r.q, &fake.Runtime{}, nil)
	b := newSched(t, r, r.sibling(), &fake.Runtime{}, nil)
	a.run()
	b.run()
	first, err := a.s.Start(t.Context(), req("req-1", "111"))
	if err != nil {
		t.Fatal(err)
	}
	held := first.Grant()
	if _, err := b.s.Start(t.Context(), req("req-1", "111")); !errors.Is(err, ErrInUse) {
		t.Fatalf("second scheduler's Start = %v, want ErrInUse", err)
	}
	if n := len(b.rt.Starts()); n != 0 {
		t.Errorf("the duplicate launched %d sessions", n)
	}
	led := r.team()
	if len(led.Holders) != 1 || led.Holders[0].G != held.Gen {
		t.Errorf("the duplicate disturbed the first holder: %+v", led.Holders)
	}
	if _, err := r.q.Renew(t.Context(), held); err != nil {
		t.Errorf("first session's lease: %v", err)
	}
	// Same Scheduler, same request ID: also in use.
	if _, err := a.s.Start(t.Context(), req("req-1", "111")); !errors.Is(err, ErrInUse) {
		t.Errorf("duplicate on the same scheduler = %v", err)
	}
}

func TestScheduler_InvalidRequestNeverTouchesQuota(t *testing.T) { // COST-2
	t.Parallel()
	r := newRig(t, memStore, Config{})
	cs := &countingStore{Store: r.st}
	q := quotaOver(t, cs, r.clk, r.src, &sleepLog{}, Config{})
	s := newSched(t, r, q, &fake.Runtime{}, nil)
	s.run()
	bad := []runtime.StartRequest{
		req("bad id", "111"),
		req("", "111"),
		{RequestID: "req-1", Role: "no such role!", Subject: req("x", "111").Subject},
		req("req-1", ""),
		{RequestID: "req-1", Role: "coder", Subject: audit.Subject{Kind: audit.SubjectInstall, ID: "i"}},
	}
	for i, rq := range bad {
		if _, err := s.s.Start(t.Context(), rq); !errors.Is(err, runtime.ErrInvalidRequest) {
			t.Errorf("request %d: err = %v, want ErrInvalidRequest", i, err)
		}
	}
	if n := cs.txs.Load(); n != 0 {
		t.Errorf("%d quota transactions for invalid requests", n)
	}
	if n := len(s.rt.Starts()); n != 0 {
		t.Errorf("%d launches", n)
	}
}

func TestScheduler_LaunchFailureReleasesTheSlot(t *testing.T) { // COST-2
	t.Parallel()
	r := newRig(t, memStore, Config{})
	boom := errors.New("no capacity")
	s := newSched(t, r, r.q, &fake.Runtime{StartErr: boom}, nil)
	s.run()
	if _, err := s.s.Start(t.Context(), req("req-1", "111")); err == nil {
		t.Fatal("Start succeeded")
	}
	if r.holders() != 0 {
		t.Error("a failed launch kept its slot")
	}
	if _, err := r.q.AcquireSession(t.Context(), "111", "req-2"); err != nil {
		t.Errorf("slot not free after a failed launch: %v", err)
	}
}

func TestScheduler_RunningStopCancelsPumpAndReleases(t *testing.T) { // COST-2, AGT-6
	t.Parallel()
	r, s := newRigSched(t)
	s.run()
	run, err := s.s.Start(t.Context(), req("req-1", "111"))
	if err != nil {
		t.Fatal(err)
	}
	run.Stop()
	run.Stop()
	waitDone(t, run)
	if !errors.Is(run.Err(), context.Canceled) {
		t.Errorf("Err = %v, want the cancelled pump", run.Err())
	}
	if r.holders() != 0 {
		t.Error("the slot was not released")
	}
	if ids := s.rt.Stops(); len(ids) != 1 || ids[0] != run.ID() {
		t.Errorf("stops = %v", ids)
	}
}

func TestScheduler_StopIsRetriedBeforeTheSlotIsReleased(t *testing.T) { // COST-2, RUN-2
	t.Parallel()
	r := newRig(t, memStore, Config{})
	var calls atomic.Int32
	rt := &fake.Runtime{StopHook: func(context.Context) error {
		if calls.Add(1) <= 2 {
			return errors.New("kubelet gone")
		}
		return nil
	}}
	s := newSched(t, r, r.q, rt, nil)
	s.run()
	run, err := s.s.Start(t.Context(), req("req-1", "111"))
	if err != nil {
		t.Fatal(err)
	}
	run.Stop()
	// The pump's stop failed, and so did the owner's first one. It now backs off.
	eventually(t, "the stop backoff", func() bool { return s.sl.count(stopBase) == 1 })
	if r.holders() != 1 {
		t.Error("the slot was released before the runtime confirmed the stop")
	}
	s.sl.release(t, stopBase)
	waitDone(t, run)
	if n := calls.Load(); n != 3 {
		t.Errorf("Runtime.Stop calls = %d, want 3", n)
	}
	if r.holders() != 0 {
		t.Error("the slot was not released after the stop succeeded")
	}
}

func TestScheduler_StopNeverConfirmedLeavesTheHolderToExpire(t *testing.T) { // COST-2, RUN-2
	t.Parallel()
	r := newRig(t, memStore, Config{})
	var calls atomic.Int32
	rt := &fake.Runtime{StopHook: func(context.Context) error {
		calls.Add(1)
		return errors.New("kubelet gone")
	}}
	s := newSched(t, r, r.q, rt, nil)
	s.run()
	run, err := s.s.Start(t.Context(), req("req-1", "111"))
	if err != nil {
		t.Fatal(err)
	}
	run.Stop()
	eventually(t, "the stop backoff", func() bool { return s.sl.count(stopBase) == 1 })
	// Shutdown: a bounded number of immediate tries, then the owner gives up.
	if err := s.stopRun(); err != nil {
		t.Fatal(err)
	}
	waitDone(t, run)
	if run.Err() == nil {
		t.Error("Err is nil for a session that was never confirmed stopped")
	}
	if r.holders() != 1 {
		t.Error("the slot of a session that may still run was released")
	}
	// Once the lease runs out, the slot is free.
	r.clk.Advance(DefaultSessionLease + time.Second)
	if _, err := r.q.AcquireSession(t.Context(), "111", "req-2"); err != nil {
		t.Errorf("the slot did not free after its lease: %v", err)
	}
}

func TestScheduler_RenewsTheLease(t *testing.T) { // COST-2
	t.Parallel()
	r, s := newRigSched(t)
	s.run()
	run, err := s.s.Start(t.Context(), req("req-1", "111"))
	if err != nil {
		t.Fatal(err)
	}
	first := run.Grant().Expires
	s.keeperReady()
	eventually(t, "the renew sleep", func() bool { return s.sl.count(renewSleep) == 1 })
	r.clk.Advance(time.Minute)
	s.sl.release(t, renewSleep)
	eventually(t, "the renewed grant", func() bool { return run.Grant().Expires.After(first) })
	if got := r.team().Holders[0].Exp; !got.Equal(run.Grant().Expires) {
		t.Errorf("stored lease %v, grant %v", got, run.Grant().Expires)
	}
}

// logBuf is a mutex-guarded buffer for a text slog handler.
type logBuf struct {
	mu sync.Mutex
	b  bytes.Buffer
}

func (l *logBuf) Write(p []byte) (int, error) {
	l.mu.Lock()
	defer l.mu.Unlock()
	return l.b.Write(p)
}

func (l *logBuf) String() string {
	l.mu.Lock()
	defer l.mu.Unlock()
	return l.b.String()
}

func capture(s *sched) *logBuf {
	buf := &logBuf{}
	s.s.d.Logger = slog.New(slog.NewTextHandler(buf, nil))
	return buf
}

func TestScheduler_LostLeaseEndsTheSession(t *testing.T) { // COST-2
	t.Parallel()
	r, s := newRigSched(t)
	logs := capture(s)
	s.run()
	run, err := s.s.Start(t.Context(), req("req-1", "111"))
	if err != nil {
		t.Fatal(err)
	}
	s.keeperReady()
	eventually(t, "the renew sleep", func() bool { return s.sl.count(renewSleep) == 1 })
	// The lease runs out under the session, and another request takes the slot.
	r.clk.Advance(DefaultSessionLease + time.Second)
	other, err := r.q.AcquireSession(t.Context(), "111", "req-2")
	if err != nil {
		t.Fatal(err)
	}
	s.sl.release(t, renewSleep)
	waitDone(t, run)
	if out := logs.String(); !strings.Contains(out, "quota_lease_lost") || !strings.Contains(out, "resource=agent-session") {
		t.Errorf("the lost lease was not logged with its resource: %q", out)
	}
	// The stale owner stopped its session and must not have released the new holder's slot.
	if len(s.rt.Stops()) != 1 {
		t.Errorf("stops = %v", s.rt.Stops())
	}
	if _, err := r.q.Renew(t.Context(), other); err != nil {
		t.Errorf("the new holder lost its slot: %v", err)
	}
}

func TestScheduler_InFlightStartFinishesBeforeRunReturns(t *testing.T) { // COST-2
	t.Parallel()
	r := newRig(t, memStore, Config{})
	entered := make(chan struct{})
	gate := make(chan struct{})
	var launched atomic.Bool
	// runReturnedAtLaunchEnd is what Run's flag read when the launcher, which ignores its context, was about to return.
	var runReturnedAtLaunchEnd atomic.Bool
	var s *sched
	s = newSched(t, r, r.q, &fake.Runtime{}, func(inner Launcher) Launcher {
		return launcherFunc(func(ctx context.Context, rq runtime.StartRequest) (*runtime.Session, error) {
			close(entered)
			<-gate
			runReturnedAtLaunchEnd.Store(s.runReturned.Load())
			launched.Store(true)
			return inner.Start(context.WithoutCancel(ctx), rq)
		})
	})
	s.run()
	type result struct {
		run *Running
		err error
	}
	started := make(chan result, 1)
	go func() {
		run, err := s.s.Start(context.Background(), req("req-1", "111"))
		started <- result{run, err}
	}()
	<-entered
	s.cancel()
	// Run has begun to shut down once it closed s.closed: the launch is still in flight.
	select {
	case <-s.s.closed:
	case <-time.After(10 * time.Second):
		t.Fatal("Run never began to shut down")
	}
	close(gate)
	var res result
	select {
	case res = <-started:
	case <-time.After(10 * time.Second):
		t.Fatal("Start did not return")
	}
	if err := <-s.runDone; err != nil {
		t.Fatalf("Run = %v", err)
	}
	s.runDone <- nil
	if !launched.Load() {
		t.Fatal("the launch never ran")
	}
	if runReturnedAtLaunchEnd.Load() {
		t.Error("Run returned while a Start was in flight")
	}
	if res.err == nil {
		waitDone(t, res.run)
	} else if !errors.Is(res.err, ErrNotRunning) && !errors.Is(res.err, context.Canceled) {
		t.Fatalf("Start = %v", res.err)
	}
	if r.holders() != 0 {
		t.Error("the in-flight session's slot was not released before Run returned")
	}
	if got := len(s.rt.Stops()); got != 1 {
		t.Errorf("stops = %d, want the in-flight session stopped", got)
	}
}

func TestScheduler_ShutdownCancelsHangingLaunch(t *testing.T) { // COST-2
	t.Parallel()
	r := newRig(t, memStore, Config{})
	entered := make(chan struct{})
	s := newSched(t, r, r.q, &fake.Runtime{}, func(Launcher) Launcher {
		return launcherFunc(func(ctx context.Context, _ runtime.StartRequest) (*runtime.Session, error) {
			close(entered)
			<-ctx.Done()
			return nil, ctx.Err()
		})
	})
	s.run()
	started := make(chan error, 1)
	go func() {
		_, err := s.s.Start(context.Background(), req("req-1", "111"))
		started <- err
	}()
	<-entered
	s.cancel()
	// The deadline is a failure guard, not an assertion: Run returns once the launch was cancelled.
	select {
	case err := <-s.runDone:
		s.runDone <- err
		if err != nil {
			t.Fatalf("Run = %v", err)
		}
	case <-time.After(10 * time.Second):
		t.Fatal("Run did not return while a launch hung")
	}
	if err := <-started; err == nil {
		t.Error("Start of a cancelled launch succeeded")
	}
	if r.holders() != 0 {
		t.Error("the slot of the cancelled launch was not released")
	}
	if n := len(s.rt.Starts()); n != 0 {
		t.Errorf("runtime sessions created = %d, want 0", n)
	}
}

func TestScheduler_ShutdownStopsOwnedSessions(t *testing.T) { // COST-2, AGT-6
	t.Parallel()
	r, s := newRigSched(t)
	s.run()
	run, err := s.s.Start(t.Context(), req("req-1", "111"))
	if err != nil {
		t.Fatal(err)
	}
	if err := s.stopRun(); err != nil {
		t.Fatalf("Run = %v", err)
	}
	select {
	case <-run.Done():
	default:
		t.Fatal("Run returned before the owner finished")
	}
	if r.holders() != 0 {
		t.Error("the slot was not released at shutdown")
	}
	if _, err := s.s.Start(t.Context(), req("req-2", "111")); !errors.Is(err, ErrNotRunning) {
		t.Errorf("Start after Run = %v", err)
	}
}

func TestNewScheduler_Validates(t *testing.T) { // COST-2
	t.Parallel()
	r := newRig(t, memStore, Config{})
	ok := SchedulerDeps{Quota: r.q, Launcher: launcherFunc(nil), Fence: &switchFence{}, Sleep: newCtlSleep().Sleep, Logger: nopLogger()}
	for name, d := range map[string]SchedulerDeps{
		"quota":    {Launcher: ok.Launcher, Fence: ok.Fence, Sleep: ok.Sleep, Logger: ok.Logger},
		"launcher": {Quota: ok.Quota, Fence: ok.Fence, Sleep: ok.Sleep, Logger: ok.Logger},
		"fence":    {Quota: ok.Quota, Launcher: ok.Launcher, Sleep: ok.Sleep, Logger: ok.Logger},
		"sleep":    {Quota: ok.Quota, Launcher: ok.Launcher, Fence: ok.Fence, Logger: ok.Logger},
		"logger":   {Quota: ok.Quota, Launcher: ok.Launcher, Fence: ok.Fence, Sleep: ok.Sleep},
	} {
		if _, err := NewScheduler(d, SchedulerConfig{}); err == nil {
			t.Errorf("missing %s accepted", name)
		}
	}
	if _, err := NewScheduler(ok, SchedulerConfig{StopRetryBase: -1}); err == nil {
		t.Error("negative config accepted")
	}
	if _, err := NewScheduler(ok, SchedulerConfig{StopRetryBase: time.Minute, StopRetryMax: time.Second}); err == nil {
		t.Error("max under base accepted")
	}
}

// txStore wraps a store: before can fail a transaction, after runs once a transaction ran.
type txStore struct {
	store.Store
	mu     sync.Mutex
	n      int
	before func(n int) error
	after  func(n int)
}

func (s *txStore) Tx(ctx context.Context, fn func(context.Context, store.Txn) error) error {
	s.mu.Lock()
	s.n++
	n := s.n
	s.mu.Unlock()
	if s.before != nil {
		if err := s.before(n); err != nil {
			return err
		}
	}
	err := s.Store.Tx(ctx, fn)
	if s.after != nil {
		s.after(n)
	}
	return err
}

func TestScheduler_RenewFailureStopsBeforeLeaseLapses(t *testing.T) { // COST-2
	t.Parallel()
	r := newRig(t, memStore, Config{})
	var failing atomic.Bool
	ws := &txStore{Store: r.st, before: func(int) error {
		if failing.Load() {
			return errors.New("store down")
		}
		return nil
	}}
	q := quotaOver(t, ws, r.clk, r.src, &sleepLog{}, Config{})
	logs := &logBuf{}
	s := newSched(t, r, q, &fake.Runtime{}, nil)
	s.s.d.Logger = slog.New(slog.NewTextHandler(logs, nil))
	s.run()
	run, err := s.s.Start(t.Context(), req("req-1", "111"))
	if err != nil {
		t.Fatal(err)
	}
	expires := run.Grant().Expires
	margin := DefaultSessionLease / 3
	failing.Store(true)

	// First tick: the lease has two thirds left, so the session runs on. The renew fails, so the renewer retries on
	// the short interval until the margin, and the session is stopped no later than there.
	s.keeperReady()
	eventually(t, "the first renew sleep", func() bool { return s.sl.count(renewSleep) == 1 })
	r.clk.Advance(renewSleep)
	s.sl.release(t, renewSleep)
	for i := 1; ; i++ {
		eventually(t, "a retry sleep", func() bool { return s.sl.count(retrySleep) == i })
		if len(s.rt.Stops()) != 0 || !r.clk.Now().Before(expires.Add(-margin)) {
			break
		}
		r.clk.Advance(retrySleep)
		s.sl.release(t, retrySleep)
	}
	waitDone(t, run)
	if got := r.clk.Now(); !got.Equal(expires.Add(-margin)) {
		t.Fatalf("clock %v, want the stop at %v", got, expires.Add(-margin))
	}
	if len(s.rt.Stops()) == 0 || s.rt.Stops()[0] != run.ID() {
		t.Fatalf("stops = %v, want the session stopped", s.rt.Stops())
	}
	// The slot is still the stopped session's: a second request at limit 1 stays queued.
	_, err = r.q.AcquireSession(t.Context(), "111", "req-2")
	wantQueued(t, err, 1)
	if out := logs.String(); strings.Count(out, "quota_lease_expiring") != 1 {
		t.Errorf("quota_lease_expiring logged %d times, want once: %s", strings.Count(out, "quota_lease_expiring"), out)
	}
}

func TestScheduler_TransientRenewFailureKeepsSession(t *testing.T) { // COST-2
	t.Parallel()
	r := newRig(t, memStore, Config{})
	var failing atomic.Bool
	ws := &txStore{Store: r.st, before: func(int) error {
		if failing.Load() {
			return errors.New("store down")
		}
		return nil
	}}
	q := quotaOver(t, ws, r.clk, r.src, &sleepLog{}, Config{})
	s := newSched(t, r, q, &fake.Runtime{}, nil)
	s.run()
	run, err := s.s.Start(t.Context(), req("req-1", "111"))
	if err != nil {
		t.Fatal(err)
	}
	first := run.Grant().Expires
	failing.Store(true)
	s.keeperReady()
	eventually(t, "the renew sleep", func() bool { return s.sl.count(renewSleep) == 1 })
	r.clk.Advance(renewSleep)
	s.sl.release(t, renewSleep)
	// The renew failed and the renewer waits the short interval. The store recovers before the margin.
	eventually(t, "the retry sleep", func() bool { return s.sl.count(retrySleep) == 1 })
	failing.Store(false)
	r.clk.Advance(retrySleep)
	s.sl.release(t, retrySleep)
	eventually(t, "the renewed lease", func() bool { return run.Grant().Expires.After(first) })
	eventually(t, "the next renew sleep", func() bool { return s.sl.count(renewSleep) == 2 })
	if n := len(s.rt.Stops()); n != 0 {
		t.Fatalf("the session was stopped %d times after a transient renew failure", n)
	}
	if want := r.clk.Now().Add(DefaultSessionLease); !run.Grant().Expires.Equal(want) {
		t.Errorf("Expires = %v, want %v", run.Grant().Expires, want)
	}
	run.Stop()
	waitDone(t, run)
}

func TestScheduler_RecoveredStoreRenewsWhileStopRetried(t *testing.T) { // COST-2
	t.Parallel()
	r := newRig(t, memStore, Config{})
	hs := &hangStore{Store: r.st, entered: make(chan struct{}, 1)}
	q := quotaOver(t, hs, r.clk, r.src, &sleepLog{}, Config{})
	var allow atomic.Bool
	s := newSched(t, r, q, &fake.Runtime{StopHook: func(context.Context) error {
		if allow.Load() {
			return nil
		}
		return errors.New("kubelet gone")
	}}, nil)
	s.run()
	run, err := s.s.Start(t.Context(), req("req-1", "111"))
	if err != nil {
		t.Fatal(err)
	}
	expires := run.Grant().Expires
	margin := DefaultSessionLease / 3
	hs.hang.Store(true)
	s.keeperReady()
	eventually(t, "the renew sleep", func() bool { return s.sl.count(renewSleep) == 1 })
	r.clk.Advance(renewSleep)
	s.sl.release(t, renewSleep)
	select {
	case <-hs.entered:
	case <-time.After(5 * time.Second):
		t.Fatal("the renewal never started")
	}
	// The hung renewal is abandoned at the margin, and the session begins to stop, but the stop keeps failing.
	r.clk.Advance(renewSleep)
	if got := r.clk.Now(); !got.Equal(expires.Add(-margin)) {
		t.Fatalf("clock %v, want %v", got, expires.Add(-margin))
	}
	s.sl.release(t, watchSleep)
	eventually(t, "the stop backoff", func() bool { return s.sl.count(stopBase) == 1 })
	eventually(t, "the retry sleep", func() bool { return s.sl.count(retrySleep) == 1 })
	// The store recovers: the retry renews the grant before the old Expires, though the keeper had tripped.
	hs.hang.Store(false)
	r.clk.Advance(retrySleep)
	if !r.clk.Now().Before(expires) {
		t.Fatalf("the retry would land at %v, not before %v", r.clk.Now(), expires)
	}
	s.sl.release(t, retrySleep)
	eventually(t, "the extended grant", func() bool { return run.Grant().Expires.After(expires) })
	// The slot is still this session's: a sibling request at limit 1 stays queued.
	_, err = r.sibling().AcquireSession(t.Context(), "112", "req-2")
	wantQueued(t, err, 1)
	allow.Store(true)
	s.sl.release(t, stopBase)
	waitDone(t, run)
	if r.holders() != 0 {
		t.Error("the slot was not released after the confirmed stop")
	}
}

func TestScheduler_LeaseHeldWhileStopIsRetried(t *testing.T) { // COST-2, RUN-2
	t.Parallel()
	r := newRig(t, memStore, Config{SessionLease: 3 * time.Minute})
	var allow atomic.Bool
	rt := &fake.Runtime{StopHook: func(context.Context) error {
		if allow.Load() {
			return nil
		}
		return errors.New("kubelet gone")
	}}
	s := newSched(t, r, r.q, rt, nil)
	s.run()
	run, err := s.s.Start(t.Context(), req("req-1", "111"))
	if err != nil {
		t.Fatal(err)
	}
	s.keeperReady()
	eventually(t, "the first renew sleep", func() bool { return s.sl.count(renewSleep) == 1 })
	run.Stop()
	eventually(t, "the stop backoff", func() bool { return s.sl.count(stopBase) == 1 })
	// The stop keeps failing for four minutes of fake time, longer than the lease. The owner keeps renewing.
	for i := range 4 {
		r.clk.Advance(renewSleep)
		s.sl.release(t, renewSleep)
		eventually(t, "the renewed lease", func() bool {
			return run.Grant().Expires.Equal(r.clk.Now().Add(DefaultSessionLease)) && s.sl.count(renewSleep) == i+2
		})
		_, err := r.q.AcquireSession(t.Context(), "112", "req-2")
		wantQueued(t, err, 1)
	}
	select {
	case <-run.Done():
		t.Fatal("the session finished while its stop was failing")
	default:
	}
	allow.Store(true)
	s.sl.release(t, stopBase)
	waitDone(t, run)
	if r.holders() != 0 {
		t.Error("the slot was not released after the stop succeeded")
	}
	if _, err := r.q.AcquireSession(t.Context(), "112", "req-2"); err != nil {
		t.Errorf("the queued request after the release: %v", err)
	}
}

func TestScheduler_FailedAdoptionStopIsRetriedWithBackoff(t *testing.T) { // COST-2, RUN-2
	t.Parallel()
	r := newRig(t, memStore, Config{})
	ctx, cancel := context.WithCancel(t.Context())
	defer cancel()
	var calls atomic.Int32
	rt := &fake.Runtime{StopHook: func(context.Context) error {
		if calls.Add(1) <= 5 {
			return errors.New("kubelet gone")
		}
		return nil
	}}
	// The caller goes away right after the launch, before the owner takes the session.
	s := newSched(t, r, r.q, rt, func(inner Launcher) Launcher {
		return launcherFunc(func(lctx context.Context, rq runtime.StartRequest) (*runtime.Session, error) {
			sess, err := inner.Start(lctx, rq)
			cancel()
			return sess, err
		})
	})
	s.run()
	if run, err := s.s.Start(ctx, req("req-1", "111")); run != nil || !errors.Is(err, context.Canceled) {
		t.Fatalf("Start = %v, %v, want no Running and context.Canceled", run, err)
	}
	// The owner stops the session with backoff while Run is alive, and keeps the slot until it succeeds.
	delay := stopBase
	for range 4 {
		eventually(t, "a stop backoff", func() bool { return s.sl.count(delay) >= 1 })
		if r.holders() != 1 {
			t.Fatal("the slot was released before the runtime confirmed the stop")
		}
		s.sl.release(t, delay)
		delay *= 2
	}
	eventually(t, "the slot release", func() bool { return r.holders() == 0 })
	if n := calls.Load(); n != 6 {
		t.Errorf("Runtime.Stop calls = %d, want 6", n)
	}
	if _, err := r.q.AcquireSession(t.Context(), "111", "req-2"); err != nil {
		t.Errorf("the slot is not free after the release: %v", err)
	}
}

func TestScheduler_RequestIDOnAnotherTeamIsInUse(t *testing.T) { // COST-2
	t.Parallel()
	r, s := newRigSched(t)
	s.run()
	first, err := s.s.Start(t.Context(), req("req-1", "111"))
	if err != nil {
		t.Fatal(err)
	}
	// Repo 999 is no team's, so it is its own team: a different ledger than the first start's.
	if _, err := s.s.Start(t.Context(), req("req-1", "999")); !errors.Is(err, ErrInUse) {
		t.Fatalf("Start on another team = %v, want ErrInUse", err)
	}
	if n := len(s.rt.Starts()); n != 1 {
		t.Errorf("starts = %d, want 1", n)
	}
	if r.holders() != 1 {
		t.Error("the refused start disturbed the first holder")
	}
	first.Stop()
	waitDone(t, first)
}

// keeperReady waits until the lease keeper's watchdog and renewer both sleep, so a test that moves the clock next
// cannot race their first computation of how long to wait.
func (s *sched) keeperReady() {
	s.t.Helper()
	eventually(s.t, "the lease keeper to sleep", func() bool {
		return s.sl.count(watchSleep) >= 1 && s.sl.count(renewSleep) >= 1
	})
}

const watchSleep = DefaultSessionLease - DefaultSessionLease/3 // the lease keeper's first wait for the margin

// hangStore blocks every transaction until its context is done, once armed.
type hangStore struct {
	store.Store
	hang    atomic.Bool
	entered chan struct{}
}

func (h *hangStore) Tx(ctx context.Context, fn func(context.Context, store.Txn) error) error {
	if h.hang.Load() {
		select {
		case h.entered <- struct{}{}:
		default:
		}
		<-ctx.Done()
		return ctx.Err()
	}
	return h.Store.Tx(ctx, fn)
}

// stopProbe records the clock at the first runtime stop and whether a sibling Quota could take the slot then.
type stopProbe struct {
	mu      sync.Mutex
	clk     *clock
	sibling *Quota
	at      time.Time
	err     error
	seen    bool
	onStop  func()
}

func (p *stopProbe) hook(ctx context.Context) error {
	p.mu.Lock()
	defer p.mu.Unlock()
	if !p.seen {
		p.seen = true
		p.at = p.clk.Now()
		if p.sibling != nil {
			_, p.err = p.sibling.AcquireSession(context.WithoutCancel(ctx), "112", "req-2")
		}
		if p.onStop != nil {
			p.onStop()
		}
	}
	return nil
}

func (p *stopProbe) result() (time.Time, bool, error) {
	p.mu.Lock()
	defer p.mu.Unlock()
	return p.at, p.seen, p.err
}

func TestScheduler_HungRenewStopsBeforeLeaseLapses(t *testing.T) { // COST-2
	t.Parallel()
	r := newRig(t, memStore, Config{})
	hs := &hangStore{Store: r.st, entered: make(chan struct{}, 1)}
	q := quotaOver(t, hs, r.clk, r.src, &sleepLog{}, Config{})
	// The store recovers once the stop is under way, so the release after the confirmed stop can go through.
	probe := &stopProbe{clk: r.clk, sibling: r.sibling(), onStop: func() { hs.hang.Store(false) }}
	s := newSched(t, r, q, &fake.Runtime{StopHook: probe.hook}, nil)
	logs := capture(s)
	s.run()
	run, err := s.s.Start(t.Context(), req("req-1", "111"))
	if err != nil {
		t.Fatal(err)
	}
	expires := run.Grant().Expires
	margin := DefaultSessionLease / 3
	hs.hang.Store(true)
	s.keeperReady()
	eventually(t, "the renew sleep", func() bool { return s.sl.count(renewSleep) == 1 })
	r.clk.Advance(renewSleep)
	s.sl.release(t, renewSleep)
	select {
	case <-hs.entered:
	case <-time.After(5 * time.Second):
		t.Fatal("the renewal never started")
	}
	// The renewal hangs. The clock reaches the margin: the watchdog trips without waiting for it.
	r.clk.Advance(renewSleep)
	if got := r.clk.Now(); !got.Equal(expires.Add(-margin)) {
		t.Fatalf("clock %v, want %v", got, expires.Add(-margin))
	}
	s.sl.release(t, watchSleep)
	eventually(t, "the stop", func() bool { _, seen, _ := probe.result(); return seen })
	waitDone(t, run)
	at, seen, sibErr := probe.result()
	if !seen || at.After(expires.Add(-margin)) || !at.Before(expires) {
		t.Fatalf("stop at %v (seen %v), want it no later than %v and before %v", at, seen, expires.Add(-margin), expires)
	}
	wantQueued(t, sibErr, 1)
	es, _ := s.log.Read(t.Context(), 1, 1000)
	var reasons []string
	for _, e := range es {
		if e.Target == "session-stopped" {
			reasons = append(reasons, e.Attrs["reason"]+"/"+e.Outcome)
		}
	}
	if len(reasons) != 1 || reasons[0] != "cancelled/ok" {
		t.Errorf("the pump was not cancelled by the lease: session-stopped entries = %v", reasons)
	}
	if out := logs.String(); !strings.Contains(out, "quota_lease_expiring") {
		t.Errorf("quota_lease_expiring not logged: %s", out)
	}
	// The stop was confirmed, so the slot is free after it.
	if _, err := r.sibling().AcquireSession(t.Context(), "112", "req-2"); err != nil {
		t.Errorf("the slot did not free after the confirmed stop: %v", err)
	}
}

// slowStore advances the clock by step in every transaction once armed, then fails it. If the step crosses cross, it
// stops there first and runs onCross, which must have stopped the session, before going on.
type slowStore struct {
	store.Store
	clk     *clock
	step    time.Duration
	slow    atomic.Bool
	cross   time.Time
	onCross func()
}

func (s *slowStore) Tx(ctx context.Context, fn func(context.Context, store.Txn) error) error {
	if !s.slow.Load() {
		return s.Store.Tx(ctx, fn)
	}
	target := s.clk.Now().Add(s.step)
	if now := s.clk.Now(); now.Before(s.cross) && !target.Before(s.cross) {
		s.clk.Advance(s.cross.Sub(now))
		s.onCross()
	}
	s.clk.Advance(target.Sub(s.clk.Now()))
	return errors.New("store slow")
}

func TestScheduler_SlowRenewStillStopsAtMargin(t *testing.T) { // COST-2
	t.Parallel()
	r := newRig(t, memStore, Config{})
	ss := &slowStore{Store: r.st, clk: r.clk, step: 35 * time.Second}
	q := quotaOver(t, ss, r.clk, r.src, &sleepLog{}, Config{})
	probe := &stopProbe{clk: r.clk}
	s := newSched(t, r, q, &fake.Runtime{StopHook: probe.hook}, nil)
	s.run()
	run, err := s.s.Start(t.Context(), req("req-1", "111"))
	if err != nil {
		t.Fatal(err)
	}
	expires := run.Grant().Expires
	margin := DefaultSessionLease / 3
	ss.cross = expires.Add(-margin)
	ss.onCross = func() {
		// The clock is at the margin in the middle of a Renew: the watchdog must stop the session now.
		s.sl.release(t, watchSleep)
		eventually(t, "the stop", func() bool { _, seen, _ := probe.result(); return seen })
	}
	ss.slow.Store(true)
	s.keeperReady()
	// The first attempt waits a third of the lease, and the failed one is retried on the short interval.
	eventually(t, "the renew sleep", func() bool { return s.sl.count(renewSleep) == 1 })
	r.clk.Advance(renewSleep)
	s.sl.release(t, renewSleep)
	eventually(t, "the retry sleep", func() bool { return s.sl.count(retrySleep) == 1 })
	s.sl.release(t, retrySleep)
	waitDone(t, run)
	at, seen, _ := probe.result()
	if !seen || at.After(expires.Add(-margin)) {
		t.Fatalf("stop at %v (seen %v), want no later than %v", at, seen, expires.Add(-margin))
	}
	if r.clk.Now().Before(expires.Add(-margin)) {
		t.Errorf("the slow renewal never reached the margin: clock %v", r.clk.Now())
	}
}

func TestScheduler_SlowLaunchKeepsItsSlot(t *testing.T) { // COST-2
	t.Parallel()
	var s *sched
	r := newRig(t, memStore, Config{})
	s = newSched(t, r, r.q, &fake.Runtime{}, func(inner Launcher) Launcher {
		return launcherFunc(func(ctx context.Context, rq runtime.StartRequest) (*runtime.Session, error) {
			// The launch takes longer than the lease: four renew ticks go by.
			s.keeperReady()
			for i := range 4 {
				eventually(t, "the renew sleep", func() bool { return s.sl.count(renewSleep) == i+1 })
				r.clk.Advance(renewSleep)
				s.sl.release(t, renewSleep)
				// The renewer sleeps again only once the renewal went through.
				eventually(t, "the renewal", func() bool { return s.sl.count(renewSleep) == i+2 })
			}
			_, err := r.sibling().AcquireSession(ctx, "112", "req-2")
			wantQueued(t, err, 1)
			if _, err := s.s.Start(ctx, req("req-1", "111")); !errors.Is(err, ErrInUse) {
				t.Errorf("second Start of the same request ID = %v, want ErrInUse", err)
			}
			if n := len(s.rt.Starts()); n != 0 {
				t.Errorf("runtime starts = %d during the first launch, want 0", n)
			}
			return inner.Start(ctx, rq)
		})
	})
	s.run()
	run, err := s.s.Start(t.Context(), req("req-1", "111"))
	if err != nil {
		t.Fatal(err)
	}
	if n := len(s.rt.Starts()); n != 1 {
		t.Errorf("runtime starts = %d, want exactly 1", n)
	}
	run.Stop()
	waitDone(t, run)
}

func TestScheduler_LeaseLostDuringLaunchCancelsLaunch(t *testing.T) { // COST-2
	t.Parallel()
	r := newRig(t, memStore, Config{})
	var s *sched
	entered := make(chan struct{})
	var launchErr atomic.Value
	s = newSched(t, r, r.q, &fake.Runtime{}, func(Launcher) Launcher {
		return launcherFunc(func(ctx context.Context, _ runtime.StartRequest) (*runtime.Session, error) {
			close(entered)
			<-ctx.Done()
			launchErr.Store(ctx.Err())
			return nil, ctx.Err()
		})
	})
	s.run()
	type result struct {
		run *Running
		err error
	}
	res := make(chan result, 1)
	go func() {
		run, err := s.s.Start(t.Context(), req("req-1", "111"))
		res <- result{run, err}
	}()
	<-entered
	// Another factory took over the request ID: the next renewal is refused with ErrLeaseLost.
	if err := r.st.Tx(t.Context(), func(ctx context.Context, tx store.Txn) error {
		ri, err := loadReq(ctx, tx, reqRowID("req-1"))
		if err != nil {
			return err
		}
		ri.idx = &reqIndex{}
		return ri.save(ctx, tx)
	}); err != nil {
		t.Fatal(err)
	}
	s.keeperReady()
	eventually(t, "the renew sleep", func() bool { return s.sl.count(renewSleep) == 1 })
	r.clk.Advance(renewSleep)
	s.sl.release(t, renewSleep)
	var got result
	select {
	case got = <-res:
	case <-time.After(10 * time.Second):
		t.Fatal("Start did not return: the lost lease did not cancel the launch")
	}
	if got.run != nil || got.err == nil {
		t.Fatalf("Start = %v, %v, want an error", got.run, got.err)
	}
	if err, _ := launchErr.Load().(error); !errors.Is(err, context.Canceled) {
		t.Errorf("the launch context ended with %v, want it cancelled", err)
	}
	if n := len(s.rt.Starts()); n != 0 {
		t.Errorf("runtime starts = %d", n)
	}
	// The slot is not held twice: it is free for the next request.
	if _, err := r.q.AcquireSession(t.Context(), "111", "req-2"); err != nil {
		t.Errorf("the slot is still held after the failed launch: %v", err)
	}
	if r.holders() != 1 {
		t.Errorf("holders = %d, want just req-2", r.holders())
	}
}

func TestScheduler_ReleaseFailureIsReportedByErr(t *testing.T) { // COST-2
	t.Parallel()
	r := newRig(t, memStore, Config{})
	boom := errors.New("store down")
	var failing atomic.Bool
	ws := &txStore{Store: r.st, before: func(int) error {
		if failing.Load() {
			return boom
		}
		return nil
	}}
	q := quotaOver(t, ws, r.clk, r.src, &sleepLog{}, Config{})
	s := newSched(t, r, q, &fake.Runtime{}, nil)
	logs := capture(s)
	s.run()
	run, err := s.s.Start(t.Context(), req("req-1", "111"))
	if err != nil {
		t.Fatal(err)
	}
	failing.Store(true)
	run.Stop()
	waitDone(t, run)
	if !errors.Is(run.Err(), boom) {
		t.Errorf("Err = %v, want the release error", run.Err())
	}
	if out := logs.String(); !strings.Contains(out, "quota_release_failed") || !strings.Contains(out, "store down") {
		t.Errorf("the release failure was logged without its error: %s", out)
	}
}
