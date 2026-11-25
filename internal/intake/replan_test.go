// Copyright 2026 The Lightsout Authors
// SPDX-License-Identifier: Apache-2.0

package intake_test

import (
	"errors"
	"strconv"
	"strings"
	"testing"

	"github.com/elliott-davis/lightsout/internal/forge"
	"github.com/elliott-davis/lightsout/internal/intake"
	"github.com/elliott-davis/lightsout/internal/shape"
)

func coder(session string) intake.Requester {
	return intake.Requester{Role: intake.RoleCoder, Principal: "coder-1", Session: session}
}

func (r *rig) request(i forge.Issue, who intake.Requester, kind, pr, gate, reason string) error {
	return r.svc.RequestReplan(r.t.Context(), intake.ReplanRequest{FeatureNode: i.NodeID, Requester: who, Kind: kind, PR: pr, GateID: gate, Reason: reason})
}

func TestReplan_LoggedWithRequesterAndReason(t *testing.T) { // INT-15
	t.Parallel()
	r := newRig(t)
	i, rev1 := r.featurePlanned()
	if err := r.request(i, coder("c-9"), intake.ReplanAddWork, "", "", "The store needs a migration first."); err != nil {
		t.Fatal(err)
	}
	f := r.feat(i)
	if f.State != "planning" || f.Round != 2 || len(f.Requests) != 1 || f.Requests[0].Role != "coder" || f.PlanRevision != rev1 {
		t.Fatalf("feature row = %+v", f)
	}
	ts := r.featureTransitions(i.NodeID)
	last := ts[len(ts)-1]
	for k, want := range map[string]string{
		"target": "planning", "basis": "replan-requested", "from": "planned", "requested_by": "coder:coder-1", "requested_session": "c-9",
		"request_kind": "add-work", "reason": "The store needs a migration first.", "revision": rev1,
	} {
		if last[k] != want {
			t.Errorf("audit %s = %q, want %q", k, last[k], want)
		}
	}
	r.settleAll(i)
	req, _ := r.pw.last(i.NodeID)
	if len(req.Requests) != 1 || req.Requests[0].Reason != "The store needs a migration first." || req.PreviousPlanRevision != rev1 || req.SwitchKey != "dark-mode" || req.Round != 2 {
		t.Errorf("plan request = %+v", req)
	}
	// The next plan answers it, and its receipt and audit name the requester and the reason.
	rev2, err := r.submitFeaturePlan(i, "dark-mode")
	if err != nil {
		t.Fatal(err)
	}
	ts = r.featureTransitions(i.NodeID)
	last = ts[len(ts)-1]
	if last["basis"] != "replan" || last["requested_by.0"] != "coder:coder-1" || last["reason.0"] != "The store needs a migration first." || last["previous_revision"] != rev1 {
		t.Errorf("audit = %v", last)
	}
	r.settleAll(i)
	found := false
	for _, c := range r.factoryComments(i) {
		if contains(c.Body, rev2) && contains(c.Body, "Replanned because") && contains(c.Body, "The store needs a migration first.") {
			found = true
		}
	}
	if !found {
		t.Error("the plan receipt does not name the request")
	}
	if got := r.feat(i); got.Replans != 1 || len(got.Requests) != 0 || got.State != "planned" {
		t.Errorf("feature row = %+v", got)
	}
}

