// Copyright 2026 The Lightsout Authors
// SPDX-License-Identifier: Apache-2.0

package server_test

import (
	"context"
	"errors"
	"io"
	"log/slog"
	"net"
	"net/http"
	"net/http/httptest"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/elliott-davis/lightsout/internal/api"
	"github.com/elliott-davis/lightsout/internal/audit"
	"github.com/elliott-davis/lightsout/internal/forge"
	"github.com/elliott-davis/lightsout/internal/forge/github"
	"github.com/elliott-davis/lightsout/internal/server"
	"github.com/elliott-davis/lightsout/internal/store"
	"github.com/elliott-davis/lightsout/internal/store/checkpoint"
	"github.com/elliott-davis/lightsout/internal/store/memstore"
	"github.com/elliott-davis/lightsout/internal/store/storetest"
)

// recordingSink wraps a sink and records the order of events shared with the fake loop.
type recordingSink struct {
	checkpoint.Sink
	events *eventLog
	saved  chan checkpoint.Checkpoint // every Save, for tests that wait for one
}

func (r *recordingSink) Save(ctx context.Context, c checkpoint.Checkpoint) error {
	r.events.add("save-" + c.Chain)
	err := r.Sink.Save(ctx, c)
	select {
	case r.saved <- c:
	default:
	}
	return err
}

type eventLog struct {
	mu sync.Mutex
	es []string
}

func (e *eventLog) add(s string) {
	e.mu.Lock()
	e.es = append(e.es, s)
	e.mu.Unlock()
}

func (e *eventLog) list() []string {
	e.mu.Lock()
	defer e.mu.Unlock()
	return append([]string(nil), e.es...)
}

// fakeLoop reports when it starts, and on cancel records that it drained after a short in-flight delay.
type fakeLoop struct {
	events  *eventLog
	started chan struct{}
	ready   func() error // called when the loop starts, to observe readiness at that moment
	atStart error
	drain   chan struct{} // if set, the loop waits for it after cancellation, like an in-flight item
}

func (f *fakeLoop) Run(ctx context.Context) error {
	if f.ready != nil {
		f.atStart = f.ready()
	}
	f.events.add("loop-start")
	close(f.started)
	<-ctx.Done()
	if f.drain != nil {
		<-f.drain
	}
	f.events.add("loop-drained")
	return nil
}

type fixture struct {
	t     *testing.T
	st    store.Store
	clock *storetest.Clock
	sink  *recordingSink
	files *checkpoint.File
	ev    *eventLog
	rd    *server.Readiness
	loop  *fakeLoop
	srv   *server.Server
	ln    net.Listener
	// handler, if set by mod, replaces the default /readyz mux.
	handler http.Handler
	sl      chan struct{} // wakes the checkpoint sleeper
	checks  atomic.Int32
}

func newFixture(t *testing.T, cfg server.Config, mod func(*fixture)) *fixture {
	t.Helper()
	f := &fixture{t: t, clock: storetest.NewClock(), ev: &eventLog{}, sl: make(chan struct{})}
	st, err := memstore.New(f.clock.Now)
	if err != nil {
		t.Fatal(err)
	}
	f.st = st
	if f.files, err = checkpoint.NewFile(t.TempDir()); err != nil {
		t.Fatal(err)
	}
	f.sink = &recordingSink{Sink: f.files, events: f.ev, saved: make(chan checkpoint.Checkpoint, 64)}
	f.rd, err = server.NewReadiness(func() time.Time { return f.clock.Now().UTC() }, 5*time.Second, func(context.Context) error {
		f.checks.Add(1)
		return nil
	})
	if err != nil {
		t.Fatal(err)
	}
	f.loop = &fakeLoop{events: f.ev, started: make(chan struct{})}
	f.loop.ready = func() error { return f.rd.Ready(context.Background()) }
	if mod != nil {
		mod(f)
	}
	if f.ln, err = (&net.ListenConfig{}).Listen(t.Context(), "tcp", "127.0.0.1:0"); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = f.ln.Close() })
	mux := http.NewServeMux()
	var handler http.Handler = mux
	if f.handler != nil {
		handler = f.handler
	}
	mux.HandleFunc("/readyz", func(w http.ResponseWriter, r *http.Request) {
		if rerr := f.rd.Ready(r.Context()); rerr != nil {
			w.WriteHeader(http.StatusServiceUnavailable)
			return
		}
		w.WriteHeader(http.StatusOK)
	})
	f.srv, err = server.New(server.Deps{
		Store: f.st, Sink: f.sink, Handler: handler, Readiness: f.rd, Loop: f.loop, Logger: slog.New(slog.DiscardHandler),
		Sleep: func(ctx context.Context, _ time.Duration) error {
			select {
			case <-f.sl:
				return nil
			case <-ctx.Done():
				return ctx.Err()
			}
		},
		Listener: f.ln,
	}, cfg)
	if err != nil {
		t.Fatal(err)
	}
	return f
}

