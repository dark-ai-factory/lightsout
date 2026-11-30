// Copyright 2026 The Lightsout Authors
// SPDX-License-Identifier: Apache-2.0

package union_test

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/elliott-davis/lightsout/internal/acceptance"
	"github.com/elliott-davis/lightsout/internal/candidate"
	"github.com/elliott-davis/lightsout/internal/forge"
	"github.com/elliott-davis/lightsout/internal/store"
	"github.com/elliott-davis/lightsout/internal/union"
)

// twoProposalsForA is a rig with features A and B passed and two proposals, each for A alone.
func twoProposalsForA(t *testing.T) (*rig, *feature, *feature) {
	t.Helper()
	r := newRig(t)
	a := r.newFeature("a", "featA")
	b := r.newFeature("b", "featB")
	r.pass(a, "run-a")
	r.pass(b, "run-b")
	for _, ref := range []string{"p1", "p2"} {
		if err := r.svc.Propose(t.Context(), r.repo, r.aloneRequest(ref, a, map[string]string{"featA": "on"})); err != nil {
			t.Fatal(err)
		}
	}
	return r, a, b
}

// nextTrain advances the clock to the next slot and finishes the train it starts.
func (r *rig) nextTrain() trainView {
	r.t.Helper()
	r.clock.Advance(2 * time.Hour)
	r.mustReread()
	return r.finishTrain()
}

// wantNotParked asserts the feature was never parked: no audit, no page.
func (r *rig) wantNotParked(f *feature) {
	r.t.Helper()
	parked := r.audits("feature-parked")
	for i := range parked {
		if parked[i].Attrs["node"] == f.issue.NodeID {
			r.t.Errorf("%s was parked: %v", f.key, parked[i].Attrs)
		}
	}
}

// exactOnlyFails fails the unit gate, definitely, on the exact configuration of a proposal for A alone: A on, B at its
// default.
func exactOnlyFails(j union.Job) candidate.Conclusion {
	if j.Gate.CheckID == "unit" && flagVariant(j, "featA") == "on" && flagVariant(j, "featB") != "on" {
		return candidate.ConclusionFailure
	}
	return candidate.ConclusionSuccess
}

func TestSettle_GreenBystanderOfProposalsNotParked(t *testing.T) { // PIP-5, P6
	t.Parallel()
	r, _, b := twoProposalsForA(t)
	r.ci(allSuccess)
	r.startTrain()
	for i := 1; i <= 2; i++ {
		v := r.finishTrain()
		if v.State != "qualified" || v.ProposalRef != "p"+string(rune('0'+i)) {
			t.Fatalf("train %d = %s, proposal %q", i, v.State, v.ProposalRef)
		}
		if n, ok := r.pendingOf(b); !ok || n != 0 {
			t.Fatalf("B after proposal train %d: finished %d, pending %v: a bystander was counted", i, n, ok)
		}
		if i == 1 {
			r.clock.Advance(2 * time.Hour)
			r.mustReread()
		}
	}
	r.wantNotParked(b)
	if got := r.pagesWithPrefix("union-page:feature-parked:"); len(got) != 0 {
		t.Errorf("feature-parked pages = %v, want none", got)
	}
	// A later default train qualifies B.
	r.clock.Advance(2 * time.Hour)
	r.mustReread()
	if v := r.finishTrain(); v.State != "qualified" || v.ProposalRef != "" {
		t.Fatalf("the default train = %s %q", v.State, v.ProposalRef)
	}
	if q, err := r.svc.SwitchQualification(t.Context(), r.repo, b.issue.NodeID); err != nil || q.Status != "union-qualified" {
		t.Errorf("B = %+v, %v", q, err)
	}
}

