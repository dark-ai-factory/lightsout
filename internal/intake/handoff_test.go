// Copyright 2026 The Lightsout Authors
// SPDX-License-Identifier: Apache-2.0

package intake_test

import (
	"context"
	"errors"
	"slices"
	"strings"
	"sync"
	"testing"

	"github.com/google/go-cmp/cmp"

	"github.com/elliott-davis/lightsout/internal/forge"
	"github.com/elliott-davis/lightsout/internal/holdout"
	"github.com/elliott-davis/lightsout/internal/intake"
	"github.com/elliott-davis/lightsout/internal/specplan"
	"github.com/elliott-davis/lightsout/internal/suitecap"
)

func head(c byte) string { return strings.Repeat(string(c), 64) }

func TestHandoff_WaitsOnHoldoutAndListsBlockingIDs(t *testing.T) { // INT-9
	t.Parallel()
	r := newRig(t)
	i, _ := r.featurePlanned()
	r.ho.set(r.suite(i), holdout.SuiteStatus{Head: holdout.Revision(head('a')), Status: holdout.StatusStale, Blocking: []string{"toggle", "persist"}})
	res, err := r.svc.Handoff(t.Context(), i.NodeID)
	if err != nil {
		t.Fatal(err)
	}
	if !res.Waiting || res.Committed || !slices.Equal(res.Blocking, []string{"persist", "toggle"}) {
		t.Fatalf("result = %+v", res)
	}
	if r.com.total() != 0 {
		t.Error("a spec was committed while the suite was not eligible")
	}
	receipts := func() int {
		n := 0
		for _, c := range r.factoryComments(i) {
			if contains(c.Body, "waiting for the holdout suite") {
				n++
			}
		}
		return n
	}
	r.settleAll(i)
	if receipts() != 1 {
		t.Fatalf("%d waiting receipts", receipts())
	}
	for _, c := range r.factoryComments(i) {
		if contains(c.Body, "waiting for the holdout suite") && (!contains(c.Body, "`persist`") || !contains(c.Body, "`toggle`")) {
			t.Errorf("the receipt does not name the blocking scenarios:\n%s", c.Body)
		}
	}
	// The same list again posts nothing; a changed list posts once more.
	if _, err = r.svc.Handoff(t.Context(), i.NodeID); err != nil {
		t.Fatal(err)
	}
	r.settleAll(i)
	if receipts() != 1 {
		t.Errorf("%d waiting receipts after a repeat", receipts())
	}
	r.ho.set(r.suite(i), holdout.SuiteStatus{Head: holdout.Revision(head('a')), Status: holdout.StatusStale, Blocking: []string{"toggle"}})
	if _, err = r.svc.Handoff(t.Context(), i.NodeID); err != nil {
		t.Fatal(err)
	}
	r.settleAll(i)
	if receipts() != 2 {
		t.Errorf("%d waiting receipts after a change", receipts())
	}
	if got := r.feat(i).LastBlocking; !slices.Equal(got, []string{"toggle"}) {
		t.Errorf("last blocking = %v", got)
	}
	// A holdout that can not be read is an error, not a hand-off.
	r.ho.mu.Lock()
	r.ho.err = errors.New("holdout down")
	r.ho.mu.Unlock()
	if _, err = r.svc.Handoff(t.Context(), i.NodeID); err == nil {
		t.Error("an unreadable suite was ignored")
	}
}

// specMeta is what the hand-off renders the spec of the issue's current plan from.
func (r *rig) wantFiles(i forge.Issue) []forge.FileWrite {
	r.t.Helper()
	v, err := r.svc.Plan(r.t.Context(), i.NodeID)
	if err != nil {
		r.t.Fatal(err)
	}
	row, _ := r.mustRow(i)
	_ = row
	meta := specplan.SpecMeta{Repo: string(i.Repo), Issue: i.Number, PlanRevision: v.Revision, ScenarioRevision: v.Plan.ScenarioRevision}
	if v.Kind == "feature" {
		meta.Scenarios = goodScenarios()
	}
	files, err := specplan.SpecFiles(meta, v.Plan)
	if err != nil {
		r.t.Fatal(err)
	}
	return files
}

