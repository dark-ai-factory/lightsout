// Copyright 2026 The Lightsout Authors
// SPDX-License-Identifier: Apache-2.0

package acceptance_test

import (
	"encoding/json"
	"errors"
	"fmt"
	"reflect"
	"slices"
	"strconv"
	"strings"
	"testing"
	"time"

	"github.com/google/go-cmp/cmp"

	"github.com/elliott-davis/lightsout/internal/acceptance"
	"github.com/elliott-davis/lightsout/internal/forge"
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
		r := newRigCfg(t, nil, func(c *acceptance.Config) { c.MaxRefunds = 2 }) // not the default 3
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
		r.wantRefundAudit(v.Current.RunID, failed, oldRev, 2)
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

// runnerGoneRig is a feature blocked as runner-unavailable: no runner reported for any attempt of the current run. With
// withRepair a failure and a repair merge come first, so the budget is spent and the suite revision is pinned.
func runnerGoneRig(t *testing.T, withRepair bool) *rig {
	t.Helper()
	return runnerGoneRigWith(t, withRepair, nil)
}

// runnerGoneRigWith is runnerGoneRig with the scheduler's dependencies edited before it is built.
func runnerGoneRigWith(t *testing.T, withRepair bool, mut func(*acceptance.Deps)) *rig {
	t.Helper()
	r := newRigWith(t, mut)
	r.startedRun()
	if withRepair {
		r.failAndRepair()
		r.repairMerge(103, sha4)
		r.mustReread()
		r.wantState("running")
	}
	r.killRun()
	if v := r.wantState("blocked"); v.WaitReason != "runner-unavailable" {
		t.Fatalf("wait reason = %q", v.WaitReason)
	}
	return r
}

// killRun lets every attempt of the running run die with no runner reporting, until the run is blocked as
// runner-unavailable: two retries, then the last attempt is opened and its report deadline passes.
func (r *rig) killRun() {
	r.t.Helper()
	for range 2 {
		r.clock.Advance(61 * time.Minute)
		r.mustReread()
	}
	jobs := r.disp.all()
	last := jobs[len(jobs)-1]
	if _, err := r.ho.Open(r.t.Context(), holdout.Credential("runner:"+last.Assignment), last.RunID, 3); err != nil {
		r.t.Fatal(err)
	}
	r.clock.Advance(31 * time.Minute)
	r.mustReread()
}

// runnerGoneCorrection is the correction a renewed approval carries when a failure pinned the suite.
func (r *rig) runnerGoneCorrection(withRepair bool) *holdout.Correction {
	if !withRepair {
		return nil
	}
	return &holdout.Correction{Replaces: r.rev, FailedRun: r.disp.all()[0].RunID, Reason: "x"}
}

// runnerGoneSnapshot is what a held block must not change: jobs, grants, pages and running receipts.
type runnerGoneSnapshot struct {
	row                  rowView
	jobs, pages, running int
	comments             int
	grants               int64
}

func (r *rig) runnerGoneSnap() runnerGoneSnapshot {
	r.t.Helper()
	return runnerGoneSnapshot{
		row: r.row(), jobs: len(r.disp.all()), grants: r.hc.grants.Load(), pages: len(r.pager.all()), running: r.receipts("running"),
		comments: len(r.comments()),
	}
}

// wantRunnerGoneHeld asserts the block stays with nothing started, paged or granted since before.
func (r *rig) wantRunnerGoneHeld(before runnerGoneSnapshot, wantCurrent bool) rowView {
	r.t.Helper()
	v := r.wantState("blocked")
	if v.WaitReason != "runner-unavailable" || (v.Current != nil) != wantCurrent {
		r.t.Errorf("wait reason %q current %v, want runner-unavailable and a current run %v", v.WaitReason, v.Current, wantCurrent)
	}
	if n := len(r.disp.all()); n != before.jobs {
		r.t.Errorf("%d jobs, want %d", n, before.jobs)
	}
	if n := r.hc.grants.Load(); n != before.grants {
		r.t.Errorf("%d grants, want %d", n, before.grants)
	}
	if n := len(r.pager.all()); n != before.pages {
		r.t.Errorf("%d pages, want %d", n, before.pages)
	}
	if n := r.receipts("running"); n != before.running {
		r.t.Errorf("%d running receipts, want %d", n, before.running)
	}
	if n := len(r.comments()); n != before.comments {
		r.t.Errorf("%d issue comments, want %d: a held block posts none", n, before.comments)
	}
	if !slices.Contains(r.labels(), "lightsout:acceptance-blocked") {
		r.t.Errorf("labels = %v, want the blocked label kept", r.labels())
	}
	return v
}

// wantRunnerGoneReset asserts the budget reset of a confirmed renewed approval with the block kept.
func (r *rig) wantRunnerGoneReset(before runnerGoneSnapshot) {
	r.t.Helper()
	v := r.wantRunnerGoneHeld(before, false)
	if v.Repairs != 0 || len(v.Refunded) != 0 || v.Pinned != "" || v.IntentRev != "" {
		r.t.Errorf("repairs %d refunded %v pinned %q intent %q, want the budget reset", v.Repairs, v.Refunded, v.Pinned, v.IntentRev)
	}
	if len(v.History) != len(before.row.History)+1 {
		r.t.Errorf("history = %d runs, want %d: the dead run archived, earlier runs kept", len(v.History), len(before.row.History)+1)
	}
	if n := r.auditBasis("intent-changed"); n != 1 {
		r.t.Errorf("%d intent-changed records, want 1", n)
	}
	var found bool
	es := r.acceptanceAudit("blocked")
	for i := range es {
		a := es[i].Attrs
		found = found || a["basis"] == "intent-changed" && a["from"] == "blocked" && a["wait_reason"] == "runner-unavailable"
	}
	if !found {
		r.t.Errorf("no intent-changed record from blocked with wait_reason runner-unavailable: %+v", es)
	}
	r.wantRunnerGoneOnPoll(r.t)
}

// wantRunnerGoneOnPoll asserts a runner-unavailable block with automatic lifts left stays in the open set, looked at
// again after RunnerRecheck (WI-24eba): it holds a slot while it waits for evidence that a runner works again.
func (r *rig) wantRunnerGoneOnPoll(t *testing.T) {
	t.Helper()
	if !slices.Contains(r.openSet(), r.issue.Number) {
		t.Errorf("open set = %v, want #%d kept on the poll", r.openSet(), r.issue.Number)
	}
	after, ok := r.openAfter(r.issue.Number)
	if want := r.now().Add(acceptance.DefaultRunnerRecheck); !ok || !after.Equal(want) {
		t.Errorf("open after = %v (ok %v), want %v", after, ok, want)
	}
}

func TestRepair_IntentResetRunnerUnavailableHeld(t *testing.T) { // PIP-15, INT-9, P6
	t.Parallel()
	t.Run("confirmed intent resets the budget and keeps the block", func(t *testing.T) {
		t.Parallel()
		for _, withRepair := range []bool{true, false} {
			t.Run(fmt.Sprintf("repair=%v", withRepair), func(t *testing.T) {
				t.Parallel()
				r := runnerGoneRig(t, withRepair)
				before := r.runnerGoneSnap()
				if withRepair && (before.row.Repairs != 1 || before.row.Pinned == "") {
					t.Fatalf("repairs %d pinned %q, want a spent budget and a pinned suite", before.row.Repairs, before.row.Pinned)
				}
				r.newIntent(r.runnerGoneCorrection(withRepair))
				r.mustReread()
				r.wantRunnerGoneReset(before)
			})
		}
	})
	t.Run("held until confirmed, then budget reset with block kept", func(t *testing.T) { // SEC-10
		t.Parallel()
		for _, tc := range []struct {
			name string
			live holdout.IntentState
		}{
			{"live old approved", holdout.IntentState{Approved: "intent-1", ScenarioIDs: []string{"persist", "toggle"}}},
			{"live pending", holdout.IntentState{Approved: "intent-2", Pending: true, ScenarioIDs: []string{"persist", "toggle"}}},
		} {
			t.Run(tc.name, func(t *testing.T) {
				t.Parallel()
				r := runnerGoneRig(t, true)
				before := r.runnerGoneSnap()
				r.newIntent(r.runnerGoneCorrection(true))
				r.intents.set(tc.live)
				r.mustReread()
				if v := r.wantRunnerGoneHeld(before, true); v.Repairs != before.row.Repairs {
					t.Errorf("live %+v: repairs %d, want %d kept", tc.live, v.Repairs, before.row.Repairs)
				}
				if n := r.auditBasis("intent-changed"); n != 0 {
					t.Errorf("live %+v: %d intent-changed records, want none", tc.live, n)
				}
				r.wantRunnerGoneOnPoll(t)
				r.intents.set(holdout.IntentState{Approved: "intent-2", ScenarioIDs: []string{"persist", "toggle"}})
				r.mustReread()
				r.wantRunnerGoneReset(before)
			})
		}
	})
}

func TestRepair_IntentResetReadFailureKeepsRunnerUnavailable(t *testing.T) { // INT-9, SEC-10
	t.Parallel()
	r := runnerGoneRig(t, true)
	before := r.runnerGoneSnap()
	r.newIntent(r.runnerGoneCorrection(true))
	r.intents.mu.Lock()
	r.intents.err = errors.New("intake is down")
	r.intents.mu.Unlock()
	if err := r.reread(); err == nil || !strings.Contains(err.Error(), "read live intent") {
		t.Fatalf("reread error = %v, want one naming read live intent", err)
	}
	v := r.wantRunnerGoneHeld(before, true)
	if v.Repairs != before.row.Repairs || v.Pinned != before.row.Pinned || v.IntentRev != before.row.IntentRev {
		t.Errorf("repairs %d pinned %q intent %q, want the budget kept", v.Repairs, v.Pinned, v.IntentRev)
	}
	if n := r.auditBasis("intent-changed"); n != 0 {
		t.Errorf("%d intent-changed records, want none", n)
	}
	r.intents.mu.Lock()
	r.intents.err = nil
	r.intents.mu.Unlock()
	r.intents.set(holdout.IntentState{Approved: "intent-2", ScenarioIDs: []string{"persist", "toggle"}})
	r.mustReread()
	r.wantRunnerGoneReset(before)
}

func TestRepair_RunnerUnavailableHeldStartsNothing(t *testing.T) { // PIP-15, P6
	t.Parallel()
	r := runnerGoneRig(t, true)
	before := r.runnerGoneSnap()
	r.newIntent(r.runnerGoneCorrection(true))
	r.mustReread()
	r.wantRunnerGoneReset(before)
	after := r.runnerGoneSnap()
	steps := []struct {
		name string
		do   func()
	}{
		{"reread", func() {}},
		{"plan revision changes", func() {
			r.plans.edit(func(v *intake.PlanView) { v.Revision = "plan-2" })
		}},
		{"feature merge through Verify", func() { r.repairMerge(104, strings.Repeat("e", 40)) }},
		{"owner approves again and it is confirmed", func() {
			r.intents.set(holdout.IntentState{Approved: "intent-3", ScenarioIDs: []string{"persist", "toggle"}})
			r.plans.edit(func(v *intake.PlanView) { v.Intent.Revision = "intent-3" })
		}},
		{"view runs ahead of the live intent", func() {
			r.plans.edit(func(v *intake.PlanView) { v.Intent.Revision = "intent-4" })
		}},
	}
	for _, st := range steps {
		st.do()
		r.mustReread()
		v := r.wantRunnerGoneHeld(after, false)
		if v.State == "running" || v.State == "waiting" {
			t.Errorf("%s: state %q, want the block kept", st.name, v.State)
		}
		// The reset cleared the stored intent revision, so a later approval or a view that runs ahead finds nothing to
		// reset and writes no second intent-changed record.
		if n := r.auditBasis("intent-changed"); n != 1 {
			t.Errorf("%s: %d intent-changed records, want 1", st.name, n)
		}
	}
}

// TestRepair_RunnerUnavailableHeldStartsNothingOnCorrection pins that a reviewed QE suite revision does not restart a
// runner-unavailable block, with or without a current run.
func TestRepair_RunnerUnavailableHeldStartsNothingOnCorrection(t *testing.T) { // PIP-15, P6, SEC-11
	t.Parallel()
	propose := func(r *rig, parent holdout.Revision, intent string, corr *holdout.Correction, suffix string) holdout.Revision {
		r.t.Helper()
		b := r.bundle(parent, intent, corr)
		b.Files[0].Bytes = append(b.Files[0].Bytes, suffix...)
		rev, err := r.ho.Propose(r.t.Context(), "qe", b)
		if err != nil {
			r.t.Fatalf("propose: %v", err)
		}
		r.review(rev, intent)
		return rev
	}
	t.Run("same-intent correction before any reset", func(t *testing.T) {
		t.Parallel()
		r := runnerGoneRig(t, true)
		before := r.runnerGoneSnap()
		corr := &holdout.Correction{Replaces: r.rev, FailedRun: r.disp.all()[0].RunID, Reason: "the test was wrong"}
		propose(r, r.rev, intentV1, corr, " corrected")
		r.cands.set(candidateOf(strings.Repeat("9", 40)), nil)
		for range 2 {
			r.mustReread()
			r.wantRunnerGoneHeld(before, true)
		}
		if n := r.auditBasis("intent-changed"); n != 0 {
			t.Errorf("%d intent-changed records, want 0", n)
		}
	})
	t.Run("new eligible suite revision after the reset", func(t *testing.T) {
		t.Parallel()
		r := runnerGoneRig(t, true)
		before := r.runnerGoneSnap()
		r.intents.set(holdout.IntentState{Approved: "intent-2", ScenarioIDs: []string{"persist", "toggle"}})
		r.plans.edit(func(v *intake.PlanView) { v.Intent.Revision = "intent-2" })
		rev2 := r.approve(r.bundle(r.rev, "intent-2", r.runnerGoneCorrection(true)))
		r.cands.set(candidateOf(strings.Repeat("9", 40)), nil)
		r.mustReread()
		r.wantRunnerGoneReset(before)
		after := r.runnerGoneSnap()
		propose(r, rev2, "intent-2", nil, " corrected2")
		for range 2 {
			r.mustReread()
			r.wantRunnerGoneHeld(after, false)
		}
	})
}

// wantMergeHeld asserts a merge without a pass paged the owner pages times and started, granted and labeled nothing
// else on a runner-unavailable block.
func (r *rig) wantMergeHeld(after runnerGoneSnapshot, pages int) {
	r.t.Helper()
	if n := len(r.pager.all()); n != after.pages+pages {
		r.t.Errorf("%d pages, want %d", n, after.pages+pages)
	}
	if n := len(r.disp.all()); n != after.jobs {
		r.t.Errorf("%d jobs, want %d", n, after.jobs)
	}
	if n := r.hc.grants.Load(); n != after.grants {
		r.t.Errorf("%d grants, want %d", n, after.grants)
	}
	if n := r.receipts("running"); n != after.running {
		r.t.Errorf("%d running receipts, want %d", n, after.running)
	}
	if !slices.Contains(r.labels(), "lightsout:acceptance-blocked") {
		r.t.Errorf("labels = %v, want the blocked label kept", r.labels())
	}
}

// TestRepair_RunnerUnavailableHeldAfterResetDeniesInputs pins that, after a renewed approval reset the budget, the
// inputs that would otherwise move a feature on still leave a runner-unavailable block where it is.
func TestRepair_RunnerUnavailableHeldAfterResetDeniesInputs(t *testing.T) { // PIP-15, P6, SEC-11
	t.Parallel()
	reset := func(t *testing.T) (*rig, runnerGoneSnapshot) {
		t.Helper()
		r := runnerGoneRig(t, true)
		before := r.runnerGoneSnap()
		r.newIntent(r.runnerGoneCorrection(true))
		r.mustReread()
		r.wantRunnerGoneReset(before)
		snap := r.runnerGoneSnap()
		return r, snap
	}
	t.Run("merge without a pass", func(t *testing.T) {
		t.Parallel()
		r, after := reset(t)
		r.mergePR(150, "x", sha4, false)
		r.mustReread()
		v := r.wantState("blocked")
		if v.WaitReason != "runner-unavailable" || v.Current != nil {
			t.Errorf("wait reason %q current %v, want runner-unavailable kept with no run", v.WaitReason, v.Current)
		}
		r.wantMergeHeld(after, 1)
		var found int
		es := r.acceptanceAudit("")
		for i := range es {
			if es[i].Attrs["basis"] == "merged-without-pass" {
				found++
				if got := es[i].Attrs["offenders"]; got != "" && !strings.Contains(got, "150") {
					t.Errorf("offenders = %q, want 150", got)
				}
			}
		}
		if found != 1 {
			t.Errorf("%d merged-without-pass records, want 1", found)
		}
		r.mustReread()
		r.wantMergeHeld(after, 1)
		if n := r.auditBasis("merged-without-pass"); n != 1 {
			t.Errorf("%d merged-without-pass records after a second reread, want 1", n)
		}
	})
	t.Run("close and reopen", func(t *testing.T) {
		t.Parallel()
		r, after := reset(t)
		if err := r.fg.SetIssueState(t.Context(), r.repo, r.issue.Number, forge.IssueClosed); err != nil {
			t.Fatal(err)
		}
		r.mustReread()
		if err := r.fg.SetIssueState(t.Context(), r.repo, r.issue.Number, forge.IssueOpen); err != nil {
			t.Fatal(err)
		}
		r.mustReread()
		r.wantRunnerGoneHeld(after, false)
	})
	t.Run("qualification denied", func(t *testing.T) {
		t.Parallel()
		r, _ := reset(t)
		if q := r.qualReason(); q.Passed {
			t.Errorf("qualification = %+v, want none while blocked", q)
		}
	})
}

// TestRepair_RunnerUnavailableResetThenTransferStarts pins that a transfer is the way out of a runner-unavailable
// block that a renewed approval reset: the new place starts fresh.
func TestRepair_RunnerUnavailableResetThenTransferStarts(t *testing.T) { // PIP-15, P6
	t.Parallel()
	r := runnerGoneRig(t, true)
	before := r.runnerGoneSnap()
	r.newIntent(r.runnerGoneCorrection(true))
	r.mustReread()
	r.wantRunnerGoneReset(before)
	node, oldRepo, n := r.issue.NodeID, r.repo, r.issue.Number
	if v := r.row(); v.RunnerBlock == nil {
		t.Fatalf("row = %+v, want the block snapshot before the transfer", v)
	}
	r.editRow("f:"+node, func(m map[string]any) { m["runner_lifts"] = 1 })
	jobs := len(r.disp.all())
	b := r.otherRepo()
	moved := r.transfer(oldRepo, n, b)
	r.movePlan(b, moved.Number)
	r.mustRereadAt(b, moved.Number)
	r.mustRereadAt(b, moved.Number)
	if got := r.transferredReceipts(node, b, moved.Number); len(got) == 0 {
		t.Error("no transferred receipt at the new place")
	}
	if got := r.transferredRecords(); len(got) != 1 {
		t.Errorf("%d transferred records, want 1", len(got))
	}
	if v := r.row(); v.State == "blocked" || v.WaitReason == "runner-unavailable" {
		t.Fatalf("row at the new place = %+v, want the block gone", v)
	} else if v.RunnerBlock != nil || v.RunnerLifts != 0 || v.Lifted != nil {
		t.Errorf("row at the new place = %+v, want the block snapshot, the lift count and the lift note reset by the transfer", v)
	}
	// The new place has its own suite and its own approved intent.
	r.intents.set(holdout.IntentState{Approved: intentV1, ScenarioIDs: []string{"persist", "toggle"}})
	r.plans.edit(func(v *intake.PlanView) { v.Intent.Revision = intentV1 })
	r.readyAt(b, moved)
	r.mustReread()
	v := r.wantState("running")
	if v.Current == nil || v.Current.Basis != "initial" {
		t.Errorf("run = %+v, want a new initial run", v.Current)
	}
	if got := len(r.disp.all()); got <= jobs {
		t.Errorf("%d jobs, want a new one beyond %d", got, jobs)
	}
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

// timingOut is a driver step where the named scenarios time out and the rest pass.
func timingOut(ids ...string) driverStep {
	var rep acceptance.Report
	for _, id := range []string{"persist", "toggle"} {
		if slices.Contains(ids, id) {
			rep.Scenarios = append(rep.Scenarios, acceptance.ScenarioReport{ScenarioID: id, Symptom: holdout.SymptomTimeout})
		} else {
			rep.Scenarios = append(rep.Scenarios, acceptance.ScenarioReport{ScenarioID: id, Passed: true})
		}
	}
	return driverStep{report: rep}
}

// cappedBy is a feature blocked at the repair cap by three runs that end as the given steps.
func cappedBy(t *testing.T, steps [3]driverStep, beforeLast func(r *rig)) *rig {
	t.Helper()
	r := newRig(t)
	r.startedRun()
	r.finishRun(steps[0])
	r.wantState("repairing")
	r.repairMerge(103, sha4)
	r.mustReread()
	r.wantState("running")
	r.finishRun(steps[1])
	r.wantState("repairing")
	r.repairMerge(104, strings.Repeat("9", 40))
	r.mustReread()
	if beforeLast != nil {
		beforeLast(r)
	}
	r.finishRun(steps[2])
	if v := r.wantState("blocked"); v.WaitReason != "repair-cap" {
		t.Fatalf("row = %+v", v)
	}
	return r
}

func TestRepair_CapPageDetailOnlyWhenAllTimeouts(t *testing.T) { // PIP-15, P6
	t.Parallel()
	tests := []struct {
		name       string
		steps      [3]driverStep
		beforeLast func(r *rig)
		want       string
	}{
		{"every failure a timeout", [3]driverStep{timingOut("toggle"), timingOut("toggle", "persist"), timingOut("persist")}, nil, acceptance.PageDetailAllTimeouts},
		{"a mismatch in the first run", [3]driverStep{failing("toggle"), timingOut("toggle"), timingOut("toggle")}, nil, ""},
		{"a mismatch in the last run", [3]driverStep{timingOut("toggle"), timingOut("toggle"), failing("toggle")}, nil, ""},
		{"a mixed run", [3]driverStep{timingOut("toggle"), timingOut("toggle"), {report: acceptance.Report{Scenarios: []acceptance.ScenarioReport{
			{ScenarioID: "persist", Symptom: holdout.SymptomTimeout}, {ScenarioID: "toggle", Symptom: holdout.SymptomMismatch},
		}}}}, nil, ""},
		{"a short history", [3]driverStep{timingOut("toggle"), timingOut("toggle"), timingOut("toggle")}, func(r *rig) {
			r.editRow("f:"+r.issue.NodeID, func(m map[string]any) { m["history"] = []any{} }) // the bounded history lost a run
		}, ""},
	}
	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			r := cappedBy(t, tc.steps, tc.beforeLast)
			pages := r.pager.all()
			if len(pages) != 1 || pages[0].Reason != acceptance.ReasonRepairCap || pages[0].Detail != tc.want {
				t.Fatalf("pages = %+v, want one repair-cap page with detail %q", pages, tc.want)
			}
			var blocked string
			for _, c := range r.comments() {
				if strings.Contains(c.Body, ":blocked -->") {
					blocked = c.Body
				}
			}
			if got := strings.Contains(blocked, "check the runners"); got != (tc.want != "") {
				t.Errorf("timeout sentence in the blocked receipt = %v, want %v:\n%s", got, tc.want != "", blocked)
			}
		})
	}
}

