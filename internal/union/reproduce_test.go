// Copyright 2026 The Lightsout Authors
// SPDX-License-Identifier: Apache-2.0

package union_test

import (
	"encoding/json"
	"maps"
	"slices"
	"strconv"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/google/go-cmp/cmp"

	"github.com/elliott-davis/lightsout/internal/candidate"
	"github.com/elliott-davis/lightsout/internal/contract"
	"github.com/elliott-davis/lightsout/internal/union"
)

// probesOfRole are the probes of the recovery with the role ("" is the search).
func probesOfRole(rec recView, role string) []int {
	var out []int
	for i := range rec.Probes {
		if rec.Probes[i].Role == role {
			out = append(out, i)
		}
	}
	return out
}

// soleProbe is the only probe with the role.
func soleProbe(t *testing.T, rec recView, role string) int {
	t.Helper()
	idx := probesOfRole(rec, role)
	if len(idx) != 1 {
		t.Fatalf("%d probes with role %q in %+v, want one", len(idx), role, rec.Probes)
	}
	return idx[0]
}

// failsUnitOn makes the unit gate fail, definitely, for the jobs of the trains that hold the condition.
func failsUnitOn(r *rig, cond func(j union.Job) bool, seqs ...int) func(union.Job) candidate.Conclusion {
	return func(j union.Job) candidate.Conclusion {
		if j.Gate.CheckID != "unit" || !cond(j) {
			return candidate.ConclusionSuccess
		}
		for _, seq := range seqs {
			if j.Train == trainID(r, seq) {
				return candidate.ConclusionFailure
			}
		}
		return candidate.ConclusionSuccess
	}
}

func anyJob(union.Job) bool { return true }

// assertNothingEjected checks the line stopped without blaming a feature: no culprit, no ejection audit and no ejected label.
func assertNothingEjected(t *testing.T, r *rig, rec recView, feats ...*feature) {
	t.Helper()
	if len(rec.Culprits) != 0 || len(r.audits("feature-ejected")) != 0 || len(r.audits("change-ejected")) != 0 {
		t.Errorf("something was ejected: culprits %+v", rec.Culprits)
	}
	for _, f := range feats {
		if slices.Contains(r.labels(f), "lightsout:union-ejected") {
			t.Errorf("%s is labelled ejected", f.key)
		}
	}
}

func TestRecovery_UnreproducedSwitchedFailureEjectsNothing(t *testing.T) { // REC-1, P4
	t.Parallel()
	r, a, b, c := threeFeatures(t)
	r.ci(failsUnitOn(r, func(j union.Job) bool { return flagVariant(j, "featB") == "on" }, 1))
	r.startTrain()
	r.settled()
	if got := r.stopReason(); got != "failure-not-reproduced" {
		t.Fatalf("stop = %q, want failure-not-reproduced", got)
	}
	rec := r.recovery(1)
	confirm := rec.Probes[soleProbe(t, rec, "confirm")]
	if confirm.Index != len(rec.Order) || confirm.Verdict != "good" {
		t.Errorf("confirming probe = %+v, want index %d, good", confirm, len(rec.Order))
	}
	assertNothingEjected(t, r, rec, a, b, c)
	assertPromotionBlocked(t, r, a, b, c)
	r.tick()
	pages := r.pager.lineStopPages()
	if len(pages) != 1 || pages[0].Stop.Reason != "failure-not-reproduced" {
		t.Fatalf("pages = %+v, want one with the reason", pages)
	}
	kinds := map[string]int{}
	for _, at := range pages[0].Stop.Attempts {
		kinds[at.Kind]++
	}
	if kinds["confirming-probe"] != 1 {
		t.Errorf("attempt kinds = %v, want a confirming-probe", kinds)
	}
}

func TestRecovery_UnreproducedUnflaggedFailureRevertsNothing(t *testing.T) { // REC-2, P4
	t.Parallel()
	s := newScene(t, nil)
	eligible := s.sched().LastEligible
	failed := trainID(s.rig, 2)
	s.ci(func(j union.Job) candidate.Conclusion {
		if j.Train == failed && j.Gate.CheckID == "unit" && slices.Contains(j.Legs, candidate.LegReleaseDefaults) {
			return candidate.ConclusionFailure
		}
		return candidate.ConclusionSuccess
	})
	s.untilStopped()
	if got := s.stopReason(); got != "failure-not-reproduced" {
		t.Fatalf("stop = %q, want failure-not-reproduced", got)
	}
	rec := s.recovery(2)
	confirm := rec.Probes[soleProbe(t, rec, "confirm")]
	if confirm.Index != len(rec.Changes) || confirm.Verdict != "good" {
		t.Errorf("confirming probe = %+v", confirm)
	}
	cp := s.train(seqOfTrain(t, confirm.Train))
	if cp.Candidate.SHA != sha(6) || cp.Candidate.Artifact != s.built[sha(6)] {
		t.Errorf("the confirming probe ran on %+v, want the failed train's candidate", cp.Candidate)
	}
	for _, req := range s.cands.requests() {
		if len(req.Excludes) > 0 || req.At == sha(6) {
			t.Errorf("candidate request %+v: the head is rerun, never asked for, and nothing is excluded", req)
		}
	}
	if len(s.inv.submitted()) != 0 || len(s.audits("change-ejected")) != 0 || len(rec.Culprits) != 0 {
		t.Error("a change was reverted or ejected")
	}
	assertEligibleUnchanged(t, s.rig, eligible)
	for _, c := range s.changes {
		if is, _ := s.fg.GetIssue(t.Context(), s.repo, c.Number); slices.Contains(is.Labels, "lightsout:union-ejected") {
			t.Errorf("change #%d is labelled ejected", c.Number)
		}
	}
}

func TestRecovery_MiddleProbeFlakeIsNotBlamed(t *testing.T) { // REC-1, REC-2, P4
	t.Parallel()
	t.Run("switched", func(t *testing.T) {
		t.Parallel()
		r, a, b, c := threeFeatures(t)
		anyOn := func(j union.Job) bool {
			return flagVariant(j, "featA") == "on" || flagVariant(j, "featB") == "on" || flagVariant(j, "prereq") == "on"
		}
		// The failed train fails, and so does the first middle probe (train 3, one switch on): train 4 confirms.
		r.ci(failsUnitOn(r, anyOn, 1, 3))
		r.startTrain()
		r.settled()
		if got := r.stopReason(); got != "failure-not-reproduced" {
			t.Fatalf("stop = %q", got)
		}
		rec := r.recovery(1)
		confirm := rec.Probes[soleProbe(t, rec, "confirm")]
		if rec.Hi != 1 || confirm.Index != 1 || confirm.Verdict != "good" || rec.Probes[1].Verdict != "bad" {
			t.Errorf("hi = %d, probes = %+v: want the middle probe bad and its confirmation good at 1", rec.Hi, rec.Probes)
		}
		assertNothingEjected(t, r, rec, a, b, c)
	})
	t.Run("unflagged", func(t *testing.T) {
		t.Parallel()
		s := newScene(t, nil)
		eligible := s.sched().LastEligible
		s.ci(failsUnitOn(s.rig, anyJob, 2, 3))
		s.untilStopped()
		if got := s.stopReason(); got != "failure-not-reproduced" {
			t.Fatalf("stop = %q", got)
		}
		rec := s.recovery(2)
		confirm := rec.Probes[soleProbe(t, rec, "confirm")]
		if rec.Hi != 1 || confirm.Index != 1 || confirm.Verdict != "good" {
			t.Errorf("hi = %d, probes = %+v", rec.Hi, rec.Probes)
		}
		if len(s.inv.submitted()) != 0 || len(s.audits("change-ejected")) != 0 || len(rec.Culprits) != 0 {
			t.Error("a change was reverted or ejected")
		}
		assertEligibleUnchanged(t, s.rig, eligible)
		for _, req := range s.cands.requests() {
			if len(req.Excludes) > 0 {
				t.Errorf("a build without a change was asked for: %+v", req)
			}
		}
	})
}

