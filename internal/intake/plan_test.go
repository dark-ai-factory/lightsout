// Copyright 2026 The Lightsout Authors
// SPDX-License-Identifier: Apache-2.0

package intake_test

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"strings"
	"sync"
	"testing"

	"github.com/elliott-davis/lightsout/internal/forge"
	"github.com/elliott-davis/lightsout/internal/intake"
	"github.com/elliott-davis/lightsout/internal/specplan"
	"github.com/elliott-davis/lightsout/internal/store"
)

// tamperIssueApproved rewrites the approved revision of the issue row, as a corrupted or forged row would have it.
func (r *rig) tamperIssueApproved(i forge.Issue, rev string) {
	r.t.Helper()
	err := r.st.Tx(r.t.Context(), func(ctx context.Context, tx store.Txn) error {
		row, err := tx.Get(ctx, store.KindIssue, i.NodeID)
		if err != nil {
			return err
		}
		row.ApprovedRevision = rev
		_, err = tx.Put(ctx, row, row.Version, row.CurrentRevision)
		return err
	})
	if err != nil {
		r.t.Fatal(err)
	}
}

// tamperFeature rewrites members of the feature row's payload.
func (r *rig) tamperFeature(i forge.Issue, set map[string]any) {
	r.t.Helper()
	err := r.st.Tx(r.t.Context(), func(ctx context.Context, tx store.Txn) error {
		row, err := tx.Get(ctx, store.KindFeature, i.NodeID)
		if err != nil {
			return err
		}
		var m map[string]any
		if uerr := json.Unmarshal(row.Payload, &m); uerr != nil {
			return uerr
		}
		for k, v := range set {
			m[k] = v
		}
		if row.Payload, err = json.Marshal(m); err != nil {
			return err
		}
		_, err = tx.Put(ctx, row, row.Version, row.CurrentRevision)
		return err
	})
	if err != nil {
		r.t.Fatal(err)
	}
}

func (r *rig) replan(i forge.Issue, reason string) {
	r.t.Helper()
	err := r.svc.RequestReplan(r.t.Context(), intake.ReplanRequest{
		FeatureNode: i.NodeID, Requester: intake.Requester{Role: intake.RoleCoder, Principal: "coder-1", Session: "c-1"},
		Kind: intake.ReplanAddWork, Reason: reason,
	})
	if err != nil {
		r.t.Fatalf("RequestReplan: %v", err)
	}
	r.settleAll(i)
}

func TestPlan_NoPlanWithoutApprovedScenarios(t *testing.T) { // INT-4
	t.Parallel()
	r := newRig(t)
	i, _ := r.featureProposed()
	if _, _, ok := r.featureRow(i.NodeID); ok || r.pw.calls() != 0 {
		t.Fatal("a plan was requested before the scenarios were approved")
	}
	forged := intake.PlanDraft{NodeID: i.NodeID, RequestKey: "intake-plan/x", Author: specWriter, SwitchID: "dark-mode", Plan: featurePlan()}
	if _, err := r.svc.SubmitPlan(t.Context(), forged); !errors.Is(err, intake.ErrStaleDraft) {
		t.Errorf("err = %v", err)
	}
	// A rejection leaves no feature row either.
	r.say(i, r.alice, verbReject+r.scen(i).Proposed.Revision)
	if _, _, ok := r.featureRow(i.NodeID); ok {
		t.Error("a rejection created a feature row")
	}
}

func TestPlan_RequiresClassifiedApprovedRevision(t *testing.T) { // INT-3
	t.Parallel()
	t.Run("the approved revision is gone", func(t *testing.T) {
		t.Parallel()
		r := newRig(t)
		i, _ := r.featurePlanning()
		d := r.planDraft(i, "dark-mode", featurePlan())
		r.tamperIssueApproved(i, "")
		if _, err := r.svc.SubmitPlan(t.Context(), d); !errors.Is(err, intake.ErrStaleDraft) {
			t.Errorf("err = %v", err)
		}
		if err := r.svc.RequestReplan(t.Context(), intake.ReplanRequest{FeatureNode: i.NodeID, Requester: intake.Requester{Role: "coder", Principal: "c"}, Kind: "add-work", Reason: "x"}); !errors.Is(err, intake.ErrStaleDraft) {
			t.Errorf("replan: err = %v", err)
		}
		if _, err := r.svc.Handoff(t.Context(), i.NodeID); !errors.Is(err, intake.ErrStaleDraft) {
			t.Errorf("handoff: err = %v", err)
		}
	})
	t.Run("the feature row's copy differs", func(t *testing.T) {
		t.Parallel()
		for name, set := range map[string]map[string]any{
			"classification revision": {"classification_revision": strings.Repeat("c", 64)},
			"scenario revision":       {"scenario_revision": strings.Repeat("c", 64)},
			"repo":                    {"repo": "elsewhere"},
			"number":                  {"number": 99},
			"kind":                    {"kind": "task"},
		} {
			r := newRig(t)
			i, _ := r.featurePlanning()
			d := r.planDraft(i, "dark-mode", featurePlan())
			r.tamperFeature(i, set)
			if _, err := r.svc.SubmitPlan(t.Context(), d); !errors.Is(err, intake.ErrStaleDraft) && !errors.Is(err, intake.ErrInvalidDraft) {
				t.Errorf("%s: err = %v", name, err)
			}
			if _, ok := r.switchRow(i.Repo, "dark-mode"); ok {
				t.Errorf("%s: a switch was reserved", name)
			}
		}
	})
}

func TestPlan_FirstPlanMintsSwitch(t *testing.T) { // FLG-1
	t.Parallel()
	r := newRig(t)
	i, scenRev := r.featurePlanning()
	rev, err := r.submitFeaturePlan(i, "dark-mode")
	if err != nil {
		t.Fatal(err)
	}
	r.settleAll(i)
	f := r.feat(i)
	if f.State != "planned" || f.Key != "dark-mode" || f.Seq != 1 || f.PlanRevision != rev || f.Replans != 0 || f.AnsweredKey == "" {
		t.Fatalf("feature row = %+v", f)
	}
	row, ok := r.switchRow(i.Repo, "dark-mode")
	if !ok || row.Repo != string(i.Repo) || !contains(string(row.Payload), i.NodeID) {
		t.Fatalf("switch row = %+v, %v", row, ok)
	}
	frow, _, _ := r.featureRow(i.NodeID)
	if frow.CurrentRevision != rev {
		t.Errorf("the feature row's current revision is %q", frow.CurrentRevision)
	}
	v, err := r.svc.Plan(t.Context(), i.NodeID)
	if err != nil {
		t.Fatal(err)
	}
	if v.Plan.Key != "dark-mode" || v.Plan.ScenarioRevision != scenRev || v.Plan.Kind != specplan.KindFeature || v.Plan.Issue != i.Number {
		t.Errorf("the factory did not fill the plan: %+v", v.Plan)
	}
	// The audit record names the switch, the revisions, the estimate and the author.
	ts := r.featureTransitions(i.NodeID)
	last := ts[len(ts)-1]
	for k, want := range map[string]string{
		"target": "planned", "basis": "plan", "revision": rev, "switch": "dark-mode", "scenario_revision": scenRev, "complete": "true",
		"estimate_tokens": "1000", "estimate_gpu_seconds": "0", "estimate_ci_minutes": "10", "author": "spec-writer:spec-agent", "seq": "1",
	} {
		if last[k] != want {
			t.Errorf("audit %s = %q, want %q", k, last[k], want)
		}
	}
	// The plan receipt is on the issue.
	found := false
	for _, c := range r.factoryComments(i) {
		if contains(c.Body, "recorded a plan") && contains(c.Body, rev) && contains(c.Body, "1000 tokens") {
			found = true
		}
	}
	if !found {
		t.Error("no plan receipt")
	}
}

