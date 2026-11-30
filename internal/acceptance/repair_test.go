// Copyright 2026 The Lightsout Authors
// SPDX-License-Identifier: Apache-2.0

package acceptance_test

import (
	"encoding/json"
	"errors"
	"fmt"
	"reflect"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/google/go-cmp/cmp"

	"github.com/elliott-davis/lightsout/internal/acceptance"
	"github.com/elliott-davis/lightsout/internal/holdout"
	"github.com/elliott-davis/lightsout/internal/intake"
)

// repairMerge is a repair pull request of the feature merging through Verify with a pass.
func (r *rig) repairMerge(pr int, commit string) {
	r.t.Helper()
	r.mergePR(pr, fmt.Sprintf("repair-%d", pr), commit, true)
}

// failAndRepair runs the latest job to a failure of toggle and re-reads: the feature is repairing.
func (r *rig) failAndRepair() rowView {
	r.t.Helper()
	r.finishRun(failing("toggle"))
	return r.wantState("repairing")
}

// wantFailedRunKept asserts the failed run is the one history entry and the holdout store still holds it as a failure
// (INT-9 preserves the original failure).
func (r *rig) wantFailedRunKept(v rowView, failed string) {
	r.t.Helper()
	if len(v.History) != 1 {
		r.t.Fatalf("history = %d runs, want the failed run kept", len(v.History))
	}
	var kept struct {
		RunID   string `json:"run_id"`
		Verdict string `json:"verdict"`
	}
	if err := json.Unmarshal(v.History[0], &kept); err != nil {
		r.t.Fatal(err)
	}
	if kept.RunID != failed || kept.Verdict != "failed" {
		r.t.Errorf("history[0] = %+v, want the failed run %s", kept, failed)
	}
	cred, err := r.creds.SchedulerCredential(r.t.Context(), r.repo)
	if err != nil {
		r.t.Fatal(err)
	}
	if res, err := r.ho.RunResult(r.t.Context(), cred, failed); err != nil || !res.Final || res.Passed {
		r.t.Errorf("the failed run = final %v passed %v, %v; want it preserved as a failure", res.Final, res.Passed, err)
	}
}

func TestRepair_FailureKeepsFeatureDark(t *testing.T) { // PIP-15
	t.Parallel()
	r := newRig(t)
	r.startedRun()
	v := r.failAndRepair()
	if v.Repairs != 1 || !v.Current.Charged || v.Current.Verdict != "failed" {
		t.Fatalf("row = %+v", v)
	}
	q, err := r.svc.Qualification(t.Context(), r.repo, r.issue.Number)
	if err != nil || q.Passed || q.Reason != acceptance.QualNotPassed {
		t.Fatalf("qualification = %+v, %v; a failure must not qualify", q, err)
	}
	if got := r.labels(); !slices.Equal(got, []string{"lightsout:acceptance-repairing"}) {
		t.Errorf("labels = %v", got)
	}
	// Acceptance can only comment and label: the forge port has no push or file write at all.
	var methods []string
	ft := reflect.TypeFor[acceptance.Forge]()
	for i := range ft.NumMethod() {
		methods = append(methods, ft.Method(i).Name)
	}
	if want := []string{"AddLabels", "CreateComment", "GetIssue", "GetRepo", "ListComments", "RemoveLabel"}; !slices.Equal(methods, want) {
		t.Errorf("forge port = %v, want %v", methods, want)
	}
	if got := r.repairs.all(); len(got) != 1 || got[0].Key != "acceptance-repair:"+v.Current.RunID || got[0].Round != 1 {
		t.Errorf("repairs = %+v", got)
	}
	if len(r.pager.all()) != 0 {
		t.Error("a page for a failure within the limit")
	}
}

