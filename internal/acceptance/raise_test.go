// Copyright 2026 The Lightsout Authors
// SPDX-License-Identifier: Apache-2.0

package acceptance_test

import (
	"bytes"
	"context"
	"errors"
	"log/slog"
	"os"
	"regexp"
	"slices"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/google/go-cmp/cmp"

	"github.com/elliott-davis/lightsout/internal/acceptance"
	"github.com/elliott-davis/lightsout/internal/audit"
	"github.com/elliott-davis/lightsout/internal/authz"
	"github.com/elliott-davis/lightsout/internal/forge"
	"github.com/elliott-davis/lightsout/internal/forge/fake"
	"github.com/elliott-davis/lightsout/internal/holdout"
	"github.com/elliott-davis/lightsout/internal/install"
	"github.com/elliott-davis/lightsout/internal/intake"
	"github.com/elliott-davis/lightsout/internal/loop"
	"github.com/elliott-davis/lightsout/internal/store"
	"github.com/elliott-davis/lightsout/internal/suitecap"
)

// ---- the escalation of a suite that holds its revision limit ----

// stuckAt makes the suite look like one that holds limit revisions with a head that cannot run and nothing to review.
func (r *rig) stuckAt(limit int) {
	r.hc.forceStatus(func(st *holdout.SuiteStatus) {
		st.Eligible, st.Status, st.Limit, st.AtLimit, st.NeedsSuccessor = false, holdout.StatusStale, limit, true, true
	}, nil)
}

// atLimit makes the suite hold limit revisions and leaves everything else of the status as it is.
func (r *rig) atLimit(limit int) {
	r.hc.forceStatus(func(st *holdout.SuiteStatus) { st.Limit, st.AtLimit = limit, true }, nil)
}

// capPages are the pages the scheduler made because a suite held its limit.
func (r *rig) capPages() []acceptance.Page {
	var out []acceptance.Page
	for _, p := range r.pager.all() {
		if p.Reason == acceptance.ReasonSuiteCapped {
			out = append(out, p)
		}
	}
	return out
}

// receiptBody is the body of the receipt of event, or "".
func (r *rig) receiptBody(event string) string {
	cs := r.comments()
	for i := range cs {
		if strings.Contains(cs[i].Body, ":"+event+" -->") {
			return cs[i].Body
		}
	}
	return ""
}

func (r *rig) raiseCommandOf(limit int) string {
	return "/lightsout raise-suite-cap " + suitecap.Revision(r.issue.NodeID, r.suite, limit)
}

func TestSuiteCap_StuckWaitPagesOnce(t *testing.T) { // PIP-15, INT-9, P6
	t.Parallel()
	r := newRig(t)
	r.mergeAll()
	r.stuckAt(holdout.BaseRevisionLimit)
	for range 3 {
		r.mustReread()
		v := r.wantState("waiting")
		if v.WaitReason != "suite-capped" {
			t.Fatalf("wait reason = %q, want suite-capped", v.WaitReason)
		}
	}
	pages := r.capPages()
	if len(pages) != 1 || pages[0].Feature != r.issue.NodeID || pages[0].Issue != r.issue.Number || !strings.HasSuffix(pages[0].Key, ":32") {
		t.Fatalf("pages = %+v, want exactly one for the feature at limit 32", pages)
	}
	if n := r.receipts("suite-capped-wait-32"); n != 1 {
		t.Errorf("%d capped receipts, want 1", n)
	}
	if n := r.receipts("wait-suite-capped"); n != 0 {
		t.Errorf("%d generic wait receipts for the capped wait, want none", n)
	}
	body := r.receiptBody("suite-capped-wait-32")
	for _, want := range []string{"limit of 32 revisions", "raise the limit by 16", r.raiseCommandOf(32)} {
		mustContain(t, "capped receipt", body, want)
	}
	if n := r.auditBasis("suite-capped"); n != 1 {
		t.Errorf("%d suite-capped audit records, want 1", n)
	}
	if len(r.disp.all()) != 0 {
		t.Error("a run was dispatched for a suite that cannot run")
	}
	// The receipt is noted on the row, so later passes at the same limit do not read the issue's comments again.
	lists := r.fg.lists.Load()
	r.mustReread()
	r.mustReread()
	if n := r.fg.lists.Load(); n != lists {
		t.Errorf("%d ListComments calls by passes at an unchanged limit, want 0", n-lists)
	}
	r.stuckAt(48) // a raise: one more receipt, and no more than one
	r.mustReread()
	r.mustReread()
	if n := r.receipts("suite-capped-wait-48"); n != 1 {
		t.Errorf("%d receipts at the raised limit, want 1", n)
	}
	if n := r.receipts("suite-capped-wait-32"); n != 1 {
		t.Errorf("%d receipts at the old limit, want 1", n)
	}
}

func TestSuiteCap_StuckWaitListsBlockingScenarios(t *testing.T) { // PIP-15, INT-9
	t.Parallel()
	r := newRig(t)
	r.mergeAll()
	r.hc.forceStatus(func(st *holdout.SuiteStatus) {
		st.Eligible, st.Status, st.Limit, st.AtLimit, st.NeedsSuccessor = false, holdout.StatusRejected, holdout.BaseRevisionLimit, true, true
		st.Blocking = []string{"S1", "S2"}
	}, nil)
	r.mustReread()
	body := r.receiptBody("suite-capped-wait-32")
	mustContain(t, "capped receipt", body, "Scenarios without approved coverage: `S1`, `S2`.")
	mustContain(t, "capped receipt", body, r.raiseCommandOf(32))
}