func TestHandoff_CommitsSpecUnderFactoryPath(t *testing.T) { // INT-5
	t.Parallel()
	r := newRig(t)
	i, rev := r.featurePlanned()
	r.eligible(i, head('a'))
	res, err := r.svc.Handoff(t.Context(), i.NodeID)
	if err != nil {
		t.Fatal(err)
	}
	wantRef := specplan.SpecRef("dark-mode", rev)
	if !res.Committed || res.Ref != wantRef || res.SHA == "" || res.Waiting {
		t.Fatalf("result = %+v, want ref %s", res, wantRef)
	}
	writes := r.com.refWrites(wantRef)
	if len(writes) != 1 {
		t.Fatalf("%d writes to %s", len(writes), wantRef)
	}
	w := writes[0]
	if diff := cmp.Diff(r.wantFiles(i), w.Files); diff != "" {
		t.Errorf("files (-want +got):\n%s", diff)
	}
	for _, f := range w.Files {
		if !strings.HasPrefix(f.Path, ".lightsout/specs/dark-mode/") {
			t.Errorf("path %s", f.Path)
		}
	}
	wantCommit := intake.SpecCommit{
		Key: "spec/" + i.NodeID + "/" + rev, Repo: i.Repo, FeatureNode: i.NodeID, Number: i.Number, SwitchKey: "dark-mode", PlanRevision: rev,
		ScenarioRevision: r.scen(i).Approved.Revision, SuiteHead: head('a'), Files: w.Files,
	}
	if diff := cmp.Diff(wantCommit, w); diff != "" {
		t.Errorf("commit (-want +got):\n%s", diff)
	}
	f := r.feat(i)
	if f.Committed == nil || f.Committed.PlanRevision != rev || f.Committed.SHA != res.SHA || f.Committed.Ref != wantRef || f.Publishing != nil {
		t.Errorf("feature row = %+v", f)
	}
	r.settleAll(i)
	found := false
	for _, c := range r.factoryComments(i) {
		if contains(c.Body, "committed the spec") && contains(c.Body, wantRef) && contains(c.Body, res.SHA) && contains(c.Body, rev) &&
			contains(c.Body, ".lightsout/specs/dark-mode/spec.md") {
			found = true
		}
	}
	if !found {
		t.Error("no hand-off receipt")
	}
	ts := r.featureTransitions(i.NodeID)
	if last := ts[len(ts)-1]; last["basis"] != "spec-committed" || last["sha"] != res.SHA {
		t.Errorf("audit = %v", last)
	}
	// A repeat is idempotent: nothing is committed again.
	again, err := r.svc.Handoff(t.Context(), i.NodeID)
	if err != nil || !again.Committed || again.SHA != res.SHA || r.com.total() != 1 {
		t.Errorf("repeat = %+v, %v; %d commits", again, err, r.com.total())
	}
}

func TestHandoff_PausedStaleHandoffNeverWins(t *testing.T) { //nolint:gocognit // three worlds, each checked the same way // INT-5
	t.Parallel()
	tests := []struct {
		name  string
		world func(r *rig, i forge.Issue) forge.Issue // changes the world while the hand-off of revision A is paused
	}{
		{"a replan and a hand-off of B", func(r *rig, i forge.Issue) forge.Issue {
			r.replan(i, "more work")
			if _, err := r.submitFeaturePlan(i, "dark-mode"); err != nil {
				r.t.Fatal(err)
			}
			return i
		}},
		{"a title edit and a re-approval", func(r *rig, i forge.Issue) forge.Issue {
			j := r.reclassify(i, intake.TypeFeature, "Edited idea")
			srev := r.proposeScenarios(j)
			r.approveAs(j, r.alice, srev)
			if _, err := r.svc.SubmitPlan(r.t.Context(), r.planDraft(j, "dark-mode", featurePlan())); err != nil {
				r.t.Fatal(err)
			}
			return j
		}},
		{"a transfer", func(r *rig, i forge.Issue) forge.Issue {
			moved, err := r.fg.TransferIssue(r.t.Context(), r.repo, i.Number, r.repo2)
			if err != nil {
				r.t.Fatal(err)
			}
			r.deliver(moved)
			r.deliver(moved)
			return moved
		}},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			t.Parallel()
			r := newRig(t)
			i, revA := r.featurePlanned()
			r.eligible(i, head('a'))
			var once sync.Once
			var after forge.Issue
			var b intake.HandoffResult
			var berr error
			r.com.mu.Lock()
			r.com.before = func(c intake.SpecCommit) {
				if c.PlanRevision != revA {
					return
				}
				once.Do(func() {
					after = tt.world(r, i)
					if tt.name == "a transfer" {
						return
					}
					r.eligible(after, head('a'))
					b, berr = r.svc.Handoff(r.t.Context(), after.NodeID)
				})
			}
			r.com.mu.Unlock()
			_, err := r.svc.Handoff(t.Context(), i.NodeID) // A, paused inside the committer
			if !errors.Is(err, intake.ErrStaleDraft) {
				t.Fatalf("the paused hand-off: err = %v, want ErrStaleDraft", err)
			}
			f := r.feat(after)
			if tt.name == "a transfer" {
				if f.Committed != nil {
					t.Errorf("committed = %+v after a transfer", f.Committed)
				}
				return
			}
			if berr != nil || !b.Committed {
				t.Fatalf("hand-off of B: %+v, %v", b, berr)
			}
			if f.Committed == nil || f.Committed.PlanRevision == revA || f.Committed.PlanRevision != f.PlanRevision || f.Committed.SHA != b.SHA {
				t.Fatalf("committed = %+v, current %s, A was %s", f.Committed, f.PlanRevision, revA)
			}
			// B's ref never holds A's files, and A's write went to A's own ref.
			for _, w := range r.com.refWrites(b.Ref) {
				if w.PlanRevision != f.PlanRevision {
					t.Errorf("a write of revision %s on B's ref", w.PlanRevision)
				}
			}
			if b.Ref == specplan.SpecRef("dark-mode", revA) {
				t.Error("B was committed under A's ref")
			}
		})
	}
}