func TestPlan_FirstPlanRetryAfterReservation(t *testing.T) { // FLG-1
	t.Parallel()
	r := newRig(t)
	i, _ := r.featurePlanning()
	// A reservation this node made earlier, whose plan was not recorded.
	payload, err := json.Marshal(switchPayload{V: 1, Repo: string(i.Repo), Key: "dark-mode", Node: i.NodeID, Number: i.Number})
	if err != nil {
		t.Fatal(err)
	}
	r.putSwitch(i.Repo, "dark-mode", payload)
	if _, err = r.submitFeaturePlan(i, "dark-mode"); err != nil {
		t.Fatalf("a reservation of this node is accepted: %v", err)
	}
	// Another node's reservation is not.
	r2 := newRig(t)
	i2, _ := r2.featurePlanning()
	other, err := json.Marshal(switchPayload{V: 1, Repo: string(i2.Repo), Key: "dark-mode", Node: "I_other", Number: 99})
	if err != nil {
		t.Fatal(err)
	}
	r2.putSwitch(i2.Repo, "dark-mode", other)
	if _, err := r2.submitFeaturePlan(i2, "dark-mode"); !errors.Is(err, intake.ErrSwitchTaken) {
		t.Errorf("err = %v", err)
	}
	if r2.feat(i2).State != "planning" {
		t.Error("the plan was recorded")
	}
}

// switchPayload is the payload of a switch reservation.
type switchPayload struct {
	V      int    `json:"v"`
	Repo   string `json:"repo"`
	Key    string `json:"key"`
	Node   string `json:"node"`
	Number int    `json:"number"`
}

func (r *rig) putSwitch(repo forge.RepoID, key string, payload []byte) {
	r.t.Helper()
	err := r.st.Tx(r.t.Context(), func(ctx context.Context, tx store.Txn) error {
		_, err := tx.Put(ctx, store.Row{Kind: store.KindSwitch, ID: string(repo) + "/" + key, Repo: string(repo), SchemaVersion: 1, Payload: payload}, 0, "")
		return err
	})
	if err != nil {
		r.t.Fatal(err)
	}
}

func TestPlan_SwitchIDUniquePerRepoIgnoringCase(t *testing.T) { // FLG-1
	t.Parallel()
	r := newRig(t)
	r.cat.add(r.repo, "Dark-Mode", "Key-flag")
	i, _ := r.featurePlanning()
	for _, id := range []string{"dark-mode", "key-flag"} {
		if _, err := r.submitFeaturePlan(i, id); !errors.Is(err, intake.ErrSwitchTaken) {
			t.Errorf("%q: err = %v, want ErrSwitchTaken", id, err)
		}
		if _, ok := r.switchRow(i.Repo, id); ok {
			t.Errorf("%q was reserved", id)
		}
	}
	for _, id := range []string{"Dark-Mode", "issue-7", "x", "has space"} {
		if _, err := r.submitFeaturePlan(i, id); !errors.Is(err, intake.ErrInvalidDraft) {
			t.Errorf("%q: err = %v, want ErrInvalidDraft", id, err)
		}
	}
	if _, err := r.submitFeaturePlan(i, "light-mode"); err != nil {
		t.Fatal(err)
	}
	// Another feature in the same repository can not have the key.
	j := r.typedIssueIn(r.repo, r.bob, intake.TypeFeature)
	jr := r.proposeScenarios(j)
	j = r.approveAs(j, r.bob, jr)
	if _, err := r.svc.SubmitPlan(t.Context(), r.planDraft(j, "light-mode", featurePlan())); !errors.Is(err, intake.ErrSwitchTaken) {
		t.Errorf("another feature's reservation: err = %v", err)
	}
	// The same ID in another repository is allowed.
	k := r.typedIssueIn(r.repo2, r.carol, intake.TypeFeature)
	kr := r.proposeScenarios(k)
	k = r.approveAs(k, r.carol, kr)
	if _, err := r.svc.SubmitPlan(t.Context(), r.planDraft(k, "light-mode", featurePlan())); err != nil {
		t.Errorf("the same ID in another repository: %v", err)
	}
	// A catalog that can not be read fails the plan and reserves nothing.
	r.cat.mu.Lock()
	r.cat.err = errors.New("catalog down")
	r.cat.mu.Unlock()
	if _, err := r.svc.SubmitPlan(t.Context(), r.planDraft(j, "calm-mode", featurePlan())); err == nil {
		t.Error("a catalog failure was ignored")
	}
	if _, ok := r.switchRow(j.Repo, "calm-mode"); ok {
		t.Error("a key was reserved without the catalog")
	}
}

func TestPlan_SwitchIDFixedAcrossReplans(t *testing.T) { // FLG-1
	t.Parallel()
	r := newRig(t)
	i, _ := r.featurePlanned()
	r.replan(i, "more work")
	if _, err := r.submitFeaturePlan(i, "light-mode"); !errors.Is(err, intake.ErrInvalidDraft) {
		t.Errorf("another key: err = %v", err)
	}
	if _, err := r.submitFeaturePlan(i, ""); !errors.Is(err, intake.ErrInvalidDraft) {
		t.Errorf("no key: err = %v", err)
	}
	if _, ok := r.switchRow(i.Repo, "light-mode"); ok {
		t.Error("a second key was reserved")
	}
	rev2, err := r.submitFeaturePlan(i, "dark-mode")
	if err != nil {
		t.Fatal(err)
	}
	f := r.feat(i)
	if f.Key != "dark-mode" || f.Seq != 2 || f.Replans != 1 || f.PlanRevision != rev2 {
		t.Errorf("feature row = %+v", f)
	}
}