func TestReplan_RequestWhileWritingIsNotLost(t *testing.T) { // INT-15
	t.Parallel()
	r := newRig(t, func(o *rigOpts) { o.mutCfg = func(c *intake.Config) { c.Replans = 5 } })
	i, _ := r.featurePlanned()
	r.replan(i, "first note")
	k2 := r.planDraft(i, "dark-mode", featurePlan()) // the draft for the key the writer was asked
	if err := r.request(i, coder("c-2"), intake.ReplanAddWork, "", "", "second note"); err != nil {
		t.Fatal(err)
	}
	before, _, _ := r.featureRow(i.NodeID)
	if _, err := r.svc.SubmitPlan(t.Context(), k2); !errors.Is(err, intake.ErrStaleDraft) {
		t.Fatalf("a plan under the key of the earlier round: err = %v", err)
	}
	after, _, _ := r.featureRow(i.NodeID)
	if after.Version != before.Version {
		t.Error("a stale plan changed the feature row")
	}
	r.settleAll(i)
	req, _ := r.pw.last(i.NodeID)
	if req.Key == k2.RequestKey || len(req.Requests) != 2 {
		t.Fatalf("plan request = %+v, want a new key that lists both notes", req)
	}
	if _, err := r.svc.SubmitPlan(t.Context(), r.planDraft(i, "dark-mode", featurePlan())); err != nil {
		t.Fatal(err)
	}
	ts := r.featureTransitions(i.NodeID)
	last := ts[len(ts)-1]
	if last["requested_by.0"] == "" || last["requested_by.1"] == "" || last["reason.0"] != "first note" || last["reason.1"] != "second note" {
		t.Errorf("audit = %v", last)
	}
}

func TestReplan_ReasonEscapedInReceipt(t *testing.T) { // SEC-1
	t.Parallel()
	r := newRig(t)
	i, _ := r.featurePlanned()
	r.replan(i, "@everyone [x](http://evil.example) <b>bold</b>")
	if _, err := r.submitFeaturePlan(i, "dark-mode"); err != nil {
		t.Fatal(err)
	}
	r.settleAll(i)
	for _, c := range r.factoryComments(i) {
		if !contains(c.Body, "Replanned because") {
			continue
		}
		for _, raw := range []string{"@everyone", "](http://", "<b>"} {
			if contains(c.Body, raw) {
				t.Errorf("the receipt contains %q unescaped", raw)
			}
		}
	}
}

// Assigning the contract owner on escalation is WI-20b; this checks the state change, the audit and the receipt.
func TestReplan_CapEscalates(t *testing.T) { // INT-15
	t.Parallel()
	r := newRig(t) // Replans = 2
	i, _ := r.featurePlanned()
	for n := 1; n <= 2; n++ {
		r.replan(i, "replan "+strconv.Itoa(n))
		if _, err := r.submitFeaturePlan(i, "dark-mode"); err != nil {
			t.Fatal(err)
		}
		r.settleAll(i)
	}
	if got := r.feat(i); got.Replans != 2 || got.State != "planned" {
		t.Fatalf("feature row = %+v", got)
	}
	calls := r.pw.calls()
	if err := r.request(i, intake.Requester{Role: intake.RolePRReviewer, Principal: "rev-1", Session: "r-1"}, intake.ReplanSplit, "ui", shape.GateReviewBudget, "Too big again."); err != nil {
		t.Fatal(err)
	}
	r.settleAll(i)
	f := r.feat(i)
	if f.State != "escalated" || f.Escalation == nil || f.Escalation.Cap != 2 || len(f.Requests) != 0 || f.Round != 3 {
		t.Fatalf("feature row = %+v", f)
	}
	if r.pw.calls() != calls {
		t.Errorf("%d plan requests after the escalation, want none", r.pw.calls()-calls)
	}
	ts := r.featureTransitions(i.NodeID)
	last := ts[len(ts)-1]
	if last["target"] != "escalated" || last["basis"] != "replan-cap" || last["requested_by"] != "pr-reviewer:rev-1" || last["reason"] != "Too big again." {
		t.Errorf("audit = %v", last)
	}
	found := false
	for _, c := range r.factoryComments(i) {
		if contains(c.Body, "escalated") && contains(c.Body, "contract owners") && contains(c.Body, "2 times") {
			found = true
		}
	}
	if !found {
		t.Error("no escalation receipt that names the cap and the contract owners")
	}
}

