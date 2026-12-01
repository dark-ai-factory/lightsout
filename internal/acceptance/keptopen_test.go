// Copyright 2026 The Lightsout Authors
// SPDX-License-Identifier: Apache-2.0

package acceptance_test

import (
	"errors"
	"slices"
	"testing"
	"time"

	"github.com/elliott-davis/lightsout/internal/acceptance"
	"github.com/elliott-davis/lightsout/internal/holdout"
	"github.com/elliott-davis/lightsout/internal/intake"
	"github.com/elliott-davis/lightsout/internal/store"
)

const labelWaiting, labelPassed = "lightsout:acceptance-waiting", "lightsout:acceptance-passed"

// wantLabels asserts the issue carries exactly the one acceptance label.
func wantLabels(t *testing.T, r *rig, want string) {
	t.Helper()
	if got := r.labels(); !slices.Equal(got, []string{want}) {
		t.Errorf("labels = %v, want [%s]", got, want)
	}
}

func TestPassed_KeptOpenReplanWaitAudited(t *testing.T) { // NFR-4, AGT-6, PIP-3 (kept-open-pass-wait-unaudited)
	t.Parallel()
	r := newRig(t)
	r.startedRun()
	r.plans.edit(func(v *intake.PlanView) { v.Committed.PlanRevision = "plan-r0" }) // not handed off
	r.finishRun(allPass())
	if v := r.wantState("passed"); v.WaitReason != "plan-not-ready" {
		t.Fatalf("wait reason = %q", v.WaitReason)
	}
	n, comments := len(r.acceptanceAudit("")), len(r.comments())
	r.plans.edit(func(v *intake.PlanView) { v.Revision = "plan-r2" })
	r.mustReread()
	if v := r.wantState("waiting"); v.WaitReason != "plan-not-ready" {
		t.Fatalf("wait reason = %q", v.WaitReason)
	}
	es := r.acceptanceAudit("")
	if len(es) != n+1 {
		t.Fatalf("%d acceptance records, want %d", len(es), n+1)
	}
	if e := es[n]; e.Attrs["basis"] != "waiting" || e.Attrs["from"] != "passed" || e.Attrs["wait_reason"] != "plan-not-ready" || e.Target != "waiting" {
		t.Errorf("record = target %q attrs %v", e.Target, e.Attrs)
	}
	if got := len(r.comments()); got != comments {
		t.Errorf("%d comments, want %d", got, comments)
	}
	wantLabels(t, r, labelWaiting)
	r.mustReread()
	if got := len(r.acceptanceAudit("")); got != n+1 {
		t.Errorf("a second re-read added %d records", got-n-1)
	}
}

func TestPassed_KeptOpenIntentWaitReceiptAndAudit(t *testing.T) { // NFR-4, AGT-6, PIP-3, INT-9
	t.Parallel()
	r := newRig(t)
	r.startedRun()
	r.finishRun(allPass())
	r.plans.edit(func(v *intake.PlanView) { v.Intent.Revision = "intent-2" })
	r.intents.set(holdout.IntentState{Approved: intentV1, Pending: true, ScenarioIDs: []string{"persist", "toggle"}})
	r.mustReread() // the first look labels the pass waiting and records pass-withheld
	if v := r.wantState("passed"); v.WaitReason != "intent-not-approved" {
		t.Fatalf("wait reason = %q", v.WaitReason)
	}
	if n := r.receipts("wait-intent-not-approved"); n != 0 {
		t.Fatalf("%d intent receipts on a passed row", n)
	}
	if got := r.auditBasis("pass-withheld"); got != 1 {
		t.Fatalf("%d pass-withheld records, want 1", got)
	}
	n, grants := len(r.acceptanceAudit("")), r.hc.grants.Load()
	r.plans.edit(func(v *intake.PlanView) {
		v.Revision = "plan-r2"
		v.Committed.PlanRevision = "plan-r2"
	})
	r.mustReread()
	if v := r.wantState("waiting"); v.WaitReason != "intent-not-approved" {
		t.Fatalf("wait reason = %q", v.WaitReason)
	}
	if got := r.receipts("wait-intent-not-approved"); got != 1 {
		t.Errorf("%d intent receipts, want 1", got)
	}
	es := r.acceptanceAudit("")
	if len(es) != n+1 {
		t.Fatalf("%d acceptance records, want %d", len(es), n+1)
	}
	if e := es[n]; e.Attrs["basis"] != "waiting" || e.Attrs["from"] != "passed" || e.Attrs["wait_reason"] != "intent-not-approved" {
		t.Errorf("record attrs = %v", e.Attrs)
	}
	if got := r.hc.grants.Load(); got != grants {
		t.Errorf("grants %d -> %d", grants, got)
	}
	r.mustReread()
	if got := r.receipts("wait-intent-not-approved"); got != 1 {
		t.Errorf("%d intent receipts after a reread, want 1", got)
	}
	if got := len(r.acceptanceAudit("")); got != n+1 {
		t.Errorf("a reread added %d records", got-n-1)
	}
}