func TestRecovery_SingleChangeIsReproducedBeforeBlame(t *testing.T) { // REC-2, P4
	t.Parallel()
	s := newScene(t, func(s *scene) {
		s.changes, s.issues = s.changes[2:], s.issues[2:]
		s.exclude = func(req union.CandidateRequest) (union.Candidate, error) {
			if !slices.Equal(req.Excludes, []string{sha(6)}) {
				return union.Candidate{}, errNoBuild
			}
			return union.Candidate{SHA: sha(4), ArtifactDigest: s.built[sha(4)]}, nil
		}
		s.anc.denyPair(sha(6), sha(4))
	})
	s.until(150, "the confirming probe is bad", func() bool {
		if !s.hasRecovery(2) {
			return false
		}
		rec := s.recovery(2)
		for _, i := range probesOfRole(rec, "confirm") {
			if rec.Probes[i].Verdict == "bad" {
				return true
			}
		}
		return false
	})
	for _, req := range s.cands.requests() {
		if len(req.Excludes) > 0 {
			t.Errorf("a build without the change was asked for before the failure was reproduced: %+v", req)
		}
	}
	if len(s.inv.submitted()) != 0 {
		t.Error("an inverse was submitted before the failure was reproduced")
	}
	s.untilRecovered()
	rec := s.recovery(2)
	if rec.Phase != "recovered" || rec.Method != "source-revision" || len(rec.Culprits) != 1 || rec.Culprits[0].Change.SHA != sha(6) {
		t.Fatalf("recovery = %+v", rec)
	}
	if len(rec.Probes) != 1 || rec.Probes[0].Role != "confirm" {
		t.Errorf("probes = %+v, want the confirming probe alone", rec.Probes)
	}
	if got := s.audits("change-ejected"); len(got) != 1 {
		t.Errorf("change-ejected audits = %+v", got)
	}
	assertReceiptCitesConfirmingProbe(t, s, s.changes[0], rec.Probes[0].Train)
}

func TestRecovery_ConfirmingProbeCountsTowardMaxProbes(t *testing.T) { // REC-1
	t.Parallel()
	r := newRigWith(t, rigOpts{cfg: func(c *union.Config) { c.MaxProbes = 3 }})
	a, b, c := r.newFeature("a", "featA"), r.newFeature("b", "featB"), r.newFeature("c", "prereq")
	for _, f := range []*feature{a, b, c} {
		r.pass(f, "run-"+f.key)
	}
	r.ci(failsWhen("featB"))
	r.startTrain()
	r.settled()
	if got := r.stopReason(); got != "probe-cap" {
		t.Fatalf("stop = %q, want probe-cap", got)
	}
	rec := r.recovery(1)
	if len(rec.Probes) != 3 || len(probesOfRole(rec, "confirm")) != 0 {
		t.Errorf("probes = %+v: the three search probes spent the cap", rec.Probes)
	}
	assertNothingEjected(t, r, rec, a, b, c)
}

func TestRecovery_ConfirmingProbeIsAFreshRun(t *testing.T) { // REC-1, REC-2
	t.Parallel()
	r, _, _, _ := threeFeatures(t)
	// The failure needs every switch, so the confirming probe has the failed train's own configuration.
	r.ci(func(j union.Job) candidate.Conclusion {
		if j.Gate.CheckID == "unit" && flagVariant(j, "featA") == "on" && flagVariant(j, "featB") == "on" && flagVariant(j, "prereq") == "on" {
			return candidate.ConclusionFailure
		}
		return candidate.ConclusionSuccess
	})
	r.startTrain()
	r.settled()
	rec := r.recovery(1)
	confirm := rec.Probes[soleProbe(t, rec, "confirm")]
	if confirm.Index != len(rec.Order) || confirm.Verdict != "bad" || confirm.Train == rec.Failed {
		t.Fatalf("confirming probe = %+v, want a train of its own at the full configuration", confirm)
	}
	failedKeys := map[string]bool{}
	for _, j := range r.jobsOf(rec.Failed) {
		failedKeys[j.Key] = true
	}
	jobs := r.jobsOf(confirm.Train)
	if len(failedKeys) == 0 || len(jobs) == 0 {
		t.Fatalf("%d jobs of the failed train and %d of the confirming probe", len(failedKeys), len(jobs))
	}
	for _, j := range jobs {
		if failedKeys[j.Key] || j.Train != confirm.Train {
			t.Errorf("job %s of the confirming probe repeats a key of the failed train", j.Key)
		}
	}
	// Every one of its jobs was dispatched, and its results were read for those jobs.
	read := map[string]bool{}
	r.results.mu.Lock()
	for _, j := range r.results.reads {
		read[j.Key] = true
	}
	r.results.mu.Unlock()
	for _, j := range jobs {
		if !read[j.Key] {
			t.Errorf("job %s was never read from CI", j.Key)
		}
	}
	if probe := r.train(seqOfTrain(t, confirm.Train)); probe.Kind != "probe" || len(probe.Jobs) == 0 {
		t.Errorf("the confirming probe = %+v", probe)
	}
}

func TestRecovery_ProbeFailingAnotherGateIsInconclusive(t *testing.T) { // REC-2, P4
	t.Parallel()
	s := newScene(t, nil)
	eligible := s.sched().LastEligible
	// C3, the head, fails unit; C2 fails only e2e.
	s.ci(func(j union.Job) candidate.Conclusion {
		switch {
		case j.Source == sha(6) && j.Gate.CheckID == "unit":
			return candidate.ConclusionFailure
		case j.Source == sha(5) && j.Gate.CheckID == "e2e":
			return candidate.ConclusionFailure
		}
		return candidate.ConclusionSuccess
	})
	s.untilStopped()
	if got := s.stopReason(); got != "probe-unrelated-failure" {
		t.Fatalf("stop = %q, want probe-unrelated-failure", got)
	}
	rec := s.recovery(2)
	if rec.Hi != 3 || len(rec.Culprits) != 0 || rec.Probes[len(rec.Probes)-1].Verdict != "inconclusive" {
		t.Errorf("recovery = %+v: Hi must stay and nothing be blamed", rec)
	}
	if len(s.inv.submitted()) != 0 || len(s.audits("change-ejected")) != 0 {
		t.Error("an inverse was asked for or a change ejected")
	}
	assertEligibleUnchanged(t, s.rig, eligible)
	for _, req := range s.cands.requests() {
		if len(req.Excludes) > 0 {
			t.Errorf("a build without a change was asked for: %+v", req)
		}
	}
}

