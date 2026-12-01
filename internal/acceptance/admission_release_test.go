// Copyright 2026 The Lightsout Authors
// SPDX-License-Identifier: Apache-2.0

package acceptance_test

import (
	"context"
	"errors"
	"log/slog"
	"sync/atomic"
	"testing"
	"time"

	"github.com/elliott-davis/lightsout/internal/acceptance"
	"github.com/elliott-davis/lightsout/internal/acceptance/dispatch"
	"github.com/elliott-davis/lightsout/internal/holdout"
	"github.com/elliott-davis/lightsout/internal/loop"
)

type nopRunner struct{}

func (nopRunner) Run(context.Context, acceptance.Job) error { return nil }

type notHalted struct{}

func (notHalted) HaltedNow(context.Context) (bool, error) { return false, nil }

// countingAdmission counts Admit calls on the way to a real pool.
type countingAdmission struct {
	acceptance.Admission
	calls atomic.Int64
}

func (c *countingAdmission) Admit(ctx context.Context) (func(), error) {
	c.calls.Add(1)
	return c.Admission.Admit(ctx)
}

// newPoolRig is a rig whose Admission is a real dispatch.Pool on the rig's clock. The pool's Dispatcher is not wired:
// the rig's fake dispatcher takes the jobs, so only reservations count against the workers.
func newPoolRig(t *testing.T, workers int) (*rig, *dispatch.Pool, *countingAdmission) {
	t.Helper()
	return newPoolRigRunner(t, workers, nopRunner{}, nil)
}

// newPoolRigRunner is newPoolRig with the pool's runner and the rig's configuration chosen.
func newPoolRigRunner(t *testing.T, workers int, runner dispatch.Runner, cfgMut func(*acceptance.Config)) (*rig, *dispatch.Pool, *countingAdmission) {
	t.Helper()
	var r *rig
	pool, err := dispatch.New(dispatch.Deps{
		Runner: runner, Halt: notHalted{}, Logger: slog.New(slog.DiscardHandler),
		Clock: func() time.Time { return r.now() },
	}, dispatch.Config{Workers: workers})
	if err != nil {
		t.Fatal(err)
	}
	ca := &countingAdmission{Admission: pool}
	r = newRigCfg(t, func(d *acceptance.Deps) { d.Admission = ca }, cfgMut)
	runCtx, cancel := context.WithCancel(t.Context())
	done := make(chan struct{})
	go func() {
		defer close(done)
		_ = pool.Run(runCtx)
	}()
	t.Cleanup(func() {
		cancel()
		<-done
	})
	<-pool.Ready()
	return r, pool, ca
}

func TestScheduler_CandidateWaitReleasesAdmission(t *testing.T) { // P6, PIP-3
	t.Parallel()
	r, pool, _ := newPoolRig(t, 2)
	r.mergeAll()
	r.cands.set(acceptance.Candidate{}, acceptance.ErrCandidateUnavailable)
	for i := range 10 {
		r.mustReread()
		if v := r.wantState("waiting"); v.WaitReason != "candidate-unavailable" {
			t.Fatalf("poll %d: wait reason = %q", i, v.WaitReason)
		}
		r.clock.Advance(30 * time.Second) // halfway between polls
		var rels []func()
		for j := range 2 {
			rel, err := pool.Admit(t.Context())
			if err != nil {
				t.Fatalf("poll %d: Admit %d = %v, want both workers free", i, j, err)
			}
			rels = append(rels, rel)
		}
		for _, rel := range rels {
			rel()
		}
		r.clock.Advance(30 * time.Second)
	}
}

func TestScheduler_GrantWaitReleasesAdmission(t *testing.T) { // P6, PIP-3
	t.Parallel()
	r := newRig(t)
	r.mergeAll()
	r.hc.failGrant = func(int64) error { return holdout.ErrNotAttested }
	r.mustReread()
	if v := r.wantState("waiting"); v.WaitReason != "not-attested" {
		t.Errorf("wait reason = %q, want not-attested", v.WaitReason)
	}
	if n := r.admit.calls.Load(); n != 1 {
		t.Fatalf("%d admissions, want 1", n)
	}
	if n := r.admit.live(); n != 0 {
		t.Errorf("%d live reservations after the pass, want 0", n)
	}
}

func TestScheduler_ErrorPathReleasesAdmission(t *testing.T) { // P6, PIP-3
	t.Parallel()
	r := newRig(t)
	r.mergeAll()
	// The guard reads the halt state after the admission and the candidate, so an unreadable halt row is an error
	// after the reservation is taken.
	r.halt.unreadable.Store(true)
	_, err := r.fn()
	var re *loop.RetryError
	if !errors.As(err, &re) || !errors.Is(err, loop.ErrHalted) {
		t.Fatalf("error = %v, want a halt deferral", err)
	}
	if n := r.admit.calls.Load(); n != 1 {
		t.Fatalf("%d admissions, want 1: the error path never reached the guard", n)
	}
	if n := r.admit.live(); n != 0 {
		t.Errorf("%d live reservations after the failed pass, want 0", n)
	}
}

func TestScheduler_AbandonedRunRestartsWithOneWorker(t *testing.T) { // P6, PIP-3
	t.Parallel()
	r, _, ca := newPoolRig(t, 1)
	first := r.startedRun()
	if n := ca.calls.Load(); n != 1 {
		t.Fatalf("%d admissions for the first run, want 1", n)
	}
	r.clock.Advance(61 * time.Minute) // attempt 1 lapses unopened
	r.hc.failGrant = func(int64) error {
		if r.hc.grants.Load() == 2 {
			return holdout.ErrState // the next attempt's grant: the run's suite revision is gone
		}
		return nil
	}
	before := len(r.disp.all())
	r.mustReread()
	if n := ca.calls.Load(); n != 2 {
		t.Errorf("%d admissions in total, want exactly one more for the pass", n)
	}
	v := r.wantState("running")
	if v.Current.RunID == first.Current.RunID || v.Current.Attempt != 1 {
		t.Errorf("current run %s attempt %d, want a new run's attempt 1 (first was %s)", v.Current.RunID, v.Current.Attempt, first.Current.RunID)
	}
	if got := len(r.disp.all()) - before; got != 1 {
		t.Errorf("%d jobs dispatched in the pass, want 1", got)
	}
}