func TestSettle_BystanderCountedWhenItsLegFails(t *testing.T) { // P6
	t.Parallel()
	r, a, b := twoProposalsForA(t)
	// The all-on leg, the one that turned B on, ends as a mismatch on every proposal train: the verdict of that leg is
	// not qualified, though no gate failed definitely.
	r.results.set(func(j union.Job) (union.Execution, bool) {
		ex := union.Execution{
			Gate: j.Gate, Source: j.Source, Artifact: j.Artifact, Configuration: j.Configuration,
			Conclusion: candidate.ConclusionSuccess, Evidence: "ci-run",
			Jobs: []forge.JobExecution{attemptJob(r, j, forge.ConclusionSuccess, "j1", "1")},
		}
		if flagVariant(j, "featB") == "on" {
			ex.Source = sha(9)
		}
		return ex, true
	})
	r.startTrain()
	if v := r.finishTrain(); v.State != "blocked" || v.ProposalRef != "p1" {
		t.Fatalf("train 1 = %s %q", v.State, v.ProposalRef)
	}
	if n, ok := r.pendingOf(b); !ok || n != 1 {
		t.Fatalf("B after one train whose all-on leg failed: finished %d, pending %v", n, ok)
	}
	if v := r.nextTrain(); v.State != "blocked" || v.ProposalRef != "p2" {
		t.Fatalf("train 2 = %s %q", v.State, v.ProposalRef)
	}
	if _, ok := r.pendingOf(b); ok {
		t.Fatal("B is still pending after two trains that counted it")
	}
	var parked []string
	audits := r.audits("feature-parked")
	for i := range audits {
		parked = append(parked, audits[i].Attrs["node"])
	}
	slices.Sort(parked)
	if want := sortedNodes(a, b); !slices.Equal(parked, want) {
		t.Errorf("parked = %v, want A and B %v", parked, want)
	}
	if got := r.pagesWithPrefix("union-page:feature-parked:"); len(got) != 2 {
		t.Errorf("feature-parked pages = %v, want one each for A and B", got)
	}
}

func TestSettle_BystanderNotCountedOnExactOnlyFailure(t *testing.T) { // P6
	t.Parallel()
	r, a, b := twoProposalsForA(t)
	// Only the exact leg (A on, B at its default) never answers: it times out, which is no definite failure and starts
	// no recovery. The all-on leg, which turned B on, is green.
	r.results.set(func(j union.Job) (union.Execution, bool) {
		if flagVariant(j, "featA") == "on" && flagVariant(j, "featB") != "on" {
			return union.Execution{}, false
		}
		return successExecution(j, attemptJob(r, j, forge.ConclusionSuccess, "j1", "1")), true
	})
	r.startTrain()
	for range 40 {
		if r.sched().Current == "" {
			break
		}
		r.clock.Advance(7 * time.Hour)
		r.tick()
	}
	v := r.train(1)
	if v.State != "blocked" || v.RecoveryStarted {
		t.Fatalf("train 1 = %s, recovery %v: want blocked with no recovery", v.State, v.RecoveryStarted)
	}
	if n, ok := r.pendingOf(b); !ok || n != 0 {
		t.Errorf("B: finished %d, pending %v: its leg was green", n, ok)
	}
	if n, ok := r.pendingOf(a); !ok || n != 1 {
		t.Errorf("A: finished %d, pending %v: the exact leg set it on and failed", n, ok)
	}
	r.wantNotParked(b)
}