func TestSuiteCap_TransientIneligibilityAtLimitDoesNotPage(t *testing.T) { // PIP-15, INT-9, P6
	t.Parallel()
	r := newRig(t)
	r.mergeAll()
	// At the limit and ineligible, but only because an intent edit is pending: no new revision is needed.
	r.hc.forceStatus(func(st *holdout.SuiteStatus) {
		st.Eligible, st.Status, st.Limit, st.AtLimit, st.NeedsSuccessor = false, holdout.StatusActive, holdout.BaseRevisionLimit, true, false
	}, nil)
	for range 2 {
		r.mustReread()
	}
	if v := r.wantState("waiting"); v.WaitReason != "suite-not-eligible" {
		t.Errorf("wait reason = %q, want suite-not-eligible", v.WaitReason)
	}
	if n := len(r.capPages()); n != 0 {
		t.Errorf("%d capped pages, want none", n)
	}
	if n := r.receipts("suite-capped-wait-32"); n != 0 {
		t.Errorf("%d capped receipts, want none", n)
	}
	if n := r.receipts("wait-suite-not-eligible"); n != 1 {
		t.Errorf("%d ordinary wait receipts, want 1", n)
	}
}

func TestSuiteCap_PendingEditWithNoApprovedIntentDoesNotPage(t *testing.T) { // PIP-15, INT-9, P6
	t.Parallel()
	r := newRig(t)
	r.mergeAll()
	// The production intent source reports a pending edit with an empty approved intent: the real holdout status
	// says the head needs no successor, so nothing pages and no capped receipt posts.
	r.intents.set(holdout.IntentState{Pending: true})
	r.atLimit(holdout.BaseRevisionLimit)
	for range 2 {
		r.mustReread()
	}
	if n := len(r.capPages()); n != 0 {
		t.Errorf("%d capped pages, want none", n)
	}
	for _, c := range []string{"wait", "repairing", "blocked"} {
		if n := r.receipts("suite-capped-" + c + "-32"); n != 0 {
			t.Errorf("%d %s capped receipts, want none", n, c)
		}
	}
}

func TestSuiteCap_ProposedHeadAtLimitDoesNotPage(t *testing.T) { // PIP-15, INT-9
	t.Parallel()
	proposed := func(mut func(*holdout.SuiteStatus)) func(*holdout.SuiteStatus) {
		return func(st *holdout.SuiteStatus) {
			st.Eligible, st.Status, st.Limit, st.AtLimit = false, holdout.StatusProposed, holdout.BaseRevisionLimit, true
			if mut != nil {
				mut(st)
			}
		}
	}
	quiet := func(t *testing.T, r *rig, want string) {
		t.Helper()
		if v := r.row(); v.WaitReason != want {
			t.Errorf("wait reason = %q, want %q", v.WaitReason, want)
		}
		if n := len(r.capPages()); n != 0 {
			t.Errorf("%d capped pages, want none", n)
		}
		if n := r.receipts("suite-capped-wait-32"); n != 0 {
			t.Errorf("%d capped receipts, want none", n)
		}
	}
	t.Run("start", func(t *testing.T) {
		t.Parallel()
		r := newRig(t)
		r.mergeAll()
		r.hc.forceStatus(proposed(nil), nil)
		r.mustReread()
		r.wantState("waiting")
		quiet(t, r, "suite-not-eligible")
	})
	t.Run("a correction awaiting review after a failure", func(t *testing.T) {
		t.Parallel()
		r := newRig(t)
		r.startedRun()
		r.failAndRepair()
		r.hc.forceStatus(proposed(func(st *holdout.SuiteStatus) { st.Head, st.Parent = holdout.Revision(strings.Repeat("e", 64)), r.rev }), nil)
		r.mustReread()
		r.wantState("repairing")
		quiet(t, r, "suite-not-eligible")
	})
	t.Run("a retry behind a proposed successor", func(t *testing.T) {
		t.Parallel()
		r := newRig(t)
		r.startedRun()
		r.hc.forceStatus(proposed(func(st *holdout.SuiteStatus) { st.Head, st.Parent = holdout.Revision(strings.Repeat("e", 64)), r.rev }), nil)
		r.clock.Advance(61 * time.Minute) // the first attempt is dead
		r.mustReread()
		quiet(t, r, "suite-not-eligible")
	})
}

func TestSuiteCap_LevelsHaveDistinctReceipts(t *testing.T) { // PIP-15, INT-9, P6
	t.Parallel()
	r := newRig(t)
	r.mergeAll()
	for _, limit := range []int{32, 48, 64} {
		r.stuckAt(limit)
		r.mustReread()
		r.mustReread()
	}
	if got := len(r.capPages()); got != 3 {
		t.Errorf("%d capped pages, want one per level", got)
	}
	for _, limit := range []int{32, 48} {
		body := r.receiptBody("suite-capped-wait-" + itoa(limit))
		mustContain(t, "receipt at "+itoa(limit), body, r.raiseCommandOf(limit))
		mustContain(t, "receipt at "+itoa(limit), body, "limit of "+itoa(limit)+" revisions")
	}
	top := r.receiptBody("suite-capped-wait-64")
	mustContain(t, "receipt at the ceiling", top, "filed again as a new issue")
	mustNotContain(t, "receipt at the ceiling", top, "/lightsout")
	if n := r.auditBasis("suite-capped"); n != 3 {
		t.Errorf("%d suite-capped audit records, want 3", n)
	}
}

