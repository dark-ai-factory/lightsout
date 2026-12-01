// Copyright 2026 The Lightsout Authors
// SPDX-License-Identifier: Apache-2.0

package dispatch_test

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"log/slog"
	"strings"
	"sync"
	"testing"
	"time"

	"golang.org/x/sync/errgroup"

	"github.com/elliott-davis/lightsout/internal/acceptance"
	"github.com/elliott-davis/lightsout/internal/acceptance/acceptancetest"
	"github.com/elliott-davis/lightsout/internal/acceptance/dispatch"
	"github.com/elliott-davis/lightsout/internal/holdout"
	"github.com/elliott-davis/lightsout/internal/loop"
)

const canary = "CANARY-PRIVATE-5c2e"

func job(run string, attempt int) acceptance.Job {
	return acceptance.Job{RunID: run, Attempt: attempt, Assignment: fmt.Sprintf("%s-asg-%d", run, attempt), Repo: "r1", Issue: 7}
}

// gateRunner blocks every job until it is released or its context ends, and records what ran.
type gateRunner struct {
	mu      sync.Mutex
	calls   map[string]int
	started chan acceptance.Job
	release chan struct{}
	done    chan acceptance.Job
	err     error
	// block makes a job wait for release or cancellation.
	block bool
}

func newGate(block bool) *gateRunner {
	return &gateRunner{calls: map[string]int{}, started: make(chan acceptance.Job, 16), release: make(chan struct{}), done: make(chan acceptance.Job, 16), block: block}
}

func (g *gateRunner) Run(ctx context.Context, j acceptance.Job) error {
	g.mu.Lock()
	g.calls[fmt.Sprintf("%s/%d", j.RunID, j.Attempt)]++
	g.mu.Unlock()
	g.started <- j
	defer func() { g.done <- j }()
	if g.block {
		select {
		case <-g.release:
		case <-ctx.Done():
			return acceptance.ErrHalted
		}
	}
	return g.err
}

func (g *gateRunner) count(run string, attempt int) int {
	g.mu.Lock()
	defer g.mu.Unlock()
	return g.calls[fmt.Sprintf("%s/%d", run, attempt)]
}

func (g *gateRunner) total() int {
	g.mu.Lock()
	defer g.mu.Unlock()
	n := 0
	for _, c := range g.calls {
		n += c
	}
	return n
}

// haltFake answers from a script, then from the sticky state.
type haltFake struct {
	mu     sync.Mutex
	halted bool
	err    error
	script []bool
	calls  int
	onCall map[int]chan struct{}
}

func (h *haltFake) HaltedNow(context.Context) (bool, error) {
	h.mu.Lock()
	defer h.mu.Unlock()
	h.calls++
	if ch, ok := h.onCall[h.calls]; ok {
		close(ch)
	}
	if len(h.script) > 0 {
		v := h.script[0]
		h.script = h.script[1:]
		return v, h.err
	}
	return h.halted, h.err
}

func (h *haltFake) set(halted bool, err error) {
	h.mu.Lock()
	defer h.mu.Unlock()
	h.halted, h.err = halted, err
}

type poolRig struct {
	t      *testing.T
	pool   *dispatch.Pool
	logs   *syncBuf
	cancel context.CancelFunc
	done   chan error
}

type syncBuf struct {
	mu  sync.Mutex
	buf bytes.Buffer
}

func (b *syncBuf) Write(p []byte) (int, error) {
	b.mu.Lock()
	defer b.mu.Unlock()
	return b.buf.Write(p)
}

func (b *syncBuf) String() string {
	b.mu.Lock()
	defer b.mu.Unlock()
	return b.buf.String()
}

func newPool(t *testing.T, r dispatch.Runner, h dispatch.Halt, cfg dispatch.Config) *poolRig {
	t.Helper()
	logs := &syncBuf{}
	p, err := dispatch.New(dispatch.Deps{Runner: r, Halt: h, Logger: slog.New(slog.NewJSONHandler(logs, nil))}, cfg)
	if err != nil {
		t.Fatal(err)
	}
	return &poolRig{t: t, pool: p, logs: logs}
}