func TestStop_RecoveryStopSkipsProposalBystanders(t *testing.T) { // P6
	t.Parallel()
	r, a, b := twoProposalsForA(t)
	stopOnReplacement := func() {
		t.Helper()
		r.until(60, "the replacement runs", func() bool {
			s := r.sched()
			return s.Current != "" && r.train(s.Seq).Kind == "replacement"
		})
		r.ci(func(union.Job) candidate.Conclusion { return candidate.ConclusionFailure })
		r.settled()
		if got := r.stopReason(); got != "replacement-failed" {
			t.Fatalf("stop = %q", got)
		}
	}
	lastRecovery := func() recView {
		t.Helper()
		for seq := r.sched().Seq; seq > 0; seq-- {
			if r.hasRecovery(seq) {
				return r.recovery(seq)
			}
		}
		t.Fatal("no recovery")
		return recView{}
	}
	// The exact configuration of the first proposal fails for sure, and so does its replacement: the line stops.
	r.ci(exactOnlyFails)
	r.startTrain()
	stopOnReplacement()
	if rec := lastRecovery(); !slices.Equal(rec.Bystanders, []string{b.issue.NodeID}) {
		t.Errorf("bystanders = %v, want B", rec.Bystanders)
	}
	if n, ok := r.pendingOf(b); !ok || n != 0 {
		t.Errorf("B after the first stop: finished %d, pending %v", n, ok)
	}
	if n, ok := r.pendingOf(a); !ok || n != 1 {
		t.Errorf("A after the first stop: finished %d, pending %v: the failed train counts for it", n, ok)
	}
	// A qualifying train between the stops, on a new candidate: the second proposal.
	r.trees.set(sha(4), mkTree(t, r.flags))
	r.cands.set(union.Candidate{SHA: sha(4), ArtifactDigest: digest(2)}, nil)
	r.ci(allSuccess)
	if v := r.nextTrain(); v.State != "qualified" || v.ProposalRef != "p2" {
		t.Fatalf("the train between the stops = %s %q", v.State, v.ProposalRef)
	}
	if got := r.stopReason(); got != "" {
		t.Fatalf("stop = %q, want the qualified train to have cleared it", got)
	}
	// A new run of A, a third proposal and a second failing train: the second stop.
	r.pass(a, "run-a2")
	if err := r.svc.Propose(t.Context(), r.repo, r.aloneRequest("p3", a, map[string]string{"featA": "on"})); err != nil {
		t.Fatal(err)
	}
	r.trees.set(sha(5), mkTree(t, r.flags))
	r.cands.set(union.Candidate{SHA: sha(5), ArtifactDigest: digest(3)}, nil)
	r.ci(exactOnlyFails)
	r.clock.Advance(2 * time.Hour)
	r.mustReread()
	stopOnReplacement()
	if rec := lastRecovery(); !slices.Equal(rec.Bystanders, []string{b.issue.NodeID}) {
		t.Errorf("bystanders of the second recovery = %v, want B", rec.Bystanders)
	}
	if n, ok := r.pendingOf(b); !ok || n != 0 {
		t.Errorf("B after the second stop: finished %d, pending %v: two stops parked a bystander", n, ok)
	}
	r.wantNotParked(b)
	if got := r.pagesWithPrefix("union-page:feature-parked:"); len(got) != 0 {
		t.Errorf("feature-parked pages = %v, want none", got)
	}
}

// fullQueueRig is a rig whose queue holds maxPending features, each passed and then read as not ready by reason(i).
func fullQueueRig(t *testing.T, maxPending int, reason func(i int) string) (*rig, []*feature) {
	t.Helper()
	r := newRigWith(t, rigOpts{cfg: func(c *union.Config) { c.MaxPending = maxPending }})
	var feats []*feature
	for i := range maxPending {
		f := r.newFeature(fmt.Sprintf("f%d", i), "featA")
		r.clock.Advance(time.Second) // the order of acceptance
		r.pass(f, fmt.Sprintf("run-%d", i))
		feats = append(feats, f)
	}
	for i, f := range feats {
		r.unpass(f, reason(i))
	}
	return r, feats
}

func (r *rig) dueReread() {
	r.t.Helper()
	r.clock.Advance(3 * time.Hour)
	r.mustReread()
}

func (r *rig) pendingNodes() []string {
	var out []string
	for _, e := range r.sched().Pending {
		out = append(out, e.Node)
	}
	return out
}

// passErr is FeaturePassed of the feature, as the pass transaction runs it.
func (r *rig) passErr(f *feature, run string) error {
	return r.st.Tx(r.t.Context(), func(ctx context.Context, tx store.Txn) error {
		return r.svc.FeaturePassed(ctx, tx, acceptance.PassObservation{
			Repo: r.repo, Node: f.issue.NodeID, Number: f.issue.Number, RunID: run, CandidateSHA: f.sha,
		})
	})
}

