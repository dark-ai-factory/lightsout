// Copyright 2026 The Lightsout Authors
// SPDX-License-Identifier: Apache-2.0

package runtime_test

import (
	"context"
	"errors"
	"sync/atomic"
	"testing"

	"github.com/elliott-davis/lightsout/internal/runtime"
	"github.com/elliott-davis/lightsout/internal/runtime/fake"
)

func TestSession_StopRetryKeepsFailClosedReason(t *testing.T) { // AGT-6
	t.Parallel()
	boom := errors.New("kubelet gone")
	var calls atomic.Int32
	rt := &fake.Runtime{StopHook: func(context.Context) error {
		if calls.Add(1) == 1 {
			return boom
		}
		return nil
	}}
	e := newEnv(t, envOpts{rt: rt})
	s := e.startCoder(t)
	emit(t, e.rt, s.ID(), runtime.Event{Kind: "network", Target: "t", Outcome: "ok"})
	if err := s.Pump(t.Context()); !errors.Is(err, runtime.ErrMalformedEvent) || !errors.Is(err, boom) {
		t.Fatalf("Pump = %v, want the malformed event joined with the stop error", err)
	}
	if err := s.Stop(t.Context()); err != nil {
		t.Fatalf("Stop = %v", err)
	}
	stopped := byTarget(e.entries(t), "session-stopped")
	if len(stopped) != 2 || stopped[0].Outcome != "error" || stopped[1].Outcome != "ok" {
		t.Fatalf("stopped = %v", stopped)
	}
	if got := stopped[1].Attrs["reason"]; got != "malformed-event" {
		t.Errorf("ok entry reason = %q, want malformed-event", got)
	}
}

func TestSession_FailClosedAfterFailedRequestedStopKeepsFailClosedReason(t *testing.T) { // AGT-6
	t.Parallel()
	boom := errors.New("kubelet gone")
	var calls atomic.Int32
	rt := &fake.Runtime{StopHook: func(context.Context) error {
		if calls.Add(1) == 1 {
			return boom
		}
		return nil
	}}
	e := newEnv(t, envOpts{rt: rt})
	s := e.startCoder(t)
	emit(t, e.rt, s.ID(), runtime.Event{Kind: "network", Target: "t", Outcome: "ok"})
	if err := s.Stop(t.Context()); !errors.Is(err, boom) {
		t.Fatalf("first Stop = %v, want %v", err, boom)
	}
	if err := s.Pump(t.Context()); !errors.Is(err, runtime.ErrMalformedEvent) || errors.Is(err, boom) {
		t.Fatalf("Pump = %v, want the malformed event alone", err)
	}
	stopped := byTarget(e.entries(t), "session-stopped")
	if len(stopped) != 2 || stopped[0].Outcome != "error" || stopped[1].Outcome != "ok" {
		t.Fatalf("stopped = %v", stopped)
	}
	if got := stopped[1].Attrs["reason"]; got != "malformed-event" {
		t.Errorf("ok entry reason = %q, want malformed-event", got)
	}
}

func TestSession_HaltRecordsHaltedReason(t *testing.T) { // SEC-6, AGT-6
	t.Parallel()
	e := newEnv(t, envOpts{})
	s := e.startCoder(t)
	if err := s.Halt(t.Context()); err != nil {
		t.Fatalf("Halt = %v", err)
	}
	if got := stoppedReason(t, e); got != "halted" {
		t.Errorf("reason = %q, want halted", got)
	}
	if n := len(e.rt.Stops()); n != 1 {
		t.Errorf("Runtime.Stop calls = %d, want 1", n)
	}
}

func TestSession_HaltRetriedByStopKeepsHalted(t *testing.T) { // SEC-6, AGT-6
	t.Parallel()
	boom := errors.New("kubelet gone")
	var calls atomic.Int32
	rt := &fake.Runtime{StopHook: func(context.Context) error {
		if calls.Add(1) == 1 {
			return boom
		}
		return nil
	}}
	e := newEnv(t, envOpts{rt: rt})
	s := e.startCoder(t)
	if err := s.Halt(t.Context()); !errors.Is(err, boom) {
		t.Fatalf("Halt = %v, want %v", err, boom)
	}
	if err := s.Stop(t.Context()); err != nil {
		t.Fatalf("Stop = %v", err)
	}
	stopped := byTarget(e.entries(t), "session-stopped")
	if len(stopped) != 2 || stopped[0].Outcome != "error" || stopped[1].Outcome != "ok" {
		t.Fatalf("stopped = %v", stopped)
	}
	if got := stopped[1].Attrs["reason"]; got != "halted" {
		t.Errorf("ok entry reason = %q, want halted", got)
	}
}

func TestSession_HaltThenPumpCancellationKeepsHalted(t *testing.T) { // SEC-6, AGT-6
	t.Parallel()
	e := newEnv(t, envOpts{})
	s := e.startCoder(t)
	if err := s.Halt(t.Context()); err != nil {
		t.Fatalf("Halt = %v", err)
	}
	ctx, cancel := context.WithCancel(t.Context())
	cancel()
	if err := s.Pump(ctx); !errors.Is(err, context.Canceled) {
		t.Fatalf("Pump = %v, want context.Canceled", err)
	}
	if got := stoppedReason(t, e); got != "halted" {
		t.Errorf("reason = %q, want halted", got)
	}
	if n := len(e.rt.Stops()); n != 1 {
		t.Errorf("Runtime.Stop calls = %d, want 1", n)
	}
}