// replanWait replans the plan away from the passed revision: the row waits.
func replanWait(r *rig) {
	r.t.Helper()
	r.plans.edit(func(v *intake.PlanView) { v.Revision = "plan-r2" })
	r.mustReread()
	r.wantState("waiting")
}

func TestPassed_ReplanRevert_ObservedPass(t *testing.T) { // PIP-3, NFR-4, AGT-6 (passed-waiting-revert-stuck)
	t.Parallel()
	r, obs := observedRig(t)
	r.startedRun()
	r.finishRun(allPass())
	if q := r.qualReason(); !q.Passed || len(obs.calls()) != 1 {
		t.Fatalf("qualification %+v, %d observations", q, len(obs.calls()))
	}
	replanWait(r)
	if r.qualReason().Passed {
		t.Fatal("a waiting row qualifies")
	}
	grants, jobs := r.hc.grants.Load(), len(r.disp.all())
	r.plans.edit(func(v *intake.PlanView) { v.Revision = planR1 })
	r.mustReread()
	v := r.wantState("passed")
	if v.WaitReason != "" {
		t.Errorf("wait reason = %q", v.WaitReason)
	}
	if got := r.auditBasis("pass-restored"); got != 1 {
		t.Fatalf("%d pass-restored records", got)
	}
	for _, e := range r.acceptanceAudit("") {
		if e.Attrs["basis"] == "pass-restored" && (e.Attrs["from"] != "waiting" || e.Target != "passed" || e.Attrs["run_id"] != v.Current.RunID) {
			t.Errorf("record = target %q attrs %v", e.Target, e.Attrs)
		}
		if _, has := e.Attrs["wait_reason"]; has && e.Attrs["basis"] == "pass-restored" {
			t.Errorf("a standing restore carries wait_reason: %v", e.Attrs)
		}
	}
	if q := r.qualReason(); !q.Passed || q.Reason != acceptance.QualQualified {
		t.Errorf("qualification = %+v", q)
	}
	if len(obs.calls()) != 1 || slices.Contains(r.openSet(), r.issue.Number) {
		t.Errorf("%d observations, open set %v", len(obs.calls()), r.openSet())
	}
	wantLabels(t, r, labelPassed)
	if r.hc.grants.Load() != grants || len(r.disp.all()) != jobs {
		t.Error("a run was granted or dispatched")
	}
	r.mustReread()
	if got := r.auditBasis("pass-restored"); got != 1 {
		t.Errorf("%d pass-restored records after a reread", got)
	}
}