func TestRecovery_SwitchedProbeFailingAnotherGateIsInconclusive(t *testing.T) { // REC-1, P4
	t.Parallel()
	r, a, b, c := threeFeatures(t)
	r.ci(func(j union.Job) candidate.Conclusion {
		switch {
		case j.Gate.CheckID == "unit" && flagVariant(j, "featB") == "on" && j.Train == trainID(r, 1):
			return candidate.ConclusionFailure
		case j.Gate.CheckID == "e2e" && j.Train == trainID(r, 3): // the first middle probe
			return candidate.ConclusionFailure
		}
		return candidate.ConclusionSuccess
	})
	r.startTrain()
	r.settled()
	if got := r.stopReason(); got != "probe-unrelated-failure" {
		t.Fatalf("stop = %q, want probe-unrelated-failure", got)
	}
	rec := r.recovery(1)
	if rec.Hi != 3 || rec.Lo != 0 || rec.Probes[len(rec.Probes)-1].Verdict != "inconclusive" {
		t.Errorf("recovery = %+v: Hi must stay", rec)
	}
	assertNothingEjected(t, r, rec, a, b, c)
}

func TestRecovery_ProbeVerdictTable(t *testing.T) { // REC-1, P4
	t.Parallel()
	for name, tc := range map[string]struct {
		unit, e2e candidate.Conclusion
		verdict   string
		stop      string
	}{
		"a search gate failing alone":                       {candidate.ConclusionFailure, candidate.ConclusionSuccess, "bad", "inconclusive-switches-off"},
		"a search gate and another gate failing":            {candidate.ConclusionFailure, candidate.ConclusionFailure, "bad", "inconclusive-switches-off"},
		"only another gate failing definitely":              {candidate.ConclusionSuccess, candidate.ConclusionFailure, "inconclusive", "probe-unrelated-failure"},
		"a search gate not definite and another definite":   {candidate.ConclusionNeutral, candidate.ConclusionFailure, "inconclusive", "probe-unrelated-failure"},
		"nothing definite":                                  {candidate.ConclusionNeutral, candidate.ConclusionSuccess, "inconclusive", "probe-inconclusive"},
		"a search gate not definite and the others passing": {candidate.ConclusionCancelled, candidate.ConclusionSuccess, "inconclusive", "probe-inconclusive"},
	} {
		t.Run(name, func(t *testing.T) {
			t.Parallel()
			r := newRig(t)
			a, b := r.newFeature("a", "featA"), r.newFeature("b", "featB")
			r.pass(a, "run-a")
			r.pass(b, "run-b")
			r.ci(func(j union.Job) candidate.Conclusion {
				switch {
				case j.Train == trainID(r, 1) && j.Gate.CheckID == "unit" && flagVariant(j, "featB") == "on":
					return candidate.ConclusionFailure
				case j.Train == trainID(r, 2) && j.Gate.CheckID == "unit":
					return tc.unit
				case j.Train == trainID(r, 2) && j.Gate.CheckID == "e2e":
					return tc.e2e
				}
				return candidate.ConclusionSuccess
			})
			r.startTrain()
			r.settled()
			rec := r.recovery(1)
			if len(rec.Probes) != 1 || rec.Probes[0].Verdict != tc.verdict {
				t.Errorf("probes = %+v, want the first %s", rec.Probes, tc.verdict)
			}
			if got := r.stopReason(); got != tc.stop {
				t.Errorf("stop = %q, want %q", got, tc.stop)
			}
			assertNothingEjected(t, r, rec, a, b)
		})
	}
}

func TestRecovery_ProbeMatchesGateKeyNotCheckName(t *testing.T) { // REC-1, SEC-11
	t.Parallel()
	r := newRig(t)
	other := contract.Obligation{Gate: contract.Gate{
		GateRef: contract.GateRef{ProducerID: "app-1", WorkflowID: "wf/other.yml", WorkflowRevision: sha(15), CheckID: "unit"}, Mandatory: true,
	}}
	r.pol.set(policyView(sha(10), sha(11), unionGate("unit", sha(12), true), other))
	a, b := r.newFeature("a", "featA"), r.newFeature("b", "featB")
	r.pass(a, "run-a")
	r.pass(b, "run-b")
	r.ci(func(j union.Job) candidate.Conclusion {
		switch {
		case j.Train == trainID(r, 1) && j.Gate.WorkflowID == "wf/ci.yml" && flagVariant(j, "featB") == "on":
			return candidate.ConclusionFailure
		case j.Train != trainID(r, 1) && j.Gate.WorkflowID == "wf/other.yml":
			// The same check ID in another workflow: not the gate that failed.
			return candidate.ConclusionFailure
		}
		return candidate.ConclusionSuccess
	})
	r.startTrain()
	r.settled()
	if got := r.stopReason(); got != "probe-unrelated-failure" {
		t.Fatalf("stop = %q, want probe-unrelated-failure", got)
	}
	assertNothingEjected(t, r, r.recovery(1), a, b)
}

// fourFeatures opens A, B, C and D (switches featA, featB, prereq, featD) and one more, E (featE), that has not passed.
func fourFeatures(t *testing.T) (r *rig, feats []*feature, e *feature) {
	t.Helper()
	r = newRig(t)
	r.flags["featD"], r.flags["featE"] = offBool, offBool
	r.trees.set(sha(3), mkTree(t, r.flags))
	for _, k := range []struct{ name, key string }{{"a", "featA"}, {"b", "featB"}, {"c", "prereq"}, {"d", "featD"}} {
		f := r.newFeature(k.name, k.key)
		r.pass(f, "run-"+k.name)
		feats = append(feats, f)
	}
	e = r.newFeature("e", "featE")
	return r, feats, e
}

func TestRecovery_InteractionEjectsWithHonestReason(t *testing.T) { // REC-1, P4
	t.Parallel()
	r, feats, e := fourFeatures(t)
	a, b, c, d := feats[0], feats[1], feats[2], feats[3]
	// The failure needs A and B both on: B is the first prefix that completes it.
	r.ci(func(j union.Job) candidate.Conclusion {
		if j.Gate.CheckID == "unit" && flagVariant(j, "featA") == "on" && flagVariant(j, "featB") == "on" {
			return candidate.ConclusionFailure
		}
		return candidate.ConclusionSuccess
	})
	r.startTrain()
	r.settled()
	rec := r.recovery(1)
	if rec.Phase != "recovered" || r.stopReason() != "" {
		t.Fatalf("recovery = %+v, stop = %q: the line must not stop", rec, r.stopReason())
	}
	solo := rec.Probes[soleProbe(t, rec, "solo")]
	if solo.Verdict != "good" || !slices.Equal(solo.Switches, []string{"featB"}) || solo.Index != rec.Hi {
		t.Errorf("solo probe = %+v, want B alone, good", solo)
	}
	if len(rec.Culprits) != 1 || rec.Culprits[0].Node != b.issue.NodeID || rec.Culprits[0].Reason != "culprit-with-earlier" {
		t.Fatalf("culprits = %+v, want B with earlier", rec.Culprits)
	}
	if got := r.audits("feature-ejected"); len(got) != 1 || got[0].Attrs["reason"] != "culprit-with-earlier" {
		t.Errorf("feature-ejected audits = %+v", got)
	}
	cs := r.comments(b)
	if body := cs[len(cs)-1].Body; !strings.Contains(body, "- isolation: with only the switch and what it needs on, train `"+solo.Train+"`") ||
		!strings.Contains(body, "the failure needs earlier features too") {
		t.Errorf("the receipt lacks the isolation line:\n%s", body)
	}
	repl := r.train(r.sched().Seq)
	if repl.Kind != "replacement" || repl.State != "qualified" || !slices.Equal(repl.Ejects, []string{b.issue.NodeID}) {
		t.Fatalf("replacement = %+v", repl)
	}
	assertQualifiedNotParked := func(when string) {
		t.Helper()
		for _, f := range []*feature{a, c, d} {
			if q, err := r.svc.SwitchQualification(t.Context(), r.repo, f.issue.NodeID); err != nil || q.Status != "union-qualified" {
				t.Errorf("%s %s = %+v, %v", f.key, when, q, err)
			}
			if got := r.labels(f); !slices.Equal(got, []string{"lightsout:union-qualified"}) {
				t.Errorf("%s %s labels = %v", f.key, when, got)
			}
		}
	}
	assertQualifiedNotParked("after the replacement")
	// One more train, on a new candidate.
	r.cands.set(union.Candidate{SHA: sha(4), ArtifactDigest: digest(2)}, nil)
	r.trees.set(sha(4), mkTree(t, r.flags))
	r.ci(allSuccess)
	r.pass(e, "run-e")
	r.clock.Advance(3 * time.Hour)
	r.startTrain()
	if v := r.finishTrain(); v.State != "qualified" {
		t.Fatalf("the next train = %s (%s)", v.State, v.Reason)
	}
	assertQualifiedNotParked("after the next train")
}