// start runs the pool and waits until it accepts jobs.
func (r *poolRig) start() {
	r.t.Helper()
	ctx, cancel := context.WithCancel(r.t.Context())
	r.cancel = cancel
	r.done = make(chan error, 1)
	go func() { r.done <- r.pool.Run(ctx) }()
	select {
	case <-r.pool.Ready():
	case <-ctx.Done():
		r.t.Fatal("the pool did not start")
	}
}

// stop cancels the pool and waits for Run to return.
func (r *poolRig) stop() {
	r.t.Helper()
	r.cancel()
	if err := <-r.done; err != nil {
		r.t.Errorf("Run = %v", err)
	}
}

func asDeferred(t *testing.T, err error) *loop.RetryError {
	t.Helper()
	var re *loop.RetryError
	if !errors.As(err, &re) || !re.Deferred {
		t.Fatalf("error = %v, want a deferred RetryError", err)
	}
	return re
}

func TestPool_IdempotentByRunAndAttempt(t *testing.T) { // PIP-3
	t.Parallel()
	g := newGate(true)
	r := newPool(t, g, &haltFake{}, dispatch.Config{Workers: 1, Queue: 4})
	r.start()
	a, b, c := job("run-1", 1), job("run-2", 1), job("run-1", 2) // c is another attempt of a's run: a different job
	if err := r.pool.Dispatch(t.Context(), a); err != nil {
		t.Fatal(err)
	}
	if err := r.pool.Dispatch(t.Context(), b); err != nil {
		t.Fatal(err)
	}
	if err := r.pool.Dispatch(t.Context(), c); err != nil {
		t.Fatal(err)
	}
	// a is in flight and b and c are queued: all are idempotent.
	for range 3 {
		if err := r.pool.Dispatch(t.Context(), a); err != nil {
			t.Fatalf("redispatch of a: %v", err)
		}
		if err := r.pool.Dispatch(t.Context(), b); err != nil {
			t.Fatalf("redispatch of b: %v", err)
		}
		if err := r.pool.Dispatch(t.Context(), c); err != nil {
			t.Fatalf("redispatch of c: %v", err)
		}
	}
	close(g.release)
	// Wait for a and b to finish, then another attempt of the same run is a new job.
	seen := map[string]bool{}
	for len(seen) < 3 {
		j := <-g.done
		seen[fmt.Sprintf("%s/%d", j.RunID, j.Attempt)] = true
	}
	r.stop()
	if g.count("run-1", 1) != 1 || g.count("run-2", 1) != 1 || g.count("run-1", 2) != 1 {
		t.Errorf("ran %d, %d and %d times, want once each", g.count("run-1", 1), g.count("run-2", 1), g.count("run-1", 2))
	}
}

func TestPool_DispatchWhileHaltedDefers(t *testing.T) { // SEC-6
	t.Parallel()
	g := newGate(false)
	h := &haltFake{halted: true}
	r := newPool(t, g, h, dispatch.Config{Workers: 1, Queue: 4})
	r.start()
	h.set(true, nil)
	err := r.pool.Dispatch(t.Context(), job("run-1", 1))
	_ = asDeferred(t, err)
	if !errors.Is(err, loop.ErrHalted) {
		t.Errorf("error = %v, want ErrHalted", err)
	}
	h.set(false, errors.New("the halt row cannot be read"))
	err = r.pool.Dispatch(t.Context(), job("run-1", 1))
	_ = asDeferred(t, err)
	if !errors.Is(err, loop.ErrHalted) {
		t.Errorf("error = %v, want ErrHalted when the halt state is unreadable", err)
	}
	r.stop()
	if g.total() != 0 {
		t.Errorf("%d jobs ran while halted", g.total())
	}
}

