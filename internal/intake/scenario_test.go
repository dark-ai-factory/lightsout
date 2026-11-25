// Copyright 2026 The Lightsout Authors
// SPDX-License-Identifier: Apache-2.0

package intake_test

import (
	"context"
	"errors"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/elliott-davis/lightsout/internal/authz"
	"github.com/elliott-davis/lightsout/internal/forge"
	"github.com/elliott-davis/lightsout/internal/intake"
	"github.com/elliott-davis/lightsout/internal/specplan"
	"github.com/elliott-davis/lightsout/internal/store"
)

func TestScenarios_RequestedOnlyAfterClassification(t *testing.T) { // INT-4, INT-3
	t.Parallel()
	r := newRig(t)
	i := r.opened(r.alice, "Add a widget", "please")
	rev := r.propose(i)
	r.settleAll(i)
	if r.sw.calls() != 0 || r.stateOf(i) != "proposed" {
		t.Fatalf("scenarios were requested before the confirmation: %d, state %s", r.sw.calls(), r.stateOf(i))
	}
	r.say(i, r.alice, confirmText(rev))
	r.settleAll(i)
	if r.stateOf(i) != "scenarios" || r.sw.calls() != 1 {
		t.Fatalf("state %s, requests %d", r.stateOf(i), r.sw.calls())
	}
	req, _ := r.sw.last(i.NodeID)
	row, _ := r.mustRow(i)
	if req.ClassificationRevision != row.ApprovedRevision || req.NodeID != i.NodeID || req.Number != i.Number || req.Round != 1 {
		t.Errorf("request = %+v", req)
	}
	// Another pass asks nothing again.
	r.settleAll(i)
	if r.sw.calls() != 1 {
		t.Errorf("%d requests after more passes, want 1", r.sw.calls())
	}
	// A classification that does not match the approved revision moves nothing: the revision is not the grant's.
	if lbl := r.labels(i); !has(lbl, "lightsout:intake-scenarios") {
		t.Errorf("labels = %v", lbl)
	}
}

func TestScenarios_ApproveExactRevision(t *testing.T) { // INT-4
	t.Parallel()
	r := newRig(t)
	i, rev := r.featureProposed()
	row, st := r.mustRow(i)
	if st.State != "scenarios-proposed" || row.CurrentRevision != rev {
		t.Fatalf("state %s, current %q, want scenarios-proposed at %s", st.State, row.CurrentRevision, rev)
	}
	cs := r.factoryComments(i)
	var receipt string
	for _, c := range cs {
		if contains(c.Body, "scenario proposal") {
			receipt = c.Body
		}
	}
	for _, want := range []string{verbApprove + rev, verbReject + rev, "Toggle the theme", "post your reasons"} {
		if !contains(receipt, want) {
			t.Errorf("the receipt lacks %q:\n%s", want, receipt)
		}
	}
	// A revision that is not the proposal's is denied.
	wrong := strings.Repeat("a", 64)
	denials := r.mark()
	r.say(i, r.alice, verbApprove+wrong)
	r.wantDeniedSince("a wrong revision", denials, "stale")
	r.say(i, r.alice, verbApprove+rev)
	r.settleAll(i)
	row, st = r.mustRow(i)
	sc := r.scen(i)
	if st.State != "planning" || sc.Approved == nil || sc.Approved.Revision != rev || !sc.EverApproved || sc.Proposed != nil {
		t.Fatalf("state %s, scenarios %+v", st.State, sc)
	}
	if row.ApprovedRevision == "" || row.ApprovedRevision == rev || row.CurrentRevision != "" {
		t.Errorf("the row keeps the classification as approved: %+v", row)
	}
	if r.grants() != 2 || len(sc.Approved.IDs) != 2 {
		t.Errorf("grants %d, ids %v", r.grants(), sc.Approved.IDs)
	}
	f := r.feat(i)
	if f.State != "planning" || f.Round != 1 || f.Seq != 0 || f.ScenarioRevision != rev || f.Kind != "feature" {
		t.Errorf("feature row = %+v", f)
	}
	if r.pw.calls() != 1 {
		t.Errorf("%d plan requests, want 1", r.pw.calls())
	}
	ts := r.transitions(i.NodeID)
	last := ts[len(ts)-1]
	if last.Target != "planning" || last.Attrs["basis"] != "scenarios-approved" {
		t.Errorf("last transition = %s %v", last.Target, last.Attrs)
	}
}