func TestHandoff_CrashAfterCommitRecoversSameSHA(t *testing.T) { // INT-5
	t.Parallel()
	r := newRig(t)
	i, rev := r.featurePlanned()
	r.eligible(i, head('a'))
	r.com.mu.Lock()
	r.com.crashAfter = true
	r.com.mu.Unlock()
	if _, err := r.svc.Handoff(t.Context(), i.NodeID); !errors.Is(err, errCrash) {
		t.Fatalf("err = %v", err)
	}
	f := r.feat(i)
	if f.Committed != nil || f.Publishing == nil || f.Publishing.PlanRevision != rev {
		t.Fatalf("after the crash: %+v", f)
	}
	wrote := r.com.byKeyRef("spec/" + i.NodeID + "/" + rev)
	res, err := r.svc.Handoff(t.Context(), i.NodeID)
	if err != nil || !res.Committed || res.SHA != wrote.SHA || res.Ref != wrote.Ref {
		t.Fatalf("recovery = %+v, %v; the write was %+v", res, err, wrote)
	}
	if r.com.total() != 1 || len(r.com.refWrites(wrote.Ref)) != 1 {
		t.Errorf("%d commits: the retry wrote again", r.com.total())
	}
	if f = r.feat(i); f.Committed == nil || f.Committed.SHA != wrote.SHA || f.Publishing != nil {
		t.Errorf("feature row = %+v", f)
	}
}

func (c *committer) byKeyRef(key string) intake.SpecRef {
	c.mu.Lock()
	defer c.mu.Unlock()
	return c.byKey[key]
}

func TestHandoff_NewPlanRevisionRecommitted(t *testing.T) {
	t.Parallel()
	r := newRig(t)
	i, rev1 := r.featurePlanned()
	r.eligible(i, head('a'))
	first, err := r.svc.Handoff(t.Context(), i.NodeID)
	if err != nil || !first.Committed {
		t.Fatalf("%+v, %v", first, err)
	}
	r.replan(i, "more work")
	if res, herr := r.svc.Handoff(t.Context(), i.NodeID); !errors.Is(herr, intake.ErrStaleDraft) {
		t.Fatalf("hand-off with a replan pending: %+v, %v", res, herr)
	}
	rev2, err := r.submitFeaturePlan(i, "dark-mode")
	if err != nil {
		t.Fatal(err)
	}
	second, err := r.svc.Handoff(t.Context(), i.NodeID)
	if err != nil || !second.Committed || second.Ref == first.Ref || second.SHA == first.SHA {
		t.Fatalf("second = %+v, %v (first %+v)", second, err, first)
	}
	if second.Ref != specplan.SpecRef("dark-mode", rev2) || first.Ref != specplan.SpecRef("dark-mode", rev1) {
		t.Errorf("refs %s, %s", first.Ref, second.Ref)
	}
	if f := r.feat(i); f.Committed == nil || f.Committed.PlanRevision != rev2 {
		t.Errorf("committed = %+v", f.Committed)
	}
	if r.com.total() != 2 {
		t.Errorf("%d commits", r.com.total())
	}
}

