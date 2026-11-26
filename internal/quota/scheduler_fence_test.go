// Copyright 2026 The Lightsout Authors
// SPDX-License-Identifier: Apache-2.0

package quota

import (
	"context"
	"errors"
	"strconv"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"github.com/elliott-davis/lightsout/internal/runtime"
	"github.com/elliott-davis/lightsout/internal/runtime/fake"
)

var errHalted = ErrHalted

// stoppedReasons are the "reason/outcome" of the session-stopped entries of the scheduler's audit log.
func (s *sched) stoppedReasons() []string {
	s.t.Helper()
	es, err := s.log.Read(s.t.Context(), 1, 1000)
	if err != nil {
		s.t.Fatal(err)
	}
	var out []string
	for i := range es {
		if es[i].Target == "session-stopped" {
			out = append(out, es[i].Attrs["reason"]+"/"+es[i].Outcome)
		}
	}
	return out
}

func TestScheduler_FenceRefusesStart(t *testing.T) { // SEC-6
	t.Parallel()
	_, s := newRigSched(t)
	s.run()
	s.fence.set(errHalted)
	run, err := s.s.Start(t.Context(), req("req-1", "111"))
	if run != nil || !errors.Is(err, errHalted) {
		t.Fatalf("Start = %v, %v, want no session and the fence error", run, err)
	}
	if n := len(s.rt.Starts()); n != 0 {
		t.Errorf("%d launches while halted", n)
	}
	s.fence.set(nil) // resumed: the same request now starts, which it could not if a slot were still held for it
	run, err = s.s.Start(t.Context(), req("req-1", "111"))
	if err != nil {
		t.Fatalf("Start after the resume: %v", err)
	}
	run.Stop()
	waitDone(t, run)
}

func TestScheduler_StartRacesHalt_NoSessionSurvives(t *testing.T) { // SEC-6
	t.Parallel()
	r := newRig(t, memStore, Config{})
	entered, release := make(chan struct{}), make(chan struct{})
	s := newSched(t, r, r.q, &fake.Runtime{}, func(inner Launcher) Launcher {
		return launcherFunc(func(ctx context.Context, rq runtime.StartRequest) (*runtime.Session, error) {
			entered <- struct{}{} // the first check passed; the launch is in flight
			<-release
			return inner.Start(ctx, rq)
		})
	})
	s.run()
	type result struct {
		run *Running
		err error
	}
	got := make(chan result, 1)
	go func() {
		run, err := s.s.Start(t.Context(), req("req-1", "111"))
		got <- result{run, err}
	}()
	select {
	case <-entered:
	case <-time.After(10 * time.Second):
		t.Fatal("the launch never started")
	}
	s.fence.set(errHalted) // the halt commits while the launch is in flight
	close(release)
	var res result
	select {
	case res = <-got:
	case <-time.After(10 * time.Second):
		t.Fatal("Start did not return")
	}
	if res.run != nil || !errors.Is(res.err, errHalted) {
		t.Fatalf("Start = %v, %v, want no session and the fence error", res.run, res.err)
	}
	// No fence tick is needed: the session is stopped as halted, never as cancelled, and the slot comes back.
	eventually(t, "the slot release", func() bool { return r.holders() == 0 })
	if got := s.stoppedReasons(); len(got) != 1 || got[0] != "halted/ok" {
		t.Errorf("session-stopped entries = %v, want [halted/ok]", got)
	}
	if n := len(s.rt.Stops()); n != 1 {
		t.Errorf("Runtime.Stop calls = %d, want 1", n)
	}
}

// A start that races a halt whose own halt fails is not marked halted, so the fence tick retries it (SEC-6).
func TestScheduler_StartRaceFailedHaltIsRetriedByFence(t *testing.T) { // SEC-6
	t.Parallel()
	r := newRig(t, memStore, Config{})
	boom := errors.New("kubelet gone")
	var calls atomic.Int32
	rt := &fake.Runtime{StopHook: func(context.Context) error {
		if calls.Add(1) <= 3 { // Start's halt, the pump's fail-closed stop, the owner's first stop
			return boom
		}
		return nil
	}}
	s := newSched(t, r, r.q, rt, nil)
	s.fence.setHook(func(_ context.Context, call int) {
		if call == 2 { // the read after the launch
			s.fence.set(errHalted)
		}
	})
	s.run()
	run, err := s.s.Start(t.Context(), req("req-1", "111"))
	if run != nil || !errors.Is(err, errHalted) {
		t.Fatalf("Start = %v, %v, want no session and the fence error", run, err)
	}
	// The owner's stop fails too and backs off, so the session stays owned and unconfirmed.
	eventually(t, "a stop backoff", func() bool { return s.sl.count(stopBase) >= 1 })
	before := len(s.rt.Stops())
	if err := s.s.Fence(t.Context()); err != nil {
		t.Fatalf("Fence = %v, want the retried halt to succeed", err)
	}
	if n := len(s.rt.Stops()) - before; n != 1 {
		t.Fatalf("Fence made %d runtime Stop calls, want 1 (the halt retried)", n)
	}
	s.sl.release(t, stopBase)
	eventually(t, "the slot release", func() bool { return r.holders() == 0 })
	got := s.stoppedReasons()
	if len(got) == 0 || got[len(got)-1] != "halted/ok" {
		t.Errorf("session-stopped entries = %v, want the last to be halted/ok", got)
	}
}