func TestScenarios_RejectReturnsToRefinementWithComment(t *testing.T) { // INT-4
	t.Parallel()
	r := newRig(t)
	i, rev := r.featureProposed()
	before := r.ref.calls()
	r.say(i, r.alice, "The toggle must also work on mobile.")
	r.tick()
	r.say(i, r.alice, verbReject+rev)
	row, st := r.mustRow(i)
	sc := r.scen(i)
	if st.State != "refining" || row.ApprovedRevision != "" || row.CurrentRevision != "" {
		t.Fatalf("state %s, approved %q, current %q", st.State, row.ApprovedRevision, row.CurrentRevision)
	}
	if sc.LastRejection == nil || sc.LastRejection.Text != "The toggle must also work on mobile." || sc.LastRejection.Revision != rev ||
		len(sc.LastRejection.Comments) != 1 || sc.Approved != nil {
		t.Fatalf("scenarios = %+v", sc)
	}
	// The audit record is from the same transaction: a granted decision and the transition to refining.
	ts := r.transitions(i.NodeID)
	last := ts[len(ts)-1]
	if last.Target != "refining" || last.Attrs["basis"] != "scenarios-rejected" || last.Attrs["revision"] != rev {
		t.Errorf("last transition = %s %v", last.Target, last.Attrs)
	}
	r.settleAll(i)
	if r.ref.calls() != before+1 {
		t.Fatalf("%d refinement requests, want one more", r.ref.calls()-before)
	}
	r.ref.mu.Lock()
	req := r.ref.reqs[len(r.ref.reqs)-1]
	r.ref.mu.Unlock()
	if req.ScenarioRejection == nil || req.ScenarioRejection.Text != "The toggle must also work on mobile." || req.ScenarioRejection.Revision != rev {
		t.Errorf("the refinement request carries %+v", req.ScenarioRejection)
	}
	if _, _, ok := r.featureRow(i.NodeID); ok {
		if f := r.feat(i); f.State == "planning" || f.State == "planned" {
			t.Errorf("a feature row is %s after a rejection", f.State)
		}
	}
	// The decision receipt counts the comments recorded.
	found := false
	for _, c := range r.factoryComments(i) {
		if contains(c.Body, "Reasons recorded: 1 comments") && contains(c.Body, "reject-scenarios") {
			found = true
		}
	}
	if !found {
		t.Error("no decision receipt that names the reasons recorded")
	}
}

func TestScenarios_RejectCommentAfterReceiptDoesNotStaleCommand(t *testing.T) { // INT-4
	t.Parallel()
	r := newRig(t)
	i, rev := r.featureProposed()
	// The ideator's reasons arrive after the receipt; the command is posted but not yet handled when the issue is read.
	r.say(i, r.alice, "Reason one.")
	r.tick()
	r.say(i, r.alice, "Reason two.")
	r.tick()
	r.say(i, r.alice, verbReject+rev)
	if r.grants() != 2 || r.stateOf(i) != "refining" {
		t.Fatalf("grants %d, state %s: the reasons made the command stale", r.grants(), r.stateOf(i))
	}
	if got := r.scen(i).LastRejection.Text; got != "Reason one.\n\nReason two." {
		t.Errorf("text = %q", got)
	}
	// The same holds for an approval after comments.
	r2 := newRig(t)
	i2, rev2 := r2.featureProposed()
	r2.say(i2, r2.alice, "Looks fine, one thought.")
	r2.tick()
	r2.say(i2, r2.alice, verbApprove+rev2)
	if r2.stateOf(i2) != "planning" {
		t.Errorf("state %s after an approval that follows a comment", r2.stateOf(i2))
	}
}

func TestScenarios_RejectReasonAttribution(t *testing.T) { // INT-4
	t.Parallel()
	r := newRig(t)
	i := r.featureAtScenarios()
	r.say(i, r.alice, "before the receipt")
	r.tick()
	rev := r.proposeScenarios(i)
	r.say(i, r.alice, "kept reason")
	r.tick()
	r.say(i, r.bob, "not the ideator")
	r.tick()
	edited := r.say(i, r.alice, "edited reason")
	if err := r.fg.EditComment(t.Context(), edited.Repo, edited.ID, "edited reason, changed"); err != nil {
		t.Fatal(err)
	}
	r.tick()
	viaApp := r.say(i, r.alice, "through an app")
	if err := r.fg.SetCommentViaApp(t.Context(), viaApp.Repo, viaApp.ID, "app-1"); err != nil {
		t.Fatal(err)
	}
	r.tick()
	r.say(i, r.alice, "another kept reason")
	r.tick()
	cmd, err := r.fg.AddComment(t.Context(), i.Repo, i.Number, r.alice, verbReject+rev)
	if err != nil {
		t.Fatal(err)
	}
	r.tick()
	if _, err = r.fg.AddComment(t.Context(), i.Repo, i.Number, r.alice, "after the command"); err != nil {
		t.Fatal(err)
	}
	r.deliverComment(cmd)
	sc := r.scen(i)
	if r.stateOf(i) != "refining" || sc.LastRejection == nil {
		t.Fatalf("state %s, rejection %+v", r.stateOf(i), sc.LastRejection)
	}
	rej := sc.LastRejection
	if rej.Text != "kept reason\n\nanother kept reason" || len(rej.Comments) != 2 || rej.ExcludedEdited != 1 {
		t.Errorf("rejection = %+v", rej)
	}
	for _, c := range rej.Comments {
		if len(c.SHA256) != 64 || c.ContentVersion == "" || c.ID == "" {
			t.Errorf("comment record %+v", c)
		}
	}
	if rej.Ident.Number != i.Number {
		t.Errorf("ident = %+v", rej.Ident)
	}
}

