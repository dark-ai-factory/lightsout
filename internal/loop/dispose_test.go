// Copyright 2026 The Lightsout Authors
// SPDX-License-Identifier: Apache-2.0

package loop_test

import (
	"context"
	"errors"
	"sync"
	"testing"
	"time"

	"github.com/elliott-davis/lightsout/internal/loop"
	"github.com/elliott-davis/lightsout/internal/store"
)

// scripted is a handler that returns its errors in order, then succeeds.
type scripted struct {
	mu     sync.Mutex
	errs   []error
	runs   int
	reason string
}

func (s *scripted) handler() loop.Handler {
	return loop.Handler{
		Handle: func(context.Context, store.WorkItem) (loop.Outcome, error) {
			s.mu.Lock()
			defer s.mu.Unlock()
			s.runs++
			if len(s.errs) == 0 {
				return loop.Apply(func(context.Context, store.Txn) error { return nil }), nil
			}
			err := s.errs[0]
			s.errs = s.errs[1:]
			return loop.Outcome{}, err
		},
		Dead: func(_ context.Context, _ store.Txn, _ store.WorkItem, reason string, _ error) error {
			s.mu.Lock()
			defer s.mu.Unlock()
			s.reason = reason
			return nil
		},
	}
}

func (s *scripted) snapshot() (int, string) {
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.runs, s.reason
}

// attemptsOf leases the item to read how many attempts it has, and lets the lease lapse again.
func attemptsOf(t *testing.T, b *bare, key string) int {
	t.Helper()
	ls, err := b.st.Lease(t.Context(), "probe", 10, time.Minute)
	if err != nil {
		t.Fatal(err)
	}
	for _, l := range ls {
		if l.Key == key {
			b.clock.Advance(2 * time.Minute) // the probe's lease lapses
			return l.Attempts
		}
	}
	t.Fatalf("item %s was not leasable", key)
	return -1
}

func TestLoop_DeferredWhileHaltedSurvivesTransientAfterResume(t *testing.T) { // SEC-6
	t.Parallel()
	forEachStore(t, func(t *testing.T, mk storeMaker) {
		t.Helper()
		const maxAttempts = 3
		var errs []error
		for range 5 * maxAttempts { // a long halt
			errs = append(errs, &loop.RetryError{After: time.Minute, Deferred: true, Err: loop.ErrHalted})
		}
		errs = append(errs, errors.New("transient"))
		h := &scripted{errs: errs}
		b := newBare(t, mk, loop.Config{MaxAttempts: maxAttempts, BackoffBase: time.Second, BackoffMax: time.Second}, h.handler())
		enqueue(t, b.st, item("k1"))
		for range 5 * maxAttempts {
			if n := b.step(); n != 1 {
				t.Fatalf("a deferred item ran %d times in a step, want 1", n)
			}
			b.clock.Advance(time.Minute)
		}
		if runs, reason := h.snapshot(); runs != 5*maxAttempts || reason != "" {
			t.Fatalf("after the halt: runs %d, dead reason %q", runs, reason)
		}
		b.step() // the transient error after the resume: one attempt
		b.clock.Advance(time.Hour)
		if _, reason := h.snapshot(); reason != "" {
			t.Fatalf("the first transient error after a long halt dead-lettered the item: %q", reason)
		}
		if n := b.step(); n != 1 { // and the retry runs and completes
			t.Fatalf("the retry after the transient error ran %d times, want 1", n)
		}
		if runs, reason := h.snapshot(); runs != 5*maxAttempts+2 || reason != "" {
			t.Errorf("runs %d, reason %q", runs, reason)
		}
	})
}

func TestLoop_RateLimitDeferralDoesNotCountAttempt(t *testing.T) {
	t.Parallel()
	forEachStore(t, func(t *testing.T, mk storeMaker) {
		t.Helper()
		h := &scripted{errs: []error{
			&loop.RetryError{After: time.Minute, Deferred: true, Err: errors.New("rate limited")},
			&loop.RetryError{After: time.Minute, Deferred: true, Err: errors.New("rate limited")},
			errors.New("transient"),
		}}
		b := newBare(t, mk, loop.Config{MaxAttempts: 10, BackoffBase: time.Second, BackoffMax: time.Second}, h.handler())
		enqueue(t, b.st, item("k1"))
		for range 2 {
			b.step()
			b.clock.Advance(time.Minute)
		}
		if got := attemptsOf(t, b, "k1"); got != 0 {
			t.Fatalf("attempts after two deferrals = %d, want 0", got)
		}
	})
}

func TestLoop_TransientErrorStillCountsAttempt(t *testing.T) {
	t.Parallel()
	h := &scripted{errs: []error{errors.New("transient")}}
	b := newBare(t, memOnly, loop.Config{MaxAttempts: 10, BackoffBase: time.Second, BackoffMax: time.Second}, h.handler())
	enqueue(t, b.st, item("k1"))
	b.step()
	b.clock.Advance(time.Hour)
	if got := attemptsOf(t, b, "k1"); got != 1 {
		t.Fatalf("attempts after one transient error = %d, want 1", got)
	}
}