func TestPlan_SplitChildrenGetDistinctSwitches(t *testing.T) { // INT-11, FLG-1
	t.Parallel()
	r := newRig(t, func(o *rigOpts) { o.issueTypes = true })
	parent := r.opened(r.alice, "Two things", "please")
	rev := r.proposeSplit(parent, "First thing", "Second thing")
	r.decide(parent, rev, 1, 2)
	r.settleAll(parent)
	kids := r.children(parent)
	if len(kids) != 2 {
		t.Fatalf("%d children", len(kids))
	}
	for _, k := range kids {
		r.deliver(k)
		crev := r.propose(k)
		r.say(k, r.alice, confirmText(crev))
		r.settleAll(k)
		srev := r.proposeScenarios(k)
		r.approveAs(k, r.alice, srev)
	}
	a, b := kids[0], kids[1]
	if _, err := r.svc.SubmitPlan(t.Context(), r.planDraft(a, "first-thing", featurePlan())); err != nil {
		t.Fatal(err)
	}
	for _, id := range []string{"first-thing", "First-Thing"} {
		if _, err := r.svc.SubmitPlan(t.Context(), r.planDraft(b, id, featurePlan())); !errors.Is(err, intake.ErrSwitchTaken) && !errors.Is(err, intake.ErrInvalidDraft) {
			t.Errorf("a sibling's key %q: err = %v", id, err)
		}
	}
	if _, err := r.svc.SubmitPlan(t.Context(), r.planDraft(b, "second-thing", featurePlan())); err != nil {
		t.Fatal(err)
	}
	fa, fb := r.feat(a), r.feat(b)
	if fa.Key == fb.Key || fa.Key == "" || fb.Key == "" {
		t.Errorf("keys %q and %q are not distinct", fa.Key, fb.Key)
	}
	if _, err := r.svc.SubmitPlan(t.Context(), r.planDraft(b, "first-thing", featurePlan())); err == nil {
		t.Error("a second plan under the same request was accepted")
	}
}

// reclassify edits the title, which takes the issue back to refinement, and has the ideator confirm the type.
func (r *rig) reclassify(i forge.Issue, typ, title string) forge.Issue {
	r.t.Helper()
	if err := r.fg.EditIssueTitle(r.t.Context(), i.Repo, i.Number, title); err != nil {
		r.t.Fatal(err)
	}
	r.settleAll(i)
	if got := r.stateOf(i); got != "refining" {
		r.t.Fatalf("state = %s, want refining", got)
	}
	d := ideaDraft(r, i, "svc/src/a.go")
	d.Type = typ
	rev, err := r.svc.Submit(r.t.Context(), d)
	if err != nil {
		r.t.Fatal(err)
	}
	r.deliver(i)
	r.tick()
	r.say(i, r.alice, confirmText(rev))
	r.settleAll(i)
	return r.issue(i)
}

func TestPlan_KindChangeResetsKey(t *testing.T) { // FLG-1, INT-5
	t.Parallel()
	r := newRig(t)
	i := r.unflaggedPlanning(intake.TypeTask)
	taskKey := specplan.IssueKey(i.Number)
	if _, err := r.svc.SubmitPlan(t.Context(), r.planDraft(i, "", unflaggedPlan())); err != nil {
		t.Fatal(err)
	}
	r.eligible(i, strings.Repeat("a", 64))
	res, err := r.svc.Handoff(t.Context(), i.NodeID)
	if err != nil || !res.Committed {
		t.Fatalf("task hand-off: %+v, %v", res, err)
	}
	taskPaths := r.com.byKeyFiles(t, "spec/"+i.NodeID+"/"+r.feat(i).PlanRevision)
	// The task becomes a feature: a fresh key, minted by its first plan.
	i = r.reclassify(i, intake.TypeFeature, "A feature now")
	srev := r.proposeScenarios(i)
	r.approveAs(i, r.alice, srev)
	f := r.feat(i)
	if f.Kind != "feature" || f.Key != "" || f.Seq != 1 || f.Round != 2 || f.State != "planning" {
		t.Fatalf("feature row after the change to a feature = %+v", f)
	}
	if _, err = r.svc.SubmitPlan(t.Context(), r.planDraft(i, "dark-mode", featurePlan())); err != nil {
		t.Fatal(err)
	}
	r.eligible(i, strings.Repeat("b", 64))
	if res, err = r.svc.Handoff(t.Context(), i.NodeID); err != nil || !res.Committed {
		t.Fatalf("feature hand-off: %+v, %v", res, err)
	}
	featPaths := r.com.byKeyFiles(t, "spec/"+i.NodeID+"/"+r.feat(i).PlanRevision)
	for _, tp := range taskPaths {
		for _, fp := range featPaths {
			if tp == fp {
				t.Errorf("the task and the feature share the path %s", tp)
			}
		}
	}
	for _, p := range taskPaths {
		if !strings.HasPrefix(p, ".lightsout/specs/"+taskKey+"/") {
			t.Errorf("task path %s", p)
		}
	}
	// And back to a task: keyed by its issue again, and the feature's reservation stays as a tombstone.
	i = r.reclassify(i, intake.TypeTask, "A task again")
	f = r.feat(i)
	if f.Kind != "task" || f.Key != taskKey || f.Seq != 2 || len(f.Bindings) != 0 {
		t.Fatalf("feature row after the change back = %+v", f)
	}
	if _, ok := r.switchRow(i.Repo, "dark-mode"); !ok {
		t.Error("the reservation was deleted")
	}
	// A new feature plan may reuse the key this node reserved.
	i = r.reclassify(i, intake.TypeFeature, "A feature again")
	srev = r.proposeScenarios(i)
	r.approveAs(i, r.alice, srev)
	if _, err := r.svc.SubmitPlan(t.Context(), r.planDraft(i, "dark-mode", featurePlan())); err != nil {
		t.Errorf("the key this node reserved: %v", err)
	}
}

func (c *committer) byKeyFiles(t *testing.T, key string) []string {
	t.Helper()
	c.mu.Lock()
	defer c.mu.Unlock()
	ref, ok := c.byKey[key]
	if !ok {
		t.Fatalf("no commit for %s", key)
	}
	var out []string
	for _, f := range c.writes[ref.Ref][0].Files {
		out = append(out, f.Path)
	}
	return out
}

func TestPlan_TransferClearsBindingsAndKey(t *testing.T) { // FLG-1
	t.Parallel()
	r := newRig(t)
	i, bindRev := r.featureHandedOff()
	if err := r.svc.BindPullRequest(t.Context(), i.NodeID, bindRev, "ui", "PR_node_1", 7); err != nil {
		t.Fatal(err)
	}
	if got := r.feat(i); len(got.Bindings) != 1 {
		t.Fatalf("bindings = %+v", got.Bindings)
	}
	away, err := r.fg.TransferIssue(t.Context(), r.repo, i.Number, r.repo2)
	if err != nil {
		t.Fatal(err)
	}
	r.deliver(away)
	r.deliver(away)
	if got := r.feat(away); got.State != "superseded" {
		t.Fatalf("after the transfer the feature row is %s", got.State)
	}
	back, err := r.fg.TransferIssue(t.Context(), away.Repo, away.Number, r.repo)
	if err != nil {
		t.Fatal(err)
	}
	r.deliver(back)
	r.deliver(back)
	// The ideator is bound again; classification and scenarios are approved again.
	d := ideaDraft(r, back, "svc/src/a.go")
	rev, err := r.svc.Submit(t.Context(), d)
	if err != nil {
		t.Fatal(err)
	}
	r.deliver(back)
	r.tick()
	r.say(back, r.alice, confirmText(rev))
	r.settleAll(back)
	srev := r.proposeScenarios(back)
	r.approveAs(back, r.alice, srev)
	f := r.feat(back)
	if f.Key != "" || len(f.Bindings) != 0 || f.Number != back.Number || f.Round < 2 || f.Seq != 1 {
		t.Fatalf("feature row after A to B to A = %+v", f)
	}
	if _, ok := r.switchRow(r.repo, "dark-mode"); !ok {
		t.Fatal("the reservation is gone")
	}
	// The old reservation stays owned by the node: the same key mints again.
	if _, err := r.svc.SubmitPlan(t.Context(), r.planDraft(back, "dark-mode", featurePlan())); err != nil {
		t.Errorf("the node's own reservation: %v", err)
	}
	// A pull request bound under the old place is not carried over: it can be bound again.
	if err := r.svc.BindPullRequest(t.Context(), back.NodeID, r.handOff(back), "ui", "PR_node_9", 3); err != nil {
		t.Errorf("a fresh binding: %v", err)
	}
}