// wantRefundAudit checks the first correction's audit record and receipt under a MaxRefunds of 2: the round was refunded
// and the failed run's suite number is named.
func (r *rig) wantRefundAudit(rerun, failed, oldRev string, maxRefunds int) {
	r.t.Helper()
	attrs := r.lastCorrectionAudit()
	for k, want := range map[string]string{
		"refund": "refunded", "refunds_used": "1", "refunds_allowed": strconv.Itoa(maxRefunds), "replaced_suite_number": "1", "suite_number": "2",
		"corrects_run": failed, "replaced_revision": oldRev,
	} {
		if attrs[k] != want {
			r.t.Errorf("audit %s = %q, want %q", k, attrs[k], want)
		}
	}
	if body := r.runningReceipt(rerun); !strings.Contains(body, "failed on suite revision `1`") || !strings.Contains(body, "refunded (1 of "+strconv.Itoa(maxRefunds)) {
		r.t.Errorf("running receipt = %q, want the failed run's suite number and the refund", body)
	}
}

// proposeCorrection proposes a QE correction that replaces the revision, citing a run that failed on it.
func (r *rig) proposeCorrection(replaces holdout.Revision, failedRun, intent string) holdout.Revision {
	r.t.Helper()
	b := r.bundle(replaces, intent, &holdout.Correction{Replaces: replaces, FailedRun: failedRun, Reason: "the test was wrong"})
	b.Files[0].Bytes = append(b.Files[0].Bytes, " corrected"...)
	rev, err := r.ho.Propose(r.t.Context(), "qe", b)
	if err != nil {
		r.t.Fatalf("propose the correction: %v", err)
	}
	return rev
}

