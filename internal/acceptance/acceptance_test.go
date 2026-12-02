// Copyright 2026 The Lightsout Authors
// SPDX-License-Identifier: Apache-2.0

package acceptance_test

import (
	"context"
	"errors"
	"fmt"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/google/go-cmp/cmp"

	"github.com/elliott-davis/lightsout/internal/acceptance"
	"github.com/elliott-davis/lightsout/internal/forge"
	"github.com/elliott-davis/lightsout/internal/holdout"
	"github.com/elliott-davis/lightsout/internal/intake"
	"github.com/elliott-davis/lightsout/internal/loop"
	"github.com/elliott-davis/lightsout/internal/store"
)

func (r *rig) wantNoRun(why string) {
	r.t.Helper()
	if n := r.hc.grants.Load(); n != 0 {
		r.t.Errorf("%s: %d grants issued", why, n)
	}
	if n := len(r.disp.all()); n != 0 {
		r.t.Errorf("%s: %d jobs dispatched", why, n)
	}
	if n := len(r.cands.calls()); n != 0 {
		r.t.Errorf("%s: the candidate was asked for %d times", why, n)
	}
}

func TestAcceptance_IncompletePlanNeverRuns(t *testing.T) { // PIP-3, INT-16
	t.Parallel()
	r := newRig(t)
	r.plans.edit(func(v *intake.PlanView) { v.Plan.Complete = false })
	r.mergeAll()
	r.mustReread()
	r.wantNoRun("an incomplete plan")
	if v := r.wantState("waiting"); v.WaitReason != "plan-not-ready" {
		t.Errorf("wait reason = %q", v.WaitReason)
	}
	if got := r.labels(); !slices.Equal(got, []string{"lightsout:acceptance-waiting"}) {
		t.Errorf("labels = %v", got)
	}
	if !slices.Equal(r.openSet(), []int{r.issue.Number}) {
		t.Errorf("open set = %v, want the feature kept for the poll", r.openSet())
	}
}

func TestAcceptance_UnmergedPRNeverRuns(t *testing.T) { // PIP-3
	t.Parallel()
	r := newRig(t)
	r.mergePR(101, "a", sha1, true) // b is not merged
	r.mustReread()
	r.wantNoRun("an unmerged pull request")
	r.wantState("waiting")
	// Merging the last one is what starts it.
	r.mergePR(102, "b", sha2, true)
	r.mustReread()
	r.wantState("running")
}

func TestAcceptance_NotHandedOffNeverRuns(t *testing.T) { // PIP-3, INT-5
	t.Parallel()
	for name, committed := range map[string]*intake.CommittedSpec{
		"never committed": nil,
		"an older commit": {PlanRevision: "plan-r0", SHA: sha1, Ref: "refs/x"},
	} {
		t.Run(name, func(t *testing.T) {
			t.Parallel()
			r := newRig(t)
			r.plans.edit(func(v *intake.PlanView) { v.Committed = committed })
			r.mergeAll()
			r.mustReread()
			r.wantNoRun(name)
			r.wantState("waiting")
		})
	}
}

func TestAcceptance_MergedWithoutVerifyPassBlocks(t *testing.T) { // PIP-3
	t.Parallel()
	r := newRig(t)
	r.mergePR(101, "a", sha1, true)
	r.mergePR(102, "b", sha2, false) // merged, and the factory had published no pass
	r.mustReread()
	r.wantNoRun("a merge without a pass")
	v := r.wantState("blocked")
	if v.WaitReason != "merged-without-pass" {
		t.Errorf("wait reason = %q", v.WaitReason)
	}
	pages := r.pager.all()
	if len(pages) != 1 || pages[0].Reason != acceptance.ReasonMergedWithoutPass || !strings.HasSuffix(pages[0].Key, ":102") {
		t.Fatalf("pages = %+v, want one merged-without-pass page for pull request 102", pages)
	}
	var found bool
	for _, c := range r.comments() {
		found = found || strings.Contains(c.Body, "#102") && strings.Contains(c.Body, "without a published Verify pass")
	}
	if !found {
		t.Error("no receipt names the pull request")
	}
	r.mustReread()
	r.mustReread()
	if got := len(r.pager.all()); got != 1 {
		t.Errorf("a re-read paged again: %d pages", got)
	}
	if got := r.fg.comments.Load(); got != 1 {
		t.Errorf("%d receipts, want 1", got)
	}
	// The block is terminal in v1: a new plan revision does not let it go.
	r.plans.edit(func(v *intake.PlanView) {
		v.Revision = "plan-r2"
		v.Committed.PlanRevision = "plan-r2"
	})
	r.mustReread()
	if v = r.wantState("blocked"); v.WaitReason != "merged-without-pass" {
		t.Errorf("after the new revision: wait %q, want the block kept", v.WaitReason)
	}
	r.wantNoRun("a new plan revision whose pull request still merged without a pass")
	if got := len(r.pager.all()); got != 1 {
		t.Errorf("a new plan revision paged again: %d pages", got)
	}
}