func TestHandoff_TaskSkipsHoldout(t *testing.T) { // INT-9
	t.Parallel()
	r := newRig(t)
	i := r.unflaggedPlanning(intake.TypeFix)
	rev, err := r.svc.SubmitPlan(t.Context(), r.planDraft(i, "", unflaggedPlan()))
	if err != nil {
		t.Fatal(err)
	}
	res, err := r.svc.Handoff(t.Context(), i.NodeID)
	if err != nil || !res.Committed || res.Ref != specplan.SpecRef(specplan.IssueKey(i.Number), rev) {
		t.Fatalf("%+v, %v", res, err)
	}
	if r.ho.calls != 0 {
		t.Errorf("the holdout was asked %d times for an unflagged change", r.ho.calls)
	}
	w := r.com.refWrites(res.Ref)[0]
	if w.SuiteHead != "" || w.ScenarioRevision != "" || !strings.HasPrefix(w.Files[0].Path, ".lightsout/specs/issue-") {
		t.Errorf("commit = %+v", w)
	}
}

func TestHandoff_HoldoutLostDuringCommitNotRecorded(t *testing.T) { // INT-9
	t.Parallel()
	for name, after := range map[string]holdout.SuiteStatus{
		"no longer eligible": {Head: holdout.Revision(head('a')), Status: holdout.StatusStale, Blocking: []string{"toggle"}},
		"a new head":         {Head: holdout.Revision(head('b')), Status: holdout.StatusActive, Eligible: true},
	} {
		t.Run(name, func(t *testing.T) {
			t.Parallel()
			r := newRig(t)
			i, rev := r.featurePlanned()
			r.eligible(i, head('a'))
			r.com.mu.Lock()
			r.com.before = func(intake.SpecCommit) { r.ho.set(r.suite(i), after) }
			r.com.mu.Unlock()
			res, err := r.svc.Handoff(t.Context(), i.NodeID)
			if err != nil || !res.Waiting || res.Committed {
				t.Fatalf("result = %+v, %v", res, err)
			}
			f := r.feat(i)
			if f.Committed != nil || f.Publishing == nil {
				t.Errorf("feature row = %+v: the spec was recorded", f)
			}
			// When the suite is back with the head it had, the same revision commits, under the same key.
			r.com.mu.Lock()
			r.com.before = nil
			r.com.mu.Unlock()
			r.eligible(i, head('a'))
			res, err = r.svc.Handoff(t.Context(), i.NodeID)
			if err != nil || !res.Committed || res.Ref != specplan.SpecRef("dark-mode", rev) || r.com.total() != 1 {
				t.Errorf("result = %+v, %v, %d commits", res, err, r.com.total())
			}
		})
	}
}

func TestHandoff_RefusesForeignIssue(t *testing.T) { // SEC-11
	t.Parallel()
	r := newRig(t)
	i, _ := r.featurePlanned()
	r.eligible(i, head('a'))
	// A forge that answers for another issue is not trusted.
	if _, err := r.svc.Handoff(t.Context(), "I_not_a_node"); !errors.Is(err, intake.ErrStaleDraft) {
		t.Errorf("unknown node: err = %v", err)
	}
	if r.com.total() != 0 {
		t.Error("a commit was made")
	}
}

func TestHandoff_UnprocessedEditOrCloseIsStale(t *testing.T) { // INT-9, SEC-10
	t.Parallel()
	for name, act := range unprocessed() {
		t.Run(name, func(t *testing.T) {
			t.Parallel()
			r := newRig(t)
			i, _ := r.featurePlanned()
			r.eligible(i, head('a'))
			act(r, i)
			if _, err := r.svc.Handoff(t.Context(), i.NodeID); !errors.Is(err, intake.ErrStaleDraft) {
				t.Fatalf("err = %v, want ErrStaleDraft", err)
			}
			if r.com.total() != 0 {
				t.Error("a spec was committed for an issue with an unprocessed edit or close")
			}
			if r.feat(i).Committed != nil {
				t.Error("a commit was recorded")
			}
		})
	}
	t.Run("changed during the commit", func(t *testing.T) {
		t.Parallel()
		r := newRig(t)
		i, _ := r.featurePlanned()
		r.eligible(i, head('a'))
		r.com.mu.Lock()
		r.com.before = func(intake.SpecCommit) {
			if err := r.fg.EditIssueTitle(t.Context(), i.Repo, i.Number, "Edited while committing"); err != nil {
				t.Error(err)
			}
		}
		r.com.mu.Unlock()
		if _, err := r.svc.Handoff(t.Context(), i.NodeID); !errors.Is(err, intake.ErrStaleDraft) {
			t.Fatalf("err = %v, want ErrStaleDraft", err)
		}
		if r.feat(i).Committed != nil {
			t.Error("a commit was recorded for an issue edited during the commit")
		}
	})
}