// correctAndRerun corrects the pinned head of a failed feature (citing its current run), has it reviewed and re-reads:
// the feature runs again on the corrected head.
func (r *rig) correctAndRerun(v rowView, intent string) (rowView, holdout.Revision) {
	r.t.Helper()
	rev := r.proposeCorrection(holdout.Revision(v.Pinned), v.Current.RunID, intent)
	r.review(rev, intent)
	r.mustReread()
	return r.wantState("running"), rev
}

// lastCorrectionAudit is the attributes of the newest suite-correction record of the feature's running state.
func (r *rig) lastCorrectionAudit() map[string]string {
	r.t.Helper()
	es := r.acceptanceAudit("running")
	for i := len(es) - 1; i >= 0; i-- {
		if es[i].Attrs["basis"] == "suite-correction" {
			return es[i].Attrs
		}
	}
	r.t.Fatal("no suite-correction record")
	return nil
}

// runningReceipt is the body of the running receipt of a run, or "".
func (r *rig) runningReceipt(runID string) string {
	r.t.Helper()
	marker := acceptance.MarkerLine(runID, "running")
	for _, c := range r.comments() { //nolint:gocritic // a test helper; the copy is harmless
		if strings.HasPrefix(c.Body, marker) {
			return c.Body
		}
	}
	return ""
}