func TestPool_WorkerDropsJobAfterHalt(t *testing.T) { // SEC-6
	t.Parallel()
	g := newGate(false)
	recheck := make(chan struct{})
	// Every call so far was a probe by start (false). The halt flips after Dispatch checked and before the worker starts.
	h := &haltFake{onCall: map[int]chan struct{}{}}
	r := newPool(t, g, h, dispatch.Config{Workers: 1, Queue: 4})
	r.start()
	h.mu.Lock()
	h.script = []bool{false, true} // Dispatch sees running, the worker's re-check sees the halt
	h.onCall[h.calls+2] = recheck
	h.mu.Unlock()
	if err := r.pool.Dispatch(t.Context(), job("run-1", 1)); err != nil {
		t.Fatal(err)
	}
	<-recheck
	r.stop()
	if g.count("run-1", 1) != 0 {
		t.Error("the job ran after the halt")
	}
	if !strings.Contains(r.logs.String(), "acceptance_job_dropped") {
		t.Errorf("the drop was not logged:\n%s", r.logs.String())
	}
}

// blockingDriver blocks until its context ends, then reports a pass (a driver that ignores the cancellation).
func blockingDriver(entered chan<- struct{}) acceptance.Driver {
	return driverFunc(func(ctx context.Context, in acceptance.DriverInput, _ *holdout.Reader) (acceptance.Report, error) {
		entered <- struct{}{}
		<-ctx.Done()
		var rep acceptance.Report
		for _, b := range in.Bindings {
			rep.Scenarios = append(rep.Scenarios, acceptance.ScenarioReport{ScenarioID: b.ScenarioID, Passed: true})
		}
		return rep, nil
	})
}

type driverFunc func(ctx context.Context, in acceptance.DriverInput, rd *holdout.Reader) (acceptance.Report, error)

func (f driverFunc) Run(ctx context.Context, in acceptance.DriverInput, rd *holdout.Reader) (acceptance.Report, acceptance.Cleanup, error) {
	rep, err := f(ctx, in, rd)
	return rep, nil, err
}

// recordingRunner forwards to a runner and keeps what it returned.
type recordingRunner struct {
	inner dispatch.Runner
	errs  chan error
}

func (r recordingRunner) Run(ctx context.Context, j acceptance.Job) error {
	err := r.inner.Run(ctx, j)
	r.errs <- err
	return err
}

func TestPool_FenceCancelsInFlightAndDropsQueued(t *testing.T) { // SEC-6
	t.Parallel()
	ho := acceptancetest.New(t, "r1", 7, holdout.Bundle{
		Scenarios: []holdout.Binding{{ScenarioID: "s1", Layer: "l", Entry: "entry-" + canary}},
		Files:     []holdout.File{{Path: "tests/a_test.go", Mode: 0o644, Kind: holdout.KindTest, Bytes: []byte("package t // " + canary)}},
	})
	pins := func(run string) acceptancetest.Pins {
		return acceptancetest.Pins{RunID: run, SwitchKey: "k", CandidateSHA: strings.Repeat("a", 40), ArtifactDigest: "sha256:" + strings.Repeat("b", 64), SwitchConfigDigest: "sha256:" + strings.Repeat("c", 64)}
	}
	a, b := ho.Grant(pins("run-a"), 1), ho.Grant(pins("run-b"), 1)
	entered := make(chan struct{}, 2)
	wake := &acceptancetest.Waker{}
	halt := &acceptancetest.Running{}
	rn, err := acceptance.NewRunner(acceptance.RunnerDeps{
		Store: ho.Store, Driver: blockingDriver(entered), Waker: wake, Credentials: ho.Credentials(), Halt: halt, Clock: ho.Now,
		Logger: slog.New(slog.DiscardHandler),
	})
	if err != nil {
		t.Fatal(err)
	}
	rec := recordingRunner{inner: rn, errs: make(chan error, 4)}
	r := newPool(t, rec, halt, dispatch.Config{Workers: 1, Queue: 4})
	r.start()
	if err = r.pool.Dispatch(t.Context(), a); err != nil {
		t.Fatal(err)
	}
	if err = r.pool.Dispatch(t.Context(), b); err != nil {
		t.Fatal(err)
	}
	<-entered // a is in the driver; b waits in the queue
	if err = r.pool.Fence(t.Context()); err != nil {
		t.Fatal(err)
	}
	if err = r.pool.Fence(t.Context()); err != nil {
		t.Fatalf("a second fence: %v", err)
	}
	if err = <-rec.errs; !errors.Is(err, acceptance.ErrHalted) {
		t.Fatalf("the cancelled run returned %v, want ErrHalted", err)
	}
	r.stop()
	ra, rb := ho.Result("run-a"), ho.Result("run-b")
	if ra.Final || !ra.Attempts[0].Opened || ra.Attempts[0].Recorded || ra.Attempts[0].Released != holdout.ReleaseFenced {
		t.Errorf("run-a = %+v, want an opened attempt released fenced with nothing recorded", ra.Attempts)
	}
	if rb.Final || rb.Attempts[0].Opened {
		t.Errorf("run-b = %+v, want an attempt that never opened", rb.Attempts)
	}
	if wake.Wakes() != 1 {
		t.Errorf("%d wakes after a fence, want 1 (the in-flight run's release)", wake.Wakes())
	}
	if !strings.Contains(r.logs.String(), "acceptance_dispatch_fenced") {
		t.Errorf("the fence was not logged:\n%s", r.logs.String())
	}
}

