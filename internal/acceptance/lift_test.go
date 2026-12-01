// Copyright 2026 The Lightsout Authors
// SPDX-License-Identifier: Apache-2.0

package acceptance_test

import (
	"bytes"
	"encoding/json"
	"errors"
	"slices"
	"strconv"
	"strings"
	"testing"
	"time"

	"github.com/elliott-davis/lightsout/internal/acceptance"
	"github.com/elliott-davis/lightsout/internal/holdout"
	"github.com/elliott-davis/lightsout/internal/intake"
	"github.com/elliott-davis/lightsout/internal/loop"
)

// healthy records that a runner ran a job to an outcome just after the block (and so after any block of this rig).
func (r *rig) healthy() { r.health.set(r.now().Add(time.Second)) }

// rowBytes is the stored feature row and its version.
func (r *rig) rowBytes() []byte {
	r.t.Helper()
	raw, ok := r.rowRaw("f:" + r.issue.NodeID)
	if !ok {
		r.t.Fatal("no feature row")
	}
	return append([]byte(raw.Payload), byte(raw.Version))
}

// lifted is the body of the lifted receipt, or "".
func (r *rig) lifted() string {
	cs := r.comments()
	for i := range cs {
		if strings.Contains(cs[i].Body, ":lifted -->") {
			return cs[i].Body
		}
	}
	return ""
}

// wantBlockHeld asserts the runner-unavailable block holds, on the poll at RunnerRecheck, with nothing started.
func (r *rig) wantBlockHeld(jobs int) rowView {
	r.t.Helper()
	v := r.wantState("blocked")
	if v.WaitReason != "runner-unavailable" || v.RunnerBlock == nil || v.Lifted != nil {
		r.t.Fatalf("row = %+v, want the runner-unavailable block with its snapshot and no lift", v)
	}
	if n := len(r.disp.all()); n != jobs {
		r.t.Errorf("%d jobs, want %d", n, jobs)
	}
	if n := r.receipts("lifted"); n != 0 {
		r.t.Errorf("%d lifted receipts, want none", n)
	}
	return v
}

func TestRunnerBlock_BlockSnapshotAndReceipt(t *testing.T) { // PIP-15, P6
	t.Parallel()
	r := runnerGoneRig(t, true)
	v := r.wantBlockHeld(len(r.disp.all()))
	if v.RunnerBlock.Repairs != 1 || v.RunnerBlock.Attempt != 3 || v.RunnerBlock.RunID != v.Current.RunID {
		t.Errorf("snapshot = %+v, want run %s attempt 3 repairs 1", v.RunnerBlock, v.Current.RunID)
	}
	r.wantRunnerGoneOnPoll(t)
	var body string
	for _, c := range r.comments() {
		if strings.Contains(c.Body, ":blocked -->") && strings.Contains(c.Body, "No runner reported") {
			body = c.Body
		}
	}
	rev := acceptance.BlockRevision(r.issue.NodeID, r.repo, r.issue.Number, v.RunnerBlock.RunID, v.RunnerBlock.Attempt)
	for _, want := range []string{
		"Acceptance starts a new run by itself once another acceptance run in this installation records a result (2 automatic retries left); if none does, an installation admin must clear the block.",
		"An installation admin can clear the block with:\n\n```\n/lightsout clear-runner-block " + rev + "\n```\n",
	} {
		if !strings.Contains(body, want) {
			t.Errorf("blocked receipt lacks %q:\n%s", want, body)
		}
	}
}