func TestRepair_FeedbackHasOnlyPublicFields(t *testing.T) { // PIP-15
	t.Parallel()
	fieldNames := func(ft reflect.Type) []string {
		var names []string
		for i := range ft.NumField() {
			names = append(names, ft.Field(i).Name)
		}
		return names
	}
	if got, want := fieldNames(reflect.TypeFor[acceptance.Feedback]()), []string{"ScenarioID", "Expected", "Symptom", "RunRef"}; !slices.Equal(got, want) {
		t.Fatalf("Feedback fields = %v, want exactly the four of PIP-15 %v", got, want)
	}
	// The repair request carries the run reference and the feedback, and no suite revision or anything else.
	if got, want := fieldNames(reflect.TypeFor[acceptance.RepairRequest]()), []string{"Key", "Repo", "Issue", "Feature", "Round", "RunRef", "Failures"}; !slices.Equal(got, want) {
		t.Fatalf("RepairRequest fields = %v, want %v", got, want)
	}
	r := newRig(t)
	v := r.startedRun()
	r.driver.script(driverStep{report: acceptance.Report{Scenarios: []acceptance.ScenarioReport{
		{ScenarioID: "persist", Passed: true}, {ScenarioID: "toggle", Symptom: holdout.SymptomTimeout},
	}}})
	if err := r.runLatest(); err != nil {
		t.Fatal(err)
	}
	r.mustReread()
	reqs := r.repairs.all()
	if len(reqs) != 1 {
		t.Fatalf("%d repair requests", len(reqs))
	}
	want := []acceptance.Feedback{{
		ScenarioID: "toggle", Expected: []string{"the page is dark"}, Symptom: "the scenario did not finish in time", RunRef: v.Current.RunID,
	}}
	if d := cmp.Diff(want, reqs[0].Failures); d != "" {
		t.Errorf("failures (-want +got):\n%s", d)
	}
	if reqs[0].RunRef != v.Current.RunID || reqs[0].Feature != r.issue.NodeID || reqs[0].Issue != r.issue.Number {
		t.Errorf("request = %+v", reqs[0])
	}
	// The receipt shows the same and nothing else.
	var body string
	for _, c := range r.comments() {
		if strings.Contains(c.Body, ":failed -->") {
			body = c.Body
		}
	}
	mustContain(t, "the failure receipt", body, "the page is dark")
	mustContain(t, "the failure receipt", body, "the scenario did not finish in time")
	mustContain(t, "the failure receipt", body, v.Current.RunID)
}

func TestRepair_FrozenSuiteAcrossRepairs(t *testing.T) { // PIP-15
	t.Parallel()
	r := newRig(t)
	r.startedRun()
	v := r.failAndRepair()
	if v.Pinned != string(r.rev) {
		t.Fatalf("pinned = %q, want the failing revision", v.Pinned)
	}
	// A plain successor cannot be proposed, let alone approved (INT-9).
	if _, err := r.ho.Propose(t.Context(), "qe", r.bundle(r.rev, intentV1, nil)); !errors.Is(err, holdout.ErrFrozen) {
		t.Fatalf("plain successor of a failed revision: %v, want ErrFrozen", err)
	}
	r.repairMerge(103, sha4)
	r.cands.set(candidateOf(sha4), nil)
	r.mustReread()
	v = r.wantState("running")
	if v.Current.Basis != "repair" || v.Current.Record.SuiteRevision != string(r.rev) || v.Seq != 2 {
		t.Fatalf("rerun = %+v", v.Current)
	}
	if !slices.Contains(v.Current.Contains, sha4) {
		t.Errorf("the rerun contains %v, want the repair commit", v.Current.Contains)
	}
	cs := r.cands.calls()
	if got := cs[len(cs)-1].Contains; !slices.Equal(got, []string{sha1, sha2, sha4}) {
		t.Errorf("the candidate must contain %v", got)
	}
}

func TestRepair_RerunNeedsRepairMergedThroughVerify(t *testing.T) { // PIP-15
	t.Parallel()
	t.Run("a repair merged without a pass blocks and pages", func(t *testing.T) {
		t.Parallel()
		r := newRig(t)
		r.startedRun()
		r.failAndRepair()
		grants := r.hc.grants.Load()
		r.mergePR(103, "repair-103", sha4, false)
		r.mustReread()
		if v := r.wantState("blocked"); v.WaitReason != "merged-without-pass" {
			t.Errorf("wait reason = %q", v.WaitReason)
		}
		if r.hc.grants.Load() != grants {
			t.Error("a run started on a repair that merged without a pass")
		}
		if got := r.pager.all(); len(got) != 1 || got[0].Reason != acceptance.ReasonMergedWithoutPass {
			t.Errorf("pages = %+v", got)
		}
	})
	t.Run("a repair merged with a pass reruns with basis repair", func(t *testing.T) {
		t.Parallel()
		r := newRig(t)
		r.startedRun()
		r.failAndRepair()
		r.repairMerge(103, sha4)
		r.cands.set(candidateOf(sha4), nil)
		r.mustReread()
		v := r.wantState("running")
		if v.Current.Basis != "repair" || !slices.Contains(v.Current.Contains, sha4) {
			t.Fatalf("run = %+v", v.Current)
		}
	})
	t.Run("a merge of no feature never reruns", func(t *testing.T) {
		t.Parallel()
		r := newRig(t)
		r.startedRun()
		r.failAndRepair()
		grants := r.hc.grants.Load()
		// Verify tells observers of every merge; one with no feature is ignored.
		if err := r.svc.MergeObserved(t.Context(), r.repo, mergeOfNoFeature(777, sha4)); err != nil {
			t.Fatal(err)
		}
		r.mustReread()
		r.wantState("repairing")
		if r.hc.grants.Load() != grants {
			t.Error("an unrelated merge started a run")
		}
	})
	t.Run("the failing run's own commits do not rerun it", func(t *testing.T) {
		t.Parallel()
		r := newRig(t)
		r.startedRun()
		r.failAndRepair()
		grants := r.hc.grants.Load()
		r.mustReread()
		r.mustReread()
		if r.hc.grants.Load() != grants {
			t.Error("a re-read with no repair started a run")
		}
	})
}