func TestAcceptance_RunRecordPinsCandidate(t *testing.T) { // PIP-3
	t.Parallel()
	r := newRig(t)
	v := r.startedRun()
	cs := r.cands.calls()
	if len(cs) != 1 || !slices.Equal(cs[0].Contains, []string{sha1, sha2}) || cs[0].SwitchKey != "dark-mode" || cs[0].Repo != r.repo {
		t.Fatalf("candidate requests = %+v, want one for both plan merge commits", cs)
	}
	rec := v.Current.Record
	if rec.CandidateSHA != sha3 || rec.ArtifactDigest != candidateOf(sha3).ArtifactDigest || rec.SwitchConfigDigest != candidateOf(sha3).SwitchConfigDigest ||
		rec.SuiteRevision != string(r.rev) || rec.IntentRevision != intentV1 {
		t.Fatalf("row record = %+v", rec)
	}
	// The holdout store holds the same pins.
	res, err := r.ho.RunResult(t.Context(), "scheduler", v.Current.RunID)
	if err != nil {
		t.Fatal(err)
	}
	if res.Record.CandidateSHA != sha3 || res.Record.ArtifactDigest != rec.ArtifactDigest || res.Record.SwitchConfigDigest != rec.SwitchConfigDigest ||
		res.Record.SuiteRevision != r.rev || res.Record.IntentRevision != intentV1 {
		t.Fatalf("holdout record = %+v", res.Record)
	}
	// The audit record carries them too.
	started := r.acceptanceAudit("running")
	if len(started) != 1 {
		t.Fatalf("%d records for the start", len(started))
	}
	a := started[0].Attrs
	if a["candidate"] != sha3 || a["artifact"] != rec.ArtifactDigest || a["switch_config"] != rec.SwitchConfigDigest ||
		a["suite_revision"] != string(r.rev) || a["intent_revision"] != intentV1 || a["basis"] != "initial" || a["run_id"] != v.Current.RunID {
		t.Errorf("audit attrs = %v", a)
	}
	if started[0].Subject.ID != r.issue.NodeID || started[0].TemplateVersion != "test-build" {
		t.Errorf("audit record = %+v", started[0])
	}
	// The job carries the same pins, and per-scenario results land in the row.
	jobs := r.disp.all()
	if len(jobs) != 1 || jobs[0].CandidateSHA != sha3 || jobs[0].Attempt != 1 || jobs[0].Assignment != "acceptance-run:"+v.Current.RunID+":1" || jobs[0].SwitchKey != "dark-mode" {
		t.Fatalf("jobs = %+v", jobs)
	}
	r.finishRun(failing("toggle"))
	v = r.wantState("repairing")
	got := map[string]string{}
	for _, x := range v.Current.Results {
		if x.Passed {
			got[x.ScenarioID] = "pass"
		} else {
			got[x.ScenarioID] = x.Symptom
		}
	}
	if d := cmp.Diff(map[string]string{"persist": "pass", "toggle": "behavior-mismatch"}, got); d != "" {
		t.Errorf("per-scenario results (-want +got):\n%s", d)
	}
}

