// Copyright 2026 The Lightsout Authors
// SPDX-License-Identifier: Apache-2.0

package acceptance_test

import (
	"errors"
	"strconv"
	"strings"
	"testing"
	"time"

	"github.com/google/go-cmp/cmp"

	"github.com/elliott-davis/lightsout/internal/acceptance"
	"github.com/elliott-davis/lightsout/internal/audit"
	"github.com/elliott-davis/lightsout/internal/forge"
	"github.com/elliott-davis/lightsout/internal/holdout"
	"github.com/elliott-davis/lightsout/internal/intake"
	"github.com/elliott-davis/lightsout/internal/loop"
)

const admissionPagedText = "Acceptance is waiting: no runner has been free to start a run, so the owner was paged. The run starts when a runner is free. The feature stays dark.\n"

// grantWedgeRig is a feature that is merged and ready to start, whose pool refuses admission.
func grantWedgeRig(t *testing.T) *rig {
	t.Helper()
	r := newRig(t)
	r.mergeAll()
	r.admit.refuse.Store(true)
	return r
}

func (r *rig) admissionScope() string {
	return r.issue.NodeID + "@" + string(r.repo) + "#" + strconv.Itoa(r.issue.Number)
}

func (r *rig) admissionPageKey(since time.Time) string {
	return "acceptance-page:admission-wedged:" + r.admissionScope() + ":" + strconv.FormatInt(since.UnixNano(), 10)
}

// admissionPagedReceipts are the bodies of the admission-paged receipts.
func (r *rig) admissionPagedReceipts() []string {
	var out []string
	cs := r.comments()
	for i := range cs {
		if strings.Contains(cs[i].Body, r.admissionScope()+":admission-paged-") {
			out = append(out, cs[i].Body)
		}
	}
	return out
}

// admissionWedgedEntries are the audit records of the admission-wedged basis that carry no run (the grant path's).
func (r *rig) admissionWedgedEntries() []audit.Entry {
	var out []audit.Entry
	es := r.acceptanceAudit("")
	for i := range es {
		if es[i].Attrs["basis"] == "admission-wedged" && es[i].Attrs["run_id"] == "" {
			out = append(out, es[i])
		}
	}
	return out
}

func (r *rig) wantNoAdmissionPage() {
	r.t.Helper()
	if n := len(r.pager.all()); n != 0 {
		r.t.Errorf("%d pages, want none", n)
	}
	if n := len(r.admissionPagedReceipts()); n != 0 {
		r.t.Errorf("%d admission-paged receipts, want none", n)
	}
	if n := len(r.admissionWedgedEntries()); n != 0 {
		r.t.Errorf("%d admission-wedged records, want none", n)
	}
}

// wantAdmissionPages checks the exact pages, receipts and audit records of the episodes that began at the given times.
func (r *rig) wantAdmissionPages(since ...time.Time) {
	r.t.Helper()
	var wantPages []acceptance.Page
	var wantBodies []string
	for _, s := range since {
		wantPages = append(wantPages, acceptance.Page{
			Key: r.admissionPageKey(s), Repo: r.repo, Issue: r.issue.Number, Feature: r.issue.NodeID, Reason: acceptance.ReasonAdmissionWedged,
		})
		wantBodies = append(wantBodies, acceptance.MarkerLine(r.admissionScope(), "admission-paged-"+strconv.FormatInt(s.UnixNano(), 10))+"\n"+admissionPagedText)
	}
	if diff := cmp.Diff(wantPages, r.pager.all()); diff != "" {
		r.t.Errorf("pages (-want +got):\n%s", diff)
	}
	if diff := cmp.Diff(wantBodies, r.admissionPagedReceipts()); diff != "" {
		r.t.Errorf("receipts (-want +got):\n%s", diff)
	}
	es := r.admissionWedgedEntries()
	if len(es) != len(since) {
		r.t.Fatalf("%d admission-wedged records, want %d", len(es), len(since))
	}
	for i, s := range since {
		if a := es[i].Attrs; a["wait_reason"] != "awaiting-runner" || a["waiting_since"] != s.Format(time.RFC3339Nano) {
			r.t.Errorf("record %d attrs = %v, want awaiting-runner since %v", i, a, s)
		}
	}
}