func TestSuiteCap_RepairingFrozenHeadReceiptNoPage(t *testing.T) { // PIP-15, INT-9
	t.Parallel()
	r := newRig(t)
	r.startedRun()
	r.failAndRepair()
	pages := len(r.pager.all())
	r.atLimit(holdout.BaseRevisionLimit) // the failed head is frozen and still eligible: nothing waits
	r.mustReread()
	r.mustReread()
	if v := r.wantState("repairing"); v.WaitReason != "awaiting-repair" {
		t.Errorf("wait reason = %q, the capped receipt must not change it", v.WaitReason)
	}
	if n := r.receipts("suite-capped-repairing-32"); n != 1 {
		t.Errorf("%d capped receipts, want 1", n)
	}
	if got := len(r.pager.all()); got != pages || len(r.capPages()) != 0 {
		t.Errorf("%d pages, want the %d from before and none for the cap", got, pages)
	}
	mustContain(t, "capped receipt", r.receiptBody("suite-capped-repairing-32"), r.raiseCommandOf(32))
	body := r.receiptBody("suite-capped-repairing-32")
	mustContain(t, "capped receipt", body, "Acceptance is repairing:")
	mustContain(t, "capped receipt", body, "A code repair can still pass")
	lists := r.fg.lists.Load()
	r.mustReread()
	r.mustReread()
	if n := r.fg.lists.Load(); n != lists {
		t.Errorf("%d ListComments calls by passes at an unchanged limit, want 0", n-lists)
	}
	r.atLimit(48)
	r.mustReread()
	r.mustReread()
	if n := r.receipts("suite-capped-repairing-48"); n != 1 {
		t.Errorf("%d receipts at the raised limit, want 1", n)
	}
}

func TestSuiteCap_RepairCapBlockGetsReceipt(t *testing.T) { // PIP-15, INT-9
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
	r.atLimit(holdout.BaseRevisionLimit)
	r.finishRun(failing("toggle", "persist"))
	if v := r.wantState("blocked"); v.WaitReason != "repair-cap" {
		t.Fatalf("row = %+v", v)
	}
	if n := r.receipts("suite-capped-blocked-32"); n != 1 {
		t.Errorf("%d capped receipts, want 1", n)
	}
	for _, p := range r.pager.all() {
		if p.Reason == acceptance.ReasonSuiteCapped {
			t.Errorf("a repair-cap block paged for the cap: %+v", p)
		}
	}
	if got := r.pager.all(); len(got) != 1 || got[0].Reason != acceptance.ReasonRepairCap {
		t.Errorf("pages = %+v, want only the repair-cap page", got)
	}
	mustContain(t, "capped receipt", r.receiptBody("suite-capped-blocked-32"), "Acceptance is blocked:")
}

func TestSuiteCap_RepairCapBlockSurvivesStatusError(t *testing.T) { // PIP-15, INT-9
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
	r.hc.forceStatus(nil, errors.New("SECRET-TOKEN-xyz"))
	r.finishRun(failing("toggle", "persist"))
	if v := r.wantState("blocked"); v.WaitReason != "repair-cap" {
		t.Fatalf("row = %+v", v)
	}
	// The deferred-note log carries a fixed class and never the error text.
	if logs := r.logs.String(); !strings.Contains(logs, "acceptance_suite_cap_note_deferred") || !strings.Contains(logs, `"class":"other"`) || strings.Contains(logs, "SECRET-TOKEN-xyz") {
		t.Errorf("logs = %s, want the deferred note with class other and no error text", logs)
	}
	// The failed status read keeps the feature in the open set, so a later pass can post the note.
	if !slices.Contains(r.openSet(), r.issue.Number) {
		t.Fatalf("open set = %v, want the blocked feature kept for one more pass", r.openSet())
	}
	repairCap := func() int {
		n := 0
		for _, p := range r.pager.all() {
			switch p.Reason {
			case acceptance.ReasonRepairCap:
				n++
			case acceptance.ReasonSuiteCapped:
				t.Errorf("a repair-cap block paged for the cap: %+v", p)
			}
		}
		return n
	}
	if n := repairCap(); n != 1 {
		t.Fatalf("%d repair-cap pages, want 1", n)
	}
	r.hc.forceStatus(nil, nil) // the failure was transient: the next pass reads the status again
	r.atLimit(holdout.BaseRevisionLimit)
	r.mustReread()
	if n := r.receipts("suite-capped-blocked-32"); n != 1 {
		t.Fatalf("%d blocked capped receipts, want 1", n)
	}
	mustContain(t, "capped receipt", r.receiptBody("suite-capped-blocked-32"), "Acceptance is blocked:")
	if n := len(r.capPages()); n != 0 {
		t.Errorf("%d capped pages, want none", n)
	}
	if slices.Contains(r.openSet(), r.issue.Number) {
		t.Errorf("open set = %v, want the blocked feature gone after the note", r.openSet())
	}
	r.mustReread()
	r.mustReread()
	if n := r.receipts("suite-capped-blocked-32"); n != 1 {
		t.Errorf("%d blocked capped receipts after rereads, want 1", n)
	}
	if n := repairCap(); n != 1 {
		t.Errorf("%d repair-cap pages, want 1", n)
	}
}

// The deferred blocked note is posted even when the plan stops being ready before the status read succeeds.
func TestSuiteCap_RepairCapBlockSurvivesStatusErrorAndNotReadyPlan(t *testing.T) { // PIP-15, INT-9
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
	r.hc.forceStatus(nil, errors.New("SECRET-TOKEN-xyz"))
	r.finishRun(failing("toggle", "persist"))
	if v := r.wantState("blocked"); v.WaitReason != "repair-cap" {
		t.Fatalf("row = %+v", v)
	}
	r.plans.edit(func(v *intake.PlanView) { v.Plan.Complete = false })
	r.mustReread() // still failing, and the plan is not ready: the row stays
	if !slices.Contains(r.openSet(), r.issue.Number) {
		t.Fatalf("open set = %v, want the blocked feature kept until a status read succeeds", r.openSet())
	}
	if strings.Contains(r.logs.String(), "SECRET-TOKEN-xyz") {
		t.Error("the deferred-note log carries the error text")
	}
	r.hc.forceStatus(nil, nil)
	r.atLimit(holdout.BaseRevisionLimit)
	r.mustReread()
	if n := r.receipts("suite-capped-blocked-32"); n != 1 {
		t.Fatalf("%d blocked capped receipts, want 1", n)
	}
	if n := len(r.capPages()); n != 0 {
		t.Errorf("%d capped pages, want none", n)
	}
	if slices.Contains(r.openSet(), r.issue.Number) {
		t.Errorf("open set = %v, want the blocked feature gone after the note", r.openSet())
	}
	r.mustReread()
	r.mustReread()
	if n := r.receipts("suite-capped-blocked-32"); n != 1 {
		t.Errorf("%d blocked capped receipts after rereads, want 1", n)
	}
	repairCap := 0
	for _, p := range r.pager.all() {
		if p.Reason == acceptance.ReasonRepairCap {
			repairCap++
		}
	}
	if repairCap != 1 {
		t.Errorf("%d repair-cap pages, want 1", repairCap)
	}
}