func TestRecovery_CulpritFailingAloneIsEjected(t *testing.T) { // REC-1
	t.Parallel()
	r, _, b, _ := threeFeatures(t)
	r.ci(failsWhen("featB"))
	r.startTrain()
	r.settled()
	rec := r.recovery(1)
	solo := rec.Probes[soleProbe(t, rec, "solo")]
	if solo.Verdict != "bad" || rec.Phase != "recovered" {
		t.Errorf("solo probe = %+v, phase %s: want B bad alone", solo, rec.Phase)
	}
	if len(rec.Culprits) != 1 || rec.Culprits[0].Node != b.issue.NodeID || rec.Culprits[0].Reason != "culprit" {
		t.Errorf("culprits = %+v, want B as the culprit", rec.Culprits)
	}
	confirm := rec.Probes[soleProbe(t, rec, "confirm")]
	if confirm.Verdict != "bad" {
		t.Fatalf("confirming probe = %+v, want bad", confirm)
	}
	cs := r.comments(b)
	body := cs[len(cs)-1].Body
	for _, want := range []string{"- culprit probe: train `" + confirm.Train + "`", "the probe's failing manifest and checks", "unit"} {
		if !strings.Contains(body, want) {
			t.Errorf("the receipt lacks %q:\n%s", want, body)
		}
	}
	if strings.Contains(body, "none recorded") {
		t.Errorf("the receipt records no culprit probe:\n%s", body)
	}
	if strings.Contains(body, "isolation:") {
		t.Errorf("the receipt has an isolation line:\n%s", body)
	}
}

// proposeAll queues a proposal of the features, all on.
func (r *rig) proposeAll(feats []*feature, deps ...candidate.Dependency) {
	r.t.Helper()
	r.proposeWith("pilot", feats, nil, deps...)
}

// proposeWith is [rig.proposeAll] with more values, the prerequisites a dependency needs.
func (r *rig) proposeWith(ref string, feats []*feature, extra map[string]string, deps ...candidate.Dependency) {
	r.t.Helper()
	var members []union.FeatureRef
	values := maps.Clone(extra)
	if values == nil {
		values = map[string]string{}
	}
	for _, f := range feats {
		members = append(members, union.FeatureRef{Node: f.issue.NodeID, Number: f.issue.Number})
		values[f.key] = "on"
	}
	if err := r.svc.Propose(r.t.Context(), r.repo, union.ProposalRequest{Ref: ref, Members: members, Values: values, Dependencies: deps}); err != nil {
		r.t.Fatal(err)
	}
}

func TestRecovery_RefusedSoloDoesNotStop(t *testing.T) { // REC-1, REC-4
	t.Parallel()
	r := newRig(t)
	r.flags["other"] = onBool // no feature owns it: it may only be set off, or stay at its untargeted default (PIP-5, SEC-11)
	r.trees.set(sha(3), mkTree(t, r.flags))
	a, b := r.newFeature("a", "featA"), r.newFeature("b", "featB")
	r.pass(a, "run-a")
	r.pass(b, "run-b")
	// B needs the plain switch "other" off, and "other" off needs A: a chain through a switch no feature owns, which the
	// order cannot see. A solo probe of B keeps "other" off and A off, and the candidate refuses that.
	r.proposeWith("pilot", []*feature{a, b}, map[string]string{"other": "off"},
		candidate.Dependency{Switch: "featB", When: "on", Requires: "other", Is: "off"},
		candidate.Dependency{Switch: "other", When: "off", Requires: "featA", Is: "on"})
	r.ci(func(j union.Job) candidate.Conclusion {
		if j.Gate.CheckID == "unit" && flagVariant(j, "featA") == "on" && flagVariant(j, "featB") == "on" {
			return candidate.ConclusionFailure
		}
		return candidate.ConclusionSuccess
	})
	r.startTrain()
	r.settled()
	rec := r.recovery(1)
	if rec.Phase != "recovered" || r.stopReason() != "" {
		t.Fatalf("recovery = %+v, stop = %q: a refused solo probe must not stop the line", rec, r.stopReason())
	}
	solo := rec.Probes[soleProbe(t, rec, "solo")]
	if solo.Verdict != "refused" || solo.Train != "" {
		t.Errorf("solo probe = %+v, want refused with no train", solo)
	}
	if len(rec.Culprits) != 1 || rec.Culprits[0].Node != b.issue.NodeID || rec.Culprits[0].Reason != "culprit-unisolated" {
		t.Errorf("culprits = %+v, want B unisolated", rec.Culprits)
	}
	if got := r.audits("feature-ejected"); len(got) != 1 || got[0].Attrs["reason"] != "culprit-unisolated" {
		t.Errorf("feature-ejected audits = %+v", got)
	}
	cs := r.comments(b)
	if body := cs[len(cs)-1].Body; !strings.Contains(body, "isolation: the candidate refused the isolated configuration") || strings.Contains(body, "passed") {
		t.Errorf("the receipt lacks the refusal line, or says a train passed:\n%s", body)
	}
}