func TestSettle_FullQueueOfNotPassedYieldsOne(t *testing.T) { // PIP-11, P6
	t.Parallel()
	r, feats := fullQueueRig(t, 2, func(i int) string {
		return []string{acceptance.QualNotReady, acceptance.QualNotPassed}[i]
	})
	x, y := feats[0], feats[1]
	z := r.newFeature("z", "featB")
	r.accepted.set(z.issue.Number, acceptance.Qualification{Passed: true, Reason: acceptance.QualQualified, RunID: "run-z", CandidateSHA: z.sha})
	if err := r.passErr(z, "run-z"); !errors.Is(err, union.ErrPendingFull) {
		t.Fatalf("FeaturePassed on a full queue = %v, want ErrPendingFull", err)
	}
	r.dueReread()
	if got := r.pendingNodes(); !slices.Equal(got, []string{x.issue.NodeID}) {
		t.Fatalf("pending = %v, want X alone: Y reads not-passed and is the one evicted", got)
	}
	dropped := r.audits("feature-dropped")
	if len(dropped) != 1 {
		t.Fatalf("feature-dropped audits = %+v", dropped)
	}
	if at := dropped[0].Attrs; at["node"] != y.issue.NodeID || at["reason"] != "queue-full" || at["qualification"] != acceptance.QualNotPassed || at["run"] != "run-1" {
		t.Errorf("audit attrs = %v", at)
	}
	if got := r.pagesWithPrefix("union-page:feature-evicted:"); len(got) != 1 || !strings.HasSuffix(got[0], ":run-1") {
		t.Errorf("feature-evicted pages = %v, want one for Y", got)
	}
	// The queue has room now: the next re-read evicts nothing more, and a new pass is taken.
	r.dueReread()
	if len(r.audits("feature-dropped")) != 1 || len(r.pagesWithPrefix("union-page:feature-evicted:")) != 1 {
		t.Errorf("a queue with room evicted again: %v", r.audits("feature-dropped"))
	}
	if err := r.passErr(z, "run-z"); err != nil {
		t.Errorf("FeaturePassed after the eviction = %v", err)
	}
}

func TestSettle_NotFullQueueKeepsNotPassed(t *testing.T) { // PIP-11, P6
	t.Parallel()
	r, feats := fullQueueRig(t, 3, func(i int) string {
		return []string{acceptance.QualNotReady, acceptance.QualNotPassed, acceptance.QualNotPassed}[i]
	})
	r.unpass(feats[2], acceptance.QualIssueClosed)
	r.dueReread()
	if got := len(r.pendingNodes()); got != 2 {
		t.Errorf("pending = %v, want the two not-passed entries kept", r.pendingNodes())
	}
	if n := len(r.audits("feature-dropped")); n != 0 || len(r.pagesWithPrefix("union-page:feature-evicted:")) != 0 {
		t.Errorf("a queue under its limit evicted: %d audits", n)
	}
}

func TestSettle_TerminalDropMakesRoomWithoutEviction(t *testing.T) { // PIP-11, P6
	t.Parallel()
	r, feats := fullQueueRig(t, 2, func(i int) string {
		return []string{acceptance.QualIssueClosed, acceptance.QualNotPassed}[i]
	})
	r.dueReread()
	if got := r.pendingNodes(); !slices.Equal(got, []string{feats[1].issue.NodeID}) {
		t.Fatalf("pending = %v, want the not-passed entry kept: the closed issue made the room", got)
	}
	if len(r.audits("feature-dropped")) != 0 || len(r.pagesWithPrefix("union-page:feature-evicted:")) != 0 {
		t.Error("an entry was evicted though a terminal one left")
	}
}

func TestSettle_EvictionPagesAtMostOncePerReread(t *testing.T) { // PIP-11, P6
	t.Parallel()
	const n = 40
	r, _ := fullQueueRig(t, n, func(int) string { return acceptance.QualNotPassed })
	r.dueReread()
	// Every entry whose Acceptance no longer holds is evicted at once, and the owner is paged once for all of them.
	if got := len(r.pendingNodes()); got != 0 {
		t.Fatalf("pending = %d, want all %d evicted: none of them holds a pass", got, n)
	}
	if got := len(r.pagesWithPrefix("union-page:feature-evicted:")); got != 1 {
		t.Errorf("%d pages after one re-read, want 1", got)
	}
	if got := len(r.audits("feature-dropped")); got != n {
		t.Errorf("%d feature-dropped audits after one re-read, want %d", got, n)
	}
	r.dueReread()
	if got := len(r.pagesWithPrefix("union-page:feature-evicted:")); got != 1 {
		t.Errorf("%d pages after a second re-read, want still 1", got)
	}
}

