// Copyright 2026 The Lightsout Authors
// SPDX-License-Identifier: Apache-2.0

package union_test

import (
	"errors"
	"slices"
	"strconv"
	"strings"
	"testing"
	"time"

	"github.com/elliott-davis/lightsout/internal/candidate"
	"github.com/elliott-davis/lightsout/internal/forge"
	"github.com/elliott-davis/lightsout/internal/store"
	"github.com/elliott-davis/lightsout/internal/union"
)

// pendingRun is the run the feature is queued under, or "" when it is not queued.
func (r *rig) pendingRun(f *feature) string {
	for _, e := range r.sched().Pending {
		if e.Node == f.issue.NodeID {
			return e.RunID
		}
	}
	return ""
}

// ejectedBy runs the three-feature scene to the end of a switched recovery that ejects B.
func ejectedB(t *testing.T) (*rig, *feature, *feature, *feature) {
	t.Helper()
	r, a, b, c := threeFeatures(t)
	r.ci(failsWhen("featB"))
	r.startTrain()
	r.settled()
	if len(r.audits("feature-ejected")) != 1 {
		t.Fatalf("B was not ejected: stop = %q", r.stopReason())
	}
	return r, a, b, c
}

// An ejection removes the run the feature was ejected under from the queue, and no other: a new Acceptance run that
// arrives during the recovery stays (REC-1).
func TestRecovery_EjectionKeepsANewerRun(t *testing.T) { // REC-1
	t.Parallel()
	r, _, b, _ := threeFeatures(t)
	r.ci(failsWhen("featB"))
	r.startTrain()
	r.until(40, "a probe runs", func() bool { s := r.sched(); return s.Current != "" && r.train(s.Seq).Kind == "probe" })
	r.pass(b, "run-b2")
	r.settled()
	if len(r.audits("feature-ejected")) != 1 {
		t.Fatalf("B was not ejected; stop = %q", r.stopReason())
	}
	if got := r.pendingRun(b); got != "run-b2" {
		t.Errorf("B is queued under %q, want its new run run-b2", got)
	}
	// The run that was ejected stays out: only the run that broke the train is ejected.
	if err := r.observe(b, "run-featB"); err != nil {
		t.Fatal(err)
	}
	if got := r.pendingRun(b); got != "run-b2" {
		t.Errorf("the ejected run joined again: B is queued under %q", got)
	}
}

// A feature a recovery ejected does not rejoin under the run it was ejected under, in the queue or in a proposal, and
// does under a new run (REC-1).
func TestRecovery_EjectedFeatureRejoinsOnlyUnderANewRun(t *testing.T) { // REC-1
	t.Parallel()
	t.Run("the same run is ignored, a new run is taken", func(t *testing.T) {
		t.Parallel()
		r, _, b, _ := ejectedB(t)
		r.pass(b, "run-featB")
		if got := r.pendingRun(b); got != "" {
			t.Errorf("the ejected run put B back in the queue under %q", got)
		}
		r.pass(b, "run-new")
		if got := r.pendingRun(b); got != "run-new" {
			t.Errorf("B is queued under %q after a new run", got)
		}
	})
	t.Run("a proposal queued with the ejected run does not run it", func(t *testing.T) {
		t.Parallel()
		r, _, b, _ := ejectedB(t)
		last := r.sched().Seq
		if err := r.svc.Propose(t.Context(), r.repo, r.aloneRequest("b-alone", b, map[string]string{"featB": "on"})); err != nil {
			t.Fatal(err)
		}
		for range 4 {
			r.clock.Advance(3 * time.Hour)
			r.mustReread()
		}
		for seq := last + 1; r.hasTrain(seq); seq++ {
			if v := r.train(seq); len(v.Features) != 0 {
				t.Errorf("train %d carries %+v: the ejected run ran again", seq, v.Features)
			}
		}
		if got := r.sched().Proposals; len(got) != 1 {
			t.Errorf("proposals = %+v: it waits for a new run", got)
		}
		// Under a new run it is usable again.
		r.pass(b, "run-new")
		r.clock.Advance(3 * time.Hour)
		r.startTrain()
		if v := r.train(r.sched().Seq); len(v.Features) != 1 {
			t.Errorf("train = %+v: B did not rejoin under its new run", v)
		}
	})
}

