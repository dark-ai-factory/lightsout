// Copyright 2026 The Lightsout Authors
// SPDX-License-Identifier: Apache-2.0

package acceptance_test

import (
	"context"
	"errors"
	"strconv"
	"strings"
	"testing"
	"time"

	"github.com/google/go-cmp/cmp"

	"github.com/elliott-davis/lightsout/internal/acceptance"
	"github.com/elliott-davis/lightsout/internal/acceptance/dispatch"
	"github.com/elliott-davis/lightsout/internal/forge"
	"github.com/elliott-davis/lightsout/internal/holdout"
	"github.com/elliott-davis/lightsout/internal/loop"
)

const awaitingRunnerText = "Acceptance is waiting: no runner has been free to retry this run, so the owner was paged. The retry starts when a runner is free. The feature stays dark.\n\n"

// wedgedRig is a started run whose pool refuses admission.
func wedgedRig(t *testing.T) *rig {
	t.Helper()
	r := newRig(t)
	r.startedRun()
	r.admit.refuse.Store(true)
	return r
}

// wantDeferral checks that a pass defers on a refused admission and leaves everything unchanged.
func (r *rig) wantDeferral(cause error) {
	r.t.Helper()
	before := r.snap()
	_, err := r.fn()
	var re *loop.RetryError
	if !errors.As(err, &re) || !re.Deferred || !errors.Is(err, acceptance.ErrNotAdmitted) || !errors.Is(err, cause) {
		r.t.Fatalf("error = %v, want a deferral wrapping ErrNotAdmitted and %v", err, cause)
	}
	got := r.snap()
	got.settles = before.settles // settling an opened attempt past its deadline is a store call, not a change of state
	if got != before {
		r.t.Errorf("a deferral changed state:\nbefore %+v\nafter  %+v", before, got)
	}
}

func (r *rig) wedgeAudits() []map[string]string {
	var out []map[string]string
	es := r.acceptanceAudit("")
	for i := range es {
		if es[i].Attrs["basis"] == "admission-wedged" {
			out = append(out, es[i].Attrs)
		}
	}
	return out
}

// wedgeReceipts are the bodies of the awaiting-runner receipts of every attempt of the current run.
func (r *rig) wedgeReceipts() []string {
	var out []string
	runID := r.row().Current.RunID
	cs := r.comments()
	for i := range cs {
		for n := 1; n <= 10; n++ {
			if strings.HasPrefix(cs[i].Body, acceptance.MarkerLine(runID, "awaiting-runner-"+strconv.Itoa(n))) {
				out = append(out, cs[i].Body)
			}
		}
	}
	return out
}

func (r *rig) wantOneWedgeReceipt() {
	r.t.Helper()
	v := r.row()
	c := v.Current
	want := acceptance.MarkerLine(c.RunID, "awaiting-runner-"+strconv.Itoa(c.Attempt+1)) + "\n" + awaitingRunnerText +
		"- run: `" + c.RunID + "` (attempt " + strconv.Itoa(c.Attempt) + ")\n" +
		"- candidate: `" + c.Record.CandidateSHA + "`\n" +
		"- artifact: `" + c.Record.ArtifactDigest + "`\n" +
		"- switch config: `" + c.Record.SwitchConfigDigest + "`\n" +
		"- suite revision: `" + strconv.Itoa(c.SuiteNumber) + "`\n" +
		"- intent revision: `" + c.Record.IntentRevision + "`\n"
	got := r.wedgeReceipts()
	if len(got) != 1 {
		r.t.Fatalf("%d awaiting-runner receipts, want 1", len(got))
	}
	for _, body := range got {
		if diff := cmp.Diff(want, body); diff != "" {
			r.t.Errorf("receipt mismatch (-want +got):\n%s", diff)
		}
	}
}