// boundedCapRig drives the fail, correct, fail loop with MaxRefunds 1 (not the default 3, and the install's repairs are 2)
// to the repair cap. It returns the rig, the number of charged failed runs and the cap-blocking run.
func boundedCapRig(t *testing.T) (r *rig, charged int, capRun string) {
	t.Helper()
	r = newRigCfg(t, nil, func(c *acceptance.Config) { c.MaxRefunds = 1 })
	v := r.startedRun()
	failedRun := v.Current.RunID
	fail := func() {
		v = r.failAndRepair()
		charged++
	}
	fail()
	if v.Repairs != 1 {
		t.Fatalf("repairs = %d", v.Repairs)
	}
	// The first correction gets the round back.
	v, _ = r.correctAndRerun(v, intentV1)
	if v.Repairs != 0 || len(v.Refunded) != 1 || v.Refunded[0] != failedRun {
		t.Fatalf("repairs %d refunded %v, want the round refunded", v.Repairs, v.Refunded)
	}
	if a := r.lastCorrectionAudit(); a["refund"] != "refunded" || a["refunds_used"] != "1" || a["refunds_allowed"] != "1" {
		t.Errorf("audit = %v", a)
	}
	if body := r.runningReceipt(v.Current.RunID); !strings.Contains(body, "refunded (1 of 1") {
		t.Errorf("receipt = %q", body)
	}
	// The second does not: the allowance is used, so the round counts.
	fail()
	if v.Repairs != 1 {
		t.Fatalf("repairs = %d", v.Repairs)
	}
	v, _ = r.correctAndRerun(v, intentV1)
	if v.Repairs != 1 || len(v.Refunded) != 1 {
		t.Fatalf("repairs %d refunded %v, want the round kept", v.Repairs, v.Refunded)
	}
	if a := r.lastCorrectionAudit(); a["refund"] != "allowance-used" || a["refunds_used"] != "1" || a["refunds_allowed"] != "1" {
		t.Errorf("audit = %v", a)
	}
	if body := r.runningReceipt(v.Current.RunID); !strings.Contains(body, "refunds are used") {
		t.Errorf("receipt = %q", body)
	}
	// Keep failing and correcting until the cap blocks.
	for v.Repairs < r.cfg.Repairs {
		fail()
		if v.Repairs < r.cfg.Repairs {
			v, _ = r.correctAndRerun(v, intentV1)
		}
	}
	v, _ = r.correctAndRerun(v, intentV1)
	r.finishRun(failing("toggle"))
	v = r.wantState("blocked")
	if v.WaitReason != "repair-cap" {
		t.Fatalf("wait reason = %q", v.WaitReason)
	}
	if want := r.cfg.Repairs + r.cfg.MaxRefunds; charged != want {
		t.Errorf("%d charged failed runs before the cap, want repairs + refunds = %d", charged, want)
	}
	if got := len(r.repairs.all()); got != charged {
		t.Errorf("%d repair requests, want %d", got, charged)
	}
	capRun = v.Current.RunID
	pages := r.pager.all()
	if len(pages) != 1 || pages[0].Reason != acceptance.ReasonRepairCap || pages[0].Key != "acceptance-page:"+capRun {
		t.Fatalf("pages = %+v", pages)
	}
	return r, charged, capRun
}