func TestPool_NeverRedispatchesOnOutcomeUncertain(t *testing.T) { // P6
	t.Parallel()
	g := newGate(false)
	g.err = fmt.Errorf("record: %w", acceptance.ErrOutcomeUncertain)
	r := newPool(t, g, &haltFake{}, dispatch.Config{Workers: 1, Queue: 4})
	r.start()
	if err := r.pool.Dispatch(t.Context(), job("run-1", 1)); err != nil {
		t.Fatal(err)
	}
	<-g.done
	r.stop()
	if g.count("run-1", 1) != 1 {
		t.Errorf("ran %d times, want once: an uncertain outcome is never retried", g.count("run-1", 1))
	}
	if !strings.Contains(r.logs.String(), `"class":"outcome-uncertain"`) {
		t.Errorf("class not logged:\n%s", r.logs.String())
	}
}

func TestPool_ClassesStoreHaltRefusalHalted(t *testing.T) { // PIP-3, SEC-6
	t.Parallel()
	tests := []struct {
		name string
		err  error
	}{
		{"halt", errors.Join(acceptance.ErrHalted, holdout.ErrHalted)},
		{"halt wins over denial", errors.Join(acceptance.ErrHalted, holdout.ErrHalted, holdout.ErrDenied)},
	}
	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			g := newGate(false)
			g.err = tc.err
			r := newPool(t, g, &haltFake{}, dispatch.Config{Workers: 1, Queue: 4})
			r.start()
			if err := r.pool.Dispatch(t.Context(), job("run-1", 1)); err != nil {
				t.Fatal(err)
			}
			<-g.done
			r.stop()
			logs := r.logs.String()
			if !strings.Contains(logs, `"class":"halted"`) {
				t.Errorf("class halted not logged:\n%s", logs)
			}
			if strings.Contains(logs, `"class":"denied"`) {
				t.Errorf("class denied logged:\n%s", logs)
			}
		})
	}
}

func TestPool_LogsStaticMessagesOnly(t *testing.T) { // SEC-11
	t.Parallel()
	g := newGate(false)
	g.err = fmt.Errorf("the suite failed at tests/%s_test.go", canary)
	r := newPool(t, g, &haltFake{}, dispatch.Config{Workers: 1, Queue: 4})
	r.start()
	if err := r.pool.Dispatch(t.Context(), job("run-1", 1)); err != nil {
		t.Fatal(err)
	}
	<-g.done
	r.stop()
	logs := r.logs.String()
	if strings.Contains(logs, canary) {
		t.Errorf("the log holds error text:\n%s", logs)
	}
	for line := range strings.SplitSeq(strings.TrimSpace(logs), "\n") {
		var rec map[string]any
		if err := json.Unmarshal([]byte(line), &rec); err != nil {
			t.Fatal(err)
		}
		if msg, _ := rec["msg"].(string); !strings.HasPrefix(msg, "acceptance_") {
			t.Errorf("message %q is not a static acceptance_ message", msg)
		}
		if rec["msg"] == "acceptance_run_failed" {
			for k := range rec {
				switch k {
				case "time", "level", "msg", "run_id", "attempt", "class":
				default:
					t.Errorf("unexpected attribute %q on acceptance_run_failed", k)
				}
			}
			if rec["class"] != "other" {
				t.Errorf("class = %v, want other", rec["class"])
			}
		}
	}
}