// A switch that was off in the failed exact configuration stays off in the replacement, whatever configuration the
// probes followed: here only all-on failed, because of C, and the exact configuration has A on and B and C off (REC-1).
func TestRecovery_ReplacementKeepsTheExactConfigurationsOffSwitches(t *testing.T) { // REC-1
	t.Parallel()
	r := newRig(t)
	a := r.newFeature("a", "featA")
	b := r.newFeature("b", "featB")
	c := r.newFeature("c", "prereq")
	for _, f := range []*feature{a, b, c} {
		r.pass(f, "run-"+f.key)
	}
	refs := []union.FeatureRef{}
	for _, f := range []*feature{a, b, c} {
		refs = append(refs, union.FeatureRef{Node: f.issue.NodeID, Number: f.issue.Number})
	}
	if err := r.svc.Propose(t.Context(), r.repo, union.ProposalRequest{Ref: "a-only", Members: refs, Values: map[string]string{"featA": "on"}}); err != nil {
		t.Fatal(err)
	}
	r.startTrain()
	r.ci(failsWhen("prereq")) // the exact configuration has prereq off, so only the all-on leg fails
	r.settled()
	rec := r.recovery(1)
	if rec.Kind != "switched" || rec.Phase != "recovered" || len(rec.Culprits) != 1 || rec.Culprits[0].Node != c.issue.NodeID {
		t.Fatalf("recovery = %+v", rec)
	}
	repl := r.train(r.sched().Seq)
	if repl.Kind != "replacement" || repl.State != "qualified" || !slices.Equal(repl.Ejects, []string{c.issue.NodeID}) {
		t.Fatalf("replacement = %+v", repl)
	}
	got := map[string]string{}
	for _, j := range r.jobsOf(repl.ID) {
		if j.Manifest == repl.Legs["exact"] {
			for _, f := range j.Flags {
				got[f.Key] = f.Variant
			}
		}
	}
	want := map[string]string{"featA": "on", "featB": "off", "prereq": "off"}
	for k, v := range want {
		if got[k] != v {
			t.Errorf("the replacement's exact manifest has %s = %q, want %q (all: %v)", k, got[k], v, got)
		}
	}
	if got := r.labels(c); !slices.Equal(got, []string{"lightsout:union-ejected"}) {
		t.Errorf("C labels = %v", got)
	}
}

const targetedOn = `{"state":"ENABLED","variants":{"on":true,"off":false},"defaultVariant":"on","targeting":{"if":[{"==":[{"var":"u"},"x"]},"off","on"]}}`

// A switch the failed exact configuration leaves as the flag defines it, targeting included, is not copied into the
// replacement as an unconditional override (REC-1).
func TestRecovery_ReplacementKeepsTargeting(t *testing.T) { // REC-1
	t.Parallel()
	r := newRig(t)
	r.flags["featA"] = targetedOn
	r.trees.set(sha(3), mkTree(t, r.flags))
	a := r.newFeature("a", "featA")
	b := r.newFeature("b", "featB")
	r.pass(a, "run-a")
	r.pass(b, "run-b")
	// The proposal says nothing of A: it keeps its release default, a defined value with targeting.
	r.proposeBoth(a, b, map[string]string{"featB": "on"})
	r.startTrain()
	r.ci(failsWhen("featB"))
	r.settled()
	rec := r.recovery(1)
	if rec.Phase != "recovered" || len(rec.Culprits) != 1 || rec.Culprits[0].Node != b.issue.NodeID {
		t.Fatalf("recovery = %+v (stop %q)", rec, r.stopReason())
	}
	if _, set := rec.Target["featA"]; set {
		t.Errorf("the recovery row copies featA = %q as an override: %v", rec.Target["featA"], rec.Target)
	}
	repl := r.train(r.sched().Seq)
	checked := false
	for _, j := range r.jobsOf(repl.ID) {
		if j.Manifest != repl.Legs["exact"] {
			continue
		}
		for _, f := range j.Flags {
			if f.Key == "featA" {
				checked = true
				if f.Mode != candidate.ModeDefined {
					t.Errorf("featA in the replacement's exact leg = %+v, want its targeted definition left as defined", f)
				}
			}
		}
	}
	if !checked {
		t.Error("the replacement dispatched nothing for its exact manifest")
	}
}