func TestRecovery_SoloProbeKeepsWhatTheCulpritNeeds(t *testing.T) { // REC-1
	t.Parallel()
	setup := func(t *testing.T, deps ...candidate.Dependency) (*rig, []*feature) {
		t.Helper()
		r := newRig(t)
		a, b, c := r.newFeature("a", "featA"), r.newFeature("b", "featB"), r.newFeature("c", "prereq")
		for _, f := range []*feature{a, b, c} {
			r.pass(f, "run-"+f.key)
		}
		r.proposeAll([]*feature{a, b, c}, deps...)
		return r, []*feature{a, b, c}
	}
	// The features order by node: prereq, featA, featB.
	t.Run("a feature the culprit needs is on in the solo probe", func(t *testing.T) {
		t.Parallel()
		r, feats := setup(t, candidate.Dependency{Switch: "featB", When: "on", Requires: "featA", Is: "on"})
		// B needs A, and the failure needs prereq too: the solo probe has B and A on and prereq off.
		r.ci(func(j union.Job) candidate.Conclusion {
			if j.Gate.CheckID == "unit" && flagVariant(j, "featB") == "on" && flagVariant(j, "prereq") == "on" {
				return candidate.ConclusionFailure
			}
			return candidate.ConclusionSuccess
		})
		r.startTrain()
		r.settled()
		rec := r.recovery(1)
		if rec.Phase != "recovered" || r.stopReason() != "" {
			t.Fatalf("recovery = %+v, stop = %q", rec, r.stopReason())
		}
		solo := rec.Probes[soleProbe(t, rec, "solo")]
		if solo.Verdict != "good" || !slices.Equal(solo.Switches, []string{"featA", "featB"}) {
			t.Errorf("solo probe = %+v, want A and B on, good", solo)
		}
		jobs := r.jobsOf(solo.Train)
		if len(jobs) == 0 {
			t.Fatal("the solo probe dispatched nothing")
		}
		for _, j := range jobs {
			if flagVariant(j, "prereq") == "on" || flagVariant(j, "featA") != "on" || flagVariant(j, "featB") != "on" {
				t.Errorf("the solo probe dispatched %+v", j.Flags)
			}
		}
		if len(rec.Culprits) == 0 || rec.Culprits[0].Node != feats[1].issue.NodeID || rec.Culprits[0].Reason != "culprit-with-earlier" {
			t.Errorf("culprits = %+v", rec.Culprits)
		}
	})
	t.Run("ancestors that fill the prefix need no solo probe", func(t *testing.T) {
		t.Parallel()
		r, feats := setup(t,
			candidate.Dependency{Switch: "featB", When: "on", Requires: "prereq", Is: "on"},
			candidate.Dependency{Switch: "featB", When: "on", Requires: "featA", Is: "on"})
		r.ci(failsWhen("featB"))
		r.startTrain()
		r.settled()
		rec := r.recovery(1)
		if len(probesOfRole(rec, "solo")) != 0 || rec.Phase != "recovered" {
			t.Fatalf("recovery = %+v: the prefix is the culprit's own needs, so nothing is isolated", rec)
		}
		if len(rec.Culprits) != 1 || rec.Culprits[0].Node != feats[1].issue.NodeID || rec.Culprits[0].Reason != "culprit" {
			t.Errorf("culprits = %+v, want B as the culprit", rec.Culprits)
		}
	})
}

func TestRecovery_OffSideDependencyOrdersProbes(t *testing.T) { // REC-1
	t.Parallel()
	run := func(t *testing.T, deps ...candidate.Dependency) (*rig, *feature, *feature) {
		t.Helper()
		r := newRig(t)
		a, b := r.newFeature("a", "featA"), r.newFeature("b", "featB")
		r.pass(a, "run-a")
		r.pass(b, "run-b")
		r.proposeAll([]*feature{a, b}, deps...)
		r.ci(failsWhen("featA"))
		r.startTrain()
		r.settled()
		return r, a, b
	}
	// Without the dependency the node order puts A first.
	r, a, b := run(t)
	if rec := r.recovery(1); !slices.Equal(rec.Order, []string{a.issue.NodeID, b.issue.NodeID}) {
		t.Fatalf("order without the dependency = %v, want A then B", rec.Order)
	}
	// "B off requires A off": A on with B off is forbidden, so B comes first.
	r, a, b = run(t, candidate.Dependency{Switch: "featB", When: "off", Requires: "featA", Is: "off"})
	rec := r.recovery(1)
	if !slices.Equal(rec.Order, []string{b.issue.NodeID, a.issue.NodeID}) {
		t.Fatalf("order = %v, want B before A", rec.Order)
	}
	if r.stopReason() != "" || rec.Phase != "recovered" || len(rec.Culprits) == 0 || rec.Culprits[0].Node != a.issue.NodeID {
		t.Errorf("recovery = %+v, stop = %q: no probe may be rejected", rec, r.stopReason())
	}
	for _, seq := range r.seqsOfKind("probe") {
		if r.train(seq).State == "aborted" {
			t.Errorf("probe %d aborted", seq)
		}
	}
}

func TestRecovery_OffSideCulpritEjectsItsDependent(t *testing.T) { // REC-1
	t.Parallel()
	r := newRig(t)
	x, y := r.newFeature("x", "featA"), r.newFeature("y", "featB")
	r.pass(x, "run-x")
	r.pass(y, "run-y")
	// X off requires Y off: a replacement without X cannot keep Y.
	r.proposeAll([]*feature{x, y}, candidate.Dependency{Switch: "featA", When: "off", Requires: "featB", Is: "off"})
	r.ci(failsWhen("featA"))
	r.startTrain()
	r.settled()
	if got := r.stopReason(); got != "" {
		t.Fatalf("stop = %q: the replacement must qualify", got)
	}
	rec := r.recovery(1)
	reasons := map[string]string{}
	for _, c := range rec.Culprits {
		reasons[c.Node] = c.Reason
	}
	if rec.Phase != "recovered" || reasons[x.issue.NodeID] != "culprit" || reasons[y.issue.NodeID] != "depends-on-ejected" || len(reasons) != 2 {
		t.Fatalf("recovery = %+v, culprits %v: want X the culprit and Y depending on it", rec, reasons)
	}
	if repl := r.train(r.sched().Seq); repl.Kind != "replacement" || repl.State != "qualified" {
		t.Errorf("replacement = %+v", repl)
	}
}

func TestRecovery_FlipTogetherPairIsDependencyCycle(t *testing.T) { // REC-1
	t.Parallel()
	r := newRig(t)
	x, y := r.newFeature("x", "featA"), r.newFeature("y", "featB")
	r.pass(x, "run-x")
	r.pass(y, "run-y")
	// X on needs Y on, and X off needs Y off: neither can come first, and the pair is not grouped.
	r.proposeAll([]*feature{x, y},
		candidate.Dependency{Switch: "featA", When: "on", Requires: "featB", Is: "on"},
		candidate.Dependency{Switch: "featA", When: "off", Requires: "featB", Is: "off"})
	r.ci(failsWhen("featB"))
	r.startTrain()
	r.settled()
	if got := r.stopReason(); got != "dependency-cycle" {
		t.Fatalf("stop = %q, want dependency-cycle", got)
	}
	assertNothingEjected(t, r, r.recovery(1), x, y)
}