func TestHTTPServer_TimeoutsAreSet_NFR5(t *testing.T) {
	t.Parallel()
	f := newFixture(t, server.Config{}, nil)
	s := f.srv.HTTPServer()
	for name, got := range map[string]time.Duration{
		"ReadHeaderTimeout": s.ReadHeaderTimeout, "ReadTimeout": s.ReadTimeout, "WriteTimeout": s.WriteTimeout, "IdleTimeout": s.IdleTimeout,
	} {
		if got <= 0 {
			t.Errorf("%s = %v, want a positive default (slow clients must not hold connections open)", name, got)
		}
	}
	if s.MaxHeaderBytes <= 0 || s.MaxHeaderBytes > 1<<20 {
		t.Errorf("MaxHeaderBytes = %d, want a bounded default", s.MaxHeaderBytes)
	}
	if s.ReadHeaderTimeout != server.DefaultReadHeaderTimeout || s.MaxHeaderBytes != server.DefaultMaxHeaderBytes {
		t.Errorf("defaults not applied: %v %d", s.ReadHeaderTimeout, s.MaxHeaderBytes)
	}

	f = newFixture(t, server.Config{ReadHeaderTimeout: time.Second, ReadTimeout: 2 * time.Second, WriteTimeout: 3 * time.Second, IdleTimeout: 4 * time.Second, MaxHeaderBytes: 1234}, nil)
	s = f.srv.HTTPServer()
	if s.ReadHeaderTimeout != time.Second || s.ReadTimeout != 2*time.Second || s.WriteTimeout != 3*time.Second || s.IdleTimeout != 4*time.Second || s.MaxHeaderBytes != 1234 {
		t.Errorf("explicit configuration not applied: %+v", s)
	}
}

func TestNew_RejectsBadWiring_NFR5(t *testing.T) {
	t.Parallel()
	f := newFixture(t, server.Config{}, nil)
	good := server.Deps{
		Store: f.st, Sink: f.sink, Handler: http.NewServeMux(), Readiness: f.rd, Loop: f.loop, Logger: slog.New(slog.DiscardHandler),
		Sleep: func(context.Context, time.Duration) error { return nil },
	}
	if _, err := server.New(good, server.Config{Addr: "127.0.0.1:0"}); err != nil {
		t.Fatal(err)
	}
	if _, err := server.New(good, server.Config{}); err == nil {
		t.Error("no address and no listener: want an error")
	}
	if _, err := server.New(good, server.Config{Addr: "x", ReadTimeout: -1}); err == nil {
		t.Error("negative timeout: want an error")
	}
	for name, mod := range map[string]func(*server.Deps){
		"store": func(d *server.Deps) { d.Store = nil }, "sink": func(d *server.Deps) { d.Sink = nil },
		"handler": func(d *server.Deps) { d.Handler = nil }, "readiness": func(d *server.Deps) { d.Readiness = nil },
		"loop": func(d *server.Deps) { d.Loop = nil }, "sleep": func(d *server.Deps) { d.Sleep = nil }, "logger": func(d *server.Deps) { d.Logger = nil },
	} {
		d := good
		mod(&d)
		if _, err := server.New(d, server.Config{Addr: "x"}); err == nil {
			t.Errorf("nil %s: want an error", name)
		}
	}
}

