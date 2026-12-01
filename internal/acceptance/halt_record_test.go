// Copyright 2026 The Lightsout Authors
// SPDX-License-Identifier: Apache-2.0

package acceptance_test

import (
	"context"
	"errors"
	"testing"

	"github.com/elliott-davis/lightsout/internal/acceptance"
	"github.com/elliott-davis/lightsout/internal/holdout"
)

// haltOnRecordStore halts the installation as RecordOutcome is entered, then delegates: the halt lands after the
// runner's post-driver check, so only the store's own fence can stop the record.
type haltOnRecordStore struct {
	acceptance.RunnerStore
	r *rig
}

func (s haltOnRecordStore) RecordOutcome(ctx context.Context, c holdout.Credential, id string, n int, out holdout.Outcome) error {
	s.r.halt.halted.Store(true)
	return s.RunnerStore.RecordOutcome(ctx, c, id, n, out)
}

func TestRunner_HaltOnEntryToRecordOutcomeRecordsNothing(t *testing.T) { // SEC-6, PIP-3
	t.Parallel()
	for name, step := range map[string]driverStep{
		"pass report":            allPass(),
		"driver error (failAll)": {err: errors.New("the driver crashed")},
	} {
		t.Run(name, func(t *testing.T) {
			t.Parallel()
			r := newRig(t)
			r.startedRun()
			job := r.disp.all()[0]
			w := &countingWaker{Waker: acceptance.StoreWaker{Store: r.st, Forge: forgeName}}
			r.driver.script(step)
			err := r.runnerWith(haltOnRecordStore{RunnerStore: r.ho, r: r}, w).Run(t.Context(), job)
			if !errors.Is(err, acceptance.ErrHalted) || !errors.Is(err, holdout.ErrHalted) {
				t.Fatalf("error = %v, want ErrHalted and holdout.ErrHalted", err)
			}
			if errors.Is(err, acceptance.ErrDriver) || errors.Is(err, acceptance.ErrOutcomeUncertain) {
				t.Errorf("error = %v, want neither ErrDriver nor ErrOutcomeUncertain", err)
			}
			wantHaltRefusalReleased(t, r, job, w)
		})
	}
}

// wantHaltRefusalReleased checks the state after the store refused a record on a halt: the attempt is opened, nothing
// is recorded, the store released it fenced, the runner woke the scheduler, and after the resume the next attempt
// starts at once with no repair and no page (SEC-6, P6).
func wantHaltRefusalReleased(t *testing.T, r *rig, job acceptance.Job, w *countingWaker) {
	t.Helper()
	res, rerr := r.ho.RunResult(t.Context(), "scheduler", job.RunID)
	if rerr != nil {
		t.Fatal(rerr)
	}
	if a := res.Attempts[0]; !a.Opened || a.Recorded || res.Final || a.Released != holdout.ReleaseFenced {
		t.Errorf("attempt = %+v, final = %v; want opened, nothing recorded, released fenced", a, res.Final)
	}
	rec, rerr := r.ho.Read(t.Context(), "qe", r.suite, r.rev)
	if rerr != nil {
		t.Fatal(rerr)
	}
	if rec.Status == holdout.StatusFrozen {
		t.Error("revision frozen by a record that should have been refused")
	}
	if n := w.wakes.Load(); n != 1 {
		t.Errorf("%d wakes, want 1 (the release wakes)", n)
	}
	// After the resume the fenced attempt is not charged: attempt 2 starts at once, no repair, no page.
	r.halt.halted.Store(false)
	r.mustReread()
	v := r.wantState("retrying")
	if v.Current == nil || v.Current.Attempt != 2 {
		t.Errorf("current = %+v, want attempt 2", v.Current)
	}
	if len(r.repairs.reqs) != 0 || len(r.pager.all()) != 0 {
		t.Errorf("repairs = %d, pages = %d, want none", len(r.repairs.reqs), len(r.pager.all()))
	}
}