func TestScenarios_RejectReasonBounded(t *testing.T) { // INT-4, SEC-1
	t.Parallel()
	r := newRig(t)
	i, rev := r.featureProposed()
	r.say(i, r.alice, strings.Repeat("é", 6000)) // 12000 bytes
	r.tick()
	r.say(i, r.alice, verbReject+rev)
	rej := r.scen(i).LastRejection
	if rej == nil || !rej.Truncated || len(rej.Text) > 8<<10 || len(rej.Text)%2 != 0 || len(rej.Comments) != 1 {
		t.Fatalf("rejection = %d bytes, %+v", len(rej.Text), rej)
	}
	// Whole comments only: a second one that does not fit is left out.
	r2 := newRig(t)
	i2, rev2 := r2.featureProposed()
	r2.say(i2, r2.alice, strings.Repeat("a", 5000))
	r2.tick()
	r2.say(i2, r2.alice, strings.Repeat("b", 5000))
	r2.tick()
	r2.say(i2, r2.alice, verbReject+rev2)
	rej = r2.scen(i2).LastRejection
	if len(rej.Comments) != 1 || rej.Truncated || len(rej.Text) != 5000 {
		t.Errorf("rejection = %d bytes, %+v", len(rej.Text), rej)
	}
}

func TestScenarios_RejectReasonClearedOnTransfer(t *testing.T) { // INT-4, SEC-11
	t.Parallel()
	r := newRig(t)
	i, rev := r.featureProposed()
	r.say(i, r.alice, "a private worry")
	r.tick()
	r.say(i, r.alice, verbReject+rev)
	if r.scen(i).LastRejection == nil {
		t.Fatal("no rejection recorded")
	}
	moved, err := r.fg.TransferIssue(t.Context(), r.repo, i.Number, r.repo2)
	if err != nil {
		t.Fatal(err)
	}
	r.deliver(moved)
	r.deliver(moved)
	sc := r.scen(moved)
	if sc.LastRejection != nil || sc.EverApproved || sc.Approved != nil {
		t.Errorf("scenarios after a transfer = %+v", sc)
	}
	r.ref.mu.Lock()
	for _, q := range r.ref.reqs {
		if q.NodeID == moved.NodeID && q.Repo == moved.Repo && q.ScenarioRejection != nil {
			t.Errorf("a request after the transfer carries the old rejection: %+v", q.ScenarioRejection)
		}
	}
	r.ref.mu.Unlock()
}

func TestScenarios_TitleRevertBeforeApprovalStale(t *testing.T) { // INT-4
	t.Parallel()
	r := newRig(t)
	i, rev := r.featureProposed()
	c, err := r.fg.AddComment(t.Context(), i.Repo, i.Number, r.alice, verbApprove+rev)
	if err != nil {
		t.Fatal(err)
	}
	if err = r.fg.EditIssueTitle(t.Context(), i.Repo, i.Number, "Another title"); err != nil {
		t.Fatal(err)
	}
	if err = r.fg.EditIssueTitle(t.Context(), i.Repo, i.Number, i.Title); err != nil {
		t.Fatal(err)
	}
	denials := r.mark()
	r.deliverComment(c)
	r.wantDeniedSince("an edit that was reverted", denials, "stale")
	if got := r.stateOf(i); got == "planning" {
		t.Errorf("state = %s", got)
	}
}