func TestReadiness_IsCachedOnTheInjectedClock_NFR5(t *testing.T) {
	t.Parallel()
	clock := storetest.NewClock()
	var calls int
	var failNext bool
	r, err := server.NewReadiness(func() time.Time { return clock.Now().UTC() }, 5*time.Second, func(context.Context) error {
		calls++
		if failNext {
			return errors.New("store down")
		}
		return nil
	})
	if err != nil {
		t.Fatal(err)
	}
	if err := r.Ready(t.Context()); !errors.Is(err, server.ErrNotVerified) || calls != 0 {
		t.Fatalf("before verification: err %v, check calls %d, want ErrNotVerified without touching the store", err, calls)
	}
	r.Verified()
	for range 100 { // a flood of unauthenticated probes
		if err := r.Ready(t.Context()); err != nil {
			t.Fatal(err)
		}
	}
	if calls != 1 {
		t.Fatalf("100 probes ran the check %d times, want 1", calls)
	}
	failNext = true
	clock.Advance(4 * time.Second)
	if err := r.Ready(t.Context()); err != nil || calls != 1 {
		t.Fatalf("within the TTL: err %v calls %d, want the cached success", err, calls)
	}
	clock.Advance(time.Second)
	if err := r.Ready(t.Context()); err == nil || calls != 2 {
		t.Fatalf("after the TTL: err %v calls %d, want a fresh failing check", err, calls)
	}
	for range 10 {
		_ = r.Ready(t.Context())
	}
	if calls != 2 {
		t.Fatalf("a cached failure re-ran the check (%d calls)", calls)
	}
	if _, err := server.NewReadiness(nil, time.Second, func(context.Context) error { return nil }); err == nil {
		t.Error("nil clock accepted")
	}
	if _, err := server.NewReadiness(clock.Now, 0, func(context.Context) error { return nil }); err == nil {
		t.Error("zero TTL accepted")
	}
}

func get(t *testing.T, url string) int {
	t.Helper()
	req, err := http.NewRequestWithContext(t.Context(), http.MethodGet, url, http.NoBody)
	if err != nil {
		t.Fatal(err)
	}
	resp, err := http.DefaultClient.Do(req)
	if err != nil {
		t.Fatal(err)
	}
	defer resp.Body.Close()
	_, _ = io.Copy(io.Discard, resp.Body)
	return resp.StatusCode
}

// A chain with entries and no checkpoint is refused unless the operator bootstraps. NFR-4.
func TestRun_ChainWithoutCheckpointIsRefused_NFR4(t *testing.T) {
	t.Parallel()
	f := newFixture(t, server.Config{}, nil)
	l, err := audit.New(f.st.Denials(), f.clock.Now)
	if err != nil {
		t.Fatal(err)
	}
	if _, err = l.Append(t.Context(), storetest.Record("seed")); err != nil {
		t.Fatal(err)
	}
	if err = f.srv.Run(t.Context()); !errors.Is(err, store.ErrNoCheckpoint) {
		t.Fatalf("Run = %v, want ErrNoCheckpoint", err)
	}
	if err = f.rd.Ready(t.Context()); !errors.Is(err, server.ErrNotVerified) {
		t.Fatalf("after a refused start: Ready = %v, want not ready", err)
	}
}

// Not ready before verification passes; verification precedes the loop; shutdown drains the loop before the final
// checkpoint is written. NFR-4, NFR-5.
func TestRun_VerifiesBeforeReadyAndCheckpointsAfterDrain_NFR4(t *testing.T) {
	t.Parallel()
	f := newFixture(t, server.Config{Bootstrap: true, ShutdownTimeout: 5 * time.Second}, func(f *fixture) { f.loop.drain = make(chan struct{}) })
	if err := f.rd.Ready(t.Context()); !errors.Is(err, server.ErrNotVerified) {
		t.Fatalf("before Run: Ready = %v, want ErrNotVerified", err)
	}
	l, err := audit.New(f.st.Denials(), f.clock.Now)
	if err != nil {
		t.Fatal(err)
	}
	if _, err = l.Append(t.Context(), storetest.Record("seed")); err != nil {
		t.Fatal(err)
	}
	ctx, cancel := context.WithCancel(t.Context())
	defer cancel()
	done := make(chan error, 1)
	go func() { done <- f.srv.Run(ctx) }()
	<-f.loop.started
	if f.loop.atStart != nil {
		t.Fatalf("readiness when the loop started: %v, want ready (verification comes first)", f.loop.atStart)
	}
	if code := get(t, "http://"+f.ln.Addr().String()+"/readyz"); code != http.StatusOK {
		t.Fatalf("/readyz = %d, want 200 once verified", code)
	}
	cancel()
	close(f.loop.drain) // the in-flight work finishes
	if err = <-done; err != nil {
		t.Fatalf("Run = %v, want nil on a clean stop", err)
	}
	got, want := f.ev.list(), []string{"save-decision", "save-denial", "loop-start", "loop-drained", "save-decision", "save-denial"}
	if len(got) != len(want) {
		t.Fatalf("events = %v, want %v (the baseline first, the final checkpoint only after the loop drained)", got, want)
	}
	for i := range want {
		if got[i] != want[i] {
			t.Fatalf("events = %v, want %v", got, want)
		}
	}
	cp, ok, err := f.files.Load(t.Context(), store.ChainDenial)
	if err != nil || !ok || cp.Seq != 1 {
		t.Fatalf("final denial checkpoint = %+v, %v, %v, want seq 1", cp, ok, err)
	}
}