func TestRepair_CapBlocksAndPagesOwner(t *testing.T) { // PIP-15
	t.Parallel()
	r := newRig(t) // the install's acceptanceRepairs is 2
	if r.cfg.Repairs != 2 {
		t.Fatalf("repairs = %d", r.cfg.Repairs)
	}
	r.startedRun()
	r.failAndRepair()
	r.repairMerge(103, sha4)
	r.mustReread()
	r.wantState("running")
	r.failAndRepair()
	if reqs := r.repairs.all(); len(reqs) != 2 || reqs[1].Round != 2 {
		t.Fatalf("repair requests = %+v", reqs)
	}
	if len(r.pager.all()) != 0 {
		t.Fatal("paged before the limit")
	}
	r.repairMerge(104, strings.Repeat("9", 40))
	r.mustReread()
	r.wantState("running")
	r.finishRun(failing("toggle", "persist"))
	v := r.wantState("blocked")
	if v.WaitReason != "repair-cap" || v.Repairs != 2 {
		t.Fatalf("row = %+v", v)
	}
	if got := len(r.repairs.all()); got != 2 {
		t.Errorf("%d repair requests, want no third", got)
	}
	pages := r.pager.all()
	if len(pages) != 1 || pages[0].Reason != acceptance.ReasonRepairCap || pages[0].Key != "acceptance-page:"+v.Current.RunID || pages[0].RunRef != v.Current.RunID {
		t.Fatalf("pages = %+v", pages)
	}
	r.mustReread()
	r.mustReread()
	if len(r.pager.all()) != 1 || len(r.repairs.all()) != 2 {
		t.Errorf("a re-read of a blocked feature acted: %d pages, %d repairs", len(r.pager.all()), len(r.repairs.all()))
	}
	if got := r.labels(); !slices.Equal(got, []string{"lightsout:acceptance-blocked"}) {
		t.Errorf("labels = %v", got)
	}
	// A repair merge does not unblock it: only a corrected suite does.
	r.repairMerge(105, strings.Repeat("8", 40))
	r.mustReread()
	r.wantState("blocked")
}