func TestRunnerBlock_HealthyLiftAfterResetStartsFreshBudget(t *testing.T) { // PIP-15, P6, INT-9, SEC-10
	t.Parallel()
	r := runnerGoneRig(t, true)
	before := r.runnerGoneSnap()
	r.newIntent(r.runnerGoneCorrection(true))
	r.mustReread()
	r.wantRunnerGoneReset(before) // the budget reset, and the block still holds: re-approving does not lift it
	reset := r.runnerGoneSnap()
	r.healthy()
	r.mustReread()
	// The lift commits alone: nothing is posted, started or granted yet.
	v := r.wantState("waiting")
	if v.WaitReason != "" || v.RunnerBlock != nil || v.RunnerLifts != 1 || v.IntentRev != "intent-2" || v.Repairs != 0 {
		t.Errorf("after the lift: %+v, want a waiting row with no block, one lift, intent-2 and a fresh budget", v)
	}
	if v.Lifted == nil || v.Lifted.Kind != "runner-healthy" || v.Lifted.Attempted != 1 || v.Lifted.Limit != 0 {
		t.Errorf("lift note = %+v", v.Lifted)
	}
	if n := len(r.disp.all()); n != reset.jobs {
		t.Errorf("%d jobs, want %d: the lift starts nothing", n, reset.jobs)
	}
	if n := r.receipts("lifted"); n != 0 {
		t.Errorf("%d lifted receipts before the next pass", n)
	}
	if n := r.auditBasis("runner-lifted"); n != 1 {
		t.Errorf("%d runner-lifted records, want 1", n)
	}
	if slices.Contains(r.labels(), "lightsout:acceptance-blocked") {
		t.Errorf("labels = %v, want the blocked label gone", r.labels())
	}
	r.mustReread() // the note settles
	if v := r.row(); v.Lifted == nil || v.Lifted.Repairs != 0 || v.Lifted.Limit != r.cfg.Repairs {
		t.Errorf("settled note = %+v, want repairs 0 and limit %d", v.Lifted, r.cfg.Repairs)
	}
	if n := r.receipts("lifted"); n != 0 {
		t.Errorf("%d lifted receipts after the settle pass, want none", n)
	}
	r.mustReread()
	run := r.wantState("running")
	if run.Lifted != nil || run.Current == nil || run.Current.Basis != "initial" || run.Current.Record.IntentRevision != "intent-2" || run.Seq != before.row.Seq+1 || run.Repairs != 0 {
		t.Errorf("after the next pass: %+v, want a new initial run on intent-2, seq %d and no repairs", run, before.row.Seq+1)
	}
	if n := len(r.disp.all()); n != reset.jobs+1 {
		t.Errorf("%d jobs, want one new job beyond %d", n, reset.jobs)
	}
	body := r.lifted()
	for _, want := range []string{"a runner recorded a result again", "1 repair was charged before the block", "the repair budget is 0 of " + itoa(r.cfg.Repairs) + " used"} {
		if !strings.Contains(body, want) {
			t.Errorf("lifted receipt lacks %q:\n%s", want, body)
		}
	}
	r.mustReread()
	if n := r.receipts("lifted"); n != 1 {
		t.Errorf("%d lifted receipts, want exactly 1", n)
	}
}

func itoa(n int) string { return strconv.Itoa(n) }

func jsonUnmarshal(raw []byte, v any) error { return json.Unmarshal(raw, v) }

func TestRunnerBlock_LiftWithoutResetKeepsRepairs(t *testing.T) { // PIP-15, P6
	t.Parallel()
	r := runnerGoneRig(t, true)
	before := r.row()
	dead := before.Current.RunID
	r.healthy()
	r.mustReread()
	r.mustReread()
	r.mustReread()
	v := r.wantState("running")
	if v.Repairs != before.Repairs || v.Seq != before.Seq+1 || v.Current.RunID == dead || v.Current.Basis != "initial" {
		t.Errorf("row = %+v, want repairs %d kept, seq %d and a new run", v, before.Repairs, before.Seq+1)
	}
	if len(v.History) != len(before.History)+1 {
		t.Fatalf("history = %d runs, want %d", len(v.History), len(before.History)+1)
	}
	var last struct {
		RunID   string `json:"run_id"`
		Verdict string `json:"verdict"`
	}
	if err := jsonUnmarshal(v.History[len(v.History)-1], &last); err != nil {
		t.Fatal(err)
	}
	if last.RunID != dead || last.Verdict != "abandoned" {
		t.Errorf("last history entry = %+v, want the dead run abandoned", last)
	}
	if body := r.lifted(); !strings.Contains(body, "1 repair was charged before the block") || !strings.Contains(body, "the repair budget is 1 of") {
		t.Errorf("lifted receipt:\n%s", body)
	}
}