func TestPool_AdmitReflectsCapacityAndHalt(t *testing.T) { // P6
	t.Parallel()
	g := newGate(true)
	h := &haltFake{}
	r := newPool(t, g, h, dispatch.Config{Workers: 2, Queue: 4})
	if _, err := r.pool.Admit(t.Context()); !errors.Is(err, dispatch.ErrBusy) || !errors.Is(err, dispatch.ErrClosed) {
		t.Fatalf("Admit before Run = %v, want ErrBusy", err)
	}
	r.start()
	release, err := r.pool.Admit(t.Context())
	if err != nil {
		t.Fatalf("Admit on an idle pool: %v", err)
	}
	err = r.pool.Dispatch(t.Context(), job("run-1", 1))
	if err != nil {
		t.Fatal(err)
	}
	release() // the admitting pass ends after its dispatch
	release2, err := r.pool.Admit(t.Context())
	if err != nil {
		t.Errorf("one of two workers is taken: %v", err)
	}
	release2()
	if err := r.pool.Dispatch(t.Context(), job("run-2", 1)); err != nil {
		t.Fatal(err)
	}
	if _, err := r.pool.Admit(t.Context()); !errors.Is(err, dispatch.ErrBusy) {
		t.Errorf("Admit with every worker taken = %v, want ErrBusy", err)
	}
	// A third job queues behind them (no reservation): still busy.
	if err := r.pool.Dispatch(t.Context(), job("run-3", 1)); err != nil {
		t.Fatal(err)
	}
	if _, err := r.pool.Admit(t.Context()); !errors.Is(err, dispatch.ErrBusy) {
		t.Errorf("Admit with a queue = %v, want ErrBusy", err)
	}
	h.set(true, nil)
	if _, err := r.pool.Admit(t.Context()); !errors.Is(err, dispatch.ErrBusy) || !errors.Is(err, loop.ErrHalted) {
		t.Errorf("Admit while halted = %v, want ErrBusy wrapping ErrHalted", err)
	}
	h.set(false, errors.New("the halt row cannot be read"))
	if _, err := r.pool.Admit(t.Context()); !errors.Is(err, dispatch.ErrBusy) {
		t.Errorf("Admit with an unreadable halt state = %v, want ErrBusy", err)
	}
	h.set(false, nil)
	r.stop()
	if _, err := r.pool.Admit(t.Context()); !errors.Is(err, dispatch.ErrBusy) {
		t.Errorf("Admit after Run returned = %v, want ErrBusy", err)
	}
}

func TestPool_ClosedAndFullAreDeferred(t *testing.T) { // P6
	t.Parallel()
	g := newGate(true)
	r := newPool(t, g, &haltFake{}, dispatch.Config{Workers: 1, Queue: 1, RetryAfter: 7 * time.Second})
	re := asDeferred(t, r.pool.Dispatch(t.Context(), job("run-1", 1)))
	if !errors.Is(re, dispatch.ErrClosed) || re.After != 7*time.Second {
		t.Errorf("closed: %+v", re)
	}
	r.start()
	if err := r.pool.Dispatch(t.Context(), job("run-1", 1)); err != nil {
		t.Fatal(err)
	}
	<-g.started // run-1 holds the only worker
	if err := r.pool.Dispatch(t.Context(), job("run-2", 1)); err != nil {
		t.Fatalf("one queued job: %v", err)
	}
	err := r.pool.Dispatch(t.Context(), job("run-3", 1))
	re = asDeferred(t, err)
	if !errors.Is(err, dispatch.ErrQueueFull) || re.After != 7*time.Second {
		t.Errorf("full: %+v", re)
	}
	r.stop()
}

