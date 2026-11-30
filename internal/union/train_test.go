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

	"github.com/google/go-cmp/cmp"

	"github.com/elliott-davis/lightsout/internal/acceptance"
	"github.com/elliott-davis/lightsout/internal/candidate"
	"github.com/elliott-davis/lightsout/internal/store"
	"github.com/elliott-davis/lightsout/internal/switches"
	"github.com/elliott-davis/lightsout/internal/union"
)

func TestTrain_SkippedWhenNothingNewlyAccepted(t *testing.T) { // PIP-11
	t.Parallel()
	r := newRig(t)
	r.mustReread()
	v := r.wantState(1, "skipped")
	if v.Reason != "nothing-newly-accepted" {
		t.Errorf("reason = %q", v.Reason)
	}
	s := r.sched()
	if s.Seq != 1 || s.Current != "" || s.LastRun != nil || s.LastSlotS != r.now().Format(time.RFC3339Nano) {
		t.Errorf("schedule = %+v", s)
	}
	if r.cands.calls.Load() != 0 {
		t.Error("a candidate was asked for a train that has nothing in it")
	}
	if got := r.audits("skipped"); len(got) != 1 || got[0].Subject.ID != v.ID || got[0].Actor.ID != "lightsout-union" {
		t.Errorf("audit records = %+v", got)
	}
	// Not due again until the interval passes; then another skipped row.
	r.tick()
	if r.sched().Seq != 1 {
		t.Error("a train row was written before the next slot")
	}
	r.clock.Advance(2 * time.Hour)
	r.mustReread()
	r.wantState(2, "skipped")
}

func TestTrain_CarriedFeaturesAloneDoNotStartATrain(t *testing.T) { // PIP-11
	t.Parallel()
	r := newRig(t)
	a := r.newFeature("a", "featA")
	r.pass(a, "run-a")
	r.ci(func(j union.Job) candidate.Conclusion {
		if j.Gate.CheckID == "unit" {
			return candidate.ConclusionNeutral // blocks, but is no definite failure: no recovery starts
		}
		return candidate.ConclusionSuccess
	})
	r.mustReread()
	r.finishTrain()
	r.wantState(1, "blocked")
	if p := r.sched().Pending; len(p) != 1 || p[0].Train == "" {
		t.Fatalf("pending = %+v, want the feature carried by the blocked train", p)
	}
	before := r.cands.calls.Load()
	r.clock.Advance(2 * time.Hour)
	r.mustReread() // A is still accepted with the same run: not newly accepted
	r.wantState(2, "skipped")
	if r.cands.calls.Load() != before {
		t.Error("a carried feature alone asked for a candidate")
	}
	// A new run of the same feature is newly accepted, and the carried one rides with it.
	r.pass(a, "run-a2")
	r.clock.Advance(2 * time.Hour)
	r.mustReread()
	if v := r.wantState(3, "running"); len(v.Features) != 1 {
		t.Errorf("features = %+v", v.Features)
	}
}

func TestTrain_LeavesOutRepairingAndBlockedFeatures(t *testing.T) { // PIP-3
	t.Parallel()
	for _, reason := range []string{acceptance.QualNotPassed, acceptance.QualRunNotFinal, acceptance.QualPlanChanged} {
		t.Run(reason, func(t *testing.T) {
			t.Parallel()
			r := newRig(t)
			a := r.newFeature("a", "featA")
			b := r.newFeature("b", "featB")
			c := r.newFeature("c", "prereq")
			r.pass(a, "run-a")
			r.pass(b, "run-b")
			r.pass(c, "run-c")
			r.unpass(b, reason)                         // a repair, a run still going or a replan is under way
			r.unpass(c, acceptance.QualUnverifiedMerge) // a terminal reason: gone for good
			v := r.startTrain()
			if len(v.Features) != 1 || v.Features[0].SwitchKey != "featA" {
				t.Fatalf("features = %+v, want only A", v.Features)
			}
			if len(v.LeftOut) != 1 || v.LeftOut[0].Number != b.issue.Number || v.LeftOut[0].Reason != reason {
				t.Errorf("left out = %+v, want B with %q", v.LeftOut, reason)
			}
			// B and what A's acceptance candidate must contain.
			if got := r.cands.last().Contains; !slices.Equal(got, []string{a.sha}) {
				t.Errorf("Contains = %v, want A's acceptance commit only", got)
			}
			// B stays pending (it may pass again); C is dropped.
			nodes := map[string]bool{}
			for _, p := range r.sched().Pending {
				nodes[p.Node] = true
			}
			if !nodes[a.issue.NodeID] || !nodes[b.issue.NodeID] || nodes[c.issue.NodeID] {
				t.Errorf("pending = %+v", r.sched().Pending)
			}
			r.ci(allSuccess)
			r.finishTrain()
			r.wantState(1, "qualified")
			// Qualifying removes A and leaves B waiting.
			if p := r.sched().Pending; len(p) != 1 || p[0].Node != b.issue.NodeID {
				t.Errorf("pending after the train = %+v", p)
			}
			if got := r.labels(b); len(got) != 0 {
				t.Errorf("a left-out feature has labels %v", got)
			}
		})
	}
}