func TestHandoff_ConcurrentHandoffsRecordOnce(t *testing.T) { // INT-5, NFR-4
	t.Parallel()
	r := newRig(t)
	i, _ := r.featurePlanned()
	r.eligible(i, head('a'))
	var inner intake.HandoffResult
	var innerErr error
	ran := false
	r.com.mu.Lock()
	r.com.before = func(intake.SpecCommit) {
		if ran {
			return
		}
		ran = true
		inner, innerErr = r.svc.Handoff(t.Context(), i.NodeID)
	}
	r.com.mu.Unlock()
	outer, err := r.svc.Handoff(t.Context(), i.NodeID)
	if err != nil || innerErr != nil {
		t.Fatalf("outer %v, inner %v", err, innerErr)
	}
	r.settleAll(i)
	if !outer.Committed || !inner.Committed || outer.SHA != inner.SHA || outer.Ref != inner.Ref || outer.SHA == "" {
		t.Errorf("outer %+v, inner %+v", outer, inner)
	}
	receipts := 0
	for _, c := range r.factoryComments(i) {
		if contains(c.Body, "committed the spec") {
			receipts++
		}
	}
	records := 0
	for _, a := range r.featureTransitions(i.NodeID) {
		if a["basis"] == "spec-committed" {
			records++
		}
	}
	if receipts != 1 || records != 1 {
		t.Errorf("%d receipts, %d audit records, want 1 each", receipts, records)
	}
}

func TestHandoff_CappedSuiteReceiptCarriesRaiseCommand(t *testing.T) { // PIP-15, INT-9
	t.Parallel()
	r := newRig(t)
	i, _ := r.featurePlanned()
	stuck := func(limit int) holdout.SuiteStatus {
		return holdout.SuiteStatus{Status: holdout.StatusFrozen, Limit: limit, AtLimit: true, NeedsSuccessor: true, Blocking: []string{"toggle"}}
	}
	receipts := func() []string {
		var out []string
		for _, c := range r.factoryComments(i) {
			if contains(c.Body, "waiting for the holdout suite") {
				out = append(out, c.Body)
			}
		}
		return out
	}
	handoff := func() {
		t.Helper()
		if res, err := r.svc.Handoff(t.Context(), i.NodeID); err != nil || !res.Waiting {
			t.Fatalf("handoff = %+v, %v", res, err)
		}
		r.settleAll(i)
	}
	r.ho.set(r.suite(i), stuck(holdout.BaseRevisionLimit))
	handoff()
	got := receipts()
	if len(got) != 1 {
		t.Fatalf("%d receipts", len(got))
	}
	want := "/lightsout raise-suite-cap " + suitecap.Revision(i.NodeID, r.suite(i), holdout.BaseRevisionLimit)
	if !contains(got[0], want) || !contains(got[0], "can raise the limit by 16") {
		t.Errorf("the receipt lacks the raise command %q:\n%s", want, got[0])
	}
	handoff() // the same limit and list again: nothing new
	if n := len(receipts()); n != 1 {
		t.Errorf("%d receipts after a repeat", n)
	}
	r.ho.set(r.suite(i), stuck(48)) // a raise: the same blocking list, another limit
	handoff()
	got = receipts()
	if len(got) != 2 || !contains(got[1], suitecap.Revision(i.NodeID, r.suite(i), 48)) {
		t.Fatalf("receipts after a raise: %d\n%v", len(got), got)
	}
	r.ho.set(r.suite(i), stuck(holdout.MaxRevisions)) // the ceiling: no command, a re-file sentence
	handoff()
	got = receipts()
	if len(got) != 3 || contains(got[2], "/lightsout") || !contains(got[2], "filed again as a new issue") {
		t.Fatalf("receipt at the ceiling:\n%v", got)
	}
	if f := r.feat(i); f.LastCapped != holdout.MaxRevisions {
		t.Errorf("last capped = %d", f.LastCapped)
	}
}