func TestPool_RunReturnsOnCancel(t *testing.T) {
	t.Parallel()
	g := newGate(true)
	r := newPool(t, g, &haltFake{}, dispatch.Config{Workers: 2, Queue: 2})
	r.start()
	if err := r.pool.Dispatch(t.Context(), job("run-1", 1)); err != nil {
		t.Fatal(err)
	}
	<-g.started // the job is in flight and only ends with the cancellation
	if err := r.pool.Run(t.Context()); err == nil {
		t.Error("a second Run was accepted")
	}
	var eg errgroup.Group
	eg.Go(func() error { r.stop(); return nil })
	if err := eg.Wait(); err != nil {
		t.Fatal(err)
	}
	_ = asDeferred(t, r.pool.Dispatch(t.Context(), job("run-1", 1)))
}

func TestNew_RejectsBadDeps(t *testing.T) {
	t.Parallel()
	g := newGate(false)
	good := dispatch.Deps{Runner: g, Halt: &haltFake{}, Logger: slog.New(slog.DiscardHandler)}
	if _, err := dispatch.New(good, dispatch.Config{}); err != nil {
		t.Fatal(err)
	}
	for name, mut := range map[string]func(*dispatch.Deps){
		"runner": func(d *dispatch.Deps) { d.Runner = nil }, "halt": func(d *dispatch.Deps) { d.Halt = nil }, "logger": func(d *dispatch.Deps) { d.Logger = nil },
	} {
		d := good
		mut(&d)
		if _, err := dispatch.New(d, dispatch.Config{}); err == nil {
			t.Errorf("%s: accepted", name)
		}
	}
	if _, err := dispatch.New(good, dispatch.Config{Workers: -1}); err == nil {
		t.Error("negative workers accepted")
	}
}

// fakeClock is a manual clock.
type fakeClock struct {
	mu  sync.Mutex
	now time.Time
}

func (c *fakeClock) Now() time.Time {
	c.mu.Lock()
	defer c.mu.Unlock()
	return c.now
}

func (c *fakeClock) advance(d time.Duration) {
	c.mu.Lock()
	defer c.mu.Unlock()
	c.now = c.now.Add(d)
}

func newReservingPool(t *testing.T, workers int) (*poolRig, *gateRunner, *fakeClock) {
	t.Helper()
	g := newGate(true)
	clk := &fakeClock{now: time.Date(2026, 11, 30, 12, 0, 0, 0, time.UTC)}
	logs := &syncBuf{}
	p, err := dispatch.New(dispatch.Deps{Runner: g, Halt: &haltFake{}, Logger: slog.New(slog.NewJSONHandler(logs, nil)), Clock: clk.Now},
		dispatch.Config{Workers: workers, Queue: 8, ReserveTTL: time.Minute})
	if err != nil {
		t.Fatal(err)
	}
	r := &poolRig{t: t, pool: p, logs: logs}
	r.start()
	t.Cleanup(r.stop)
	return r, g, clk
}

func TestPool_ConcurrentAdmitsDoNotOversubscribe(t *testing.T) { // P6
	t.Parallel()
	r, _, _ := newReservingPool(t, 2)
	errs := make([]error, 4)
	var wg sync.WaitGroup
	for i := range errs {
		wg.Add(1)
		go func() {
			defer wg.Done()
			_, errs[i] = r.pool.Admit(t.Context())
		}()
	}
	wg.Wait()
	ok, busy := 0, 0
	for _, err := range errs {
		switch {
		case err == nil:
			ok++
		case errors.Is(err, dispatch.ErrBusy):
			busy++
		default:
			t.Errorf("Admit = %v", err)
		}
	}
	if ok != 2 || busy != 2 {
		t.Errorf("%d admitted and %d busy, want 2 and 2", ok, busy)
	}
}

