// Copyright 2026 The Lightsout Authors
// SPDX-License-Identifier: Apache-2.0

package intake_test

import (
	"context"
	"encoding/json"
	"errors"
	"strings"
	"time"

	"github.com/elliott-davis/lightsout/internal/forge"
	"github.com/elliott-davis/lightsout/internal/holdout"
	"github.com/elliott-davis/lightsout/internal/intake"
	"github.com/elliott-davis/lightsout/internal/specplan"
	"github.com/elliott-davis/lightsout/internal/store"
)

const (
	verbApprove = "/lightsout approve-scenarios "
	verbReject  = "/lightsout reject-scenarios "
)

func goodScenarios() []specplan.Scenario {
	return []specplan.Scenario{
		{ID: "toggle", Title: "Toggle the theme", Given: []string{"a signed-in user"}, When: []string{"they press the toggle"}, Then: []string{"the page is dark"}},
		{ID: "persist", Title: "Remember it", Given: []string{"the dark theme is on"}, When: []string{"they reload"}, Then: []string{"the page is still dark"}},
	}
}

// tick moves the fake clock on, so comments have distinct creation times.
func (r *rig) tick() { r.clock.Advance(time.Second) }

// typedIssue opens an issue, has the ideator confirm a classification of the type and settles.
func (r *rig) typedIssue(typ string) forge.Issue {
	r.t.Helper()
	return r.typedIssueIn(r.repo, r.alice, typ)
}

// typedIssueIn is typedIssue for an issue of the repository, authored by who.
func (r *rig) typedIssueIn(repo forge.RepoID, who forge.Actor, typ string) forge.Issue {
	r.t.Helper()
	i, err := r.fg.AddIssue(r.t.Context(), repo, who, "Add a widget", "please")
	if err != nil {
		r.t.Fatal(err)
	}
	r.deliver(i)
	d := ideaDraft(r, i, "svc/src/a.go")
	d.Type = typ
	rev, err := r.svc.Submit(r.t.Context(), d)
	if err != nil {
		r.t.Fatalf("Submit: %v", err)
	}
	r.deliver(i)
	r.tick()
	r.say(i, who, confirmText(rev))
	r.settleAll(i)
	return i
}

// featureAtScenarios is a feature whose scenarios are being written.
func (r *rig) featureAtScenarios() forge.Issue {
	r.t.Helper()
	i := r.typedIssue(intake.TypeFeature)
	if got := r.stateOf(i); got != "scenarios" {
		r.t.Fatalf("state = %s, want scenarios", got)
	}
	return i
}

func (r *rig) scenarioDraft(i forge.Issue) intake.ScenarioDraft {
	r.t.Helper()
	req, ok := r.sw.last(i.NodeID)
	if !ok {
		r.t.Fatal("no scenario request")
	}
	return intake.ScenarioDraft{NodeID: i.NodeID, RequestKey: req.Key, Scenarios: goodScenarios()}
}

// featureProposed is a feature whose scenarios the ideator is asked to approve. It returns the revision.
func (r *rig) featureProposed() (forge.Issue, string) {
	r.t.Helper()
	i := r.featureAtScenarios()
	return i, r.proposeScenarios(i)
}

func (r *rig) proposeScenarios(i forge.Issue) string {
	r.t.Helper()
	rev, err := r.svc.SubmitScenarios(r.t.Context(), r.scenarioDraft(i))
	if err != nil {
		r.t.Fatalf("SubmitScenarios: %v", err)
	}
	r.deliver(i) // the factory posts the receipt
	r.tick()
	return rev
}

// featurePlanning is a feature whose scenarios are approved and for which a plan is requested.
func (r *rig) featurePlanning() (forge.Issue, string) {
	r.t.Helper()
	i, rev := r.featureProposed()
	return r.approveAs(i, r.alice, rev), rev
}

// approveAs approves the scenarios of the issue as who and settles.
func (r *rig) approveAs(i forge.Issue, who forge.Actor, rev string) forge.Issue {
	r.t.Helper()
	r.say(i, who, verbApprove+rev)
	r.settleAll(i)
	if got := r.stateOf(i); got != "planning" {
		r.t.Fatalf("state = %s, want planning", got)
	}
	return i
}

// unflaggedPlanning is a task or fix that is waiting for its plan.
func (r *rig) unflaggedPlanning(typ string) forge.Issue {
	r.t.Helper()
	i := r.typedIssue(typ)
	if typ == intake.TypeFix {
		// A fix waits for QE's record, which the owner's contracts authorize; there is no ideator approval (INT-17).
		r.submitFix(i, r.fixDraft(i))
	}
	if got := r.stateOf(i); got != "planning" {
		r.t.Fatalf("state = %s, want planning", got)
	}
	return i
}

