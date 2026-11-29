// Copyright 2026 The Lightsout Authors
// SPDX-License-Identifier: Apache-2.0

package union_test

import (
	"errors"
	"fmt"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/elliott-davis/lightsout/internal/candidate"
	"github.com/elliott-davis/lightsout/internal/nonswitch"
	"github.com/elliott-davis/lightsout/internal/union"
)

var expandMerge = sha(14)

func failUnit(j union.Job) candidate.Conclusion {
	if j.Gate.CheckID == "unit" {
		// Neutral blocks the gate but is no definite failure: the train is carried, and starts no recovery.
		return candidate.ConclusionNeutral
	}
	return candidate.ConclusionSuccess
}

func TestExpandEvidence_EarliestQualifiedNotBlocked(t *testing.T) { // PIP-9
	t.Parallel()
	r, a := oneFeatureTrain(t)
	ctx := t.Context()
	rec := nonswitch.Record{Change: "expand-change", PR: 7}
	// Nothing qualified yet: no evidence, and no error.
	ev, err := r.svc.ExpandEvidence(ctx, r.repo, rec, expandMerge)
	if err != nil || ev.Train != "" || ev.Qualified || ev.Record.Change != "expand-change" || ev.MergeSHA != expandMerge {
		t.Fatalf("evidence = %+v, %v", ev, err)
	}
	// t1 contains the merge and is blocked.
	r.startTrain()
	r.ci(failUnit)
	t1 := r.finishTrain()
	if t1.State != "blocked" {
		t.Fatalf("t1 = %s", t1.State)
	}
	if ev, err = r.svc.ExpandEvidence(ctx, r.repo, rec, expandMerge); err != nil || ev.Train != "" || ev.Qualified {
		t.Errorf("a blocked train is evidence: %+v, %v", ev, err)
	}
	// t2 contains it too and qualifies: it is the answer.
	r.pass(a, "run-a2")
	r.clock.Advance(2 * time.Hour)
	r.ci(allSuccess)
	r.mustReread()
	t2 := r.finishTrain()
	if t2.State != "qualified" {
		t.Fatalf("t2 = %s", t2.State)
	}
	ev, err = r.svc.ExpandEvidence(ctx, r.repo, rec, expandMerge)
	if err != nil || ev.Train != t2.ID || ev.Qualification != t2.Legs["exact"] || !ev.Qualified {
		t.Fatalf("evidence = %+v, %v; want the qualified train %s", ev, err, t2.ID)
	}
	// A commit that train does not contain is not covered by it.
	r.anc.denyPair(sha(15), sha(3))
	if ev, _ = r.svc.ExpandEvidence(ctx, r.repo, rec, sha(15)); ev.Train != "" {
		t.Errorf("evidence for a commit the candidate lacks: %+v", ev)
	}
	if _, err = r.svc.ExpandEvidence(ctx, r.repo, rec, "main"); err == nil {
		t.Error("a branch name was accepted as a merge")
	}
}