func TestRunnerBlock_HealthyLiftHeldWhileViewAheadOfLiveIntent(t *testing.T) { // PIP-15, INT-9, SEC-10
	t.Parallel()
	t.Run("view ahead of the live intent", func(t *testing.T) {
		t.Parallel()
		r := runnerGoneRig(t, false)
		jobs := len(r.disp.all())
		r.healthy()
		r.plans.edit(func(v *intake.PlanView) { v.Intent.Revision = "intent-2" }) // the live intent is still intent-1
		for range 2 {
			r.mustReread()
			r.wantBlockHeld(jobs)
			r.wantRunnerGoneOnPoll(t)
		}
		// The live intent confirms the view: the reset first, then the lift in the same pass.
		r.newIntent(nil)
		r.mustReread()
		if v := r.wantState("waiting"); v.RunnerLifts != 1 || v.IntentRev != "intent-2" {
			t.Errorf("row = %+v, want the lift once the live intent confirmed", v)
		}
	})
	t.Run("live intent pending", func(t *testing.T) {
		t.Parallel()
		r := runnerGoneRig(t, false)
		jobs := len(r.disp.all())
		r.healthy()
		r.intents.set(holdout.IntentState{Approved: "intent-1", Pending: true, ScenarioIDs: []string{"persist", "toggle"}})
		r.mustReread()
		r.wantBlockHeld(jobs)
		r.wantRunnerGoneOnPoll(t)
		r.intents.set(holdout.IntentState{Approved: "intent-1", ScenarioIDs: []string{"persist", "toggle"}})
		r.mustReread()
		r.wantState("waiting")
	})
	t.Run("live intent moved ahead of the view", func(t *testing.T) {
		t.Parallel()
		r := runnerGoneRig(t, false)
		jobs := len(r.disp.all())
		r.healthy()
		r.intents.set(holdout.IntentState{Approved: "intent-2", ScenarioIDs: []string{"persist", "toggle"}})
		r.mustReread()
		r.wantBlockHeld(jobs)
	})
	t.Run("read failure", func(t *testing.T) {
		t.Parallel()
		r := runnerGoneRig(t, false)
		r.healthy()
		before := r.rowBytes()
		r.intents.mu.Lock()
		r.intents.err = errors.New("intake is down")
		r.intents.mu.Unlock()
		if err := r.reread(); err == nil || !strings.Contains(err.Error(), "read live intent") {
			t.Fatalf("reread error = %v, want one naming read live intent", err)
		}
		if !bytes.Equal(before, r.rowBytes()) {
			t.Error("a failed read changed the row")
		}
	})
}

func TestRunnerBlock_NoEvidenceKeepsBlock(t *testing.T) { // PIP-15, P6
	t.Parallel()
	r := runnerGoneRig(t, false)
	jobs := len(r.disp.all())
	comments := len(r.comments())
	for range 4 {
		r.clock.Advance(acceptance.DefaultRunnerRecheck)
		r.mustReread()
		v := r.wantBlockHeld(jobs)
		if v.RunnerLifts != 0 {
			t.Errorf("lifts = %d, want 0", v.RunnerLifts)
		}
		r.wantRunnerGoneOnPoll(t)
	}
	if n := len(r.comments()); n != comments {
		t.Errorf("%d comments, want %d: holding posts nothing", n, comments)
	}
	at, err := time.Parse(time.RFC3339Nano, r.row().RunnerBlock.At)
	if err != nil {
		t.Fatal(err)
	}
	// Evidence at the block itself, or from before it, is none: a job must have started after.
	for _, evidence := range []time.Time{at, at.Add(-time.Hour)} {
		r.health.set(evidence)
		r.mustReread()
		r.wantBlockHeld(jobs)
	}
	before := r.rowBytes()
	r.health.fail(errors.New("the pool cannot say"))
	if err = r.reread(); err == nil || !strings.Contains(err.Error(), "read runner health") {
		t.Fatalf("reread error = %v, want one naming read runner health", err)
	}
	if !bytes.Equal(before, r.rowBytes()) {
		t.Error("a failed read changed the row")
	}
	r.health.fail(nil)
	r.healthy()
	r.mustReread()
	r.wantState("waiting")
}