func TestScheduler_AdmissionWedgePagesOwner(t *testing.T) { // PIP-15, P6 (AC1)
	t.Parallel()
	r := wedgedRig(t)
	before := r.row()
	r.clock.Advance(60*time.Minute + acceptance.DefaultAdmissionWait)
	r.mustReread()
	v := r.row()
	if v.State != before.State || v.WaitReason != "awaiting-runner" || v.Current.RunID != before.Current.RunID || v.Current.Attempt != before.Current.Attempt {
		t.Errorf("row = state %q wait %q run %q attempt %d; want state %q, awaiting-runner, same run and attempt", v.State, v.WaitReason, v.Current.RunID, v.Current.Attempt, before.State)
	}
	want := acceptance.Page{
		Key: "acceptance-page:admission-wedged:" + v.Current.RunID + ":" + strconv.Itoa(v.Current.Attempt+1), Repo: r.repo, Issue: r.issue.Number, Feature: r.issue.NodeID,
		Reason: acceptance.ReasonAdmissionWedged, RunRef: v.Current.RunID,
	}
	if diff := cmp.Diff([]acceptance.Page{want}, r.pager.all()); diff != "" {
		t.Errorf("pages (-want +got):\n%s", diff)
	}
	if want.Reason != "acceptance-admission-wedged" {
		t.Errorf("reason = %q", want.Reason)
	}
	if n := r.hc.grants.Load(); n != 1 {
		t.Errorf("%d grants, want 1", n)
	}
	if n := len(r.disp.unique()); n != 1 {
		t.Errorf("%d jobs, want 1", n)
	}
	if a := r.wedgeAudits(); len(a) != 1 || a[0]["wait_reason"] != "awaiting-runner" {
		t.Errorf("wedge audit records = %v, want one", a)
	}
	r.wantOneWedgeReceipt()
	if after, ok := r.openAfter(r.issue.Number); !ok || !after.Equal(r.now().Add(time.Minute)) {
		t.Errorf("open-set entry due %v (%v), want now + PollEvery", after, ok)
	}
}

func TestScheduler_AdmissionWedgePagesOnce(t *testing.T) { // P6 (AC2)
	t.Parallel()
	r := wedgedRig(t)
	r.clock.Advance(60*time.Minute + acceptance.DefaultAdmissionWait)
	r.mustReread()
	r.wantOneWedgeReceipt()
	before := r.snap()
	rowBefore := r.row()
	for range 3 {
		r.clock.Advance(time.Minute)
		r.mustReread()
	}
	if n := len(r.pager.all()); n != 1 {
		t.Errorf("%d pages, want 1", n)
	}
	if a := r.wedgeAudits(); len(a) != 1 {
		t.Errorf("%d wedge audit records, want 1", len(a))
	}
	r.wantOneWedgeReceipt()
	after := r.snap()
	after.open, before.open = "", "" // the next look moves with the clock
	if diff := cmp.Diff(before, after, cmp.AllowUnexported(snap{})); diff != "" {
		t.Errorf("state changed (-before +after):\n%s", diff)
	}
	if v := r.row(); v.State != rowBefore.State || v.WaitReason != "awaiting-runner" || v.Current.Attempt != rowBefore.Current.Attempt {
		t.Errorf("row changed: %+v", v)
	}
}

func TestScheduler_AdmissionRefusedWithinWaitDefers(t *testing.T) { // P6 (AC3)
	t.Parallel()
	r := wedgedRig(t)
	r.clock.Advance(60*time.Minute + acceptance.DefaultAdmissionWait - time.Second)
	r.wantDeferral(errNoRunner)
	if n := len(r.pager.all()); n != 0 {
		t.Errorf("%d pages within the wait", n)
	}
}

