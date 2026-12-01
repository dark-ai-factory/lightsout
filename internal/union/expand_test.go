// Copyright 2026 The Lightsout Authors
// SPDX-License-Identifier: Apache-2.0

package union_test

import (
	"bytes"
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"slices"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/google/go-cmp/cmp"

	"github.com/elliott-davis/lightsout/internal/candidate"
	"github.com/elliott-davis/lightsout/internal/nonswitch"
	"github.com/elliott-davis/lightsout/internal/store"
	"github.com/elliott-davis/lightsout/internal/store/memstore"
	"github.com/elliott-davis/lightsout/internal/union"
	"github.com/elliott-davis/lightsout/internal/verify"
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
	// Nothing qualified yet: no evidence, and no error.
	ev, err := r.svc.ExpandEvidence(ctx, r.repo, r.expandFor(expandMerge))
	if err != nil || ev.Train != "" || ev.Qualified || ev.Record.Change != r.expandRecordOf(expandMerge).Change || ev.MergeSHA != expandMerge {
		t.Fatalf("evidence = %+v, %v", ev, err)
	}
	// t1 contains the merge and is blocked.
	r.startTrain()
	r.ci(failUnit)
	t1 := r.finishTrain()
	if t1.State != "blocked" {
		t.Fatalf("t1 = %s", t1.State)
	}
	if ev, err = r.svc.ExpandEvidence(ctx, r.repo, r.expandFor(expandMerge)); err != nil || ev.Train != "" || ev.Qualified {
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
	ev, err = r.svc.ExpandEvidence(ctx, r.repo, r.expandFor(expandMerge))
	if err != nil || ev.Train != t2.ID || ev.Qualification != t2.Legs["exact"] || !ev.Qualified {
		t.Fatalf("evidence = %+v, %v; want the qualified train %s", ev, err, t2.ID)
	}
	// A commit that train does not contain is not covered by it.
	r.anc.denyPair(sha(15), sha(3))
	if ev, _ = r.svc.ExpandEvidence(ctx, r.repo, r.expandFor(sha(15))); ev.Train != "" {
		t.Errorf("evidence for a commit the candidate lacks: %+v", ev)
	}
	if _, err = r.svc.ExpandEvidence(ctx, r.repo, 0); err == nil {
		t.Error("pull request 0 was accepted")
	}
}

func TestExpand_PendingExpandTriggersTrain(t *testing.T) { // PIP-9
	t.Parallel()
	r := newRig(t)
	ctx := t.Context()
	// No feature at all: only an expand merge waiting.
	if _, err := r.assign(ctx, "contract-change", expandMerge); !errors.Is(err, union.ErrExpandNotQualified) {
		t.Fatalf("err = %v, want ErrExpandNotQualified", err)
	}
	if _, err := r.assign(ctx, "contract-change", expandMerge); !errors.Is(err, union.ErrExpandNotQualified) {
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
	if _, err := r.assign(ctx, "contract-change", expandMerge); !errors.Is(err, union.ErrExpandNotQualified) {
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
	assigned, err := r.assign(ctx, "contract-change", expandMerge)
	if err != nil {
		t.Fatal(err)
	}
	if assigned != "t:"+repoHex(r.repo)+":2" || assigned == done.ID {
		t.Errorf("assigned = %q, want the train after %s", assigned, done.ID)
	}
	again, err := r.assign(ctx, "contract-change", expandMerge)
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
		if _, err = r.assign(ctx, bad.change, bad.sha); err == nil || errors.Is(err, union.ErrExpandNotQualified) {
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
	train, err := r.assign(ctx, "c1", expandMerge)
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
	train, err = r.assign(ctx, "c1", expandMerge)
	if err != nil || train == q.ID || !strings.HasSuffix(train, ":3") {
		t.Fatalf("assigned %q, %v; want a train after %s", train, err, q.ID)
	}
	// The assigned train is skipped (nothing joins it): the change is assigned again, to a later one.
	r.clock.Advance(2 * time.Hour)
	r.mustReread()
	r.wantState(3, "skipped")
	next, err := r.assign(ctx, "c1", expandMerge)
	if err != nil || !strings.HasSuffix(next, ":4") {
		t.Errorf("reassigned = %q, %v, want train 4", next, err)
	}
	// A train that ran keeps its assignment.
	r.pass(a, "run-a3")
	r.clock.Advance(2 * time.Hour)
	r.ci(allSuccess)
	r.mustReread()
	r.wantState(4, "running")
	if kept, err := r.assign(ctx, "c1", expandMerge); err != nil || kept != next {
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
	if _, err := r.assign(ctx, "contract-change", expandMerge); !errors.Is(err, union.ErrExpandNotQualified) {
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
	ev, err := r.svc.ExpandEvidence(ctx, r.repo, r.expandFor(expandMerge))
	if err != nil || !ev.Qualified || ev.Train != v1.ID || ev.Qualification != v1.Legs["exact"] {
		t.Fatalf("evidence = %+v, %v; want train 1 %s", ev, err, v1.ID)
	}
	// The contract change is assigned after it, though the index no longer holds the expand train.
	train, err := r.assign(ctx, "contract-change", expandMerge)
	if err != nil || train != trainID(r, r.sched().Seq+1) {
		t.Fatalf("assigned %q, %v", train, err)
	}
	// And still, once the change is assigned and the queue entry is gone.
	ev, err = r.svc.ExpandEvidence(ctx, r.repo, r.expandFor(expandMerge))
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
	if _, err := r.assign(ctx, "c", expandMerge); !errors.Is(err, union.ErrExpandNotQualified) {
		t.Fatal(err)
	}
	r.startTrain()
	v1 := r.finishTrain()
	if v1.State != "qualified" {
		t.Fatalf("train 1 = %s", v1.State)
	}
	assigned, err := r.assign(ctx, "c", expandMerge)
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
		if _, err := r.assign(ctx, fmt.Sprintf("c%d", i), merge(i)); !errors.Is(err, union.ErrExpandNotQualified) {
			t.Fatalf("queue %d: %v", i, err)
		}
	}
	if _, err := r.assign(ctx, "c3", merge(3)); !errors.Is(err, union.ErrExpandFull) {
		t.Fatalf("a third waiting merge: err = %v, want ErrExpandFull", err)
	}
	r.startTrain()
	r.ci(allSuccess)
	if v := r.finishTrain(); v.State != "qualified" {
		t.Fatalf("train = %s", v.State)
	}
	// Both are resolved now: they wait for nothing, and the queue takes more.
	if _, err := r.assign(ctx, "c3", merge(3)); !errors.Is(err, union.ErrExpandNotQualified) {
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
		if _, err := r.assign(ctx, fmt.Sprintf("c%d", i), merge(i)); !errors.Is(err, union.ErrExpandNotQualified) {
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

// ---- WI-26h: durable, stable PIP-9 lookups ----

func expandRowOf(r *rig, merge string) string { return "expand:" + repoHex(r.repo) + ":" + merge }

func assignRowOf(r *rig, change string) string {
	sum := sha256.Sum256([]byte(change))
	return "assign:" + repoHex(r.repo) + ":" + hex.EncodeToString(sum[:])
}

// qualifyTrain1 runs a qualified train 1 of feature a, which contains every commit.
func qualifyTrain1(t *testing.T) (*rig, trainView) {
	t.Helper()
	r, _ := oneFeatureTrain(t)
	r.startTrain()
	r.ci(allSuccess)
	v := r.finishTrain()
	if v.State != "qualified" {
		t.Fatalf("train 1 = %s", v.State)
	}
	return r, v
}

// outrunTrain1 runs MaxFinished+1 more qualified trains that contain every commit too, so the index no longer holds train 1.
func outrunTrain1(t *testing.T, r *rig, v1 trainView) {
	t.Helper()
	b := r.newFeature("b", "featB")
	r.cands.set(union.Candidate{SHA: sha(4), ArtifactDigest: digest(2)}, nil)
	r.trees.set(sha(4), mkTree(t, r.flags))
	for i := range union.MaxFinished + 1 {
		r.pass(b, fmt.Sprintf("run-b-%d", i))
		r.clock.Advance(3 * time.Hour)
		r.startTrain()
		if v := r.finishTrain(); v.State != "qualified" {
			t.Fatalf("train %d = %s (%s)", v.Seq, v.State, v.Reason)
		}
	}
	if fin := r.sched().Finished; len(fin) != union.MaxFinished || fin[0].ID == v1.ID {
		t.Fatalf("train 1 is still in the index of %d trains", len(fin))
	}
}

func TestExpandEvidence_StableAcrossEviction(t *testing.T) { // PIP-9
	t.Parallel()
	tests := map[string]func(t *testing.T, r *rig, a *feature) (v1 trainView, before func() string){
		"before assignment": func(t *testing.T, r *rig, _ *feature) (trainView, func() string) {
			t.Helper()
			r.startTrain()
			r.ci(allSuccess)
			v1 := r.finishTrain()
			// The first lookup binds the merge to train 1 for good.
			ev, err := r.svc.ExpandEvidence(t.Context(), r.repo, r.expandFor(expandMerge))
			if err != nil || ev.Train != v1.ID {
				t.Fatalf("evidence = %+v, %v", ev, err)
			}
			return v1, func() string { return "" }
		},
		"queued merge": func(t *testing.T, r *rig, _ *feature) (trainView, func() string) {
			t.Helper()
			if _, err := r.assign(t.Context(), "contract-change", expandMerge); !errors.Is(err, union.ErrExpandNotQualified) {
				t.Fatal(err)
			}
			r.startTrain()
			r.ci(allSuccess)
			return r.finishTrain(), func() string { return "" }
		},
		"assigned via the index": func(t *testing.T, r *rig, _ *feature) (trainView, func() string) {
			t.Helper()
			r.startTrain()
			r.ci(allSuccess)
			v1 := r.finishTrain()
			train, err := r.assign(t.Context(), "contract-change", expandMerge)
			if err != nil {
				t.Fatal(err)
			}
			return v1, func() string { return train }
		},
	}
	for name, setup := range tests {
		t.Run(name, func(t *testing.T) {
			t.Parallel()
			r, a := oneFeatureTrain(t)
			v1, assigned := setup(t, r, a)
			outrunTrain1(t, r, v1)
			for range 2 {
				ev, err := r.svc.ExpandEvidence(t.Context(), r.repo, r.expandFor(expandMerge))
				if err != nil || !ev.Qualified || ev.Train != v1.ID || ev.Qualification != v1.Legs["exact"] {
					t.Fatalf("evidence = %+v, %v; want train 1 %s and its exact manifest", ev, err, v1.ID)
				}
				if got := assigned(); got != "" && got == ev.Train {
					t.Errorf("the contract train %s is the expand train", got)
				}
			}
			if got := assigned(); got != "" {
				again, err := r.assign(t.Context(), "contract-change", expandMerge)
				if err != nil || again != got {
					t.Errorf("assigning again = %q, %v, want %q", again, err, got)
				}
			}
		})
	}
}

func TestAssignContractTrain_IdempotentPastAssignmentCap(t *testing.T) { // PIP-9
	t.Parallel()
	r, v1 := qualifyTrain1(t)
	ctx := t.Context()
	first, err := r.assign(ctx, "c-first", expandMerge)
	if err != nil {
		t.Fatal(err)
	}
	// One train's index holds MaxTrainAssignments, so the cache is overrun across two trains.
	assignMany := func(from, n int) {
		t.Helper()
		for i := from; i < from+n; i++ {
			if _, aerr := r.assign(ctx, fmt.Sprintf("c-%d", i), expandMerge); aerr != nil {
				t.Fatal(aerr)
			}
		}
	}
	assignMany(0, union.MaxAssignments/2)
	// Train 2, the first change's train, runs to a verdict, so it is behind the schedule's Seq. Without this advance the
	// pre-fix code, which reassigned a change that the list cache had evicted to Seq+1, would still answer train 2.
	b := r.newFeature("b", "featB")
	r.cands.set(union.Candidate{SHA: sha(4), ArtifactDigest: digest(2)}, nil)
	r.trees.set(sha(4), mkTree(t, r.flags))
	r.pass(b, "run-b")
	r.clock.Advance(3 * time.Hour)
	r.startTrain()
	if v2 := r.finishTrain(); v2.ID != first {
		t.Fatalf("train = %s, want the assigned %s", v2.ID, first)
	}
	assignMany(union.MaxAssignments/2, union.MaxAssignments/2+1)
	for _, a := range r.sched().ContractAssignments {
		if a.Change == "c-first" {
			t.Fatal("the first change is still in the list cache")
		}
	}
	records := len(r.audits("contract-train-assigned"))
	again, err := r.assign(ctx, "c-first", expandMerge)
	if err != nil || again != first || again != trainID(r, v1.Seq+1) {
		t.Errorf("assigning again = %q, %v, want %q", again, err, first)
	}
	if got := len(r.audits("contract-train-assigned")); got != records {
		t.Errorf("audit records = %d, want %d: a repeat records nothing", got, records)
	}
}

func TestAssignContractTrain_DamagedAssignRowIsCorrupt(t *testing.T) { // PIP-9, SEC-11
	t.Parallel()
	tests := map[string]func(r *rig, row string){
		"unknown field": func(r *rig, row string) { r.tamper(row, func(m jsonObject) { m.set("surprise", 1) }) },
		"wrong v":       func(r *rig, row string) { r.tamper(row, func(m jsonObject) { m.set("v", 2) }) },
		"wrong change":  func(r *rig, row string) { r.tamper(row, func(m jsonObject) { m.set("change", "other") }) },
		"bad train ID":  func(r *rig, row string) { r.tamper(row, func(m jsonObject) { m.set("train", "t:forged:2") }) },
		"expand train not before the contract train": func(r *rig, row string) {
			r.tamper(row, func(m jsonObject) { m.set("expand_train", trainID(r, 2)) })
		},
		"expand train is not the expand row's": func(r *rig, row string) {
			r.tamper(row, func(m jsonObject) { m.set("expand_train", trainID(r, 3)); m.set("train", trainID(r, 5)) })
		},
		"bad expand merge": func(r *rig, row string) {
			r.tamper(row, func(m jsonObject) { m.set("expand_merge", "not-a-sha") })
		},
		"no expand row": func(r *rig, _ string) {
			r.plant(assignRowOf(r, "c1"), map[string]any{"v": 1, "change": "c1", "expand_merge": sha(13), "expand_train": trainID(r, 1), "train": trainID(r, 2)})
		},
	}
	for name, mut := range tests {
		t.Run(name, func(t *testing.T) {
			t.Parallel()
			r, _ := qualifyTrain1(t)
			if name != "no expand row" {
				if _, err := r.assign(t.Context(), "c1", expandMerge); err != nil {
					t.Fatal(err)
				}
			}
			mut(r, assignRowOf(r, "c1"))
			merge := expandMerge
			if name == "no expand row" {
				merge = sha(13)
			}
			train, err := r.assign(t.Context(), "c1", merge)
			if !errors.Is(err, union.ErrCorrupt) || train != "" {
				t.Errorf("assigned %q, %v, want ErrCorrupt", train, err)
			}
		})
	}
}

func TestAssignContractTrain_TrainBeyondScheduleIsCorrupt(t *testing.T) { // PIP-9, SEC-11
	t.Parallel()
	r, _ := qualifyTrain1(t)
	ctx := t.Context()
	if train, err := r.assign(ctx, "c1", expandMerge); err != nil || train != trainID(r, 2) {
		t.Fatalf("assigned %q, %v", train, err)
	}
	audits := len(r.audits("contract-train-assigned"))
	r.tamper(assignRowOf(r, "c1"), func(m jsonObject) { m.set("train", trainID(r, 9)) })
	before, _ := r.rowRaw(assignRowOf(r, "c1"))
	train, err := r.assign(ctx, "c1", expandMerge)
	if !errors.Is(err, union.ErrCorrupt) || train != "" {
		t.Fatalf("assigned %q, %v, want ErrCorrupt", train, err)
	}
	if got := len(r.audits("contract-train-assigned")); got != audits {
		t.Errorf("audit records %d, want %d", got, audits)
	}
	after, _ := r.rowRaw(assignRowOf(r, "c1"))
	if after.Version != before.Version || !bytes.Equal(after.Payload, before.Payload) {
		t.Error("the damaged assign row was rewritten")
	}
}

func TestAssignContractTrain_ConcurrentBindWrongManifestIsCorrupt(t *testing.T) { // PIP-9, SEC-11
	t.Parallel()
	r, _ := qualifyTrain1(t)
	ctx := t.Context()
	if _, ok := r.rowRaw(expandRowOf(r, expandMerge)); ok {
		t.Fatal("the expand row exists before the assignment")
	}
	var once sync.Once
	r.anc.hookContains(func(ancestor, _ string) {
		if ancestor != expandMerge {
			return
		}
		once.Do(func() {
			r.plant(expandRowOf(r, expandMerge), map[string]any{"v": 1, "merge": expandMerge, "seq": 1, "train": trainID(r, 1), "manifest": digest(5)})
		})
	})
	train, err := r.assign(ctx, "c1", expandMerge)
	if !errors.Is(err, union.ErrCorrupt) || train != "" {
		t.Fatalf("assigned %q, %v, want ErrCorrupt", train, err)
	}
	if _, ok := r.rowRaw(assignRowOf(r, "c1")); ok {
		t.Error("an assign row was written")
	}
	if n := len(r.audits("contract-train-assigned")); n != 0 {
		t.Errorf("%d audit records, want 0", n)
	}
	row, ok := r.rowRaw(expandRowOf(r, expandMerge))
	if !ok || !strings.Contains(string(row.Payload), digest(5)) {
		t.Errorf("the planted expand row changed: %s", row.Payload)
	}
	// Control: no hook, a normal assignment.
	r2, _ := qualifyTrain1(t)
	if train, err := r2.assign(ctx, "c1", expandMerge); err != nil || train != trainID(r2, 2) {
		t.Errorf("control assigned %q, %v", train, err)
	}
}

func TestAssignContractTrain_AnotherExpandMerge(t *testing.T) { // PIP-9
	t.Parallel()
	r, v1 := qualifyTrain1(t)
	ctx := t.Context()
	m2 := sha(13)
	first, err := r.assign(ctx, "c1", expandMerge)
	if err != nil || first != trainID(r, 2) {
		t.Fatalf("assigned %q, %v", first, err)
	}
	// A standing assignment never moves to another expand merge.
	r.anc.denyPair(m2, v1.Candidate.SHA)
	if train, aerr := r.assign(ctx, "c1", m2); aerr == nil || errors.Is(aerr, union.ErrCorrupt) || errors.Is(aerr, union.ErrExpandNotQualified) || train != "" {
		t.Fatalf("assigned %q, %v for another expand merge, want the plain refusal", train, aerr)
	}
	if got := r.sched().ContractAssignments; len(got) != 1 || got[0].Train != first {
		t.Errorf("assignments = %+v", got)
	}
	// Its train is skipped: the change is free, and M2 has no evidence yet, so it waits.
	r.clock.Advance(2 * time.Hour)
	r.mustReread()
	r.wantState(2, "skipped")
	if train, aerr := r.assign(ctx, "c1", m2); !errors.Is(aerr, union.ErrExpandNotQualified) || train != "" {
		t.Fatalf("assigned %q, %v before M2 has evidence", train, aerr)
	}
	r.anc.allowPair(m2, v1.Candidate.SHA)
	next, err := r.assign(ctx, "c1", m2)
	if err != nil || next != trainID(r, 3) {
		t.Fatalf("reassigned %q, %v, want train 3", next, err)
	}
	recs := r.audits("contract-train-assigned")
	if len(recs) != 2 || recs[1].Attrs["replaced_train"] != first || recs[1].Attrs["expand_merge"] != m2 || recs[0].Attrs["replaced_train"] != "" {
		t.Errorf("audit records = %+v", recs)
	}
}

func TestAssignContractTrain_ListEntryWithoutRowIgnored(t *testing.T) { // PIP-9
	t.Parallel()
	r, v1 := qualifyTrain1(t)
	r.tamper("sched:"+repoHex(r.repo), func(m jsonObject) {
		m.set("contract_assignments", []any{map[string]any{"change": "c", "expand_merge": expandMerge, "expand_train": v1.ID, "train": trainID(r, 9)}})
	})
	train, err := r.assign(t.Context(), "c", expandMerge)
	if err != nil || train != trainID(r, 2) {
		t.Fatalf("assigned %q, %v, want train 2: the list is a cache without a row", train, err)
	}
	if _, ok := r.rowRaw(assignRowOf(r, "c")); !ok {
		t.Error("no assign row")
	}
}

func TestAssignContractTrain_DamagedAssignedTrainIsCorrupt(t *testing.T) { // PIP-9
	t.Parallel()
	r, _ := qualifyTrain1(t)
	ctx := t.Context()
	train, err := r.assign(ctx, "c1", expandMerge)
	if err != nil || train != trainID(r, 2) {
		t.Fatalf("assigned %q, %v", train, err)
	}
	b := r.newFeature("b", "featB")
	r.cands.set(union.Candidate{SHA: sha(4), ArtifactDigest: digest(2)}, nil)
	r.trees.set(sha(4), mkTree(t, r.flags))
	r.pass(b, "run-b")
	r.clock.Advance(3 * time.Hour)
	r.startTrain()
	v2 := r.finishTrain()
	if v2.ID != train {
		t.Fatalf("train = %s, want the assigned %s", v2.ID, train)
	}
	other := ""
	for _, id := range v2.Legs {
		if id != v2.Legs["exact"] {
			other = id
		}
	}
	if other == "" {
		t.Fatal("the assigned train has a single manifest")
	}
	r.tamper(manifestRowOf(r, other), func(m jsonObject) { m.set("digest", "sha256:"+strings.Repeat("1", 64)) })
	if got, aerr := r.assign(ctx, "c1", expandMerge); !errors.Is(aerr, union.ErrCorrupt) || got != "" {
		t.Errorf("assigned %q, %v, want ErrCorrupt", got, aerr)
	}
}

func TestExpandEvidence_ProvesAncestry(t *testing.T) { // PIP-9, SEC-11
	t.Parallel()
	x := sha(12)
	setup := func(t *testing.T) (*rig, trainView) {
		t.Helper()
		r, v1 := qualifyTrain1(t)
		r.anc.denyPair(x, v1.Candidate.SHA)
		// Control: nothing contains X.
		if ev, err := r.svc.ExpandEvidence(t.Context(), r.repo, r.expandFor(x)); err != nil || ev.Train != "" || ev.Qualified {
			t.Fatalf("control: evidence = %+v, %v", ev, err)
		}
		return r, v1
	}
	t.Run("assignment list entry", func(t *testing.T) {
		t.Parallel()
		r, v1 := setup(t)
		r.tamper("sched:"+repoHex(r.repo), func(m jsonObject) {
			m.set("contract_assignments", []any{map[string]any{"change": "c", "expand_merge": x, "expand_train": v1.ID, "train": trainID(r, 5)}})
		})
		if ev, err := r.svc.ExpandEvidence(t.Context(), r.repo, r.expandFor(x)); err != nil || ev.Train != "" {
			t.Errorf("evidence = %+v, %v", ev, err)
		}
		if train, err := r.assign(t.Context(), "c", x); !errors.Is(err, union.ErrExpandNotQualified) || train != "" {
			t.Errorf("assigned %q, %v", train, err)
		}
	})
	t.Run("resolved queue entry", func(t *testing.T) {
		t.Parallel()
		r, v1 := setup(t)
		r.tamper("sched:"+repoHex(r.repo), func(m jsonObject) {
			m.set("expand_pending", []any{map[string]any{"change": "c", "expand_merge": x, "train": v1.ID, "manifest": v1.Legs["exact"]}})
		})
		if ev, err := r.svc.ExpandEvidence(t.Context(), r.repo, r.expandFor(x)); !errors.Is(err, union.ErrCorrupt) || ev.Train != "" || ev.Qualified {
			t.Errorf("evidence = %+v, %v, want ErrCorrupt", ev, err)
		}
		if train, err := r.assign(t.Context(), "c", x); !errors.Is(err, union.ErrCorrupt) || train != "" {
			t.Errorf("assigned %q, %v, want ErrCorrupt: resolved with no expand row", train, err)
		}
	})
	t.Run("planted expand row", func(t *testing.T) {
		t.Parallel()
		r, v1 := setup(t)
		r.plant(expandRowOf(r, x), map[string]any{"v": 1, "merge": x, "seq": 1, "train": v1.ID, "manifest": v1.Legs["exact"]})
		ev, err := r.svc.ExpandEvidence(t.Context(), r.repo, r.expandFor(x))
		if !errors.Is(err, union.ErrExpandUnproven) || errors.Is(err, union.ErrCorrupt) || ev.Train != "" {
			t.Errorf("evidence = %+v, %v, want ErrExpandUnproven", ev, err)
		}
		train, err := r.assign(t.Context(), "c", x)
		if !errors.Is(err, union.ErrExpandUnproven) || train != "" {
			t.Errorf("assigned %q, %v, want ErrExpandUnproven", train, err)
		}
		if _, ok := r.rowRaw(assignRowOf(r, "c")); ok {
			t.Error("an assign row was written")
		}
	})
	t.Run("index entry names another candidate", func(t *testing.T) {
		t.Parallel()
		r, _ := qualifyTrain1(t)
		r.tamper("sched:"+repoHex(r.repo), func(m jsonObject) { m.first("finished").set("candidate", sha(9)) })
		if _, err := r.svc.ExpandEvidence(t.Context(), r.repo, r.expandFor(expandMerge)); !errors.Is(err, union.ErrCorrupt) {
			t.Errorf("err = %v, want ErrCorrupt", err)
		}
	})
}

func TestExpandEvidence_UnprovenIsRetryable(t *testing.T) { // PIP-9
	t.Parallel()
	r, v1 := qualifyTrain1(t)
	ctx := t.Context()
	if ev, err := r.svc.ExpandEvidence(ctx, r.repo, r.expandFor(expandMerge)); err != nil || ev.Train != v1.ID {
		t.Fatalf("evidence = %+v, %v", ev, err)
	}
	before, ok := r.rowRaw(expandRowOf(r, expandMerge))
	if !ok {
		t.Fatal("no expand row")
	}
	r.anc.denyPair(expandMerge, v1.Candidate.SHA)
	if _, err := r.svc.ExpandEvidence(ctx, r.repo, r.expandFor(expandMerge)); !errors.Is(err, union.ErrExpandUnproven) {
		t.Errorf("err = %v, want ErrExpandUnproven", err)
	}
	if _, err := r.assign(ctx, "c", expandMerge); !errors.Is(err, union.ErrExpandUnproven) {
		t.Errorf("assign err = %v, want ErrExpandUnproven", err)
	}
	r.anc.allowPair(expandMerge, v1.Candidate.SHA)
	if ev, err := r.svc.ExpandEvidence(ctx, r.repo, r.expandFor(expandMerge)); err != nil || ev.Train != v1.ID {
		t.Errorf("after the forge confirms: %+v, %v", ev, err)
	}
	after, _ := r.rowRaw(expandRowOf(r, expandMerge))
	if after.Version != before.Version || !bytes.Equal(after.Payload, before.Payload) {
		t.Errorf("the expand row changed: %s v%d -> %s v%d", before.Payload, before.Version, after.Payload, after.Version)
	}
}

func TestExpandEvidence_DamagedExpandRowIsCorrupt(t *testing.T) { // PIP-9, SEC-11
	t.Parallel()
	rowOf := func(r *rig) string { return expandRowOf(r, expandMerge) }
	tests := map[string]func(r *rig){
		"wrong merge":    func(r *rig) { r.tamper(rowOf(r), func(m jsonObject) { m.set("merge", sha(13)) }) },
		"seq 0":          func(r *rig) { r.tamper(rowOf(r), func(m jsonObject) { m.set("seq", 0) }) },
		"train mismatch": func(r *rig) { r.tamper(rowOf(r), func(m jsonObject) { m.set("train", trainID(r, 2)) }) },
		"wrong manifest": func(r *rig) { r.tamper(rowOf(r), func(m jsonObject) { m.set("manifest", digest(5)) }) },
		"bad manifest":   func(r *rig) { r.tamper(rowOf(r), func(m jsonObject) { m.set("manifest", "nope") }) },
		"unknown field":  func(r *rig) { r.tamper(rowOf(r), func(m jsonObject) { m.set("surprise", 1) }) },
		"blocked train": func(r *rig) {
			r.tamper("train:"+repoHex(r.repo)+":1", func(m jsonObject) { m.set("state", "blocked") })
		},
		"probe train": func(r *rig) {
			r.tamper("train:"+repoHex(r.repo)+":1", func(m jsonObject) { m.set("kind", "probe"); m.set("recovery", "r:x:1") })
		},
		"replacement train": func(r *rig) {
			r.tamper("train:"+repoHex(r.repo)+":1", func(m jsonObject) { m.set("kind", "replacement"); m.set("recovery", "r:x:1") })
		},
	}
	for name, mut := range tests {
		t.Run(name, func(t *testing.T) {
			t.Parallel()
			r, _ := qualifyTrain1(t)
			if ev, err := r.svc.ExpandEvidence(t.Context(), r.repo, r.expandFor(expandMerge)); err != nil || !ev.Qualified {
				t.Fatalf("evidence = %+v, %v", ev, err)
			}
			mut(r)
			if ev, err := r.svc.ExpandEvidence(t.Context(), r.repo, r.expandFor(expandMerge)); !errors.Is(err, union.ErrCorrupt) || ev.Train != "" {
				t.Errorf("ExpandEvidence = %+v, %v, want ErrCorrupt", ev, err)
			}
			if train, err := r.assign(t.Context(), "c", expandMerge); !errors.Is(err, union.ErrCorrupt) || train != "" {
				t.Errorf("AssignContractTrain = %q, %v, want ErrCorrupt", train, err)
			}
		})
	}
}

func TestAssignContractTrain_StandingAssignmentRechecksExpandTrain(t *testing.T) { // PIP-9, SEC-11
	t.Parallel()
	rowOf := func(r *rig) string { return expandRowOf(r, expandMerge) }
	tests := map[string]func(r *rig){
		"wrong manifest": func(r *rig) { r.tamper(rowOf(r), func(m jsonObject) { m.set("manifest", digest(5)) }) },
		"blocked train": func(r *rig) {
			r.tamper("train:"+repoHex(r.repo)+":1", func(m jsonObject) { m.set("state", "blocked") })
		},
		"probe train": func(r *rig) {
			r.tamper("train:"+repoHex(r.repo)+":1", func(m jsonObject) { m.set("kind", "probe"); m.set("recovery", "r:x:1") })
		},
		"replacement train": func(r *rig) {
			r.tamper("train:"+repoHex(r.repo)+":1", func(m jsonObject) { m.set("kind", "replacement"); m.set("recovery", "r:x:1") })
		},
	}
	for name, mut := range tests {
		t.Run(name, func(t *testing.T) {
			t.Parallel()
			r, _ := qualifyTrain1(t)
			if train, err := r.assign(t.Context(), "c-standing", expandMerge); err != nil || train != trainID(r, 2) {
				t.Fatalf("assigned %q, %v, want train 2", train, err)
			}
			records := len(r.audits("contract-train-assigned"))
			before, ok := r.rowRaw(assignRowOf(r, "c-standing"))
			if !ok {
				t.Fatal("no assign row")
			}
			mut(r)
			if train, err := r.assign(t.Context(), "c-standing", expandMerge); !errors.Is(err, union.ErrCorrupt) || train != "" {
				t.Errorf("AssignContractTrain = %q, %v, want ErrCorrupt", train, err)
			}
			if got := len(r.audits("contract-train-assigned")); got != records {
				t.Errorf("%d assignment records, want %d", got, records)
			}
			after, _ := r.rowRaw(assignRowOf(r, "c-standing"))
			if after.Version != before.Version || !bytes.Equal(after.Payload, before.Payload) {
				t.Errorf("the assign row changed: %s v%d -> %s v%d", before.Payload, before.Version, after.Payload, after.Version)
			}
		})
	}
}

func TestExpand_DurableRowWrittenOnce(t *testing.T) { // PIP-9
	t.Parallel()
	// unchanged runs every writer again and checks that the row stayed exactly as the first writer left it.
	unchanged := func(t *testing.T, r *rig) {
		t.Helper()
		before, ok := r.rowRaw(expandRowOf(r, expandMerge))
		if !ok {
			t.Fatal("no expand row")
		}
		if _, err := r.svc.ExpandEvidence(t.Context(), r.repo, r.expandFor(expandMerge)); err != nil {
			t.Fatal(err)
		}
		if _, err := r.assign(t.Context(), "c-again", expandMerge); err != nil {
			t.Fatal(err)
		}
		// A later train that carries the merge again does not move it.
		r.tamper("sched:"+repoHex(r.repo), func(m jsonObject) {
			m.set("expand_pending", []any{map[string]any{"change": "c9", "expand_merge": expandMerge, "train": "", "manifest": ""}})
		})
		b := r.newFeature("b", "featB")
		r.pass(b, "run-b")
		r.clock.Advance(3 * time.Hour)
		r.startTrain()
		r.ci(allSuccess)
		r.finishTrain()
		after, _ := r.rowRaw(expandRowOf(r, expandMerge))
		if after.Version != before.Version || !bytes.Equal(after.Payload, before.Payload) {
			t.Errorf("the expand row changed: %s v%d -> %s v%d", before.Payload, before.Version, after.Payload, after.Version)
		}
	}
	t.Run("queue", func(t *testing.T) {
		t.Parallel()
		r, _ := oneFeatureTrain(t)
		if _, err := r.assign(t.Context(), "c", expandMerge); !errors.Is(err, union.ErrExpandNotQualified) {
			t.Fatal(err)
		}
		r.startTrain()
		r.ci(allSuccess)
		v1 := r.finishTrain()
		row, ok := r.rowRaw(expandRowOf(r, expandMerge))
		if !ok || !strings.Contains(string(row.Payload), v1.ID) {
			t.Fatalf("expand row = %s, %v", row.Payload, ok)
		}
		unchanged(t, r)
	})
	t.Run("ExpandEvidence", func(t *testing.T) {
		t.Parallel()
		r, _ := qualifyTrain1(t)
		if _, err := r.svc.ExpandEvidence(t.Context(), r.repo, r.expandFor(expandMerge)); err != nil {
			t.Fatal(err)
		}
		unchanged(t, r)
	})
	t.Run("assignment", func(t *testing.T) {
		t.Parallel()
		r, _ := qualifyTrain1(t)
		if _, err := r.assign(t.Context(), "c", expandMerge); err != nil {
			t.Fatal(err)
		}
		unchanged(t, r)
	})
	t.Run("resolved entry without its row", func(t *testing.T) {
		t.Parallel()
		r, v1 := qualifyTrain1(t)
		r.anc.denyPair(expandMerge, v1.Candidate.SHA)
		r.tamper("sched:"+repoHex(r.repo), func(m jsonObject) {
			m.set("expand_pending", []any{map[string]any{"change": "c", "expand_merge": expandMerge, "train": v1.ID, "manifest": v1.Legs["exact"]}})
		})
		if train, err := r.assign(t.Context(), "c", expandMerge); !errors.Is(err, union.ErrCorrupt) || train != "" {
			t.Errorf("assigned %q, %v, want ErrCorrupt", train, err)
		}
	})
}

func TestAssignContractTrain_Audited(t *testing.T) { // NFR-4
	t.Parallel()
	r, v1 := qualifyTrain1(t)
	ctx := t.Context()
	first, err := r.assign(ctx, "c1", expandMerge)
	if err != nil {
		t.Fatal(err)
	}
	recs := r.audits("contract-train-assigned")
	if len(recs) != 1 {
		t.Fatalf("records = %d, want 1", len(recs))
	}
	want := map[string]string{
		"change": "c1", "expand_merge": expandMerge, "expand_train": v1.ID, "train": first, "manifest": v1.Legs["exact"],
	}
	if diff := cmp.Diff(want, recs[0].Attrs); diff != "" || recs[0].Subject.ID != "contract:c1" || recs[0].Outcome != "ok" {
		t.Errorf("record = %+v (attrs diff %s)", recs[0], diff)
	}
	if _, err = r.assign(ctx, "c1", expandMerge); err != nil || len(r.audits("contract-train-assigned")) != 1 {
		t.Errorf("a repeat: %v, %d records", err, len(r.audits("contract-train-assigned")))
	}
	r.clock.Advance(2 * time.Hour)
	r.mustReread()
	r.wantState(2, "skipped")
	next, err := r.assign(ctx, "c1", expandMerge)
	if err != nil || next == first {
		t.Fatalf("reassigned %q, %v", next, err)
	}
	recs = r.audits("contract-train-assigned")
	want["train"], want["replaced_train"] = next, first
	if len(recs) != 2 || cmp.Diff(want, recs[1].Attrs) != "" {
		t.Errorf("records = %+v", recs)
	}
}

// TestAssignContractTrain_RewoundScheduleRefused: a schedule that is behind its trains (a restored older copy) never
// assigns: the contract train would be the expand train itself, or one that already ran.
func TestAssignContractTrain_RewoundScheduleRefused(t *testing.T) { // PIP-9, SEC-11
	t.Parallel()
	rewind := func(r *rig, seq int) {
		r.tamper("sched:"+repoHex(r.repo), func(m jsonObject) {
			m.set("seq", seq)
			m.set("finished", []any{})
			m.set("current", "")
			m.set("last_run", nil)
		})
	}
	t.Run("expand row bound to the train above the schedule", func(t *testing.T) {
		t.Parallel()
		r, v1 := qualifyTrain1(t)
		if ev, err := r.svc.ExpandEvidence(t.Context(), r.repo, r.expandFor(expandMerge)); err != nil || ev.Train != v1.ID {
			t.Fatalf("evidence = %+v, %v", ev, err)
		}
		rewind(r, 0)
		train, err := r.assign(t.Context(), "c", expandMerge)
		if !errors.Is(err, union.ErrCorrupt) || train != "" {
			t.Errorf("assigned %q, %v, want ErrCorrupt", train, err)
		}
		if _, ok := r.rowRaw(assignRowOf(r, "c")); ok {
			t.Error("an assign row was written on a rewound schedule")
		}
		if n := len(r.audits("contract-train-assigned")); n != 0 {
			t.Errorf("audit records = %d, want none", n)
		}
	})
	t.Run("existing assignment", func(t *testing.T) {
		t.Parallel()
		r, _ := qualifyTrain1(t)
		ctx := t.Context()
		first, err := r.assign(ctx, "c1", expandMerge)
		if err != nil || first != trainID(r, 2) {
			t.Fatalf("assigned %q, %v", first, err)
		}
		b := r.newFeature("b", "featB")
		r.cands.set(union.Candidate{SHA: sha(4), ArtifactDigest: digest(2)}, nil)
		r.trees.set(sha(4), mkTree(t, r.flags))
		r.pass(b, "run-b")
		r.clock.Advance(3 * time.Hour)
		r.startTrain()
		if v2 := r.finishTrain(); v2.ID != first {
			t.Fatalf("train = %s, want the assigned %s", v2.ID, first)
		}
		records := len(r.audits("contract-train-assigned"))
		rewind(r, 1)
		train, err := r.assign(ctx, "c2", expandMerge)
		if !errors.Is(err, union.ErrCorrupt) || train != "" {
			t.Errorf("assigned %q, %v, want ErrCorrupt", train, err)
		}
		if _, ok := r.rowRaw(assignRowOf(r, "c2")); ok {
			t.Error("an assign row was written on a rewound schedule")
		}
		if n := len(r.audits("contract-train-assigned")); n != records {
			t.Errorf("audit records = %d, want %d", n, records)
		}
	})
}

// TestAssignContractTrain_IndexDenial: with no expand row bound, a train whose row no longer says qualified is no
// evidence even while the schedule's index still lists it as qualified.
func TestAssignContractTrain_IndexDenial(t *testing.T) { // PIP-9, SEC-11
	t.Parallel()
	tests := map[string]func(m jsonObject){
		"blocked":     func(m jsonObject) { m.set("state", "blocked") },
		"probe":       func(m jsonObject) { m.set("kind", "probe") },
		"replacement": func(m jsonObject) { m.set("kind", "replacement") },
	}
	for name, mut := range tests {
		t.Run(name, func(t *testing.T) {
			t.Parallel()
			r, _ := qualifyTrain1(t)
			r.tamper("train:"+repoHex(r.repo)+":1", mut)
			ev, err := r.svc.ExpandEvidence(t.Context(), r.repo, r.expandFor(expandMerge))
			if !errors.Is(err, union.ErrCorrupt) || ev.Qualified {
				t.Errorf("evidence = %+v, %v, want ErrCorrupt", ev, err)
			}
			train, err := r.assign(t.Context(), "c", expandMerge)
			if !errors.Is(err, union.ErrCorrupt) || train != "" {
				t.Errorf("assigned %q, %v, want ErrCorrupt", train, err)
			}
			if _, ok := r.rowRaw(expandRowOf(r, expandMerge)); ok {
				t.Error("an expand row was written")
			}
		})
	}
}

// conflictStore wraps a store: while armed, the first create of an expand row is committed by "another writer" and
// then reported to the caller as a conflict, as a concurrent first hit would.
type conflictStore struct {
	store.Store
	armed   bool
	pending *store.Row
}

type conflictTxn struct {
	store.Txn
	s *conflictStore
}

func (s *conflictStore) Tx(ctx context.Context, fn func(ctx context.Context, tx store.Txn) error) error {
	err := s.Store.Tx(ctx, func(ctx context.Context, tx store.Txn) error { return fn(ctx, conflictTxn{Txn: tx, s: s}) })
	if row := s.pending; row != nil {
		s.pending = nil
		if werr := s.Store.Tx(ctx, func(ctx context.Context, tx store.Txn) error {
			_, perr := tx.Put(ctx, *row, 0, "")
			return perr
		}); werr != nil {
			return werr
		}
	}
	return err
}

func (c conflictTxn) Put(ctx context.Context, row store.Row, expect store.Version, expectRevision string) (store.Version, error) {
	if c.s.armed && expect == 0 && row.Kind == store.KindTrain && strings.HasPrefix(row.ID, "expand:") {
		c.s.armed = false
		c.s.pending = &row
		return 0, store.ErrConflict
	}
	return c.Txn.Put(ctx, row, expect, expectRevision)
}

func TestExpandEvidence_RetriesCreateConflict(t *testing.T) { // PIP-9
	t.Parallel()
	var cs *conflictStore
	r := newRigWith(t, rigOpts{store: func(t *testing.T, clock func() time.Time) store.Store {
		t.Helper()
		inner, err := memstore.New(clock)
		if err != nil {
			t.Fatal(err)
		}
		t.Cleanup(func() { _ = inner.Close() })
		cs = &conflictStore{Store: inner}
		return cs
	}})
	r.pass(r.newFeature("a", "featA"), "run-a")
	r.startTrain()
	r.ci(allSuccess)
	v1 := r.finishTrain()
	if v1.State != "qualified" {
		t.Fatalf("train 1 = %s", v1.State)
	}
	cs.armed = true
	ev, err := r.svc.ExpandEvidence(t.Context(), r.repo, r.expandFor(expandMerge))
	if err != nil || !ev.Qualified || ev.Train != v1.ID {
		t.Fatalf("evidence = %+v, %v, want train 1", ev, err)
	}
	if _, ok := r.rowRaw(expandRowOf(r, expandMerge)); !ok {
		t.Error("no expand row")
	}
}

// ---- WI-26hc: the expand merge is bound to the expand change's Verify merge record (PIP-9, SEC-1) ----

// wantNothingWritten checks that nothing about the change and the merge was queued or written.
func wantNothingWritten(t *testing.T, r *rig, change, merge string) {
	t.Helper()
	for _, e := range r.sched().ExpandPending {
		if e.Change == change || e.ExpandMerge == merge {
			t.Errorf("queued %+v", e)
		}
	}
	if _, ok := r.rowRaw(expandRowOf(r, merge)); ok {
		t.Error("an expand row was written")
	}
	if _, ok := r.rowRaw(assignRowOf(r, change)); ok {
		t.Error("an assign row was written")
	}
	if n := len(r.audits("contract-train-assigned")); n != 0 {
		t.Errorf("%d contract-train-assigned records, want 0", n)
	}
}

// bothRefuse calls both entry points for the expand pull request and expects want from each, with no evidence.
func bothRefuse(t *testing.T, r *rig, change string, pr int, want error) {
	t.Helper()
	ev, err := r.svc.ExpandEvidence(t.Context(), r.repo, pr)
	if !errors.Is(err, want) || !cmp.Equal(ev, nonswitch.ExpandEvidence{}) {
		t.Errorf("ExpandEvidence = %+v, %v, want the zero value and %v", ev, err, want)
	}
	if a, aerr := r.svc.AssignContractTrain(t.Context(), r.repo, contractFor(change), pr); !errors.Is(aerr, want) || a != (nonswitch.ContractAssignment{}) {
		t.Errorf("AssignContractTrain = %+v, %v, want the zero value and %v", a, aerr, want)
	}
}

func TestExpandEvidence_UsesVerifysPersistedRecord(t *testing.T) { // PIP-9, SEC-1
	t.Parallel()
	r, done := qualifyTrain1(t)
	rec := r.expandRecordOf(expandMerge)
	ev, err := r.svc.ExpandEvidence(t.Context(), r.repo, rec.PR)
	if err != nil || !ev.Qualified || ev.Train != done.ID || ev.MergeSHA != expandMerge || ev.Seq != 1 {
		t.Fatalf("ExpandEvidence = %+v, %v, want the qualified train 1 with seq 1", ev, err)
	}
	if diff := cmp.Diff(rec, ev.Record); diff != "" {
		t.Errorf("the evidence's record is not Verify's stored one (-want +got):\n%s", diff)
	}
}

func TestExpandEvidence_RefusesRecordOfAnotherNode(t *testing.T) { // PIP-9, SEC-11
	t.Parallel()
	for name, node := range map[string]string{"another node": "expand-999", "no node": ""} {
		t.Run(name, func(t *testing.T) {
			t.Parallel()
			r := newRig(t)
			pr := r.expandFor(expandMerge)
			r.editMerge(pr, func(m *verify.MergedChange) { m.Node = node })
			bothRefuse(t, r, "c1", pr, union.ErrExpandMergeUnbound)
			wantNothingWritten(t, r, "c1", expandMerge)
		})
	}
}

func TestExpandEvidence_RefusesRecordOfAnotherPR(t *testing.T) { // PIP-9, SEC-11
	t.Parallel()
	r := newRig(t)
	pr := r.expandFor(expandMerge)
	r.editMerge(pr, func(m *verify.MergedChange) { *m.Record = withPR(*m.Record, pr+1) })
	bothRefuse(t, r, "c1", pr, union.ErrExpandMergeUnbound)
	wantNothingWritten(t, r, "c1", expandMerge)
}

func TestExpandEvidence_RefusesRecordOfAnotherCandidate(t *testing.T) { // PIP-9, SEC-1
	t.Parallel()
	r := newRig(t)
	pr := r.expandFor(expandMerge)
	r.editMerge(pr, func(m *verify.MergedChange) {
		m.Record.CandidateSHA = sha(7)
		*m.Record = sealed(*m.Record)
	})
	bothRefuse(t, r, "c1", pr, union.ErrExpandMergeUnbound)
	wantNothingWritten(t, r, "c1", expandMerge)
}

func TestExpandEvidence_RefusesRecordOfAnotherHead(t *testing.T) { // PIP-9, SEC-1
	t.Parallel()
	r := newRig(t)
	pr := r.expandFor(expandMerge)
	r.editMerge(pr, func(m *verify.MergedChange) { m.Head = sha(8) })
	bothRefuse(t, r, "c1", pr, union.ErrExpandMergeUnbound)
	wantNothingWritten(t, r, "c1", expandMerge)
}

func TestExpandEvidence_RefusesMergeWithoutPass(t *testing.T) { // PIP-9, SEC-1
	t.Parallel()
	r := newRig(t)
	pr := r.expandFor(expandMerge)
	r.editMerge(pr, func(m *verify.MergedChange) { m.HadPass = false })
	bothRefuse(t, r, "c1", pr, union.ErrExpandMergeUnbound)
	wantNothingWritten(t, r, "c1", expandMerge)
}

func TestExpandEvidence_MergeWithoutPersistedRecordIsMissing(t *testing.T) { // PIP-9, SEC-1
	t.Parallel()
	r := newRig(t)
	pr := r.expandFor(expandMerge)
	r.editMerge(pr, func(m *verify.MergedChange) { m.Record = nil })
	bothRefuse(t, r, "c1", pr, union.ErrExpandRecordMissing)
	wantNothingWritten(t, r, "c1", expandMerge)
}

func TestExpandEvidence_DamagedStoredRecordIsFinalMissing(t *testing.T) { // PIP-9, SEC-1
	t.Parallel()
	r := newRig(t)
	pr := r.expandFor(expandMerge)
	r.merges.setErr(fmt.Errorf("read merged change: %w", verify.ErrNonswitchRecordDamaged))
	bothRefuse(t, r, "c1", pr, union.ErrExpandRecordMissing)
	bothRefuse(t, r, "c1", pr, verify.ErrNonswitchRecordDamaged)
	wantNothingWritten(t, r, "c1", expandMerge)
}

func TestExpandEvidence_RefusesPersistedContractPhaseRecord(t *testing.T) { // PIP-9, SEC-11
	t.Parallel()
	r := newRig(t)
	pr := r.expandFor(expandMerge)
	r.editMerge(pr, func(m *verify.MergedChange) {
		m.Record.Declaration.Migration = &nonswitch.Migration{ID: "m1", Phase: nonswitch.PhaseContract}
		*m.Record = sealed(*m.Record)
	})
	bothRefuse(t, r, "c1", pr, union.ErrExpandMergeUnbound)
	wantNothingWritten(t, r, "c1", expandMerge)
}

func TestExpandEvidence_UnmergedIsNotMerged(t *testing.T) { // PIP-9
	t.Parallel()
	r := newRig(t)
	bothRefuse(t, r, "c1", 900, union.ErrExpandNotMerged) // Verify has no merge of this pull request
	wantNothingWritten(t, r, "c1", expandMerge)
	if _, err := r.svc.ExpandEvidence(t.Context(), r.repo, 0); err == nil || errors.Is(err, union.ErrExpandNotMerged) {
		t.Errorf("ExpandEvidence(0) = %v, want a refusal that is not a retry", err)
	}
	if _, err := r.svc.AssignContractTrain(t.Context(), r.repo, contractFor("c1"), -1); err == nil || errors.Is(err, union.ErrExpandNotMerged) {
		t.Errorf("AssignContractTrain(-1) = %v, want a refusal that is not a retry", err)
	}
}

func TestExpandEvidence_RefusesStoredRecordVariants(t *testing.T) { // PIP-9, SEC-1
	t.Parallel()
	other := sha(8)
	tests := map[string]func(m *verify.MergedChange){
		"another commit": func(m *verify.MergedChange) { m.Commit = other },
		"another head":   func(m *verify.MergedChange) { m.Head = other },
		"no pass":        func(m *verify.MergedChange) { m.HadPass = false },
	}
	for name, bad := range tests {
		t.Run(name, func(t *testing.T) {
			t.Parallel()
			t.Run("fresh", func(t *testing.T) {
				t.Parallel()
				r := newRig(t)
				pr := r.expandFor(expandMerge)
				r.editMerge(pr, bad)
				bothRefuse(t, r, "c1", pr, union.ErrExpandMergeUnbound)
				wantNothingWritten(t, r, "c1", expandMerge)
			})
			t.Run("after the merge was bound", func(t *testing.T) {
				t.Parallel()
				wantBoundMergeNotShortcut(t, bad)
			})
		})
	}
}

func TestExpandEvidence_RefusesMalformedExpandRecord(t *testing.T) { // PIP-9, SEC-1
	t.Parallel()
	tests := map[string]func(rec *nonswitch.Record){
		// Re-sealed, so CheckExpand passes and only union's own forge and repo check refuses them.
		"wrong forge": func(rec *nonswitch.Record) {
			rec.Forge = "gitlab"
			*rec = sealed(*rec)
		},
		"wrong repo": func(rec *nonswitch.Record) {
			rec.Repo = "other"
			*rec = sealed(*rec)
		},
		"pr zero":        func(rec *nonswitch.Record) { rec.PR = 0 },
		"invalid change": func(rec *nonswitch.Record) { rec.Change = "bad change!" },
		"bad head":       func(rec *nonswitch.Record) { rec.HeadSHA = "main" },
		"short head": func(rec *nonswitch.Record) {
			rec.HeadSHA = rec.HeadSHA[:20]
			*rec = sealed(*rec)
		},
		"short candidate":               func(rec *nonswitch.Record) { rec.CandidateSHA = rec.CandidateSHA[:20] },
		"no baseline":                   func(rec *nonswitch.Record) { rec.BaselineSHA = "" },
		"short baseline":                func(rec *nonswitch.Record) { rec.BaselineSHA = rec.BaselineSHA[:20] },
		"baseline is candidate":         func(rec *nonswitch.Record) { rec.BaselineSHA = rec.CandidateSHA },
		"no migration":                  func(rec *nonswitch.Record) { rec.Declaration.Migration = nil },
		"declaration of another PR":     func(rec *nonswitch.Record) { rec.Declaration.PR++ },
		"declaration of another change": func(rec *nonswitch.Record) { rec.Declaration.Change = "other-change" },
		"digest mismatch":               func(rec *nonswitch.Record) { rec.DeclarationDigest = digest(3) },
		"disposition blocked":           func(rec *nonswitch.Record) { rec.Disposition = nonswitch.Blocked },
		"generation 0":                  func(rec *nonswitch.Record) { rec.Generation = 0 },
		"approval revision mismatch":    func(rec *nonswitch.Record) { rec.ApprovalRevision = digest(4) },
		"invalid declaration": func(rec *nonswitch.Record) {
			rec.Declaration.Rationale = ""
			*rec = sealed(*rec)
		},
	}
	for name, mut := range tests {
		t.Run(name, func(t *testing.T) {
			t.Parallel()
			r := newRig(t)
			pr := r.expandFor(expandMerge)
			r.editMerge(pr, func(m *verify.MergedChange) { mut(m.Record) })
			bothRefuse(t, r, "c1", pr, union.ErrExpandMergeUnbound)
			wantNothingWritten(t, r, "c1", expandMerge)
		})
	}
}

func TestExpandEvidence_NotMergedYetIsRetryable(t *testing.T) { // PIP-9
	t.Parallel()
	r := newRig(t)
	rec := withPR(r.expandRecordOf(expandMerge), 900) // Verify has no record of this pull request yet.
	bothRefuse(t, r, "c1", 900, union.ErrExpandNotMerged)
	wantNothingWritten(t, r, "c1", expandMerge)
	r.merges.put(r.repo, 900, verify.MergedChange{
		MergeRecord: verify.MergeRecord{Head: rec.HeadSHA, Commit: expandMerge, At: r.now(), HadPass: true}, Node: rec.Change, Record: &rec,
	})
	if ev, err := r.svc.ExpandEvidence(t.Context(), r.repo, 900); err != nil || ev.Qualified {
		t.Errorf("ExpandEvidence after the merge was recorded = %+v, %v, want no evidence yet", ev, err)
	}
	if a, err := r.svc.AssignContractTrain(t.Context(), r.repo, contractFor("c1"), 900); !errors.Is(err, union.ErrExpandNotQualified) || a.Train != "" {
		t.Errorf("AssignContractTrain after the merge was recorded = %+v, %v, want it queued", a, err)
	}
	if e := r.sched().ExpandPending; len(e) != 1 || e[0].Change != "c1" {
		t.Errorf("queue = %+v", e)
	}
}

func TestExpandEvidence_MergesPortErrorFailsClosed(t *testing.T) { // PIP-9
	t.Parallel()
	r := newRig(t)
	pr := r.expandFor(expandMerge)
	boom := errors.New("verify store is down")
	r.merges.setErr(boom)
	ev, err := r.svc.ExpandEvidence(t.Context(), r.repo, pr)
	if !errors.Is(err, boom) || errors.Is(err, union.ErrExpandNotMerged) || errors.Is(err, union.ErrExpandMergeUnbound) || ev.Qualified {
		t.Errorf("ExpandEvidence = %+v, %v, want the wrapped port error", ev, err)
	}
	a, err := r.svc.AssignContractTrain(t.Context(), r.repo, contractFor("c1"), pr)
	if !errors.Is(err, boom) || errors.Is(err, union.ErrExpandNotMerged) || errors.Is(err, union.ErrExpandMergeUnbound) || errors.Is(err, union.ErrExpandNotQualified) || a.Train != "" {
		t.Errorf("AssignContractTrain = %+v, %v, want the wrapped port error", a, err)
	}
	wantNothingWritten(t, r, "c1", expandMerge)
}

func TestExpand_UnknownPullRequestsGrowNothing(t *testing.T) { // PIP-9, SEC-1
	t.Parallel()
	r := newRig(t)
	ctx := t.Context()
	n := union.DefaultMaxExpand + 44
	for i := range n {
		pr := 1000 + i // Verify recorded no merge of it
		if _, err := r.svc.ExpandEvidence(ctx, r.repo, pr); !errors.Is(err, union.ErrExpandNotMerged) {
			t.Fatalf("ExpandEvidence(%d) = %v", i, err)
		}
		if _, err := r.svc.AssignContractTrain(ctx, r.repo, contractFor(fmt.Sprintf("c%d", i)), pr); !errors.Is(err, union.ErrExpandNotMerged) {
			t.Fatalf("AssignContractTrain(%d) = %v", i, err)
		}
	}
	if e := r.sched().ExpandPending; len(e) != 0 {
		t.Fatalf("%d queue entries after unknown pull requests", len(e))
	}
	if _, err := r.assign(ctx, "legit", expandMerge); !errors.Is(err, union.ErrExpandNotQualified) {
		t.Errorf("a legitimate expand merge = %v, want it queued", err)
	}
	if e := r.sched().ExpandPending; len(e) != 1 {
		t.Errorf("queue = %+v", e)
	}
}

func TestExpandEvidence_RefusesMergeRecordedUnderAnotherRepo(t *testing.T) { // PIP-9, SEC-1
	t.Parallel()
	r := newRig(t)
	pr := r.expandFor(expandMerge)
	m := r.merges.by[mergeKey{r.repo, pr}]
	delete(r.merges.by, mergeKey{r.repo, pr}) // none under this repo
	r.merges.put("other/repo", pr, m)
	bothRefuse(t, r, "c1", pr, union.ErrExpandNotMerged)
	wantNothingWritten(t, r, "c1", expandMerge)
}

func TestAssignContractTrain_KeepsResolvedQueueEntries(t *testing.T) { // PIP-9
	t.Parallel()
	r := newRig(t)
	ctx := t.Context()
	m1, m2 := expandMerge, sha(13)
	for change, merge := range map[string]string{"c1": m1, "c2": m2} {
		if _, err := r.assign(ctx, change, merge); !errors.Is(err, union.ErrExpandNotQualified) {
			t.Fatalf("%s = %v, want it queued", change, err)
		}
	}
	r.startTrain()
	r.ci(allSuccess)
	v1 := r.finishTrain()
	if v1.State != "qualified" {
		t.Fatalf("train = %s", v1.State)
	}
	// Train 1 resolved M1 for c1: a resolved entry, and its expand row once the evidence is read.
	if ev, err := r.svc.ExpandEvidence(ctx, r.repo, r.expandFor(m1)); err != nil || !ev.Qualified {
		t.Fatalf("evidence of M1 = %+v, %v", ev, err)
	}
	resolved := func() bool {
		for _, e := range r.sched().ExpandPending {
			if e.Change == "c1" && e.ExpandMerge == m1 && e.Train == v1.ID {
				return true
			}
		}
		return false
	}
	if !resolved() {
		t.Fatalf("no resolved entry c1/M1/%s: %+v", v1.ID, r.sched().ExpandPending)
	}
	if _, ok := r.rowRaw(expandRowOf(r, m1)); !ok {
		t.Fatal("no expand row of M1")
	}
	// c1 is assigned again for M2, whose expand is in a qualified train.
	if _, err := r.assign(ctx, "c1", m2); err != nil {
		t.Fatal(err)
	}
	if !resolved() {
		t.Errorf("the resolved entry of M1 was dropped: %+v", r.sched().ExpandPending)
	}
	// Without its expand row, the resolved entry is corruption, not an unknown merge.
	r.tamper(expandRowOf(r, m1), func(m jsonObject) { m.set("merge", sha(5)) })
	if ev, err := r.svc.ExpandEvidence(ctx, r.repo, r.expandFor(m1)); !errors.Is(err, union.ErrCorrupt) || ev.Qualified {
		t.Errorf("ExpandEvidence(M1) = %+v, %v, want ErrCorrupt", ev, err)
	}
}

// withPR is the record of another pull request, still well-formed.
func withPR(rec nonswitch.Record, pr int) nonswitch.Record {
	rec.PR, rec.Declaration.PR = pr, pr
	return sealed(rec)
}

func TestAssignContractTrain_RefusesContractOfAnotherMigration(t *testing.T) { // PIP-9, SEC-1
	t.Parallel()
	tests := map[string]func(c *nonswitch.Declaration, expand nonswitch.Record){
		"another migration ID":      func(c *nonswitch.Declaration, _ nonswitch.Record) { c.Migration.ID = "m2" },
		"expand phase":              func(c *nonswitch.Declaration, _ nonswitch.Record) { c.Migration.Phase = nonswitch.PhaseExpand },
		"no migration":              func(c *nonswitch.Declaration, _ nonswitch.Record) { c.Migration = nil },
		"same PR as the expand":     func(c *nonswitch.Declaration, e nonswitch.Record) { c.PR = e.PR },
		"same change as the expand": func(c *nonswitch.Declaration, e nonswitch.Record) { c.Change = e.Change },
		"invalid declaration":       func(c *nonswitch.Declaration, _ nonswitch.Record) { c.Rationale = "" },
	}
	for name, mut := range tests {
		t.Run(name, func(t *testing.T) {
			t.Parallel()
			r := newRig(t)
			rec := r.expandRecordOf(expandMerge)
			c := contractFor("c1")
			mut(&c, rec)
			a, err := r.svc.AssignContractTrain(t.Context(), r.repo, c, rec.PR)
			if !errors.Is(err, union.ErrExpandMergeUnbound) || a != (nonswitch.ContractAssignment{}) {
				t.Errorf("AssignContractTrain = %+v, %v, want ErrExpandMergeUnbound", a, err)
			}
			wantNothingWritten(t, r, c.Change, expandMerge)
		})
	}
}

func TestAssignContractTrain_RefusesExpandPRofAnotherMigration(t *testing.T) { // PIP-9, SEC-11
	t.Parallel()
	r := newRig(t)
	pr := r.expandFor(expandMerge)
	r.editMerge(pr, func(m *verify.MergedChange) {
		m.Record.Declaration.Migration = &nonswitch.Migration{ID: "m2", Phase: nonswitch.PhaseExpand}
		*m.Record = sealed(*m.Record)
	})
	a, err := r.svc.AssignContractTrain(t.Context(), r.repo, contractFor("c1"), pr) // the contract is of m1
	if !errors.Is(err, union.ErrExpandMergeUnbound) || a != (nonswitch.ContractAssignment{}) {
		t.Errorf("AssignContractTrain = %+v, %v, want ErrExpandMergeUnbound", a, err)
	}
	wantNothingWritten(t, r, "c1", expandMerge)
}

func TestAssignContractTrain_ReturnsBoundAssignment(t *testing.T) { // PIP-9, SEC-11
	t.Parallel()
	r, done := qualifyTrain1(t)
	pr := r.expandFor(expandMerge)
	for _, name := range []string{"new", "standing"} {
		a, err := r.svc.AssignContractTrain(t.Context(), r.repo, contractFor("c1"), pr)
		if err != nil {
			t.Fatalf("%s: %v", name, err)
		}
		ev, err := r.svc.ExpandEvidence(t.Context(), r.repo, pr)
		if err != nil {
			t.Fatal(err)
		}
		want := nonswitch.ContractAssignment{
			Change: "c1", Train: a.Train, Seq: a.Seq, ExpandMerge: expandMerge, ExpandTrain: done.ID,
		}
		if diff := cmp.Diff(want, a); diff != "" {
			t.Errorf("%s: assignment (-want +got):\n%s", name, diff)
		}
		if a.Train == "" || a.Train == done.ID || a.Seq <= ev.Seq || a.ExpandTrain != ev.Train || a.ExpandMerge != ev.MergeSHA {
			t.Errorf("%s: assignment %+v is not after the expand train %+v", name, a, ev)
		}
	}
}

func TestAssignContractTrain_SeqIsTheTrainsSequenceAfterALaterExpandTrain(t *testing.T) { // PIP-9, SEC-11
	t.Parallel()
	r, a := oneFeatureTrain(t)
	r.startTrain()
	r.ci(failUnit)
	if t1 := r.finishTrain(); t1.State != "blocked" {
		t.Fatalf("t1 = %s", t1.State)
	}
	// Train 2 is the first qualified train of the merge: the expand train's sequence number is not 1.
	r.pass(a, "run-a2")
	r.clock.Advance(2 * time.Hour)
	r.ci(allSuccess)
	r.mustReread()
	t2 := r.finishTrain()
	if t2.State != "qualified" || t2.Seq != 2 {
		t.Fatalf("t2 = %s seq %d", t2.State, t2.Seq)
	}
	pr := r.expandFor(expandMerge)
	ev, err := r.svc.ExpandEvidence(t.Context(), r.repo, pr)
	if err != nil || ev.Train != t2.ID || ev.Seq != 2 {
		t.Fatalf("evidence = %+v, %v, want train 2", ev, err)
	}
	want := r.sched().Seq + 1
	for _, name := range []string{"new", "standing"} {
		asg, err := r.svc.AssignContractTrain(t.Context(), r.repo, contractFor("c1"), pr)
		if err != nil {
			t.Fatalf("%s: %v", name, err)
		}
		if asg.Train != trainID(r, want) || asg.Seq != want || asg.Seq <= ev.Seq {
			t.Errorf("%s: assignment %+v, want train %s with seq %d after the expand train's %d", name, asg, trainID(r, want), want, ev.Seq)
		}
	}
}

func TestAssignContractTrain_AcceptsValidRecordAndContract(t *testing.T) { // PIP-9, SEC-1
	t.Parallel()
	r, done := qualifyTrain1(t)
	rec := r.expandRecordOf(expandMerge)
	if err := rec.CheckExpand(); err != nil {
		t.Fatalf("the rig's expand record is not well-formed: %v", err)
	}
	a, err := r.svc.AssignContractTrain(t.Context(), r.repo, contractFor("c1"), rec.PR)
	if err != nil || a.Train == "" || a.Train == done.ID {
		t.Errorf("AssignContractTrain = %+v, %v, want a train after %s", a, err, done.ID)
	}
}

// unresolvedExpand counts the queue entries no train resolved.
func unresolvedExpand(r *rig) (n int) {
	for _, e := range r.sched().ExpandPending {
		if e.Train == "" {
			n++
		}
	}
	return n
}

// wantQueueOf checks the entries of the change: none, or one unresolved entry for the merge.
func wantQueueOf(t *testing.T, r *rig, change, merge string) {
	t.Helper()
	n := 0
	for _, e := range r.sched().ExpandPending {
		if e.Change != change {
			continue
		}
		n++
		if merge == "" || e.ExpandMerge != merge || e.Train != "" {
			t.Errorf("an unexpected entry of %s: %+v", change, e)
		}
	}
	if (merge == "") != (n == 0) || n > 1 {
		t.Errorf("%d entries of %s, want merge %q", n, change, merge)
	}
}

func TestAssignContractTrain_ReassignDropsStaleQueueEntry(t *testing.T) { // PIP-9
	t.Parallel()
	for _, withC2 := range []bool{false, true} {
		t.Run(fmt.Sprintf("other change queued=%v", withC2), func(t *testing.T) {
			t.Parallel()
			r, v1 := qualifyTrain1(t)
			ctx := t.Context()
			m1, m2 := expandMerge, sha(13)
			r.anc.denyPair(m2, v1.Candidate.SHA)
			first, err := r.assign(ctx, "c1", m1)
			if err != nil || first != trainID(r, 2) {
				t.Fatalf("assigned %q, %v", first, err)
			}
			// Its train is skipped: the assignment no longer stands, and M2 has no evidence, so it is queued.
			r.clock.Advance(2 * time.Hour)
			r.mustReread()
			r.wantState(2, "skipped")
			if _, err = r.assign(ctx, "c1", m2); !errors.Is(err, union.ErrExpandNotQualified) {
				t.Fatalf("c1 for M2 = %v, want it queued", err)
			}
			c2Merge := ""
			if withC2 {
				c2Merge = m2
				if _, err = r.assign(ctx, "c2", m2); !errors.Is(err, union.ErrExpandNotQualified) {
					t.Fatalf("c2 for M2 = %v, want it queued", err)
				}
			}
			queued := unresolvedExpand(r)
			next, err := r.assign(ctx, "c1", m1)
			if err != nil || next != trainID(r, 3) {
				t.Fatalf("reassigned %q, %v, want train 3", next, err)
			}
			if recs := r.audits("contract-train-assigned"); len(recs) != 2 || recs[1].Attrs["replaced_train"] != first {
				t.Errorf("audit records = %+v", recs)
			}
			wantQueueOf(t, r, "c1", "")
			wantQueueOf(t, r, "c2", c2Merge)
			if n := unresolvedExpand(r); n != queued-1 {
				t.Errorf("%d unresolved entries, want %d: the slot of c1's M2 is free", n, queued-1)
			}
			b := r.newFeature("b", "featB")
			r.pass(b, "run-b")
			r.clock.Advance(3 * time.Hour)
			r.mustReread()
			if has := slices.Contains(r.cands.last().Contains, m2); has != (c2Merge != "") {
				t.Errorf("the next train's request contains M2 = %v, want %v", has, withC2)
			}
		})
	}
}

func TestAssignContractTrain_OneUnresolvedMergePerChange(t *testing.T) { // PIP-9
	t.Parallel()
	r := newRigWith(t, rigOpts{cfg: func(c *union.Config) { c.MaxExpand = 1 }})
	ctx := t.Context()
	m1, m2 := sha(12), sha(13)
	r.anc.denyPair(m1, sha(3))
	r.anc.denyPair(m2, sha(3))
	// With MaxExpand 1, the second request replaces the first instead of filling the queue.
	for _, m := range []string{m1, m2} {
		if _, err := r.assign(ctx, "c1", m); !errors.Is(err, union.ErrExpandNotQualified) {
			t.Fatalf("c1 for %s = %v, want it queued", m, err)
		}
	}
	if e := r.sched().ExpandPending; len(e) != 1 || e[0].Change != "c1" || e[0].ExpandMerge != m2 {
		t.Fatalf("queue = %+v, want only (c1, M2)", e)
	}
	ver := r.schedVersion()
	if _, err := r.assign(ctx, "c1", m2); !errors.Is(err, union.ErrExpandNotQualified) {
		t.Fatalf("c1 for M2 again = %v", err)
	}
	if e := r.sched().ExpandPending; len(e) != 1 {
		t.Errorf("queue = %+v, want one entry", e)
	}
	if got := r.schedVersion(); got != ver {
		t.Errorf("the schedule row moved from %v to %v on an idempotent request", ver, got)
	}
	// A second change cannot take the one slot, and the full queue still protects it.
	if _, err := r.assign(ctx, "c2", m1); !errors.Is(err, union.ErrExpandFull) {
		t.Errorf("c2 for M1 = %v, want ErrExpandFull", err)
	}
	r2 := newRig(t)
	for _, step := range []struct{ change, merge string }{{"c1", m1}, {"c2", m2}, {"c1", m2}} {
		r2.anc.denyPair(step.merge, sha(3))
		if _, err := r2.assign(ctx, step.change, step.merge); !errors.Is(err, union.ErrExpandNotQualified) {
			t.Fatalf("%s for %s = %v", step.change, step.merge, err)
		}
	}
	var pairs []string
	for _, e := range r2.sched().ExpandPending {
		pairs = append(pairs, e.Change+"/"+e.ExpandMerge[:2])
	}
	if want := []string{"c2/" + m2[:2], "c1/" + m2[:2]}; !slices.Equal(pairs, want) {
		t.Errorf("queue = %v, want %v: c2's entry is unaffected", pairs, want)
	}
}

func TestNew_RequiresMerges(t *testing.T) { // PIP-9
	t.Parallel()
	r := newRig(t)
	d := r.deps()
	d.Merges = nil
	if _, err := union.New(d, r.cfg); err == nil {
		t.Fatal("New accepted nil merges: an expand merge could not be bound to its record")
	}
}

// wantBoundMergeNotShortcut checks that a bound expand row and a standing assignment do not skip the read of Verify's
// record: a bad record refuses both an unrelated change and the standing one, and nothing moves.
func wantBoundMergeNotShortcut(t *testing.T, bad func(m *verify.MergedChange)) {
	t.Helper()
	r, _ := qualifyTrain1(t)
	if _, err := r.assign(t.Context(), "c1", expandMerge); err != nil {
		t.Fatal(err)
	}
	if ev, err := r.svc.ExpandEvidence(t.Context(), r.repo, r.expandFor(expandMerge)); err != nil || !ev.Qualified {
		t.Fatalf("legitimate evidence = %+v, %v", ev, err)
	}
	// Another expand change's pull request, whose record names the bound merge: a bound row is no shortcut.
	pr2 := r.expandFor(sha(9))
	r.editMerge(pr2, func(m *verify.MergedChange) {
		m.Commit = expandMerge
		m.Record.CandidateSHA = expandMerge // so the refusal comes from the bad merge record, not the candidate check
		*m.Record = sealed(*m.Record)
		bad(m)
	})
	before := r.sched()
	calls := r.merges.callCount()
	bothRefuse(t, r, "c2", pr2, union.ErrExpandMergeUnbound)
	if n := r.merges.callCount(); n != calls+2 {
		t.Errorf("Verify was asked %d times, want 2: the refusal must come from its record", n-calls)
	}
	// The standing change c1 is no shortcut either: a bad record of its own expand change refuses before the assign
	// row is looked at, and the assignment stays as it was.
	rawBefore, _ := r.rowRaw(assignRowOf(r, "c1"))
	auditsBefore := len(r.audits("contract-train-assigned"))
	pr1 := r.expandFor(expandMerge)
	r.editMerge(pr1, bad)
	if a, err := r.svc.AssignContractTrain(t.Context(), r.repo, contractFor("c1"), pr1); !errors.Is(err, union.ErrExpandMergeUnbound) || a.Train != "" {
		t.Errorf("AssignContractTrain of the standing change = %+v, %v, want ErrExpandMergeUnbound", a, err)
	}
	if rawAfter, _ := r.rowRaw(assignRowOf(r, "c1")); !cmp.Equal(rawBefore, rawAfter) {
		t.Error("the standing assign row changed")
	}
	if n := len(r.audits("contract-train-assigned")); n != auditsBefore {
		t.Errorf("%d contract-train-assigned records, want %d", n, auditsBefore)
	}
	if _, ok := r.rowRaw(assignRowOf(r, "c2")); ok {
		t.Error("an assign row was written for the unbound change")
	}
	if n := len(r.audits("contract-train-assigned")); n != 1 {
		t.Errorf("%d contract-train-assigned records, want 1", n)
	}
	if diff := cmp.Diff(before, r.sched()); diff != "" {
		t.Errorf("the schedule changed (-before +after):\n%s", diff)
	}
}

// ---- WI-26ha: the both-phases recheck reads the durable assignments ----

// tassignRowOf is the assignment index row of train 2, the train the tests assign to.
func tassignRowOf(r *rig) string {
	return "tassign:" + repoHex(r.repo) + ":2"
}

func trainRowOf(r *rig) string { return "train:" + repoHex(r.repo) + ":1" }

// evictCache empties the schedule's assignment cache and its finished index, as eviction or a rebuild would.
func evictCache(r *rig) {
	r.tamper("sched:"+repoHex(r.repo), func(m jsonObject) {
		m.set("contract_assignments", []any{})
		m.set("finished", []any{})
	})
}

// startTrain2 passes a new feature and runs the re-read that starts (or aborts) train 2.
func startTrain2(r *rig) {
	r.t.Helper()
	b := r.newFeature("b", "featB")
	r.pass(b, "run-b")
	r.clock.Advance(3 * time.Hour)
	r.mustReread()
}

// wantBothPhasesAbort checks that train 2 aborted for both-phases, no job went out for it, exactly one new
// ReasonAborted page went out since pagesBefore, and the repo is not wedged: the line does not stop and the next train
// starts once its inputs change, as after any abort.
func wantBothPhasesAbort(r *rig, jobsBefore, pagesBefore int) {
	r.t.Helper()
	if v := r.wantState(2, "aborted"); v.Reason != "both-phases" {
		r.t.Errorf("train 2 = %s %q, want a both-phases abort", v.State, v.Reason)
	}
	if n := len(r.disp.all()); n != jobsBefore {
		r.t.Errorf("%d jobs dispatched, want %d", n, jobsBefore)
	}
	if n := r.pagesOfReason(union.ReasonAborted) - pagesBefore; n != 1 {
		r.t.Errorf("%d new %s pages, want 1", n, union.ReasonAborted)
	}
}

// hidingStore makes chosen rows read as absent: the store has no delete, and this is what a lost row looks like.
type hidingStore struct {
	store.Store
	mu     sync.Mutex
	hidden map[string]bool
}

func (h *hidingStore) hide(id string) {
	h.mu.Lock()
	defer h.mu.Unlock()
	h.hidden[id] = true
}

func (h *hidingStore) unhideAll() {
	h.mu.Lock()
	defer h.mu.Unlock()
	h.hidden = map[string]bool{}
}

func (h *hidingStore) isHidden(id string) bool {
	h.mu.Lock()
	defer h.mu.Unlock()
	return h.hidden[id]
}

func (h *hidingStore) Tx(ctx context.Context, fn func(ctx context.Context, tx store.Txn) error) error {
	return h.Store.Tx(ctx, func(ctx context.Context, tx store.Txn) error {
		return fn(ctx, hidingTxn{Txn: tx, h: h})
	})
}

type hidingTxn struct {
	store.Txn
	h *hidingStore
}

func (t hidingTxn) Get(ctx context.Context, kind store.Kind, id string) (store.Row, error) {
	if t.h.isHidden(id) {
		return store.Row{}, store.ErrNotFound
	}
	return t.Txn.Get(ctx, kind, id)
}

func (t hidingTxn) GetForShare(ctx context.Context, kind store.Kind, id string) (store.Row, error) {
	if t.h.isHidden(id) {
		return store.Row{}, store.ErrNotFound
	}
	return t.Txn.GetForShare(ctx, kind, id)
}

func (t hidingTxn) GetForUpdate(ctx context.Context, kind store.Kind, id string) (store.Row, error) {
	if t.h.isHidden(id) {
		return store.Row{}, store.ErrNotFound
	}
	return t.Txn.GetForUpdate(ctx, kind, id)
}

// qualifyTrain1Hiding is qualifyTrain1 on a store that can hide rows.
func qualifyTrain1Hiding(t *testing.T) (*rig, *hidingStore) {
	t.Helper()
	hs := &hidingStore{hidden: map[string]bool{}}
	r := newRigWith(t, rigOpts{store: func(t *testing.T, clock func() time.Time) store.Store {
		t.Helper()
		ms, err := memstore.New(clock)
		if err != nil {
			t.Fatal(err)
		}
		t.Cleanup(func() { _ = ms.Close() })
		hs.Store = ms
		return hs
	}})
	r.pass(r.newFeature("a", "featA"), "run-a")
	r.startTrain()
	r.ci(allSuccess)
	if v := r.finishTrain(); v.State != "qualified" {
		t.Fatalf("train 1 = %s", v.State)
	}
	return r, hs
}

func TestTrain_EvictedAssignmentStillRechecked(t *testing.T) { // PIP-9, SEC-11
	t.Parallel()
	other := "sha256:" + strings.Repeat("ab", 32)
	tests := map[string]struct {
		tamper func(r *rig, hs *hidingStore)
		reason string
	}{
		"expand train is the contract train": {func(r *rig, _ *hidingStore) {
			r.tamper(assignRowOf(r, "c"), func(m jsonObject) { m.set("expand_train", trainID(r, 2)) })
		}, "expand_train_not_earlier"},
		"train of another repo": {func(r *rig, _ *hidingStore) {
			r.tamper(assignRowOf(r, "c"), func(m jsonObject) { m.set("train", "t:forged:9") })
		}, "assign_mismatch"},
		"train 99": {func(r *rig, _ *hidingStore) {
			r.tamper(assignRowOf(r, "c"), func(m jsonObject) { m.set("train", trainID(r, 99)) })
		}, "assign_mismatch"},
		"train 1": {func(r *rig, _ *hidingStore) {
			r.tamper(assignRowOf(r, "c"), func(m jsonObject) { m.set("train", trainID(r, 1)) })
		}, "assign_mismatch"},
		"other manifest": {func(r *rig, _ *hidingStore) {
			r.tamper(expandRowOf(r, expandMerge), func(m jsonObject) { m.set("manifest", other) })
		}, "expand_manifest_mismatch"},
		"damaged manifest": {func(r *rig, _ *hidingStore) {
			r.tamper(expandRowOf(r, expandMerge), func(m jsonObject) { m.set("manifest", "nope") })
		}, "expand_damaged"},
		"expand train is a probe": {func(r *rig, _ *hidingStore) {
			r.tamper(trainRowOf(r), func(m jsonObject) { m.set("kind", "probe"); m.set("recovery", "r:x:1") })
		}, "expand_train_not_qualified"},
		"expand train is a replacement": {func(r *rig, _ *hidingStore) {
			r.tamper(trainRowOf(r), func(m jsonObject) { m.set("kind", "replacement"); m.set("recovery", "r:x:1") })
		}, "expand_train_not_qualified"},
		"expand train is blocked": {func(r *rig, _ *hidingStore) {
			r.tamper(trainRowOf(r), func(m jsonObject) { m.set("state", "blocked") })
		}, "expand_train_not_qualified"},
		"assign row version 2": {func(r *rig, _ *hidingStore) {
			r.tamper(assignRowOf(r, "c"), func(m jsonObject) { m.set("v", 2) })
		}, "assign_damaged"},
		"assign row names another change": {func(r *rig, _ *hidingStore) {
			r.tamper(assignRowOf(r, "c"), func(m jsonObject) { m.set("change", "zz") })
		}, "assign_damaged"},
		"assign row damaged expand merge": {func(r *rig, _ *hidingStore) {
			r.tamper(assignRowOf(r, "c"), func(m jsonObject) { m.set("expand_merge", "nope") })
		}, "assign_damaged"},
		"assign row unknown field": {func(r *rig, _ *hidingStore) {
			r.tamper(assignRowOf(r, "c"), func(m jsonObject) { m.set("extra", 1) })
		}, "assign_damaged"},
		"expand row names train 3": {func(r *rig, _ *hidingStore) {
			r.tamper(expandRowOf(r, expandMerge), func(m jsonObject) {
				m.set("train", trainID(r, 3))
				m.set("seq", 3)
			})
		}, "expand_train_mismatch"},
		"expand row hidden":               {func(r *rig, hs *hidingStore) { hs.hide(expandRowOf(r, expandMerge)) }, "expand_missing"},
		"expand train row is undecodable": {func(r *rig, _ *hidingStore) { r.plant(trainRowOf(r), map[string]any{"state": 5}) }, "expand_damaged"},
	}
	for name, tc := range tests {
		t.Run(name, func(t *testing.T) {
			t.Parallel()
			r, hs := qualifyTrain1Hiding(t)
			if train, err := r.assign(t.Context(), "c", expandMerge); err != nil || train != trainID(r, 2) {
				t.Fatalf("assigned %q, %v", train, err)
			}
			evictCache(r)
			tc.tamper(r, hs)
			jobs := len(r.disp.all())
			pages := r.pagesOfReason(union.ReasonAborted)
			startTrain2(r)
			wantBothPhasesAbort(r, jobs, pages)
			wantDamage(t, damageLog(r), tc.reason, "c")
		})
	}
}

func TestTrain_EvictedLegitimateAssignmentStarts(t *testing.T) { // PIP-9
	t.Parallel()
	r, _ := qualifyTrain1(t)
	if train, err := r.assign(t.Context(), "c", expandMerge); err != nil || train != trainID(r, 2) {
		t.Fatalf("assigned %q, %v", train, err)
	}
	evictCache(r)
	startTrain2(r)
	if v := r.wantState(2, "running"); v.Reason == "both-phases" {
		t.Errorf("train 2 = %+v", v)
	}
}

func TestAssignContractTrain_WritesTrainAssignmentIndex(t *testing.T) { // PIP-9
	t.Parallel()
	r, _ := qualifyTrain1(t)
	ctx := t.Context()
	for _, c := range []string{"d", "c"} {
		if train, err := r.assign(ctx, c, expandMerge); err != nil || train != trainID(r, 2) {
			t.Fatalf("assign %s: %q, %v", c, train, err)
		}
	}
	row, ok := r.rowRaw(tassignRowOf(r))
	if !ok {
		t.Fatal("no assignment index row for train 2")
	}
	var got struct {
		V       int      `json:"v"`
		Train   string   `json:"train"`
		Changes []string `json:"changes"`
	}
	if err := json.Unmarshal(row.Payload, &got); err != nil {
		t.Fatal(err)
	}
	want := got
	want.V, want.Train, want.Changes = 1, trainID(r, 2), []string{"c", "d"}
	if diff := cmp.Diff(want, got); diff != "" {
		t.Errorf("index row (-want +got):\n%s", diff)
	}
	if _, err := r.assign(ctx, "c", expandMerge); err != nil {
		t.Fatal(err)
	}
	if again, _ := r.rowRaw(tassignRowOf(r)); again.Version != row.Version {
		t.Errorf("index version %d after a repeat assign, want %d", again.Version, row.Version)
	}
}

func TestTrain_AssignmentIndexDamageAborts(t *testing.T) { // PIP-9, SEC-11
	t.Parallel()
	many := make([]any, union.MaxTrainAssignments+1)
	for i := range many {
		many[i] = fmt.Sprintf("c%04d", i)
	}
	tests := map[string]func(m jsonObject){
		"unknown field":  func(m jsonObject) { m.set("extra", 1) },
		"version 2":      func(m jsonObject) { m.set("v", 2) },
		"wrong train":    func(m jsonObject) { m.set("train", "t:forged:2") },
		"unsorted":       func(m jsonObject) { m.set("changes", []any{"d", "c"}) },
		"duplicates":     func(m jsonObject) { m.set("changes", []any{"c", "c"}) },
		"empty":          func(m jsonObject) { m.set("changes", []any{}) },
		"null":           func(m jsonObject) { m.set("changes", nil) },
		"invalid change": func(m jsonObject) { m.set("changes", []any{""}) },
		"too many":       func(m jsonObject) { m.set("changes", many) },
	}
	for name, tamper := range tests {
		t.Run(name, func(t *testing.T) {
			t.Parallel()
			r, _ := qualifyTrain1(t)
			if _, err := r.assign(t.Context(), "c", expandMerge); err != nil {
				t.Fatal(err)
			}
			r.tamper(tassignRowOf(r), tamper)
			if _, err := r.assign(t.Context(), "other", expandMerge); !errors.Is(err, union.ErrCorrupt) {
				t.Errorf("assign past a damaged index: %v, want ErrCorrupt", err)
			}
			jobs := len(r.disp.all())
			pages := r.pagesOfReason(union.ReasonAborted)
			startTrain2(r)
			wantBothPhasesAbort(r, jobs, pages)
			wantDamage(t, damageLog(r), "index_damaged", "")
		})
	}
}

func TestTrain_DeletedAssignRowAbortsOnce(t *testing.T) { // PIP-9, SEC-11
	t.Parallel()
	t.Run("deleted assign row", func(t *testing.T) {
		t.Parallel()
		r, hs := qualifyTrain1Hiding(t)
		if _, err := r.assign(t.Context(), "c", expandMerge); err != nil {
			t.Fatal(err)
		}
		evictCache(r)
		hs.hide(assignRowOf(r, "c"))
		jobs := len(r.disp.all())
		pages := r.pagesOfReason(union.ReasonAborted)
		startTrain2(r)
		wantBothPhasesAbort(r, jobs, pages)
		// The line does not stop, but the abort's fingerprint holds the next train back until an input changes.
		r.finishTrain()
		hs.unhideAll()
		if train, err := r.assign(t.Context(), "c", expandMerge); err != nil || train != trainID(r, 3) {
			t.Fatalf("assigned %q, %v, want train 3", train, err)
		}
		r.clock.Advance(3 * time.Hour)
		r.mustReread()
		if r.hasTrain(3) || r.sched().Seq != 2 {
			t.Errorf("train 3 started with unchanged inputs (has row %v, seq %d)", r.hasTrain(3), r.sched().Seq)
		}
		c := r.newFeature("c", "prereq")
		r.pass(c, "run-c")
		r.clock.Advance(3 * time.Hour)
		r.mustReread()
		if v := r.wantState(3, "running"); v.Reason == "both-phases" {
			t.Errorf("train 3 = %+v", v)
		}
	})
	t.Run("index names a change never assigned", func(t *testing.T) {
		t.Parallel()
		r, _ := qualifyTrain1(t)
		if _, err := r.assign(t.Context(), "c", expandMerge); err != nil {
			t.Fatal(err)
		}
		r.tamper(tassignRowOf(r), func(m jsonObject) { m.set("changes", []any{"c", "never"}) })
		jobs := len(r.disp.all())
		pages := r.pagesOfReason(union.ReasonAborted)
		startTrain2(r)
		wantBothPhasesAbort(r, jobs, pages)
	})
}

func TestTrain_CacheEntryNotInIndexAborts(t *testing.T) { // PIP-9, SEC-11
	t.Parallel()
	tests := map[string]struct {
		tamper func(r *rig)
		reason string
		change string
	}{
		"not in the index": {func(r *rig) {
			r.tamper("sched:"+repoHex(r.repo), func(m jsonObject) {
				m.set("contract_assignments", []any{map[string]any{"change": "ghost", "expand_merge": expandMerge, "expand_train": trainID(r, 1), "train": trainID(r, 2)}})
			})
		}, "cache_not_indexed", "ghost"},
		"expand train is train 0": {func(r *rig) {
			r.tamper("sched:"+repoHex(r.repo), func(m jsonObject) {
				m.set("contract_assignments", []any{map[string]any{"change": "c", "expand_merge": expandMerge, "expand_train": trainID(r, 0), "train": trainID(r, 2)}})
			})
		}, "cache_disagrees", "c"},
		"expand train is another train": {func(r *rig) {
			r.tamper("sched:"+repoHex(r.repo), func(m jsonObject) {
				m.set("contract_assignments", []any{map[string]any{"change": "c", "expand_merge": expandMerge, "expand_train": trainID(r, 2), "train": trainID(r, 2)}})
			})
		}, "cache_disagrees", "c"},
		"expand fields disagree": {func(r *rig) {
			r.tamper("sched:"+repoHex(r.repo), func(m jsonObject) {
				m.set("contract_assignments", []any{map[string]any{"change": "c", "expand_merge": sha(15), "expand_train": trainID(r, 1), "train": trainID(r, 2)}})
			})
		}, "cache_disagrees", "c"},
	}
	for name, tc := range tests {
		t.Run(name, func(t *testing.T) {
			t.Parallel()
			r, _ := qualifyTrain1(t)
			if _, err := r.assign(t.Context(), "c", expandMerge); err != nil {
				t.Fatal(err)
			}
			tc.tamper(r)
			jobs := len(r.disp.all())
			pages := r.pagesOfReason(union.ReasonAborted)
			startTrain2(r)
			wantBothPhasesAbort(r, jobs, pages)
			wantDamage(t, damageLog(r), tc.reason, tc.change)
		})
	}
}

func TestAssignContractTrain_TrainAssignmentIndexFull(t *testing.T) { // PIP-9
	t.Parallel()
	r, _ := qualifyTrain1(t)
	ctx := t.Context()
	if _, err := r.assign(ctx, "c0", expandMerge); err != nil {
		t.Fatal(err)
	}
	full := make([]any, union.MaxTrainAssignments)
	for i := range full {
		full[i] = fmt.Sprintf("f%04d", i)
	}
	r.tamper(tassignRowOf(r), func(m jsonObject) { m.set("changes", full) })
	schedBefore, _ := r.rowRaw("sched:" + repoHex(r.repo))
	audits := len(r.audits("contract-train-assigned"))
	_, err := r.assign(ctx, "new", expandMerge)
	if !errors.Is(err, union.ErrContractTrainFull) {
		t.Fatalf("err = %v, want ErrContractTrainFull", err)
	}
	if _, ok := r.rowRaw(assignRowOf(r, "new")); ok {
		t.Error("an assign row was written")
	}
	if after, _ := r.rowRaw("sched:" + repoHex(r.repo)); after.Version != schedBefore.Version {
		t.Errorf("schedule version %d, want %d", after.Version, schedBefore.Version)
	}
	if got := len(r.audits("contract-train-assigned")); got != audits {
		t.Errorf("audit records %d, want %d", got, audits)
	}
}

// damageLog returns the union_assignment_damaged log record, and fails if there is not exactly one.
func damageLog(r *rig) map[string]any {
	r.t.Helper()
	var found []map[string]any
	for _, line := range strings.Split(r.logs.String(), "\n") {
		var m map[string]any
		if line == "" || json.Unmarshal([]byte(line), &m) != nil {
			continue
		}
		if m["msg"] == "union_assignment_damaged" {
			found = append(found, m)
		}
	}
	if len(found) != 1 {
		r.t.Fatalf("%d union_assignment_damaged records, want 1", len(found))
	}
	return found[0]
}

func TestTrain_DamageAbortNamesReason(t *testing.T) { // PIP-9, SEC-11
	t.Parallel()
	other := "sha256:" + strings.Repeat("ab", 32)
	tests := map[string]struct {
		damage func(r *rig, hs *hidingStore)
		reason string
		secret string // payload text that must not reach the log
	}{
		"assign row hidden": {
			damage: func(r *rig, hs *hidingStore) { hs.hide(assignRowOf(r, "c")) },
			reason: "assign_missing",
			secret: expandMerge,
		},
		"expand manifest mismatch": {
			damage: func(r *rig, _ *hidingStore) {
				r.tamper(expandRowOf(r, expandMerge), func(m jsonObject) { m.set("manifest", other) })
			},
			reason: "expand_manifest_mismatch",
			secret: other,
		},
	}
	for name, tc := range tests {
		t.Run(name, func(t *testing.T) {
			t.Parallel()
			r, hs := qualifyTrain1Hiding(t)
			if _, err := r.assign(t.Context(), "c", expandMerge); err != nil {
				t.Fatal(err)
			}
			evictCache(r)
			tc.damage(r, hs)
			jobs := len(r.disp.all())
			pages := r.pagesOfReason(union.ReasonAborted)
			startTrain2(r)
			wantBothPhasesAbort(r, jobs, pages)
			rec := damageLog(r)
			if rec["reason"] != tc.reason || rec["change"] != "c" {
				t.Errorf("log reason %v change %v, want %s and c", rec["reason"], rec["change"], tc.reason)
			}
			line, _ := json.Marshal(rec)
			if strings.Contains(string(line), tc.secret) {
				t.Errorf("the log carries payload text: %s", line)
			}
		})
	}
}

// fenceStore runs a hook once, right after the first transaction that read the row commits.
type fenceStore struct {
	store.Store
	mu   sync.Mutex
	id   string
	hook func()
}

func (f *fenceStore) Tx(ctx context.Context, fn func(ctx context.Context, tx store.Txn) error) error {
	read := false
	err := f.Store.Tx(ctx, func(ctx context.Context, tx store.Txn) error {
		return fn(ctx, fenceTxn{Txn: tx, f: f, read: &read})
	})
	if err != nil || !read {
		return err
	}
	f.mu.Lock()
	hook := f.hook
	f.hook = nil
	f.mu.Unlock()
	if hook != nil {
		hook()
	}
	return nil
}

type fenceTxn struct {
	store.Txn
	f    *fenceStore
	read *bool
}

func (t fenceTxn) Get(ctx context.Context, kind store.Kind, id string) (store.Row, error) {
	if id == t.f.id {
		*t.read = true
	}
	return t.Txn.Get(ctx, kind, id)
}

func TestTrain_AssignmentIndexMovedAfterRecheckConflicts(t *testing.T) { // PIP-9, SEC-11
	t.Parallel()
	fs := &fenceStore{}
	r := newRigWith(t, rigOpts{store: func(t *testing.T, clock func() time.Time) store.Store {
		t.Helper()
		ms, err := memstore.New(clock)
		if err != nil {
			t.Fatal(err)
		}
		t.Cleanup(func() { _ = ms.Close() })
		fs.Store = ms
		return fs
	}})
	r.pass(r.newFeature("a", "featA"), "run-a")
	r.startTrain()
	r.ci(allSuccess)
	if v := r.finishTrain(); v.State != "qualified" {
		t.Fatalf("train 1 = %s", v.State)
	}
	if _, err := r.assign(t.Context(), "c", expandMerge); err != nil {
		t.Fatal(err)
	}
	b := r.newFeature("b", "featB")
	r.pass(b, "run-b")
	r.clock.Advance(3 * time.Hour)
	jobs := len(r.disp.all())
	pages := r.pagesOfReason(union.ReasonAborted)
	fs.mu.Lock()
	fs.id = tassignRowOf(r)
	fs.hook = func() {
		r.tamper(tassignRowOf(r), func(m jsonObject) { m.set("changes", []any{"c", "never"}) })
	}
	fs.mu.Unlock()
	if err := r.reread(); !errors.Is(err, store.ErrConflict) {
		t.Fatalf("reread = %v, want a conflict", err)
	}
	if r.hasTrain(2) {
		t.Fatal("train 2 started on a stale recheck")
	}
	r.mustReread()
	wantBothPhasesAbort(r, jobs, pages)
}

func TestTrain_LostIndexRowWithCachedAssignmentAborts(t *testing.T) { // PIP-9, SEC-11
	t.Parallel()
	r, hs := qualifyTrain1Hiding(t)
	if _, err := r.assign(t.Context(), "c", expandMerge); err != nil {
		t.Fatal(err)
	}
	hs.hide(tassignRowOf(r))
	jobs := len(r.disp.all())
	pages := r.pagesOfReason(union.ReasonAborted)
	startTrain2(r)
	wantBothPhasesAbort(r, jobs, pages)
	if rec := damageLog(r); rec["reason"] != "cache_not_indexed" || rec["change"] != "c" {
		t.Errorf("log reason %v change %v, want cache_not_indexed and c", rec["reason"], rec["change"])
	}
}

// wantDamage checks the reason code and change of a union_assignment_damaged record. An empty change means the
// record names none.
func wantDamage(t *testing.T, rec map[string]any, reason, change string) {
	t.Helper()
	if rec["reason"] != reason {
		t.Errorf("reason = %v, want %q", rec["reason"], reason)
	}
	got, has := rec["change"]
	switch {
	case change == "" && has:
		t.Errorf("change = %v, want none", got)
	case change != "" && got != change:
		t.Errorf("change = %v, want %q", got, change)
	}
}