func TestPassed_ReplanRevert_UnobservedPass(t *testing.T) { // PIP-3, NFR-4, AGT-6 (passed-waiting-revert-stuck)
	t.Parallel()
	r, obs := observedRig(t)
	r.startedRun()
	r.plans.edit(func(v *intake.PlanView) { v.Committed.PlanRevision = "plan-r0" })
	r.finishRun(allPass())
	r.wantState("passed")
	if len(obs.calls()) != 0 {
		t.Fatalf("%d observations", len(obs.calls()))
	}
	replanWait(r)
	r.plans.edit(func(v *intake.PlanView) { v.Revision = planR1 })
	r.handOff(planR1)
	r.mustReread()
	r.wantState("passed")
	if len(obs.calls()) != 1 {
		t.Errorf("%d observations, want 1", len(obs.calls()))
	}
	if q := r.qualReason(); !q.Passed {
		t.Errorf("qualification = %+v", q)
	}
	if got := r.auditBasis("pass-restored"); got != 1 {
		t.Errorf("%d pass-restored records, want 1", got)
	}
}

func TestPassed_ReplanRevert_NotStanding(t *testing.T) { // PIP-3, NFR-4, AGT-6 (passed-waiting-revert-stuck)
	t.Parallel()
	r, _ := observedRig(t)
	r.startedRun()
	r.finishRun(allPass())
	replanWait(r)
	r.handOff("plan-r0")
	r.plans.edit(func(v *intake.PlanView) { v.Revision = planR1 })
	r.mustReread()
	if v := r.wantState("passed"); v.WaitReason != "plan-not-ready" {
		t.Errorf("wait reason = %q", v.WaitReason)
	}
	wantLabels(t, r, labelWaiting)
	r.wantOnPoll(t)
	if q := r.qualReason(); q.Passed || q.Reason != acceptance.QualNotReady {
		t.Errorf("qualification = %+v", q)
	}
	if got := r.auditBasis("pass-restored"); got != 1 {
		t.Errorf("%d pass-restored records, want 1", got)
	}
	for _, e := range r.acceptanceAudit("") {
		if e.Attrs["basis"] == "pass-restored" && e.Attrs["wait_reason"] != "plan-not-ready" {
			t.Errorf("restore record attrs = %v", e.Attrs)
		}
	}
	r.handOff(planR1)
	r.mustReread()
	if q := r.qualReason(); !q.Passed || q.Reason != acceptance.QualQualified {
		t.Errorf("qualification = %+v", q)
	}
}

func TestPassed_ReplanRevert_EpisodesCleared(t *testing.T) { // PIP-3, NFR-4, AGT-6 (passed-waiting-revert-stuck)
	t.Parallel()
	r := newRig(t)
	r.startedRun()
	r.finishRun(allPass())
	r.cands.set(acceptance.Candidate{}, acceptance.ErrCandidateUnavailable)
	r.plans.edit(func(v *intake.PlanView) {
		v.Revision = "plan-r2"
		v.Committed.PlanRevision = "plan-r2"
	})
	r.mustReread()
	if v := r.wantState("waiting"); v.WaitReason != "candidate-unavailable" || v.CandidateWait == nil {
		t.Fatalf("row = %+v", v)
	}
	r.plans.edit(func(v *intake.PlanView) {
		v.Revision = planR1
		v.Committed.PlanRevision = planR1
	})
	r.mustReread()
	v := r.wantState("passed")
	if v.CandidateWait != nil || v.AdmissionWait != nil {
		t.Errorf("episodes kept: %+v %+v", v.CandidateWait, v.AdmissionWait)
	}
}

func TestPassed_RevertWithPendingIntentNotQualified(t *testing.T) { // SEC-10, INT-9, PIP-3
	t.Parallel()
	r, obs := observedRig(t)
	r.startedRun()
	r.finishRun(allPass())
	r.plans.edit(func(v *intake.PlanView) { v.Revision = "plan-r2" })
	r.mustReread()
	r.wantState("waiting")
	r.intents.set(holdout.IntentState{Approved: intentV1, Pending: true, ScenarioIDs: []string{"persist", "toggle"}})
	r.plans.edit(func(v *intake.PlanView) { v.Revision = planR1 })
	r.mustReread()
	if v := r.wantState("passed"); v.WaitReason != "intent-not-approved" {
		t.Errorf("wait reason = %q", v.WaitReason)
	}
	if q := r.qualReason(); q.Passed || q.Reason != acceptance.QualIntentChanged {
		t.Errorf("qualification = %+v", q)
	}
	if n := len(obs.calls()); n != 1 {
		t.Errorf("%d observations, want only the original", n)
	}
}