// The re-read that qualifies the replacement decides the ejection and posts nothing: the receipts and labels come with a
// later re-read, after the decision is committed (REC-1).
func TestRecovery_EjectionAnnouncedAfterCommit(t *testing.T) { // REC-1
	t.Parallel()
	r, _, b, _ := threeFeatures(t)
	r.ci(failsWhen("featB"))
	r.startTrain()
	r.until(80, "the ejection is decided", func() bool { return len(r.audits("feature-ejected")) > 0 })
	repl := r.train(r.sched().Seq)
	if repl.Kind != "replacement" || repl.State != "qualified" {
		t.Fatalf("train = %+v", repl)
	}
	ejectedReceipt := func() bool {
		for _, c := range r.comments(b) {
			if strings.HasPrefix(c.Body, repl.marker("ejected")+"\n") {
				return true
			}
		}
		return false
	}
	if ejectedReceipt() || slices.Contains(r.labels(b), "lightsout:union-ejected") {
		t.Fatalf("the deciding re-read announced: labels %v", r.labels(b))
	}
	if s := r.sched(); len(s.Owed) != 1 {
		t.Fatalf("owed = %v, want the one recovery", s.Owed)
	}
	r.tick()
	if !ejectedReceipt() || !slices.Equal(r.labels(b), []string{"lightsout:union-ejected"}) {
		t.Errorf("the next re-read did not announce: labels %v", r.labels(b))
	}
	if s := r.sched(); len(s.Owed) != 0 {
		t.Errorf("owed = %v after the announcement", s.Owed)
	}
	if rec := r.recoveryRowAnnounced(1); !rec {
		t.Error("the recovery row is not marked announced")
	}
	// Idempotent: nothing is posted twice.
	n := len(r.comments(b))
	r.tick()
	r.tick()
	if len(r.comments(b)) != n {
		t.Error("the receipt was posted again")
	}
}

// recoveryRowAnnounced reads the announced flag of the recovery row.
func (r *rig) recoveryRowAnnounced(seq int) bool {
	r.t.Helper()
	var announced bool
	row, ok := r.rowRaw("rec:" + repoHex(r.repo) + ":" + strconv.Itoa(seq))
	if !ok {
		r.t.Fatalf("no recovery row %d", seq)
	}
	announced = strings.Contains(string(row.Payload), `"announced":true`)
	return announced
}

// An ejection decided in a transaction that conflicts leaves no label on the feature (REC-1): the effects wait for the
// commit.
func TestRecovery_PolicyFenceConflictLeavesNoEjectedLabel(t *testing.T) { // REC-1
	t.Parallel()
	r, _, b, _ := threeFeatures(t)
	r.ci(failsWhen("featB"))
	r.startTrain()
	// The replacement is running with its jobs sent: the next re-read collects them and decides.
	r.until(80, "the replacement's jobs are sent", func() bool {
		s := r.sched()
		return s.Current != "" && r.train(s.Seq).Kind == "replacement" && len(r.train(s.Seq).Jobs) > 0
	})
	fn, err := r.fn()
	if err != nil {
		t.Fatal(err)
	}
	r.setActive(sha(99)) // the active policy moves between the run and the commit
	if err = r.st.Tx(t.Context(), fn); !errors.Is(err, store.ErrConflict) {
		t.Fatalf("commit = %v, want a conflict", err)
	}
	if got := r.labels(b); slices.Contains(got, "lightsout:union-ejected") {
		t.Errorf("B is labelled %v by a transaction that did not commit", got)
	}
	for _, c := range r.comments(b) {
		if strings.Contains(c.Body, ":ejected -->") {
			t.Error("B got an ejected receipt from a transaction that did not commit")
		}
	}
	if len(r.audits("feature-ejected")) != 0 {
		t.Error("an audit record of the ejection was committed")
	}
}