func featurePlan() *specplan.Plan {
	return &specplan.Plan{
		Spec: []specplan.SpecItem{
			{ID: "s1", Text: "Add the switch."},
			{ID: "s2", Text: "A toggle in the header.", Scenarios: []string{"toggle"}},
			{ID: "s3", Text: "Remember the choice.", Scenarios: []string{"persist"}},
		},
		PRs: []specplan.PR{
			{ID: "switch", Title: "Add the switch", SpecItems: []string{"s1"}, AddsSwitch: true},
			{ID: "ui", Title: "Header toggle", DependsOn: []string{"switch"}, SpecItems: []string{"s2"}},
			{ID: "store", Title: "Persist it", DependsOn: []string{"switch"}, SpecItems: []string{"s3"}},
		},
		Complete: true, Estimate: specplan.Estimate{Tokens: 1000, CIMinutes: 10},
	}
}

func unflaggedPlan() *specplan.Plan {
	return &specplan.Plan{
		Spec:     []specplan.SpecItem{{ID: "s1", Text: "Do it."}},
		PRs:      []specplan.PR{{ID: "a", Title: "Do it", SpecItems: []string{"s1"}}},
		Complete: true, Estimate: specplan.Estimate{Tokens: 10},
	}
}

var specWriter = intake.PlanAuthor{Role: intake.RoleSpecWriter, Principal: "spec-agent", Session: "s-1"}

// planDraft answers the latest plan request of the issue.
func (r *rig) planDraft(i forge.Issue, switchID string, p *specplan.Plan) intake.PlanDraft {
	r.t.Helper()
	req, ok := r.pw.last(i.NodeID)
	if !ok {
		r.t.Fatal("no plan request")
	}
	return intake.PlanDraft{NodeID: i.NodeID, RequestKey: req.Key, Author: specWriter, SwitchID: switchID, Plan: p}
}

func (r *rig) submitFeaturePlan(i forge.Issue, switchID string) (string, error) {
	r.t.Helper()
	return r.svc.SubmitPlan(r.t.Context(), r.planDraft(i, switchID, featurePlan()))
}

// featurePlanned is a feature with a recorded plan. It returns the plan revision.
func (r *rig) featurePlanned() (forge.Issue, string) {
	r.t.Helper()
	i, _ := r.featurePlanning()
	rev, err := r.submitFeaturePlan(i, "dark-mode")
	if err != nil {
		r.t.Fatalf("SubmitPlan: %v", err)
	}
	r.settleAll(i)
	return i, rev
}

// handOff commits the spec of the current plan revision (INT-5) and returns the revision.
func (r *rig) handOff(i forge.Issue) string {
	r.t.Helper()
	r.eligible(i, head('a'))
	if res, err := r.svc.Handoff(r.t.Context(), i.NodeID); err != nil || !res.Committed {
		r.t.Fatalf("Handoff: %+v, %v", res, err)
	}
	return r.feat(i).PlanRevision
}

// featureHandedOff is a planned feature whose spec of the current revision is committed. It returns the revision.
func (r *rig) featureHandedOff() (forge.Issue, string) {
	r.t.Helper()
	i, _ := r.featurePlanned()
	return i, r.handOff(i)
}

// ---- reading the rows ----

type featRowState struct {
	State                  string `json:"state"`
	Repo                   string `json:"repo"`
	Number                 int    `json:"number"`
	Kind                   string `json:"kind"`
	Key                    string `json:"key"`
	ClassificationRevision string `json:"classification_revision"`
	ScenarioRevision       string `json:"scenario_revision"`
	Round                  int    `json:"round"`
	PlanRequested          string `json:"plan_requested"`
	AnsweredKey            string `json:"answered_key"`
	Seq                    int    `json:"seq"`
	PlanRevision           string `json:"plan_revision"`
	Replans                int    `json:"replans"`
	Requests               []struct {
		ID   string `json:"id"`
		Role string `json:"role"`
	} `json:"requests"`
	Histories []struct {
		PR         string `json:"pr"`
		Generation int    `json:"generation"`
		Digest     string `json:"digest"`
	} `json:"histories"`
	Bindings []struct {
		PR     string `json:"pr"`
		Change string `json:"change"`
		Number int    `json:"number"`
	} `json:"bindings"`
	Committed *struct {
		PlanRevision string `json:"plan_revision"`
		SHA          string `json:"sha"`
		Ref          string `json:"ref"`
	} `json:"committed"`
	Publishing *struct {
		PlanRevision string `json:"plan_revision"`
		Key          string `json:"key"`
	} `json:"publishing"`
	LastBlocking []string `json:"last_blocking"`
	LastCapped   int      `json:"last_capped"`
	Escalation   *struct {
		Cap int `json:"cap"`
	} `json:"escalation"`
}