func TestHandoff_TransientIneligibilityAtLimitHasNoCappedSection(t *testing.T) { // PIP-15, INT-9
	t.Parallel()
	r := newRig(t)
	i, _ := r.featurePlanned()
	// At the limit and ineligible, but only for a reason that clears without a new revision (a pending intent edit).
	r.ho.set(r.suite(i), holdout.SuiteStatus{
		Status: holdout.StatusActive, Limit: holdout.BaseRevisionLimit, AtLimit: true, Blocking: []string{"toggle"},
	})
	if res, err := r.svc.Handoff(t.Context(), i.NodeID); err != nil || !res.Waiting {
		t.Fatalf("handoff = %+v, %v", res, err)
	}
	r.settleAll(i)
	var got []string
	for _, c := range r.factoryComments(i) {
		if contains(c.Body, "waiting for the holdout suite") {
			got = append(got, c.Body)
		}
	}
	if len(got) != 1 {
		t.Fatalf("%d waiting receipts, want 1", len(got))
	}
	if contains(got[0], "raise-suite-cap") || contains(got[0], "holds the most revisions") || contains(got[0], "raise the limit") {
		t.Errorf("the receipt has a capped section:\n%s", got[0])
	}
	if f := r.feat(i); f.LastCapped != 0 {
		t.Errorf("last capped = %d, want 0", f.LastCapped)
	}
}

// failingIntents wraps an intent source that a test can fail and restore.
type failingIntents struct {
	inner holdout.IntentSource
	mu    sync.Mutex
	err   error
}

func (f *failingIntents) Current(ctx context.Context, suite holdout.SuiteID) (holdout.IntentState, error) {
	f.mu.Lock()
	err := f.err
	f.mu.Unlock()
	if err != nil {
		return holdout.IntentState{}, err
	}
	return f.inner.Current(ctx, suite) //nolint:wrapcheck // a test wrapper passes the inner source's answer through
}

func (f *failingIntents) fail(err error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.err = err
}

func (f *failingIntents) clear() { f.fail(nil) }

// handoffOverFailingIntents builds the store over a failing wrapper and makes the suite eligible, or, with a
// rejection, leaves it ineligible with blocking ids.
//
// With a rejection, the head is a proposed successor of an approved revision after a rejected one, so the suite is
// ineligible and Status reports the rejected ids as blocking (Status clears Blocking only for an eligible head).
// The returned func approves that pending head; it is a no-op without a rejection.
func handoffOverFailingIntents(t *testing.T, withRejection bool) (*rig, forge.Issue, string, *failingIntents, func()) {
	t.Helper()
	r := newRig(t)
	i, rev := r.featurePlanned()
	fi := &failingIntents{inner: r.svc}
	store, _, bundle := holdoutOverWith(t, r, i, r.intent(i).Approved, fi)
	r.ho.mu.Lock()
	r.ho.inner = intake.HoldoutView{Store: store, Credential: "scheduler"}
	r.ho.mu.Unlock()
	suite := r.suite(i)
	ctx := t.Context()
	intentRev := r.intent(i).Approved
	head, err := store.Propose(ctx, "qe", bundle)
	if err != nil {
		t.Fatalf("propose: %v", err)
	}
	if _, err = store.Review(ctx, "reviewer", holdout.ReviewRequest{Suite: suite, Revision: head, IntentRevision: intentRev, Verdict: holdout.VerdictApprove}); err != nil {
		t.Fatalf("approve: %v", err)
	}
	approvePending := func() {}
	if withRejection {
		succ := bundle
		succ.Parent = head
		succ.Files = []holdout.File{{Path: "tests/a_test.go", Mode: 0o644, Kind: holdout.KindTest, Bytes: []byte("package b")}}
		next, perr := store.Propose(ctx, "qe", succ)
		if perr != nil {
			t.Fatalf("propose successor: %v", perr)
		}
		// Rejecting the head moves it back to the approved parent and records the rejected ids.
		if _, err = store.Review(ctx, "reviewer", holdout.ReviewRequest{
			Suite: suite, Revision: next, IntentRevision: intentRev, Verdict: holdout.VerdictReject,
			Mismatched: []string{"toggle"}, Reason: "does not match",
		}); err != nil {
			t.Fatalf("reject: %v", err)
		}
		succ.Files = []holdout.File{{Path: "tests/a_test.go", Mode: 0o644, Kind: holdout.KindTest, Bytes: []byte("package c")}}
		pending, perr := store.Propose(ctx, "qe", succ)
		if perr != nil {
			t.Fatalf("propose replacement: %v", perr)
		}
		approvePending = func() {
			t.Helper()
			if _, aerr := store.Review(ctx, "reviewer", holdout.ReviewRequest{Suite: suite, Revision: pending, IntentRevision: intentRev, Verdict: holdout.VerdictApprove}); aerr != nil {
				t.Fatalf("approve replacement: %v", aerr)
			}
		}
	}
	return r, i, rev, fi, approvePending
}