func (r *rig) pagesOfReason(reason string) int {
	r.pager.mu.Lock()
	defer r.pager.mu.Unlock()
	n := 0
	for _, p := range r.pager.pages {
		if p.Reason == reason {
			n++
		}
	}
	return n
}

func (r *rig) queueFullDrops() int {
	n := 0
	entries := r.audits("feature-dropped")
	for i := range entries {
		if e := &entries[i]; e.Attrs["reason"] == "queue-full" {
			n++
		}
	}
	return n
}

func TestSettle_UnusableDropMakesRoomBeforeEviction(t *testing.T) { // PIP-11, P6
	t.Parallel()
	r := newRigWith(t, rigOpts{cfg: func(c *union.Config) { c.MaxPending = 2 }})
	waiting := r.newFeature("waiting", "featA")
	r.clock.Advance(time.Second)
	r.pass(waiting, "run-w")
	nokey := r.newFeature("nokey", "featB")
	r.clock.Advance(time.Second)
	r.pass(nokey, "run-n")
	r.unpass(waiting, acceptance.QualNotReady)
	r.plans.mu.Lock()
	r.plans.keys[nokey.issue.NodeID] = ""
	r.plans.mu.Unlock()
	r.dueReread()
	if got := r.pendingNodes(); !slices.Equal(got, []string{waiting.issue.NodeID}) {
		t.Errorf("pending = %v, want the plan-not-ready entry kept: the unusable drop made the room", got)
	}
	dropped := r.audits("feature-dropped")
	if len(dropped) != 1 || dropped[0].Attrs["reason"] != "no-switch-key" || dropped[0].Attrs["node"] != nokey.issue.NodeID {
		t.Errorf("feature-dropped audits = %+v, want only the no-switch-key drop", dropped)
	}
	if r.queueFullDrops() != 0 || r.pagesOfReason(union.ReasonFeatureEvicted)+r.pagesOfReason(union.ReasonFeatureEvictedNeedsRun) != 0 {
		t.Error("an entry was evicted though the unusable drop made room")
	}
}

func TestSettle_UsablePassedEntriesKeepRunNotFinal(t *testing.T) { // PIP-11, P6
	t.Parallel()
	r := newRigWith(t, rigOpts{cfg: func(c *union.Config) { c.MaxPending = 3 }})
	var fs []*feature
	for i, key := range []string{"featA", "featB", "prereq"} {
		f := r.newFeature(fmt.Sprintf("f%d", i), key)
		r.clock.Advance(time.Second)
		r.pass(f, fmt.Sprintf("run-%d", i))
		fs = append(fs, f)
	}
	r.unpass(fs[2], acceptance.QualRunNotFinal)
	r.dueReread()
	if !slices.Contains(r.pendingNodes(), fs[2].issue.NodeID) {
		t.Errorf("pending = %v: the run-not-final entry was evicted though usable passed entries drain the queue", r.pendingNodes())
	}
	if r.queueFullDrops() != 0 || r.pagesOfReason(union.ReasonFeatureEvicted)+r.pagesOfReason(union.ReasonFeatureEvictedNeedsRun) != 0 {
		t.Error("an entry was evicted while usable passed entries remained")
	}
}