func (r *rig) featureRow(node string) (store.Row, featRowState, bool) {
	r.t.Helper()
	var row store.Row
	found := true
	err := r.st.Tx(r.t.Context(), func(ctx context.Context, tx store.Txn) error {
		var gerr error
		row, gerr = tx.Get(ctx, store.KindFeature, node)
		if errors.Is(gerr, store.ErrNotFound) {
			found = false
			return nil
		}
		return gerr
	})
	if err != nil {
		r.t.Fatal(err)
	}
	var st featRowState
	if found {
		if err = json.Unmarshal(row.Payload, &st); err != nil {
			r.t.Fatal(err)
		}
	}
	return row, st, found
}

func (r *rig) feat(i forge.Issue) featRowState {
	r.t.Helper()
	_, st, ok := r.featureRow(i.NodeID)
	if !ok {
		r.t.Fatalf("no feature row for issue %d", i.Number)
	}
	return st
}

type scenState struct {
	Round        int    `json:"round"`
	Requested    string `json:"requested"`
	AnsweredKey  string `json:"answered_key"`
	EverApproved bool   `json:"ever_approved"`
	Proposed     *struct {
		Revision string `json:"revision"`
	} `json:"proposed"`
	Approved *struct {
		Revision   string   `json:"revision"`
		IDs        []string `json:"ids"`
		DecisionID string   `json:"decision_id"`
	} `json:"approved"`
	LastRejection *struct {
		Revision       string `json:"revision"`
		Text           string `json:"text"`
		Truncated      bool   `json:"truncated"`
		ExcludedEdited int    `json:"excluded_edited"`
		Comments       []struct {
			ID             string `json:"id"`
			ContentVersion string `json:"content_version"`
			SHA256         string `json:"sha256"`
		} `json:"comments"`
		Ident struct {
			Repo   string `json:"repo"`
			Number int    `json:"number"`
		} `json:"ident"`
	} `json:"last_rejection"`
}

func (r *rig) scen(i forge.Issue) scenState {
	r.t.Helper()
	row, _ := r.mustRow(i)
	var w struct {
		Scenarios scenState `json:"scenarios"`
	}
	if err := json.Unmarshal(row.Payload, &w); err != nil {
		r.t.Fatal(err)
	}
	return w.Scenarios
}

// featureTransitions are the audit records of the feature row of the node.
func (r *rig) featureTransitions(node string) []map[string]string {
	var out []map[string]string
	es := r.transitions(node)
	for k := range es {
		e := &es[k]
		if e.Attrs["row"] == "feature" {
			a := map[string]string{"target": e.Target}
			for k, v := range e.Attrs {
				a[k] = v
			}
			out = append(out, a)
		}
	}
	return out
}

// switchRow reads the reservation of a key in a repository.
func (r *rig) switchRow(repo forge.RepoID, key string) (store.Row, bool) {
	r.t.Helper()
	var row store.Row
	found := true
	err := r.st.Tx(r.t.Context(), func(ctx context.Context, tx store.Txn) error {
		var gerr error
		row, gerr = tx.Get(ctx, store.KindSwitch, string(repo)+"/"+key)
		if errors.Is(gerr, store.ErrNotFound) {
			found = false
			return nil
		}
		return gerr
	})
	if err != nil {
		r.t.Fatal(err)
	}
	return row, found
}

func (r *rig) suite(i forge.Issue) holdout.SuiteID {
	return holdout.SuiteID{Repo: i.Repo, Issue: i.Number}
}

// eligible makes the fake holdout suite of the issue eligible with the head.
func (r *rig) eligible(i forge.Issue, head string) {
	r.ho.set(r.suite(i), holdout.SuiteStatus{Head: holdout.Revision(head), Status: holdout.StatusActive, Eligible: true})
}

func contains(s, sub string) bool { return strings.Contains(s, sub) }

// mark is the number of denials and grants so far.
type mark struct{ denials, grants int }

func (r *rig) mark() mark { return mark{len(r.denialReasons()), r.grants()} }

// wantDeniedSince checks that exactly one denial with the reason was added since the mark, and no grant.
func (r *rig) wantDeniedSince(why string, m mark, reason string) {
	r.t.Helper()
	got := r.denialReasons()
	if len(got) != m.denials+1 || got[len(got)-1] != reason {
		r.t.Fatalf("%s: denials %v (had %d), want one more with reason %q", why, got, m.denials, reason)
	}
	if r.grants() != m.grants {
		r.t.Fatalf("%s: %d grants (had %d), want no new grant", why, r.grants(), m.grants)
	}
}