func TestScheduler_GrantAdmissionWedgePagesOwnerOnce(t *testing.T) { // PIP-15, P6 (AC1)
	t.Parallel()
	r := grantWedgeRig(t)
	t0 := r.now()
	r.mustReread()
	if v := r.wantState("waiting"); v.AdmissionWait == nil || v.AdmissionWait.Since != t0.Format(time.RFC3339Nano) || v.AdmissionWait.Paged {
		t.Fatalf("row = %+v, want an unpaged episode since t0", v)
	}
	r.wantNoAdmissionPage()
	r.clock.Advance(acceptance.DefaultAdmissionWait - time.Second)
	r.mustReread()
	r.wantNoAdmissionPage()
	r.clock.Advance(time.Second)
	r.mustReread()
	r.wantAdmissionPages(t0)
	es := r.admissionWedgedEntries()
	if es[0].Target != "waiting" || es[0].Attrs["from"] != "waiting" {
		t.Errorf("record target %q from %q, want waiting from waiting", es[0].Target, es[0].Attrs["from"])
	}
	v := r.wantState("waiting")
	if v.WaitReason != "awaiting-runner" || v.AdmissionWait == nil || !v.AdmissionWait.Paged || v.AdmissionWait.Since != t0.Format(time.RFC3339Nano) {
		t.Errorf("row = %+v, want waiting, awaiting-runner, paged since t0", v)
	}
	if after, ok := r.openAfter(r.issue.Number); !ok || !after.Equal(r.now().Add(r.cfg.PollEvery)) {
		t.Errorf("open-set entry due %v (%v), want now + PollEvery", after, ok)
	}
	if ls := r.labels(); len(ls) != 1 || ls[0] != "lightsout:acceptance-waiting" {
		t.Errorf("labels = %v, want acceptance-waiting", ls)
	}
	for range 5 {
		r.clock.Advance(time.Hour)
		r.mustReread()
	}
	r.wantAdmissionPages(t0)
	if r.hc.grants.Load() != 0 || len(r.disp.all()) != 0 {
		t.Errorf("%d grants and %d jobs while not admitted", r.hc.grants.Load(), len(r.disp.all()))
	}
	r.admit.admitAgain()
	r.mustReread()
	if v := r.wantState("running"); v.AdmissionWait != nil {
		t.Errorf("admission wait = %+v, want it cleared when the run started", v.AdmissionWait)
	}
	r.wantAdmissionPages(t0)
}

func TestScheduler_HungFinishedRunWedgesPoolPagesNewRun(t *testing.T) { // PIP-15, P6 (AC2)
	t.Parallel()
	h := hungRunner{started: make(chan struct{}, 1), hang: make(chan struct{})}
	r, pool, _ := newPoolRigRunner(t, 1, h, nil)
	// Registered after the pool's cleanup, so it runs first and frees the worker before the pool waits on it.
	t.Cleanup(func() { close(h.hang) })
	r.mergeAll()
	if err := pool.Dispatch(t.Context(), acceptance.Job{RunID: "finished-run", Attempt: 1}); err != nil {
		t.Fatal(err)
	}
	<-h.started // the only worker is held by a runner that ignores ctx
	t0 := r.now()
	r.mustReread()
	if v := r.wantState("waiting"); v.AdmissionWait == nil || v.AdmissionWait.Since != t0.Format(time.RFC3339Nano) {
		t.Fatalf("row = %+v, want an episode since t0", v)
	}
	r.clock.Advance(acceptance.DefaultAdmissionWait - time.Second)
	r.mustReread()
	r.wantNoAdmissionPage()
	r.clock.Advance(time.Second)
	r.mustReread()
	r.wantAdmissionPages(t0)
	if v := r.wantState("waiting"); v.WaitReason != "awaiting-runner" {
		t.Errorf("wait reason = %q", v.WaitReason)
	}
	if pages := r.pager.all(); len(pages) != 1 || pages[0].RunRef != "" {
		t.Errorf("pages = %+v, want one with no run reference", pages)
	}
}