func TestScenarios_ForgedStaleReplayedApprovalDenied(t *testing.T) { // SEC-10, SEC-11
	t.Parallel()
	t.Run("an old revision", func(t *testing.T) {
		t.Parallel()
		r := newRig(t)
		i, rev := r.featureProposed()
		if err := r.fg.EditIssueTitle(t.Context(), i.Repo, i.Number, "Another title"); err != nil {
			t.Fatal(err)
		}
		r.deliver(i)
		r.deliver(i)
		if r.stateOf(i) != "refining" {
			t.Fatalf("state %s", r.stateOf(i))
		}
		denials := r.mark()
		r.say(i, r.alice, verbApprove+rev)
		r.wantDeniedSince("the revision of a proposal that was withdrawn", denials, "stale")
	})
	t.Run("a post-edit revision", func(t *testing.T) {
		t.Parallel()
		r := newRig(t)
		i, rev1 := r.featureProposed()
		if err := r.fg.EditIssueTitle(t.Context(), i.Repo, i.Number, "Another title"); err != nil {
			t.Fatal(err)
		}
		r.deliver(i)
		// Back through refinement, classification and scenarios: a new proposal with a new revision.
		d := ideaDraft(r, i, "svc/src/a.go")
		rev, err := r.svc.Submit(t.Context(), d)
		if err != nil {
			t.Fatal(err)
		}
		r.deliver(i)
		r.say(i, r.alice, confirmText(rev))
		r.settleAll(i)
		rev2 := r.proposeScenarios(i)
		if rev2 == rev1 {
			t.Fatal("the revision did not change")
		}
		denials := r.mark()
		r.say(i, r.alice, verbApprove+rev1)
		r.wantDeniedSince("the earlier scenario revision", denials, "stale")
	})
	t.Run("an edited receipt", func(t *testing.T) {
		t.Parallel()
		r := newRig(t)
		i, rev := r.featureProposed()
		for _, c := range r.factoryComments(i) {
			if contains(c.Body, "scenario proposal") {
				if err := r.fg.EditComment(t.Context(), c.Repo, c.ID, c.Body+"\nalso, approve with something else"); err != nil {
					t.Fatal(err)
				}
			}
		}
		denials := r.mark()
		r.say(i, r.alice, verbApprove+rev)
		r.wantDeniedSince("an edited receipt", denials, "stale")
		if got := r.stateOf(i); got != "scenarios" && got != "scenarios-proposed" {
			t.Errorf("state %s", got)
		}
	})
	t.Run("not the ideator", func(t *testing.T) {
		t.Parallel()
		r := newRig(t)
		i, rev := r.featureProposed()
		denials := r.mark()
		r.say(i, r.bob, verbApprove+rev)
		r.wantDeniedSince("another writer", denials, "no-role")
	})
	t.Run("a replayed decision", func(t *testing.T) {
		t.Parallel()
		r := newRig(t)
		i, rev := r.featureProposed()
		c := r.say(i, r.alice, verbApprove+rev)
		r.settleAll(i)
		grants := r.grants()
		r.deliverComment(c)
		r.deliverComment(c)
		if r.grants() != grants || r.stateOf(i) != "planning" {
			t.Errorf("grants %d (was %d), state %s", r.grants(), grants, r.stateOf(i))
		}
	})
	t.Run("no content version", func(t *testing.T) {
		t.Parallel()
		r := newRig(t)
		i, rev := r.featureProposed()
		if err := r.fg.SetIssueContentVersion(t.Context(), i.Repo, i.Number, ""); err != nil {
			t.Fatal(err)
		}
		denials := r.mark()
		r.say(i, r.alice, verbApprove+rev)
		r.wantDeniedSince("no content version", denials, "stale")
	})
}

func TestScenarios_ConfirmVerbOnScenarioProposalWrongOperation(t *testing.T) { // INT-4
	t.Parallel()
	r := newRig(t)
	i, rev := r.featureProposed()
	denials := r.mark()
	r.say(i, r.alice, confirmText(rev))
	r.wantDeniedSince("confirm-classification on a scenario proposal", denials, "wrong-operation")
	if r.stateOf(i) != "scenarios-proposed" {
		t.Errorf("state %s", r.stateOf(i))
	}
	// And a scenario command on a classification proposal.
	r2 := newRig(t)
	i2 := r2.opened(r2.alice, "Add a widget", "please")
	prop := r2.propose(i2)
	denials = r2.mark()
	r2.say(i2, r2.alice, verbApprove+prop)
	r2.wantDeniedSince("approve-scenarios on a classification proposal", denials, "wrong-operation")
}

