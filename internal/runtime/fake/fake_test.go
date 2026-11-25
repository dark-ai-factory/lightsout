// Copyright 2026 The Lightsout Authors
// SPDX-License-Identifier: Apache-2.0

package fake_test

import (
	"context"
	"errors"
	"io"
	"testing"

	"github.com/google/go-cmp/cmp"

	"github.com/elliott-davis/lightsout/internal/runtime"
	"github.com/elliott-davis/lightsout/internal/runtime/fake"
)

func start(t *testing.T, r *fake.Runtime) runtime.Started {
	t.Helper()
	s, err := r.Start(t.Context(), runtime.Spec{RequestID: "req-1", Role: "coder"})
	if err != nil {
		t.Fatal(err)
	}
	return s
}

func TestFake_StartDefaultsAndRecords(t *testing.T) {
	t.Parallel()
	r := &fake.Runtime{}
	a, b := start(t, r), start(t, r)
	if a.ID != "s-1" || b.ID != "s-2" {
		t.Errorf("IDs = %s, %s", a.ID, b.ID)
	}
	if a.Isolation != runtime.IsolationGVisor || a.Principal != "fake:coder/req-1" {
		t.Errorf("started = %+v", a)
	}
	if len(r.Starts()) != 2 {
		t.Errorf("Starts = %d", len(r.Starts()))
	}
	if err := r.Stop(t.Context(), a.ID); err != nil {
		t.Fatal(err)
	}
	if diff := cmp.Diff([]runtime.SessionID{"s-1"}, r.Stops()); diff != "" {
		t.Errorf("Stops (-want +got):\n%s", diff)
	}
}

func TestFake_ReplaysEventsEmittedBeforeEvents(t *testing.T) {
	t.Parallel()
	r := &fake.Runtime{}
	s := start(t, r)
	want := []runtime.Event{
		{Kind: runtime.ToolCall, Target: "git", Outcome: runtime.OutcomeOK},
		{Kind: runtime.ModelCall, Target: "m", Outcome: runtime.OutcomeOK},
	}
	for _, ev := range want {
		if err := r.Emit(s.ID, ev); err != nil {
			t.Fatal(err)
		}
	}
	_ = r.End(s.ID)
	for range 2 { // a second stream replays too
		st, err := r.Events(t.Context(), s.ID)
		if err != nil {
			t.Fatal(err)
		}
		var got []runtime.Event
		for {
			ev, err := st.Next(t.Context())
			if errors.Is(err, io.EOF) {
				break
			}
			if err != nil {
				t.Fatal(err)
			}
			got = append(got, ev)
		}
		if diff := cmp.Diff(want, got); diff != "" {
			t.Errorf("events (-want +got):\n%s", diff)
		}
	}
}

func TestFake_NextBlocksUntilEmit(t *testing.T) {
	t.Parallel()
	r := &fake.Runtime{}
	s := start(t, r)
	st, err := r.Events(t.Context(), s.ID)
	if err != nil {
		t.Fatal(err)
	}
	got := make(chan runtime.Event, 1)
	go func() {
		ev, _ := st.Next(t.Context())
		got <- ev
	}()
	select {
	case ev := <-got:
		t.Fatalf("Next returned %+v before any Emit", ev)
	default:
	}
	want := runtime.Event{Kind: runtime.RepoWrite, Target: "refs/heads/x", Outcome: runtime.OutcomeOK}
	if err := r.Emit(s.ID, want); err != nil {
		t.Fatal(err)
	}
	if ev := <-got; ev != want {
		t.Errorf("event = %+v, want %+v", ev, want)
	}
}

func TestFake_NextHonoursContext(t *testing.T) {
	t.Parallel()
	r := &fake.Runtime{}
	s := start(t, r)
	st, _ := r.Events(t.Context(), s.ID)
	ctx, cancel := context.WithCancel(t.Context())
	cancel()
	if _, err := st.Next(ctx); !errors.Is(err, context.Canceled) {
		t.Errorf("Next = %v, want context.Canceled", err)
	}
}

func TestFake_EmitErrEndsStreamAfterEvents(t *testing.T) {
	t.Parallel()
	r := &fake.Runtime{}
	s := start(t, r)
	boom := errors.New("boom")
	_ = r.Emit(s.ID, runtime.Event{Kind: runtime.ToolCall, Target: "t", Outcome: runtime.OutcomeOK})
	_ = r.EmitErr(s.ID, boom)
	st, _ := r.Events(t.Context(), s.ID)
	if _, err := st.Next(t.Context()); err != nil {
		t.Fatal(err)
	}
	if _, err := st.Next(t.Context()); !errors.Is(err, boom) {
		t.Errorf("Next = %v, want boom", err)
	}
	if err := r.Emit(s.ID, runtime.Event{}); err == nil {
		t.Error("Emit after the end succeeded")
	}
}

func TestFake_OnStartCanEmit(t *testing.T) {
	t.Parallel()
	r := &fake.Runtime{}
	r.OnStart = func(id runtime.SessionID) {
		_ = r.Emit(id, runtime.Event{Kind: runtime.ToolCall, Target: "t", Outcome: runtime.OutcomeStarted})
	}
	s := start(t, r)
	st, _ := r.Events(t.Context(), s.ID)
	if ev, err := st.Next(t.Context()); err != nil || ev.Target != "t" {
		t.Errorf("Next = %+v, %v", ev, err)
	}
}

func TestFake_StartErrAndStopHook(t *testing.T) {
	t.Parallel()
	boom := errors.New("boom")
	r := &fake.Runtime{StartErr: boom}
	if _, err := r.Start(t.Context(), runtime.Spec{}); !errors.Is(err, boom) {
		t.Errorf("Start = %v", err)
	}
	if len(r.Starts()) != 1 {
		t.Error("a failed start is not recorded")
	}
	r2 := &fake.Runtime{StopHook: func(ctx context.Context) error { <-ctx.Done(); return ctx.Err() }}
	s := start(t, r2)
	ctx, cancel := context.WithCancel(t.Context())
	cancel()
	if err := r2.Stop(ctx, s.ID); !errors.Is(err, context.Canceled) {
		t.Errorf("Stop = %v", err)
	}
}

func TestFake_ConcurrentUse(t *testing.T) { // run under -race
	t.Parallel()
	r := &fake.Runtime{}
	s := start(t, r)
	done := make(chan struct{})
	go func() {
		defer close(done)
		st, _ := r.Events(t.Context(), s.ID)
		for {
			if _, err := st.Next(t.Context()); err != nil {
				return
			}
		}
	}()
	for range 50 {
		_ = r.Emit(s.ID, runtime.Event{Kind: runtime.ToolCall, Target: "t", Outcome: runtime.OutcomeOK})
	}
	_ = r.End(s.ID)
	<-done
}