func TestExpand_PendingExpandTriggersTrain(t *testing.T) { // PIP-9
	t.Parallel()
	r := newRig(t)
	ctx := t.Context()
	// No feature at all: only an expand merge waiting.
	if _, err := r.svc.AssignContractTrain(ctx, r.repo, "contract-change", expandMerge); !errors.Is(err, union.ErrExpandNotQualified) {
		t.Fatalf("err = %v, want ErrExpandNotQualified", err)
	}
	if _, err := r.svc.AssignContractTrain(ctx, r.repo, "contract-change", expandMerge); !errors.Is(err, union.ErrExpandNotQualified) {
		t.Fatalf("err = %v", err)
	}
	if n := len(r.sched().ExpandPending); n != 1 {
		t.Fatalf("expand queue = %d, want one: queueing is idempotent", n)
	}
	v := r.startTrain()
	if got := r.cands.last().Contains; !slices.Equal(got, []string{expandMerge}) {
		t.Errorf("Contains = %v, want the expand merge", got)
	}
	if len(v.Features) != 0 || len(v.Manifests) != 1 {
		t.Errorf("train = %+v: with no feature every leg is the release defaults", v)
	}
	// While the merge is in a running train it is still not qualified.
	if _, err := r.svc.AssignContractTrain(ctx, r.repo, "contract-change", expandMerge); !errors.Is(err, union.ErrExpandNotQualified) {
		t.Fatalf("err = %v while the train runs", err)
	}
	r.ci(allSuccess)
	done := r.finishTrain()
	if done.State != "qualified" {
		t.Fatalf("state = %s", done.State)
	}
	if e := r.sched().ExpandPending; len(e) != 1 || e[0].Train != done.ID || e[0].Manifest != done.Legs["exact"] {
		t.Errorf("expand queue = %+v, want the entry resolved by the train", e)
	}
	// Now the contract phase gets a train strictly later than the expand train.
	assigned, err := r.svc.AssignContractTrain(ctx, r.repo, "contract-change", expandMerge)
	if err != nil {
		t.Fatal(err)
	}
	if assigned != "t:"+repoHex(r.repo)+":2" || assigned == done.ID {
		t.Errorf("assigned = %q, want the train after %s", assigned, done.ID)
	}
	again, err := r.svc.AssignContractTrain(ctx, r.repo, "contract-change", expandMerge)
	if err != nil || again != assigned {
		t.Errorf("assigning again = %q, %v: it is idempotent by change", again, err)
	}
	if e := r.sched().ExpandPending; len(e) != 0 {
		t.Errorf("the assigned merge is still queued: %+v", e)
	}
	if a := r.sched().ContractAssignments; len(a) != 1 || a[0].ExpandTrain != done.ID || a[0].Train != assigned {
		t.Errorf("assignments = %+v", a)
	}
	// An unqualified expand merge elsewhere is not assigned, and a bad input is refused.
	for _, bad := range []struct{ change, sha string }{{"", expandMerge}, {"c", "main"}, {"c", ""}} {
		if _, err = r.svc.AssignContractTrain(ctx, r.repo, bad.change, bad.sha); err == nil || errors.Is(err, union.ErrExpandNotQualified) {
			t.Errorf("AssignContractTrain(%q, %q) = %v", bad.change, bad.sha, err)
		}
	}
}

func TestAssignContractTrain_RefusesSameOrUnqualifiedExpandTrain(t *testing.T) { // PIP-9
	t.Parallel()
	r, a := oneFeatureTrain(t)
	ctx := t.Context()
	r.startTrain()
	r.ci(failUnit)
	if v := r.finishTrain(); v.State != "blocked" {
		t.Fatalf("state = %s", v.State)
	}
	// The only train that contains the expand merge is blocked: no assignment, and the merge waits.
	train, err := r.svc.AssignContractTrain(ctx, r.repo, "c1", expandMerge)
	if !errors.Is(err, union.ErrExpandNotQualified) || train != "" {
		t.Fatalf("assigned %q, %v to a change whose expand train is blocked", train, err)
	}
	if len(r.sched().ContractAssignments) != 0 || len(r.sched().ExpandPending) != 1 {
		t.Errorf("schedule = %+v", r.sched())
	}
	// A qualified train later: assigned after it, never the same train.
	r.pass(a, "run-a2")
	r.clock.Advance(2 * time.Hour)
	r.ci(allSuccess)
	r.mustReread()
	q := r.finishTrain()
	if q.State != "qualified" {
		t.Fatalf("state = %s", q.State)
	}
	train, err = r.svc.AssignContractTrain(ctx, r.repo, "c1", expandMerge)
	if err != nil || train == q.ID || !strings.HasSuffix(train, ":3") {
		t.Fatalf("assigned %q, %v; want a train after %s", train, err, q.ID)
	}
	// The assigned train is skipped (nothing joins it): the change is assigned again, to a later one.
	r.clock.Advance(2 * time.Hour)
	r.mustReread()
	r.wantState(3, "skipped")
	next, err := r.svc.AssignContractTrain(ctx, r.repo, "c1", expandMerge)
	if err != nil || !strings.HasSuffix(next, ":4") {
		t.Errorf("reassigned = %q, %v, want train 4", next, err)
	}
	// A train that ran keeps its assignment.
	r.pass(a, "run-a3")
	r.clock.Advance(2 * time.Hour)
	r.ci(allSuccess)
	r.mustReread()
	r.wantState(4, "running")
	if kept, err := r.svc.AssignContractTrain(ctx, r.repo, "c1", expandMerge); err != nil || kept != next {
		t.Errorf("assignment of a train that ran = %q, %v, want %q", kept, err, next)
	}
}