func TestScenarios_ForgedRequestKeyStale(t *testing.T) {
	t.Parallel()
	r := newRig(t)
	i := r.featureAtScenarios()
	other := r.featureOther()
	d := r.scenarioDraft(i)
	for name, key := range map[string]string{
		"another issue's key": func() string { q, _ := r.sw.last(other.NodeID); return q.Key }(),
		"a made-up key":       "intake-scenarios/deadbeef",
	} {
		dd := d
		dd.RequestKey = key
		if _, err := r.svc.SubmitScenarios(t.Context(), dd); !errors.Is(err, intake.ErrStaleDraft) {
			t.Errorf("%s: err = %v", name, err)
		}
	}
	if _, err := r.svc.SubmitScenarios(t.Context(), d); err != nil {
		t.Fatal(err)
	}
	// An answered key is stale.
	if _, err := r.svc.SubmitScenarios(t.Context(), d); !errors.Is(err, intake.ErrStaleDraft) {
		t.Errorf("an answered key: err = %v", err)
	}
	// An old round: the receipt is deleted, so the issue asks again under a new key and the old one is stale.
	for _, c := range r.factoryComments(i) {
		if contains(c.Body, "scenario proposal") {
			if err := r.fg.DeleteComment(t.Context(), c.Repo, c.ID); err != nil {
				t.Fatal(err)
			}
		}
	}
	r.deliver(i) // posts the receipt
	for _, c := range r.factoryComments(i) {
		if contains(c.Body, "scenario proposal") {
			if err := r.fg.DeleteComment(t.Context(), c.Repo, c.ID); err != nil {
				t.Fatal(err)
			}
		}
	}
	r.deliver(i)
	r.deliver(i)
	if r.stateOf(i) != "scenarios" {
		t.Fatalf("state %s, want a new round of scenarios", r.stateOf(i))
	}
	if _, err := r.svc.SubmitScenarios(t.Context(), d); !errors.Is(err, intake.ErrStaleDraft) {
		t.Errorf("an old round: err = %v", err)
	}
	if _, err := r.svc.SubmitScenarios(t.Context(), r.scenarioDraft(i)); err != nil {
		t.Errorf("the new round's key: %v", err)
	}
}

// featureOther opens a second feature issue at the scenarios state.
func (r *rig) featureOther() forge.Issue {
	r.t.Helper()
	i := r.opened(r.bob, "Another widget", "please")
	rev := r.propose(i)
	r.say(i, r.bob, confirmText(rev))
	r.settleAll(i)
	return i
}

func TestScenarios_TaskAndFixSkipScenarios(t *testing.T) { // INT-4
	t.Parallel()
	for _, typ := range []string{intake.TypeTask, intake.TypeFix} {
		r := newRig(t)
		i := r.unflaggedPlanning(typ)
		if n := r.sw.callsOfKind(intake.ScenarioKindFeature); n != 0 {
			t.Errorf("%s: scenarios were requested", typ)
		}
		f := r.feat(i)
		if f.State != "planning" || f.Key != specplan.IssueKey(i.Number) || f.Kind != typ || f.ScenarioRevision != "" {
			t.Errorf("%s: feature row = %+v", typ, f)
		}
		if r.pw.calls() != 1 {
			t.Errorf("%s: %d plan requests", typ, r.pw.calls())
		}
		ts := r.transitions(i.NodeID)
		wantBasis := "plan-requested"
		if typ == intake.TypeFix {
			wantBasis = "fix-recorded"
		}
		if got := ts[len(ts)-1]; got.Target != "planning" || got.Attrs["basis"] != wantBasis {
			t.Errorf("%s: last transition %s %v", typ, got.Target, got.Attrs)
		}
	}
}

func TestScenarios_NoLayerInDraft(t *testing.T) { // INT-21
	t.Parallel()
	r := newRig(t)
	i := r.featureAtScenarios()
	d := r.scenarioDraft(i)
	// The draft type has no layer field; a draft that is decoded from JSON with one is rejected before it gets here.
	if _, err := specplan.DecodeScenarios([]byte(`[{"id":"a","title":"t","layer":"e2e","given":["g"],"when":["w"],"then":["t"]}]`)); err == nil {
		t.Error("a layer was accepted")
	}
	// The receipt shows given, when and then, and never a layer.
	if _, err := r.svc.SubmitScenarios(t.Context(), d); err != nil {
		t.Fatal(err)
	}
	r.deliver(i)
	for _, c := range r.factoryComments(i) {
		if contains(c.Body, "scenario proposal") && contains(strings.ToLower(c.Body), "layer") {
			t.Errorf("the receipt names a layer:\n%s", c.Body)
		}
	}
	// A draft of invalid scenarios is invalid.
	bad := r.scenarioDraft(i)
	bad.Scenarios[0].Given = nil
	if _, err := r.svc.SubmitScenarios(t.Context(), bad); !errors.Is(err, intake.ErrInvalidDraft) {
		t.Errorf("err = %v", err)
	}
}