func TestTrain_RunsFourLegsSharingIdenticalConfigs(t *testing.T) { // PIP-5
	t.Parallel()
	r := newRig(t)
	a := r.newFeature("a", "featA")
	b := r.newFeature("b", "featB")
	r.pass(a, "run-a")
	r.pass(b, "run-b")
	v := r.startTrain()
	if len(v.Legs) != 4 || v.Legs["exact"] != v.Legs["all-on"] || v.Legs["release-defaults"] != v.Legs["all-off"] || v.Legs["all-on"] == v.Legs["all-off"] {
		t.Fatalf("legs = %v", v.Legs)
	}
	if len(v.Manifests) != 2 {
		t.Fatalf("manifests = %d, want the two distinct configurations", len(v.Manifests))
	}
	// Two manifests times two mandatory gates; the advisory gate is not run.
	jobs := r.disp.unique()
	if len(jobs) != 4 {
		t.Fatalf("jobs = %d, want 4", len(jobs))
	}
	for _, j := range jobs {
		if j.Train != v.ID || j.Attempt != 1 || j.Source != sha(3) || j.Artifact != digest(1) || j.Gate.CheckID == "lint" || j.Configuration == "" || len(j.Flags) == 0 {
			t.Errorf("job = %+v", j)
		}
		if j.Manifest == v.Legs["all-on"] && !slices.Equal(j.Legs, []candidate.Leg{candidate.LegAllOn, candidate.LegExact}) {
			t.Errorf("legs of the shared job = %v", j.Legs)
		}
	}
	if got := r.labels(a); !slices.Equal(got, []string{"lightsout:union-running"}) {
		t.Errorf("labels = %v", got)
	}
	// Waiting changes nothing: no new jobs, no new receipts.
	r.tick()
	r.tick()
	if len(r.disp.unique()) != 4 {
		t.Error("a re-read dispatched more jobs")
	}
	if n := r.fg.comments.Load(); n != 2 {
		t.Errorf("%d receipts, want one per feature", n)
	}
	r.ci(allSuccess)
	done := r.finishTrain()
	if done.State != "qualified" {
		t.Fatalf("state = %s (%v)", done.State, done.Reasons)
	}
	s := r.sched()
	if s.LastRun == nil || s.LastRun.Train != v.ID || len(s.Pending) != 0 || len(s.Finished) != 1 || s.Finished[0].Exact != v.Legs["exact"] {
		t.Errorf("schedule = %+v", s)
	}
	if !slices.Equal(s.Finished[0].Features, sortedNodes(a, b)) {
		t.Errorf("finished features = %v", s.Finished[0].Features)
	}
	if got := r.labels(a); !slices.Equal(got, []string{"lightsout:union-qualified"}) {
		t.Errorf("labels = %v", got)
	}
	cs := r.comments(a)
	if len(cs) != 2 || !strings.HasPrefix(cs[0].Body, v.marker("running")) || !strings.HasPrefix(cs[1].Body, v.marker("qualified")) {
		t.Fatalf("receipts = %d", len(cs))
	}
	for _, want := range []string{"qualified", "proposal: factory default: accepted switches on", "release-defaults", "all-on", "exact"} {
		if !strings.Contains(cs[1].Body, want) {
			t.Errorf("receipt lacks %q:\n%s", want, cs[1].Body)
		}
	}
	// The state transition is audited, with the manifests and the results.
	rec := r.audits("qualified")
	if len(rec) != 1 {
		t.Fatalf("audit records = %d", len(rec))
	}
	at := rec[0].Attrs
	if at["from"] != "running" || at["candidate"] != sha(3) || at["manifest.0"] == "" || at["envelope_digest.0"] == "" || at["conclusion.0"] != "success" || at["gate_check.0"] == "" || at["attempt.0"] != "1" || at["policy_revision"] != sha(10) {
		t.Errorf("audit attrs = %v", at)
	}
}

func sortedNodes(fs ...*feature) []string {
	var out []string
	for _, f := range fs {
		out = append(out, f.issue.NodeID)
	}
	slices.Sort(out)
	return out
}