func TestPool_UnusedReservationExpires(t *testing.T) { // P6
	t.Parallel()
	r, _, clk := newReservingPool(t, 1)
	stale, err := r.pool.Admit(t.Context())
	if err != nil {
		t.Fatal(err)
	}
	_, err = r.pool.Admit(t.Context())
	if !errors.Is(err, dispatch.ErrBusy) {
		t.Fatalf("second Admit = %v, want ErrBusy", err)
	}
	clk.advance(time.Minute)
	fresh, err := r.pool.Admit(t.Context())
	if err != nil {
		t.Fatalf("Admit after the TTL = %v, want the slot freed", err)
	}
	stale() // a release after expiry must not free the new holder's slot
	if _, err := r.pool.Admit(t.Context()); !errors.Is(err, dispatch.ErrBusy) {
		t.Errorf("Admit after a stale release = %v, want ErrBusy", err)
	}
	fresh()
}

func TestPool_ReleaseFreesTheSlot(t *testing.T) { // P6, PIP-3
	t.Parallel()
	r, _, _ := newReservingPool(t, 1)
	release, err := r.pool.Admit(t.Context())
	if err != nil {
		t.Fatal(err)
	}
	_, err = r.pool.Admit(t.Context())
	if !errors.Is(err, dispatch.ErrBusy) {
		t.Fatalf("second Admit = %v, want ErrBusy", err)
	}
	release()
	release2, err := r.pool.Admit(t.Context())
	if err != nil {
		t.Fatalf("Admit after release = %v, want the slot freed at once", err)
	}
	release2()
}

func TestPool_DoubleReleaseDoesNotFreeAnotherSlot(t *testing.T) { // P6, PIP-3
	t.Parallel()
	r, _, _ := newReservingPool(t, 2)
	first, err := r.pool.Admit(t.Context())
	if err != nil {
		t.Fatal(err)
	}
	second, err := r.pool.Admit(t.Context())
	if err != nil {
		t.Fatal(err)
	}
	first()
	first() // a no-op: it must not release second's slot
	third, err := r.pool.Admit(t.Context())
	if err != nil {
		t.Fatalf("Admit with one free slot = %v", err)
	}
	if _, err := r.pool.Admit(t.Context()); !errors.Is(err, dispatch.ErrBusy) {
		t.Errorf("Admit with second and third held = %v, want ErrBusy", err)
	}
	second()
	third()
}

func TestPool_DispatchKeepsOtherReservations(t *testing.T) { // P6, PIP-3
	t.Parallel()
	r, g, _ := newReservingPool(t, 2)
	rel1, err := r.pool.Admit(t.Context())
	if err != nil {
		t.Fatal(err)
	}
	rel2, err := r.pool.Admit(t.Context())
	if err != nil {
		t.Fatal(err)
	}
	err = r.pool.Dispatch(t.Context(), job("run-1", 1))
	if err != nil {
		t.Fatal(err)
	}
	<-g.started // job1 is in flight; both reservations are still held
	_, err = r.pool.Admit(t.Context())
	if !errors.Is(err, dispatch.ErrBusy) {
		t.Errorf("Admit with a job in flight and two reservations = %v, want ErrBusy", err)
	}
	rel1()
	rel2()
	// job1 still counts through inflight, so one slot is free.
	rel3, err := r.pool.Admit(t.Context())
	if err != nil {
		t.Fatalf("Admit after both releases = %v", err)
	}
	if _, err := r.pool.Admit(t.Context()); !errors.Is(err, dispatch.ErrBusy) {
		t.Errorf("Admit with job1 in flight and one reservation = %v, want ErrBusy", err)
	}
	rel3()
}

func TestPool_FenceClearsReservations(t *testing.T) { // SEC-6, P6
	t.Parallel()
	r, _, _ := newReservingPool(t, 1)
	release, err := r.pool.Admit(t.Context())
	if err != nil {
		t.Fatal(err)
	}
	err = r.pool.Fence(t.Context())
	if err != nil {
		t.Fatal(err)
	}
	next, err := r.pool.Admit(t.Context())
	if err != nil {
		t.Fatalf("Admit after a fence = %v, want the reservation cleared", err)
	}
	release() // a late release of a cleared reservation is a no-op and must not free next's slot
	if _, err := r.pool.Admit(t.Context()); !errors.Is(err, dispatch.ErrBusy) {
		t.Errorf("Admit after a stale release = %v, want ErrBusy", err)
	}
	next()
}