func TestSettle_DeadEntriesAreAllEvictedAndNewPassesAdmitted(t *testing.T) { // PIP-11, P6
	t.Parallel()
	r, _ := fullQueueRig(t, 2, func(int) string { return acceptance.QualNotPassed })
	var news []*feature
	for i := range 3 {
		z := r.newFeature(fmt.Sprintf("z%d", i), "featB")
		r.accepted.set(z.issue.Number, acceptance.Qualification{Passed: true, Reason: acceptance.QualQualified, RunID: fmt.Sprintf("run-z%d", i), CandidateSHA: z.sha})
		news = append(news, z)
	}
	if err := r.passErr(news[0], "run-z0"); !errors.Is(err, union.ErrPendingFull) {
		t.Fatalf("FeaturePassed on a full queue = %v, want ErrPendingFull", err)
	}
	r.dueReread()
	if got := r.pendingNodes(); len(got) != 0 {
		t.Fatalf("pending = %v, want both dead entries evicted in one re-read", got)
	}
	if got := len(r.pagesWithPrefix("union-page:feature-evicted:")); got != 1 {
		t.Errorf("%d pages, want one for both", got)
	}
	if r.queueFullDrops() != 2 {
		t.Errorf("queue-full audits = %d, want 2", r.queueFullDrops())
	}
	for i, z := range news[:2] {
		if err := r.passErr(z, fmt.Sprintf("run-z%d", i)); err != nil {
			t.Errorf("FeaturePassed of new feature %d = %v, want it admitted", i, err)
		}
	}
	if err := r.passErr(news[2], "run-z2"); !errors.Is(err, union.ErrPendingFull) {
		t.Errorf("third new pass = %v, want ErrPendingFull: the queue holds two", err)
	}
}

func TestSettle_WedgedQueueOfStandingPassesEvictsOneEarliest(t *testing.T) { // PIP-11, P6
	t.Parallel()
	r, feats := fullQueueRig(t, 2, func(int) string { return acceptance.QualRunNotFinal })
	r.dueReread()
	if got := r.pendingNodes(); !slices.Equal(got, []string{feats[1].issue.NodeID}) {
		t.Fatalf("pending = %v, want the earliest accepted entry evicted alone", got)
	}
	if got := r.pagesOfReason(union.ReasonFeatureEvictedNeedsRun); got != 1 {
		t.Errorf("needs-a-new-run pages = %d, want 1", got)
	}
	dropped := r.audits("feature-dropped")
	if len(dropped) != 1 || dropped[0].Attrs["node"] != feats[0].issue.NodeID || dropped[0].Attrs["reason"] != "queue-full" {
		t.Errorf("feature-dropped audits = %+v", dropped)
	}
	r.dueReread()
	if got := r.pendingNodes(); !slices.Equal(got, []string{feats[1].issue.NodeID}) || len(r.audits("feature-dropped")) != 1 {
		t.Errorf("a second re-read evicted more: pending %v", got)
	}
}

func TestSettle_EvictionPicksEarliestAcceptedNotFirstInQueue(t *testing.T) { // PIP-11, P6
	t.Parallel()
	r, feats := fullQueueRig(t, 3, func(int) string { return acceptance.QualRunNotFinal })
	// Re-pass feats[0] under a new run, later: FeaturePassed moves its AcceptedAt in place, so it stays first in the
	// queue but is no longer the earliest accepted.
	r.clock.Advance(time.Hour)
	r.pass(feats[0], "run-0b")
	r.unpass(feats[0], acceptance.QualRunNotFinal)
	r.dueReread()
	want := []string{feats[0].issue.NodeID, feats[2].issue.NodeID}
	if got := r.pendingNodes(); !slices.Equal(got, want) {
		t.Fatalf("pending = %v, want %v: the earliest accepted entry (second in the queue) is the one evicted", got, want)
	}
	dropped := r.audits("feature-dropped")
	if len(dropped) != 1 || dropped[0].Attrs["node"] != feats[1].issue.NodeID || dropped[0].Attrs["reason"] != "queue-full" {
		t.Errorf("feature-dropped audits = %+v, want one for the earliest accepted entry", dropped)
	}
}