func TestTrain_PrerequisiteClosureAndUnsatisfiableExtreme(t *testing.T) { // PIP-5
	t.Parallel()
	r := newRig(t)
	r.flags["prereq"] = onBool // no feature owns it: only its untargeted release default may be on (PIP-5, SEC-11)
	r.trees.set(sha(3), mkTree(t, r.flags))
	a := r.newFeature("a", "featA")
	b := r.newFeature("b", "featB")
	r.pass(a, "run-a")
	r.pass(b, "run-b")
	// A needs the prerequisite on; A and B exclude each other.
	if err := r.svc.Propose(t.Context(), r.repo, union.ProposalRequest{
		Ref: "pilot", Members: []union.FeatureRef{{Node: a.issue.NodeID, Number: a.issue.Number}, {Node: b.issue.NodeID, Number: b.issue.Number}},
		Values: map[string]string{"featA": "on", "prereq": "on"},
		Dependencies: []candidate.Dependency{
			{Switch: "featA", When: "on", Requires: "prereq", Is: "on"},
			{Switch: "featA", When: "on", Requires: "featB", Is: "off"},
		},
	}); err != nil {
		t.Fatal(err)
	}
	v := r.startTrain()
	if _, ok := v.Legs["all-on"]; ok || len(v.Unsatisfiable["all-on"]) != 1 {
		t.Fatalf("legs = %v, unsatisfiable = %v: all-on should be the unsatisfiable extreme", v.Legs, v.Unsatisfiable)
	}
	if v.Legs["exact"] == "" || v.Legs["all-off"] == "" || v.Legs["release-defaults"] == "" {
		t.Fatalf("legs = %v", v.Legs)
	}
	r.ci(allSuccess)
	done := r.finishTrain()
	if done.State != "qualified" || !slices.Contains(done.Reasons, candidate.ReasonUnsatisfiableExtreme) {
		t.Fatalf("state = %s, reasons = %v: an unsatisfiable extreme does not block", done.State, done.Reasons)
	}
	body := r.comments(a)[len(r.comments(a))-1].Body
	if !strings.Contains(body, "all-on: unsatisfiable") {
		t.Errorf("the receipt does not say the extreme is unsatisfiable:\n%s", body)
	}
}

func TestTrain_MixedProposalFailingIsBlockedAndRecorded(t *testing.T) { // PIP-5
	t.Parallel()
	r := newRig(t)
	a := r.newFeature("a", "featA")
	b := r.newFeature("b", "featB")
	r.pass(a, "run-a")
	r.pass(b, "run-b")
	if err := r.svc.Propose(t.Context(), r.repo, union.ProposalRequest{
		Ref: "a-alone", Members: []union.FeatureRef{{Node: a.issue.NodeID, Number: a.issue.Number}},
		Values: map[string]string{"featA": "on"},
	}); err != nil {
		t.Fatal(err)
	}
	r.startTrain()
	// A alone breaks; A with B, and nothing, pass.
	r.ci(func(j union.Job) candidate.Conclusion {
		if flagVariant(j, "featA") == "on" && flagVariant(j, "featB") != "on" && j.Gate.CheckID == "unit" {
			return candidate.ConclusionFailure
		}
		return candidate.ConclusionSuccess
	})
	v := r.finishTrain()
	if v.State != "blocked" || v.ProposalRef != "a-alone" {
		t.Fatalf("state = %s, proposal = %q", v.State, v.ProposalRef)
	}
	for _, want := range []string{"failing-exact-configuration", "mixed-proposal-failed"} {
		if !slices.Contains(v.Reasons, want) {
			t.Errorf("reasons = %v, lack %s", v.Reasons, want)
		}
	}
	if len(v.Failing) != 1 || !slices.Equal(v.Failing[0].Legs, []string{"exact"}) || v.Failing[0].Manifest != v.Legs["exact"] {
		t.Errorf("failing = %+v", v.Failing)
	}
	s := r.sched()
	if len(s.Proposals) != 0 {
		t.Errorf("the used proposal is still queued: %+v", s.Proposals)
	}
	if s.Recovery == "" || !v.RecoveryStarted {
		t.Errorf("recovery = %q, started = %v: the exact configuration failed definitely", s.Recovery, v.RecoveryStarted)
	}
	for _, p := range s.Pending {
		if p.Train != "" || p.Finished != 0 {
			t.Errorf("pending %+v is carried before the recovery ended", p)
		}
	}
	if got := r.labels(a); !slices.Equal(got, []string{"lightsout:union-blocked"}) {
		t.Errorf("labels = %v", got)
	}
	last := r.comments(b)[len(r.comments(b))-1].Body
	if !strings.Contains(last, "Failing configurations") || !strings.Contains(last, "unit") || !strings.Contains(last, "proposal: a-alone") {
		t.Errorf("the blocked receipt:\n%s", last)
	}
	if ok, err := r.svc.Qualified(t.Context(), r.repo, v.Legs["exact"]); err != nil || ok {
		t.Errorf("Qualified(failing exact) = %v, %v", ok, err)
	}
}

func TestTrain_DisjointInteractionBlocks(t *testing.T) { // PIP-10
	t.Parallel()
	r := newRig(t)
	a := r.newFeature("a", "featA")
	b := r.newFeature("b", "featB")
	r.pass(a, "run-a")
	r.pass(b, "run-b")
	r.startTrain()
	// Each switch alone is fine; both on break the e2e gate.
	r.ci(func(j union.Job) candidate.Conclusion {
		if flagVariant(j, "featA") == "on" && flagVariant(j, "featB") == "on" && j.Gate.CheckID == "e2e" {
			return candidate.ConclusionFailure
		}
		return candidate.ConclusionSuccess
	})
	v := r.finishTrain()
	if v.State != "blocked" || !slices.Contains(v.Reasons, "failing-exact-configuration") || slices.Contains(v.Reasons, "mixed-proposal-failed") {
		t.Errorf("state = %s, reasons = %v", v.State, v.Reasons)
	}
	if len(v.Failing) != 1 || !slices.Equal(v.Failing[0].Legs, []string{"all-on", "exact"}) {
		t.Errorf("failing = %+v", v.Failing)
	}
}