func TestScheduler_FenceStopsOwnedSessions(t *testing.T) { // SEC-6
	t.Parallel()
	r, s := newRigSched(t)
	s.run()
	if err := s.s.Fence(t.Context()); err != nil {
		t.Fatalf("Fence with nothing owned = %v", err)
	}
	run, err := s.s.Start(t.Context(), req("req-1", "111"))
	if err != nil {
		t.Fatal(err)
	}
	eventually(t, "the session to be owned", func() bool {
		s.s.mu.Lock()
		defer s.s.mu.Unlock()
		return len(s.s.owned) == 1
	})
	if err := s.s.Fence(t.Context()); err != nil {
		t.Fatalf("Fence = %v", err)
	}
	waitDone(t, run)
	if r.holders() != 0 {
		t.Error("the slot was not released after the fence")
	}
	if got := s.stoppedReasons(); len(got) != 1 || got[0] != "halted/ok" {
		t.Errorf("session-stopped entries = %v, want [halted/ok]", got)
	}
	s.s.mu.Lock()
	n := len(s.s.owned)
	s.s.mu.Unlock()
	if n != 0 {
		t.Errorf("%d sessions still owned after Done", n)
	}
	if err := s.s.Fence(t.Context()); err != nil {
		t.Errorf("Fence after everything stopped = %v", err)
	}
}

func TestScheduler_FenceRetriesFailedHalt(t *testing.T) { // SEC-6
	t.Parallel()
	r := newRig(t, memStore, Config{})
	boom := errors.New("kubelet gone")
	var calls atomic.Int32
	rt := &fake.Runtime{StopHook: func(context.Context) error {
		if calls.Add(1) <= 3 { // the halt, the pump's fail-closed stop, the owner's first retry
			return boom
		}
		return nil
	}}
	s := newSched(t, r, r.q, rt, nil)
	s.run()
	run, err := s.s.Start(t.Context(), req("req-1", "111"))
	if err != nil {
		t.Fatal(err)
	}
	eventually(t, "the session to be owned", func() bool {
		s.s.mu.Lock()
		defer s.s.mu.Unlock()
		return len(s.s.owned) == 1
	})
	if err := s.s.Fence(t.Context()); !errors.Is(err, boom) {
		t.Fatalf("Fence = %v, want the failed halt", err)
	}
	// The owner keeps stopping with backoff until the runtime confirms, and the slot is held until then.
	eventually(t, "a stop backoff", func() bool { return s.sl.count(stopBase) >= 1 })
	if r.holders() != 1 {
		t.Fatal("the slot was released before the runtime confirmed the stop")
	}
	s.sl.release(t, stopBase)
	waitDone(t, run)
	if r.holders() != 0 {
		t.Error("the slot was not released")
	}
	// The reason of the confirmed stop is "halted", although a fail-closed stop retried it.
	got := s.stoppedReasons()
	if len(got) == 0 || got[len(got)-1] != "halted/ok" {
		t.Errorf("session-stopped entries = %v, want the last to be halted/ok", got)
	}
	for _, g := range got {
		if g == "cancelled/ok" || g == "requested/ok" {
			t.Errorf("session-stopped entries = %v: a halted session was recorded under another reason", got)
		}
	}
}

// A caller that is cancelled while the launch runs must not make the post-launch fence read look like a halt: the
// read runs detached from the caller, and the session is stopped as an ordinary cancellation (SEC-6, AGT-6).
func TestScheduler_CancelledCallerIsNotAHalt(t *testing.T) { // SEC-6 AGT-6
	t.Parallel()
	r := newRig(t, memStore, Config{})
	ctx, cancel := context.WithCancel(t.Context())
	defer cancel()
	s := newSched(t, r, r.q, &fake.Runtime{}, func(inner Launcher) Launcher {
		return launcherFunc(func(lctx context.Context, rq runtime.StartRequest) (*runtime.Session, error) {
			sess, err := inner.Start(lctx, rq)
			cancel() // the caller goes away right after the session started
			return sess, err
		})
	})
	s.run()
	run, err := s.s.Start(ctx, req("req-1", "111"))
	if run != nil || !errors.Is(err, context.Canceled) {
		t.Fatalf("Start = %v, %v, want no session and the caller's cancellation", run, err)
	}
	eventually(t, "the slot release", func() bool { return r.holders() == 0 })
	got := s.stoppedReasons()
	if len(got) != 1 || strings.HasPrefix(got[0], "halted/") {
		t.Errorf("session-stopped entries = %v, want one stop that is not a halt", got)
	}
}