func TestPlan_UnflaggedKeyedByIssue(t *testing.T) { // INT-5
	t.Parallel()
	for _, typ := range []string{intake.TypeTask, intake.TypeFix} {
		r := newRig(t)
		i := r.unflaggedPlanning(typ)
		if _, err := r.svc.SubmitPlan(t.Context(), r.planDraft(i, "dark-mode", unflaggedPlan())); !errors.Is(err, intake.ErrInvalidDraft) {
			t.Errorf("%s with a switch: err = %v", typ, err)
		}
		wrong := unflaggedPlan()
		wrong.Key = "other-key"
		if _, err := r.svc.SubmitPlan(t.Context(), r.planDraft(i, "", wrong)); !errors.Is(err, intake.ErrInvalidDraft) {
			t.Errorf("%s with another key: err = %v", typ, err)
		}
		if _, err := r.svc.SubmitPlan(t.Context(), r.planDraft(i, "", unflaggedPlan())); err != nil {
			t.Fatalf("%s: %v", typ, err)
		}
		v, _ := r.svc.Plan(t.Context(), i.NodeID)
		if v.Key != specplan.IssueKey(i.Number) || v.Kind != typ {
			t.Errorf("%s: view %+v", typ, v)
		}
		if _, ok := r.switchRow(i.Repo, v.Key); ok {
			t.Errorf("%s: a switch was reserved for an unflagged change", typ)
		}
	}
}

func TestPlan_ForgedKeyAndCoderCannotEdit(t *testing.T) { // INT-15
	t.Parallel()
	r := newRig(t)
	i, _ := r.featurePlanning()
	before, _, _ := r.featureRow(i.NodeID)
	d := r.planDraft(i, "dark-mode", featurePlan())
	for _, role := range []string{"coder", "qe", "ideator", "pr-reviewer", ""} {
		dd := d
		dd.Author = intake.PlanAuthor{Role: role, Principal: "someone", Session: "s"}
		if _, err := r.svc.SubmitPlan(t.Context(), dd); err == nil || (!errors.Is(err, intake.ErrPlanDenied) && !errors.Is(err, intake.ErrInvalidDraft)) {
			t.Errorf("role %q: err = %v", role, err)
		}
	}
	forged := d
	forged.RequestKey = "intake-plan/" + strings.Repeat("0", 64)
	if _, err := r.svc.SubmitPlan(t.Context(), forged); !errors.Is(err, intake.ErrStaleDraft) {
		t.Errorf("a forged key: err = %v", err)
	}
	other := r.featureOther()
	r.approveAs(other, r.bob, r.proposeScenarios(other))
	// Another feature's key is not this feature's, whichever node it is submitted for.
	otherReq, ok := r.pw.last(other.NodeID)
	if !ok {
		t.Fatal("no plan request for the other feature")
	}
	otherRow, _, _ := r.featureRow(other.NodeID)
	crossed := d
	crossed.RequestKey = otherReq.Key
	if _, err := r.svc.SubmitPlan(t.Context(), crossed); !errors.Is(err, intake.ErrStaleDraft) {
		t.Errorf("another feature's key for this node: err = %v", err)
	}
	crossed = intake.PlanDraft{NodeID: other.NodeID, RequestKey: d.RequestKey, Author: specWriter, SwitchID: "dark-mode", Plan: featurePlan()}
	if _, err := r.svc.SubmitPlan(t.Context(), crossed); !errors.Is(err, intake.ErrStaleDraft) {
		t.Errorf("this feature's key for another node: err = %v", err)
	}
	if got, _, _ := r.featureRow(other.NodeID); got.Version != otherRow.Version {
		t.Error("a denied plan changed the other feature's row")
	}
	after, _, _ := r.featureRow(i.NodeID)
	if after.Version != before.Version {
		t.Error("a denied plan changed the feature row")
	}
	if _, ok := r.switchRow(i.Repo, "dark-mode"); ok {
		t.Error("a denied plan reserved a switch")
	}
	// An author with no principal, and a draft with no plan, are invalid.
	bad := d
	bad.Author.Principal = ""
	if _, err := r.svc.SubmitPlan(t.Context(), bad); !errors.Is(err, intake.ErrInvalidDraft) {
		t.Errorf("no principal: err = %v", err)
	}
	bad = d
	bad.Plan = nil
	if _, err := r.svc.SubmitPlan(t.Context(), bad); !errors.Is(err, intake.ErrInvalidDraft) {
		t.Errorf("no plan: err = %v", err)
	}
	// A draft that disagrees with the rows is invalid.
	for name, mut := range map[string]func(*specplan.Plan){
		"kind":              func(p *specplan.Plan) { p.Kind = specplan.KindTask },
		"issue":             func(p *specplan.Plan) { p.Issue = i.Number + 5 },
		"scenario revision": func(p *specplan.Plan) { p.ScenarioRevision = strings.Repeat("d", 64) },
		"scenario IDs":      func(p *specplan.Plan) { p.ScenarioIDs = []string{"toggle"} },
		"key":               func(p *specplan.Plan) { p.Key = "other-key" },
	} {
		p := featurePlan()
		mut(p)
		if _, err := r.svc.SubmitPlan(t.Context(), r.planDraft(i, "dark-mode", p)); !errors.Is(err, intake.ErrInvalidDraft) {
			t.Errorf("%s: err = %v", name, err)
		}
	}
}

func TestPlan_SimultaneousAnswersOneWins(t *testing.T) { // INT-15
	t.Parallel()
	r := newRig(t)
	i, _ := r.featurePlanning()
	a := r.planDraft(i, "alpha-mode", featurePlan())
	p2 := featurePlan()
	p2.Spec[0].Text = "Another spec."
	b := r.planDraft(i, "beta-mode", p2)
	var wg sync.WaitGroup
	errs := make([]error, 2)
	for k, d := range []intake.PlanDraft{a, b} {
		wg.Go(func() { _, errs[k] = r.svc.SubmitPlan(t.Context(), d) })
	}
	wg.Wait()
	wins := 0
	for _, err := range errs {
		switch {
		case err == nil:
			wins++
		case errors.Is(err, intake.ErrStaleDraft), errors.Is(err, store.ErrConflict), errors.Is(err, store.ErrRetry):
		default:
			t.Errorf("unexpected error: %v", err)
		}
	}
	if wins != 1 {
		t.Fatalf("%d winners: %v", wins, errs)
	}
	// Whatever lost, a second answer to the same key is stale.
	for _, d := range []intake.PlanDraft{a, b} {
		if _, err := r.svc.SubmitPlan(t.Context(), d); !errors.Is(err, intake.ErrStaleDraft) {
			t.Errorf("a repeated answer: err = %v", err)
		}
	}
	// Exactly one of the two switches is reserved.
	_, okA := r.switchRow(i.Repo, "alpha-mode")
	_, okB := r.switchRow(i.Repo, "beta-mode")
	if okA == okB {
		t.Errorf("reservations: alpha %v, beta %v", okA, okB)
	}
	if f := r.feat(i); f.Seq != 1 || f.State != "planned" {
		t.Errorf("feature row = %+v", f)
	}
}