func TestScenarios_ReceiptEscapedAndBounded(t *testing.T) { // SEC-1
	t.Parallel()
	r := newRig(t)
	i := r.featureAtScenarios()
	d := r.scenarioDraft(i)
	d.Scenarios[0].Title = "@everyone <script>x</script>"
	d.Scenarios[0].Given = []string{"[click](http://evil.example) @octocat"}
	if _, err := r.svc.SubmitScenarios(t.Context(), d); err != nil {
		t.Fatal(err)
	}
	r.deliver(i)
	for _, c := range r.factoryComments(i) {
		if !contains(c.Body, "scenario proposal") {
			continue
		}
		for _, raw := range []string{"@everyone", "<script>", "](http://", "@octocat"} {
			if contains(c.Body, raw) {
				t.Errorf("the receipt contains %q unescaped", raw)
			}
		}
	}
	// A receipt that would not fit a comment is not cut: the draft is invalid.
	r2 := newRig(t)
	i2 := r2.featureAtScenarios()
	big := r2.scenarioDraft(i2)
	big.Scenarios = nil
	for k := range 32 {
		line := strings.Repeat("<", 400) // escapes to several bytes each
		big.Scenarios = append(big.Scenarios, specplan.Scenario{
			ID: "s" + string(rune('a'+k%26)) + string(rune('a'+k/26)), Title: "t",
			Given: []string{line, line, line}, When: []string{line, line, line}, Then: []string{line, line, line},
		})
	}
	if _, err := r2.svc.SubmitScenarios(t.Context(), big); !errors.Is(err, intake.ErrInvalidDraft) {
		t.Errorf("an oversized receipt: err = %v", err)
	}
}

func TestScenarios_TamperedReceiptSendsBackWithNewRound(t *testing.T) { // SEC-11
	t.Parallel()
	r := newRig(t)
	i, _ := r.featureProposed()
	round := r.scen(i).Round
	for _, c := range r.factoryComments(i) {
		if contains(c.Body, "scenario proposal") {
			if err := r.fg.DeleteComment(t.Context(), c.Repo, c.ID); err != nil {
				t.Fatal(err)
			}
		}
	}
	r.deliver(i)
	if got := r.stateOf(i); got != "scenarios" {
		t.Fatalf("state = %s", got)
	}
	if got := r.scen(i).Round; got != round+1 {
		t.Errorf("round %d, want %d", got, round+1)
	}
	ts := r.transitions(i.NodeID)
	found := false
	for _, e := range ts {
		if e.Attrs["basis"] == "scenarios-tampered" {
			found = true
		}
	}
	if !found {
		t.Error("no scenarios-tampered transition")
	}
	if r.sw.calls() != 2 {
		t.Errorf("%d scenario requests, want a new one", r.sw.calls())
	}
}

// A scenario approval races re-reads that write the same node's rows. Every operation finishes (the ones that lose a race
// run again), exactly one approval is granted, and the issue row and the feature row agree: never a partial write.
func TestScenarios_ApprovalRacesReread(t *testing.T) { //nolint:gocognit // one scenario run on each store // INT-4, NFR-5
	t.Parallel()
	for _, kind := range []string{"mem", "pg"} {
		t.Run(kind, func(t *testing.T) {
			t.Parallel()
			mk := memStore
			if kind == "pg" {
				base := needPG(t)
				mk = func(t *testing.T, clock func() time.Time) store.Store {
					t.Helper()
					return openPG(t, base, clock)
				}
			}
			r := newRig(t, func(o *rigOpts) { o.mk = mk })
			i, rev := r.featureProposed()
			grants := r.grants()
			var comments []forge.Comment
			for range 4 {
				c, err := r.fg.AddComment(t.Context(), i.Repo, i.Number, r.alice, verbApprove+rev)
				if err != nil {
					t.Fatal(err)
				}
				comments = append(comments, c)
			}
			var wg sync.WaitGroup
			var mu sync.Mutex
			failed := 0
			run := func(op func(n *int) error) {
				wg.Go(func() {
					n := 0
					err := op(&n)
					mu.Lock()
					defer mu.Unlock()
					if err != nil && !errors.Is(err, authz.ErrDenied) {
						failed++
						t.Errorf("an operation failed: %v", err)
					}
				})
			}
			for _, c := range comments {
				run(func(n *int) error {
					return retryTx(t, r, n, func() (func(context.Context, store.Txn) error, error) {
						return r.svc.HandleIssueCommand(t.Context(), r.commandFor(c, intake.VerbApproveScenarios, authz.OpApproveScenarios, rev, ""))
					})
				})
			}
			for range 6 {
				run(func(n *int) error {
					return retryTx(t, r, n, func() (func(context.Context, store.Txn) error, error) {
						return r.svc.RereadIssue(t.Context(), i.Repo, i.Number)
					})
				})
			}
			wg.Wait()
			if failed != 0 {
				t.FailNow()
			}
			if r.grants() != grants+1 {
				t.Fatalf("grants %d, want %d: exactly one approval", r.grants(), grants+1)
			}
			r.settleAll(i)
			_, st := r.mustRow(i)
			f, ok := r.featureOrNone(i)
			if st.State != "planning" || !ok || f.State != "planning" || f.Round != 1 || f.ScenarioRevision != rev {
				t.Errorf("issue state %s, feature row %+v (found %v): not one consistent outcome", st.State, f, ok)
			}
			if r.pw.calls() != 1 {
				t.Errorf("%d plan requests, want 1", r.pw.calls())
			}
		})
	}
}