func TestPassed_RevertAfterRepairMergeDoesNotRestore(t *testing.T) { // PIP-3
	t.Parallel()
	r := newRig(t)
	r.startedRun()
	r.finishRun(allPass())
	r.plans.edit(func(v *intake.PlanView) { v.Revision = "plan-r2" })
	r.mustReread()
	r.wantState("waiting")
	r.repairMerge(103, sha4)
	r.plans.edit(func(v *intake.PlanView) { v.Revision = planR1 })
	r.mustReread()
	r.wantState("running")
	if got := r.auditBasis("pass-restored"); got != 0 {
		t.Errorf("%d pass-restored records", got)
	}
}

func TestPassed_WithheldPassLabelIsWaiting(t *testing.T) { // PIP-3 (withheld-pass-label)
	t.Parallel()
	r := newRig(t)
	r.startedRun()
	r.plans.edit(func(v *intake.PlanView) { v.Committed.PlanRevision = "plan-r0" })
	r.finishRun(allPass())
	r.wantState("passed")
	wantLabels(t, r, labelWaiting)
	found := false
	for _, e := range r.acceptanceAudit("") {
		if e.Attrs["basis"] == "passed" {
			found = true
			if e.Attrs["wait_reason"] != "plan-not-ready" {
				t.Errorf("passed record attrs = %v", e.Attrs)
			}
		}
	}
	if !found {
		t.Error("no passed record")
	}
	r.handOff(planR1)
	r.mustReread()
	wantLabels(t, r, labelPassed)
	if got := r.auditBasis("pass-stands"); got != 1 {
		t.Errorf("%d pass-stands records, want 1", got)
	}
}

// replanHandedOff moves the plan to rev with the committed plan handed off.
func replanHandedOff(r *rig, rev string) {
	r.t.Helper()
	r.plans.edit(func(v *intake.PlanView) {
		v.Revision = rev
		v.Committed.PlanRevision = rev
	})
}

func TestPassed_RevertClearsUnpagedAdmissionEpisode(t *testing.T) { // PIP-15, P6, PIP-3 (stale-unpaged-admission-episode)
	t.Parallel()
	r := newRig(t)
	r.startedRun()
	r.finishRun(allPass())
	r.admit.refuse.Store(true)
	replanHandedOff(r, "plan-r2")
	r.mustReread()
	if v := r.wantState("passed"); v.AdmissionWait == nil || v.AdmissionWait.Paged {
		t.Fatalf("admission wait = %+v, want an unpaged episode", v.AdmissionWait)
	}
	r.admit.refuse.Store(false)
	replanHandedOff(r, planR1)
	r.mustReread()
	if v := r.wantState("passed"); v.AdmissionWait != nil {
		t.Fatalf("admission wait = %+v, want none after the revert", v.AdmissionWait)
	}
	r.clock.Advance(acceptance.DefaultAdmissionWait + time.Hour)
	r.admit.refuse.Store(true)
	replanHandedOff(r, "plan-r3")
	r.mustReread()
	if n := len(r.pager.all()); n != 0 {
		t.Fatalf("%d pages, want none", n)
	}
	v := r.wantState("passed")
	if v.AdmissionWait == nil || v.AdmissionWait.Since != r.now().UTC().Format(time.RFC3339Nano) {
		t.Fatalf("admission wait = %+v, want a fresh episode", v.AdmissionWait)
	}
	r.clock.Advance(acceptance.DefaultAdmissionWait)
	r.mustReread()
	if n := len(r.pager.all()); n != 1 {
		t.Errorf("%d pages, want 1", n)
	}
}