func TestQualified_RefusesUntestedProposal(t *testing.T) { // PIP-5
	t.Parallel()
	r := newRig(t)
	a := r.newFeature("a", "featA")
	b := r.newFeature("b", "featB")
	r.pass(a, "run-a")
	r.pass(b, "run-b")
	r.startTrain()
	r.ci(allSuccess)
	v := r.finishTrain()
	if v.State != "qualified" {
		t.Fatalf("state = %s", v.State)
	}
	ctx := t.Context()
	exact := v.Legs["exact"]
	if ok, err := r.svc.Qualified(ctx, r.repo, exact); err != nil || !ok {
		t.Errorf("Qualified(exact) = %v, %v", ok, err)
	}
	// A alone, and the release defaults, were never the exact configuration of a qualified train.
	for name, values := range map[string]map[string]string{"A alone": {"featA": "on"}, "B alone": {"featB": "on"}, "defaults": {}} {
		m := r.manifestOf(sha(3), digest(1), values)
		if ok, err := r.svc.Qualified(ctx, r.repo, m.ID()); err != nil || ok {
			t.Errorf("Qualified(%s) = %v, %v, want false", name, ok, err)
		}
	}
	if ok, _ := r.svc.Qualified(ctx, r.repo, "sha256:"+strings.Repeat("0", 64)); ok {
		t.Error("Qualified(unknown) = true")
	}
	// Same values at another commit are another manifest: not qualified either.
	r.trees.set(sha(4), mkTree(t, r.flags))
	if ok, _ := r.svc.Qualified(ctx, r.repo, r.manifestOf(sha(4), digest(1), map[string]string{"featA": "on", "featB": "on"}).ID()); ok {
		t.Error("Qualified(other source) = true")
	}
}

func TestSwitchQualification_ManifestID(t *testing.T) { // FLG-3
	t.Parallel()
	r := newRig(t)
	a := r.newFeature("a", "featA")
	b := r.newFeature("b", "featB")
	c := r.newFeature("c", "prereq")
	ctx := t.Context()
	r.pass(a, "run-a")
	r.pass(b, "run-b")
	if q, err := r.svc.SwitchQualification(ctx, r.repo, c.issue.NodeID); err != nil || q.Status != "" && q.Status != "none" {
		t.Errorf("a feature no train carried: %+v, %v", q, err)
	}
	r.startTrain()
	r.ci(allSuccess)
	v := r.finishTrain()
	q, err := r.svc.SwitchQualification(ctx, r.repo, a.issue.NodeID)
	if err != nil || q.Status != "union-qualified" || q.ManifestID != v.Legs["exact"] || q.AcceptanceRun != "run-a" {
		t.Fatalf("qualification = %+v, %v", q, err)
	}
	if err = q.Validate(); err != nil {
		t.Errorf("Validate: %v", err)
	}
	// The next train blocks B's new run: the latest finished train decides.
	r.pass(b, "run-b2")
	r.clock.Advance(2 * time.Hour)
	r.ci(func(union.Job) candidate.Conclusion { return candidate.ConclusionFailure })
	r.mustReread()
	blocked := r.finishTrain()
	qb, err := r.svc.SwitchQualification(ctx, r.repo, b.issue.NodeID)
	if err != nil || qb.Status != "union-blocked" || qb.ManifestID != blocked.Legs["exact"] || qb.AcceptanceRun != "run-b2" {
		t.Fatalf("blocked qualification = %+v, %v", qb, err)
	}
	if qa, _ := r.svc.SwitchQualification(ctx, r.repo, a.issue.NodeID); qa.Status != "union-qualified" {
		t.Errorf("A, not in the later train, = %+v", qa)
	}
}

func TestTrainFeatures(t *testing.T) {
	t.Parallel()
	r := newRig(t)
	ctx := t.Context()
	r.mustReread() // skipped
	skipped, err := r.svc.TrainFeatures(ctx, r.repo, r.train(1).ID)
	if err != nil || skipped == nil || len(skipped) != 0 {
		t.Errorf("a skipped train: %v, %v, want empty and non-nil", skipped, err)
	}
	a := r.newFeature("a", "featA")
	b := r.newFeature("b", "featB")
	r.pass(b, "run-b")
	r.pass(a, "run-a")
	r.clock.Advance(2 * time.Hour)
	r.mustReread()
	got, err := r.svc.TrainFeatures(ctx, r.repo, r.train(2).ID)
	if err != nil || !cmp.Equal(got, sortedNodes(a, b)) {
		t.Errorf("TrainFeatures = %v, %v", got, err)
	}
	for _, id := range []string{"", "t:abc:1", "t:" + repoHex("other") + ":1", r.train(2).ID + "0", "t:" + repoHex(r.repo) + ":99"} {
		if _, err := r.svc.TrainFeatures(ctx, r.repo, id); err == nil {
			t.Errorf("TrainFeatures(%q) succeeded", id)
		}
	}
}