func TestAcceptance_OnlyFinalPassQualifies(t *testing.T) { // PIP-3
	t.Parallel()
	r := newRig(t)
	r.startedRun()
	// A first attempt opens, a second attempt fences it, the second passes: the first may still fail until its deadline.
	rd := r.openFirstAttempt()
	_ = rd
	g2 := r.issueSecondAttempt()
	r.driver.script(allPass())
	if err := r.runner.Run(t.Context(), g2); err != nil {
		t.Fatal(err)
	}
	r.mustReread()
	if v := r.wantState("retrying"); v.Current.Verdict != "running" {
		t.Fatalf("verdict %q: a pass with a live fenced attempt is not final", v.Current.Verdict)
	}
	if q, err := r.svc.Qualification(t.Context(), r.repo, r.issue.Number); err != nil || q.Passed {
		t.Fatalf("qualification = %+v, %v; want none while a fenced attempt can still fail", q, err)
	}
	// Past the deadline the scheduler settles the run, and only then does the feature qualify.
	r.clock.Advance(31 * time.Minute)
	r.mustReread()
	if r.hc.settles.Load() == 0 {
		t.Error("SettleRun was not called")
	}
	r.wantState("passed")
	q, err := r.svc.Qualification(t.Context(), r.repo, r.issue.Number)
	if err != nil || !q.Passed || q.Reason != acceptance.QualQualified || q.CandidateSHA != sha3 || q.PlanRevision != planR1 || q.IntentRevision != intentV1 {
		t.Fatalf("qualification = %+v, %v", q, err)
	}
}

// openFirstAttempt opens attempt 1 as its runner would, without recording.
func (r *rig) openFirstAttempt() *holdout.Reader {
	r.t.Helper()
	jobs := r.disp.all()
	rd, err := r.ho.Open(r.t.Context(), holdout.Credential("runner:"+jobs[0].Assignment), jobs[0].RunID, 1)
	if err != nil {
		r.t.Fatal(err)
	}
	return rd
}

// issueSecondAttempt replaces the current attempt (which fences attempt 1) and returns the job for it.
func (r *rig) issueSecondAttempt() acceptance.Job {
	r.t.Helper()
	job := r.disp.all()[0]
	res, err := r.ho.RunResult(r.t.Context(), "scheduler", job.RunID)
	if err != nil {
		r.t.Fatal(err)
	}
	rr := res.Record
	rr.Assignment = "acceptance-run:" + job.RunID + ":2"
	g, err := r.ho.IssueGrant(r.t.Context(), "scheduler", rr)
	if err != nil {
		r.t.Fatal(err)
	}
	job.Attempt, job.Assignment = g.Attempt, rr.Assignment
	return job
}

func TestAcceptance_QualificationVoidOnPlanChange(t *testing.T) { // PIP-3
	t.Parallel()
	setup := func(t *testing.T) *rig {
		t.Helper()
		r := newRig(t)
		r.startedRun()
		r.finishRun(allPass())
		r.wantState("passed")
		if q, err := r.svc.Qualification(t.Context(), r.repo, r.issue.Number); err != nil || !q.Passed {
			t.Fatalf("setup: %+v %v", q, err)
		}
		return r
	}
	t.Run("a plan revision change", func(t *testing.T) {
		t.Parallel()
		r := setup(t)
		r.plans.edit(func(v *intake.PlanView) { v.Revision = "plan-r2" })
		q, err := r.svc.Qualification(t.Context(), r.repo, r.issue.Number)
		if err != nil || q.Passed || q.Reason != acceptance.QualPlanChanged {
			t.Fatalf("qualification = %+v, %v", q, err)
		}
	})
	t.Run("an intent revision change", func(t *testing.T) {
		t.Parallel()
		r := setup(t)
		r.plans.edit(func(v *intake.PlanView) { v.Intent.Revision = "intent-2" })
		q, err := r.svc.Qualification(t.Context(), r.repo, r.issue.Number)
		if err != nil || q.Passed || q.Reason != acceptance.QualIntentChanged {
			t.Fatalf("qualification = %+v, %v", q, err)
		}
	})
	t.Run("a pull request no longer merged", func(t *testing.T) {
		t.Parallel()
		r := setup(t)
		r.merges.mu.Lock()
		delete(r.merges.by, 102)
		r.merges.mu.Unlock()
		q, err := r.svc.Qualification(t.Context(), r.repo, r.issue.Number)
		if err != nil || q.Passed || q.Reason != acceptance.QualNotReady {
			t.Fatalf("qualification = %+v, %v", q, err)
		}
	})
	t.Run("a plan revision change starts a new run", func(t *testing.T) {
		t.Parallel()
		r := setup(t)
		r.plans.edit(func(v *intake.PlanView) {
			v.Revision = "plan-r2"
			v.Committed.PlanRevision = "plan-r2"
		})
		r.mustReread()
		v := r.wantState("running")
		if v.Current.Basis != "plan-change" || v.Seq != 2 {
			t.Errorf("basis %q seq %d", v.Current.Basis, v.Seq)
		}
	})
}