// A feature that posted the repairing text at a limit still posts the blocked text at it (the receipt is keyed by
// context as well as limit).
func TestSuiteCap_RepairingThenBlockedPostsBlockedReceipt(t *testing.T) { // PIP-15, INT-9
	t.Parallel()
	r := newRig(t)
	r.startedRun()
	r.failAndRepair()
	r.atLimit(holdout.BaseRevisionLimit)
	r.mustReread()
	if n := r.receipts("suite-capped-repairing-32"); n != 1 {
		t.Fatalf("%d repairing receipts, want 1", n)
	}
	r.repairMerge(103, sha4)
	r.mustReread()
	r.wantState("running")
	r.failAndRepair()
	r.repairMerge(104, strings.Repeat("9", 40))
	r.mustReread()
	r.finishRun(failing("toggle", "persist"))
	if v := r.wantState("blocked"); v.WaitReason != "repair-cap" {
		t.Fatalf("row = %+v", v)
	}
	r.mustReread()
	mustContain(t, "repairing receipt", r.receiptBody("suite-capped-repairing-32"), "A code repair can still pass")
	if n := r.receipts("suite-capped-blocked-32"); n != 1 {
		t.Fatalf("%d blocked receipts, want 1", n)
	}
	body := r.receiptBody("suite-capped-blocked-32")
	mustContain(t, "blocked receipt", body, "Acceptance is blocked:")
	mustNotContain(t, "blocked receipt", body, "A code repair can still pass")
	if got := r.pager.all(); len(got) != 1 || got[0].Reason != acceptance.ReasonRepairCap {
		t.Errorf("pages = %+v, want only the repair-cap page", got)
	}
}

func TestSuiteCap_RaiseReopensCorrection(t *testing.T) { // PIP-15, INT-9, P6
	t.Parallel()
	r := newRig(t)
	r.startedRun()
	r.failAndRepair()
	failed := r.disp.all()[0].RunID
	correction := func(i int) holdout.Bundle {
		b := r.bundle(r.rev, intentV1, &holdout.Correction{Replaces: r.rev, FailedRun: failed, Reason: "x"})
		b.Files[0].Bytes = append(b.Files[0].Bytes, []byte(" "+itoa(i))...)
		return b
	}
	// Fill the suite to its limit with corrections that were proposed and rejected: the failed head stays the head.
	for i := range holdout.BaseRevisionLimit - 1 {
		rev, err := r.ho.Propose(t.Context(), "qe", correction(i))
		if err != nil {
			t.Fatalf("propose %d: %v", i, err)
		}
		if _, err = r.ho.Review(t.Context(), "reviewer", holdout.ReviewRequest{
			Suite: r.suite, Revision: rev, IntentRevision: intentV1, Verdict: holdout.VerdictReject, Mismatched: []string{"toggle"}, Reason: "no",
		}); err != nil {
			t.Fatalf("reject %d: %v", i, err)
		}
	}
	if _, err := r.ho.Propose(t.Context(), "qe", correction(99)); !errors.Is(err, holdout.ErrLimit) {
		t.Fatalf("correction at the limit: %v, want ErrLimit", err)
	}
	r.mustReread()
	r.wantState("repairing")
	mustContain(t, "capped receipt", r.receiptBody("suite-capped-repairing-32"), r.raiseCommandOf(32))
	// The admin raises the limit with the command of the receipt.
	c := newRaiseRig(t, r)
	if err := c.raise(c.admin, suitecap.Revision(r.issue.NodeID, r.suite, 32)); err != nil {
		t.Fatalf("raise: %v", err)
	}
	rev, err := r.ho.Propose(t.Context(), "qe", correction(100))
	if err != nil {
		t.Fatalf("correction after the raise: %v", err)
	}
	r.review(rev, intentV1)
	r.mustReread()
	run := r.wantState("running")
	if run.Current == nil || run.Current.Basis != "suite-correction" || run.Current.Record.SuiteRevision != string(rev) {
		t.Errorf("row = %+v, want a run of the correction", run.Current)
	}
}

// ---- the admin's raise ----

type raiseRig struct {
	*clearRig
	raiser *acceptance.Raiser
}

func raiseDeps(r *rig, c *clearRig) acceptance.RaiseDeps {
	return acceptance.RaiseDeps{
		Store: r.st, Plans: r.plans, Install: c.src, Denials: r.audit, Repos: staticRepos{string(r.repo)}, Clock: r.now,
		Holdouts: r.hc, Credentials: r.creds,
	}
}

var raiseConfig = acceptance.RaiseConfig{Forge: fake.ForgeName, InstallID: clearInstallID, BuildVersion: "test-build"}