func TestPassed_RevertWhileAdmissionRefusedShowsWaiting(t *testing.T) { // PIP-3, AGT-6 (older-plan-pass-label-passed)
	t.Parallel()
	r := newRig(t)
	r.startedRun()
	r.finishRun(allPass())
	r.admit.refuse.Store(true)
	replanHandedOff(r, "plan-r2")
	r.mustReread()
	if v := r.wantState("passed"); v.AdmissionWait == nil || v.AdmissionWait.Paged {
		t.Fatalf("admission wait = %+v, want an unpaged episode", v.AdmissionWait)
	}
	wantLabels(t, r, labelWaiting)
	if got := r.auditBasis("pass-withheld"); got != 1 {
		t.Errorf("%d pass-withheld records, want 1", got)
	}
	for _, e := range r.acceptanceAudit("") {
		if e.Attrs["basis"] == "pass-withheld" && e.Attrs["wait_reason"] != "plan-change" {
			t.Errorf("record attrs = %v", e.Attrs)
		}
	}
	if q := r.qualReason(); q.Passed {
		t.Errorf("qualification = %+v", q)
	}
	n, calls := len(r.acceptanceAudit("")), (r.fg.adds.Load() + r.fg.removes.Load())
	r.mustReread()
	if got := len(r.acceptanceAudit("")); got != n {
		t.Errorf("a re-read added %d records", got-n)
	}
	if got := (r.fg.adds.Load() + r.fg.removes.Load()); got != calls {
		t.Errorf("a re-read made %d label calls", got-calls)
	}
}

func TestPassed_KeptOpenIntentLabelFlipsAudited(t *testing.T) { // AGT-6, NFR-4, PIP-3 (label-flip-unaudited)
	t.Parallel()
	r := newRig(t)
	r.startedRun()
	r.finishRun(allPass())
	n := len(r.acceptanceAudit(""))
	r.plans.edit(func(v *intake.PlanView) { v.Intent.Revision = "intent-2" })
	r.intents.set(holdout.IntentState{Approved: intentV1, Pending: true, ScenarioIDs: []string{"persist", "toggle"}})
	r.mustReread()
	wantLabels(t, r, labelWaiting)
	es := r.acceptanceAudit("")
	if len(es) != n+1 {
		t.Fatalf("%d records, want %d", len(es), n+1)
	}
	if e := es[n]; e.Attrs["basis"] != "pass-withheld" || e.Attrs["wait_reason"] != "intent-not-approved" || e.Target != "passed" {
		t.Errorf("record = target %q attrs %v", e.Target, e.Attrs)
	}
	r.mustReread()
	if got := len(r.acceptanceAudit("")); got != n+1 {
		t.Errorf("a re-read added %d records", got-n-1)
	}
	r.plans.edit(func(v *intake.PlanView) { v.Intent.Revision = intentV1 })
	r.intents.set(holdout.IntentState{Approved: intentV1, ScenarioIDs: []string{"persist", "toggle"}})
	r.mustReread()
	wantLabels(t, r, labelPassed)
	if got := r.auditBasis("pass-stands"); got != 1 {
		t.Errorf("%d pass-stands records, want 1", got)
	}
}

func TestPassed_ReplanRevert_PagedAdmissionEpisodeCleared(t *testing.T) { // PIP-15, P6, PIP-3
	t.Parallel()
	r := newRig(t)
	r.startedRun()
	r.finishRun(allPass())
	r.admit.refuse.Store(true)
	replanHandedOff(r, "plan-r2")
	r.mustReread()
	r.clock.Advance(acceptance.DefaultAdmissionWait)
	r.mustReread()
	v := r.wantState("waiting")
	if v.WaitReason != "awaiting-runner" || v.AdmissionWait == nil || !v.AdmissionWait.Paged || len(r.pager.all()) != 1 {
		t.Fatalf("row = %+v, %d pages", v, len(r.pager.all()))
	}
	replanHandedOff(r, planR1)
	r.mustReread()
	if v := r.wantState("passed"); v.AdmissionWait != nil {
		t.Errorf("admission wait = %+v", v.AdmissionWait)
	}
	if n := len(r.pager.all()); n != 1 {
		t.Errorf("%d pages, want 1", n)
	}
	wantLabels(t, r, labelPassed)
	if got := r.auditBasis("pass-restored"); got != 1 {
		t.Errorf("%d pass-restored records, want 1", got)
	}
	if q := r.qualReason(); !q.Passed {
		t.Errorf("qualification = %+v", q)
	}
}