func TestRepair_SuiteCorrectionRefundsBounded(t *testing.T) { // PIP-15, INT-9, P6
	t.Parallel()
	t.Run("the loop reaches the cap and pages once", func(t *testing.T) {
		t.Parallel()
		boundedCapRig(t)
	})
	t.Run("a correction of the cap-blocking run is not charged and pages again", func(t *testing.T) {
		t.Parallel()
		r, charged, capRun := boundedCapRig(t)
		before := r.row()
		nv, _ := r.correctAndRerun(before, intentV1)
		if a := r.lastCorrectionAudit(); a["refund"] != "not-charged" || a["corrects_run"] != capRun || a["refunds_used"] != "1" {
			t.Errorf("audit = %v", a)
		}
		if nv.Repairs != before.Repairs || len(nv.Refunded) != len(before.Refunded) {
			t.Errorf("repairs %d refunded %v, want them unchanged (%d, %v)", nv.Repairs, nv.Refunded, before.Repairs, before.Refunded)
		}
		if body := r.runningReceipt(nv.Current.RunID); !strings.Contains(body, "follows a correction") || strings.Contains(body, "repair round charged") {
			t.Errorf("receipt = %q", body)
		}
		r.finishRun(failing("toggle"))
		nv = r.wantState("blocked")
		if nv.WaitReason != "repair-cap" || nv.Repairs != before.Repairs {
			t.Fatalf("row = %+v", nv)
		}
		pages := r.pager.all()
		if len(pages) != 2 || pages[1].Key != "acceptance-page:"+nv.Current.RunID || pages[1].Key == pages[0].Key {
			t.Errorf("pages = %+v, want one new page for the new run", pages)
		}
		if got := len(r.repairs.all()); got != charged {
			t.Errorf("%d repair requests, want none for the post-cap runs (%d)", got, charged)
		}
	})
	t.Run("an already-refunded run is not-charged", func(t *testing.T) {
		t.Parallel()
		r := newRigCfg(t, nil, func(c *acceptance.Config) { c.MaxRefunds = 2 })
		r.startedRun()
		v := r.failAndRepair()
		failed := v.Current.RunID
		r.editRow("f:"+r.issue.NodeID, func(m map[string]any) { m["refunded"] = []any{failed} })
		nv, _ := r.correctAndRerun(r.row(), intentV1)
		if a := r.lastCorrectionAudit(); a["refund"] != "not-charged" || a["refunds_used"] != "1" || a["refunds_allowed"] != "2" {
			t.Errorf("audit = %v", a)
		}
		if nv.Repairs != 1 || !slices.Equal(nv.Refunded, []string{failed}) {
			t.Errorf("repairs %d refunded %v, want them unchanged", nv.Repairs, nv.Refunded)
		}
	})
	t.Run("an intent reset restores the allowance", func(t *testing.T) {
		t.Parallel()
		wantIntentResetRestoresAllowance(t)
	})
}