func (r *rig) featureOrNone(i forge.Issue) (featRowState, bool) {
	_, st, ok := r.featureRow(i.NodeID)
	return st, ok
}

func TestScenarios_CommandDenied(t *testing.T) { //nolint:gocognit // one table of denied commands for both verbs // SEC-10, SEC-11
	t.Parallel()
	// each case returns the command comment to deliver and the denial reason ("" means conversation: nothing is audited).
	tests := []struct {
		name  string
		setup func(r *rig, i forge.Issue, text string) (forge.Comment, string)
	}{
		{"ideator permission revoked", func(r *rig, i forge.Issue, text string) (forge.Comment, string) {
			c, err := r.fg.AddComment(t.Context(), i.Repo, i.Number, r.alice, text)
			if err != nil {
				t.Fatal(err)
			}
			if err = r.fg.SetRepoPermission(t.Context(), r.repo, r.alice.ID, forge.PermNone); err != nil {
				t.Fatal(err)
			}
			return c, "no-role"
		}},
		{"posted via an app", func(r *rig, i forge.Issue, text string) (forge.Comment, string) {
			c, err := r.fg.AddComment(t.Context(), i.Repo, i.Number, r.alice, text)
			if err != nil {
				t.Fatal(err)
			}
			if err = r.fg.SetCommentViaApp(t.Context(), c.Repo, c.ID, "app-9"); err != nil {
				t.Fatal(err)
			}
			return c, "not-a-person"
		}},
		{"edited after posting", func(r *rig, i forge.Issue, text string) (forge.Comment, string) {
			c, err := r.fg.AddComment(t.Context(), i.Repo, i.Number, r.alice, "Not a command yet.")
			if err != nil {
				t.Fatal(err)
			}
			if err = r.fg.EditComment(t.Context(), c.Repo, c.ID, text); err != nil {
				t.Fatal(err)
			}
			return c, "edited"
		}},
		{"quoted in another comment", func(r *rig, i forge.Issue, text string) (forge.Comment, string) {
			c, err := r.fg.AddComment(t.Context(), i.Repo, i.Number, r.alice, "> "+text)
			if err != nil {
				t.Fatal(err)
			}
			return c, ""
		}},
		{"transfer away and back with an unconsumed decision", func(r *rig, i forge.Issue, text string) (forge.Comment, string) {
			c, err := r.fg.AddComment(t.Context(), i.Repo, i.Number, r.alice, text)
			if err != nil {
				t.Fatal(err)
			}
			away, err := r.fg.TransferIssue(t.Context(), r.repo, i.Number, r.repo2)
			if err != nil {
				t.Fatal(err)
			}
			if _, err = r.fg.TransferIssue(t.Context(), away.Repo, away.Number, r.repo); err != nil {
				t.Fatal(err)
			}
			return c, "stale"
		}},
		{"close racing the decision", func(r *rig, i forge.Issue, text string) (forge.Comment, string) {
			c, err := r.fg.AddComment(t.Context(), i.Repo, i.Number, r.alice, text)
			if err != nil {
				t.Fatal(err)
			}
			if err = r.fg.SetIssueState(t.Context(), i.Repo, i.Number, forge.IssueClosed); err != nil {
				t.Fatal(err)
			}
			return c, "stale"
		}},
	}
	for _, verb := range []string{verbApprove, verbReject} {
		for _, tt := range tests {
			t.Run(strings.TrimSpace(strings.TrimPrefix(verb, "/lightsout "))+"/"+tt.name, func(t *testing.T) {
				t.Parallel()
				r := newRig(t)
				i, rev := r.featureProposed()
				c, reason := tt.setup(r, i, verb+rev)
				m := r.mark()
				r.deliverComment(c)
				if reason != "" {
					r.wantDeniedSince(tt.name, m, reason)
				} else if r.mark() != m {
					t.Errorf("%s: a conversation comment was audited or granted: %v", tt.name, r.denialReasons())
				}
				// The denial asks for a re-read, which then follows the close or the transfer; nothing moves to planning.
				want := map[string]string{"close racing the decision": "withdrawn", "transfer away and back with an unconsumed decision": "refining"}[tt.name]
				if want == "" {
					want = "scenarios-proposed"
				}
				if got := r.stateOf(i); got != want {
					t.Errorf("state = %s, want %s", got, want)
				}
				if _, ok := r.featureOrNone(i); ok {
					t.Error("a feature row was created")
				}
			})
		}
	}
}