func TestPassed_SwitchKeyRevertRestores(t *testing.T) { // PIP-3, NFR-4
	t.Parallel()
	r := newRig(t)
	r.startedRun()
	r.finishRun(allPass())
	key := ""
	r.plans.edit(func(v *intake.PlanView) {
		key = v.Key
		v.Key = key + "-other"
		v.Committed.PlanRevision = "plan-r0" // not handed off: the start waits
	})
	r.mustReread()
	r.wantState("waiting")
	r.plans.edit(func(v *intake.PlanView) {
		v.Key = key
		v.Committed.PlanRevision = v.Revision
	})
	r.mustReread()
	r.wantState("passed")
	if got := r.auditBasis("pass-restored"); got != 1 {
		t.Errorf("%d pass-restored records, want 1", got)
	}
}

func TestPassed_RevertWithChangedKeyDoesNotRestore(t *testing.T) { // SEC-11, PIP-3
	t.Parallel()
	r := newRig(t)
	r.startedRun()
	r.finishRun(allPass())
	key := ""
	r.plans.edit(func(v *intake.PlanView) {
		key = v.Key
		v.Key = key + "-other"
		v.Revision = "plan-r2"
		v.Committed.PlanRevision = "plan-r0"
	})
	r.mustReread()
	r.wantState("waiting")
	r.plans.edit(func(v *intake.PlanView) { v.Revision = planR1 })
	r.mustReread()
	if v := r.row(); v.State == "passed" {
		t.Errorf("state = %s", v.State)
	}
	if got := r.auditBasis("pass-restored"); got != 0 {
		t.Errorf("%d pass-restored records", got)
	}
	if q := r.qualReason(); q.Passed {
		t.Errorf("qualification = %+v", q)
	}
}

func TestPassed_RevertAfterUnverifiedMergeDoesNotRestore(t *testing.T) { // SEC-11, PIP-3
	t.Parallel()
	r := newRig(t)
	r.startedRun()
	r.finishRun(allPass())
	replanWait(r)
	r.mergePR(104, "b", sha4, false)
	r.plans.edit(func(v *intake.PlanView) { v.Revision = planR1 })
	r.mustReread()
	if got := r.auditBasis("pass-restored"); got != 0 {
		t.Errorf("%d pass-restored records", got)
	}
	if q := r.qualReason(); q.Passed {
		t.Errorf("qualification = %+v", q)
	}
	if v := r.row(); v.State != "blocked" || v.WaitReason != "merged-without-pass" {
		t.Errorf("row = %s/%s, want blocked merged-without-pass", v.State, v.WaitReason)
	}
}

// withheldPassRig is a passed row whose pass is withheld (the plan was not handed off) and labelled waiting.
func withheldPassRig(t *testing.T) (*rig, *recordingObserver) {
	t.Helper()
	r, obs := observedRig(t)
	r.startedRun()
	r.plans.edit(func(v *intake.PlanView) { v.Committed.PlanRevision = "plan-r0" })
	r.finishRun(allPass())
	wantLabels(t, r, labelWaiting)
	return r, obs
}

func (r *rig) plantLabels(add, remove []string) {
	r.t.Helper()
	ctx := r.t.Context()
	if len(add) > 0 {
		if err := r.fg.AddLabels(ctx, r.repo, r.issue.Number, add...); err != nil {
			r.t.Fatal(err)
		}
	}
	for _, l := range remove {
		if err := r.fg.RemoveLabel(ctx, r.repo, r.issue.Number, l); err != nil {
			r.t.Fatal(err)
		}
	}
}