func TestRecovery_UnflaggedPrechecksSpendNoProbe(t *testing.T) { // REC-2
	t.Parallel()
	for name, tc := range map[string]struct {
		mut  func(s *scene)
		stop string
		// probes are the search probes the stop followed: a stop before the search spends none.
		probes int
	}{
		"an unattributed culprit": {func(s *scene) { s.changes[1].Number, s.changes[1].Node = 0, "" }, "unattributed-change", 2},
		"a flagged culprit":       {func(s *scene) { s.changes[1].Flagged = true }, "flagged-change-fails-release-defaults", 2},
		// The culprit's commit is not in the failed candidate, or the base already has it.
		"a culprit not in the failed candidate": {func(s *scene) { s.anc.denyPair(sha(5), sha(6)) }, "changes-inconsistent", 0},
		"a culprit already in the base":         {func(s *scene) { s.anc.allowPair(sha(5), sha(3)) }, "changes-inconsistent", 2},
	} {
		t.Run(name, func(t *testing.T) {
			t.Parallel()
			s := newScene(t, tc.mut)
			s.untilStopped()
			if got := s.stopReason(); got != tc.stop {
				t.Fatalf("stop = %q, want %q", got, tc.stop)
			}
			rec := s.recovery(2)
			if len(probesOfRole(rec, "confirm")) != 0 || len(rec.Probes) != tc.probes {
				t.Errorf("probes = %+v, want %d search probes and no confirming probe", rec.Probes, tc.probes)
			}
		})
	}
}

// assertAuditAttrs checks the audit carries the wanted attributes, and has inverse_pr only when one is wanted.
func assertAuditAttrs(t *testing.T, got, want map[string]string) {
	t.Helper()
	for k, v := range want {
		if got[k] != v {
			t.Errorf("audit attr %s = %q, want %q", k, got[k], v)
		}
	}
	if _, ok := got["inverse_pr"]; ok != (want != nil) {
		t.Errorf("audit has inverse_pr = %v, want %v", ok, want != nil)
	}
}

func TestRecovery_UnprovedChangeEjectionIsRecordedHonestly(t *testing.T) { // REC-2, P4
	t.Parallel()
	for name, tc := range map[string]struct {
		setup func(s *scene)
		flip  func(s *scene)
		attrs map[string]string // attributes the change-ejection-unproved audit must carry; nil means no inverse_pr
	}{
		"source-revision": {
			setup: func(s *scene) { s.withoutC2() },
			// The replacement's build now contains the culprit: nothing shows it is out.
			flip: func(s *scene) { s.anc.allowPair(sha(5), sha(4)) },
		},
		"inverse": {
			setup: func(s *scene) { s.mergeBuild(); s.mergedStatus() },
			// The merge is no longer in the replacement's build.
			flip:  func(s *scene) { s.anc.denyPair(sha(9), sha(9)) },
			attrs: map[string]string{"inverse_pr": "77", "merge_sha": sha(9), "verify_run": "verify-1"},
		},
	} {
		t.Run(name, func(t *testing.T) {
			t.Parallel()
			s := newScene(t, nil)
			tc.setup(s)
			s.until(150, "the replacement runs", func() bool {
				x := s.sched()
				return x.Current != "" && s.train(x.Seq).Kind == "replacement"
			})
			tc.flip(s)
			s.untilRecovered()
			rec := s.recovery(2)
			if rec.Phase != "recovered" || rec.Outcome != "recovered-unproved" {
				t.Fatalf("recovery = %+v, want recovered-unproved", rec)
			}
			got := s.audits("change-ejection-unproved")
			if len(got) != 1 || got[0].Attrs["number"] != strconv.Itoa(s.culprit().Number) {
				t.Fatalf("change-ejection-unproved audits = %+v", got)
			}
			assertAuditAttrs(t, got[0].Attrs, tc.attrs)
			if len(s.audits("change-ejected")) != 0 {
				t.Error("the change was audited as ejected")
			}
			cs, _ := s.fg.ListComments(t.Context(), s.repo, s.culprit().Number)
			is, _ := s.fg.GetIssue(t.Context(), s.repo, s.culprit().Number)
			if len(cs) != 0 || slices.Contains(is.Labels, "lightsout:union-ejected") {
				t.Errorf("the change was answered: comments %+v, labels %v", cs, is.Labels)
			}
			x := s.sched()
			if len(x.Owed) != 0 || x.LastEligible == nil || x.LastEligible.Seq != x.Seq || s.train(x.Seq).Kind != "replacement" {
				t.Errorf("schedule = %+v: nothing is owed and the replacement is the last eligible train", x)
			}
		})
	}
}

func TestUpgrade_RecoveryRowWithoutSearchGatesFailsClosed(t *testing.T) { // REC-1, REC-2
	t.Parallel()
	r, a, b, c := threeFeatures(t)
	r.ci(failsWhen("featB"))
	r.startTrain()
	r.until(60, "the recovery began", func() bool { return r.hasRecovery(1) })
	// A row written before the search gates existed has none.
	id := "rec:" + repoHex(r.repo) + ":1"
	var m map[string]json.RawMessage
	if err := json.Unmarshal(r.rowBytes(id), &m); err != nil {
		t.Fatal(err)
	}
	if _, ok := m["search_gates"]; !ok {
		t.Fatal("the recovery row has no search_gates to remove")
	}
	delete(m, "search_gates")
	raw, err := json.Marshal(m)
	if err != nil {
		t.Fatal(err)
	}
	r.rawPut(id, raw)
	r.settled()
	if got := r.stopReason(); got != "probe-unrelated-failure" {
		t.Fatalf("stop = %q, want a failing probe to stop the line", got)
	}
	assertNothingEjected(t, r, r.recovery(1), a, b, c)
}

// assertEligibleUnchanged checks the last eligible train of the schedule is what it was before the failure (REC-4).
func assertEligibleUnchanged(t *testing.T, r *rig, before *struct {
	Train string `json:"train"`
	Seq   int    `json:"seq"`
	Exact string `json:"exact"`
},
) {
	t.Helper()
	if diff := cmp.Diff(before, r.sched().LastEligible); diff != "" {
		t.Errorf("the last eligible train moved (-before +after):\n%s", diff)
	}
}

// assertReceiptCitesConfirmingProbe checks the receipt and the audit of the ejected change cite the confirming probe, with
// the check it failed (REC-2).
func assertReceiptCitesConfirmingProbe(t *testing.T, s *scene, change union.Change, probe string) {
	t.Helper()
	got := s.audits("change-ejected")
	if len(got) != 1 || got[0].Attrs["probe"] != probe {
		t.Errorf("change-ejected audits = %+v, want probe %q", got, probe)
	}
	cs, err := s.fg.ListComments(t.Context(), s.repo, change.Number)
	if err != nil || len(cs) != 1 {
		t.Fatalf("receipts on the change = %+v, %v", cs, err)
	}
	body := cs[0].Body
	if !strings.Contains(body, "- confirming probe: train `"+probe+"`") || !strings.Contains(body, "the probe's failing manifest and checks") || !strings.Contains(body, "unit") {
		t.Errorf("the receipt does not cite the confirming probe %s and its failing check:\n%s", probe, body)
	}
}

// plantProbe leaves the recovery row as if the probe with the role had ended with the verdict and no train were running:
// the state a re-read finds after it, written by hand (REC-1, REC-2).
func plantProbe(r *rig, seq int, role, verdict string) {
	r.t.Helper()
	found := false
	r.tamper("rec:"+repoHex(r.repo)+":"+strconv.Itoa(seq), func(o jsonObject) {
		probes, _ := o.m["probes"].([]any)
		for _, p := range probes {
			if pm, ok := p.(map[string]any); ok && pm["role"] == role {
				pm["verdict"], found = verdict, true
			}
		}
		delete(o.m, "current")
	})
	if !found {
		r.t.Fatalf("recovery %d has no %s probe to plant", seq, role)
	}
	r.tamper("sched:"+repoHex(r.repo), func(o jsonObject) { o.set("current", "") })
}