func TestScheduler_AdmissionWaitCountsFromDue(t *testing.T) { // P6 (AC4)
	t.Parallel()
	const wait = 10 * time.Minute
	cfg := func(c *acceptance.Config) { c.AdmissionWait = wait }
	cases := []struct {
		name string
		// setup returns the rig and the due time, with admission refused.
		setup func(t *testing.T) (*rig, time.Time)
	}{
		{"unopened", func(t *testing.T) (*rig, time.Time) {
			t.Helper()
			r := newRigCfg(t, nil, cfg)
			r.startedRun()
			r.admit.refuse.Store(true)
			a := r.attempts()
			return r, a[len(a)-1].ExpiresAt
		}},
		{"opened and unreported", func(t *testing.T) (*rig, time.Time) {
			t.Helper()
			r := newRigCfg(t, nil, cfg)
			r.startedRun()
			r.openFirstAttempt()
			r.admit.refuse.Store(true)
			a := r.attempts()
			last := a[len(a)-1]
			if !last.Opened || last.ReportBy.IsZero() {
				t.Fatalf("attempt = %+v, want opened with a ReportBy", last)
			}
			return r, last.ReportBy
		}},
		{"released unavailable", func(t *testing.T) (*rig, time.Time) {
			t.Helper()
			r := newRigCfg(t, nil, cfg)
			r.startedRun()
			d := funcDriver(func(context.Context, acceptance.DriverInput, *holdout.Reader) (acceptance.Report, error) {
				return acceptance.Report{}, acceptance.ErrDriverUnavailable
			})
			rn := r.runnerFor(d, r.ho, acceptance.StoreWaker{Store: r.st, Forge: forgeName}, running{}, 0)
			if err := rn.Run(t.Context(), r.disp.unique()[0]); !errors.Is(err, acceptance.ErrDriverUnavailable) {
				t.Fatalf("run = %v", err)
			}
			a := r.attempts()
			last := a[len(a)-1]
			if last.Released != holdout.ReleaseUnavailable {
				t.Fatalf("attempt = %+v, want released unavailable", last)
			}
			r.admit.refuse.Store(true)
			return r, last.ReleasedAt.Add(acceptance.DefaultRetryBackoff)
		}},
		{"released pins", func(t *testing.T) (*rig, time.Time) {
			t.Helper()
			r := newRigCfg(t, func(d *acceptance.Deps) { d.Dispatcher = tamperDispatcher{d.Dispatcher} }, cfg)
			r.startedRun()
			rn := r.runnerFor(r.driver, r.ho, acceptance.StoreWaker{Store: r.st, Forge: forgeName}, running{}, 0)
			if err := rn.Run(t.Context(), r.disp.unique()[0]); !errors.Is(err, holdout.ErrDenied) {
				t.Fatalf("run = %v, want a denial", err)
			}
			a := r.attempts()
			last := a[len(a)-1]
			if last.Released != holdout.ReleasePins {
				t.Fatalf("attempt = %+v, want released pins", last)
			}
			r.admit.refuse.Store(true)
			return r, last.ReleasedAt.Add(acceptance.DefaultRetryBackoff)
		}},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			r, due := tc.setup(t)
			r.clock.Advance(due.Add(wait - time.Second).Sub(r.now()))
			r.wantDeferral(errNoRunner)
			if n := len(r.pager.all()); n != 0 {
				t.Fatalf("%d pages before the bound", n)
			}
			r.clock.Advance(time.Second)
			r.mustReread()
			if pages := r.pager.all(); len(pages) != 1 || pages[0].Reason != acceptance.ReasonAdmissionWedged {
				t.Fatalf("pages = %+v, want one wedge page", pages)
			}
		})
	}
}