func TestPassed_FlipRecordSurvivesObserverDeferral(t *testing.T) { // AGT-6, NFR-4
	t.Parallel()
	r, obs := withheldPassRig(t)
	r.handOff(planR1)
	obs.fail(acceptance.ErrObserverDeferred)
	if err := r.reread(); err == nil {
		t.Fatal("reread succeeded while the observer deferred")
	}
	obs.fail(nil)
	r.mustReread()
	if got := r.auditBasis("pass-stands"); got != 1 {
		t.Errorf("%d pass-stands records, want 1", got)
	}
	wantLabels(t, r, labelPassed)
	if got := len(obs.calls()); got != 1 {
		t.Errorf("%d observations, want 1", got)
	}
	r.mustReread()
	if got := r.auditBasis("pass-stands"); got != 1 {
		t.Errorf("%d pass-stands records after another re-read, want 1", got)
	}
}

func TestPassed_FlipRecordSurvivesLostCommit(t *testing.T) { // AGT-6, NFR-4
	t.Parallel()
	r, _ := withheldPassRig(t)
	r.handOff(planR1)
	if _, err := r.fn(); err != nil { // the label moves, the commit never happens
		t.Fatal(err)
	}
	r.mustReread()
	if got := r.auditBasis("pass-stands"); got != 1 {
		t.Fatalf("%d pass-stands records, want 1", got)
	}

	// The CAS variant: a function read before another re-read committed must conflict.
	r2, _ := withheldPassRig(t)
	r2.handOff(planR1)
	fn1, err := r2.fn()
	if err != nil {
		t.Fatal(err)
	}
	r2.mustReread()
	if err := r2.apply(fn1); !errors.Is(err, store.ErrConflict) {
		t.Fatalf("stale apply error = %v, want a conflict", err)
	}
	if got := r2.auditBasis("pass-stands"); got != 1 {
		t.Errorf("%d pass-stands records, want 1", got)
	}
}

func TestPassed_PlantedAcceptanceLabelWritesNoRecord(t *testing.T) { // SEC-1, AGT-6
	t.Parallel()
	r := newRig(t)
	r.startedRun()
	r.finishRun(allPass())
	wantLabels(t, r, labelPassed)
	r.plantLabels([]string{labelWaiting}, []string{labelPassed})
	r.mustReread()
	if got := r.auditBasis("pass-stands"); got != 0 {
		t.Errorf("%d pass-stands records from a planted label, want 0", got)
	}
	wantLabels(t, r, labelPassed)

	// A planted waiting label does not hide a real withhold, which records exactly once.
	r.plantLabels([]string{labelWaiting}, []string{labelPassed})
	r.plans.edit(func(v *intake.PlanView) { v.Intent.Revision = "intent-2" })
	r.intents.set(holdout.IntentState{Approved: intentV1, Pending: true, ScenarioIDs: []string{"persist", "toggle"}})
	r.mustReread()
	r.mustReread()
	if got := r.auditBasis("pass-withheld"); got != 1 {
		t.Errorf("%d pass-withheld records, want 1", got)
	}
	wantLabels(t, r, labelWaiting)

	// Both labels planted: the record count does not depend on them.
	r.plantLabels([]string{labelPassed}, nil)
	r.mustReread()
	if got := r.auditBasis("pass-withheld"); got != 1 {
		t.Errorf("%d pass-withheld records after duplicate labels, want 1", got)
	}
	if got := r.auditBasis("pass-stands"); got != 0 {
		t.Errorf("%d pass-stands records after duplicate labels, want 0", got)
	}
	wantLabels(t, r, labelWaiting)
}