func TestRecovery_SwitchedBlameNeedsABadConfirmingProbe(t *testing.T) { // REC-1, P4
	t.Parallel()
	for _, verdict := range []string{"pending", "good", "inconclusive"} {
		t.Run(verdict, func(t *testing.T) {
			t.Parallel()
			r, a, b, c := threeFeatures(t)
			r.ci(failsWhen("featB"))
			r.startTrain()
			r.until(80, "the confirming probe starts", func() bool {
				return r.hasRecovery(1) && len(probesOfRole(r.recovery(1), "confirm")) == 1
			})
			eligible := r.sched().LastEligible
			plantProbe(r, 1, "confirm", verdict)
			r.until(20, "the line stops", func() bool { return r.sched().Stop != nil })
			if got := r.stopReason(); got != "recovery-row-damaged" {
				t.Fatalf("stop = %q, want recovery-row-damaged", got)
			}
			assertNothingEjected(t, r, r.recovery(1), a, b, c)
			assertEligibleUnchanged(t, r, eligible)
			if len(r.seqsOfKind("replacement")) != 0 {
				t.Error("a replacement was started")
			}
		})
	}
}

func TestRecovery_UnflaggedBlameNeedsABadConfirmingProbe(t *testing.T) { // REC-2, P4
	t.Parallel()
	for _, verdict := range []string{"pending", "good", "inconclusive"} {
		t.Run(verdict, func(t *testing.T) {
			t.Parallel()
			s := newScene(t, nil)
			s.until(150, "the confirming probe starts", func() bool {
				return s.hasRecovery(2) && len(probesOfRole(s.recovery(2), "confirm")) == 1
			})
			eligible := s.sched().LastEligible
			plantProbe(s.rig, 2, "confirm", verdict)
			s.untilStopped()
			if got := s.stopReason(); got != "recovery-row-damaged" {
				t.Fatalf("stop = %q, want recovery-row-damaged", got)
			}
			assertNothingEjected(t, s.rig, s.recovery(2))
			assertEligibleUnchanged(t, s.rig, eligible)
			if len(s.inv.submitted()) != 0 {
				t.Error("an inverse was submitted")
			}
			for _, req := range s.cands.requests() {
				if len(req.Excludes) > 0 {
					t.Errorf("a source revision was asked for: %+v", req)
				}
			}
		})
	}
}

func TestRecovery_BadConfirmWithPendingSoloEjectsNothing(t *testing.T) { // REC-1, P4
	t.Parallel()
	r, feats, _ := fourFeatures(t)
	r.ci(func(j union.Job) candidate.Conclusion {
		if j.Gate.CheckID == "unit" && flagVariant(j, "featA") == "on" && flagVariant(j, "featB") == "on" {
			return candidate.ConclusionFailure
		}
		return candidate.ConclusionSuccess
	})
	r.startTrain()
	r.until(120, "the solo probe starts", func() bool {
		return r.hasRecovery(1) && len(probesOfRole(r.recovery(1), "solo")) == 1
	})
	eligible := r.sched().LastEligible
	plantProbe(r, 1, "solo", "pending")
	r.until(20, "the line stops", func() bool { return r.sched().Stop != nil })
	if got := r.stopReason(); got != "recovery-row-damaged" {
		t.Fatalf("stop = %q, want recovery-row-damaged", got)
	}
	rec := r.recovery(1)
	if confirm := rec.Probes[soleProbe(t, rec, "confirm")]; confirm.Verdict != "bad" {
		t.Errorf("confirming probe = %+v, want bad", confirm)
	}
	assertNothingEjected(t, r, rec, feats...)
	assertEligibleUnchanged(t, r, eligible)
}

func TestRecovery_ProbeMatchesGateKeyNotProducer(t *testing.T) { // SEC-11, P4
	t.Parallel()
	policy := func(r *rig) {
		r.pol.set(policyView(sha(10), sha(11), unionGate("unit", sha(12), true), unionGateBy("app-2", "unit", sha(15), true)))
	}
	t.Run("switched", func(t *testing.T) {
		t.Parallel()
		r := newRig(t)
		policy(r)
		a, b := r.newFeature("a", "featA"), r.newFeature("b", "featB")
		r.pass(a, "run-a")
		r.pass(b, "run-b")
		r.ci(func(j union.Job) candidate.Conclusion {
			switch {
			case j.Train == trainID(r, 1) && j.Gate.ProducerID == "app-1" && flagVariant(j, "featB") == "on":
				return candidate.ConclusionFailure
			case j.Train != trainID(r, 1) && j.Gate.ProducerID == "app-2":
				// The same workflow and check by another producer: not the gate that failed.
				return candidate.ConclusionFailure
			}
			return candidate.ConclusionSuccess
		})
		r.startTrain()
		r.settled()
		if got := r.stopReason(); got != "probe-unrelated-failure" {
			t.Fatalf("stop = %q, want probe-unrelated-failure", got)
		}
		assertNothingEjected(t, r, r.recovery(1), a, b)
		assertPromotionBlocked(t, r, a, b)
	})
	t.Run("unflagged", func(t *testing.T) {
		t.Parallel()
		s := newScene(t, func(s *scene) {
			s.pol.set(policyView(sha(10), sha(11), unionGate("unit", sha(12), true), unionGateBy("app-2", "unit", sha(15), true)))
		})
		eligible := s.sched().LastEligible
		s.ci(func(j union.Job) candidate.Conclusion {
			switch {
			case j.Source == sha(6) && j.Gate.ProducerID == "app-1" && j.Gate.CheckID == "unit":
				return candidate.ConclusionFailure
			case j.Source == sha(5) && j.Gate.ProducerID == "app-2":
				return candidate.ConclusionFailure
			}
			return candidate.ConclusionSuccess
		})
		s.untilStopped()
		if got := s.stopReason(); got != "probe-unrelated-failure" {
			t.Fatalf("stop = %q, want probe-unrelated-failure", got)
		}
		assertNothingEjected(t, s.rig, s.recovery(2))
		assertEligibleUnchanged(t, s.rig, eligible)
		if len(s.inv.submitted()) != 0 {
			t.Error("an inverse was submitted")
		}
		for _, req := range s.cands.requests() {
			if len(req.Excludes) > 0 {
				t.Errorf("a build without a change was asked for: %+v", req)
			}
		}
	})
}

// soloCapCase is a failure that needs A and B on, so that the culprit B has the earlier A it does not need.
type soloCapCase struct {
	maxProbes int
	ci        func(trainOne string) func(union.Job) candidate.Conclusion
	stop      string
}