func TestScheduler_GrantAdmissionWedgeEveryStartPath(t *testing.T) { // PIP-15, P6 (AC3)
	t.Parallel()
	for _, tc := range []struct {
		name  string
		setup func(r *rig)
		from  string
		want  string // the state the page commits
		wait  string // the state after admission succeeds
	}{
		{
			name: "repair rerun",
			setup: func(r *rig) {
				r.startedRun()
				r.failAndRepair()
				r.admit.refuse.Store(true)
				r.repairMerge(103, sha4)
			},
			from: "repairing", want: "repairing", wait: "running",
		},
		{
			name: "plan change after a pass",
			setup: func(r *rig) {
				r.startedRun()
				r.plans.edit(func(v *intake.PlanView) {
					v.Revision = "plan-r2"
					v.Committed.PlanRevision = "plan-r2"
				})
				r.admit.refuse.Store(true)
				r.finishRun(allPass())
			},
			from: "passed", want: "waiting", wait: "running",
		},
		{
			name: "after a runner lift",
			// setup is nil: the rig comes from runnerGoneRig, below.
			from: "waiting", want: "waiting", wait: "running",
		},
	} {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			var r *rig
			if tc.setup == nil {
				r = runnerGoneRig(t, false)
				r.healthy()
				r.mustReread() // the lift
				r.mustReread() // the note settles
				r.pager.mu.Lock()
				r.pager.pages = nil // the runner-unavailable page of the block is not under test
				r.pager.mu.Unlock()
				r.admit.refuse.Store(true)
			} else {
				r = newRig(t)
				tc.setup(r)
			}
			t0 := r.now()
			r.mustReread()
			v := r.row()
			if v.AdmissionWait == nil || v.AdmissionWait.Since != t0.Format(time.RFC3339Nano) || v.AdmissionWait.Paged {
				t.Fatalf("row = %+v, want an unpaged episode since t0", v)
			}
			r.clock.Advance(acceptance.DefaultAdmissionWait)
			r.mustReread()
			r.wantAdmissionPages(t0)
			es := r.admissionWedgedEntries()
			if es[0].Attrs["from"] != tc.from || es[0].Target != tc.want {
				t.Errorf("record from %q target %q, want from %q target %q", es[0].Attrs["from"], es[0].Target, tc.from, tc.want)
			}
			if v := r.wantState(tc.want); v.WaitReason != "awaiting-runner" || v.AdmissionWait == nil || !v.AdmissionWait.Paged {
				t.Errorf("row = %+v, want awaiting-runner and a paged episode", v)
			}
			r.admit.admitAgain()
			r.mustReread()
			if v := r.wantState(tc.wait); v.AdmissionWait != nil {
				t.Errorf("admission wait = %+v, want it cleared", v.AdmissionWait)
			}
			r.wantAdmissionPages(t0)
		})
	}
}

func TestScheduler_GrantAdmissionHaltNeverPages(t *testing.T) { // SEC-6, P6 (AC4)
	t.Parallel()
	t.Run("a refusal caused by the halt defers and writes nothing", func(t *testing.T) {
		t.Parallel()
		r := newRig(t)
		r.mergeAll()
		r.admit.refuseForHalt()
		r.clock.Advance(3 * acceptance.DefaultAdmissionWait)
		before := r.snap()
		_, err := r.fn()
		var re *loop.RetryError
		if !errors.As(err, &re) || !re.Deferred || !errors.Is(err, loop.ErrHalted) {
			t.Fatalf("error = %v, want a halt deferral", err)
		}
		if got := r.snap(); got != before {
			t.Errorf("a deferral changed state:\nbefore %+v\nafter  %+v", before, got)
		}
		if v := r.row(); v.AdmissionWait != nil {
			t.Errorf("admission wait = %+v, want none", v.AdmissionWait)
		}
		r.wantNoAdmissionPage()
	})
	t.Run("the halt flips between the refusal and the page", func(t *testing.T) {
		t.Parallel()
		r := grantWedgeRig(t)
		r.mustReread() // the episode starts
		r.clock.Advance(3 * acceptance.DefaultAdmissionWait)
		r.admit.onRefuse = func() { r.halt.halted.Store(true) }
		before := r.snap()
		_, err := r.fn()
		if !errors.Is(err, loop.ErrHalted) {
			t.Fatalf("error = %v, want a halt deferral", err)
		}
		if got := r.snap(); got != before {
			t.Errorf("state changed:\nbefore %+v\nafter  %+v", before, got)
		}
		r.wantNoAdmissionPage()
	})
	t.Run("an unreadable halt state defers and writes nothing", testGrantAdmissionUnreadableHalt)
	t.Run("a halt restarts the clock of an unpaged episode", func(t *testing.T) {
		t.Parallel()
		r := grantWedgeRig(t)
		t0 := r.now()
		r.mustReread()
		r.clock.Advance(acceptance.DefaultAdmissionWait - time.Minute)
		r.admit.refuseForHalt()
		r.halt.halted.Store(true)
		before := r.snap()
		if _, err := r.fn(); !errors.Is(err, loop.ErrHalted) {
			t.Fatalf("error = %v, want a halt deferral", err)
		}
		if got := r.snap(); got != before {
			t.Errorf("a halt changed state:\nbefore %+v\nafter  %+v", before, got)
		}
		r.clock.Advance(time.Hour)
		r.halt.halted.Store(false)
		r.admit.admitAgain()
		r.admit.refuse.Store(true)
		t1 := r.now()
		r.mustReread()
		v := r.row()
		if v.AdmissionWait == nil || v.AdmissionWait.Since != t1.Format(time.RFC3339Nano) || v.AdmissionWait.Paged {
			t.Fatalf("admission wait = %+v, want a fresh unpaged episode since %v (the first began %v)", v.AdmissionWait, t1, t0)
		}
		r.wantNoAdmissionPage()
		r.clock.Advance(acceptance.DefaultAdmissionWait)
		r.mustReread()
		r.wantAdmissionPages(t1)
	})
	t.Run("a paged episode stays paged across a halt", func(t *testing.T) {
		t.Parallel()
		r := grantWedgeRig(t)
		t0 := r.now()
		r.mustReread()
		r.clock.Advance(acceptance.DefaultAdmissionWait)
		r.mustReread()
		r.wantAdmissionPages(t0)
		haltBefore := r.row().AdmissionWait.Halt
		r.halt.halted.Store(true)
		r.halt.halted.Store(false) // a halt and a resume: the revision moved
		r.clock.Advance(time.Hour)
		r.mustReread()
		v := r.row()
		if v.AdmissionWait == nil || !v.AdmissionWait.Paged || v.AdmissionWait.Since != t0.Format(time.RFC3339Nano) {
			t.Fatalf("admission wait = %+v, want the paged episode since t0", v.AdmissionWait)
		}
		if v.AdmissionWait.Halt == haltBefore {
			t.Errorf("halt revision = %q, want the new revision", v.AdmissionWait.Halt)
		}
		r.wantAdmissionPages(t0)
	})
}