func newRaiseRig(t *testing.T, r *rig) *raiseRig {
	t.Helper()
	c := newClearRig(t, r)
	raiser, err := acceptance.NewRaiser(raiseDeps(r, c), raiseConfig)
	if err != nil {
		t.Fatal(err)
	}
	return &raiseRig{clearRig: c, raiser: raiser}
}

// command is the raise command by author naming rev, as the router builds it from the re-read comment.
func (c *raiseRig) command(author forge.Actor, rev string, edit bool) loop.IssueCommand {
	c.t.Helper()
	ctx := c.t.Context()
	comment, err := c.fg.AddComment(ctx, c.repo, c.issue.Number, author, "/lightsout "+acceptance.VerbRaiseSuiteCap+" "+rev)
	if err != nil {
		c.t.Fatal(err)
	}
	if edit {
		if err = c.fg.EditComment(ctx, c.repo, comment.ID, comment.Body+" "); err != nil {
			c.t.Fatal(err)
		}
		if comment, err = c.fg.GetComment(ctx, c.repo, comment.ID); err != nil {
			c.t.Fatal(err)
		}
	}
	issue, err := c.fg.GetIssue(ctx, c.repo, c.issue.Number)
	if err != nil {
		c.t.Fatal(err)
	}
	loc := authz.Location{
		Scope:   authz.Scope{Kind: authz.ScopeRepo, ID: string(c.repo)},
		Subject: audit.Subject{Kind: audit.SubjectIssue, Repo: string(c.repo), ID: issue.NodeID},
	}
	cmd := loop.Command{Verb: acceptance.VerbRaiseSuiteCap, Revision: rev}
	return loop.IssueCommand{Comment: comment, Issue: issue, Command: cmd, Decision: loop.CommentDecision(fake.ForgeName, comment, loc, authz.OpRaiseSuiteCap, cmd)}
}

func (c *raiseRig) handle(cmd loop.IssueCommand) error {
	c.t.Helper()
	fn, err := c.raiser.HandleIssueCommand(c.t.Context(), cmd)
	if err != nil {
		return err
	}
	return c.st.Tx(c.t.Context(), fn)
}

func (c *raiseRig) raise(who forge.Actor, rev string) error {
	c.t.Helper()
	return c.handle(c.command(who, rev, false))
}

// capState reads the suite's cap row.
func (c *raiseRig) capState() (suitecap.State, store.Version) {
	c.t.Helper()
	var st suitecap.State
	var v store.Version
	err := c.st.Tx(c.t.Context(), func(ctx context.Context, tx store.Txn) error {
		var gerr error
		st, v, gerr = suitecap.Get(ctx, tx, c.suite)
		return gerr
	})
	if err != nil {
		c.t.Fatal(err)
	}
	return st, v
}

func (c *raiseRig) grants() int {
	n := 0
	es := c.decisions()
	for i := range es {
		if d := es[i].Decision; d != nil && d.Operation == string(authz.OpRaiseSuiteCap) && d.Verdict == audit.VerdictGranted {
			n++
		}
	}
	return n
}

func (c *raiseRig) denialsFor(reason authz.Reason) int {
	n := 0
	es := c.denials()
	for i := range es {
		if d := es[i].Decision; d != nil && d.Operation == string(authz.OpRaiseSuiteCap) && d.Verdict == audit.VerdictDenied && d.Reason == string(reason) {
			n++
		}
	}
	return n
}

func (c *raiseRig) liveRev(limit int) string {
	return suitecap.Revision(c.issue.NodeID, c.suite, limit)
}

func TestRaise_AdminRaisesSuiteCap(t *testing.T) { // PIP-15, INT-9, P6, SEC-10
	t.Parallel()
	// Before hand-off the feature has no acceptance row, and the raise needs none.
	r := newRig(t)
	c := newRaiseRig(t, r)
	if _, ok := r.rowRaw("f:" + r.issue.NodeID); ok {
		t.Fatal("setup: the feature has an acceptance row")
	}
	r.stuckAt(32)
	cmd := c.command(c.admin, c.liveRev(32), false)
	comments, jobs := len(r.comments()), len(r.disp.all())
	if err := c.handle(cmd); err != nil {
		t.Fatal(err)
	}
	st, v := c.capState()
	if st.Limit != 48 || v != 1 || len(st.Raises) != 1 || st.Raises[0].From != 32 || st.Raises[0].To != 48 {
		t.Fatalf("cap = %+v, version %d, want one raise 32 to 48", st, v)
	}
	if _, ok := r.rowRaw("f:" + r.issue.NodeID); ok {
		t.Error("the raise wrote the feature's acceptance row")
	}
	if len(r.comments()) != comments || len(r.disp.all()) != jobs {
		t.Error("the raise has an external effect")
	}
	if c.grants() != 1 {
		t.Errorf("%d granted decisions, want 1", c.grants())
	}
	var rec map[string]string
	for _, e := range r.acceptanceAudit("suite-cap") {
		rec = e.Attrs
	}
	want := map[string]string{"basis": "suite-cap-raised", "from_limit": "32", "to_limit": "48"}
	for k, w := range want {
		if rec[k] != w {
			t.Errorf("audit %s = %q, want %q (%v)", k, rec[k], w, rec)
		}
	}
	for _, k := range []string{"decision_id", "grant_seq"} {
		if rec[k] == "" {
			t.Errorf("audit record lacks %q: %v", k, rec)
		}
	}
	if st.Raises[0].DecisionID != rec["decision_id"] {
		t.Errorf("raise decision %q, audit %q", st.Raises[0].DecisionID, rec["decision_id"])
	}
	// 48 to 64, then no further.
	r.stuckAt(48)
	if err := c.raise(c.admin, c.liveRev(48)); err != nil {
		t.Fatal(err)
	}
	if st, v = c.capState(); st.Limit != 64 || v != 2 {
		t.Fatalf("cap = %+v, version %d, want 64 at version 2", st, v)
	}
	r.stuckAt(64)
	var de *authz.DeniedError
	if err := c.raise(c.admin, c.liveRev(64)); !errors.As(err, &de) || de.Reason != authz.ReasonStale {
		t.Fatalf("raise at the ceiling: %v, want a stale denial", err)
	}
	if st, _ = c.capState(); st.Limit != 64 {
		t.Errorf("limit = %d", st.Limit)
	}
}