func TestRepair_SuiteCorrectionReruns(t *testing.T) { // PIP-15, INT-9
	t.Parallel()
	correction := func(r *rig, failedRun, intent string) holdout.Revision {
		b := r.bundle(r.rev, intent, &holdout.Correction{Replaces: r.rev, FailedRun: failedRun, Reason: "the test was wrong"})
		b.Files[0].Bytes = append(b.Files[0].Bytes, " corrected"...)
		rev, err := r.ho.Propose(r.t.Context(), "qe", b)
		if err != nil {
			r.t.Fatalf("propose the correction: %v", err)
		}
		return rev
	}
	t.Run("a corrected suite reruns and refunds the round once", func(t *testing.T) {
		t.Parallel()
		r := newRig(t)
		v := r.startedRun()
		failed, oldRev := v.Current.RunID, v.Current.Record.SuiteRevision
		v = r.failAndRepair()
		if v.Repairs != 1 {
			t.Fatalf("repairs = %d", v.Repairs)
		}
		grants := r.hc.grants.Load()
		rev2 := correction(r, failed, intentV1)
		r.mustReread() // proposed, not reviewed
		if r.hc.grants.Load() != grants {
			t.Fatal("a run started on an unreviewed correction")
		}
		if v = r.wantState("repairing"); v.WaitReason != "suite-not-eligible" {
			t.Errorf("wait reason = %q", v.WaitReason)
		}
		r.review(rev2, intentV1)
		r.cands.set(candidateOf(sha4), nil)
		r.mustReread()
		v = r.wantState("running")
		if v.Current.Basis != "suite-correction" || v.Current.Record.SuiteRevision != string(rev2) || v.Current.Record.IntentRevision != intentV1 {
			t.Fatalf("rerun = %+v", v.Current)
		}
		if v.Repairs != 0 || !slices.Equal(v.Refunded, []string{failed}) {
			t.Errorf("repairs %d refunded %v, want the round refunded once", v.Repairs, v.Refunded)
		}
		r.wantFailedRunKept(v, failed)
		r.wantCorrectionLink(failed, oldRev)
		// The corrected run fails too: its own round is charged, and the first is not refunded again.
		r.failAndRepair()
		if v = r.row(); v.Repairs != 1 || len(v.Refunded) != 1 {
			t.Errorf("repairs %d refunded %v", v.Repairs, v.Refunded)
		}
	})
	t.Run("a head change with another intent is an intent reset", func(t *testing.T) {
		t.Parallel()
		r := newRig(t)
		v := r.startedRun()
		failed := v.Current.RunID
		r.failAndRepair()
		r.intents.set(holdout.IntentState{Approved: "intent-2", ScenarioIDs: []string{"persist", "toggle"}})
		r.plans.edit(func(v *intake.PlanView) { v.Intent.Revision = "intent-2" })
		rev2 := correction(r, failed, "intent-2")
		r.review(rev2, "intent-2")
		r.cands.set(candidateOf(sha4), nil)
		r.mustReread()
		v = r.wantState("running")
		if v.Current.Basis != "initial" || v.Repairs != 0 || len(v.Refunded) != 0 || v.Current.Record.IntentRevision != "intent-2" || v.Current.Record.SuiteRevision != string(rev2) {
			t.Fatalf("after the intent change: %+v repairs %d refunded %v", v.Current, v.Repairs, v.Refunded)
		}
		if len(v.History) != 1 {
			t.Errorf("history = %d runs, want the failed run kept", len(v.History))
		}
		if got := r.acceptanceAudit("waiting"); len(got) == 0 || got[len(got)-1].Attrs["basis"] != "intent-changed" {
			t.Errorf("no intent-changed record: %+v", got)
		}
	})
}

// wantCorrectionLink checks the INT-9 rerun's audit record and receipt name the failed run and its revision.
func (r *rig) wantCorrectionLink(failed, oldRev string) {
	r.t.Helper()
	linked := false
	for _, e := range r.acceptanceAudit("running") { //nolint:gocritic // a test helper; the copy is harmless
		if e.Attrs["basis"] == "suite-correction" {
			linked = e.Attrs["corrects_run"] == failed && e.Attrs["replaced_revision"] == oldRev
		}
	}
	if !linked {
		r.t.Errorf("no suite-correction record links run %s and revision %s", failed, oldRev)
	}
	named := false
	for _, c := range r.comments() { //nolint:gocritic // a test helper; the copy is harmless
		named = named || strings.Contains(c.Body, "follows a correction of the private suite") && strings.Contains(c.Body, failed)
	}
	if !named {
		r.t.Errorf("no receipt names the failed run %s", failed)
	}
}

// newIntent moves the approved intent to intent-2, approves a suite for it and sets a candidate that holds the latest
// merge. A caller whose suite revision was frozen by a failure passes a correction that replaces it.
func (r *rig) newIntent(corr *holdout.Correction) {
	r.t.Helper()
	r.intents.set(holdout.IntentState{Approved: "intent-2", ScenarioIDs: []string{"persist", "toggle"}})
	r.plans.edit(func(v *intake.PlanView) { v.Intent.Revision = "intent-2" })
	r.approve(r.bundle(r.rev, "intent-2", corr))
	r.cands.set(candidateOf(strings.Repeat("9", 40)), nil)
}

// wantLifted asserts a block from the state was lifted by the new intent: a fresh run on intent-2 with the repair
// count reset, the failed runs kept and the label moved.
func (r *rig) wantLifted(wantHistory int) {
	r.t.Helper()
	v := r.wantState("running")
	if v.Current == nil || v.Current.Record.IntentRevision != "intent-2" || v.Repairs != 0 || len(v.Refunded) != 0 {
		r.t.Errorf("after the intent change: %+v repairs %d refunded %v", v.Current, v.Repairs, v.Refunded)
	}
	if len(v.History) < wantHistory {
		r.t.Errorf("history = %d runs, want the failed runs kept (at least %d)", len(v.History), wantHistory)
	}
	var found bool
	es := r.acceptanceAudit("waiting")
	for i := range es {
		found = found || es[i].Attrs["basis"] == "intent-changed" && es[i].Attrs["from"] == "blocked"
	}
	if !found {
		r.t.Errorf("no intent-changed record from blocked: %+v", r.acceptanceAudit("waiting"))
	}
	if slices.Contains(r.labels(), "lightsout:acceptance-blocked") {
		r.t.Errorf("labels = %v, want the blocked label gone", r.labels())
	}
}

