// Copyright 2026 The Lightsout Authors
// SPDX-License-Identifier: Apache-2.0

package acceptance_test

import (
	"fmt"
	"slices"
	"strings"
	"testing"

	"github.com/elliott-davis/lightsout/internal/holdout"
	"github.com/elliott-davis/lightsout/internal/intake"
)

// TestHeldPass_CapBlockStaysOnPollUntilConfirmed: a run in flight on intent-1 fails at the repair cap during a held pass.
// The block it sets stays on the poll, so the confirming intent lifts it.
func TestHeldPass_CapBlockStaysOnPollUntilConfirmed(t *testing.T) { // PIP-15, INT-9, SEC-10, NFR-5
	t.Parallel()
	for _, live := range []holdout.IntentState{
		{Approved: "intent-1", ScenarioIDs: []string{"persist", "toggle"}},
		{Approved: "intent-2", Pending: true, ScenarioIDs: []string{"persist", "toggle"}},
	} {
		t.Run(fmt.Sprintf("live %s pending %v", live.Approved, live.Pending), func(t *testing.T) { // PIP-15, INT-9, SEC-10, NFR-5
			t.Parallel()
			r := newRig(t)
			r.startedRun()
			r.failAndRepair()
			r.repairMerge(103, sha4)
			r.mustReread()
			r.wantState("running")
			r.failAndRepair()
			r.repairMerge(104, strings.Repeat("9", 40))
			r.mustReread()
			r.wantState("running")
			const secret = "UNCONFIRMED-THEN-TEXT" // SEC-11: the unconfirmed intent's text must not leave the factory
			r.plans.edit(func(v *intake.PlanView) {
				v.Intent.Revision = "intent-2"
				for i := range v.Intent.Scenarios {
					v.Intent.Scenarios[i].Then = []string{secret}
				}
			})
			r.driver.script(failing("toggle", "persist"))
			if err := r.runLatest(); err != nil { // the store refuses a runner while the live intent is pending
				t.Fatalf("runner: %v", err)
			}
			r.intents.set(live)
			r.mustReread()
			v := r.wantState("blocked")
			if v.WaitReason != "repair-cap" || v.Repairs != 2 {
				t.Fatalf("row = %+v, want blocked at the repair cap with 2 repairs", v)
			}
			if !slices.Contains(r.labels(), "lightsout:acceptance-blocked") {
				t.Errorf("labels = %v, want the blocked label", r.labels())
			}
			if n := r.auditBasis("intent-changed"); n != 0 {
				t.Errorf("%d intent-changed records, want none", n)
			}
			wantNoSecret(t, r, secret)
			before := r.runnerGoneSnap()
			reqs := len(r.repairs.all())
			r.wantOnPoll(t)
			r.mustReread()
			r.wantOnPoll(t)
			wantCapHeld(t, r, before, reqs)
			wantNoSecret(t, r, secret)
			r.newIntent(&holdout.Correction{Replaces: r.rev, FailedRun: r.disp.all()[0].RunID, Reason: "the test was wrong"})
			r.mustReread()
			r.wantLifted(3)
		})
	}
}

// TestHeldPass_RunnerBlockNoLiftsLeftStaysOnPollUntilConfirmed: a runner-unavailable block a held pass sets, with no
// automatic lift left, stays on the poll at PollEvery until the live intent confirms; the reset then removes it.
func TestHeldPass_RunnerBlockNoLiftsLeftStaysOnPollUntilConfirmed(t *testing.T) { // PIP-15, INT-9, SEC-10, NFR-5
	t.Parallel()
	r := runnerGoneRig(t, false)
	for lift := 1; lift <= 2; lift++ {
		r.healthy()
		r.mustReread() // the lift
		r.mustReread() // the note settles
		r.mustReread() // the receipt and the new run
		if v := r.wantState("running"); v.RunnerLifts != lift {
			t.Fatalf("lifts = %d, want %d", v.RunnerLifts, lift)
		}
		if lift == 1 {
			r.killRun()
			r.wantState("blocked")
		}
	}
	r.plans.edit(func(v *intake.PlanView) { v.Intent.Revision = "intent-2" }) // the live intent stays intent-1
	r.killRun()
	v := r.wantState("blocked")
	if v.WaitReason != "runner-unavailable" || v.RunnerLifts != 2 {
		t.Fatalf("row = %+v, want runner-unavailable with 2 lifts", v)
	}
	r.wantOnPoll(t)
	if n := r.auditBasis("intent-changed"); n != 0 {
		t.Errorf("%d intent-changed records, want none", n)
	}
	held := r.runnerGoneSnap()
	r.mustReread()
	r.wantRunnerGoneHeld(held, held.row.Current != nil)
	r.wantOnPoll(t) // no lift is left, so PollEvery
	if n := r.auditBasis("intent-changed"); n != 0 {
		t.Errorf("%d intent-changed records, want none", n)
	}
	before := r.runnerGoneSnap()
	r.newIntent(nil)
	r.mustReread()
	// wantRunnerGoneReset also asserts the block is on the poll at RunnerRecheck, which no lift left rules out, so the
	// essentials are asserted here: the block kept, the budget reset, nothing started, and the one intent-changed record.
	v = r.wantRunnerGoneHeld(before, false)
	if v.WaitReason != "runner-unavailable" || v.Repairs != 0 || v.IntentRev != "" {
		t.Errorf("row = %+v, want the runner block kept with the budget reset", v)
	}
	if n := r.auditBasis("intent-changed"); n != 1 {
		t.Errorf("%d intent-changed records, want 1", n)
	}
	var found bool
	es := r.acceptanceAudit("blocked")
	for i := range es {
		a := es[i].Attrs
		found = found || a["basis"] == "intent-changed" && a["from"] == "blocked" && a["wait_reason"] == "runner-unavailable"
	}
	if !found {
		t.Errorf("no intent-changed record from blocked with wait_reason runner-unavailable: %+v", es)
	}
	if slices.Contains(r.openSet(), r.issue.Number) {
		t.Errorf("open set = %v, want #%d off the poll: no lift is left", r.openSet(), r.issue.Number)
	}
}