func TestScheduler_PostLaunchReadFailureStopsWithoutHalting(t *testing.T) { // SEC-6 AGT-6
	t.Parallel()
	r := newRig(t, memStore, Config{})
	s := newSched(t, r, r.q, &fake.Runtime{}, nil)
	boom := errors.New("store down")
	s.fence.setHook(func(_ context.Context, call int) {
		if call == 2 { // the read after the launch
			s.fence.setReadErr(boom)
		}
	})
	s.run()
	run, err := s.s.Start(t.Context(), req("req-1", "111"))
	if run != nil || !errors.Is(err, boom) || errors.Is(err, ErrHalted) {
		t.Fatalf("Start = %v, %v, want no session and the read error, not a halt", run, err)
	}
	eventually(t, "the slot release", func() bool { return r.holders() == 0 })
	got := s.stoppedReasons()
	if len(got) != 1 || strings.HasPrefix(got[0], "halted/") {
		t.Errorf("session-stopped entries = %v, want one stop that is not a halt", got)
	}
	if n := len(s.rt.Stops()); n != 1 {
		t.Errorf("Runtime.Stop calls = %d, want 1", n)
	}
}

// Start registers the session before its owner starts, so a fence tick right after Start returns reaches it.
func TestScheduler_FenceReachesSessionRightAfterStart(t *testing.T) { // SEC-6
	t.Parallel()
	r, s := newRigSched(t)
	s.run()
	for i := range 20 {
		run, err := s.s.Start(t.Context(), req("req-"+strconv.Itoa(i), "111"))
		if err != nil {
			t.Fatal(err)
		}
		s.s.mu.Lock()
		_, owned := s.s.owned[run]
		s.s.mu.Unlock()
		if !owned {
			t.Fatalf("session %d is not registered when Start returns", i)
		}
		if err := s.s.Fence(t.Context()); err != nil {
			t.Fatalf("Fence = %v", err)
		}
		waitDone(t, run)
	}
	eventually(t, "the slots to be released", func() bool { return r.holders() == 0 })
	got := s.stoppedReasons()
	if len(got) != 20 {
		t.Fatalf("session-stopped entries = %v, want 20", got)
	}
	for _, g := range got {
		if g != "halted/ok" {
			t.Errorf("session-stopped entries = %v, want all halted/ok", got)
			break
		}
	}
}

// A caller that goes away while Start waits for the owner must not race a Fence tick that already holds the session
// from an earlier snapshot: both write the session's stop flag, under its lock.
func TestScheduler_StartCancelledDuringHandOffVsFence_NoRace(t *testing.T) { // SEC-6
	t.Parallel()
	r, s := newRigSched(t)
	// Run is not serving yet, so the hand-off blocks and the caller's cancellation is what ends it.
	s.s.mu.Lock()
	s.s.running = true
	s.s.mu.Unlock()
	ctx, cancel := context.WithCancel(t.Context())
	defer cancel()
	type result struct {
		run *Running
		err error
	}
	got := make(chan result, 1)
	go func() {
		run, err := s.s.Start(ctx, req("req-1", "111"))
		got <- result{run, err}
	}()
	// One Fence call, started once the session is registered: a loop of calls would order the first call's Stop
	// before Start's write through the scheduler's lock, and hide the race.
	fenceDone := make(chan struct{})
	eventually(t, "the session to be registered", func() bool {
		s.s.mu.Lock()
		defer s.s.mu.Unlock()
		return len(s.s.owned) > 0
	})
	go func() {
		defer close(fenceDone)
		_ = s.s.Fence(t.Context())
	}()
	eventually(t, "the fence to halt the session", func() bool { return len(s.rt.Stops()) > 0 })
	cancel()
	// The owner starts now and takes the session that Start hands over.
	s.run()
	var res result
	select {
	case res = <-got:
	case <-time.After(10 * time.Second):
		t.Fatal("Start did not return")
	}
	<-fenceDone
	if res.run != nil || !errors.Is(res.err, context.Canceled) {
		t.Fatalf("Start = %v, %v, want no session and the caller's cancellation", res.run, res.err)
	}
	eventually(t, "the slot release", func() bool { return r.holders() == 0 })
	if n := len(s.rt.Stops()); n < 1 {
		t.Errorf("Runtime.Stop calls = %d, want the session stopped", n)
	}
}