// A culprit whose issue number is another node's, or a pull request's, is audited as ejected and never answered (REC-1,
// SEC-10).
func TestRecovery_EjectedIssueThatIsNotTheFeatureIsNeverAnswered(t *testing.T) { // REC-1, SEC-10, SEC-11
	t.Parallel()
	for name, mkB := range map[string]func(r *rig) *feature{
		"a number that is another node's": func(r *rig) *feature {
			b := r.newFeature("b", "featB")
			// The plan and the observation name a node that is not the issue's own.
			r.plans.mu.Lock()
			r.plans.keys["I_spoof"], r.plans.numbers["I_spoof"] = "featB", b.issue.Number
			r.plans.mu.Unlock()
			b.issue.NodeID = "I_spoof"
			return b
		},
		"a pull request": func(r *rig) *feature { return r.newPullRequestFeature("b", "featB") },
	} {
		t.Run(name, func(t *testing.T) {
			t.Parallel()
			r := newRig(t)
			a := r.newFeature("a", "featA")
			b := mkB(r)
			c := r.newFeature("c", "prereq")
			for _, f := range []*feature{a, b, c} {
				r.pass(f, "run-"+f.key)
			}
			r.ci(failsWhen("featB"))
			r.startTrain()
			r.settled()
			if got := r.audits("feature-ejected"); len(got) != 1 || got[0].Attrs["node"] != b.issue.NodeID {
				t.Fatalf("feature-ejected audits = %+v (stop %q)", got, r.stopReason())
			}
			for range 3 {
				r.tick()
			}
			if got := r.labels(b); len(got) != 0 && slices.Contains(got, "lightsout:union-ejected") {
				t.Errorf("the issue is labelled %v", got)
			}
			for _, cm := range r.comments(b) {
				if strings.Contains(cm.Body, ":ejected -->") {
					t.Errorf("the issue got an ejected receipt:\n%s", cm.Body)
				}
			}
		})
	}
}

// newPullRequestFeature is a feature whose number is a pull request's.
func (r *rig) newPullRequestFeature(name, key string) *feature {
	r.t.Helper()
	ctx := r.t.Context()
	author, err := r.fg.AddActor(ctx, "u-"+name, forge.ActorUser)
	if err != nil {
		r.t.Fatal(err)
	}
	branch, err := r.fg.DefaultBranch(ctx, r.repo)
	if err != nil {
		r.t.Fatal(err)
	}
	base, err := r.fg.ResolveRef(ctx, r.repo, branch)
	if err != nil {
		r.t.Fatal(err)
	}
	head, err := r.fg.CommitTree(ctx, r.repo, []string{base}, "topic", nil)
	if err != nil {
		r.t.Fatal(err)
	}
	if err = r.fg.SetRef(ctx, r.repo, "refs/heads/topic-"+name, head); err != nil {
		r.t.Fatal(err)
	}
	pr, err := r.fg.AddPullRequest(ctx, r.repo, author, r.repo, "topic-"+name, branch)
	if err != nil {
		r.t.Fatal(err)
	}
	issue, err := r.fg.GetIssue(ctx, r.repo, pr.Number)
	if err != nil || !issue.IsPullRequest {
		r.t.Fatalf("the pull request is no issue: %+v, %v", issue, err)
	}
	f := &feature{issue: issue, key: key, sha: sha(1 + len(r.feats))}
	r.feats[name] = f
	r.plans.mu.Lock()
	r.plans.keys[issue.NodeID], r.plans.numbers[issue.NodeID] = key, issue.Number
	r.plans.mu.Unlock()
	return f
}

// A switch that cannot be disabled stops the line with culprit-not-disabled, and no replacement runs (REC-1).
func TestRecovery_CulpritThatCannotBeDisabledStops(t *testing.T) { // REC-1
	t.Parallel()
	r, _, _, _ := threeFeatures(t)
	r.ci(failsWhen("featB"))
	r.startTrain()
	r.until(80, "the search ended", func() bool {
		if !r.hasRecovery(1) {
			return false
		}
		rec := r.recovery(1)
		return r.sched().Current == "" && rec.Phase == "probing" && rec.Hi-rec.Lo == 1 && len(rec.Probes) > 0
	})
	// The row says the culprit has no off variant, as a matrix read back without one would.
	r.tamper("rec:"+repoHex(r.repo)+":1", func(m jsonObject) {
		list, _ := m.m["features"].([]any)
		for _, f := range list {
			if fm, ok := f.(map[string]any); ok {
				fm["off_variant"] = ""
			}
		}
	})
	r.settled()
	if got := r.stopReason(); got != "culprit-not-disabled" {
		t.Fatalf("stop = %q", got)
	}
	if len(r.seqsOfKind("replacement")) != 0 || len(r.audits("feature-ejected")) != 0 {
		t.Error("a replacement ran, or a feature was ejected")
	}
}
