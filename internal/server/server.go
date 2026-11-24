// Copyright 2026 The Lightsout Authors
// SPDX-License-Identifier: Apache-2.0

// Package server is the serving lifecycle of the control plane (NFR-4, NFR-5): the HTTP server around the ingest
// handler, startup audit verification, the event loop and checkpoints, run and stopped together.
//
// Run verifies both audit chains against their checkpoints before it reports ready or starts the loop, and refuses
// to run on a mismatch. It then serves HTTP and runs the loop under one errgroup, writes checkpoints periodically,
// and on shutdown stops accepting requests, drains the loop and only then writes the final checkpoint, so the
// checkpoint covers everything the workers committed.
package server

import (
	"context"
	"errors"
	"fmt"
	"log/slog"
	"net"
	"net/http"
	"time"

	"golang.org/x/sync/errgroup"

	"github.com/elliott-davis/lightsout/internal/store"
	"github.com/elliott-davis/lightsout/internal/store/checkpoint"
)

// Config tunes the HTTP server and the lifecycle. Zero values mean the defaults noted. The ingest handler bounds
// body size and concurrency but not slow clients, so the connection timeouts here are what stop slowloris.
type Config struct {
	// Addr is the listen address. Required unless Deps.Listener is set.
	Addr string
	// ReadHeaderTimeout bounds reading request headers. Default 5 seconds.
	ReadHeaderTimeout time.Duration
	// ReadTimeout bounds reading the whole request, body included. Default 30 seconds.
	ReadTimeout time.Duration
	// WriteTimeout bounds writing the response. Default 30 seconds.
	WriteTimeout time.Duration
	// IdleTimeout bounds an idle keep-alive connection. Default 60 seconds.
	IdleTimeout time.Duration
	// MaxHeaderBytes bounds request headers. Default 64 KiB.
	MaxHeaderBytes int
	// ShutdownTimeout bounds the wait for in-flight requests on shutdown. Default 30 seconds.
	ShutdownTimeout time.Duration
	// CheckpointEvery is how often checkpoints are written while running. Default 1 minute.
	CheckpointEvery time.Duration
	// Bootstrap lets chains with entries but no checkpoint start (a deliberate operator action, see
	// [store.VerifyOptions]). Never a default.
	Bootstrap bool
}

// Defaults for [Config].
const (
	DefaultReadHeaderTimeout = 5 * time.Second
	DefaultReadTimeout       = 30 * time.Second
	DefaultWriteTimeout      = 30 * time.Second
	DefaultIdleTimeout       = 60 * time.Second
	DefaultMaxHeaderBytes    = 64 << 10
	DefaultShutdownTimeout   = 30 * time.Second
	DefaultCheckpointEvery   = time.Minute
)

// Runner is the event loop.
type Runner interface {
	Run(ctx context.Context) error
}

// Deps are the server's explicit dependencies. All but Listener are required.
type Deps struct {
	Store store.Store
	// Sink holds the external audit checkpoints.
	Sink checkpoint.Sink
	// Handler is the ingest handler. Build it with Readiness as its Readiness, so /readyz reflects this server.
	Handler http.Handler
	// Readiness is told when startup verification has passed.
	Readiness *Readiness
	Loop      Runner
	// Sleep waits d or until ctx is done (returning its error). Injected so tests never sleep.
	Sleep  func(ctx context.Context, d time.Duration) error
	Logger *slog.Logger
	// Listener, if set, is used instead of listening on Config.Addr.
	Listener net.Listener
}

// Server runs the control plane.
type Server struct {
	d    Deps
	cfg  Config
	http *http.Server
}

// New validates the wiring and builds the HTTP server.
func New(d Deps, cfg Config) (*Server, error) {
	switch {
	case d.Store == nil:
		return nil, errors.New("server: nil store")
	case d.Sink == nil:
		return nil, errors.New("server: nil checkpoint sink")
	case d.Handler == nil:
		return nil, errors.New("server: nil handler")
	case d.Readiness == nil:
		return nil, errors.New("server: nil readiness")
	case d.Loop == nil:
		return nil, errors.New("server: nil loop")
	case d.Sleep == nil:
		return nil, errors.New("server: nil sleep")
	case d.Logger == nil:
		return nil, errors.New("server: nil logger")
	case d.Listener == nil && cfg.Addr == "":
		return nil, errors.New("server: no listen address")
	case cfg.ReadHeaderTimeout < 0 || cfg.ReadTimeout < 0 || cfg.WriteTimeout < 0 || cfg.IdleTimeout < 0 ||
		cfg.MaxHeaderBytes < 0 || cfg.ShutdownTimeout < 0 || cfg.CheckpointEvery < 0:
		return nil, errors.New("server: negative configuration value")
	}
	def := func(v *time.Duration, d time.Duration) {
		if *v == 0 {
			*v = d
		}
	}
	def(&cfg.ReadHeaderTimeout, DefaultReadHeaderTimeout)
	def(&cfg.ReadTimeout, DefaultReadTimeout)
	def(&cfg.WriteTimeout, DefaultWriteTimeout)
	def(&cfg.IdleTimeout, DefaultIdleTimeout)
	def(&cfg.ShutdownTimeout, DefaultShutdownTimeout)
	def(&cfg.CheckpointEvery, DefaultCheckpointEvery)
	if cfg.MaxHeaderBytes == 0 {
		cfg.MaxHeaderBytes = DefaultMaxHeaderBytes
	}
	s := &Server{d: d, cfg: cfg}
	s.http = &http.Server{
		Addr:              cfg.Addr,
		Handler:           d.Handler,
		ReadHeaderTimeout: cfg.ReadHeaderTimeout,
		ReadTimeout:       cfg.ReadTimeout,
		WriteTimeout:      cfg.WriteTimeout,
		IdleTimeout:       cfg.IdleTimeout,
		MaxHeaderBytes:    cfg.MaxHeaderBytes,
		ErrorLog:          slog.NewLogLogger(d.Logger.Handler(), slog.LevelWarn),
	}
	return s, nil
}