func TestRun_VerificationMismatchRefusesToStart_NFR4(t *testing.T) {
	t.Parallel()
	f := newFixture(t, server.Config{}, nil)
	// A checkpoint ahead of the chain: the chain was truncated or rolled back.
	if err := f.files.Save(t.Context(), checkpoint.Checkpoint{Chain: store.ChainDecision, Seq: 5, Hash: audit.Hash{1}}); err != nil {
		t.Fatal(err)
	}
	err := f.srv.Run(t.Context())
	var ce *audit.ChainError
	if !errors.As(err, &ce) {
		t.Fatalf("Run = %v, want a chain verification error", err)
	}
	select {
	case <-f.loop.started:
		t.Fatal("the loop started although verification failed")
	default:
	}
	if err := f.rd.Ready(t.Context()); !errors.Is(err, server.ErrNotVerified) {
		t.Fatalf("Ready = %v, want not ready", err)
	}
	// Nothing is serving: the listener was never used.
	dialer := net.Dialer{Timeout: 100 * time.Millisecond}
	if conn, derr := dialer.DialContext(t.Context(), "tcp", f.ln.Addr().String()); derr == nil {
		// The kernel may accept into the backlog; the request must still go unanswered.
		_ = conn.SetDeadline(time.Now().Add(100 * time.Millisecond))
		_, _ = conn.Write([]byte("GET /readyz HTTP/1.0\r\n\r\n"))
		buf := make([]byte, 16)
		if n, _ := conn.Read(buf); n > 0 {
			t.Fatalf("a refused server answered: %q", buf[:n])
		}
		_ = conn.Close()
	}
}

func TestRun_PeriodicCheckpointsAdvance_NFR4(t *testing.T) {
	t.Parallel()
	f := newFixture(t, server.Config{Bootstrap: true}, nil)
	ctx, cancel := context.WithCancel(t.Context())
	defer cancel()
	done := make(chan error, 1)
	go func() { done <- f.srv.Run(ctx) }()
	<-f.loop.started
	l, err := audit.New(f.st.Denials(), f.clock.Now)
	if err != nil {
		t.Fatal(err)
	}
	if _, err = l.Append(t.Context(), storetest.Record("one")); err != nil {
		t.Fatal(err)
	}
	f.sl <- struct{}{}             // the checkpoint timer fires
	for cp := range f.sink.saved { // wait for the denial chain's checkpoint at seq 1
		if cp.Chain == store.ChainDenial && cp.Seq == 1 {
			break
		}
	}
	cancel()
	if err := <-done; err != nil {
		t.Fatal(err)
	}
}

// A probe's own cancellation must never be cached as "not ready": the check runs on a context of its own.
func TestReadiness_CancelledProbeDoesNotPoisonTheCache_NFR5(t *testing.T) {
	t.Parallel()
	clock := storetest.NewClock()
	var checkCtxErr error
	r, err := server.NewReadiness(func() time.Time { return clock.Now().UTC() }, time.Minute, func(ctx context.Context) error {
		checkCtxErr = ctx.Err()
		return ctx.Err()
	})
	if err != nil {
		t.Fatal(err)
	}
	r.Verified()
	cancelled, cancel := context.WithCancel(t.Context())
	cancel()
	_ = r.Ready(cancelled) // the probe disconnected
	if err := r.Ready(t.Context()); err != nil || checkCtxErr != nil {
		t.Fatalf("after a cancelled probe: Ready = %v (check saw ctx error %v), want ready", err, checkCtxErr)
	}
}