func TestTrain_NeverHoldsBothPhases(t *testing.T) { // PIP-9
	t.Parallel()
	hexid := func(r *rig, n int) string { return "t:" + repoHex(r.repo) + ":" + string(rune('0'+n)) }
	tests := map[string]func(r *rig) (expand, contract string){
		"the expand train is the contract train": func(r *rig) (string, string) { return hexid(r, 2), hexid(r, 2) },
		"the expand train is later":              func(r *rig) (string, string) { return hexid(r, 3), hexid(r, 2) },
		"the expand train never qualified":       func(r *rig) (string, string) { return hexid(r, 1), hexid(r, 2) },
		"the expand train is not a train":        func(r *rig) (string, string) { return "t:forged:1", hexid(r, 2) },
	}
	for name, mk := range tests {
		t.Run(name, func(t *testing.T) {
			t.Parallel()
			r := newRig(t)
			r.mustReread() // train 1 is skipped: the schedule row exists
			expand, contract := mk(r)
			r.tamper("sched:"+repoHex(r.repo), func(m jsonObject) {
				m.set("contract_assignments", []any{map[string]any{"change": "c", "expand_merge": expandMerge, "expand_train": expand, "train": contract}})
			})
			a := r.newFeature("a", "featA")
			r.pass(a, "run-a")
			r.clock.Advance(2 * time.Hour)
			r.mustReread()
			v := r.wantState(2, "aborted")
			if v.Reason != "both-phases" || len(r.disp.all()) != 0 {
				t.Errorf("reason = %q, jobs = %d", v.Reason, len(r.disp.all()))
			}
		})
	}
}

// evictTrain1 runs a qualified train 1 that contains the expand merge, then 64 more qualified trains of a candidate
// that does not contain it, so the schedule's index of finished trains no longer holds train 1.
func evictTrain1(t *testing.T, r *rig) trainView {
	t.Helper()
	ctx := t.Context()
	a := r.newFeature("a", "featA")
	b := r.newFeature("b", "featB")
	if _, err := r.svc.AssignContractTrain(ctx, r.repo, "contract-change", expandMerge); !errors.Is(err, union.ErrExpandNotQualified) {
		t.Fatalf("err = %v, want ErrExpandNotQualified", err)
	}
	r.pass(a, "run-a")
	r.ci(allSuccess)
	r.startTrain()
	v1 := r.finishTrain()
	if v1.State != "qualified" {
		t.Fatalf("train 1 = %s", v1.State)
	}
	r.cands.set(union.Candidate{SHA: sha(4), ArtifactDigest: digest(2)}, nil)
	r.trees.set(sha(4), mkTree(t, r.flags))
	r.anc.denyPair(expandMerge, sha(4))
	for i := range union.MaxFinished {
		r.pass(b, fmt.Sprintf("run-b-%d", i))
		r.clock.Advance(3 * time.Hour)
		r.startTrain()
		if v := r.finishTrain(); v.State != "qualified" {
			t.Fatalf("train %d = %s", v.Seq, v.State)
		}
	}
	if fin := r.sched().Finished; len(fin) != union.MaxFinished || fin[0].ID == v1.ID {
		t.Fatalf("train 1 is still in the index of %d trains", len(fin))
	}
	return v1
}

func TestExpand_EvidenceSurvivesIndexEviction(t *testing.T) { // PIP-9
	t.Parallel()
	r := newRig(t)
	ctx := t.Context()
	v1 := evictTrain1(t, r)
	ev, err := r.svc.ExpandEvidence(ctx, r.repo, nonswitch.Record{Change: "expand-change", PR: 7}, expandMerge)
	if err != nil || !ev.Qualified || ev.Train != v1.ID || ev.Qualification != v1.Legs["exact"] {
		t.Fatalf("evidence = %+v, %v; want train 1 %s", ev, err, v1.ID)
	}
	// The contract change is assigned after it, though the index no longer holds the expand train.
	train, err := r.svc.AssignContractTrain(ctx, r.repo, "contract-change", expandMerge)
	if err != nil || train != trainID(r, r.sched().Seq+1) {
		t.Fatalf("assigned %q, %v", train, err)
	}
	// And still, once the change is assigned and the queue entry is gone.
	ev, err = r.svc.ExpandEvidence(ctx, r.repo, nonswitch.Record{Change: "expand-change", PR: 7}, expandMerge)
	if err != nil || !ev.Qualified || ev.Train != v1.ID {
		t.Errorf("evidence after the assignment = %+v, %v", ev, err)
	}
}