func TestTrain_UnknownKeyFeatureLeftOutOthersRun(t *testing.T) { // PIP-3, PIP-5
	t.Parallel()
	// First: the bad feature passes alone and aborts train 1; a later feature must not be wedged by it or by LastAbort.
	r := newRig(t)
	ctx := t.Context()
	bad := r.newFeature("bad", "notInTree")
	r.pass(bad, "run-bad")
	r.ci(allSuccess)
	r.mustReread()
	if v1 := r.wantState(1, "aborted"); v1.Reason != "rejected" {
		t.Fatalf("train 1 = %s %q, want aborted/rejected", v1.State, v1.Reason)
	}
	b := r.newFeature("b", "featB")
	r.pass(b, "run-b")
	r.clock.Advance(2 * time.Hour) // past the backoff that follows an abort
	v := r.startTrain()
	if len(v.Features) != 1 || v.Features[0].SwitchKey != "featB" {
		t.Fatalf("features = %+v, want only B", v.Features)
	}
	if len(v.LeftOut) != 1 || v.LeftOut[0].Number != bad.issue.Number || v.LeftOut[0].Reason != "switch-not-in-candidate" {
		t.Errorf("left out = %+v, want the feature with the unknown key", v.LeftOut)
	}
	done := r.finishTrain()
	if done.State != "qualified" {
		t.Fatalf("train = %s (%v)", done.State, done.Reasons)
	}
	if q, err := r.svc.SwitchQualification(ctx, r.repo, b.issue.NodeID); err != nil || q.Status != "union-qualified" {
		t.Errorf("B = %+v, %v", q, err)
	}
	if q, err := r.svc.SwitchQualification(ctx, r.repo, bad.issue.NodeID); err != nil || q != (switches.Qualification{}) {
		t.Errorf("the feature with no switch in the candidate = %+v, %v", q, err)
	}
	// Bad stays accepted, and once it is alone again its fingerprint matches LastAbort so no further aborts happen.
	if p := r.sched().Pending; len(p) != 1 || p[0].Node != bad.issue.NodeID {
		t.Errorf("pending = %+v", p)
	}
	for range 4 {
		r.clock.Advance(3 * time.Hour)
		r.tick()
	}
	if n := r.sched().Seq; n != 2 {
		t.Errorf("%d trains: an unusable feature alone must not livelock after its abort", n)
	}
	// A non-switchable (non-boolean) flag is left out with switch-not-switchable while other features run.
	r2 := newRig(t)
	r2.flags["rate"] = `{"state":"ENABLED","variants":{"slow":1,"fast":2},"defaultVariant":"slow"}`
	r2.trees.set(sha(3), mkTree(t, r2.flags))
	ns := r2.newFeature("ns", "rate")
	ok := r2.newFeature("ok", "featB")
	r2.pass(ns, "run-ns")
	r2.pass(ok, "run-ok")
	r2.ci(allSuccess)
	v2 := r2.startTrain()
	if len(v2.Features) != 1 || v2.Features[0].SwitchKey != "featB" {
		t.Fatalf("features = %+v, want only ok", v2.Features)
	}
	if len(v2.LeftOut) != 1 || v2.LeftOut[0].Number != ns.issue.Number || v2.LeftOut[0].Reason != "switch-not-switchable" {
		t.Errorf("left out = %+v, want switch-not-switchable", v2.LeftOut)
	}
	if done2 := r2.finishTrain(); done2.State != "qualified" {
		t.Fatalf("train = %s (%v)", done2.State, done2.Reasons)
	}
}

func TestTrain_RejectedProposalConsumedLaterFeaturesRun(t *testing.T) { // PIP-5
	t.Parallel()
	r, a := oneFeatureTrain(t)
	ctx := t.Context()
	if err := r.svc.Propose(ctx, r.repo, r.aloneRequest("p", a, map[string]string{"nope": "on"})); err != nil {
		t.Fatal(err)
	}
	r.ci(allSuccess)
	// The bad proposal is consumed on train 1 so A runs without it; then a later feature B runs cleanly on train 2.
	v := r.startTrain()
	if v.ProposalRef != "" || len(v.Rejections) == 0 || v.Rejections[0].Code != "unknown-flag" || !slices.Contains(v.Reasons, "proposal-rejected") {
		t.Fatalf("train = proposal %q, rejections %+v, reasons %v", v.ProposalRef, v.Rejections, v.Reasons)
	}
	if len(r.sched().Proposals) != 0 {
		t.Errorf("the rejected proposal is still queued: %+v", r.sched().Proposals)
	}
	if got := r.audits("proposal-rejected"); len(got) != 1 {
		t.Errorf("audit records = %d", len(got))
	}
	done := r.finishTrain()
	if done.State != "qualified" || !slices.Contains(done.Reasons, "proposal-rejected") || len(done.Features) != 1 {
		t.Fatalf("train 1 = %s %v with %d features", done.State, done.Reasons, len(done.Features))
	}
	b := r.newFeature("b", "featB")
	r.pass(b, "run-b")
	r.clock.Advance(3 * time.Hour)
	r.startTrain()
	if done2 := r.finishTrain(); done2.State != "qualified" || len(done2.Features) != 1 || done2.Features[0].SwitchKey != "featB" {
		t.Fatalf("train 2 = %s with features %+v", done2.State, done2.Features)
	}
	if q, err := r.svc.SwitchQualification(ctx, r.repo, b.issue.NodeID); err != nil || q.Status != "union-qualified" {
		t.Errorf("B = %+v, %v", q, err)
	}
	for range 3 {
		r.clock.Advance(3 * time.Hour)
		r.tick()
	}
	var pages []string
	for _, k := range r.pager.keys() {
		if strings.Contains(k, "proposal-rejected") {
			pages = append(pages, k)
		}
	}
	if len(pages) != 1 || !strings.HasSuffix(pages[0], ":p") {
		t.Errorf("proposal pages = %v, want exactly one, with the proposal's ref in its key", pages)
	}
}