// HTTPServer returns the configured http.Server, for inspection in tests.
func (s *Server) HTTPServer() *http.Server { return s.http }

// Run verifies the audit chains, serves and runs the loop until ctx is done or one of them fails, then shuts down
// gracefully. It returns nil on a clean stop.
//
// Order matters. Verification comes first: on a mismatch Run returns the error having opened no listener and
// started no worker, and the server never reports ready. On shutdown the HTTP server stops accepting and finishes
// in-flight requests, the loop drains, and only then is the final checkpoint written.
func (s *Server) Run(ctx context.Context) error {
	// Bootstrap applies to the startup verify and the baseline write only. Later checkpoints never re-baseline, so a
	// checkpoint lost after startup fails them with store.ErrNoCheckpoint instead of being silently accepted.
	startup := store.VerifyOptions{Bootstrap: s.cfg.Bootstrap}
	if err := store.VerifyChains(ctx, s.d.Store, s.d.Sink, startup); err != nil {
		return fmt.Errorf("verify audit chains at startup: %w", err)
	}
	// Without a baseline, the first audit entry on a fresh store would make every later checkpoint fail.
	if err := store.WriteCheckpoints(ctx, s.d.Store, s.d.Sink, startup); err != nil {
		return fmt.Errorf("write baseline audit checkpoint: %w", err)
	}
	opts := store.VerifyOptions{}
	ln := s.d.Listener
	if ln == nil {
		var err error
		if ln, err = (&net.ListenConfig{}).Listen(ctx, "tcp", s.cfg.Addr); err != nil {
			return fmt.Errorf("listen: %w", err)
		}
	}
	s.d.Readiness.Verified()

	// In-flight requests finish on shutdown rather than being cut by ctx.
	s.http.BaseContext = func(net.Listener) context.Context { return context.WithoutCancel(ctx) }

	g, gctx := errgroup.WithContext(ctx)
	g.Go(func() error {
		if err := s.http.Serve(ln); err != nil && !errors.Is(err, http.ErrServerClosed) {
			return fmt.Errorf("serve: %w", err)
		}
		return nil
	})
	g.Go(func() error {
		<-gctx.Done()
		sctx, cancel := context.WithTimeout(context.WithoutCancel(ctx), s.cfg.ShutdownTimeout)
		defer cancel()
		if err := s.http.Shutdown(sctx); err != nil {
			s.d.Logger.WarnContext(ctx, "http_shutdown_incomplete", "error_type", fmt.Sprintf("%T", err))
			_ = s.http.Close() // out of patience: cut the stragglers
		}
		return nil
	})
	g.Go(func() error {
		if err := s.d.Loop.Run(gctx); err != nil {
			return fmt.Errorf("event loop: %w", err)
		}
		return nil
	})
	g.Go(func() error {
		s.checkpointPeriodically(gctx, opts)
		return nil
	})
	runErr := g.Wait()

	// Everything has stopped: the HTTP server accepts nothing and the workers have drained, so this checkpoint covers
	// every entry they committed.
	cctx, cancel := context.WithTimeout(context.WithoutCancel(ctx), s.cfg.ShutdownTimeout)
	defer cancel()
	if err := store.WriteCheckpoints(cctx, s.d.Store, s.d.Sink, opts); err != nil {
		runErr = errors.Join(runErr, fmt.Errorf("final checkpoint: %w", err))
	}
	return runErr
}

func (s *Server) checkpointPeriodically(ctx context.Context, opts store.VerifyOptions) {
	for s.d.Sleep(ctx, s.cfg.CheckpointEvery) == nil {
		if err := store.WriteCheckpoints(ctx, s.d.Store, s.d.Sink, opts); err != nil && ctx.Err() == nil {
			// A failed checkpoint leaves the protected prefix where it was. It is not worth stopping the service for,
			// but an operator must see it.
			s.d.Logger.ErrorContext(ctx, "checkpoint_failed", "error", err)
		}
	}
}
