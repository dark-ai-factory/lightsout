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
	"github.com/elliott-davis/lightsout/internal/union"
)

func (r *rig) aloneRequest(ref string, f *feature, values map[string]string) union.ProposalRequest {
	return union.ProposalRequest{Ref: ref, Members: []union.FeatureRef{{Node: f.issue.NodeID, Number: f.issue.Number}}, Values: values}
}

func TestPropose_UntestedProposalTriggersTrainAndIsRecorded(t *testing.T) { // PIP-5
	t.Parallel()
	r := newRig(t)
	ctx := t.Context()
	a := r.newFeature("a", "featA")
	b := r.newFeature("b", "featB")
	// 1. A and B pass, and train 1 qualifies all-on.
	r.pass(a, "run-a")
	r.pass(b, "run-b")
	r.startTrain()
	r.ci(allSuccess)
	v1 := r.finishTrain()
	if v1.State != "qualified" {
		t.Fatalf("train 1 = %s", v1.State)
	}
	// 2. A alone was never tested.
	aAlone := r.manifestOf(sha(3), digest(1), map[string]string{"featA": "on"})
	if ok, err := r.svc.Qualified(ctx, r.repo, aAlone.ID()); err != nil || ok {
		t.Fatalf("Qualified(A alone) = %v, %v", ok, err)
	}
	// 3. Proposing it. Queueing does no external I/O.
	comments, adds := r.fg.comments.Load(), r.fg.adds.Load()
	if err := r.svc.Propose(ctx, r.repo, r.aloneRequest("a-alone", a, map[string]string{"featA": "on"})); err != nil {
		t.Fatal(err)
	}
	if r.fg.comments.Load() != comments || r.fg.adds.Load() != adds || len(r.disp.all()) != 4 {
		t.Error("Propose did external I/O")
	}
	if got := r.audits("proposal-queued"); len(got) != 1 || got[0].Attrs["proposal"] != "a-alone" {
		t.Errorf("proposal audit = %+v", got)
	}
	// 4. The next train has no newly accepted feature, and runs for the proposal alone; it blocks on the failing check.
	r.clock.Advance(2 * time.Hour)
	r.ci(func(j union.Job) candidate.Conclusion {
		if j.Gate.CheckID == "unit" && flagVariant(j, "featA") == "on" {
			return candidate.ConclusionNeutral // blocks, but is no definite failure: no recovery starts
		}
		return candidate.ConclusionSuccess
	})
	r.mustReread()
	v2 := r.wantState(2, "running")
	if v2.ProposalRef != "a-alone" || len(v2.Features) != 1 || v2.Features[0].SwitchKey != "featA" {
		t.Fatalf("train 2 = %+v", v2)
	}
	if v2.Legs["exact"] != aAlone.ID() {
		t.Errorf("exact = %s, want the manifest of A alone %s", v2.Legs["exact"], aAlone.ID())
	}
	v2 = r.finishTrain()
	if v2.State != "blocked" || len(v2.Failing) == 0 {
		t.Fatalf("train 2 = %s %+v", v2.State, v2.Failing)
	}
	if ok, _ := r.svc.Qualified(ctx, r.repo, aAlone.ID()); ok {
		t.Error("a blocked configuration is qualified")
	}
	// 5. After a corrected candidate, the same values are a new manifest, and it qualifies.
	r.cands.set(union.Candidate{SHA: sha(4), ArtifactDigest: digest(2)}, nil)
	r.trees.set(sha(4), mkTree(t, r.flags))
	r.ci(allSuccess)
	if err := r.svc.Propose(ctx, r.repo, r.aloneRequest("a-alone-2", a, map[string]string{"featA": "on"})); err != nil {
		t.Fatal(err)
	}
	r.clock.Advance(4 * time.Hour)
	r.mustReread()
	v3 := r.wantState(3, "running")
	fixed := r.manifestOf(sha(4), digest(2), map[string]string{"featA": "on"})
	if v3.Legs["exact"] != fixed.ID() || fixed.ID() == aAlone.ID() {
		t.Fatalf("exact = %s, want the new manifest %s", v3.Legs["exact"], fixed.ID())
	}
	if v3 = r.finishTrain(); v3.State != "qualified" {
		t.Fatalf("train 3 = %s", v3.State)
	}
	if ok, err := r.svc.Qualified(ctx, r.repo, fixed.ID()); err != nil || !ok {
		t.Errorf("Qualified(A alone, corrected) = %v, %v", ok, err)
	}
	if ok, _ := r.svc.Qualified(ctx, r.repo, aAlone.ID()); ok {
		t.Error("the old failing manifest is qualified")
	}
}

func TestPropose_EmptyValuesIsReleaseDefaults(t *testing.T) {
	t.Parallel()
	r := newRig(t)
	a := r.newFeature("a", "featA")
	r.pass(a, "run-a")
	if err := r.svc.Propose(t.Context(), r.repo, r.aloneRequest("none", a, map[string]string{})); err != nil {
		t.Fatal(err)
	}
	v := r.startTrain()
	if v.Legs["exact"] != v.Legs["release-defaults"] || v.Legs["exact"] == v.Legs["all-on"] {
		t.Errorf("legs = %v: an empty proposal is release defaults, not all-on", v.Legs)
	}
}