func TestTrain_UnsatisfiableExtremesDoNotQualifyFeature(t *testing.T) { // PIP-5
	t.Parallel()
	r := newRig(t)
	ctx := t.Context()
	r.trees.set(sha(3), mkTree(t, map[string]string{"featA": offBool, "featB": onBool, "prereq": offBool}))
	a := r.newFeature("a", "featA")
	b := r.newFeature("b", "featB")
	r.pass(a, "run-a")
	r.pass(b, "run-b")
	if err := r.svc.Propose(ctx, r.repo, union.ProposalRequest{
		Ref: "p", Members: []union.FeatureRef{{Node: a.issue.NodeID, Number: a.issue.Number}}, Values: map[string]string{},
		Dependencies: []candidate.Dependency{
			{Switch: "featA", When: "on", Requires: "featB", Is: "off"},
			{Switch: "featB", When: "off", Requires: "featA", Is: "on"},
		},
	}); err != nil {
		t.Fatal(err)
	}
	v := r.startTrain()
	if len(v.Unsatisfiable) != 2 {
		t.Fatalf("legs = %v, unsatisfiable = %v: both extremes should be unsatisfiable", v.Legs, v.Unsatisfiable)
	}
	r.ci(allSuccess)
	done := r.finishTrain()
	if done.State != "qualified" {
		t.Fatalf("train = %s", done.State)
	}
	for _, j := range r.disp.unique() {
		if flagVariant(j, "featA") == "on" {
			t.Fatalf("a gate ran with featA on: the proposal sets it off")
		}
	}
	if q, err := r.svc.SwitchQualification(ctx, r.repo, a.issue.NodeID); err != nil || q != (switches.Qualification{}) {
		t.Errorf("A = %+v, %v: no qualified leg ran its switch on", q, err)
	}
	if q, err := r.svc.SwitchQualification(ctx, r.repo, b.issue.NodeID); err != nil || q != (switches.Qualification{}) {
		t.Errorf("B = %+v, %v: no qualified leg set its switch", q, err)
	}
	if got := r.labels(a); len(got) != 0 {
		t.Errorf("labels = %v, want none: A was not qualified", got)
	}
	body := r.comments(a)[len(r.comments(a))-1].Body
	if !strings.Contains(body, "not qualified by this train") {
		t.Errorf("the receipt does not say A was not qualified:\n%s", body)
	}
	// A proposal train counts no feature it did not turn on in a leg that failed: both stay newly accepted, so a default
	// train of their own still qualifies them (P6, PIP-5).
	for _, p := range r.sched().Pending {
		if p.Train != "" || p.Finished != 0 {
			t.Errorf("pending %+v was carried by a proposal that did not turn it on", p)
		}
	}
}

func TestTrain_FeatureLosingAcceptanceMidTrainNotQualified(t *testing.T) { // PIP-14
	t.Parallel()
	r, a := oneFeatureTrain(t)
	ctx := t.Context()
	r.startTrain()
	r.unpass(a, acceptance.QualUnverifiedMerge)
	r.ci(allSuccess)
	done := r.finishTrain()
	if done.State != "qualified" {
		t.Fatalf("train = %s", done.State)
	}
	if q, err := r.svc.SwitchQualification(ctx, r.repo, a.issue.NodeID); err != nil || q.Status == "union-qualified" {
		t.Errorf("A = %+v, %v: its Acceptance was lost before the train finished", q, err)
	}
	// It is still pending, or dropped as terminal at the next look.
	r.clock.Advance(3 * time.Hour)
	r.tick()
	if p := r.sched().Pending; len(p) != 0 {
		t.Errorf("pending = %+v, want the feature dropped as terminal", p)
	}
	// A run that changed is no different.
	r2, a2 := oneFeatureTrain(t)
	r2.startTrain()
	r2.pass(a2, "run-a-new")
	r2.ci(allSuccess)
	r2.finishTrain()
	if q, _ := r2.svc.SwitchQualification(ctx, r2.repo, a2.issue.NodeID); q.Status == "union-qualified" {
		t.Errorf("A = %+v: the run it joined with is not the run that stands", q)
	}
}