// raiseDenial is one command the Raiser must deny and audit.
type raiseDenial struct {
	name string
	want authz.Reason
	// setup prepares the world and returns the command to post.
	setup func(c *raiseRig) loop.IssueCommand
}

func raiseDenialCases() []raiseDenial {
	live := func(c *raiseRig) string { return c.liveRev(32) }
	asAdmin := func(c *raiseRig) loop.IssueCommand { return c.command(c.admin, live(c), false) }
	tests := []raiseDenial{
		{"not an admin", authz.ReasonNoRole, func(c *raiseRig) loop.IssueCommand { return c.command(c.member, live(c), false) }},
		{"a repository the install does not manage", authz.ReasonNoRole, func(c *raiseRig) loop.IssueCommand {
			cmd := asAdmin(c)
			d := raiseDeps(c.rig, c.clearRig)
			d.Repos = staticRepos{"another-repo"}
			raiser, err := acceptance.NewRaiser(d, raiseConfig)
			if err != nil {
				c.t.Fatal(err)
			}
			c.raiser = raiser
			return cmd
		}},
		{"a bot", authz.ReasonNotAPerson, func(c *raiseRig) loop.IssueCommand { return c.command(c.bot, live(c), false) }},
		{"an admin removed from the install config", authz.ReasonNoRole, func(c *raiseRig) loop.IssueCommand {
			c.src.set(clearConfig(c.t, clearInstallR2, clearInstallID, "somebody-else"), nil)
			return asAdmin(c)
		}},
		{"replayed", authz.ReasonStale, func(c *raiseRig) loop.IssueCommand {
			cmd := asAdmin(c)
			if err := c.handle(cmd); err != nil {
				c.t.Fatal(err)
			}
			return cmd
		}},
		{"stale after a raise", authz.ReasonStale, func(c *raiseRig) loop.IssueCommand {
			if err := c.raise(c.admin, live(c)); err != nil {
				c.t.Fatal(err)
			}
			return asAdmin(c) // another comment naming the limit the suite no longer holds
		}},
		{"copied to another issue", authz.ReasonStale, func(c *raiseRig) loop.IssueCommand {
			return c.command(c.admin, suitecap.Revision(c.issue.NodeID, holdout.SuiteID{Repo: c.repo, Issue: c.issue.Number + 1}, 32), false)
		}},
		{"copied to another repository", authz.ReasonStale, func(c *raiseRig) loop.IssueCommand {
			return c.command(c.admin, suitecap.Revision(c.issue.NodeID, holdout.SuiteID{Repo: "other-repo", Issue: c.issue.Number}, 32), false)
		}},
		{"copied from another feature", authz.ReasonStale, func(c *raiseRig) loop.IssueCommand {
			return c.command(c.admin, suitecap.Revision("another-node", c.suite, 32), false)
		}},
		{"an edited comment", authz.ReasonEdited, func(c *raiseRig) loop.IssueCommand { return c.command(c.admin, live(c), true) }},
		{"a suite not at its limit", authz.ReasonStale, func(c *raiseRig) loop.IssueCommand {
			c.hc.forceStatus(func(st *holdout.SuiteStatus) { st.Limit, st.AtLimit = 32, false }, nil)
			return asAdmin(c)
		}},
		{"a suite at the ceiling", authz.ReasonStale, func(c *raiseRig) loop.IssueCommand {
			for range 2 {
				c.raiseCap()
			}
			c.stuckAt(64)
			return c.command(c.admin, c.liveRev(64), false)
		}},
		{"a status that cannot be read", authz.ReasonStale, func(c *raiseRig) loop.IssueCommand {
			c.hc.forceStatus(nil, errors.New("holdout down"))
			return asAdmin(c)
		}},
		{"a view of another place", authz.ReasonStale, func(c *raiseRig) loop.IssueCommand {
			c.plans.edit(func(v *intake.PlanView) { v.Number += 50 })
			return asAdmin(c)
		}},
		{"a fix plan", authz.ReasonStale, func(c *raiseRig) loop.IssueCommand {
			c.plans.edit(func(v *intake.PlanView) { v.Kind = intake.TypeFix })
			return asAdmin(c)
		}},
		{"a plan that does not stand", authz.ReasonStale, func(c *raiseRig) loop.IssueCommand {
			c.plans.mu.Lock()
			c.plans.err = intake.ErrStaleDraft
			c.plans.mu.Unlock()
			return asAdmin(c)
		}},
		{"a closed issue", authz.ReasonStale, func(c *raiseRig) loop.IssueCommand {
			if err := c.fg.SetIssueState(c.t.Context(), c.repo, c.issue.Number, forge.IssueClosed); err != nil {
				c.t.Fatal(err)
			}
			return asAdmin(c)
		}},
	}
	return tests
}