// wantIntentResetRestoresAllowance uses up the refund allowance, approves intent-2 and checks the next correction is
// refunded again under it.
func wantIntentResetRestoresAllowance(t *testing.T) {
	t.Helper()
	r := newRigCfg(t, nil, func(c *acceptance.Config) { c.MaxRefunds = 1 })
	r.startedRun()
	v := r.failAndRepair()
	r.correctAndRerun(v, intentV1)
	v = r.failAndRepair()
	_, head := r.correctAndRerun(v, intentV1)
	if a := r.lastCorrectionAudit(); a["refund"] != "allowance-used" {
		t.Fatalf("audit = %v, want the allowance used", a)
	}
	v = r.failAndRepair()
	r.rev = head
	r.newIntent(&holdout.Correction{Replaces: head, FailedRun: v.Current.RunID, Reason: "the test was wrong"})
	r.mustReread()
	v = r.wantState("running")
	if v.Current.Record.IntentRevision != "intent-2" || v.Repairs != 0 || len(v.Refunded) != 0 {
		t.Fatalf("after the reset: %+v repairs %d refunded %v", v.Current, v.Repairs, v.Refunded)
	}
	v = r.failAndRepair()
	v, _ = r.correctAndRerun(v, "intent-2")
	if a := r.lastCorrectionAudit(); a["refund"] != "refunded" || a["refunds_used"] != "1" {
		t.Errorf("audit = %v, want a refund under intent-2", a)
	}
	if len(v.Refunded) != 1 {
		t.Errorf("refunded = %v", v.Refunded)
	}
}