func TestAcceptance_FixAndTaskNeverRun(t *testing.T) { // PIP-3
	t.Parallel()
	for _, kind := range []string{intake.TypeFix, intake.TypeTask} {
		t.Run(kind, func(t *testing.T) {
			t.Parallel()
			r := newRig(t)
			r.plans.edit(func(v *intake.PlanView) { v.Kind = kind })
			r.mergeAll()
			r.mustReread()
			r.wantNoRun(kind)
			if v := r.row(); v.State != "" {
				t.Errorf("a row was written for a %s: %+v", kind, v)
			}
			if got := r.openSet(); len(got) != 0 {
				t.Errorf("open set = %v", got)
			}
			q, err := r.svc.Qualification(t.Context(), r.repo, r.issue.Number)
			if err != nil || q.Passed || q.Reason != acceptance.QualNotFeature {
				t.Fatalf("qualification = %+v, %v", q, err)
			}
		})
	}
}

func TestAcceptance_SuiteNotEligibleWaits(t *testing.T) { // PIP-3, INT-9
	t.Parallel()
	r := newRig(t)
	r.mergeAll()
	// The approved intent moved on and the scenario reviewer has not approved a suite for it.
	r.intents.set(holdout.IntentState{Approved: "intent-2", ScenarioIDs: []string{"persist", "toggle"}})
	r.plans.edit(func(v *intake.PlanView) { v.Intent.Revision = "intent-2" })
	r.mustReread()
	r.wantNoRun("a suite that is not eligible")
	if v := r.wantState("waiting"); v.WaitReason != "suite-not-eligible" {
		t.Errorf("wait reason = %q", v.WaitReason)
	}
	var found bool
	for _, c := range r.comments() {
		found = found || strings.Contains(c.Body, "not ready for a run")
	}
	if !found {
		t.Error("no receipt says why it waits")
	}
	// Re-reading changes nothing and posts nothing more.
	before := r.fg.comments.Load()
	r.mustReread()
	if r.fg.comments.Load() != before {
		t.Error("a second re-read posted again")
	}
}

// A failing intent source on the Start path is a retryable error, not a wait: no grant, no wait row, no receipt.
func TestAcceptance_SuiteStatusIntentUnavailableIsNotAWait(t *testing.T) { // INT-9, SEC-11
	t.Parallel()
	r := newRig(t)
	r.mergeAll()
	r.hc.forceStatus(nil, fmt.Errorf("holdout status: %w", holdout.ErrIntentUnavailable))
	rowBefore, hadRow := r.rowRaw("f:" + r.issue.NodeID)
	if err := r.reread(); !errors.Is(err, holdout.ErrIntentUnavailable) {
		t.Fatalf("reread: %v, want ErrIntentUnavailable", err)
	}
	r.wantNoRun("a failing intent source")
	rowAfter, hasRow := r.rowRaw("f:" + r.issue.NodeID)
	if hadRow != hasRow {
		t.Errorf("row present = %v after the outage, want %v", hasRow, hadRow)
	}
	if diff := cmp.Diff(rowBefore, rowAfter); diff != "" {
		t.Errorf("the outage changed the row (-before +after):\n%s", diff)
	}
	if n := r.receipts("wait-suite-not-eligible"); n != 0 {
		t.Errorf("%d suite-not-eligible receipts, want 0", n)
	}
	for _, c := range r.comments() {
		if strings.Contains(c.Body, "not ready for a run") {
			t.Errorf("a not-ready receipt was posted:\n%s", c.Body)
		}
	}
	r.hc.forceStatus(nil, nil)
	r.mustReread()
	r.wantState("running")
}