func TestRaise_Denials(t *testing.T) { // PIP-15, SEC-10, NFR-5, SEC-11
	t.Parallel()
	for _, tt := range raiseDenialCases() {
		t.Run(tt.name, func(t *testing.T) {
			t.Parallel()
			r := newRig(t)
			c := newRaiseRig(t, r)
			c.stuckAt(32)
			cmd := tt.setup(c)
			capBefore, vBefore := c.capState()
			rowBefore, hadRow := r.rowRaw("f:" + r.issue.NodeID)
			grants, denials := c.grants(), c.denialsFor(tt.want)
			err := c.handle(cmd)
			var de *authz.DeniedError
			if !errors.As(err, &de) || de.Reason != tt.want {
				t.Fatalf("error = %v, want a denial as %s", err, tt.want)
			}
			if n := c.denialsFor(tt.want); n != denials+1 {
				t.Errorf("%d audited %s denials, want %d", n, tt.want, denials+1)
			}
			capAfter, vAfter := c.capState()
			if diff := cmp.Diff(capBefore, capAfter); diff != "" || vAfter != vBefore {
				t.Errorf("a denied raise changed the cap row (-before +after):\n%s", diff)
			}
			if row, ok := r.rowRaw("f:" + r.issue.NodeID); ok != hadRow || !bytes.Equal(row.Payload, rowBefore.Payload) {
				t.Error("a denied raise changed the feature row")
			}
			if c.grants() != grants {
				t.Error("a denied raise was granted")
			}
		})
	}
}

// raiseCap raises the cap row directly, for a test that needs the suite at a higher limit.
func (c *raiseRig) raiseCap() {
	c.t.Helper()
	err := c.st.Tx(c.t.Context(), func(ctx context.Context, tx store.Txn) error {
		cur, held, gerr := suitecap.Get(ctx, tx, c.suite)
		if gerr != nil {
			return gerr
		}
		next, rerr := cur.Raised("d", 1, c.now())
		if rerr != nil {
			return rerr
		}
		return suitecap.Put(ctx, tx, c.suite, next, held)
	})
	if err != nil {
		c.t.Fatal(err)
	}
}

func TestRaise_ConfigFailuresAreRetryable(t *testing.T) { // SEC-10
	t.Parallel()
	otherForge := func(c *raiseRig) *install.Config {
		c.t.Helper()
		data, err := os.ReadFile("../install/testdata/valid.yaml")
		if err != nil {
			c.t.Fatal(err)
		}
		const line = `installation: { id: "inst-1", forge: github }`
		doc := string(data)
		if strings.Count(doc, line) != 1 {
			c.t.Fatalf("the install fixture changed: %q", line)
		}
		cfg, err := install.Parse([]byte(strings.Replace(doc, line, `installation: { id: "`+clearInstallID+`", forge: github }`, 1)))
		if err != nil {
			c.t.Fatal(err)
		}
		return cfg
	}
	for name, set := range map[string]func(c *raiseRig){
		"unreadable":      func(c *raiseRig) { c.src.set(nil, errors.New("the config store is down")) },
		"nil":             func(c *raiseRig) { c.src.set(nil, nil) },
		"another install": func(c *raiseRig) { c.src.set(clearConfig(c.t, clearInstallR2, "inst-other", c.admin.ID), nil) },
		"another forge":   func(c *raiseRig) { c.src.set(otherForge(c), nil) },
		"an empty config": func(c *raiseRig) { c.src.set(&install.Config{}, nil) },
	} {
		t.Run(name, func(t *testing.T) {
			t.Parallel()
			r := newRig(t)
			c := newRaiseRig(t, r)
			r.stuckAt(32)
			cmd := c.command(c.admin, c.liveRev(32), false)
			set(c)
			capBefore, vBefore := c.capState()
			grants := c.grants()
			if _, err := c.raiser.HandleIssueCommand(t.Context(), cmd); err == nil {
				t.Fatal("a raise went ahead on a config that is not this installation's")
			}
			capAfter, vAfter := c.capState()
			if diff := cmp.Diff(capBefore, capAfter); diff != "" || vAfter != vBefore || capAfter.Limit != 32 {
				t.Errorf("the cap row changed (-before +after):\n%s", diff)
			}
			if c.grants() != grants {
				t.Error("a raise was granted")
			}
		})
	}
}

func TestRaise_ConcurrentFirstRaisesCommitOnce(t *testing.T) { // PIP-15, NFR-5
	t.Parallel()
	r := newRig(t)
	c := newRaiseRig(t, r)
	r.stuckAt(32)
	const n = 4
	fns := make([]func(context.Context, store.Txn) error, n)
	for i := range n {
		fn, err := c.raiser.HandleIssueCommand(t.Context(), c.command(c.admin, c.liveRev(32), false))
		if err != nil {
			t.Fatal(err)
		}
		fns[i] = fn
	}
	errs := make([]error, n)
	var wg sync.WaitGroup
	for i := range n {
		wg.Add(1)
		go func() {
			defer wg.Done()
			errs[i] = c.st.Tx(t.Context(), fns[i])
		}()
	}
	wg.Wait()
	ok := 0
	for _, err := range errs {
		switch {
		case err == nil:
			ok++
		case errors.Is(err, authz.ErrDenied), errors.Is(err, store.ErrConflict):
		default:
			t.Errorf("unexpected error: %v", err)
		}
	}
	st, v := c.capState()
	if ok != 1 || st.Limit != 48 || len(st.Raises) != 1 || v != 1 || c.grants() != 1 {
		t.Errorf("%d raises committed, limit %d, %d raises, version %d, %d grants; want exactly one of each", ok, st.Limit, len(st.Raises), v, c.grants())
	}
}

var raiseCommand = regexp.MustCompile("(?m)^/lightsout raise-suite-cap ([0-9a-f]{64})$")