// testGrantAdmissionUnreadableHalt is a subtest of TestScheduler_GrantAdmissionHaltNeverPages (SEC-6, SEC-11).
func testGrantAdmissionUnreadableHalt(t *testing.T) {
	t.Parallel()
	for _, tc := range []struct {
		name string
		aged bool // an episode older than the bound exists
	}{{"no episode yet", false}, {"an episode past the bound", true}} {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			r := grantWedgeRig(t)
			if tc.aged {
				r.mustReread()
				r.clock.Advance(3 * acceptance.DefaultAdmissionWait)
			}
			r.halt.unreadable.Store(true)
			before := r.snap()
			_, err := r.fn()
			if !errors.Is(err, loop.ErrHalted) {
				t.Fatalf("error = %v, want one wrapping ErrHalted", err)
			}
			if got := r.snap(); got != before {
				t.Errorf("an unreadable halt changed state:\nbefore %+v\nafter  %+v", before, got)
			}
			r.wantNoAdmissionPage()
			r.halt.unreadable.Store(false)
			if v := r.row(); tc.aged != (v.AdmissionWait != nil) || (v.AdmissionWait != nil && v.AdmissionWait.Paged) {
				t.Errorf("admission wait = %+v, want the earlier episode (%v) unchanged and unpaged", v.AdmissionWait, tc.aged)
			}
		})
	}
}