func TestAcceptance_RereadIsIdempotent(t *testing.T) { // PIP-3
	t.Parallel()
	r := newRig(t)
	r.mergeAll()
	fn1, err := r.fn()
	if err != nil {
		t.Fatal(err)
	}
	fn2, err := r.fn() // before the first function applied
	if err != nil {
		t.Fatal(err)
	}
	if err = r.apply(fn1); err != nil {
		t.Fatal(err)
	}
	if err = r.apply(fn2); !errors.Is(err, store.ErrConflict) {
		t.Fatalf("the second function: %v, want a conflict the loop retries", err)
	}
	if n := r.hc.grants.Load(); n != 1 {
		t.Errorf("%d grants, want 1", n)
	}
	if n := len(r.disp.unique()); n != 1 {
		t.Errorf("%d distinct dispatches, want 1", n)
	}
	if n := len(r.cands.calls()); n != 1 {
		t.Errorf("%d candidate requests, want 1", n)
	}
	// And the retried re-read finds its own run and does nothing more.
	r.mustReread()
	if n := r.hc.grants.Load(); n != 1 {
		t.Errorf("%d grants after the retry, want 1", n)
	}
}

func TestAcceptance_CrashAfterGrantAdoptsRun(t *testing.T) { // PIP-3
	t.Parallel()
	r := newRig(t)
	r.mergeAll()
	fn, err := r.fn() // grants and dispatches, then the transaction fails
	if err != nil {
		t.Fatal(err)
	}
	_ = fn
	if v := r.row(); v.State != "" {
		t.Fatalf("a row exists before anything was committed: %+v", v)
	}
	// The runner completes the attempt; the candidate source would now answer another SHA.
	r.driver.script(allPass())
	if err = r.runLatest(); err != nil {
		t.Fatal(err)
	}
	r.cands.set(candidateOf(sha4), nil)
	r.mustReread()
	v := r.wantState("passed")
	if n := r.hc.grants.Load(); n != 1 {
		t.Errorf("%d grants, want the one the crash left", n)
	}
	if n := len(r.cands.calls()); n != 1 {
		t.Errorf("the candidate was asked for %d times, want 1", n)
	}
	if v.Current.Record.CandidateSHA != sha3 {
		t.Errorf("the adopted run's candidate = %s, want the one granted", v.Current.Record.CandidateSHA)
	}
}

