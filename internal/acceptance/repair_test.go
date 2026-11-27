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
	if want := []string{"AddLabels", "CreateComment", "GetIssue", "ListComments", "RemoveLabel"}; !slices.Equal(methods, want) {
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