func declaredSchema(effect string) *specplan.Declared {
	return &specplan.Declared{
		Category: "schema", Rationale: "The column must exist first.", Paths: []string{"db/migrations/**"}, Effects: []string{effect},
		Callers: []string{"svc-a"}, RolloutOrder: []string{"svc-a"}, Recovery: specplan.Recovery{Kind: "rollback", Steps: []string{"drop it"}},
	}
}

func (r *rig) replanWith(i forge.Issue, mut func(*specplan.Plan)) error {
	r.t.Helper()
	r.replan(i, "plan again")
	p := featurePlan()
	mut(p)
	_, err := r.svc.SubmitPlan(r.t.Context(), r.planDraft(i, "dark-mode", p))
	return err
}

func gens(f featRowState) map[string]int {
	out := map[string]int{}
	for _, h := range f.Histories {
		out[h.PR] = h.Generation
	}
	return out
}

func TestPlan_HistoryObservedOnEveryRevision(t *testing.T) { // INT-15, WI-17
	t.Parallel()
	r := newRig(t, func(o *rigOpts) { o.mutCfg = func(c *intake.Config) { c.Replans = 20 } })
	i, _ := r.featurePlanning()
	withDecl := func(effect string) func(*specplan.Plan) {
		return func(p *specplan.Plan) { p.PRs[1].NonSwitchable = declaredSchema(effect) }
	}
	submit := func(mut func(*specplan.Plan)) {
		t.Helper()
		p := featurePlan()
		mut(p)
		if _, err := r.svc.SubmitPlan(t.Context(), r.planDraft(i, "dark-mode", p)); err != nil {
			t.Fatal(err)
		}
	}
	submit(withDecl("adds a column"))
	g1 := gens(r.feat(i))["ui"]
	if g1 < 1 {
		t.Fatalf("a declaration was not observed: %v", gens(r.feat(i)))
	}
	if err := r.replanWith(i, withDecl("adds a column")); err != nil { // unchanged
		t.Fatal(err)
	}
	if got := gens(r.feat(i))["ui"]; got != g1 {
		t.Errorf("an unchanged declaration moved the generation: %d to %d", g1, got)
	}
	if err := r.replanWith(i, withDecl("adds two columns")); err != nil { // edited
		t.Fatal(err)
	}
	g2 := gens(r.feat(i))["ui"]
	if g2 <= g1 {
		t.Errorf("an edit did not move the generation: %d to %d", g1, g2)
	}
	if err := r.replanWith(i, func(*specplan.Plan) {}); err != nil { // removed
		t.Fatal(err)
	}
	g3 := gens(r.feat(i))["ui"]
	if g3 <= g2 {
		t.Errorf("a removal did not move the generation: %d to %d", g2, g3)
	}
	if err := r.replanWith(i, withDecl("adds a column")); err != nil { // restored: never the earlier generation
		t.Fatal(err)
	}
	g4 := gens(r.feat(i))["ui"]
	if g4 <= g3 || g4 == g1 {
		t.Errorf("a restore reused a generation: %d, %d, %d, %d", g1, g2, g3, g4)
	}
	// A pull request that leaves the plan observes none.
	if err := r.replanWith(i, func(p *specplan.Plan) { // ui is dropped from the plan, with its dependants' citations
		withDecl("adds a column")(p)
		p.PRs = []specplan.PR{p.PRs[0], p.PRs[2]}
		p.Spec[1].Scenarios = nil
		p.Spec[2].Scenarios = []string{"toggle", "persist"}
		p.PRs[1].SpecItems = []string{"s2", "s3"}
	}); err != nil {
		t.Fatal(err)
	}
	g5 := gens(r.feat(i))["ui"]
	if g5 <= g4 {
		t.Errorf("a removed pull request did not observe none: %d to %d", g4, g5)
	}
	// Binding observes the real declaration.
	if err := r.replanWith(i, withDecl("adds a column")); err != nil {
		t.Fatal(err)
	}
	g6 := gens(r.feat(i))["ui"]
	if err := r.svc.BindPullRequest(t.Context(), i.NodeID, r.handOff(i), "ui", "PR_1", 7); err != nil {
		t.Fatal(err)
	}
	g7 := gens(r.feat(i))["ui"]
	if g7 <= g6 {
		t.Errorf("a binding did not observe the real declaration: %d to %d", g6, g7)
	}
	// A bound pull request can not be removed.
	r.replan(i, "drop the ui")
	p := featurePlan()
	p.PRs = []specplan.PR{p.PRs[0], p.PRs[2]}
	p.Spec[1].Scenarios = nil
	p.Spec[2].Scenarios = []string{"toggle", "persist"}
	p.PRs[1].SpecItems = []string{"s2", "s3"}
	if _, err := r.svc.SubmitPlan(t.Context(), r.planDraft(i, "dark-mode", p)); !errors.Is(err, intake.ErrInvalidDraft) {
		t.Errorf("removing a bound pull request: err = %v", err)
	}
	// A generation is never reused across a reset of the feature.
	before := gens(r.feat(i))
	if err := r.fg.EditIssueTitle(t.Context(), i.Repo, i.Number, "Edited title"); err != nil {
		t.Fatal(err)
	}
	r.settleAll(i)
	j := r.reclassify(r.issue(i), intake.TypeFeature, "Edited again")
	srev := r.proposeScenarios(j)
	r.approveAs(j, r.alice, srev)
	f := r.feat(j)
	after := gens(f)
	for pr, g := range before {
		if after[pr] != g {
			t.Errorf("history of %s changed across the reset: %d to %d", pr, g, after[pr])
		}
	}
	if f.Seq != r.feat(i).Seq || f.Seq < 6 {
		t.Errorf("sequence number %d was reset", f.Seq)
	}
	if _, err := r.svc.SubmitPlan(t.Context(), r.planDraft(j, "dark-mode", featurePlan())); err != nil {
		t.Fatal(err)
	}
	if got := r.feat(j).Seq; got != f.Seq+1 {
		t.Errorf("seq %d after the first plan since the reset, want %d", got, f.Seq+1)
	}
	if got := r.feat(j).Replans; got != 0 {
		t.Errorf("replans %d: the first plan since a reset is not a replan", got)
	}
}