func TestAcceptance_HaltBeforeExternalWrites(t *testing.T) { // SEC-6
	t.Parallel()
	assertDeferred := func(t *testing.T, err error) {
		t.Helper()
		var re *loop.RetryError
		if !errors.As(err, &re) || !re.Deferred || !errors.Is(err, loop.ErrHalted) {
			t.Fatalf("error = %v, want a deferral wrapping ErrHalted", err)
		}
	}
	t.Run("flipping inside the candidate call", func(t *testing.T) {
		t.Parallel()
		r := newRig(t)
		r.cands.onCall = func() { r.halt.halted.Store(true) }
		r.mergeAll()
		_, err := r.fn()
		assertDeferred(t, err)
		if r.hc.grants.Load() != 0 || len(r.disp.all()) != 0 || len(r.repairs.all()) != 0 || len(r.pager.all()) != 0 || r.fg.comments.Load() != 0 || r.fg.adds.Load() != 0 {
			t.Errorf("a write was made while halted: grants %d jobs %d comments %d labels %d", r.hc.grants.Load(), len(r.disp.all()), r.fg.comments.Load(), r.fg.adds.Load())
		}
		if v := r.row(); v.State != "" {
			t.Errorf("the row changed: %+v", v)
		}
	})
	t.Run("flipping before the repair request", func(t *testing.T) {
		t.Parallel()
		r := newRig(t)
		r.startedRun()
		r.driver.script(failing("toggle"))
		if err := r.runLatest(); err != nil {
			t.Fatal(err)
		}
		r.halt.halted.Store(true)
		_, err := r.fn()
		assertDeferred(t, err)
		if len(r.repairs.all()) != 0 || len(r.pager.all()) != 0 {
			t.Error("a repair or a page was requested while halted")
		}
		if v := r.row(); v.State != "running" || v.Repairs != 0 {
			t.Errorf("the row changed: %+v", v)
		}
		r.halt.halted.Store(false)
		r.mustReread()
		if len(r.repairs.all()) != 1 {
			t.Errorf("after the resume: %d repairs", len(r.repairs.all()))
		}
	})
	t.Run("an unreadable halt state is a halt", func(t *testing.T) {
		t.Parallel()
		r := newRig(t)
		r.mergeAll()
		r.cands.onCall = func() { r.halt.unreadable.Store(true) }
		_, err := r.fn()
		assertDeferred(t, err)
		if r.hc.grants.Load() != 0 || len(r.disp.all()) != 0 {
			t.Error("a write was made while the halt state was unreadable")
		}
	})
}

func TestAcceptance_ClosedIssueStops(t *testing.T) { // PIP-15
	t.Parallel()
	r := newRig(t)
	r.startedRun()
	if err := r.fg.SetIssueState(t.Context(), r.repo, r.issue.Number, forge.IssueClosed); err != nil {
		t.Fatal(err)
	}
	r.driver.script(failing("toggle"))
	if err := r.runLatest(); err != nil {
		t.Fatal(err)
	}
	r.issuesEvent()
	v := r.row()
	if v.WaitReason != "issue-closed" || v.State != "running" || v.Repairs != 0 {
		t.Fatalf("row = %+v", v)
	}
	if len(r.repairs.all()) != 0 || len(r.pager.all()) != 0 {
		t.Error("a repair or a page for a closed issue")
	}
	if got := r.openSet(); len(got) != 0 {
		t.Errorf("open set = %v", got)
	}
	// Reopened, it carries on from where it was.
	if err := r.fg.SetIssueState(t.Context(), r.repo, r.issue.Number, forge.IssueOpen); err != nil {
		t.Fatal(err)
	}
	r.issuesEvent()
	if v = r.wantState("repairing"); v.WaitReason == "issue-closed" {
		t.Errorf("wait reason = %q", v.WaitReason)
	}
}

func TestAcceptance_PollRespectsNextCheck(t *testing.T) { // PIP-3
	t.Parallel()
	r := newRig(t)
	r.startedRun()
	after, ok := r.openAfter(r.issue.Number)
	if !ok || !after.After(r.now()) {
		t.Fatalf("open entry after %v (ok %v), now %v", after, ok, r.now())
	}
	task := r.svc.Task()
	if task.Name != "acceptance-poll" || task.Every != time.Minute {
		t.Fatalf("task = %+v", task.Name)
	}
	if err := task.Run(t.Context()); err != nil {
		t.Fatal(err)
	}
	// MergeObserved wanted a re-read; ignore that and look only at the poll's own effect.
	wanted := r.wanted()
	if err := task.Run(t.Context()); err != nil {
		t.Fatal(err)
	}
	if r.wanted() != wanted {
		t.Error("the task woke an entry before its time")
	}
	r.clock.Advance(2 * time.Hour)
	if err := task.Run(t.Context()); err != nil {
		t.Fatal(err)
	}
	if r.wanted() != wanted+1 {
		t.Errorf("wanted = %d, want the entry woken once its time came (was %d)", r.wanted(), wanted)
	}
}