func TestPropose_Validation(t *testing.T) {
	t.Parallel()
	r := newRigWith(t, rigOpts{cfg: func(c *union.Config) { c.MaxProposals = 2 }})
	a := r.newFeature("a", "featA")
	ctx := t.Context()
	good := r.aloneRequest("ok", a, map[string]string{"featA": "on"})
	mut := map[string]func(*union.ProposalRequest){
		"nil values":      func(p *union.ProposalRequest) { p.Values = nil },
		"bad ref":         func(p *union.ProposalRequest) { p.Ref = "has space" },
		"empty ref":       func(p *union.ProposalRequest) { p.Ref = "" },
		"no members":      func(p *union.ProposalRequest) { p.Members = nil },
		"duplicate":       func(p *union.ProposalRequest) { p.Members = append(p.Members, p.Members[0]) },
		"zero number":     func(p *union.ProposalRequest) { p.Members[0].Number = 0 },
		"too many":        func(p *union.ProposalRequest) { p.Members = make([]union.FeatureRef, 17) },
		"long key":        func(p *union.ProposalRequest) { p.Values = map[string]string{strings.Repeat("k", 97): "on"} },
		"empty variant":   func(p *union.ProposalRequest) { p.Values = map[string]string{"featA": ""} },
		"too many values": func(p *union.ProposalRequest) { p.Values = manyValues(49) },
		"empty dep":       func(p *union.ProposalRequest) { p.Dependencies = []candidate.Dependency{{Switch: "x"}} },
		"too many deps":   func(p *union.ProposalRequest) { p.Dependencies = make([]candidate.Dependency, 17) },
	}
	for name, fn := range mut {
		req := good
		req.Members = slices.Clone(good.Members)
		fn(&req)
		if err := r.svc.Propose(ctx, r.repo, req); !errors.Is(err, union.ErrInvalidProposal) {
			t.Errorf("%s: err = %v, want ErrInvalidProposal", name, err)
		}
	}
	if err := r.svc.Propose(ctx, "", good); !errors.Is(err, union.ErrInvalidProposal) {
		t.Errorf("no repo: %v", err)
	}
	if got := len(r.sched().Proposals); got != 0 {
		t.Fatalf("%d proposals queued by invalid requests", got)
	}
	// Idempotent by ref.
	for range 3 {
		if err := r.svc.Propose(ctx, r.repo, good); err != nil {
			t.Fatal(err)
		}
	}
	if got := len(r.sched().Proposals); got != 1 {
		t.Errorf("%d proposals after three identical requests", got)
	}
	other := good
	other.Values = map[string]string{"featA": "off"}
	if err := r.svc.Propose(ctx, r.repo, other); !errors.Is(err, union.ErrProposalConflict) {
		t.Errorf("same ref, other content: %v", err)
	}
	if err := r.svc.Propose(ctx, r.repo, r.aloneRequest("two", a, map[string]string{})); err != nil {
		t.Fatal(err)
	}
	if err := r.svc.Propose(ctx, r.repo, r.aloneRequest("three", a, map[string]string{})); !errors.Is(err, union.ErrProposalsFull) {
		t.Errorf("a third proposal: %v, want ErrProposalsFull", err)
	}
	if n := len(r.audits("proposal-queued")); n != 2 {
		t.Errorf("%d queueing records, want 2", n)
	}
}

func manyValues(n int) map[string]string {
	m := map[string]string{}
	for i := range n {
		m[fmt.Sprintf("k%d", i)] = "on"
	}
	return m
}

func TestPropose_QueueIsFIFO(t *testing.T) {
	t.Parallel()
	r := newRig(t)
	a := r.newFeature("a", "featA")
	r.pass(a, "run-a")
	ctx := t.Context()
	for _, ref := range []string{"first", "second"} {
		if err := r.svc.Propose(ctx, r.repo, r.aloneRequest(ref, a, map[string]string{"featA": "on"})); err != nil {
			t.Fatal(err)
		}
	}
	v := r.startTrain()
	if v.ProposalRef != "first" {
		t.Errorf("proposal = %q, want the head of the queue", v.ProposalRef)
	}
	r.ci(allSuccess)
	r.finishTrain()
	if p := r.sched().Proposals; len(p) != 1 || p[0].Ref != "second" {
		t.Errorf("proposals = %+v", p)
	}
}

func TestPropose_MemberThatIsNotPassedWaitsAndGoneMemberDrops(t *testing.T) {
	t.Parallel()
	r := newRig(t)
	a := r.newFeature("a", "featA")
	b := r.newFeature("b", "featB")
	r.pass(a, "run-a")
	ctx := t.Context()
	// B has not passed: the proposal waits, and the train has nothing to carry besides A.
	if err := r.svc.Propose(ctx, r.repo, union.ProposalRequest{
		Ref: "ab", Members: []union.FeatureRef{{Node: a.issue.NodeID, Number: a.issue.Number}, {Node: b.issue.NodeID, Number: b.issue.Number}},
		Values: map[string]string{"featA": "on", "featB": "on"},
	}); err != nil {
		t.Fatal(err)
	}
	v := r.startTrain()
	if v.ProposalRef != "" || len(v.LeftOut) != 1 || v.LeftOut[0].Number != b.issue.Number {
		t.Fatalf("train = %+v", v)
	}
	if len(r.sched().Proposals) != 1 {
		t.Error("the waiting proposal was consumed")
	}
	r.ci(allSuccess)
	r.finishTrain()
	if len(r.sched().Proposals) != 1 {
		t.Error("a train that did not use the proposal consumed it")
	}
	// B's issue closes: the proposal can never be tested, and is dropped.
	r.unpass(b, "issue-closed")
	r.clock.Advance(2 * time.Hour)
	r.mustReread()
	if len(r.sched().Proposals) != 0 {
		t.Error("a proposal with a gone member stayed queued")
	}
}
