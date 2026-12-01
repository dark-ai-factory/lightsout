// Copyright 2026 The Lightsout Authors
// SPDX-License-Identifier: Apache-2.0

package acceptance_test

import (
	"context"
	"errors"
	"slices"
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
	t0 := r.now()
	r.mustReread() // AC8: the refusal commits as an ordinary wait
	v := r.wantState("waiting")
	if v.AdmissionWait == nil || v.AdmissionWait.Since != t0.Format(time.RFC3339Nano) || v.AdmissionWait.Paged {
		t.Errorf("admission wait = %+v, want an unpaged episode since %v", v.AdmissionWait, t0)
	}
	if after, ok := r.openAfter(r.issue.Number); !ok || !after.Equal(t0.Add(r.cfg.PollEvery)) {
		t.Errorf("open-set entry due %v (%v), want now + PollEvery", after, ok)
	}
	if n := len(r.comments()); n != 0 {
		t.Errorf("%d comments, want none", n)
	}
	if n := len(r.pager.all()); n != 0 {
		t.Errorf("%d pages, want none", n)
	}
	if es := r.acceptanceAudit(""); len(es) != 0 {
		t.Errorf("%d audit records, want none", len(es))
	}
	if ls := r.labels(); !slices.Equal(ls, []string{"lightsout:acceptance-waiting"}) {
		t.Errorf("labels = %v, want acceptance-waiting", ls)
	}
	if r.hc.grants.Load() != 0 || len(r.disp.all()) != 0 || len(r.cands.reqs) != 0 {
		t.Errorf("%d grants, %d jobs, %d candidate requests while not admitted", r.hc.grants.Load(), len(r.disp.all()), len(r.cands.reqs))
	}
	r.admit.refuse.Store(false)
	r.mustReread()
	if v := r.wantState("running"); v.Current.Attempt != 1 || v.AdmissionWait != nil {
		t.Errorf("attempt = %d, admission wait = %+v; want attempt 1 and none", v.Current.Attempt, v.AdmissionWait)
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
	// An infrastructure failure releases the attempt as `unavailable` and wakes the scheduler. It counts toward
	// MaxAttempts, but the next attempt waits an exponential backoff from the release, and the owner is paged as
	// runner-unavailable with no repair charged, long before the first report deadline. WI-24ca is done here; WI-24eba is
	// still the exit (a cause-aware block).
	r := newRig(t)
	r.startedRun()
	start := r.now()
	d := funcDriver(func(context.Context, acceptance.DriverInput, *holdout.Reader) (acceptance.Report, error) {
		return acceptance.Report{}, acceptance.ErrDriverUnavailable
	})
	rn := r.runnerFor(d, r.ho, acceptance.StoreWaker{Store: r.st, Forge: forgeName}, running{}, 0)
	backoff := acceptance.DefaultRetryBackoff
	for attempt := 1; attempt <= 3; attempt++ {
		jobs := r.disp.unique()
		job := jobs[len(jobs)-1]
		if job.Attempt != attempt {
			t.Fatalf("latest job is attempt %d, want %d", job.Attempt, attempt)
		}
		if err := rn.Run(t.Context(), job); !errors.Is(err, acceptance.ErrDriverUnavailable) {
			t.Fatalf("attempt %d: %v", attempt, err)
		}
		if a := r.attempts(); a[attempt-1].Released != holdout.ReleaseUnavailable {
			t.Fatalf("attempt %d = %+v, want released unavailable", attempt, a[attempt-1])
		}
		r.mustReread() // the wake
		if attempt == 3 {
			break
		}
		// The next attempt waits ReleasedAt + backoff, doubled for each charged attempt.
		until := r.now().Add(backoff << (attempt - 1))
		if after, ok := r.openAfter(r.issue.Number); !ok || !after.Equal(until) {
			t.Fatalf("attempt %d: next look %v (%v), want %v", attempt, after, ok, until)
		}
		r.clock.Advance(until.Sub(r.now()) - time.Second)
		r.mustReread()
		if n := r.hc.grants.Load(); n != int64(attempt) {
			t.Fatalf("a grant was issued %v before the backoff ended: %d grants", time.Second, n)
		}
		r.clock.Advance(time.Second)
		r.mustReread()
		if n := r.hc.grants.Load(); n != int64(attempt)+1 {
			t.Fatalf("%d grants after the backoff, want %d", n, attempt+1)
		}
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
	bound := backoff*(1<<(r.cfg.MaxAttempts-1)-1) + time.Duration(r.cfg.MaxAttempts)*r.cfg.PollEvery
	if d := r.now().Sub(start); d > bound || d >= 30*time.Minute {
		t.Errorf("the page came %v after the start, want at most %v and below the first report deadline", d, bound)
	}
}