func TestNew_MaxRefundsConfig(t *testing.T) { // PIP-15, P6
	t.Parallel()
	r := newRig(t)
	for _, n := range []int{-1, acceptance.MaxRefundsLimit + 1} {
		cfg := r.cfg
		cfg.MaxRefunds = n
		if _, err := acceptance.New(r.deps, cfg); err == nil {
			t.Errorf("MaxRefunds %d was accepted", n)
		}
	}
	cfg := r.cfg
	cfg.MaxRefunds = acceptance.MaxRefundsLimit
	if _, err := acceptance.New(r.deps, cfg); err != nil {
		t.Errorf("MaxRefunds %d: %v", cfg.MaxRefunds, err)
	}
	// Zero behaves as the default.
	if r.cfg.MaxRefunds != 0 {
		t.Fatalf("the rig sets MaxRefunds %d", r.cfg.MaxRefunds)
	}
	r.startedRun()
	v := r.failAndRepair()
	r.correctAndRerun(v, intentV1)
	if a := r.lastCorrectionAudit(); a["refunds_allowed"] != strconv.Itoa(acceptance.DefaultMaxRefunds) {
		t.Errorf("refunds_allowed = %q, want the default %d", a["refunds_allowed"], acceptance.DefaultMaxRefunds)
	}
}

func TestAcceptance_CrashAfterGrantThenCorrectionGrantsOnNewHead(t *testing.T) { // PIP-15, INT-9
	t.Parallel()
	r := newRig(t)
	r.startedRun()
	v := r.failAndRepair()
	rev2 := r.proposeCorrection(holdout.Revision(v.Pinned), v.Current.RunID, intentV1)
	r.review(rev2, intentV1)
	if _, err := r.fn(); err != nil { // grants and dispatches on rev2, then the transaction is lost
		t.Fatal(err)
	}
	jobs := r.disp.all()
	crashed := jobs[len(jobs)-1].RunID
	// The crashed run fails on rev2, and a second correction replaces rev2.
	r.driver.script(failing("toggle"))
	if err := r.runLatest(); err != nil {
		t.Fatal(err)
	}
	rev3 := r.proposeCorrection(rev2, crashed, intentV1)
	r.review(rev3, intentV1)
	grants := r.hc.grants.Load()
	r.mustReread()
	v = r.wantState("running")
	if v.Current.RunID == crashed {
		t.Error("the run on the replaced revision was adopted")
	}
	if v.Current.SuiteNumber != 3 || v.Current.Record.SuiteRevision != string(rev3) {
		t.Errorf("run = suite number %d revision %s, want 3 and the newest head", v.Current.SuiteNumber, v.Current.Record.SuiteRevision)
	}
	if n := r.hc.grants.Load(); n != grants+1 {
		t.Errorf("%d grants, want a new one on the newest head", n-grants)
	}
}