func TestPlan_EstimateOnIssue(t *testing.T) { // COST-1
	t.Parallel()
	r := newRig(t)
	i, _ := r.featurePlanning()
	p := featurePlan()
	p.Estimate = specplan.Estimate{}
	if _, err := r.svc.SubmitPlan(t.Context(), r.planDraft(i, "dark-mode", p)); !errors.Is(err, intake.ErrInvalidDraft) {
		t.Errorf("no estimate: err = %v", err)
	}
	p.Estimate = specplan.Estimate{Tokens: 123456, GPUSeconds: 7, CIMinutes: 42}
	if _, err := r.svc.SubmitPlan(t.Context(), r.planDraft(i, "dark-mode", p)); err != nil {
		t.Fatal(err)
	}
	r.settleAll(i)
	found := false
	for _, c := range r.factoryComments(i) {
		if contains(c.Body, "123456 tokens, 7 GPU seconds, 42 CI minutes") {
			found = true
		}
	}
	if !found {
		t.Error("the estimate is not on the issue")
	}
	v, _ := r.svc.Plan(t.Context(), i.NodeID)
	if v.Estimate != (specplan.Estimate{Tokens: 123456, GPUSeconds: 7, CIMinutes: 42}) {
		t.Errorf("view estimate = %+v", v.Estimate)
	}
	ts := r.featureTransitions(i.NodeID)
	if last := ts[len(ts)-1]; last["estimate_tokens"] != "123456" || last["estimate_ci_minutes"] != "42" {
		t.Errorf("audit = %v", last)
	}
}

func TestPlan_ExplicitCompleteState(t *testing.T) { // INT-16
	t.Parallel()
	r := newRig(t)
	i, _ := r.featurePlanned()
	all := map[string]bool{"switch": true, "ui": true, "store": true}
	v, _ := r.svc.Plan(t.Context(), i.NodeID)
	if !v.AcceptanceReady(all) || v.AcceptanceReady(map[string]bool{"switch": true}) {
		t.Errorf("a complete, planned feature: ready %v / %v", v.AcceptanceReady(all), v.AcceptanceReady(map[string]bool{"switch": true}))
	}
	// All pull requests merged and complete, but a replan is pending.
	r.replan(i, "more work is needed")
	v, _ = r.svc.Plan(t.Context(), i.NodeID)
	if v.State != "planning" || v.AcceptanceReady(all) {
		t.Errorf("state %s, ready %v with a replan pending", v.State, v.AcceptanceReady(all))
	}
	// An incomplete plan never fires.
	p := featurePlan()
	p.Complete = false
	if _, err := r.svc.SubmitPlan(t.Context(), r.planDraft(i, "dark-mode", p)); err != nil {
		t.Fatal(err)
	}
	v, _ = r.svc.Plan(t.Context(), i.NodeID)
	if v.State != "planned" || v.AcceptanceReady(all) {
		t.Errorf("an incomplete plan is ready: %+v", v)
	}
}

func TestPlan_ItemFromRecordedRevisionOnly(t *testing.T) { // WI-14 note
	t.Parallel()
	r := newRig(t)
	i, _ := r.featurePlanning()
	p := featurePlan()
	p.PRs[1].NonSwitchable = declaredSchema("adds a column")
	rev, err := r.svc.SubmitPlan(t.Context(), r.planDraft(i, "dark-mode", p))
	if err != nil {
		t.Fatal(err)
	}
	v, _ := r.svc.Plan(t.Context(), i.NodeID)
	if v.Revision != rev {
		t.Fatalf("revision %s", v.Revision)
	}
	it, err := v.Plan.Item("ui", "chg", 7, v.Revision)
	if err != nil || it.NonSwitchable == nil || it.Revision != rev {
		t.Fatalf("item = %+v, %v", it, err)
	}
	// What a caller does to the view does not reach the stored plan.
	v.Plan.PRs[1].NonSwitchable.Paths[0] = "etc/**"
	v.Plan.PRs[1].Title = "changed"
	v.Histories["ui"] = v.Histories["switch"]
	again, _ := r.svc.Plan(t.Context(), i.NodeID)
	it2, _ := again.Plan.Item("ui", "chg", 7, again.Revision)
	if it2.NonSwitchable.Paths[0] != "db/migrations/**" || again.Plan.PRs[1].Title != "Header toggle" || again.Histories["ui"] == v.Histories["ui"] && again.Histories["ui"].Generation == 0 {
		t.Errorf("the view shares state with the row: %+v %+v", it2, again.Histories["ui"])
	}
}

func TestPlan_IntentChangeSupersedesFeature(t *testing.T) {
	t.Parallel()
	r := newRig(t)
	i, _ := r.featurePlanned()
	if err := r.fg.EditIssueTitle(t.Context(), i.Repo, i.Number, "A different idea"); err != nil {
		t.Fatal(err)
	}
	r.settleAll(i)
	if got := r.stateOf(i); got != "refining" {
		t.Fatalf("state %s", got)
	}
	f := r.feat(i)
	if f.State != "superseded" {
		t.Fatalf("feature state %s, want superseded", f.State)
	}
	ts := r.featureTransitions(i.NodeID)
	last := ts[len(ts)-1]
	if last["target"] != "superseded" || last["basis"] != "intent-changed" || last["from"] != "planned" {
		t.Errorf("audit = %v", last)
	}
	v, _ := r.svc.Plan(t.Context(), i.NodeID)
	if v.Standing || v.AcceptanceReady(map[string]bool{"switch": true, "ui": true, "store": true}) {
		t.Errorf("a superseded plan stands: %+v", v)
	}
	if _, err := r.svc.SubmitPlan(t.Context(), r.planDraft(i, "dark-mode", featurePlan())); !errors.Is(err, intake.ErrStaleDraft) {
		t.Errorf("submit on a superseded feature: err = %v", err)
	}
	if _, err := r.svc.Handoff(t.Context(), i.NodeID); !errors.Is(err, intake.ErrStaleDraft) {
		t.Errorf("hand-off of a superseded feature: err = %v", err)
	}
	// A close withdraws a feature.
	r2 := newRig(t)
	j, _ := r2.featurePlanned()
	if err := r2.fg.SetIssueState(t.Context(), j.Repo, j.Number, forge.IssueClosed); err != nil {
		t.Fatal(err)
	}
	r2.settleAll(j)
	if f := r2.feat(j); f.State != "withdrawn" {
		t.Errorf("feature state %s, want withdrawn", f.State)
	}
	ts = r2.featureTransitions(j.NodeID)
	if last := ts[len(ts)-1]; last["target"] != "withdrawn" || last["basis"] != "issue-closed" {
		t.Errorf("audit = %v", last)
	}
}