func TestRunnerBlock_HealthyLiftsBounded(t *testing.T) { // PIP-15, P6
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
		r.killRun()
		v := r.wantState("blocked")
		if v.RunnerLifts != lift || v.WaitReason != "runner-unavailable" {
			t.Fatalf("row = %+v, want blocked again with %d lifts", v, lift)
		}
	}
	// No automatic lift is left: the block leaves the open set and evidence does not lift it.
	v := r.wantState("blocked")
	if slices.Contains(r.openSet(), r.issue.Number) {
		t.Errorf("open set = %v, want #%d off the poll once no lift is left", r.openSet(), r.issue.Number)
	}
	jobs := len(r.disp.all())
	r.healthy()
	r.clock.Advance(time.Hour)
	r.mustReread()
	if cur := r.wantState("blocked"); cur.WaitReason != "runner-unavailable" || cur.Lifted != nil || cur.RunnerLifts != 2 || len(r.disp.all()) != jobs {
		t.Errorf("row = %+v, want the block kept with no lift left", cur)
	}
	if slices.Contains(r.openSet(), r.issue.Number) {
		t.Errorf("open set = %v, want #%d still off the poll", r.openSet(), r.issue.Number)
	}
	var body string
	for _, c := range r.comments() {
		if strings.Contains(c.Body, ":blocked -->") && strings.Contains(c.Body, "No runner reported") && strings.Contains(c.Body, v.RunnerBlock.RunID) {
			body = c.Body
		}
	}
	if !strings.Contains(body, "No automatic retry is left.") || !strings.Contains(body, "/lightsout clear-runner-block ") {
		t.Errorf("last blocked receipt:\n%s", body)
	}
}

func TestRunnerBlock_FinalizedRunResetsLifts(t *testing.T) { // PIP-15, P6
	t.Parallel()
	r := runnerGoneRig(t, false)
	r.healthy()
	r.mustReread()
	r.mustReread()
	r.mustReread()
	if v := r.wantState("running"); v.RunnerLifts != 1 {
		t.Fatalf("lifts = %d, want 1", v.RunnerLifts)
	}
	r.finishRun(allPass())
	if v := r.row(); v.RunnerLifts != 0 {
		t.Errorf("lifts = %d after the feature's own run passed, want 0: the allowance is per incident", v.RunnerLifts)
	}
	t.Run("a failed run", func(t *testing.T) {
		t.Parallel()
		r := runnerGoneRig(t, false)
		r.healthy()
		r.mustReread()
		r.mustReread()
		r.mustReread()
		r.finishRun(failing("toggle"))
		if v := r.wantState("repairing"); v.RunnerLifts != 0 {
			t.Errorf("lifts = %d after the feature's own run failed, want 0", v.RunnerLifts)
		}
	})
}

func TestRunnerBlock_HaltedLiftDefers(t *testing.T) { // PIP-15, SEC-6
	t.Parallel()
	r := runnerGoneRig(t, false)
	jobs := len(r.disp.all())
	r.healthy()
	r.halt.halted.Store(true)
	before := r.rowBytes()
	err := r.reread()
	var re *loop.RetryError
	if !errors.As(err, &re) || !re.Deferred || !errors.Is(err, loop.ErrHalted) {
		t.Fatalf("reread error = %v, want a deferral by the halt", err)
	}
	if !bytes.Equal(before, r.rowBytes()) {
		t.Error("a halted pass changed the row")
	}
	r.halt.halted.Store(false)
	r.mustReread()
	r.wantState("waiting")
	if n := len(r.disp.all()); n != jobs {
		t.Errorf("%d jobs, want %d", n, jobs)
	}
}