func TestTrain_BeginConflictDispatchesNothing(t *testing.T) { // COST-5, NFR-5
	t.Parallel()
	r, a := oneFeatureTrain(t)
	fn, err := r.fn()
	if err != nil {
		t.Fatal(err)
	}
	b := r.newFeature("b", "featB")
	r.pass(b, "run-b") // the observer writes the schedule row meanwhile
	if err = r.st.Tx(t.Context(), fn); !errors.Is(err, store.ErrConflict) {
		t.Fatalf("err = %v, want ErrConflict", err)
	}
	if n := len(r.disp.all()); n != 0 {
		t.Errorf("%d jobs were dispatched by a transaction that did not commit", n)
	}
	if n := len(r.comments(a)); n != 0 || len(r.labels(a)) != 0 {
		t.Errorf("%d receipts before the train row committed", n)
	}
	r.ci(allSuccess)
	for range 3 {
		r.mustReread()
	}
	v := r.train(1)
	if v.State != "running" && v.State != "qualified" {
		t.Fatalf("train 1 = %s", v.State)
	}
	listed := map[string]bool{}
	for _, m := range v.Manifests {
		listed[m.ID] = true
	}
	if len(r.disp.unique()) == 0 {
		t.Fatal("no job was dispatched after the train row committed")
	}
	for _, j := range r.disp.unique() {
		if !listed[j.Manifest] {
			t.Errorf("job %s is for manifest %s, which the train does not list", j.Key, j.Manifest)
		}
	}
	running := 0
	for _, c := range r.comments(a) {
		if strings.HasSuffix(strings.SplitN(c.Body, "\n", 2)[0], ":running -->") {
			running++
		}
	}
	if running != 1 {
		t.Errorf("%d running receipts, want exactly one", running)
	}
}

func TestTrainFeatures_AbortedTrainListsCarriedFeatures(t *testing.T) { // PIP-11
	t.Parallel()
	r, a := oneFeatureTrain(t)
	r.anc.denyPair(a.sha, sha(3))
	r.mustReread()
	v := r.wantState(1, "aborted")
	got, err := r.svc.TrainFeatures(t.Context(), r.repo, v.ID)
	if err != nil || !cmp.Equal(got, sortedNodes(a)) {
		t.Errorf("TrainFeatures(aborted) = %v, %v; want the feature it carried", got, err)
	}
}

func TestTrain_ReceiptNamesDefaultVariantAndAcceptanceRun(t *testing.T) { // FLG-3
	t.Parallel()
	r := newRig(t)
	a := r.newFeature("a", "featA")
	b := r.newFeature("b", "featB")
	r.pass(a, "run-a-123")
	r.pass(b, "run-b-456")
	r.startTrain()
	r.ci(allSuccess)
	r.finishTrain()
	for f, run := range map[*feature]string{a: "run-a-123", b: "run-b-456"} {
		cs := r.comments(f)
		for _, c := range cs {
			for _, want := range []string{"default off", "Acceptance run `" + run + "`"} {
				if !strings.Contains(c.Body, want) {
					t.Errorf("a receipt of #%d lacks %q:\n%s", f.issue.Number, want, c.Body)
				}
			}
		}
		if len(cs) != 2 {
			t.Errorf("%d receipts", len(cs))
		}
	}
}

func TestQuery_QualificationSurvives64Trains(t *testing.T) { // FLG-3, PIP-5
	t.Parallel()
	r := newRig(t)
	ctx := t.Context()
	a := r.newFeature("a", "featA")
	b := r.newFeature("b", "featB")
	r.pass(a, "run-a")
	r.ci(allSuccess)
	r.startTrain()
	v1 := r.finishTrain()
	if v1.State != "qualified" {
		t.Fatalf("train 1 = %s", v1.State)
	}
	exact1 := v1.Legs["exact"]
	for i := range union.MaxFinished {
		r.pass(b, fmt.Sprintf("run-b-%d", i))
		r.clock.Advance(3 * time.Hour)
		r.startTrain()
		if v := r.finishTrain(); v.State != "qualified" {
			t.Fatalf("train %d = %s", v.Seq, v.State)
		}
	}
	if fin := r.sched().Finished; len(fin) != union.MaxFinished || fin[0].ID == v1.ID {
		t.Fatalf("the index holds %d trains, first %q: train 1 should be evicted", len(fin), fin[0].ID)
	}
	if ok, err := r.svc.Qualified(ctx, r.repo, exact1); err != nil || !ok {
		t.Errorf("Qualified(exact of train 1) = %v, %v after the index dropped it", ok, err)
	}
	q, err := r.svc.SwitchQualification(ctx, r.repo, a.issue.NodeID)
	if err != nil || q.Status != "union-qualified" || q.ManifestID != exact1 || q.AcceptanceRun != "run-a" {
		t.Errorf("SwitchQualification(A) = %+v, %v; want train 1's qualification", q, err)
	}
}