func TestRepair_CapLiftedByNewIntent(t *testing.T) { // PIP-15, INT-9
	t.Parallel()
	t.Run("repair cap", func(t *testing.T) {
		t.Parallel()
		r := cappedRig(t)
		r.newIntent(&holdout.Correction{Replaces: r.rev, FailedRun: r.disp.all()[0].RunID, Reason: "the test was wrong"})
		r.mustReread()
		r.wantLifted(1)
	})
	t.Run("view ahead of live intent stays blocked", func(t *testing.T) { // INT-9, PIP-15, SEC-10
		t.Parallel()
		for _, live := range []holdout.IntentState{
			{Approved: "intent-1", ScenarioIDs: []string{"persist", "toggle"}},
			{Approved: "intent-2", Pending: true, ScenarioIDs: []string{"persist", "toggle"}},
		} {
			wantHeldUntilConfirmed(t, live)
		}
	})
	t.Run("runner unavailable", func(t *testing.T) {
		t.Parallel()
		r := newRig(t)
		r.startedRun()
		for range 2 {
			r.clock.Advance(61 * time.Minute)
			r.mustReread()
		}
		jobs := r.disp.all()
		if _, err := r.ho.Open(t.Context(), holdout.Credential("runner:"+jobs[2].Assignment), jobs[2].RunID, 3); err != nil {
			t.Fatal(err)
		}
		r.clock.Advance(31 * time.Minute)
		r.mustReread()
		if v := r.wantState("blocked"); v.WaitReason != "runner-unavailable" {
			t.Fatalf("wait reason = %q", v.WaitReason)
		}
		r.newIntent(nil)
		r.mustReread()
		r.wantLifted(0)
	})
}

func TestRepair_IntentResetReadFailureKeepsBlock(t *testing.T) { // PIP-15, INT-9, SEC-10
	t.Parallel()
	t.Run("live intent read fails", func(t *testing.T) { // INT-9, SEC-10
		t.Parallel()
		r := cappedRig(t)
		before := r.wantState("blocked")
		runs := len(r.disp.all())
		r.newIntent(&holdout.Correction{Replaces: r.rev, FailedRun: r.disp.all()[0].RunID, Reason: "the test was wrong"})
		r.intents.mu.Lock()
		r.intents.err = errors.New("intake is down")
		r.intents.mu.Unlock()
		if err := r.reread(); err == nil || !strings.Contains(err.Error(), "read live intent") {
			t.Fatalf("reread error = %v, want one naming read live intent", err)
		}
		v := r.wantState("blocked")
		if v.WaitReason != "repair-cap" || v.Repairs != before.Repairs {
			t.Errorf("wait reason %q repairs %d, want repair-cap kept and %d", v.WaitReason, v.Repairs, before.Repairs)
		}
		if !slices.Contains(r.labels(), "lightsout:acceptance-blocked") {
			t.Errorf("labels = %v, want the blocked label kept", r.labels())
		}
		if n := r.auditBasis("intent-changed"); n != 0 {
			t.Errorf("%d intent-changed records, want none", n)
		}
		if n := len(r.disp.all()); n != runs {
			t.Errorf("%d jobs, want %d", n, runs)
		}
		r.intents.mu.Lock()
		r.intents.err = nil
		r.intents.mu.Unlock()
		r.intents.set(holdout.IntentState{Approved: "intent-2", ScenarioIDs: []string{"persist", "toggle"}})
		r.mustReread()
		r.wantLifted(1)
	})
}