func TestRunnerBlock_OffendersStayBlocked(t *testing.T) { // PIP-3, PIP-15
	t.Parallel()
	r := runnerGoneRig(t, false)
	r.mergePR(150, "x", sha4, false) // a merge without a Verify pass
	r.healthy()
	for range 3 {
		r.mustReread()
		v := r.wantState("blocked")
		if v.WaitReason != "runner-unavailable" || v.RunnerLifts != 0 || v.Lifted != nil {
			t.Fatalf("row = %+v, want the runner-unavailable block kept beside the offender", v)
		}
	}
	if n := r.auditBasis("runner-lifted"); n != 0 {
		t.Errorf("%d runner-lifted records, want none", n)
	}
}

func TestRunnerBlock_LiftThenAdmissionRefusedOneReceipt(t *testing.T) { // PIP-15, P6
	t.Parallel()
	r := runnerGoneRig(t, false)
	r.healthy()
	r.mustReread() // the lift
	r.mustReread() // the note settles
	r.admit.refuse.Store(true)
	for range 3 {
		// A refusal that is not a halt commits the pass as a wait: the note is cleared and the episode starts.
		r.mustReread()
		if n := r.receipts("lifted"); n != 1 {
			t.Fatalf("%d lifted receipts while admission is refused, want exactly 1", n)
		}
		if v := r.row(); v.Lifted != nil || v.State != "waiting" || v.AdmissionWait == nil {
			t.Fatalf("row = %+v, want the lift note cleared, waiting, and an admission wait", v)
		}
	}
	r.admit.refuse.Store(false)
	r.mustReread()
	if v := r.wantState("running"); v.Lifted != nil {
		t.Errorf("lift note = %+v, want it cleared", v.Lifted)
	}
	if n := r.receipts("lifted"); n != 1 {
		t.Errorf("%d lifted receipts, want exactly 1", n)
	}
}

func TestRunnerBlock_NilBlockFailsClosed(t *testing.T) { // PIP-15, P6
	t.Parallel()
	r := runnerGoneRig(t, false)
	jobs := len(r.disp.all())
	r.editRow("f:"+r.issue.NodeID, func(m map[string]any) { delete(m, "runner_block") })
	r.healthy()
	r.mustReread()
	v := r.wantState("blocked")
	if v.WaitReason != "runner-unavailable" || v.RunnerLifts != 0 || v.Lifted != nil || len(r.disp.all()) != jobs {
		t.Errorf("row = %+v, want the block kept: a row with no snapshot never lifts by itself", v)
	}
	if slices.Contains(r.openSet(), r.issue.Number) {
		t.Errorf("open set = %v, want #%d off the poll", r.openSet(), r.issue.Number)
	}
}

func TestRunnerBlock_ReapprovalDoesNotLiftWithoutEvidence(t *testing.T) { // PIP-15, INT-9, #270
	t.Parallel()
	r := runnerGoneRig(t, true)
	before := r.runnerGoneSnap()
	r.newIntent(r.runnerGoneCorrection(true))
	for range 3 {
		r.clock.Advance(acceptance.DefaultRunnerRecheck)
		r.mustReread()
	}
	v := r.wantState("blocked")
	if v.WaitReason != "runner-unavailable" || v.Repairs != 0 || len(r.disp.all()) != before.jobs {
		t.Errorf("row = %+v, want the budget reset and the block kept", v)
	}
}

func TestNew_RequiresRunnerHealth(t *testing.T) { // PIP-15
	t.Parallel()
	r := newRig(t)
	deps := r.deps
	deps.RunnerHealth = nil
	if _, err := acceptance.New(deps, r.cfg); err == nil || err.Error() != "acceptance: nil runner health" {
		t.Fatalf("New without runner health: %v", err)
	}
	for _, cfg := range []acceptance.Config{{MaxRunnerLifts: -1}, {RunnerRecheck: -time.Second}} {
		c := r.cfg
		c.MaxRunnerLifts, c.RunnerRecheck = cfg.MaxRunnerLifts, cfg.RunnerRecheck
		if _, err := acceptance.New(r.deps, c); err == nil {
			t.Errorf("New accepted %+v", cfg)
		}
	}
	c := r.cfg
	c.MaxRunnerLifts, c.RunnerRecheck = 0, 0
	if _, err := acceptance.New(r.deps, c); err != nil {
		t.Errorf("New with the defaults: %v", err)
	}
}