// assertNoReceipts fails if a waiting or committed receipt was posted.
func assertNoReceipts(t *testing.T, r *rig, i forge.Issue) {
	t.Helper()
	r.settleAll(i)
	comments := r.factoryComments(i)
	for j := range comments {
		if body := comments[j].Body; contains(body, "waiting for the holdout suite") || contains(body, "committed the spec") {
			t.Errorf("a receipt was posted for a failed hand-off:\n%s", body)
		}
	}
}

// handoffIntentFailureBeforeCommit fails the intent source on a suite that is ineligible with blocking ids.
func handoffIntentFailureBeforeCommit(t *testing.T) {
	t.Parallel()
	r, i, _, fi, approve := handoffOverFailingIntents(t, true)
	st, serr := r.ho.Status(t.Context(), r.suite(i))
	if serr != nil || st.Eligible || len(st.Blocking) != 1 {
		t.Fatalf("fixture status: %+v, %v; want ineligible with one blocking id", st, serr)
	}
	fi.fail(errors.New("intent source down"))
	res, err := r.svc.Handoff(t.Context(), i.NodeID)
	if !errors.Is(err, holdout.ErrIntentUnavailable) {
		t.Fatalf("handoff: %+v, %v; want ErrIntentUnavailable", res, err)
	}
	if diff := cmp.Diff(intake.HandoffResult{}, res); diff != "" {
		t.Errorf("result (-want +got):\n%s", diff)
	}
	if r.com.total() != 0 {
		t.Error("a spec was committed while the intent source failed")
	}
	assertNoReceipts(t, r, i)
	if got := r.feat(i).LastBlocking; len(got) != 0 {
		t.Errorf("last blocking = %v, want none", got)
	}
	fi.clear()
	approve()
	if res, err = r.svc.Handoff(t.Context(), i.NodeID); err != nil || !res.Committed {
		t.Fatalf("handoff after the outage: %+v, %v", res, err)
	}
}

// A failing intent source is a retryable outage, not a holdout wait: the hand-off returns the error with no
// receipt and no record, and a later hand-off commits the spec once (INT-5, INT-9).
func TestHandoff_IntentSourceFailureIsAnErrorNotAWait(t *testing.T) { // INT-5, INT-9
	t.Parallel()
	t.Run("before the commit", handoffIntentFailureBeforeCommit)
	t.Run("after the commit", func(t *testing.T) {
		t.Parallel()
		r, i, rev, fi, _ := handoffOverFailingIntents(t, false)
		r.com.before = func(intake.SpecCommit) { fi.fail(errors.New("intent source down")) }
		res, err := r.svc.Handoff(t.Context(), i.NodeID)
		if !errors.Is(err, holdout.ErrIntentUnavailable) || res.Waiting {
			t.Fatalf("handoff: %+v, %v; want ErrIntentUnavailable and no wait", res, err)
		}
		if r.feat(i).Committed != nil {
			t.Error("the feature row records a commit although the hand-off failed")
		}
		assertNoReceipts(t, r, i)
		fi.clear()
		r.com.before = nil
		res, err = r.svc.Handoff(t.Context(), i.NodeID)
		if err != nil || !res.Committed {
			t.Fatalf("handoff after the outage: %+v, %v", res, err)
		}
		ref := specplan.SpecRef("dark-mode", rev)
		if n := len(r.com.refWrites(ref)); n != 1 {
			t.Errorf("%d writes to %s, want 1", n, ref)
		}
		r.settleAll(i)
		n := 0
		for _, c := range r.factoryComments(i) {
			if contains(c.Body, "committed the spec") {
				n++
			}
		}
		if n != 1 {
			t.Errorf("%d committed-the-spec receipts, want 1", n)
		}
	})
}