func TestScheduler_GrantAdmissionStalePagedEpisodeStartsFresh(t *testing.T) { // PIP-15, P6
	t.Parallel()
	setReady := func(r *rig, ready bool) {
		rev := "plan-stale"
		if ready {
			rev = planR1
		}
		r.plans.edit(func(v *intake.PlanView) { v.Committed.PlanRevision = rev })
	}
	t.Run("a stale paged episode starts fresh", func(t *testing.T) {
		t.Parallel()
		r := grantWedgeRig(t)
		t0 := r.now()
		r.mustReread()
		r.clock.Advance(acceptance.DefaultAdmissionWait)
		r.mustReread()
		r.wantAdmissionPages(t0)
		setReady(r, false)
		for range 10 * int(acceptance.DefaultAdmissionWait/time.Hour) {
			r.clock.Advance(time.Hour)
			r.mustReread()
		}
		if v := r.row(); v.AdmissionWait == nil || !v.AdmissionWait.Paged || v.WaitReason != "plan-not-ready" {
			t.Fatalf("row = %+v, want the paged episode kept through the not-ready passes", v)
		}
		setReady(r, true)
		t1 := r.now()
		r.mustReread()
		if v := r.row(); v.AdmissionWait == nil || v.AdmissionWait.Paged || v.AdmissionWait.Since != t1.Format(time.RFC3339Nano) {
			t.Fatalf("admission wait = %+v, want a fresh unpaged episode since %v", v.AdmissionWait, t1)
		}
		r.wantAdmissionPages(t0)
		r.clock.Advance(acceptance.DefaultAdmissionWait)
		r.mustReread()
		r.wantAdmissionPages(t0, t1)
	})
	t.Run("a halt longer than the bound over a paged episode restarts it", func(t *testing.T) {
		t.Parallel()
		r := grantWedgeRig(t)
		t0 := r.now()
		r.mustReread()
		r.clock.Advance(acceptance.DefaultAdmissionWait)
		r.mustReread()
		r.wantAdmissionPages(t0)
		r.halt.halted.Store(true)
		r.clock.Advance(3 * acceptance.DefaultAdmissionWait)
		if _, err := r.fn(); !errors.Is(err, loop.ErrHalted) {
			t.Fatalf("error = %v, want a halt deferral", err)
		}
		r.halt.halted.Store(false) // the resume moves the revision
		t1 := r.now()
		r.mustReread()
		if v := r.row(); v.AdmissionWait == nil || v.AdmissionWait.Paged || v.AdmissionWait.Since != t1.Format(time.RFC3339Nano) {
			t.Fatalf("admission wait = %+v, want a fresh unpaged episode since %v", v.AdmissionWait, t1)
		}
		r.wantAdmissionPages(t0)
		r.clock.Advance(acceptance.DefaultAdmissionWait)
		r.mustReread()
		r.wantAdmissionPages(t0, t1)
	})
	t.Run("an unpaged episode has no gap rule", func(t *testing.T) {
		t.Parallel()
		r := grantWedgeRig(t)
		t0 := r.now()
		r.mustReread()
		setReady(r, false)
		for range 3 {
			r.clock.Advance(time.Hour)
			r.mustReread()
		}
		setReady(r, true)
		r.mustReread()
		if v := r.row(); v.AdmissionWait == nil || !v.AdmissionWait.Paged || v.AdmissionWait.Since != t0.Format(time.RFC3339Nano) {
			t.Fatalf("admission wait = %+v, want the episode since t0, now paged", v.AdmissionWait)
		}
		r.wantAdmissionPages(t0)
	})
	t.Run("a gap of exactly the bound keeps the paged episode", func(t *testing.T) {
		t.Parallel()
		r := grantWedgeRig(t)
		t0 := r.now()
		r.mustReread()
		r.clock.Advance(acceptance.DefaultAdmissionWait)
		r.mustReread()
		r.clock.Advance(acceptance.DefaultAdmissionWait)
		r.mustReread()
		if v := r.row(); v.AdmissionWait == nil || !v.AdmissionWait.Paged || v.AdmissionWait.Since != t0.Format(time.RFC3339Nano) {
			t.Fatalf("admission wait = %+v, want the paged episode since t0", v.AdmissionWait)
		}
		r.wantAdmissionPages(t0)
	})
}

// clears of the episode that no pass of the pool's own makes visible (PIP-15, P6).
func TestScheduler_GrantAdmissionEpisodeClears(t *testing.T) { // PIP-15, P6
	t.Parallel()
	t.Run("admission succeeds but the pass waits on a candidate", func(t *testing.T) {
		t.Parallel()
		r := grantWedgeRig(t)
		r.mustReread()
		if v := r.row(); v.AdmissionWait == nil {
			t.Fatal("no episode")
		}
		r.cands.set(acceptance.Candidate{}, acceptance.ErrCandidateUnavailable)
		r.admit.admitAgain()
		r.clock.Advance(time.Hour)
		r.mustReread()
		if v := r.row(); v.AdmissionWait != nil || v.CandidateWait == nil {
			t.Fatalf("row = %+v, want no admission wait and a candidate wait", v)
		}
		r.admit.refuse.Store(true)
		r.clock.Advance(acceptance.DefaultAdmissionWait + time.Minute)
		t1 := r.now()
		r.mustReread()
		if v := r.row(); v.AdmissionWait == nil || v.AdmissionWait.Paged || v.AdmissionWait.Since != t1.Format(time.RFC3339Nano) {
			t.Fatalf("admission wait = %+v, want a fresh unpaged episode since %v", v.AdmissionWait, t1)
		}
		r.wantNoAdmissionPage()
	})
	t.Run("an adopted run", func(t *testing.T) {
		t.Parallel()
		r := grantWedgeRig(t)
		r.mustReread()
		if v := r.row(); v.AdmissionWait == nil {
			t.Fatal("no episode")
		}
		r.admit.admitAgain()
		if _, err := r.fn(); err != nil { // grants and dispatches; the transaction is dropped
			t.Fatal(err)
		}
		r.admit.refuse.Store(true) // adoption never asks the pool, so the clear is the adoption's own
		r.clock.Advance(time.Minute)
		r.mustReread()
		if v := r.wantState("running"); v.AdmissionWait != nil {
			t.Fatalf("admission wait = %+v, want it cleared by the adoption", v.AdmissionWait)
		}
		if n := r.hc.grants.Load(); n != 1 {
			t.Errorf("%d grants, want the one before the crash", n)
		}
		r.wantNoAdmissionPage()
	})
	t.Run("a transfer", func(t *testing.T) {
		t.Parallel()
		r := grantWedgeRig(t)
		r.mustReread()
		t0 := r.now()
		r.clock.Advance(time.Hour)
		b := r.otherRepo()
		moved := r.transfer(r.repo, r.issue.Number, b)
		r.readyAt(b, moved)
		r.mustRereadAt(b, moved.Number) // the reset writes a fresh row
		if v := r.row(); v.AdmissionWait != nil {
			t.Fatalf("admission wait = %+v at the new place, want none", v.AdmissionWait)
		}
		r.clock.Advance(time.Minute)
		t1 := r.now()
		r.mustRereadAt(b, moved.Number)
		if v := r.row(); v.AdmissionWait == nil || v.AdmissionWait.Since != t1.Format(time.RFC3339Nano) {
			t.Fatalf("row = %+v, want a fresh episode since %v, not the one since %v", v, t1, t0)
		}
		r.clock.Advance(acceptance.DefaultAdmissionWait - time.Second) // t0 + bound has passed, t1 + bound has not
		r.mustRereadAt(b, moved.Number)
		r.wantNoAdmissionPage()
	})
}