// TestRunnerBlock_LiftedReceiptWaitsForTheResetOutcome covers a note held by a pending live intent: the receipt is
// not posted while the reset is held, and a rolled back posting pass followed by a held retry leaves one receipt.
func TestRunnerBlock_LiftedReceiptWaitsForTheResetOutcome(t *testing.T) { // PIP-15, P6, INT-9
	t.Parallel()
	pending := func(rev string) holdout.IntentState {
		return holdout.IntentState{Approved: rev, Pending: true, ScenarioIDs: []string{"persist", "toggle"}}
	}
	t.Run("a rolled back pass then a held retry posts one receipt", func(t *testing.T) {
		t.Parallel()
		r := runnerGoneRig(t, true)
		c := newClearRig(t, r)
		r.newIntent(r.runnerGoneCorrection(true)) // the view and the live intent are intent-2; the row is intent-1
		if err := c.clear(); err != nil {
			t.Fatal(err)
		}
		r.mustReread() // the note settles
		r.admit.refuseForHalt()
		if err := r.reread(); err == nil {
			t.Fatal("a refused admission did not defer the pass")
		}
		if n := r.receipts("lifted"); n != 1 {
			t.Fatalf("%d lifted receipts after the rolled back pass, want 1", n)
		}
		// The view moves ahead of a live intent that is pending: the retry's reset is held.
		r.plans.edit(func(v *intake.PlanView) { v.Intent.Revision = "intent-3" })
		r.intents.set(pending("intent-2"))
		_ = r.reread() // whatever the pass does, it posts no second receipt
		r.admit.admitAgain()
		r.intents.set(holdout.IntentState{Approved: "intent-3", ScenarioIDs: []string{"persist", "toggle"}})
		r.mustReread()
		if n := r.receipts("lifted"); n != 1 {
			t.Errorf("%d lifted receipts, want exactly 1", n)
		}
		if strings.Contains(r.logs.String(), "acceptance_receipt_mismatch") {
			t.Error("a receipt mismatch was logged")
		}
	})
	t.Run("a held pass with a lift note posts no receipt", func(t *testing.T) {
		t.Parallel()
		r := runnerGoneRig(t, true)
		c := newClearRig(t, r)
		r.newIntent(r.runnerGoneCorrection(true))
		if err := c.clear(); err != nil {
			t.Fatal(err)
		}
		r.plans.edit(func(v *intake.PlanView) { v.Intent.Revision = "intent-3" })
		r.intents.set(pending("intent-2"))
		_ = r.reread()
		if n := r.receipts("lifted"); n != 0 {
			t.Errorf("%d lifted receipts while the reset is held, want none", n)
		}
		if v := r.row(); v.Lifted == nil {
			t.Errorf("row = %+v, want the lift note kept until the reset decides", v)
		} else if v.Lifted.Limit != 0 {
			t.Errorf("lift note = %+v, want it unsettled while the pass is held", v.Lifted)
		}
	})
}

// liftedBodies returns the bodies of the lifted receipts posted so far.
func (r *rig) liftedBodies() []string {
	var out []string
	cs := r.comments()
	for i := range cs {
		if strings.Contains(cs[i].Body, ":lifted -->") {
			out = append(out, cs[i].Body)
		}
	}
	return out
}

