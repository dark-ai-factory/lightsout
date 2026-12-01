// Copyright 2026 The Lightsout Authors
// SPDX-License-Identifier: Apache-2.0

package acceptance_test

import (
	"context"
	"errors"
	"strings"
	"testing"

	"github.com/elliott-davis/lightsout/internal/acceptance"
	"github.com/elliott-davis/lightsout/internal/audit"
	"github.com/elliott-davis/lightsout/internal/holdout"
)

// haltOnOpenStore halts the installation (or makes its state unreadable) as OpenPinned is entered, then delegates: the
// runner's pre-check has passed, so only the store's own fence can stop the open.
type haltOnOpenStore struct {
	acceptance.RunnerStore
	r          *rig
	unreadable bool
}

func (s haltOnOpenStore) OpenPinned(ctx context.Context, c holdout.Credential, id string, n int, want holdout.JobPins) (*holdout.Reader, error) {
	if s.unreadable {
		s.r.halt.unreadable.Store(true)
	} else {
		s.r.halt.halted.Store(true)
	}
	return s.RunnerStore.OpenPinned(ctx, c, id, n, want)
}

func TestRunner_HaltOnEntryToOpenOpensNothing(t *testing.T) { // SEC-6, PIP-3
	t.Parallel()
	for _, unreadable := range []bool{false, true} {
		name := "halted"
		if unreadable {
			name = "unreadable"
		}
		t.Run(name, func(t *testing.T) {
			t.Parallel()
			r := newRig(t)
			r.startedRun()
			job := r.disp.all()[0]
			w := &countingWaker{Waker: acceptance.StoreWaker{Store: r.st, Forge: forgeName}}
			err := r.runnerWith(haltOnOpenStore{RunnerStore: r.ho, r: r, unreadable: unreadable}, w).Run(t.Context(), job)
			if !errors.Is(err, acceptance.ErrHalted) || !errors.Is(err, holdout.ErrHalted) {
				t.Fatalf("error = %v, want ErrHalted and holdout.ErrHalted", err)
			}
			if errors.Is(err, holdout.ErrDenied) {
				t.Errorf("error = %v, want not ErrDenied", err)
			}
			r.driver.mu.Lock()
			calls := r.driver.calls
			r.driver.mu.Unlock()
			if calls != 0 {
				t.Errorf("driver called %d times, want none", calls)
			}
			if n := w.wakes.Load(); n != 0 {
				t.Errorf("%d wakes, want none: nothing was opened or released", n)
			}
			wantNoReleaseTried(t, r)
			wantStillUnopened(t, r, job)
			wantRedispatchedAndPasses(t, r, job)
		})
	}
}

// wantNoReleaseTried checks that neither audit chain has a release entry.
func wantNoReleaseTried(t *testing.T, r *rig) {
	t.Helper()
	for _, set := range [][]audit.Entry{r.denials(), r.decisions()} {
		for i := range set {
			if strings.Contains(set[i].Target, "release") {
				t.Errorf("audit entry %q: no release should have been tried", set[i].Target)
			}
		}
	}
}

// wantStillUnopened checks that the store opened nothing and froze nothing.
func wantStillUnopened(t *testing.T, r *rig, job acceptance.Job) {
	t.Helper()
	res, err := r.ho.RunResult(t.Context(), "scheduler", job.RunID)
	if err != nil {
		t.Fatal(err)
	}
	if a := res.Attempts[0]; a.Opened || a.Released != "" || a.Recorded || res.Final {
		t.Errorf("attempt = %+v, final = %v; want unopened and unreleased", a, res.Final)
	}
	rec, err := r.ho.Read(t.Context(), "qe", r.suite, r.rev)
	if err != nil {
		t.Fatal(err)
	}
	if rec.Status == holdout.StatusFrozen {
		t.Error("revision frozen by an open that should have been refused")
	}
}

// wantRedispatchedAndPasses resumes, expects the scheduler to send the same unopened attempt again, and runs it to a pass.
func wantRedispatchedAndPasses(t *testing.T, r *rig, job acceptance.Job) {
	t.Helper()
	r.halt.halted.Store(false)
	r.halt.unreadable.Store(false)
	r.mustReread()
	jobs := r.disp.all()
	if last := jobs[len(jobs)-1]; len(jobs) < 2 || last.Attempt != 1 || last.RunID != job.RunID {
		t.Fatalf("jobs = %+v, want attempt 1 dispatched again", jobs)
	}
	r.finishRun(allPass())
	r.wantState("passed")
	if len(r.repairs.reqs) != 0 || len(r.pager.all()) != 0 {
		t.Errorf("repairs = %d, pages = %d, want none", len(r.repairs.reqs), len(r.pager.all()))
	}
}