func TestReplan_DuplicateReviewerRequestsAtCap(t *testing.T) { // INT-15
	t.Parallel()
	r := newRig(t)
	i, _ := r.featurePlanned()
	r.replan(i, "first")
	if _, err := r.submitFeaturePlan(i, "dark-mode"); err != nil {
		t.Fatal(err)
	}
	r.settleAll(i)
	rev := intake.Requester{Role: intake.RoleSecurityReviewer, Principal: "sec-1", Session: "s-1"}
	for range 3 { // the same request three times is one request
		if err := r.request(i, rev, intake.ReplanAddWork, "", "", "A secret is logged."); err != nil {
			t.Fatal(err)
		}
	}
	f := r.feat(i)
	if len(f.Requests) != 1 || f.Round != 3 || f.State != "planning" || f.Replans != 1 {
		t.Fatalf("feature row = %+v", f)
	}
	round := f.Round
	if err := r.request(i, rev, intake.ReplanAddWork, "", "", "A secret is logged."); err != nil || r.feat(i).Round != round {
		t.Errorf("a repeat changed the round")
	}
	r.settleAll(i)
	if _, err := r.submitFeaturePlan(i, "dark-mode"); err != nil {
		t.Fatal(err)
	}
	if got := r.feat(i).Replans; got != 2 {
		t.Errorf("replans %d: three duplicates counted once", got)
	}
	// At the cap the same words are a new request on a new plan, and escalate.
	if err := r.request(i, rev, intake.ReplanAddWork, "", "", "A secret is logged."); err != nil {
		t.Fatal(err)
	}
	if got := r.feat(i); got.State != "escalated" {
		t.Errorf("state %s", got.State)
	}
	// A repeat after the escalation changes nothing and is not an escalation again.
	before, _, _ := r.featureRow(i.NodeID)
	if err := r.request(i, rev, intake.ReplanAddWork, "", "", "A secret is logged."); !errors.Is(err, intake.ErrStaleDraft) {
		t.Errorf("err = %v", err)
	}
	after, _, _ := r.featureRow(i.NodeID)
	if after.Version != before.Version {
		t.Error("the row changed")
	}
}

func TestReplan_ReviewerSplitCitesSizeGate(t *testing.T) { // INT-20
	t.Parallel()
	r := newRig(t)
	i, _ := r.featurePlanned()
	rev := intake.Requester{Role: intake.RolePRReviewer, Principal: "rev-1", Session: "r-1"}
	before, _, _ := r.featureRow(i.NodeID)
	for name, f := range map[string]func() error{
		"a wrong gate":       func() error { return r.request(i, rev, intake.ReplanSplit, "ui", "factory/path-access", "too big") },
		"no gate":            func() error { return r.request(i, rev, intake.ReplanSplit, "ui", "", "too big") },
		"a pr not in plan":   func() error { return r.request(i, rev, intake.ReplanSplit, "nope", shape.GateReviewBudget, "too big") },
		"no pr":              func() error { return r.request(i, rev, intake.ReplanSplit, "", shape.GateReviewBudget, "too big") },
		"a gate on add-work": func() error { return r.request(i, rev, intake.ReplanAddWork, "", shape.GateReviewBudget, "x") },
		"an unknown kind":    func() error { return r.request(i, rev, "merge", "", "", "x") },
		"no reason":          func() error { return r.request(i, rev, intake.ReplanAddWork, "", "", "") },
		"a long reason":      func() error { return r.request(i, rev, intake.ReplanAddWork, "", "", strings.Repeat("x", 1025)) },
		"a control char":     func() error { return r.request(i, rev, intake.ReplanAddWork, "", "", "a\x07") },
		"no principal": func() error {
			return r.request(i, intake.Requester{Role: intake.RoleCoder}, intake.ReplanAddWork, "", "", "x")
		},
	} {
		if err := f(); !errors.Is(err, intake.ErrReplanDenied) {
			t.Errorf("%s: err = %v", name, err)
		}
	}
	if after, _, _ := r.featureRow(i.NodeID); after.Version != before.Version {
		t.Error("a denied request changed the row")
	}
	if err := r.request(i, rev, intake.ReplanSplit, "ui", shape.GateReviewBudget, "The change is 900 lines."); err != nil {
		t.Fatal(err)
	}
	r.settleAll(i)
	req, _ := r.pw.last(i.NodeID)
	if len(req.Requests) != 1 || req.Requests[0].Kind != "split" || req.Requests[0].PR != "ui" || req.Requests[0].GateID != shape.GateReviewBudget {
		t.Errorf("plan request = %+v", req.Requests)
	}
}