// TestRunnerBlock_LiftedReceiptStableWhenRetryResets // PIP-15, P6, INT-9: the note settles in a pass that commits
// alone, so a posting pass that rolls back and then retries with a reset renders the same receipt.
func TestRunnerBlock_LiftedReceiptStableWhenRetryResets(t *testing.T) {
	t.Parallel()
	r := runnerGoneRig(t, true)
	c := newClearRig(t, r)
	if err := c.clear(); err != nil {
		t.Fatal(err)
	}
	r.mustReread() // the note settles
	r.admit.refuseForHalt()
	if err := r.reread(); err == nil {
		t.Fatal("a refused admission did not defer the pass")
	}
	if b := r.liftedBodies(); len(b) != 1 || !strings.Contains(b[0], "1 of 2 used") {
		t.Fatalf("lifted receipts = %q, want exactly one saying '1 of 2 used'", b)
	}
	r.newIntent(r.runnerGoneCorrection(true))
	r.admit.admitAgain()
	r.mustReread()
	if n := r.receipts("lifted"); n != 1 {
		t.Errorf("%d lifted receipts, want exactly 1", n)
	}
	if strings.Contains(r.logs.String(), "acceptance_receipt_mismatch") {
		t.Error("a receipt mismatch was logged")
	}
	if v := r.wantState("running"); v.Lifted != nil {
		t.Errorf("lift note = %+v, want it cleared", v.Lifted)
	}
}

// TestRunnerBlock_LiftedReceiptStableAcrossConfigChange // PIP-15, P6: a restart with another configured limit
// between a rolled back post and its retry posts no second receipt.
func TestRunnerBlock_LiftedReceiptStableAcrossConfigChange(t *testing.T) {
	t.Parallel()
	r := runnerGoneRig(t, true)
	c := newClearRig(t, r)
	if err := c.clear(); err != nil {
		t.Fatal(err)
	}
	r.mustReread() // the note settles
	r.admit.refuseForHalt()
	if err := r.reread(); err == nil {
		t.Fatal("a refused admission did not defer the pass")
	}
	cfg := r.cfg
	cfg.Repairs++
	svc, err := acceptance.New(r.deps, cfg)
	if err != nil {
		t.Fatal(err)
	}
	r.svc = svc
	r.admit.admitAgain()
	r.mustReread()
	if b := r.liftedBodies(); len(b) != 1 || !strings.Contains(b[0], "1 of 2 used") {
		t.Errorf("lifted receipts = %q, want exactly one with the original limit", b)
	}
	if strings.Contains(r.logs.String(), "acceptance_receipt_mismatch") {
		t.Error("a receipt mismatch was logged")
	}
}

// TestRunnerBlock_SettlePassPostsNothing // PIP-15, P6: the pass after a lift settles the note and commits alone.
func TestRunnerBlock_SettlePassPostsNothing(t *testing.T) {
	t.Parallel()
	for _, how := range []string{"healthy", "clear"} {
		t.Run(how, func(t *testing.T) {
			t.Parallel()
			r := runnerGoneRig(t, true)
			if how == "healthy" {
				r.healthy()
			} else if err := newClearRig(t, r).clear(); err != nil {
				t.Fatal(err)
			}
			r.mustReread() // healthy: the lift; clear: the settle
			if how == "healthy" {
				r.mustReread() // the settle
			}
			jobs := len(r.disp.all())
			if n := r.receipts("lifted"); n != 0 {
				t.Errorf("%d lifted receipts after the settle pass, want 0", n)
			}
			if v := r.row(); v.Lifted == nil || v.Lifted.Limit == 0 {
				t.Errorf("lift note = %+v, want it settled with a nonzero limit", v.Lifted)
			}
			r.mustReread()
			if n := r.receipts("lifted"); n != 1 {
				t.Errorf("%d lifted receipts, want exactly 1", n)
			}
			if v := r.wantState("running"); v.Lifted != nil || len(r.disp.all()) != jobs+1 {
				t.Errorf("row = %+v, %d jobs, want a started run", v, len(r.disp.all()))
			}
		})
	}
}