func TestRaise_ThroughRouter(t *testing.T) { // PIP-15, SEC-10, SEC-6
	t.Parallel()
	r := newRig(t)
	c := newRaiseRig(t, r)
	r.mergeAll()
	r.stuckAt(32)
	r.mustReread() // the capped receipt carries the command
	log := slog.New(slog.NewJSONHandler(r.logs, &slog.HandlerOptions{Level: slog.LevelDebug}))
	routerAuthz, err := authz.New(authz.Config{Forge: fake.ForgeName, InstallID: clearInstallID}, noRoles{}, r.audit, r.now)
	if err != nil {
		t.Fatal(err)
	}
	router, err := loop.NewRouter(loop.RouterDeps{
		Authz: routerAuthz, Reader: r.fg, Now: r.now, Logger: log, IssueVerbs: c.raiser.IssueVerbs(), Fence: haltFence{r.halt},
	}, loop.RouterConfig{Forge: fake.ForgeName, PerPrincipal: loop.Limit{Burst: 1000, Every: time.Second}, PerRepo: loop.Limit{Burst: 1000, Every: time.Second}})
	if err != nil {
		t.Fatal(err)
	}
	vs := c.raiser.IssueVerbs()
	if len(vs) != 1 || vs[0].Name != acceptance.VerbRaiseSuiteCap || vs[0].Operation != authz.OpRaiseSuiteCap || vs[0].Control || vs[0].Handler == nil {
		t.Fatalf("verbs = %+v, want one non-control verb", vs)
	}
	var rev string
	for _, cm := range r.comments() {
		if m := raiseCommand.FindStringSubmatch(cm.Body); m != nil {
			rev = m[1]
		}
	}
	if rev != c.liveRev(32) {
		t.Fatalf("the receipt names revision %q, want %q", rev, c.liveRev(32))
	}
	say := func(author forge.Actor) (func(context.Context, store.Txn) error, error) {
		t.Helper()
		cm, aerr := r.fg.AddComment(t.Context(), r.repo, r.issue.Number, author, "/lightsout raise-suite-cap "+rev)
		if aerr != nil {
			t.Fatal(aerr)
		}
		fn, _, rerr := router.Route(t.Context(), cm, string(r.repo), "work-"+cm.ID)
		return fn, rerr
	}
	// A member is denied by the handler's own authorization.
	fn, err := say(c.member)
	if err != nil || fn == nil {
		t.Fatalf("member command: %v", err)
	}
	if err = c.st.Tx(t.Context(), fn); err == nil || c.denialsFor(authz.ReasonNoRole) != 1 {
		t.Fatalf("member raise: %v with %d no-role denials, want a refusal and one audited denial", err, c.denialsFor(authz.ReasonNoRole))
	}
	if st, _ := c.capState(); st.Limit != 32 {
		t.Fatalf("limit = %d after a member's command", st.Limit)
	}
	// While halted the admin's command is deferred before any handler ran.
	r.halt.halted.Store(true)
	fn, err = say(c.admin)
	var re *loop.RetryError
	if fn != nil || !errors.As(err, &re) || !re.Deferred {
		t.Fatalf("halted: fn %v, err %v, want a deferral", fn != nil, err)
	}
	if st, _ := c.capState(); st.Limit != 32 || c.grants() != 0 {
		t.Fatalf("a halted installation raised a limit: %+v, %d grants", st, c.grants())
	}
	r.halt.halted.Store(false)
	if fn, err = say(c.admin); err != nil || fn == nil {
		t.Fatalf("admin command: %v", err)
	}
	if err = c.st.Tx(t.Context(), fn); err != nil {
		t.Fatalf("admin raise: %v", err)
	}
	if st, _ := c.capState(); st.Limit != 48 || c.grants() != 1 {
		t.Errorf("cap = %+v, %d grants, want 48 and one grant", st, c.grants())
	}
}

func TestNewRaiser_RequiresItsDeps(t *testing.T) { // PIP-15
	t.Parallel()
	r := newRig(t)
	c := newClearRig(t, r)
	good := raiseDeps(r, c)
	for name, mut := range map[string]func(*acceptance.RaiseDeps, *acceptance.RaiseConfig){
		"store":       func(d *acceptance.RaiseDeps, _ *acceptance.RaiseConfig) { d.Store = nil },
		"plans":       func(d *acceptance.RaiseDeps, _ *acceptance.RaiseConfig) { d.Plans = nil },
		"install":     func(d *acceptance.RaiseDeps, _ *acceptance.RaiseConfig) { d.Install = nil },
		"denials":     func(d *acceptance.RaiseDeps, _ *acceptance.RaiseConfig) { d.Denials = nil },
		"repos":       func(d *acceptance.RaiseDeps, _ *acceptance.RaiseConfig) { d.Repos = nil },
		"clock":       func(d *acceptance.RaiseDeps, _ *acceptance.RaiseConfig) { d.Clock = nil },
		"holdouts":    func(d *acceptance.RaiseDeps, _ *acceptance.RaiseConfig) { d.Holdouts = nil },
		"credentials": func(d *acceptance.RaiseDeps, _ *acceptance.RaiseConfig) { d.Credentials = nil },
		"forge":       func(_ *acceptance.RaiseDeps, c *acceptance.RaiseConfig) { c.Forge = "" },
		"install ID":  func(_ *acceptance.RaiseDeps, c *acceptance.RaiseConfig) { c.InstallID = "" },
		"build":       func(_ *acceptance.RaiseDeps, c *acceptance.RaiseConfig) { c.BuildVersion = "" },
	} {
		d, cf := good, raiseConfig
		mut(&d, &cf)
		if _, err := acceptance.NewRaiser(d, cf); err == nil {
			t.Errorf("%s: NewRaiser accepted a missing or bad value", name)
		}
	}
	if _, err := acceptance.NewRaiser(good, raiseConfig); err != nil {
		t.Fatal(err)
	}
}

// haltFence adapts the rig's halt flag to the router's fence.
type haltFence struct{ h *fakeHalt }

func (f haltFence) Halted(ctx context.Context, _ store.Txn) (bool, error) { return f.h.HaltedNow(ctx) }

func (f haltFence) HaltedNow(ctx context.Context) (bool, error) { return f.h.HaltedNow(ctx) }