// wanted is how many times the feature's acceptance subject was asked for a re-read.
func (r *rig) wanted() int64 {
	r.t.Helper()
	var n int64
	err := r.st.Tx(r.t.Context(), func(ctx context.Context, tx store.Txn) error {
		s, gerr := tx.GetSubject(ctx, loop.AcceptanceSubject(forgeName, r.repo, r.issue.Number))
		if errors.Is(gerr, store.ErrNotFound) {
			return nil
		}
		n = s.Wanted
		return gerr
	})
	if err != nil {
		r.t.Fatal(err)
	}
	return n
}

func TestAcceptance_DeadRunnerRetriedThenBlocked(t *testing.T) { // PIP-15, P6
	t.Parallel()
	r := newRig(t)
	r.startedRun()
	for attempt := 1; attempt <= 2; attempt++ {
		// The runner never opens its attempt: the grant lapses.
		r.clock.Advance(61 * time.Minute)
		r.mustReread()
		v := r.wantState("retrying")
		if v.Current.Attempt != attempt+1 {
			t.Fatalf("attempt = %d, want %d", v.Current.Attempt, attempt+1)
		}
		if got := len(r.disp.unique()); got != attempt+1 {
			t.Fatalf("%d distinct jobs, want %d", got, attempt+1)
		}
	}
	// The last attempt opens and dies.
	jobs := r.disp.all()
	if _, err := r.ho.Open(t.Context(), holdout.Credential("runner:"+jobs[2].Assignment), jobs[2].RunID, 3); err != nil {
		t.Fatal(err)
	}
	r.clock.Advance(31 * time.Minute)
	r.mustReread()
	v := r.wantState("blocked")
	if v.WaitReason != "runner-unavailable" {
		t.Errorf("wait reason = %q", v.WaitReason)
	}
	pages := r.pager.all()
	if len(pages) != 1 || pages[0].Reason != acceptance.ReasonRunnerUnavailable {
		t.Fatalf("pages = %+v", pages)
	}
	r.mustReread()
	r.mustReread()
	if len(r.pager.all()) != 1 || len(r.disp.unique()) != 3 {
		t.Errorf("a re-read of a blocked feature acted again: %d pages, %d jobs", len(r.pager.all()), len(r.disp.unique()))
	}
}

func TestAcceptance_CandidateUnavailableWaits(t *testing.T) { // PIP-3
	t.Parallel()
	r := newRig(t)
	r.mergeAll()
	r.cands.set(acceptance.Candidate{}, fmt.Errorf("no verified artifact yet: %w", acceptance.ErrCandidateUnavailable))
	r.mustReread()
	if r.hc.grants.Load() != 0 || len(r.disp.all()) != 0 {
		t.Fatal("a run started without a candidate")
	}
	if v := r.wantState("waiting"); v.WaitReason != "candidate-unavailable" {
		t.Errorf("wait reason = %q", v.WaitReason)
	}
	// When one appears the next re-read starts the run.
	r.cands.set(candidateOf(sha3), nil)
	r.clock.Advance(time.Minute)
	r.mustReread()
	if v := r.wantState("running"); v.Current.Record.CandidateSHA != sha3 {
		t.Errorf("candidate = %s", v.Current.Record.CandidateSHA)
	}
	// A malformed candidate is refused, not run.
	r2 := newRig(t)
	r2.mergeAll()
	r2.cands.set(acceptance.Candidate{SHA: "HEAD", ArtifactDigest: "x", SwitchConfigDigest: "y"}, nil)
	if _, err := r2.fn(); !errors.Is(err, acceptance.ErrBadCandidate) {
		t.Fatalf("a malformed candidate: %v", err)
	}
	if r2.hc.grants.Load() != 0 {
		t.Error("a grant was issued for a malformed candidate")
	}
}

func TestAcceptance_StartWritesNoFalseDenial(t *testing.T) { // SEC-11, PIP-3
	t.Parallel()
	r := newRig(t)
	r.startedRun()
	r.mergeAll()
	r.mustReread()
	for _, e := range r.denials() {
		if e.Outcome == "denied" && e.Target == "holdout.run-result" {
			t.Errorf("a run start wrote a denial: %+v", e)
		}
	}
}