func TestScenarios_ReceiptShowsEveryApprovedByte(t *testing.T) { // INT-4, SEC-10
	t.Parallel()
	pad := func(marker string, n int) string {
		return strings.Repeat(`#\@`, (n-len(marker))/3) + marker + strings.Repeat("#", (n-len(marker))%3)
	}
	t.Run("whole", func(t *testing.T) {
		t.Parallel()
		r := newRig(t)
		i := r.featureAtScenarios()
		d := r.scenarioDraft(i)
		d.Scenarios = []specplan.Scenario{{
			ID: "long", Title: pad("TAILTITLE", 200),
			Given: []string{pad("TAILGIVEN", 500)}, When: []string{pad("TAILWHEN", 500)}, Then: []string{pad("TAILTHEN", 500)},
		}}
		if _, err := r.svc.SubmitScenarios(t.Context(), d); err != nil {
			t.Fatal(err)
		}
		r.deliver(i)
		found := false
		for _, c := range r.factoryComments(i) {
			if !contains(c.Body, "scenario proposal") {
				continue
			}
			found = true
			for _, marker := range []string{"TAILTITLE", "TAILGIVEN", "TAILWHEN", "TAILTHEN"} {
				if !contains(c.Body, marker) {
					t.Errorf("the receipt lacks %s", marker)
				}
			}
			if contains(c.Body, "…") {
				t.Error("the receipt carries a cut marker")
			}
		}
		if !found {
			t.Fatal("no receipt")
		}
	})
}

func TestScenarios_OversizedReceiptFailsClosed(t *testing.T) { // INT-4, SEC-10
	t.Parallel()
	r := newRig(t)
	i := r.featureAtScenarios()
	d := r.scenarioDraft(i)
	d.Scenarios = nil
	line := strings.Repeat("#", 500)
	for k := range 32 {
		d.Scenarios = append(d.Scenarios, specplan.Scenario{
			ID: "s" + string(rune('a'+k%26)) + string(rune('a'+k/26)), Title: "t",
			Given: []string{line}, When: []string{line}, Then: []string{line},
		})
	}
	if _, err := r.svc.SubmitScenarios(t.Context(), d); !errors.Is(err, intake.ErrInvalidDraft) {
		t.Fatalf("err = %v, want ErrInvalidDraft", err)
	}
	r.deliver(i)
	for _, c := range r.factoryComments(i) {
		if contains(c.Body, "scenario proposal") {
			t.Error("a receipt was posted")
		}
	}
	if got := r.stateOf(i); got != "scenarios" || r.scen(i).Proposed != nil {
		t.Errorf("state %s, scenarios %+v", got, r.scen(i))
	}
}

func TestScenarios_ApprovalAuditsFeatureRow(t *testing.T) { // INT-4, NFR-4
	t.Parallel()
	r := newRig(t)
	i, _ := r.featurePlanning()
	var recs []map[string]string
	pick := func() {
		recs = recs[:0]
		for _, a := range r.featureTransitions(i.NodeID) {
			if a["basis"] == "scenarios-approved" {
				recs = append(recs, a)
			}
		}
	}
	pick()
	if len(recs) != 1 || recs[0]["from"] != "none" || recs[0]["target"] != "planning" || recs[0]["row"] != "feature" {
		t.Fatalf("records after the first approval = %v", recs)
	}
	// An edit supersedes the row; confirming and approving again records superseded -> planning.
	if err := r.fg.EditIssueTitle(t.Context(), i.Repo, i.Number, "A different idea"); err != nil {
		t.Fatal(err)
	}
	r.settleAll(i)
	if got := r.feat(i).State; got != "superseded" {
		t.Fatalf("feature state %s", got)
	}
	rev, err := r.svc.Submit(t.Context(), ideaDraft(r, i, "svc/src/a.go"))
	if err != nil {
		t.Fatal(err)
	}
	r.deliver(i)
	r.tick()
	r.say(i, r.alice, confirmText(rev))
	r.settleAll(i)
	r.approveAs(i, r.alice, r.proposeScenarios(i))
	pick()
	if len(recs) != 2 || recs[1]["from"] != "superseded" || recs[1]["target"] != "planning" {
		t.Errorf("records after the second approval = %v", recs)
	}
}