func TestTrain_AbortBacksOff(t *testing.T) { // P6, PIP-11
	t.Parallel()
	t.Run("a stream of commits", func(t *testing.T) {
		t.Parallel()
		r, a := oneFeatureTrain(t)
		r.cad.d = 24 * time.Hour
		r.clock.Advance(48 * time.Hour) // the clock starts on a Saturday: a daily train is due on the Monday
		r.anc.denyPair(a.sha, sha(3))
		r.mustReread()
		r.wantState(1, "aborted")
		// Three new default-branch commits within the hour, none of which the feature is in: one aborted row, one page,
		// one receipt set, not one each.
		for i := 4; i <= 6; i++ {
			r.cands.set(union.Candidate{SHA: sha(i), ArtifactDigest: digest(i)}, nil)
			r.trees.set(sha(i), mkTree(t, r.flags))
			r.anc.denyPair(a.sha, sha(i))
			r.clock.Advance(10 * time.Minute)
			r.mustReread()
		}
		if n := r.trainRows(); n != 1 {
			t.Fatalf("%d train rows within the backoff, want the one aborted row", n)
		}
		if got := r.pager.keys(); len(got) != 1 {
			t.Errorf("pages = %v, want one", got)
		}
		if n := r.fg.comments.Load(); n != 1 {
			t.Errorf("%d receipts, want one", n)
		}
		// Past the backoff a changed commit is tried, once.
		r.clock.Advance(time.Hour)
		r.cands.set(union.Candidate{SHA: sha(7), ArtifactDigest: digest(7)}, nil)
		r.trees.set(sha(7), mkTree(t, r.flags))
		r.anc.denyPair(a.sha, sha(7))
		r.mustReread()
		if n := r.trainRows(); n != 2 {
			t.Fatalf("%d train rows after the backoff, want a second aborted row", n)
		}
		r.wantState(2, "aborted")
	})
	t.Run("a fix on a Friday evening", func(t *testing.T) {
		t.Parallel()
		r, a := oneFeatureTrain(t)
		r.cad.d = 24 * time.Hour
		r.clock.Advance(149 * time.Hour) // the clock starts on a Saturday at 12:00 UTC: this is Friday at 17:00
		if now := r.now(); now.Weekday() != time.Friday || now.Hour() != 17 {
			t.Fatalf("now = %s", now)
		}
		r.anc.denyPair(a.sha, sha(3))
		r.mustReread()
		r.wantState(1, "aborted")
		// The fix at 17:05 waits for 18:00 on the same day: no roll to Monday.
		r.cands.set(union.Candidate{SHA: sha(4), ArtifactDigest: digest(2)}, nil)
		r.trees.set(sha(4), mkTree(t, r.flags))
		r.clock.Advance(5 * time.Minute)
		r.mustReread()
		if r.sched().Current != "" || r.trainRows() != 1 {
			t.Fatalf("a train started inside the backoff: %+v", r.sched())
		}
		r.clock.Advance(55 * time.Minute)
		r.mustReread()
		if now := r.now(); now.Weekday() != time.Friday || now.Hour() != 18 {
			t.Fatalf("now = %s", now)
		}
		if v := r.train(r.sched().Seq); v.Seq != 2 || v.State != "running" {
			t.Fatalf("train = %+v, want train 2 running at 18:00 on the Friday", v)
		}
	})
}

func TestTrain_AbortBackoffClampsFutureAt(t *testing.T) { // P6, PIP-11
	t.Parallel()
	r, a := oneFeatureTrain(t)
	r.cad.d = 24 * time.Hour
	r.clock.Advance(48 * time.Hour)
	r.anc.denyPair(a.sha, sha(3))
	r.mustReread()
	r.wantState(1, "aborted")
	// A stored abort time 30 days ahead (a clock that stepped back, or a bad row) must not hold the line for 30 days.
	future := r.now().Add(30 * 24 * time.Hour).Format(time.RFC3339Nano)
	r.tamper("sched:"+repoHex(r.repo), func(m jsonObject) {
		la, ok := m.m["last_abort"].(map[string]any)
		if !ok {
			t.Fatal("no last_abort in the schedule")
		}
		la["at"] = future
	})
	r.clock.Advance(2 * time.Hour)
	r.cands.set(union.Candidate{SHA: sha(4), ArtifactDigest: digest(4)}, nil)
	r.trees.set(sha(4), mkTree(t, r.flags))
	r.anc.denyPair(a.sha, sha(4))
	r.mustReread() // sees the skew, clamps it, and waits one backoff from now
	if n := r.trainRows(); n != 1 {
		t.Fatalf("%d train rows right after the skew, want the clamp to wait one backoff", n)
	}
	r.clock.Advance(time.Hour + time.Minute)
	r.mustReread()
	if n := r.trainRows(); n != 2 {
		t.Fatalf("%d train rows one backoff after the clamp, want a second attempt: not held until the stored time", n)
	}
}

func TestNew_RejectsNegativeAbortBackoff(t *testing.T) { // P6
	t.Parallel()
	r := newRig(t)
	cfg := r.cfg
	cfg.AbortBackoff = -time.Second
	if _, err := union.New(r.deps(), cfg); err == nil {
		t.Error("a negative abort backoff was accepted")
	}
	cfg.AbortBackoff = 0
	if _, err := union.New(r.deps(), cfg); err != nil {
		t.Errorf("the default abort backoff was refused: %v", err)
	}
}