func TestTrain_EvictedExpandTrainIsNotBothPhases(t *testing.T) { // PIP-9
	t.Parallel()
	r := newRig(t)
	ctx := t.Context()
	a := r.newFeature("a", "featA")
	r.pass(a, "run-a")
	r.ci(allSuccess)
	if _, err := r.svc.AssignContractTrain(ctx, r.repo, "c", expandMerge); !errors.Is(err, union.ErrExpandNotQualified) {
		t.Fatal(err)
	}
	r.startTrain()
	v1 := r.finishTrain()
	if v1.State != "qualified" {
		t.Fatalf("train 1 = %s", v1.State)
	}
	assigned, err := r.svc.AssignContractTrain(ctx, r.repo, "c", expandMerge)
	if err != nil || assigned != trainID(r, 2) {
		t.Fatalf("assigned %q, %v", assigned, err)
	}
	// The index no longer holds the expand train: the train row still says it qualified.
	r.tamper("sched:"+repoHex(r.repo), func(m jsonObject) { m.set("finished", []any{}) })
	b := r.newFeature("b", "featB")
	r.pass(b, "run-b")
	r.clock.Advance(3 * time.Hour)
	r.mustReread()
	if v := r.wantState(2, "running"); v.Reason == "both-phases" {
		t.Errorf("train 2 = %+v", v)
	}
	// An expand train that never qualified is still a both-phases abort, index or not.
	r.tamper("sched:"+repoHex(r.repo), func(m jsonObject) {
		m.set("contract_assignments", []any{map[string]any{"change": "c2", "expand_merge": expandMerge, "expand_train": trainID(r, 5), "train": trainID(r, 3)}})
	})
	r.finishTrain()
	r.pass(b, "run-b2")
	r.clock.Advance(3 * time.Hour)
	r.mustReread()
	if v := r.wantState(3, "aborted"); v.Reason != "both-phases" {
		t.Errorf("train 3 = %s %q, want a both-phases abort for an expand train that is not a finished one", v.State, v.Reason)
	}
}

func TestExpand_ResolvedEntriesDoNotFillQueue(t *testing.T) { // PIP-9
	t.Parallel()
	r := newRigWith(t, rigOpts{cfg: func(c *union.Config) { c.MaxExpand = 2 }})
	ctx := t.Context()
	merge := func(i int) string { return fmt.Sprintf("%040x", i) }
	r.anc.denyPair(merge(3), sha(3)) // no train contains the third merge
	for i := 1; i <= 2; i++ {
		if _, err := r.svc.AssignContractTrain(ctx, r.repo, fmt.Sprintf("c%d", i), merge(i)); !errors.Is(err, union.ErrExpandNotQualified) {
			t.Fatalf("queue %d: %v", i, err)
		}
	}
	if _, err := r.svc.AssignContractTrain(ctx, r.repo, "c3", merge(3)); !errors.Is(err, union.ErrExpandFull) {
		t.Fatalf("a third waiting merge: err = %v, want ErrExpandFull", err)
	}
	r.startTrain()
	r.ci(allSuccess)
	if v := r.finishTrain(); v.State != "qualified" {
		t.Fatalf("train = %s", v.State)
	}
	// Both are resolved now: they wait for nothing, and the queue takes more.
	if _, err := r.svc.AssignContractTrain(ctx, r.repo, "c3", merge(3)); !errors.Is(err, union.ErrExpandNotQualified) {
		t.Errorf("after the train resolved the queue: err = %v, want the merge queued", err)
	}
}

func TestExpand_ResolvedEntriesAreBounded(t *testing.T) { // PIP-9
	t.Parallel()
	r := newRig(t)
	ctx := t.Context()
	n := union.MaxResolvedExpand + 20
	merge := func(i int) string { return fmt.Sprintf("%040x", i) }
	for i := 1; i <= n; i++ {
		if _, err := r.svc.AssignContractTrain(ctx, r.repo, fmt.Sprintf("c%d", i), merge(i)); !errors.Is(err, union.ErrExpandNotQualified) {
			t.Fatalf("queue %d: %v", i, err)
		}
	}
	r.startTrain()
	r.ci(allSuccess)
	if v := r.finishTrain(); v.State != "qualified" {
		t.Fatalf("train = %s", v.State)
	}
	e := r.sched().ExpandPending
	if len(e) != union.MaxResolvedExpand {
		t.Fatalf("%d resolved entries kept, want the bound %d", len(e), union.MaxResolvedExpand)
	}
	if e[len(e)-1].ExpandMerge != merge(n) || e[0].ExpandMerge != merge(n-union.MaxResolvedExpand+1) {
		t.Errorf("kept %s .. %s: the oldest should be dropped", e[0].ExpandMerge, e[len(e)-1].ExpandMerge)
	}
}
