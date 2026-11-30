// Copyright 2026 The Lightsout Authors
// SPDX-License-Identifier: Apache-2.0

package acceptance_test

import (
	"context"
	"errors"
	"testing"
	"time"

	"github.com/elliott-davis/lightsout/internal/acceptance"
	"github.com/elliott-davis/lightsout/internal/holdout"
	"github.com/elliott-davis/lightsout/internal/loop"
)

func TestScheduler_NotAdmittedIssuesNoGrant(t *testing.T) { // P6, PIP-15
	t.Parallel()
	r := newRig(t)
	r.mergeAll()
	r.admit.refuse.Store(true)
	before := r.snap()
	_, err := r.fn()
	var re *loop.RetryError
	if !errors.As(err, &re) || !re.Deferred || !errors.Is(err, acceptance.ErrNotAdmitted) || !errors.Is(err, errNoRunner) {
		t.Fatalf("error = %v, want a deferral wrapping ErrNotAdmitted and the cause", err)
	}
	if got := r.snap(); got != before {
		t.Errorf("a refused admission changed state:\nbefore %+v\nafter  %+v", before, got)
	}
	if r.hc.grants.Load() != 0 || len(r.disp.all()) != 0 || len(r.cands.reqs) != 0 {
		t.Errorf("%d grants, %d jobs, %d candidate requests while not admitted", r.hc.grants.Load(), len(r.disp.all()), len(r.cands.reqs))
	}
	r.admit.refuse.Store(false)
	r.mustReread()
	if v := r.wantState("running"); v.Current.Attempt != 1 {
		t.Errorf("attempt = %d, want 1", v.Current.Attempt)
	}
}

func TestScheduler_NotAdmittedBeforeNextAttempt(t *testing.T) { // P6
	t.Parallel()
	r := newRig(t)
	r.startedRun()
	r.admit.refuse.Store(true)
	r.clock.Advance(61 * time.Minute) // attempt 1 lapses unopened
	before := r.snap()
	_, err := r.fn()
	var re *loop.RetryError
	if !errors.As(err, &re) || !re.Deferred || !errors.Is(err, acceptance.ErrNotAdmitted) {
		t.Fatalf("error = %v, want a deferral wrapping ErrNotAdmitted", err)
	}
	if got := r.snap(); got != before {
		t.Errorf("a refused admission changed state:\nbefore %+v\nafter  %+v", before, got)
	}
	if r.hc.grants.Load() != 1 || len(r.pager.all()) != 0 {
		t.Errorf("%d grants and %d pages while not admitted", r.hc.grants.Load(), len(r.pager.all()))
	}
	r.admit.refuse.Store(false)
	r.mustReread()
	if v := r.wantState("retrying"); v.Current.Attempt != 2 {
		t.Errorf("attempt = %d, want 2", v.Current.Attempt)
	}
}

func TestScheduler_DriverUnavailablePagesWithoutCharging(t *testing.T) { // PIP-15, P6
	t.Parallel()
	// This pins current behavior: an infrastructure failure holds the attempt until its report deadline and counts
	// toward MaxAttempts, and the owner is paged as runner-unavailable with no repair charged. WI-24ca and WI-24eba
	// are the planned exits (a release that does not wait for ReportBy, and a cause-aware block).
	r := newRig(t)
	r.startedRun()
	d := funcDriver(func(context.Context, acceptance.DriverInput, *holdout.Reader) (acceptance.Report, error) {
		return acceptance.Report{}, acceptance.ErrDriverUnavailable
	})
	rn := r.runnerFor(d, r.ho, acceptance.StoreWaker{Store: r.st, Forge: forgeName}, running{}, 0)
	for attempt := 1; attempt <= 3; attempt++ {
		jobs := r.disp.all()
		job := jobs[len(jobs)-1]
		if job.Attempt != attempt {
			t.Fatalf("latest job is attempt %d, want %d", job.Attempt, attempt)
		}
		if err := rn.Run(t.Context(), job); !errors.Is(err, acceptance.ErrDriverUnavailable) {
			t.Fatalf("attempt %d: %v", attempt, err)
		}
		r.clock.Advance(31 * time.Minute)
		r.mustReread()
	}
	v := r.wantState("blocked")
	if v.WaitReason != "runner-unavailable" || v.Repairs != 0 {
		t.Errorf("wait reason %q, repairs %d; want runner-unavailable and none", v.WaitReason, v.Repairs)
	}
	if pages := r.pager.all(); len(pages) != 1 || pages[0].Reason != acceptance.ReasonRunnerUnavailable {
		t.Errorf("pages = %+v", pages)
	}
	if len(r.repairs.all()) != 0 {
		t.Errorf("%d repairs requested", len(r.repairs.all()))
	}
}