func TestScheduler_AdmissionWedgeRecoversWhenAdmitted(t *testing.T) { // PIP-15, P6 (AC5)
	t.Parallel()
	r := wedgedRig(t)
	r.clock.Advance(60*time.Minute + acceptance.DefaultAdmissionWait)
	r.mustReread()
	r.admit.refuse.Store(false)
	r.clock.Advance(time.Minute)
	r.mustReread()
	v := r.wantState("retrying")
	if v.WaitReason != "" || v.Current.Attempt != 2 {
		t.Errorf("wait %q attempt %d, want none and 2", v.WaitReason, v.Current.Attempt)
	}
	if n := r.hc.grants.Load(); n != 2 {
		t.Errorf("%d grants, want 2", n)
	}
	var retry int
	for _, c := range r.comments() {
		if strings.HasPrefix(c.Body, acceptance.MarkerLine(v.Current.RunID, "retry-2")) {
			retry++
		}
	}
	if retry != 1 {
		t.Errorf("%d retry-2 receipts, want 1", retry)
	}
	if n := len(r.pager.all()); n != 1 {
		t.Errorf("%d pages, want 1", n)
	}
	if recs := r.retryRecords(); len(recs) != 1 || recs[0]["charged"] != "1" {
		t.Errorf("retry records = %v, want one with charged 1", recs)
	}
}

func TestScheduler_HaltedAdmissionNeverPagesWedge(t *testing.T) { // SEC-6, P6 (AC6)
	t.Parallel()
	t.Run("admission refused for the halt", func(t *testing.T) {
		t.Parallel()
		r := wedgedRig(t)
		cause := errors.Join(errNoRunner, loop.ErrHalted)
		r.admit.cause.Store(&cause)
		r.clock.Advance(60*time.Minute + 2*acceptance.DefaultAdmissionWait)
		r.wantDeferral(loop.ErrHalted)
		if n := len(r.pager.all()); n != 0 {
			t.Errorf("%d pages", n)
		}
		if n := len(r.wedgeReceipts()); n != 0 {
			t.Errorf("%d wedge receipts", n)
		}
	})
	t.Run("halt flips between admit and page", func(t *testing.T) {
		t.Parallel()
		r := wedgedRig(t)
		r.admit.onRefuse = func() { r.halt.halted.Store(true) }
		r.clock.Advance(60*time.Minute + 2*acceptance.DefaultAdmissionWait)
		before := r.snap()
		_, err := r.fn()
		if !errors.Is(err, loop.ErrHalted) {
			t.Fatalf("error = %v, want a halt deferral", err)
		}
		if got := r.snap(); got != before {
			t.Errorf("state changed:\nbefore %+v\nafter  %+v", before, got)
		}
		if n := len(r.pager.all()); n != 0 {
			t.Errorf("%d pages", n)
		}
		if n := len(r.wedgeReceipts()); n != 0 {
			t.Errorf("%d wedge receipts", n)
		}
	})
}

// hungRunner blocks every job on a channel and ignores ctx, as an adapter that does not honor cancellation.
type hungRunner struct {
	started chan struct{}
	hang    chan struct{}
}

func (h hungRunner) Run(context.Context, acceptance.Job) error {
	h.started <- struct{}{}
	<-h.hang
	return nil
}

func TestScheduler_HungRunnerWedgesPoolPagesOwner(t *testing.T) { // PIP-15, P6 (AC7)
	t.Parallel()
	h := hungRunner{started: make(chan struct{}, 1), hang: make(chan struct{})}
	var r *rig
	r, pool, _ := newPoolRigRunner(t, 1, h, nil)
	// Registered after the pool's cleanup, so it runs first and frees the worker before the pool waits on it.
	t.Cleanup(func() { close(h.hang) })
	r.startedRun()
	if err := pool.Dispatch(t.Context(), acceptance.Job{RunID: "other-run", Attempt: 1}); err != nil {
		t.Fatal(err)
	}
	<-h.started // the only worker is now held by a runner that ignores ctx
	if _, err := pool.Admit(t.Context()); !errors.Is(err, dispatch.ErrBusy) {
		t.Fatalf("Admit = %v, want ErrBusy", err)
	}
	r.clock.Advance(60*time.Minute + acceptance.DefaultAdmissionWait - time.Second)
	r.wantDeferral(dispatch.ErrBusy)
	r.clock.Advance(time.Second)
	r.mustReread()
	if pages := r.pager.all(); len(pages) != 1 || pages[0].Reason != acceptance.ReasonAdmissionWedged {
		t.Fatalf("pages = %+v, want one wedge page", pages)
	}
	if v := r.row(); v.WaitReason != "awaiting-runner" {
		t.Errorf("wait reason = %q", v.WaitReason)
	}
}