// TestHeldPass_RunnerBlockWithLiftsPollsAtRecheck pins that a held runner block with lifts left polls at RunnerRecheck.
func TestHeldPass_RunnerBlockWithLiftsPollsAtRecheck(t *testing.T) { // PIP-15, INT-9, SEC-10
	t.Parallel()
	r := newRig(t)
	r.startedRun()
	r.plans.edit(func(v *intake.PlanView) { v.Intent.Revision = "intent-2" }) // the live intent stays intent-1
	r.killRun()
	if v := r.wantState("blocked"); v.WaitReason != "runner-unavailable" {
		t.Fatalf("row = %+v", v)
	}
	r.wantRunnerGoneOnPoll(t)
	if n := r.auditBasis("intent-changed"); n != 0 {
		t.Errorf("%d intent-changed records, want none", n)
	}
	r.healthy()
	r.newIntent(nil)
	r.mustReread()
	if v := r.wantState("waiting"); v.RunnerLifts != 1 || v.IntentRev != "intent-2" {
		t.Errorf("row = %+v, want the lift once the live intent confirmed", v)
	}
}

// TestHeldPass_PassedWaitsForIntent: a passed run whose view ran ahead of it records intent-not-approved, not
// plan-not-ready, and stays on the poll.
func TestHeldPass_PassedWaitsForIntent(t *testing.T) { // PIP-3, INT-9
	t.Parallel()
	for _, live := range []holdout.IntentState{
		{Approved: "intent-1", ScenarioIDs: []string{"persist", "toggle"}},
		{Approved: "intent-2", Pending: true, ScenarioIDs: []string{"persist", "toggle"}},
	} {
		t.Run(fmt.Sprintf("live %s pending %v", live.Approved, live.Pending), func(t *testing.T) { // PIP-3, INT-9
			t.Parallel()
			r, obs := observedRig(t)
			r.startedRun()
			r.finishRun(allPass())
			r.wantState("passed")
			if n := len(obs.calls()); n != 1 {
				t.Fatalf("%d observations, want 1", n)
			}
			r.plans.edit(func(v *intake.PlanView) { v.Intent.Revision = "intent-2" })
			r.intents.set(live)
			c := len(r.comments())
			r.mustReread()
			if n := len(r.comments()); n != c {
				t.Errorf("%d comments, want %d: a pass that does not stand posts no receipt", n, c)
			}
			if v := r.wantState("passed"); v.WaitReason != "intent-not-approved" {
				t.Errorf("wait reason = %q, want intent-not-approved", v.WaitReason)
			}
			r.wantOnPoll(t)
			if n := len(obs.calls()); n != 1 {
				t.Errorf("%d observations, want still 1", n)
			}
			if n := r.auditBasis("intent-changed"); n != 0 {
				t.Errorf("%d intent-changed records, want none", n)
			}
		})
	}
}

// wantNoSecret asserts no comment or page carries the unconfirmed intent's text.
func wantNoSecret(t *testing.T, r *rig, secret string) {
	t.Helper()
	cs := r.comments()
	for i := range cs {
		if strings.Contains(cs[i].Body, secret) {
			t.Errorf("a comment carries the unconfirmed text: %q", cs[i].Body)
		}
	}
	ps := r.pager.all()
	for i := range ps {
		for _, f := range []string{ps[i].Reason, ps[i].Detail, ps[i].RunRef, ps[i].Feature} {
			if strings.Contains(f, secret) {
				t.Errorf("a page carries the unconfirmed text: %+v", ps[i])
			}
		}
	}
}

// wantCapHeld asserts a held repair-cap block stays as it was: nothing started, paged, granted, posted or requested.
func wantCapHeld(t *testing.T, r *rig, before runnerGoneSnapshot, reqs int) {
	t.Helper()
	if v := r.wantState("blocked"); v.WaitReason != "repair-cap" || v.Repairs != 2 {
		t.Errorf("row = %+v, want still blocked at the repair cap with 2 repairs", v)
	}
	if n := len(r.disp.all()); n != before.jobs {
		t.Errorf("%d jobs, want %d", n, before.jobs)
	}
	if n := r.hc.grants.Load(); n != before.grants {
		t.Errorf("%d grants, want %d", n, before.grants)
	}
	if n := len(r.pager.all()); n != before.pages {
		t.Errorf("%d pages, want %d", n, before.pages)
	}
	if n := r.receipts("running"); n != before.running {
		t.Errorf("%d running receipts, want %d", n, before.running)
	}
	if n := len(r.comments()); n != before.comments {
		t.Errorf("%d issue comments, want %d: a held block posts none", n, before.comments)
	}
	if n := len(r.repairs.all()); n != reqs {
		t.Errorf("%d repair requests, want %d", n, reqs)
	}
	if n := r.auditBasis("intent-changed"); n != 0 {
		t.Errorf("%d intent-changed records, want none", n)
	}
	if !slices.Contains(r.labels(), "lightsout:acceptance-blocked") {
		t.Errorf("labels = %v, want the blocked label kept", r.labels())
	}
}