func TestPool_UnreservedDispatchIsStillQueued(t *testing.T) { // P6
	t.Parallel()
	r, g, _ := newReservingPool(t, 1)
	// An adopted unopened attempt: its grant already exists, so there is no reservation to consume.
	if err := r.pool.Dispatch(t.Context(), job("run-1", 1)); err != nil {
		t.Fatal(err)
	}
	select {
	case got := <-g.started:
		if got.RunID != "run-1" {
			t.Errorf("ran %s", got.RunID)
		}
	case <-t.Context().Done():
		t.Fatal("the job did not run")
	}
}

// setClock is a settable clock.
type setClock struct {
	mu sync.Mutex
	t  time.Time
}

func (c *setClock) now() time.Time {
	c.mu.Lock()
	defer c.mu.Unlock()
	return c.t
}

func (c *setClock) set(t time.Time) {
	c.mu.Lock()
	defer c.mu.Unlock()
	c.t = t
}

// funcRunner runs fn for every job.
type funcRunner func(ctx context.Context, j acceptance.Job) error

func (f funcRunner) Run(ctx context.Context, j acceptance.Job) error { return f(ctx, j) }

func TestPool_RecordedSince(t *testing.T) { // P6
	t.Parallel()
	t0 := time.Date(2026, 11, 30, 12, 0, 0, 0, time.UTC)
	since := t0.Add(time.Hour)
	tests := map[string]struct {
		run  func(c *setClock, entered, release chan struct{}) error
		want bool
	}{
		"a nil runner started after since": {run: func(*setClock, chan struct{}, chan struct{}) error { return nil }, want: true},
		"a job that started before since": {run: func(c *setClock, entered, release chan struct{}) error {
			close(entered)
			<-release
			c.set(since.Add(time.Minute))
			return nil
		}, want: false},
		"a driver failure":       {run: func(*setClock, chan struct{}, chan struct{}) error { return acceptance.ErrDriver }, want: false},
		"a released unavailable": {run: func(*setClock, chan struct{}, chan struct{}) error { return acceptance.ErrDriverUnavailable }, want: false},
		"a joined record error": {run: func(*setClock, chan struct{}, chan struct{}) error {
			return errors.Join(acceptance.ErrDriverUnavailable, errors.New("record failed"))
		}, want: false},
	}
	for name, tc := range tests {
		t.Run(name, func(t *testing.T) {
			t.Parallel()
			clock := &setClock{t: t0}
			if tc.want {
				clock.set(since.Add(time.Minute))
			}
			entered, release, finished := make(chan struct{}), make(chan struct{}), make(chan struct{})
			runner := funcRunner(func(_ context.Context, _ acceptance.Job) error {
				defer close(finished)
				return tc.run(clock, entered, release)
			})
			p, err := dispatch.New(dispatch.Deps{Runner: runner, Halt: &haltFake{}, Logger: slog.New(slog.NewJSONHandler(&syncBuf{}, nil)), Clock: clock.now}, dispatch.Config{Workers: 1, Queue: 2})
			if err != nil {
				t.Fatal(err)
			}
			ctx, cancel := context.WithCancel(t.Context())
			done := make(chan error, 1)
			go func() { done <- p.Run(ctx) }()
			<-p.Ready()
			if got, rerr := p.RecordedSince(ctx, since); rerr != nil || got {
				t.Fatalf("before any job: RecordedSince = %v, %v; want false", got, rerr)
			}
			if derr := p.Dispatch(ctx, job("run-1", 1)); derr != nil {
				t.Fatal(derr)
			}
			if name == "a job that started before since" {
				<-entered
				close(release)
			}
			<-finished
			// Run returns after every worker has finished its job, so the start is recorded by then.
			cancel()
			if runErr := <-done; runErr != nil {
				t.Errorf("Run = %v", runErr)
			}
			got, err := p.RecordedSince(t.Context(), since)
			if err != nil {
				t.Fatal(err)
			}
			if got != tc.want {
				t.Errorf("RecordedSince = %v, want %v", got, tc.want)
			}
		})
	}
}