func TestNew_AdmissionWaitConfig(t *testing.T) { // P6 (AC8)
	t.Parallel()
	t.Run("negative is rejected", func(t *testing.T) {
		t.Parallel()
		r := newRig(t)
		cfg := r.cfg
		cfg.AdmissionWait = -time.Second
		_, err := acceptance.New(r.deps, cfg)
		if err == nil {
			t.Fatal("a negative AdmissionWait was accepted")
		}
		if !strings.Contains(err.Error(), "negative configuration") {
			t.Errorf("error = %v, want it to name the negative configuration", err)
		}
	})
	t.Run("not above twice PollEvery is rejected", func(t *testing.T) {
		t.Parallel()
		r := newRig(t)
		cfg := r.cfg
		cfg.PollEvery = time.Hour
		cfg.AdmissionWait = 2 * time.Hour
		_, err := acceptance.New(r.deps, cfg)
		if err == nil || !strings.Contains(err.Error(), "must exceed twice PollEvery") {
			t.Errorf("error = %v, want the AdmissionWait/PollEvery rejection", err)
		}
	})
	t.Run("a huge PollEvery is rejected without overflow", func(t *testing.T) {
		t.Parallel()
		r := newRig(t)
		cfg := r.cfg
		cfg.PollEvery = time.Duration(1 << 62)
		cfg.AdmissionWait = 0
		_, err := acceptance.New(r.deps, cfg)
		if err == nil || !strings.Contains(err.Error(), "AdmissionWait") || !strings.Contains(err.Error(), "must exceed twice PollEvery") {
			t.Errorf("error = %v, want the AdmissionWait/PollEvery rejection", err)
		}
	})
	t.Run("just above twice PollEvery is accepted", func(t *testing.T) {
		t.Parallel()
		r := newRig(t)
		cfg := r.cfg
		cfg.PollEvery = time.Hour
		cfg.AdmissionWait = 2*time.Hour + time.Second
		if _, err := acceptance.New(r.deps, cfg); err != nil {
			t.Errorf("error = %v, want none", err)
		}
	})
	for _, tc := range []struct {
		name string
		cfg  func(*acceptance.Config)
		wait time.Duration
	}{
		{"zero means 2h", nil, 2 * time.Hour},
		{"custom 10m", func(c *acceptance.Config) { c.AdmissionWait = 10 * time.Minute }, 10 * time.Minute},
	} {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			r := newRigCfg(t, nil, tc.cfg)
			r.startedRun()
			r.admit.refuse.Store(true)
			due := r.attempts()[0].ExpiresAt
			r.clock.Advance(due.Add(tc.wait - time.Second).Sub(r.now()))
			r.wantDeferral(errNoRunner)
			r.clock.Advance(time.Second)
			r.mustReread()
			if n := len(r.pager.all()); n != 1 {
				t.Errorf("%d pages at the bound, want 1", n)
			}
		})
	}
}

func TestScheduler_AdmissionWedgePagerErrorRetries(t *testing.T) { // P6 (AC9)
	t.Parallel()
	r := wedgedRig(t)
	r.clock.Advance(60*time.Minute + acceptance.DefaultAdmissionWait)
	r.pager.fail.Store(true)
	before := r.snap()
	auditsBefore := len(r.acceptanceAudit(""))
	if _, err := r.fn(); err == nil {
		t.Fatal("a failed page was not an error")
	}
	if got := r.snap(); got != before {
		t.Errorf("state changed:\nbefore %+v\nafter  %+v", before, got)
	}
	if n := len(r.acceptanceAudit("")); n != auditsBefore {
		t.Errorf("%d audit records, want %d", n, auditsBefore)
	}
	if n := len(r.pager.all()) + len(r.wedgeReceipts()); n != 0 {
		t.Errorf("%d pages and receipts after a failed page", n)
	}
	r.pager.fail.Store(false)
	r.mustReread()
	if n := len(r.pager.all()); n != 1 {
		t.Errorf("%d pages, want 1", n)
	}
	if v := r.row(); v.WaitReason != "awaiting-runner" {
		t.Errorf("wait reason = %q", v.WaitReason)
	}
	if a := r.wedgeAudits(); len(a) != 1 {
		t.Errorf("%d wedge audit records, want 1", len(a))
	}
	r.wantOneWedgeReceipt()
}