// One slow check does not hold other probes beyond their own contexts, and they share its single result.
func TestReadiness_SlowCheckDoesNotBlockProbesPastTheirContext_NFR5(t *testing.T) {
	t.Parallel()
	clock := storetest.NewClock()
	release, entered := make(chan struct{}), make(chan struct{}, 4)
	var calls atomic.Int32
	r, err := server.NewReadiness(func() time.Time { return clock.Now().UTC() }, time.Minute, func(context.Context) error {
		calls.Add(1)
		entered <- struct{}{}
		<-release
		return nil
	})
	if err != nil {
		t.Fatal(err)
	}
	r.Verified()
	ctxA, cancelA := context.WithCancel(t.Context())
	errA := make(chan error, 1)
	go func() { errA <- r.Ready(ctxA) }()
	<-entered
	ctxB, cancelB := context.WithCancel(t.Context())
	errB := make(chan error, 1)
	go func() { errB <- r.Ready(ctxB) }()
	cancelB() // B gives up while the check is still running
	if err := <-errB; !errors.Is(err, context.Canceled) {
		t.Fatalf("B = %v, want its own cancellation while the check runs", err)
	}
	errC := make(chan error, 1)
	go func() { errC <- r.Ready(t.Context()) }()
	close(release)
	if err := <-errA; err != nil {
		t.Fatalf("A = %v", err)
	}
	if err := <-errC; err != nil {
		t.Fatalf("C = %v", err)
	}
	cancelA()
	if calls.Load() != 1 {
		t.Fatalf("the check ran %d times for three probes, want 1", calls.Load())
	}
}

var _ api.Readiness = (*server.Readiness)(nil)

type allowAll struct{}

func (allowAll) Allowed(context.Context, string, string, string) (bool, error) { return true, nil }

type noSecrets struct{}

func (noSecrets) WebhookSecrets(context.Context, string) ([][]byte, error) {
	return [][]byte{[]byte("s")}, nil
}

// The real ingest handler under the server: /readyz is 503 until startup verification passed, then 200. NFR-4.
func TestRun_RealIngestHandlerReadyzFollowsVerification_NFR4(t *testing.T) {
	t.Parallel()
	f := newFixture(t, server.Config{}, func(f *fixture) {
		log, err := audit.New(f.st.Denials(), f.clock.Now)
		if err != nil {
			t.Fatal(err)
		}
		h, err := api.New(api.Deps{
			Logger: slog.New(slog.DiscardHandler), Receipts: api.StoreReceipts{Store: f.st}, Readiness: f.rd, Secrets: noSecrets{},
			Scope: allowAll{}, Audit: log, Identity: "factory-test", Version: "test",
			Parsers: map[string]forge.EventParser{"github": github.Parse},
		})
		if err != nil {
			t.Fatal(err)
		}
		f.handler = h
	})
	rec := httptest.NewRecorder()
	f.handler.ServeHTTP(rec, httptest.NewRequestWithContext(t.Context(), http.MethodGet, "/readyz", http.NoBody))
	if rec.Code != http.StatusServiceUnavailable {
		t.Fatalf("/readyz before verification = %d, want 503", rec.Code)
	}
	ctx, cancel := context.WithCancel(t.Context())
	defer cancel()
	done := make(chan error, 1)
	go func() { done <- f.srv.Run(ctx) }()
	<-f.loop.started
	if code := get(t, "http://"+f.ln.Addr().String()+"/readyz"); code != http.StatusOK {
		t.Fatalf("/readyz after verification = %d, want 200", code)
	}
	cancel()
	if err := <-done; err != nil {
		t.Fatal(err)
	}
}

// A fresh store without --bootstrap: the baseline checkpoint written at startup lets the first audit entry be
// checkpointed later. NFR-4.
func TestRun_FreshStoreWritesBaselineSoFirstEntryCheckpoints_NFR4(t *testing.T) {
	t.Parallel()
	f := newFixture(t, server.Config{}, nil)
	ctx, cancel := context.WithCancel(t.Context())
	defer cancel()
	done := make(chan error, 1)
	go func() { done <- f.srv.Run(ctx) }()
	<-f.loop.started
	if _, ok, err := f.files.Load(t.Context(), store.ChainDenial); err != nil || !ok {
		t.Fatalf("baseline denial checkpoint: ok = %v, err = %v", ok, err)
	}
	l, err := audit.New(f.st.Denials(), f.clock.Now)
	if err != nil {
		t.Fatal(err)
	}
	if _, err = l.Append(t.Context(), storetest.Record("one")); err != nil {
		t.Fatal(err)
	}
	f.sl <- struct{}{} // one periodic checkpoint
	for cp := range f.sink.saved {
		if cp.Chain == store.ChainDenial && cp.Seq == 1 {
			break
		}
	}
	cancel()
	if err = <-done; err != nil {
		t.Fatalf("Run = %v, want nil", err)
	}
	cp, ok, err := f.files.Load(t.Context(), store.ChainDenial)
	if err != nil || !ok || cp.Seq != 1 {
		t.Fatalf("denial checkpoint = %+v, %v, %v, want seq 1", cp, ok, err)
	}
}