func TestPlan_BindPullRequest(t *testing.T) { // INT-15
	t.Parallel()
	r := newRig(t)
	i, rev := r.featureHandedOff()
	ctx := t.Context()
	if err := r.svc.BindPullRequest(ctx, i.NodeID, rev, "ui", "PR_1", 7); err != nil {
		t.Fatal(err)
	}
	if err := r.svc.BindPullRequest(ctx, i.NodeID, rev, "ui", "PR_1", 7); err != nil {
		t.Errorf("a repeat of the same binding: %v", err)
	}
	for name, f := range map[string]func() error{
		"one change per pull request": func() error { return r.svc.BindPullRequest(ctx, i.NodeID, rev, "ui", "PR_2", 8) },
		"one pull request per change": func() error { return r.svc.BindPullRequest(ctx, i.NodeID, rev, "store", "PR_1", 7) },
		"not in the plan":             func() error { return r.svc.BindPullRequest(ctx, i.NodeID, rev, "nope", "PR_3", 9) },
		"bad number":                  func() error { return r.svc.BindPullRequest(ctx, i.NodeID, rev, "store", "PR_3", 0) },
		"bad change":                  func() error { return r.svc.BindPullRequest(ctx, i.NodeID, rev, "store", "", 3) },
	} {
		if err := f(); !errors.Is(err, intake.ErrInvalidDraft) {
			t.Errorf("%s: err = %v", name, err)
		}
	}
	v, _ := r.svc.Plan(ctx, i.NodeID)
	if len(v.Bindings) != 1 || v.Bindings[0] != (intake.Binding{PR: "ui", Change: "PR_1", Number: 7}) {
		t.Errorf("bindings = %+v", v.Bindings)
	}
	ts := r.featureTransitions(i.NodeID)
	if last := ts[len(ts)-1]; last["basis"] != "pr-bound" || last["change"] != "PR_1" {
		t.Errorf("audit = %v", last)
	}
	if err := r.svc.BindPullRequest(ctx, "I_none", rev, "ui", "PR_1", 7); !errors.Is(err, intake.ErrStaleDraft) {
		t.Errorf("no feature: err = %v", err)
	}
}

var _ = fmt.Sprintf

func TestPlan_ResetDropsBindings(t *testing.T) { // INT-14, INT-4
	t.Parallel()
	r := newRig(t)
	i, rev := r.featureHandedOff()
	if err := r.svc.BindPullRequest(t.Context(), i.NodeID, rev, "ui", "PR_1", 7); err != nil {
		t.Fatal(err)
	}
	before := gens(r.feat(i))["ui"]
	j := r.reclassify(i, intake.TypeFeature, "A different title")
	srev := r.proposeScenarios(j)
	r.approveAs(j, r.alice, srev)
	if got := r.feat(j).Bindings; len(got) != 0 {
		t.Errorf("bindings after a reset = %+v", got)
	}
	p := &specplan.Plan{
		Spec: []specplan.SpecItem{
			{ID: "s1", Text: "Add the switch."},
			{ID: "s2", Text: "A toggle in the header, remembered.", Scenarios: []string{"toggle", "persist"}},
		},
		PRs: []specplan.PR{
			{ID: "flag", Title: "Add the switch", SpecItems: []string{"s1"}, AddsSwitch: true},
			{ID: "header", Title: "Header toggle", DependsOn: []string{"flag"}, SpecItems: []string{"s2"}},
		},
		Complete: true, Estimate: specplan.Estimate{Tokens: 1000, CIMinutes: 10},
	}
	if _, err := r.svc.SubmitPlan(t.Context(), r.planDraft(j, "dark-mode", p)); err != nil {
		t.Fatalf("a plan that drops the earlier pull request IDs: %v", err)
	}
	v, err := r.svc.Plan(t.Context(), j.NodeID)
	if err != nil {
		t.Fatal(err)
	}
	if len(v.Bindings) != 0 {
		t.Errorf("plan bindings = %+v", v.Bindings)
	}
	if after := gens(r.feat(j))["ui"]; after < before {
		t.Errorf("history of ui went backwards: %d to %d", before, after)
	}
}

func TestPullRequestPlan_OnlyBoundSameRepoFactoryBranches(t *testing.T) { // INT-14, SEC-1
	t.Parallel()
	r := newRig(t)
	i, rev := r.featureHandedOff()
	ctx := t.Context()
	if err := r.svc.BindPullRequest(ctx, i.NodeID, rev, "ui", "PR_1", 7); err != nil {
		t.Fatal(err)
	}
	good := forge.PullRequest{Repo: r.repo, Number: 7, HeadRepo: r.repo, HeadRef: specplan.BranchName("dark-mode", "ui")}
	v, id, ok, err := r.svc.PullRequestPlan(ctx, r.repo, good)
	if err != nil || !ok || id != "ui" || v.Node != i.NodeID || v.Plan == nil {
		t.Fatalf("PullRequestPlan = %+v, %q, %t, %v, want the plan of the feature", v, id, ok, err)
	}
	tests := map[string]func(*forge.PullRequest){
		"a fork":                          func(p *forge.PullRequest) { p.HeadRepo = "other/fork" },
		"an unbound number":               func(p *forge.PullRequest) { p.Number = 8 },
		"a pull request of another repo":  func(p *forge.PullRequest) { p.Repo = "other/repo" },
		"a plan PR that is not bound":     func(p *forge.PullRequest) { p.HeadRef = specplan.BranchName("dark-mode", "store") },
		"a plan PR that does not exist":   func(p *forge.PullRequest) { p.HeadRef = specplan.BranchName("dark-mode", "nope") },
		"a key that was never reserved":   func(p *forge.PullRequest) { p.HeadRef = specplan.BranchName("other-key", "ui") },
		"a human branch":                  func(p *forge.PullRequest) { p.HeadRef = "feature/ui" },
		"a ref with a different spelling": func(p *forge.PullRequest) { p.HeadRef = "refs/heads/" + p.HeadRef },
		"a trailing slash":                func(p *forge.PullRequest) { p.HeadRef += "/" },
	}
	for name, mut := range tests {
		pr := good
		mut(&pr)
		if _, _, ok, err := r.svc.PullRequestPlan(ctx, r.repo, pr); err != nil || ok {
			t.Errorf("%s: PullRequestPlan = %t, %v, want not a factory pull request", name, ok, err)
		}
	}
	// A binding that a reset dropped is stale: the same number no longer names a plan PR.
	j := r.reclassify(i, intake.TypeFeature, "A different title")
	srev := r.proposeScenarios(j)
	r.approveAs(j, r.alice, srev)
	if _, _, ok, err := r.svc.PullRequestPlan(ctx, r.repo, good); err != nil || ok {
		t.Errorf("a stale binding: PullRequestPlan = %t, %v, want not a factory pull request", ok, err)
	}
}

func TestPlanView_IntentCarriesApprovedScenarios(t *testing.T) { // PIP-15
	t.Parallel()
	r := newRig(t)
	i, _ := r.featurePlanned()
	v, err := r.svc.Plan(t.Context(), i.NodeID)
	if err != nil {
		t.Fatal(err)
	}
	if v.Intent == nil || v.Intent.Revision == "" || len(v.Intent.Scenarios) != len(goodScenarios()) {
		t.Fatalf("intent = %+v", v.Intent)
	}
	for k, want := range goodScenarios() {
		got := v.Intent.Scenarios[k]
		if got.ID != want.ID || len(got.Then) != len(want.Then) || got.Then[0] != want.Then[0] {
			t.Errorf("scenario %d = %+v, want %+v", k, got, want)
		}
	}
	// What a caller does to the view does not reach the row.
	v.Intent.Scenarios[0].Then[0] = "changed"
	again, _ := r.svc.Plan(t.Context(), i.NodeID)
	if again.Intent.Scenarios[0].Then[0] != goodScenarios()[0].Then[0] {
		t.Error("the view shares state with the row")
	}
	// An issue row that no longer stands behind the feature carries no intent.
	r.tamperIssueApproved(i, strings.Repeat("0", 64))
	if gone, _ := r.svc.Plan(t.Context(), i.NodeID); gone.Standing || gone.Intent != nil {
		t.Errorf("not standing: standing=%v intent=%+v", gone.Standing, gone.Intent)
	}
}