func TestSettle_EvictionOfLostAcceptanceReasons(t *testing.T) { // PIP-11, P6
	t.Parallel()
	for _, reason := range []string{acceptance.QualNotPassed, acceptance.QualPlanChanged, acceptance.QualIntentChanged, acceptance.QualStaleCandidate} {
		t.Run(reason, func(t *testing.T) {
			t.Parallel()
			r, _ := fullQueueRig(t, 2, func(int) string { return reason })
			r.dueReread()
			if got := r.pendingNodes(); len(got) != 0 {
				t.Errorf("pending = %v, want both evicted in one re-read", got)
			}
			if got := r.pagesOfReason(union.ReasonFeatureEvicted); got != 1 {
				t.Errorf("feature-evicted pages = %d, want 1", got)
			}
			if got := r.pagesOfReason(union.ReasonFeatureEvictedNeedsRun); got != 0 {
				t.Errorf("needs-a-new-run pages = %d, want 0", got)
			}
			if got := r.queueFullDrops(); got != 2 {
				t.Errorf("queue-full feature-dropped audits = %d, want 2", got)
			}
		})
	}
	t.Run("plan-not-ready is the last resort", func(t *testing.T) {
		t.Parallel()
		r, _ := fullQueueRig(t, 2, func(int) string { return acceptance.QualNotReady })
		r.dueReread()
		if got := len(r.pendingNodes()); got != 1 {
			t.Errorf("pending = %d, want one evicted", got)
		}
		if got := r.pagesOfReason(union.ReasonFeatureEvictedNeedsRun); got != 1 {
			t.Errorf("needs-a-new-run pages = %d, want 1", got)
		}
		if got := r.pagesOfReason(union.ReasonFeatureEvicted); got != 0 {
			t.Errorf("feature-evicted pages = %d, want 0", got)
		}
	})
}

func TestService_UnencodableScheduleFailsTransaction(t *testing.T) { // P6
	t.Parallel()
	r, a := oneFeatureTrain(t)
	r.anc.denyPair(a.sha, sha(3))
	r.mustReread()
	r.wantState(1, "aborted")
	before := r.rowBytes("sched:" + repoHex(r.repo))
	// A clock in year 10000 makes time.Time refuse to encode. The same inputs are not tried again, so the re-read only
	// moves the schedule's next-due time, which cannot be written: the transaction must fail, not commit as a no-op.
	for r.now().Year() < 10000 {
		r.clock.Advance(250 * 365 * 24 * time.Hour)
	}
	err := r.reread()
	if err == nil {
		t.Fatal("a re-read whose schedule cannot be encoded succeeded")
	}
	if !strings.Contains(err.Error(), "encode the schedule row") {
		t.Errorf("err = %v", err)
	}
	if r.hasTrain(2) {
		t.Error("a train row was written")
	}
	if got := r.rowBytes("sched:" + repoHex(r.repo)); !bytes.Equal(got, before) {
		t.Errorf("the schedule row changed:\n%s\n%s", before, got)
	}
}

func TestService_UnencodableTrainRowFailsTransaction(t *testing.T) { // P6
	t.Parallel()
	r, _ := oneFeatureTrain(t)
	r.startTrain()
	trainID, schedID := "train:"+repoHex(r.repo)+":1", "sched:"+repoHex(r.repo)
	trainBefore, schedBefore := r.rowBytes(trainID), r.rowBytes(schedID)
	// A clock in year 10000 makes the time the finished train records unencodable: the running train's row cannot be
	// written, and the re-read must fail with nothing written, not commit the schedule beside a stale train row.
	for r.now().Year() < 10000 {
		r.clock.Advance(250 * 365 * 24 * time.Hour)
	}
	var err error
	for range 12 {
		if err = r.reread(); err != nil {
			break
		}
		r.clock.Advance(time.Minute)
	}
	if err == nil {
		t.Fatal("a re-read whose train row cannot be encoded succeeded")
	}
	if !strings.Contains(err.Error(), "encode a train row") {
		t.Errorf("err = %v, want it to name the train row", err)
	}
	if got := r.rowBytes(trainID); !bytes.Equal(got, trainBefore) {
		t.Errorf("the train row changed:\n%s\n%s", trainBefore, got)
	}
	if got := r.rowBytes(schedID); !bytes.Equal(got, schedBefore) {
		t.Errorf("the schedule row changed:\n%s\n%s", schedBefore, got)
	}
}