// lossySink reports no checkpoints once lost is set, like a checkpoint file deleted after startup.
type lossySink struct {
	checkpoint.Sink
	lost atomic.Bool
}

func (s *lossySink) Load(ctx context.Context, chain string) (checkpoint.Checkpoint, bool, error) {
	if s.lost.Load() {
		return checkpoint.Checkpoint{}, false, nil
	}
	return s.Sink.Load(ctx, chain)
}

// Bootstrap applies to the startup verify only: a checkpoint lost afterwards is not silently re-baselined. NFR-4.
func TestRun_BootstrapAppliesOnlyAtStartup_NFR4(t *testing.T) {
	t.Parallel()
	var lossy *lossySink
	f := newFixture(t, server.Config{Bootstrap: true}, func(f *fixture) {
		lossy = &lossySink{Sink: f.sink.Sink}
		f.sink.Sink = lossy
	})
	l, err := audit.New(f.st.Denials(), f.clock.Now)
	if err != nil {
		t.Fatal(err)
	}
	if _, err = l.Append(t.Context(), storetest.Record("seed")); err != nil {
		t.Fatal(err)
	}
	ctx, cancel := context.WithCancel(t.Context())
	defer cancel()
	done := make(chan error, 1)
	go func() { done <- f.srv.Run(ctx) }()
	<-f.loop.started
	cp, ok, err := f.files.Load(t.Context(), store.ChainDenial)
	if err != nil || !ok || cp.Seq != 1 {
		t.Fatalf("baseline = %+v, %v, %v, want seq 1", cp, ok, err)
	}
	lossy.lost.Store(true)
	if _, err = l.Append(t.Context(), storetest.Record("later")); err != nil {
		t.Fatal(err)
	}
	cancel()
	if err = <-done; !errors.Is(err, store.ErrNoCheckpoint) {
		t.Fatalf("Run = %v, want ErrNoCheckpoint from the final checkpoint", err)
	}
	cp, ok, err = f.files.Load(t.Context(), store.ChainDenial)
	if err != nil || !ok || cp.Seq != 1 {
		t.Fatalf("checkpoint after the failed final write = %+v, %v, %v, want it unchanged at seq 1", cp, ok, err)
	}
}

type failingSaveSink struct{ checkpoint.Sink }

var errSaveFailed = errors.New("save failed")

func (failingSaveSink) Save(context.Context, checkpoint.Checkpoint) error { return errSaveFailed }

// A baseline that cannot be written stops the start: no listener use, no workers, never ready. NFR-4.
func TestRun_BaselineWriteFailureRefusesToStart_NFR4(t *testing.T) {
	t.Parallel()
	f := newFixture(t, server.Config{}, func(f *fixture) { f.sink.Sink = failingSaveSink{f.sink.Sink} })
	if err := f.srv.Run(t.Context()); !errors.Is(err, errSaveFailed) {
		t.Fatalf("Run = %v, want the save error", err)
	}
	select {
	case <-f.loop.started:
		t.Fatal("the loop started although the baseline write failed")
	default:
	}
	if err := f.rd.Ready(t.Context()); !errors.Is(err, server.ErrNotVerified) {
		t.Fatalf("Ready = %v, want not ready", err)
	}
	dialer := net.Dialer{Timeout: 100 * time.Millisecond}
	if conn, derr := dialer.DialContext(t.Context(), "tcp", f.ln.Addr().String()); derr == nil {
		_ = conn.SetDeadline(time.Now().Add(100 * time.Millisecond))
		_, _ = conn.Write([]byte("GET /readyz HTTP/1.0\r\n\r\n"))
		buf := make([]byte, 16)
		if n, _ := conn.Read(buf); n > 0 {
			t.Fatalf("a refused server answered: %q", buf[:n])
		}
		_ = conn.Close()
	}
}