func TestPlanView_HandedOff(t *testing.T) { // PIP-3, INT-5
	t.Parallel()
	for _, tc := range []struct {
		name string
		v    intake.PlanView
		want bool
	}{
		{"no commit", intake.PlanView{Revision: "r2"}, false},
		{"a stale commit", intake.PlanView{Revision: "r2", Committed: &intake.CommittedSpec{PlanRevision: "r1"}}, false},
		{"the current commit", intake.PlanView{Revision: "r2", Committed: &intake.CommittedSpec{PlanRevision: "r2"}}, true},
	} {
		if got := tc.v.HandedOff(); got != tc.want {
			t.Errorf("%s: HandedOff = %v, want %v", tc.name, got, tc.want)
		}
	}
	r := newRig(t)
	i, _ := r.featurePlanned()
	if v, _ := r.svc.Plan(t.Context(), i.NodeID); v.HandedOff() {
		t.Error("handed off before the hand-off")
	}
	r.eligible(i, head('a'))
	if res, err := r.svc.Handoff(t.Context(), i.NodeID); err != nil || !res.Committed {
		t.Fatalf("handoff: %+v %v", res, err)
	}
	if v, _ := r.svc.Plan(t.Context(), i.NodeID); !v.HandedOff() {
		t.Error("not handed off after the hand-off")
	}
	r.replan(i, "more work is needed")
	p := featurePlan()
	p.PRs[1].Title = "A different header toggle"
	if _, err := r.svc.SubmitPlan(t.Context(), r.planDraft(i, "dark-mode", p)); err != nil {
		t.Fatal(err)
	}
	if v, _ := r.svc.Plan(t.Context(), i.NodeID); v.HandedOff() {
		t.Error("a new plan revision still counts as handed off by the old commit")
	}
}

func TestPlanView_CodingReady_RefusesStaleOrPendingReplan(t *testing.T) { // INT-5
	t.Parallel()
	plan := &specplan.Plan{}
	committed := func(rev string) *intake.CommittedSpec { return &intake.CommittedSpec{PlanRevision: rev} }
	for _, tc := range []struct {
		name string
		v    intake.PlanView
		want bool
	}{
		{"no commit", intake.PlanView{Standing: true, State: "planned", Plan: plan, Revision: "r2"}, false},
		{"a commit of an older revision", intake.PlanView{Standing: true, State: "planned", Plan: plan, Revision: "r2", Committed: committed("r1")}, false},
		{"a pending replan", intake.PlanView{Standing: true, State: "planning", Plan: plan, Revision: "r2", Committed: committed("r2")}, false},
		{"not standing", intake.PlanView{State: "planned", Plan: plan, Revision: "r2", Committed: committed("r2")}, false},
		{"no plan", intake.PlanView{Standing: true, State: "planned", Revision: "r2", Committed: committed("r2")}, false},
		{"handed off and planned", intake.PlanView{Standing: true, State: "planned", Plan: plan, Revision: "r2", Committed: committed("r2")}, true},
	} {
		if got := tc.v.CodingReady(); got != tc.want {
			t.Errorf("%s: CodingReady = %v, want %v", tc.name, got, tc.want)
		}
	}
	r := newRig(t)
	i, _ := r.featurePlanned()
	if v, _ := r.svc.Plan(t.Context(), i.NodeID); v.CodingReady() || v.Repo != r.repo {
		t.Errorf("before the hand-off: CodingReady = %v, repo = %q", v.CodingReady(), v.Repo)
	}
	r.handOff(i)
	if v, _ := r.svc.Plan(t.Context(), i.NodeID); !v.CodingReady() {
		t.Error("not coding ready after the hand-off")
	}
	r.replan(i, "more work is needed")
	if v, _ := r.svc.Plan(t.Context(), i.NodeID); v.CodingReady() {
		t.Error("coding ready during a pending replan")
	}
}

func TestBindPullRequest_RefusedWhilePlanning(t *testing.T) { // INT-5, INT-15
	t.Parallel()
	r := newRig(t)
	i, rev := r.featureHandedOff()
	r.replan(i, "more work is needed")
	if err := r.svc.BindPullRequest(t.Context(), i.NodeID, rev, "ui", "PR_1", 7); !errors.Is(err, intake.ErrStaleDraft) {
		t.Errorf("binding while the feature is planning: err = %v", err)
	}
	if v, _ := r.svc.Plan(t.Context(), i.NodeID); len(v.Bindings) != 0 {
		t.Errorf("bindings = %+v", v.Bindings)
	}
	// Planned but not handed off is refused as well.
	r2 := newRig(t)
	j, jrev := r2.featurePlanned()
	if err := r2.svc.BindPullRequest(t.Context(), j.NodeID, jrev, "ui", "PR_1", 7); !errors.Is(err, intake.ErrStaleDraft) {
		t.Errorf("binding before the hand-off: err = %v", err)
	}
}

func TestBindPullRequest_StaleRevisionRace(t *testing.T) { // INT-5, SEC-10
	t.Parallel()
	r := newRig(t)
	ctx := t.Context()
	i, r1 := r.featureHandedOff()
	r.replan(i, "more work is needed")
	p := featurePlan()
	p.PRs[1].Title = "A different header toggle"
	if _, err := r.svc.SubmitPlan(ctx, r.planDraft(i, "dark-mode", p)); err != nil {
		t.Fatal(err)
	}
	r.settleAll(i)
	r2 := r.handOff(i)
	if r1 == r2 {
		t.Fatal("the replan kept the plan revision")
	}
	before := len(r.featureTransitions(i.NodeID))
	if err := r.svc.BindPullRequest(ctx, i.NodeID, r1, "ui", "PR_1", 7); !errors.Is(err, intake.ErrStaleDraft) {
		t.Fatalf("bind with the old revision: err = %v", err)
	}
	v, _ := r.svc.Plan(ctx, i.NodeID)
	if len(v.Bindings) != 0 {
		t.Errorf("bindings = %+v", v.Bindings)
	}
	pr := forge.PullRequest{Repo: r.repo, Number: 7, HeadRepo: r.repo, HeadRef: specplan.BranchName("dark-mode", "ui")}
	if _, _, ok, err := r.svc.PullRequestPlan(ctx, r.repo, pr); err != nil || ok {
		t.Errorf("PullRequestPlan after the refused bind: ok = %v, err = %v", ok, err)
	}
	if ts := r.featureTransitions(i.NodeID); len(ts) != before {
		t.Errorf("transitions %d, want %d (a refused binding wrote an entry)", len(ts), before)
	}
	if err := r.svc.BindPullRequest(ctx, i.NodeID, r2, "ui", "PR_1", 7); err != nil {
		t.Fatalf("bind with the current revision: %v", err)
	}
	if ts := r.featureTransitions(i.NodeID); ts[len(ts)-1]["basis"] != "pr-bound" {
		t.Errorf("last transition = %v", ts[len(ts)-1])
	}
}