func TestScheduler_GrantAdmissionBlockedCorrectionStart(t *testing.T) { // PIP-15, INT-9, SEC-11, P6
	t.Parallel()
	r := cappedRig(t)
	failed := r.disp.all()[0].RunID
	b := r.bundle(r.rev, intentV1, &holdout.Correction{Replaces: r.rev, FailedRun: failed, Reason: "the test was wrong"})
	b.Files[0].Bytes = append(b.Files[0].Bytes, " corrected"...)
	rev2, err := r.ho.Propose(t.Context(), "qe", b)
	if err != nil {
		t.Fatal(err)
	}
	r.review(rev2, intentV1)
	r.cands.set(candidateOf(sha4), nil)
	r.admit.refuse.Store(true)
	grants, labels := r.hc.grants.Load(), r.labels()
	t0 := r.now()
	r.mustReread()
	v := r.wantState("blocked")
	if v.WaitReason != "repair-cap" || v.AdmissionWait == nil || v.AdmissionWait.Since != t0.Format(time.RFC3339Nano) {
		t.Fatalf("row = %+v, want blocked at repair-cap with an episode since t0", v)
	}
	if diff := cmp.Diff(labels, r.labels()); diff != "" || r.hc.grants.Load() != grants {
		t.Errorf("labels changed (-before +after):\n%s\ngrants %d, want %d", diff, r.hc.grants.Load(), grants)
	}
	pagesBefore := len(r.pager.all()) // the repair-cap page is not under test
	r.clock.Advance(acceptance.DefaultAdmissionWait - time.Second)
	r.mustReread()
	if n := len(r.pager.all()); n != pagesBefore || len(r.admissionPagedReceipts()) != 0 || len(r.admissionWedgedEntries()) != 0 {
		t.Fatalf("%d pages (want %d), %d receipts, %d records before the bound", n, pagesBefore, len(r.admissionPagedReceipts()), len(r.admissionWedgedEntries()))
	}
	r.clock.Advance(time.Second)
	r.mustReread()
	v = r.wantState("blocked")
	if v.WaitReason != "repair-cap" || v.AdmissionWait == nil || !v.AdmissionWait.Paged || r.hc.grants.Load() != grants {
		t.Fatalf("row = %+v grants %d, want still blocked at repair-cap, paged, no grant", v, r.hc.grants.Load())
	}
	if n := len(r.pager.all()); n != pagesBefore+1 || len(r.admissionPagedReceipts()) != 1 {
		t.Fatalf("%d pages (want %d), %d receipts (want 1)", n, pagesBefore+1, len(r.admissionPagedReceipts()))
	}
	es := r.admissionWedgedEntries()
	if len(es) != 1 || es[0].Attrs["wait_reason"] != v.WaitReason || es[0].Target != "blocked" {
		t.Fatalf("records = %+v, want one admission-wedged record with the row's wait reason and target blocked", es)
	}
	r.admit.admitAgain()
	r.mustReread()
	if v := r.wantState("running"); v.Current.Basis != "suite-correction" || v.Current.Record.SuiteRevision != string(rev2) || v.AdmissionWait != nil {
		t.Fatalf("row = %+v, want the correction run started and the episode cleared", v)
	}
}