func TestRepair_IntentResetViewAheadLeavesRepairing(t *testing.T) { // PIP-15, INT-9, SEC-10
	t.Parallel()
	t.Run("view ahead of live intent leaves a repairing row as it was", func(t *testing.T) { // INT-9, PIP-15, SEC-10
		t.Parallel()
		for _, live := range []holdout.IntentState{
			{Approved: "intent-1", ScenarioIDs: []string{"persist", "toggle"}},
			{Approved: "intent-2", Pending: true, ScenarioIDs: []string{"persist", "toggle"}},
		} {
			r := newRig(t)
			r.startedRun()
			r.finishRun(failing("toggle"))
			before := r.wantState("repairing")
			if before.Repairs != 1 || before.Current == nil {
				t.Fatalf("row = %+v, want one repair and a current run", before)
			}
			runs := len(r.disp.all())
			r.newIntent(&holdout.Correction{Replaces: r.rev, FailedRun: r.disp.all()[0].RunID, Reason: "the test was wrong"})
			r.intents.set(live)
			r.mustReread()
			v := r.wantState("repairing")
			if v.Repairs != before.Repairs || len(v.History) != len(before.History) || v.Current == nil || v.Current.RunID != before.Current.RunID || v.Pinned != before.Pinned {
				t.Errorf("live %+v: row changed: %+v, want %+v", live, v, before)
			}
			if n := r.auditBasis("intent-changed"); n != 0 {
				t.Errorf("live %+v: %d intent-changed records, want none", live, n)
			}
			if n := len(r.disp.all()); n != runs {
				t.Errorf("live %+v: %d jobs, want %d", live, n, runs)
			}
			r.intents.set(holdout.IntentState{Approved: "intent-2", ScenarioIDs: []string{"persist", "toggle"}})
			r.mustReread()
			if n := r.auditBasis("intent-changed"); n != 1 {
				t.Errorf("live %+v: %d intent-changed records once confirmed, want 1", live, n)
			}
			if v := r.row(); v.Repairs != 0 {
				t.Errorf("live %+v: repairs = %d once confirmed, want 0", live, v.Repairs)
			}
		}
	})
}

func TestRepair_IntentResetRunnerUnavailableHeld(t *testing.T) { // PIP-15, INT-9, SEC-10
	t.Parallel()
	t.Run("runner unavailable held until confirmed", func(t *testing.T) { // INT-9, PIP-15, SEC-10
		t.Parallel()
		r := newRig(t)
		r.startedRun()
		for range 2 {
			r.clock.Advance(61 * time.Minute)
			r.mustReread()
		}
		jobs := r.disp.all()
		if _, err := r.ho.Open(t.Context(), holdout.Credential("runner:"+jobs[2].Assignment), jobs[2].RunID, 3); err != nil {
			t.Fatal(err)
		}
		r.clock.Advance(31 * time.Minute)
		r.mustReread()
		before := r.wantState("blocked")
		if before.WaitReason != "runner-unavailable" {
			t.Fatalf("wait reason = %q", before.WaitReason)
		}
		runs, grants := len(r.disp.all()), r.hc.grants.Load()
		r.newIntent(nil)
		r.intents.set(holdout.IntentState{Approved: "intent-1", ScenarioIDs: []string{"persist", "toggle"}})
		r.mustReread()
		if v := r.wantState("blocked"); v.WaitReason != "runner-unavailable" || v.Repairs != before.Repairs {
			t.Errorf("wait reason %q repairs %d, want runner-unavailable kept", v.WaitReason, v.Repairs)
		}
		if n := r.auditBasis("intent-changed"); n != 0 {
			t.Errorf("%d intent-changed records, want none", n)
		}
		if !slices.Contains(r.labels(), "lightsout:acceptance-blocked") {
			t.Errorf("labels = %v, want the blocked label kept", r.labels())
		}
		r.wantOnPoll(t)
		if n := len(r.disp.all()); n != runs {
			t.Errorf("%d jobs, want %d", n, runs)
		}
		if n := r.hc.grants.Load(); n != grants {
			t.Errorf("%d grants, want %d", n, grants)
		}
		r.intents.set(holdout.IntentState{Approved: "intent-2", ScenarioIDs: []string{"persist", "toggle"}})
		r.mustReread()
		r.wantLifted(0)
	})
}

func TestRepair_IntentResetMergedWithoutPassStays(t *testing.T) { // PIP-15, INT-9, SEC-10
	t.Parallel()
	t.Run("merged-without-pass stays", func(t *testing.T) {
		t.Parallel()
		r := newRig(t)
		r.startedRun()
		r.finishRun(failing("toggle"))
		r.mergeAll()
		r.mergePR(150, "x", sha4, false)
		r.mustReread()
		before := r.wantState("blocked")
		if before.WaitReason != "merged-without-pass" {
			t.Fatalf("wait reason = %q", before.WaitReason)
		}
		jobs := len(r.disp.all())
		r.newIntent(&holdout.Correction{Replaces: r.rev, FailedRun: r.disp.all()[0].RunID, Reason: "the test was wrong"})
		r.mustReread()
		if v := r.wantState("blocked"); v.Repairs != before.Repairs || len(v.History) != len(before.History) {
			t.Errorf("repairs %d history %d, want %d and %d unchanged", v.Repairs, len(v.History), before.Repairs, len(before.History))
		}
		if v := r.wantState("blocked"); v.WaitReason != "merged-without-pass" {
			t.Errorf("wait reason = %q, want merged-without-pass kept", v.WaitReason)
		}
		if n := len(r.disp.all()); n != jobs {
			t.Errorf("%d jobs dispatched after a merge without a pass and a new intent, want %d", n, jobs)
		}
		if n := r.auditBasis("intent-changed"); n != 0 {
			t.Errorf("%d intent-changed records, want none", n)
		}
	})
}