func TestReplan_DeniedRoles(t *testing.T) {
	t.Parallel()
	r := newRig(t)
	i, _ := r.featurePlanned()
	before, _, _ := r.featureRow(i.NodeID)
	for _, role := range []string{"spec-writer", "qe", "ideator", "", "human", "admin", "Coder"} {
		err := r.request(i, intake.Requester{Role: role, Principal: "p", Session: "s"}, intake.ReplanAddWork, "", "", "x")
		if !errors.Is(err, intake.ErrReplanDenied) {
			t.Errorf("role %q: err = %v", role, err)
		}
	}
	if after, _, _ := r.featureRow(i.NodeID); after.Version != before.Version {
		t.Error("a denied request changed the row")
	}
	for _, role := range []string{intake.RoleCoder, intake.RolePRReviewer, intake.RoleSecurityReviewer} {
		r2 := newRig(t)
		j, _ := r2.featurePlanned()
		if err := r2.request(j, intake.Requester{Role: role, Principal: "p", Session: "s"}, intake.ReplanAddWork, "", "", "x"); err != nil {
			t.Errorf("role %q: %v", role, err)
		}
	}
}

func TestReplan_TooManyPendingRequests(t *testing.T) { // INT-15
	t.Parallel()
	r := newRig(t)
	i, _ := r.featurePlanned()
	for n := range 16 {
		if err := r.request(i, coder("c"), intake.ReplanAddWork, "", "", "reason "+strconv.Itoa(n)); err != nil {
			t.Fatalf("request %d: %v", n, err)
		}
	}
	if err := r.request(i, coder("c"), intake.ReplanAddWork, "", "", "one too many"); !errors.Is(err, intake.ErrTooManyRequests) {
		t.Errorf("err = %v", err)
	}
	if got := len(r.feat(i).Requests); got != 16 {
		t.Errorf("%d pending", got)
	}
}

func TestReplan_EscalatedFeatureNoPlanRequests(t *testing.T) { // INT-15
	t.Parallel()
	r := newRig(t, func(o *rigOpts) { o.mutCfg = func(c *intake.Config) { c.Replans = 1 } })
	i, _ := r.featurePlanned()
	r.replan(i, "once")
	if _, err := r.submitFeaturePlan(i, "dark-mode"); err != nil {
		t.Fatal(err)
	}
	if err := r.request(i, coder("c"), intake.ReplanAddWork, "", "", "twice"); err != nil {
		t.Fatal(err)
	}
	calls := r.pw.calls()
	r.settleAll(i)
	r.later()
	if got := r.feat(i); got.State != "escalated" {
		t.Fatalf("state %s", got.State)
	}
	if r.pw.calls() != calls {
		t.Errorf("a plan was requested for an escalated feature")
	}
	if _, err := r.submitFeaturePlan(i, "dark-mode"); !errors.Is(err, intake.ErrStaleDraft) {
		t.Errorf("a plan for an escalated feature: err = %v", err)
	}
	if _, err := r.svc.Handoff(t.Context(), i.NodeID); !errors.Is(err, intake.ErrStaleDraft) {
		t.Errorf("hand-off of an escalated feature: err = %v", err)
	}
	if v, _ := r.svc.Plan(t.Context(), i.NodeID); v.AcceptanceReady(map[string]bool{"switch": true, "ui": true, "store": true}) {
		t.Error("an escalated feature is ready for acceptance")
	}
	// Editing the issue supersedes it, and a later approval starts again.
	if err := r.fg.EditIssueTitle(t.Context(), i.Repo, i.Number, "New idea"); err != nil {
		t.Fatal(err)
	}
	r.settleAll(i)
	if got := r.feat(i); got.State != "superseded" {
		t.Errorf("state %s", got.State)
	}
}