func soloCapCases() map[string]soloCapCase {
	needsAB := func(j union.Job) bool { return flagVariant(j, "featA") == "on" && flagVariant(j, "featB") == "on" }
	soloB := func(j union.Job) bool { return flagVariant(j, "featB") == "on" && flagVariant(j, "featA") == "off" }
	return map[string]soloCapCase{
		"the solo probe fails only an unrelated gate": {0, func(first string) func(union.Job) candidate.Conclusion {
			return func(j union.Job) candidate.Conclusion {
				switch {
				case j.Gate.CheckID == "unit" && needsAB(j):
					return candidate.ConclusionFailure
				case j.Gate.CheckID == "e2e" && soloB(j) && j.Train != first:
					return candidate.ConclusionFailure
				}
				return candidate.ConclusionSuccess
			}
		}, "probe-unrelated-failure"},
		"the solo probe is inconclusive": {0, func(string) func(union.Job) candidate.Conclusion {
			return func(j union.Job) candidate.Conclusion {
				switch {
				case j.Gate.CheckID == "unit" && needsAB(j):
					return candidate.ConclusionFailure
				case j.Gate.CheckID == "unit" && soloB(j):
					return candidate.ConclusionNeutral
				}
				return candidate.ConclusionSuccess
			}
		}, "probe-inconclusive"},
		"the search and the confirmation spend the cap": {4, func(string) func(union.Job) candidate.Conclusion {
			return func(j union.Job) candidate.Conclusion {
				if j.Gate.CheckID == "unit" && needsAB(j) {
					return candidate.ConclusionFailure
				}
				return candidate.ConclusionSuccess
			}
		}, "probe-cap"},
	}
}

func TestRecovery_SoloAndCapStopsEjectNothing(t *testing.T) { // REC-1, REC-4, P4
	t.Parallel()
	for name, tc := range soloCapCases() {
		t.Run(name, func(t *testing.T) {
			t.Parallel()
			r := newRigWith(t, rigOpts{cfg: func(c *union.Config) {
				if tc.maxProbes > 0 {
					c.MaxProbes = tc.maxProbes
				}
			}})
			r.flags["featD"], r.flags["featE"] = offBool, offBool
			r.trees.set(sha(3), mkTree(t, r.flags))
			var feats []*feature
			for _, k := range []struct{ name, key string }{{"a", "featA"}, {"b", "featB"}, {"c", "prereq"}, {"d", "featD"}} {
				f := r.newFeature(k.name, k.key)
				r.pass(f, "run-"+k.name)
				feats = append(feats, f)
			}
			r.ci(tc.ci(trainID(r, 1)))
			r.startTrain()
			r.settled()
			if got := r.stopReason(); got != tc.stop {
				t.Fatalf("stop = %q, want %q", got, tc.stop)
			}
			rec := r.recovery(1)
			assertNothingEjected(t, r, rec, feats...)
			assertPromotionBlocked(t, r, feats...)
			if tc.stop == "probe-cap" && (len(probesOfRole(rec, "solo")) != 0 || len(probesOfRole(rec, "confirm")) != 1 || len(rec.Probes) != tc.maxProbes) {
				t.Errorf("probes = %+v: the search and the confirmation should spend the cap of %d before the solo probe", rec.Probes, tc.maxProbes)
			}
		})
	}
}

func TestRecovery_UnflaggedConfirmNeedsThePinnedBuild(t *testing.T) { // REC-2
	t.Parallel()
	s := newScene(t, nil)
	eligible := s.sched().LastEligible
	// The search ends at C2, whose build was available for its search probe: it is gone when the confirmation asks.
	s.until(150, "the search converged", func() bool {
		if !s.hasRecovery(2) {
			return false
		}
		rec := s.recovery(2)
		return rec.Hi-rec.Lo <= 1 && len(probesOfRole(rec, "confirm")) == 0 && rec.Hi < len(rec.Changes)
	})
	delete(s.built, sha(5))
	s.untilStopped()
	if got := s.stopReason(); got != "probe-artifact-missing" {
		t.Fatalf("stop = %q, want probe-artifact-missing", got)
	}
	assertNothingEjected(t, s.rig, s.recovery(2))
	assertEligibleUnchanged(t, s.rig, eligible)
	if len(s.inv.submitted()) != 0 || len(probesOfRole(s.recovery(2), "confirm")) != 0 {
		t.Error("an inverse was submitted or a confirming probe started")
	}
}

// secondRunNeutral wraps a CI function so that the second distinct train to run the same configuration (by sig) gets a
// neutral unit result: the confirming probe repeats the search probe's configuration, so it is the second to do so.
type secondRunNeutral struct {
	mu    sync.Mutex
	first map[string]string
}

func (n *secondRunNeutral) wrap(sig func(union.Job) (string, bool), inner func(union.Job) candidate.Conclusion) func(union.Job) candidate.Conclusion {
	return func(j union.Job) candidate.Conclusion {
		if k, ok := sig(j); ok && j.Gate.CheckID == "unit" {
			n.mu.Lock()
			if n.first == nil {
				n.first = map[string]string{}
			}
			first, seen := n.first[k]
			if !seen {
				n.first[k] = j.Train
			}
			n.mu.Unlock()
			if seen && first != j.Train {
				return candidate.ConclusionNeutral
			}
		}
		return inner(j)
	}
}

func TestRecovery_InconclusiveConfirmingProbeEjectsNothing_Switched(t *testing.T) { // REC-1, P4
	t.Parallel()
	r, a, b, c := threeFeatures(t)
	// Culprit B is last in the order, so the search ends at the failed train's own configuration and the confirming probe
	// is that configuration run again, on a later train.
	r.ci(func(j union.Job) candidate.Conclusion {
		switch {
		case j.Gate.CheckID != "unit" || flagVariant(j, "featB") != "on":
			return candidate.ConclusionSuccess
		case j.Train == trainID(r, 1):
			return candidate.ConclusionFailure
		}
		return candidate.ConclusionNeutral
	})
	r.startTrain()
	r.settled()
	if got := r.stopReason(); got != "probe-inconclusive" {
		t.Fatalf("stop = %q, want probe-inconclusive", got)
	}
	rec := r.recovery(1)
	confirm := rec.Probes[soleProbe(t, rec, "confirm")]
	if confirm.Verdict != "inconclusive" {
		t.Errorf("confirming probe = %+v, want inconclusive", confirm)
	}
	if len(rec.Culprits) != 0 {
		t.Errorf("culprits = %+v, want none", rec.Culprits)
	}
	assertNothingEjected(t, r, rec, a, b, c)
	assertPromotionBlocked(t, r, a, b, c)
}

func TestRecovery_InconclusiveConfirmingProbeEjectsNothing_Unflagged(t *testing.T) { // REC-1, P4
	t.Parallel()
	s := newScene(t, nil)
	var n secondRunNeutral
	s.ci(n.wrap(func(j union.Job) (string, bool) {
		return j.Source, s.bad[j.Source] && j.Train != trainID(s.rig, 2)
	}, func(j union.Job) candidate.Conclusion {
		if s.bad[j.Source] && j.Gate.CheckID == "unit" {
			return candidate.ConclusionFailure
		}
		return candidate.ConclusionSuccess
	}))
	s.untilStopped()
	if got := s.stopReason(); got != "probe-inconclusive" {
		t.Fatalf("stop = %q, want probe-inconclusive", got)
	}
	rec := s.recovery(2)
	if confirm := rec.Probes[soleProbe(t, rec, "confirm")]; confirm.Verdict != "inconclusive" {
		t.Errorf("confirming probe = %+v, want inconclusive", confirm)
	}
	if rec.Inverse != nil {
		t.Errorf("an inverse was recorded: %+v", rec.Inverse)
	}
	if len(s.inv.submitted()) != 0 || len(s.audits("change-ejected")) != 0 || len(s.audits("change-ejection-unproved")) != 0 {
		t.Error("a change was blamed after an inconclusive confirmation")
	}
}