// TestRunnerBlock_LiftedReceiptReflectsResetAfterSettle // PIP-15, P6, INT-9: a new approved intent between the
// settle pass and the posting pass settles the note again, so the receipt shows the budget the run starts with.
func TestRunnerBlock_LiftedReceiptReflectsResetAfterSettle(t *testing.T) {
	t.Parallel()
	r := runnerGoneRig(t, true)
	if err := newClearRig(t, r).clear(); err != nil {
		t.Fatal(err)
	}
	r.mustReread() // the note settles
	if v := r.row(); v.Lifted == nil || v.Lifted.Limit != 2 || v.Lifted.Repairs != 1 {
		t.Fatalf("settled note = %+v, want 1 of 2", v.Lifted)
	}
	r.newIntent(r.runnerGoneCorrection(true))
	r.mustReread() // the reset, and the note settles again
	if n := r.receipts("lifted"); n != 0 {
		t.Fatalf("%d lifted receipts after the re-settle, want none", n)
	}
	v := r.row()
	if v.State == "running" || v.Lifted == nil || v.Lifted.Repairs != 0 || v.Lifted.Limit != 2 {
		t.Fatalf("row = %+v, want a note re-settled at 0 of 2 and no run", v)
	}
	r.mustReread()
	if b := r.liftedBodies(); len(b) != 1 || !strings.Contains(b[0], "0 of 2 used") {
		t.Errorf("lifted receipts = %q, want exactly one saying '0 of 2 used'", b)
	}
	if v := r.wantState("running"); v.Repairs != 0 {
		t.Errorf("row = %+v, want a run with a fresh budget", v)
	}
	if strings.Contains(r.logs.String(), "acceptance_receipt_mismatch") {
		t.Error("a receipt mismatch was logged")
	}
}

// TestRunnerBlock_LiftedReceiptReflectsConfigChangeAfterSettle // PIP-15, P6: a restart with another limit between
// the settle pass and the posting pass settles the note again.
func TestRunnerBlock_LiftedReceiptReflectsConfigChangeAfterSettle(t *testing.T) {
	t.Parallel()
	r := runnerGoneRig(t, true)
	if err := newClearRig(t, r).clear(); err != nil {
		t.Fatal(err)
	}
	r.mustReread() // the note settles
	cfg := r.cfg
	cfg.Repairs++
	svc, err := acceptance.New(r.deps, cfg)
	if err != nil {
		t.Fatal(err)
	}
	r.svc = svc
	r.mustReread() // settles again
	if n := r.receipts("lifted"); n != 0 {
		t.Fatalf("%d lifted receipts after the re-settle, want none", n)
	}
	r.mustReread()
	r.wantState("running")
	if b := r.liftedBodies(); len(b) != 1 || !strings.Contains(b[0], "1 of 3 used") {
		t.Errorf("lifted receipts = %q, want exactly one saying '1 of 3 used'", b)
	}
	if strings.Contains(r.logs.String(), "acceptance_receipt_mismatch") {
		t.Error("a receipt mismatch was logged")
	}
}

// TestRunnerBlock_EditedEarlierReceiptBlocksResettle // PIP-15, P6, INT-9: a public receipt that someone else edited
// is still public: the note is not settled again, and postReceipt's own rule applies (it posts the note's bytes again
// and logs the mismatch).
func TestRunnerBlock_EditedEarlierReceiptBlocksResettle(t *testing.T) {
	t.Parallel()
	r := runnerGoneRig(t, true)
	if err := newClearRig(t, r).clear(); err != nil {
		t.Fatal(err)
	}
	r.mustReread() // the note settles
	r.admit.refuseForHalt()
	if err := r.reread(); err == nil {
		t.Fatal("a refused admission did not defer the pass")
	}
	for _, c := range r.comments() {
		if strings.Contains(c.Body, ":lifted -->") {
			if err := r.fg.EditComment(t.Context(), r.repo, c.ID, c.Body+"\nedited"); err != nil {
				t.Fatal(err)
			}
		}
	}
	r.newIntent(r.runnerGoneCorrection(true))
	r.admit.admitAgain()
	r.mustReread() // no re-settle: the posting pass runs
	if v := r.wantState("running"); v.Lifted != nil {
		t.Errorf("lift note = %+v, want the posting pass to have run", v.Lifted)
	}
	for _, b := range r.liftedBodies() {
		if strings.Contains(b, "0 of 2 used") {
			t.Errorf("a receipt was rewritten with the new budget:\n%s", b)
		}
	}
	if !strings.Contains(r.logs.String(), "acceptance_receipt_mismatch") {
		t.Error("no receipt mismatch logged, want postReceipt's existing behavior")
	}
}