// TestAcceptance_CrashAfterGrantThenRejectedProposalAdoptsSameRun: a rejected proposal returns the head to its parent
// and must not renumber it, so the retry adopts the orphaned run and reads the failure it recorded instead of granting
// a second run on the same revision.
func TestAcceptance_CrashAfterGrantThenRejectedProposalAdoptsSameRun(t *testing.T) { // PIP-15, INT-9, SEC-11
	t.Parallel()
	r := newRig(t)
	r.mergeAll()
	if _, err := r.fn(); err != nil { // grants and dispatches on the first revision, then the transaction is lost
		t.Fatal(err)
	}
	jobs := r.disp.all()
	crashed := jobs[len(jobs)-1]
	g0 := r.hc.grants.Load()
	// QE proposes a successor of the head while the orphaned runner still runs.
	b := r.bundle(r.rev, intentV1, nil)
	b.Files[0].Bytes = append(b.Files[0].Bytes, " successor"...)
	rev2, err := r.ho.Propose(t.Context(), "qe", b)
	if err != nil {
		t.Fatalf("propose: %v", err)
	}
	r.driver.script(failing("toggle"))
	if err := r.runner.Run(t.Context(), crashed); err != nil {
		t.Fatalf("orphaned runner: %v", err)
	}
	req := holdout.ReviewRequest{
		Suite: r.suite, Revision: rev2, IntentRevision: intentV1, Verdict: holdout.VerdictReject,
		Mismatched: []string{"toggle"}, Reason: "no",
	}
	if _, err := r.ho.Review(t.Context(), "reviewer", req); err != nil {
		t.Fatalf("reject: %v", err)
	}
	r.mustReread()
	v := r.row()
	if v.Current.RunID != crashed.RunID {
		t.Errorf("run = %s, want the crashed run %s adopted", v.Current.RunID, crashed.RunID)
	}
	if v.Current.SuiteNumber != 1 {
		t.Errorf("suite number = %d, want 1 (unchanged by the rejection)", v.Current.SuiteNumber)
	}
	if n := r.hc.grants.Load(); n != g0 {
		t.Errorf("%d new grants, want none", n-g0)
	}
	if v.State != "repairing" {
		t.Errorf("state = %q (wait %q), want repairing: the recorded failure was read", v.State, v.WaitReason)
	}
	if q := r.qualReason(); q.Passed {
		t.Error("the feature qualified although the crashed run failed")
	}
	// The rerun on the frozen revision pins the same number as the failed run.
	r.repairMerge(103, sha4)
	r.cands.set(candidateOf(sha4), nil)
	r.mustReread()
	v = r.wantState("running")
	if v.Current.RunID == crashed.RunID || v.Current.SuiteNumber != 1 {
		t.Errorf("rerun = %s number %d, want a new run on number 1", v.Current.RunID, v.Current.SuiteNumber)
	}
	cs := r.comments()
	if len(cs) == 0 {
		t.Fatal("no receipt")
	}
	mustContain(t, "the running receipt of the rerun", cs[len(cs)-1].Body, "- suite revision: `1`\n")
}

// A store whose answers disagree with each other stops the start before any grant, dispatch or receipt.
func TestAcceptance_StartRefusesAnInconsistentHoldoutStore(t *testing.T) { // PIP-15, INT-9, SEC-11
	t.Parallel()
	t.Run("adopted record for another revision", func(t *testing.T) {
		t.Parallel()
		r := newRig(t)
		r.mergeAll()
		if _, err := r.fn(); err != nil { // grant and dispatch, then the transaction is lost
			t.Fatal(err)
		}
		g0, c0 := r.hc.grants.Load(), len(r.comments())
		r.hc.tamper = func(res *holdout.RunResult) {
			res.Record.SuiteRevision = holdout.Revision("sha256:" + strings.Repeat("e", 64))
		}
		_, err := r.fn()
		if !errors.Is(err, acceptance.ErrCorrupt) {
			t.Fatalf("pass error = %v, want ErrCorrupt", err)
		}
		if n := r.hc.grants.Load(); n != g0 {
			t.Errorf("%d new grants, want none", n-g0)
		}
		if n := len(r.comments()); n != c0 {
			t.Errorf("%d new receipts, want none", n-c0)
		}
	})
	t.Run("status without a head number", func(t *testing.T) {
		t.Parallel()
		r := newRig(t)
		r.mergeAll()
		r.hc.forceStatus(func(st *holdout.SuiteStatus) { st.HeadNumber = 0 }, nil)
		g0, c0 := r.hc.grants.Load(), len(r.comments())
		if _, err := r.fn(); err == nil {
			t.Fatal("the pass accepted a status without a head number")
		}
		if n := r.hc.grants.Load(); n != g0 {
			t.Errorf("%d new grants, want none", n-g0)
		}
		if n := len(r.comments()); n != c0 {
			t.Errorf("%d new receipts, want none", n-c0)
		}
	})
}