func TestRepair_IntentResetLedgerFullStays(t *testing.T) { // PIP-15, INT-9, SEC-10
	t.Parallel()
	t.Run("ledger full stays", func(t *testing.T) {
		t.Parallel()
		r := newRig(t)
		r.startedRun()
		r.finishRun(allPass())
		for i := range 70 {
			r.observe(200+i, "x", fmt.Sprintf("%040x", i+1), true)
		}
		r.mustReread()
		if v := r.wantState("blocked"); v.WaitReason != "merge-ledger-full" {
			t.Fatalf("wait reason = %q", v.WaitReason)
		}
		r.newIntent(nil)
		r.mustReread()
		if v := r.wantState("blocked"); v.WaitReason != "merge-ledger-full" {
			t.Errorf("wait reason = %q, want merge-ledger-full kept", v.WaitReason)
		}
		if n := r.auditBasis("intent-changed"); n != 0 {
			t.Errorf("%d intent-changed records, want none", n)
		}
	})
}

// wantOnPoll asserts the feature is still in the open set, due one poll interval from now.
func (r *rig) wantOnPoll(t *testing.T) {
	t.Helper()
	if !slices.Contains(r.openSet(), r.issue.Number) {
		t.Errorf("open set = %v, want #%d kept on the poll", r.openSet(), r.issue.Number)
	}
	after, ok := r.openAfter(r.issue.Number)
	if want := r.now().Add(time.Minute); !ok || !after.Equal(want) {
		t.Errorf("open after = %v (ok %v), want %v", after, ok, want)
	}
}

// wantHeldUntilConfirmed asserts a capped feature whose view shows a new intent that the live intent does not confirm
// stays blocked, untouched, until the live intent confirms it.
func wantHeldUntilConfirmed(t *testing.T, live holdout.IntentState) {
	t.Helper()
	r := cappedRig(t)
	before := r.wantState("blocked")
	runs, grants := len(r.disp.all()), r.hc.grants.Load()
	r.newIntent(&holdout.Correction{Replaces: r.rev, FailedRun: r.disp.all()[0].RunID, Reason: "the test was wrong"})
	r.intents.set(live)
	r.mustReread()
	v := r.wantState("blocked")
	if v.WaitReason != "repair-cap" || v.Repairs != before.Repairs {
		t.Errorf("live %+v: wait reason %q repairs %d, want repair-cap kept and %d", live, v.WaitReason, v.Repairs, before.Repairs)
	}
	if n := len(r.disp.all()); n != runs {
		t.Errorf("live %+v: %d jobs, want %d", live, n, runs)
	}
	if n := r.hc.grants.Load(); n != grants {
		t.Errorf("live %+v: %d grants, want %d", live, n, grants)
	}
	if n := r.auditBasis("intent-changed"); n != 0 {
		t.Errorf("live %+v: %d intent-changed records, want none", live, n)
	}
	if !slices.Contains(r.labels(), "lightsout:acceptance-blocked") {
		t.Errorf("live %+v: labels = %v, want the blocked label kept", live, r.labels())
	}
	r.wantOnPoll(t)
	r.intents.set(holdout.IntentState{Approved: "intent-2", ScenarioIDs: []string{"persist", "toggle"}})
	r.mustReread()
	r.wantLifted(1)
}