func TestScheduler_AdmissionWedgePagesEachEpisode(t *testing.T) { // P6, PIP-15
	t.Parallel()
	r := wedgedRig(t)
	runID := r.row().Current.RunID
	r.clock.Advance(60*time.Minute + acceptance.DefaultAdmissionWait)
	r.mustReread()
	if n := len(r.pager.all()); n != 1 {
		t.Fatalf("%d pages after the first wedge, want 1", n)
	}
	r.admit.refuse.Store(false)
	r.clock.Advance(time.Minute)
	r.mustReread()
	if v := r.wantState("retrying"); v.Current.Attempt != 2 {
		t.Fatalf("attempt = %d, want 2", v.Current.Attempt)
	}
	r.admit.refuse.Store(true)
	due := r.attempts()[1].ExpiresAt
	r.clock.Advance(due.Add(acceptance.DefaultAdmissionWait - time.Second).Sub(r.now()))
	r.wantDeferral(errNoRunner)
	r.clock.Advance(time.Second)
	r.mustReread()
	pages := r.pager.all()
	if len(pages) != 2 || pages[0].Key == pages[1].Key {
		t.Fatalf("pages = %+v, want 2 with distinct keys", pages)
	}
	for i, want := range []string{"acceptance-page:admission-wedged:" + runID + ":2", "acceptance-page:admission-wedged:" + runID + ":3"} {
		if pages[i].Key != want {
			t.Errorf("page %d key = %q, want %q", i, pages[i].Key, want)
		}
	}
	markers := map[string]bool{}
	for _, b := range r.wedgeReceipts() {
		markers[strings.SplitN(b, "\n", 2)[0]] = true
	}
	if len(markers) != 2 {
		t.Errorf("%d distinct awaiting-runner markers, want 2", len(markers))
	}
	if strings.Contains(r.logs.String(), "acceptance_receipt_mismatch") {
		t.Error("a receipt mismatch was logged")
	}
	if a := r.wedgeAudits(); len(a) != 2 {
		t.Errorf("%d wedge audit records, want 2", len(a))
	}
}

func TestScheduler_AdmissionWedgeReopenDoesNotRepage(t *testing.T) { // P6
	t.Parallel()
	r := wedgedRig(t)
	r.clock.Advance(60*time.Minute + acceptance.DefaultAdmissionWait)
	r.mustReread()
	if err := r.fg.SetIssueState(t.Context(), r.repo, r.issue.Number, forge.IssueClosed); err != nil {
		t.Fatal(err)
	}
	r.mustReread()
	if err := r.fg.SetIssueState(t.Context(), r.repo, r.issue.Number, forge.IssueOpen); err != nil {
		t.Fatal(err)
	}
	r.clock.Advance(time.Minute)
	r.mustReread()
	if n := len(r.pager.all()); n != 1 {
		t.Errorf("%d page calls, want 1", n)
	}
	r.wantOneWedgeReceipt()
	if a := r.wedgeAudits(); len(a) != 1 {
		t.Errorf("%d wedge audit records, want 1", len(a))
	}
	if v := r.row(); v.WaitReason != "awaiting-runner" {
		t.Errorf("wait reason = %q, want awaiting-runner", v.WaitReason)
	}
}
