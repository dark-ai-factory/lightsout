// Copyright 2026 The Lightsout Authors
// SPDX-License-Identifier: Apache-2.0

// Package fake is an in-memory [runtime.Runtime] for tests. It never sleeps and never starts anything. A test drives
// it: it decides what Start reports and which events a session emits, and reads back what was started and stopped.
// It is safe for concurrent use. Set the configuration fields before the first call.
package fake

import (
	"context"
	"errors"
	"fmt"
	"io"
	"sync"

	"github.com/elliott-davis/lightsout/internal/runtime"
)

// Runtime is a fake [runtime.Runtime]. The zero value starts every session in gVisor, with the image the spec pins
// and the principal "fake:<role>/<request id>".
type Runtime struct {
	// Isolation overrides the isolation Start reports. The default is gVisor.
	Isolation func(runtime.Spec) runtime.Isolation
	// Image overrides the image Start reports. The default echoes the spec's profile image.
	Image func(runtime.Spec) string
	// Principal overrides the workload identity Start reports.
	Principal func(runtime.Spec) string
	// RuntimeRevision is the revision Start reports.
	RuntimeRevision string
	// StartErr, if set, is what Start returns after it records the spec.
	StartErr error
	// StopErr, if set, is what Stop returns after it records the stop and runs StopHook.
	StopErr error
	// StopHook runs inside Stop with Stop's context. A hook that blocks until ctx is done models a runtime that
	// does not answer; whatever it returns is Stop's error.
	StopHook func(ctx context.Context) error
	// OnStart runs inside Start, after the session exists and before Start returns, so a test can emit events
	// before the caller has the session.
	OnStart func(id runtime.SessionID)

	mu       sync.Mutex
	starts   []runtime.Spec
	stops    []runtime.SessionID
	sessions map[runtime.SessionID]*session
}

var _ runtime.Runtime = (*Runtime)(nil)

// session is one fake session: a log of events and whether it has ended.
type session struct {
	events []runtime.Event
	ended  bool
	endErr error
	wake   chan struct{} // closed and replaced on every change
}

func (s *session) changed() {
	close(s.wake)
	s.wake = make(chan struct{})
}

// Start implements [runtime.Runtime].
func (r *Runtime) Start(ctx context.Context, spec runtime.Spec) (runtime.Started, error) {
	if err := ctx.Err(); err != nil {
		return runtime.Started{}, err
	}
	r.mu.Lock()
	r.starts = append(r.starts, spec)
	if r.StartErr != nil {
		r.mu.Unlock()
		return runtime.Started{}, r.StartErr
	}
	if r.sessions == nil {
		r.sessions = map[runtime.SessionID]*session{}
	}
	id := runtime.SessionID(fmt.Sprintf("s-%d", len(r.sessions)+1))
	r.sessions[id] = &session{wake: make(chan struct{})}
	r.mu.Unlock()

	if r.OnStart != nil {
		r.OnStart(id)
	}
	started := runtime.Started{
		ID:              id,
		Principal:       "fake:" + spec.Role + "/" + spec.RequestID,
		Image:           spec.Profile.Profile.Runtime.Image,
		RuntimeRevision: r.RuntimeRevision,
		Isolation:       runtime.IsolationGVisor,
	}
	if r.Principal != nil {
		started.Principal = r.Principal(spec)
	}
	if r.Image != nil {
		started.Image = r.Image(spec)
	}
	if r.Isolation != nil {
		started.Isolation = r.Isolation(spec)
	}
	return started, nil
}

// Stop implements [runtime.Runtime]. It records the stop, runs StopHook, ends the session's stream and returns the
// hook's error, or StopErr.
func (r *Runtime) Stop(ctx context.Context, id runtime.SessionID) error {
	r.mu.Lock()
	r.stops = append(r.stops, id)
	r.mu.Unlock()
	var err error
	if r.StopHook != nil {
		err = r.StopHook(ctx)
	}
	if err == nil {
		err = r.StopErr
	}
	_ = r.End(id)
	return err
}

// Events implements [runtime.Runtime]: every event emitted so far, then live events.
func (r *Runtime) Events(ctx context.Context, id runtime.SessionID) (runtime.EventStream, error) {
	if err := ctx.Err(); err != nil {
		return nil, err
	}
	r.mu.Lock()
	defer r.mu.Unlock()
	if _, ok := r.sessions[id]; !ok {
		return nil, fmt.Errorf("fake: unknown session %q", id)
	}
	return &stream{r: r, id: id}, nil
}

// Emit adds an event to the session's log. Events emitted before anyone calls Events are replayed to every stream.
func (r *Runtime) Emit(id runtime.SessionID, ev runtime.Event) error {
	return r.with(id, func(s *session) error {
		if s.ended {
			return fmt.Errorf("fake: session %q has ended", id)
		}
		s.events = append(s.events, ev)
		s.changed()
		return nil
	})
}

// End ends the session's stream: readers get [io.EOF] after the events already emitted. Ending twice is not an error.
func (r *Runtime) End(id runtime.SessionID) error { return r.EmitErr(id, nil) }

// EmitErr ends the session's stream with err (or [io.EOF] if err is nil) after the events already emitted. The first
// ending wins.
func (r *Runtime) EmitErr(id runtime.SessionID, err error) error {
	return r.with(id, func(s *session) error {
		if !s.ended {
			s.ended, s.endErr = true, err
			s.changed()
		}
		return nil
	})
}

// Starts returns the specs of every Start call, in order, including failed ones.
func (r *Runtime) Starts() []runtime.Spec {
	r.mu.Lock()
	defer r.mu.Unlock()
	return append([]runtime.Spec(nil), r.starts...)
}

// Stops returns the IDs of every Stop call, in order.
func (r *Runtime) Stops() []runtime.SessionID {
	r.mu.Lock()
	defer r.mu.Unlock()
	return append([]runtime.SessionID(nil), r.stops...)
}

func (r *Runtime) with(id runtime.SessionID, f func(*session) error) error {
	r.mu.Lock()
	defer r.mu.Unlock()
	s, ok := r.sessions[id]
	if !ok {
		return fmt.Errorf("fake: unknown session %q", id)
	}
	return f(s)
}

// stream reads one session's log from the start.
type stream struct {
	r      *Runtime
	id     runtime.SessionID
	pos    int
	closed bool // guarded by r.mu
}

var errClosed = errors.New("fake: stream closed")

// Next implements [runtime.EventStream].
func (st *stream) Next(ctx context.Context) (runtime.Event, error) {
	for {
		st.r.mu.Lock()
		if st.closed {
			st.r.mu.Unlock()
			return runtime.Event{}, errClosed
		}
		s := st.r.sessions[st.id]
		if st.pos < len(s.events) {
			ev := s.events[st.pos]
			st.pos++
			st.r.mu.Unlock()
			return ev, nil
		}
		if s.ended {
			err := s.endErr
			st.r.mu.Unlock()
			if err == nil {
				err = io.EOF
			}
			return runtime.Event{}, err
		}
		wake := s.wake
		st.r.mu.Unlock()
		select {
		case <-ctx.Done():
			return runtime.Event{}, ctx.Err()
		case <-wake:
		}
	}
}

// Close implements [runtime.EventStream].
func (st *stream) Close() error {
	st.r.mu.Lock()
	defer st.r.mu.Unlock()
	st.closed = true
	return nil
}