// TestRepair_HeldRunningFailureUsesRunIntent: a run in flight at intent-1 that fails while the view runs ahead to an
// unconfirmed intent-2 never gets intent-2's Then text into a receipt or a repair request.
func TestRepair_HeldRunningFailureUsesRunIntent(t *testing.T) { // INT-9, PIP-15, SEC-10
	t.Parallel()
	const secret = "UNCONFIRMED-THEN-TEXT"
	for _, live := range []holdout.IntentState{
		{Approved: "intent-1", ScenarioIDs: []string{"persist", "toggle"}},
		{Approved: "intent-2", Pending: true, ScenarioIDs: []string{"persist", "toggle"}},
	} {
		t.Run(fmt.Sprintf("live %s pending %v", live.Approved, live.Pending), func(t *testing.T) { // INT-9, PIP-15, SEC-10
			t.Parallel()
			r := newRig(t)
			r.startedRun()
			r.plans.edit(func(v *intake.PlanView) {
				v.Intent.Revision = "intent-2"
				for i := range v.Intent.Scenarios {
					v.Intent.Scenarios[i].Then = []string{secret}
				}
			})
			r.driver.script(failing("toggle"))
			if err := r.runLatest(); err != nil { // the store refuses a runner while the live intent is pending
				t.Fatalf("runner: %v", err)
			}
			r.intents.set(live)
			r.mustReread()
			wantNoText(t, r, secret)
			if n := r.auditBasis("intent-changed"); n != 0 {
				t.Errorf("%d intent-changed records, want none", n)
			}
		})
	}
	t.Run("same revision keeps the text", func(t *testing.T) { // INT-9, PIP-15, SEC-10
		t.Parallel()
		r := newRig(t)
		r.startedRun()
		r.plans.edit(func(v *intake.PlanView) {
			for i := range v.Intent.Scenarios {
				v.Intent.Scenarios[i].Then = []string{secret}
			}
		})
		r.finishRun(failing("toggle"))
		reqs := r.repairs.all()
		if len(reqs) != 1 || len(reqs[0].Failures) == 0 || !slices.Contains(reqs[0].Failures[0].Expected, secret) {
			t.Errorf("repair requests = %+v, want the approved text", reqs)
		}
		var found bool
		for _, c := range r.comments() {
			found = found || strings.Contains(c.Body, secret)
		}
		if !found {
			t.Error("no receipt carries the approved text")
		}
	})
}

// TestRepair_HeldRowStartWaitsForReset: a start reached on a held row after the live intent confirms between the reset's
// read and the grant's read never adopts the new revision without the reset.
func TestRepair_HeldRowStartWaitsForReset(t *testing.T) { // INT-9, PIP-15, SEC-10
	t.Parallel()
	r := newRig(t)
	r.startedRun()
	r.finishRun(failing("toggle"))
	r.mergeAll()
	r.mustReread()
	r.wantState("repairing")
	runs, grants := len(r.disp.all()), r.hc.grants.Load()
	r.newIntent(&holdout.Correction{Replaces: r.rev, FailedRun: r.disp.all()[0].RunID, Reason: "x"})
	r.intents.set(holdout.IntentState{Approved: "intent-1", ScenarioIDs: []string{"persist", "toggle"}})
	r.intents.mu.Lock()
	r.intents.flip = &holdout.IntentState{Approved: "intent-2", ScenarioIDs: []string{"persist", "toggle"}}
	r.intents.mu.Unlock()
	r.repairMerge(103, sha4)
	r.mustReread()
	if n := len(r.disp.all()); n != runs {
		t.Errorf("%d jobs, want %d", n, runs)
	}
	if n := r.hc.grants.Load(); n != grants {
		t.Errorf("%d grants, want %d", n, grants)
	}
	if v := r.row(); v.State == "running" || v.Repairs != 1 {
		t.Errorf("state %q repairs %d, want the held row untouched", v.State, v.Repairs)
	}
	if n := r.auditBasis("intent-changed"); n != 0 {
		t.Errorf("%d intent-changed records, want none yet", n)
	}
	r.mustReread()
	if n := r.auditBasis("intent-changed"); n != 1 {
		t.Errorf("%d intent-changed records, want 1", n)
	}
	v := r.wantState("running")
	if v.Repairs != 0 || v.Current == nil || v.Current.Record.IntentRevision != "intent-2" {
		t.Errorf("after the reset: repairs %d current %+v, want a fresh run at intent-2", v.Repairs, v.Current)
	}
}

// wantNoText asserts the one repair request and every comment are free of text.
func wantNoText(t *testing.T, r *rig, text string) {
	t.Helper()
	cs := r.comments()
	for i := range cs {
		if strings.Contains(cs[i].Body, text) {
			t.Errorf("a comment carries the unconfirmed text: %q", cs[i].Body)
		}
	}
	reqs := r.repairs.all()
	if len(reqs) != 1 {
		t.Fatalf("%d repair requests, want 1", len(reqs))
	}
	for _, f := range reqs[0].Failures {
		if slices.ContainsFunc(f.Expected, func(e string) bool { return strings.Contains(e, text) }) {
			t.Errorf("the repair request carries the unconfirmed text: %v", f.Expected)
		}
	}
}