func TestScheduler_GrantAdmissionWedgeRecoversAndPagesEachEpisode(t *testing.T) { // PIP-15, P6 (AC5)
	t.Parallel()
	r := newRig(t)
	r.mergeAll()
	r.admit.refuse.Store(true)
	var starts []time.Time
	starts = append(starts, r.now())
	r.mustReread()
	// Thirty days of refusals page once.
	for range 30 * 24 {
		r.clock.Advance(time.Hour)
		r.mustReread()
	}
	r.wantAdmissionPages(starts...)
	r.admit.admitAgain()
	r.mustReread()
	if v := r.wantState("running"); v.AdmissionWait != nil {
		t.Fatalf("admission wait = %+v, want it cleared", v.AdmissionWait)
	}
	// Each later start has its own episode and its own page.
	for i := range 2 {
		rev := "plan-r" + strconv.Itoa(i+2)
		r.plans.edit(func(v *intake.PlanView) {
			v.Revision = rev
			v.Committed.PlanRevision = rev
		})
		r.admit.refuse.Store(true)
		r.finishRun(allPass())
		starts = append(starts, r.now())
		r.mustReread()
		r.clock.Advance(acceptance.DefaultAdmissionWait - time.Second)
		r.mustReread()
		if n := len(r.pager.all()); n != len(starts)-1 {
			t.Fatalf("episode %d: %d pages before the bound, want %d", i+2, n, len(starts)-1)
		}
		r.clock.Advance(time.Second)
		r.mustReread()
		r.wantAdmissionPages(starts...)
		r.admit.admitAgain()
		r.mustReread()
		r.wantState("running")
	}
}

func TestScheduler_GrantAdmissionLastRefusedOnlyWhilePaged(t *testing.T) { // PIP-15, P6
	t.Parallel()
	r := grantWedgeRig(t)
	r.mustReread()
	first, ok := r.rowRaw("f:" + r.issue.NodeID)
	if !ok {
		t.Fatal("no feature row after the first refusal")
	}
	r.clock.Advance(time.Minute)
	r.mustReread()
	second, _ := r.rowRaw("f:" + r.issue.NodeID)
	if diff := cmp.Diff(string(first.Payload), string(second.Payload)); diff != "" {
		t.Errorf("an unpaged refused pass rewrote the row (-first +second):\n%s", diff)
	}
	if v := r.row(); v.AdmissionWait == nil || v.AdmissionWait.LastRefused != "" {
		t.Fatalf("admission wait = %+v, want no last_refused while unpaged", v.AdmissionWait)
	}
	r.clock.Advance(acceptance.DefaultAdmissionWait)
	pagedAt := r.now()
	r.mustReread()
	if v := r.row(); v.AdmissionWait == nil || !v.AdmissionWait.Paged || v.AdmissionWait.LastRefused != pagedAt.Format(time.RFC3339Nano) {
		t.Errorf("admission wait = %+v, want last_refused = the paging time %v", v.AdmissionWait, pagedAt)
	}
}

func TestScheduler_GrantAdmissionOnePagePerContinuousWedge(t *testing.T) { // PIP-15, P6
	t.Parallel()
	r := grantWedgeRig(t)
	t0 := r.now()
	for range 6 * int(acceptance.DefaultAdmissionWait/acceptance.DefaultPollEvery) {
		r.mustReread()
		r.clock.Advance(acceptance.DefaultPollEvery)
	}
	r.wantAdmissionPages(t0)
}