func TestPassed_AdoptedFinalPassNoExtraFlipRecord(t *testing.T) { // AGT-6
	t.Parallel()
	r := newRig(t)
	r.startedRun()
	r.finishRun(allPass())
	replanHandedOff(r, "plan-r2")
	if _, err := r.fn(); err != nil { // the replan run is granted and dispatched, then the commit is lost
		t.Fatal(err)
	}
	r.driver.script(allPass())
	if err := r.runLatest(); err != nil {
		t.Fatal(err)
	}
	r.mustReread()
	if got := r.auditBasis("pass-withheld"); got != 0 {
		t.Errorf("%d pass-withheld records, want 0", got)
	}
	if got := r.auditBasis("pass-stands"); got != 0 {
		t.Errorf("%d pass-stands records, want 0", got)
	}
	wantLabels(t, r, labelPassed)
	var got []string
	for _, e := range r.acceptanceAudit("") {
		got = append(got, e.Attrs["basis"]+"/"+e.Attrs["wait_reason"])
	}
	want := []string{"initial/", "passed/", "plan-change/", "passed/"}
	if !slices.Equal(got, want) {
		t.Errorf("records = %v, want %v", got, want)
	}
}

func TestPassed_AdoptedWithheldPassNoExtraFlipRecord(t *testing.T) { // AGT-6
	t.Parallel()
	r := newRig(t)
	r.startedRun()
	r.finishRun(allPass())
	replanHandedOff(r, "plan-r2")
	if _, err := r.fn(); err != nil { // the replan run is granted and dispatched, then the commit is lost
		t.Fatal(err)
	}
	r.driver.script(allPass())
	if err := r.runLatest(); err != nil {
		t.Fatal(err)
	}
	r.plans.edit(func(v *intake.PlanView) { v.Key = "other-key" })
	r.mustReread()
	if got := r.auditBasis("pass-withheld"); got != 0 {
		t.Errorf("%d pass-withheld records, want 0", got)
	}
	if got := r.auditBasis("pass-stands"); got != 0 {
		t.Errorf("%d pass-stands records, want 0", got)
	}
	wantLabels(t, r, labelWaiting)
	var got []string
	for _, e := range r.acceptanceAudit("") {
		got = append(got, e.Attrs["basis"]+"/"+e.Attrs["wait_reason"])
	}
	want := []string{"initial/", "passed/", "plan-change/", "passed/plan-change"}
	if !slices.Equal(got, want) {
		t.Errorf("records = %v, want %v", got, want)
	}
}

func TestPassed_OlderIntentPassLabelledWaiting(t *testing.T) { // PIP-3
	t.Parallel()
	r := newRig(t)
	r.startedRun()
	r.plans.edit(func(v *intake.PlanView) { v.Intent.Revision = "intent-2" })
	r.finishRun(allPass())
	wantLabels(t, r, labelWaiting)
	if r.qualReason().Passed {
		t.Error("a pass for an older intent qualifies")
	}
}

func TestPassed_StalePlanPassRecordCarriesWaitReason(t *testing.T) { // AGT-6, PIP-3
	t.Parallel()
	for _, tc := range []struct {
		name string
		edit func(r *rig)
		want string
	}{
		{"plan", func(r *rig) { replanHandedOff(r, "plan-r2") }, "plan-change"},
		{"intent", func(r *rig) { r.plans.edit(func(v *intake.PlanView) { v.Intent.Revision = "intent-2" }) }, "intent-not-approved"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			r := newRig(t)
			r.startedRun()
			tc.edit(r)
			r.finishRun(allPass())
			wantLabels(t, r, labelWaiting)
			found := false
			for _, e := range r.acceptanceAudit("") {
				if e.Attrs["basis"] == "passed" {
					found = true
					if e.Attrs["wait_reason"] != tc.want {
						t.Errorf("wait_reason = %q, want %q", e.Attrs["wait_reason"], tc.want)
					}
				}
			}
			if !found {
				t.Error("no passed record")
			}
			r.mustReread()
			if got := r.auditBasis("pass-withheld"); got != 0 {
				t.Errorf("%d pass-withheld records, want 0", got)
			}
		})
	}
}