func TestScheduler_GrantAdmissionEpisodeSurvivesOtherWaits(t *testing.T) { // PIP-15, P6 (AC6)
	t.Parallel()
	setReady := func(r *rig, ready bool) {
		rev := "plan-stale"
		if ready {
			rev = planR1
		}
		r.plans.edit(func(v *intake.PlanView) { v.Committed.PlanRevision = rev })
	}
	t.Run("an hourly not-ready flicker still pages once at the bound", func(t *testing.T) {
		t.Parallel()
		r := grantWedgeRig(t)
		t0 := r.now()
		r.mustReread()
		r.clock.Advance(time.Hour)
		setReady(r, false)
		r.mustReread()
		if v := r.row(); v.WaitReason != "plan-not-ready" || v.AdmissionWait == nil || v.AdmissionWait.Since != t0.Format(time.RFC3339Nano) {
			t.Fatalf("row = %+v, want plan-not-ready with the episode since t0 kept", v)
		}
		r.wantNoAdmissionPage()
		r.clock.Advance(time.Hour)
		setReady(r, true)
		r.mustReread()
		r.wantAdmissionPages(t0) // t0 + AdmissionWait, on the ready pass
		for i := 3; i <= 10; i++ {
			r.clock.Advance(time.Hour)
			setReady(r, i%2 == 0)
			r.mustReread()
		}
		r.wantAdmissionPages(t0)
	})
	t.Run("a paged episode survives a not-ready pass", func(t *testing.T) {
		t.Parallel()
		r := grantWedgeRig(t)
		t0 := r.now()
		r.mustReread()
		r.clock.Advance(acceptance.DefaultAdmissionWait)
		r.mustReread()
		r.wantAdmissionPages(t0)
		setReady(r, false)
		r.clock.Advance(time.Minute)
		r.mustReread()
		v := r.row()
		if v.WaitReason != "plan-not-ready" || v.AdmissionWait == nil || !v.AdmissionWait.Paged {
			t.Fatalf("row = %+v, want plan-not-ready and the paged episode kept", v)
		}
		setReady(r, true)
		r.clock.Advance(time.Minute)
		r.mustReread()
		v = r.row()
		if v.WaitReason != "awaiting-runner" || v.AdmissionWait == nil || !v.AdmissionWait.Paged || v.AdmissionWait.Since != t0.Format(time.RFC3339Nano) {
			t.Fatalf("row = %+v, want awaiting-runner and the paged episode since t0", v)
		}
		r.wantAdmissionPages(t0)
	})
	t.Run("close and reopen is a fresh episode", func(t *testing.T) {
		t.Parallel()
		r := grantWedgeRig(t)
		r.mustReread()
		r.clock.Advance(time.Hour)
		if err := r.fg.SetIssueState(t.Context(), r.repo, r.issue.Number, forge.IssueClosed); err != nil {
			t.Fatal(err)
		}
		r.mustReread()
		if v := r.row(); v.AdmissionWait != nil {
			t.Fatalf("admission wait = %+v, want it cleared by the close", v.AdmissionWait)
		}
		r.clock.Advance(3 * time.Hour)
		if err := r.fg.SetIssueState(t.Context(), r.repo, r.issue.Number, forge.IssueOpen); err != nil {
			t.Fatal(err)
		}
		t1 := r.now()
		r.mustReread()
		r.wantNoAdmissionPage()
		if v := r.row(); v.AdmissionWait == nil || v.AdmissionWait.Since != t1.Format(time.RFC3339Nano) {
			t.Fatalf("admission wait = %+v, want a fresh episode since %v", v.AdmissionWait, t1)
		}
		r.clock.Advance(acceptance.DefaultAdmissionWait - time.Second)
		r.mustReread()
		r.wantNoAdmissionPage()
		r.clock.Advance(time.Second)
		r.mustReread()
		r.wantAdmissionPages(t1)
	})
}

func TestScheduler_GrantAdmissionWedgePagerErrorRetries(t *testing.T) { // PIP-15, P6 (AC7)
	t.Parallel()
	r := grantWedgeRig(t)
	t0 := r.now()
	r.mustReread()
	r.clock.Advance(acceptance.DefaultAdmissionWait)
	r.pager.fail.Store(true)
	before := r.snap()
	if _, err := r.fn(); err == nil {
		t.Fatal("a failed page was not an error")
	}
	if got := r.snap(); got != before {
		t.Errorf("a failed page changed state:\nbefore %+v\nafter  %+v", before, got)
	}
	if v := r.row(); v.AdmissionWait == nil || v.AdmissionWait.Paged {
		t.Errorf("admission wait = %+v, want unpaged", v.AdmissionWait)
	}
	r.wantNoAdmissionPage()
	r.pager.fail.Store(false)
	r.mustReread()
	r.wantAdmissionPages(t0)
	r.mustReread()
	r.wantAdmissionPages(t0)
}

func TestScheduler_GrantAdmissionRefusalCommitsPriorDecisions(t *testing.T) { // PIP-15, INT-9, P6 (AC10)
	t.Parallel()
	r := newRig(t)
	r.startedRun()
	r.finishRun(allPass())
	r.wantState("passed")
	r.newIntent(nil) // re-approved as intent-2
	r.admit.refuse.Store(true)
	r.mustReread()
	v := r.wantState("waiting")
	if v.AdmissionWait == nil || v.IntentRev != "" || len(v.History) != 1 {
		t.Fatalf("row = %+v, want the reset committed (run archived) and an episode", v)
	}
	if n := r.auditBasis("intent-changed"); n != 1 {
		t.Fatalf("%d intent-changed records, want 1", n)
	}
	r.clock.Advance(time.Minute)
	r.mustReread()
	if n := r.auditBasis("intent-changed"); n != 1 {
		t.Errorf("%d intent-changed records after another refused pass, want still 1", n)
	}
	if v := r.row(); len(v.History) != 1 {
		t.Errorf("history = %d runs, want 1", len(v.History))
	}
}
