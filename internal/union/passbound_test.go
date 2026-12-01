// Copyright 2026 The Lightsout Authors
// SPDX-License-Identifier: Apache-2.0

package union_test

import (
	"slices"
	"strings"
	"sync"
	"testing"

	"github.com/elliott-davis/lightsout/internal/candidate"
	"github.com/elliott-davis/lightsout/internal/union"
)

// firstRuns remembers the first train to run each key.
type firstRuns struct {
	mu    sync.Mutex
	first map[string]string
}

// isFirst reports whether the train is the first to have asked about the key.
func (f *firstRuns) isFirst(key, train string) bool {
	f.mu.Lock()
	defer f.mu.Unlock()
	if f.first == nil {
		f.first = map[string]string{}
	}
	if _, ok := f.first[key]; !ok {
		f.first[key] = train
	}
	return f.first[key] == train
}

// flakyPassCI is the scene's CI, except that the first train to run the commit passes its unit gate and every later one
// fails it: a commit that passes once and no more.
func flakyPassCI(s *scene, commit string) func(union.Job) candidate.Conclusion {
	var once firstRuns
	return func(j union.Job) candidate.Conclusion {
		if j.Gate.CheckID != "unit" {
			return candidate.ConclusionSuccess
		}
		if j.Source == commit {
			if once.isFirst(j.Source, j.Train) {
				return candidate.ConclusionSuccess
			}
			return candidate.ConclusionFailure
		}
		if s.bad[j.Source] {
			return candidate.ConclusionFailure
		}
		return candidate.ConclusionSuccess
	}
}

// flakyPassScene is a scene whose culprit C2 passes its search probe once: the search takes C2 for the passing bound, and
// no source revision exists.
func flakyPassScene(t *testing.T) *scene {
	t.Helper()
	s := newScene(t, nil)
	s.ci(flakyPassCI(s, sha(5)))
	return s
}

func confirmLoOf(t *testing.T, rec recView) (int, bool) {
	t.Helper()
	idx := probesOfRole(rec, "confirm-lo")
	switch len(idx) {
	case 0:
		return 0, false
	case 1:
		return idx[0], true
	}
	t.Fatalf("%d passing-bound probes in %+v", len(idx), rec.Probes)
	return 0, false
}

func assertNoChangeBlamed(t *testing.T, s *scene, rec recView) {
	t.Helper()
	if len(s.inv.submitted()) != 0 || len(s.audits("change-ejected")) != 0 || len(s.audits("change-ejection-unproved")) != 0 || len(rec.Culprits) != 0 {
		t.Errorf("a change was blamed or reverted: culprits %+v, submissions %+v", rec.Culprits, s.inv.submitted())
	}
	for _, c := range s.changes {
		if is, _ := s.fg.GetIssue(t.Context(), s.repo, c.Number); slices.Contains(is.Labels, "lightsout:union-ejected") {
			t.Errorf("change #%d is labelled ejected", c.Number)
		}
	}
}

func TestRecovery_FlakyPassAtLoRevertsNothing(t *testing.T) { // REC-2, P4
	t.Parallel()
	s := flakyPassScene(t)
	eligible := s.sched().LastEligible
	s.untilStopped()
	if got := s.stopReason(); got != "pass-not-reproduced" {
		t.Fatalf("stop = %q, want pass-not-reproduced", got)
	}
	rec := s.recovery(2)
	// The single pass set Lo at C2, and the commit at Lo failed when it was run again.
	i, ok := confirmLoOf(t, rec)
	if !ok {
		t.Fatalf("no passing-bound probe in %+v", rec.Probes)
	}
	if lo := rec.Probes[i]; lo.Index != rec.Lo || lo.Index != 2 || lo.Verdict != "bad" || len(lo.Gates) == 0 {
		t.Errorf("passing-bound probe = %+v, lo = %d", lo, rec.Lo)
	}
	assertNoChangeBlamed(t, s, rec)
	assertEligibleUnchanged(t, s.rig, eligible)
	if len(s.seqsOfKind("replacement")) != 0 {
		t.Error("a replacement ran")
	}
}

func TestRecovery_InverseNeedsAConfirmedPassingBound(t *testing.T) { // REC-2, P4
	t.Parallel()
	s := newScene(t, nil)
	s.mergeBuild()
	s.mergedStatus()
	s.until(150, "an inverse is asked for", func() bool { return len(s.inv.submitted()) > 0 })
	rec := s.recovery(2)
	i, ok := confirmLoOf(t, rec)
	if !ok {
		t.Fatalf("no passing-bound probe in %+v", rec.Probes)
	}
	lo := rec.Probes[i]
	if lo.Index != rec.Lo || lo.Verdict != "good" || len(lo.Gates) != 0 {
		t.Fatalf("passing-bound probe = %+v, lo = %d", lo, rec.Lo)
	}
	// It finished before the inverse was submitted, on the build of the commit at Lo.
	probe := s.train(seqOfTrain(t, lo.Train))
	if probe.State != "qualified" || probe.Kind != "probe" || probe.Candidate.SHA != s.changes[rec.Lo-1].SHA {
		t.Errorf("passing-bound train = %+v", probe)
	}
	s.untilRecovered()
	rec = s.recovery(2)
	if got := probesOfRole(rec, "confirm-lo"); len(got) != 1 {
		t.Errorf("%d passing-bound probes, want one", len(got))
	}
	if subs := s.inv.submitted(); len(subs) != 1 || subs[0].Change.SHA != sha(5) {
		t.Errorf("submissions = %+v", subs)
	}
	got := s.audits("change-ejected")
	if len(got) != 1 || got[0].Attrs["pass_probe"] != lo.Train {
		t.Fatalf("change-ejected audits = %+v, want pass_probe %q", got, lo.Train)
	}
	cs, err := s.fg.ListComments(t.Context(), s.repo, s.culprit().Number)
	if err != nil || len(cs) != 1 || !strings.Contains(cs[0].Body, "passing bound confirmed: train `"+lo.Train+"`") {
		t.Errorf("receipts = %+v, %v: want the passing bound confirmed", cs, err)
	}
}

func TestRecovery_PassingBoundAtBaseUsesThePinnedBuild(t *testing.T) { // REC-2
	t.Parallel()
	oneChange := func(s *scene) { s.changes, s.issues = s.changes[2:], s.issues[2:] }
	t.Run("the build of the base commit", func(t *testing.T) {
		t.Parallel()
		s := newScene(t, oneChange)
		s.mergeBuild()
		s.mergedStatus()
		s.untilRecovered()
		rec := s.recovery(2)
		i, ok := confirmLoOf(t, rec)
		if !ok {
			t.Fatalf("no passing-bound probe in %+v", rec.Probes)
		}
		base := s.train(1).Candidate.SHA
		lo := rec.Probes[i]
		if lo.Index != 0 || lo.Verdict != "good" || s.train(seqOfTrain(t, lo.Train)).Candidate.SHA != base {
			t.Errorf("passing-bound probe = %+v, want a good run of the base commit %s", lo, base)
		}
		asked := false
		for _, req := range s.cands.requests() {
			asked = asked || req.At == base
		}
		if !asked {
			t.Errorf("no build was asked for at the base %s: %+v", base, s.cands.requests())
		}
		if len(s.inv.submitted()) != 1 {
			t.Errorf("submissions = %+v", s.inv.submitted())
		}
	})
	t.Run("a base that does not reproduce its pass", func(t *testing.T) { // REC-2, REC-4, P4
		t.Parallel()
		s := newScene(t, oneChange)
		// The base qualified once, as train 1; the base is not searched again, so its first rerun is the passing-bound probe.
		s.bad[s.train(1).Candidate.SHA] = true
		eligible := s.sched().LastEligible
		s.untilStopped()
		if got := s.stopReason(); got != "eligible-base-fails" {
			t.Fatalf("stop = %q, want eligible-base-fails", got)
		}
		rec := s.recovery(2)
		i, ok := confirmLoOf(t, rec)
		if !ok || rec.Lo != 0 || rec.Probes[i].Index != 0 || rec.Probes[i].Verdict != "bad" || len(rec.Probes[i].Gates) == 0 {
			t.Fatalf("recovery = lo %d, probes %+v: want a bad passing-bound probe at the base", rec.Lo, rec.Probes)
		}
		assertNoChangeBlamed(t, s, rec)
		assertEligibleUnchanged(t, s.rig, eligible)
	})
	answers := map[string]func(base string, built map[string]string) (union.Candidate, error){
		"none": func(string, map[string]string) (union.Candidate, error) {
			return union.Candidate{}, union.ErrCandidateUnavailable
		},
		"another commit": func(string, map[string]string) (union.Candidate, error) {
			return union.Candidate{SHA: sha(7), ArtifactDigest: digest(7)}, nil
		},
		"a malformed digest": func(base string, _ map[string]string) (union.Candidate, error) {
			return union.Candidate{SHA: base, ArtifactDigest: "not-a-digest"}, nil
		},
	}
	for name, answer := range answers {
		t.Run(name, func(t *testing.T) {
			t.Parallel()
			s := newScene(t, oneChange)
			base := s.train(1).Candidate.SHA
			s.cands.answer(func(req union.CandidateRequest) (union.Candidate, error) {
				switch {
				case req.At == base:
					return answer(base, s.built)
				case req.At != "":
					return union.Candidate{}, union.ErrCandidateUnavailable
				case len(req.Excludes) > 0:
					return union.Candidate{}, union.ErrCandidateUnavailable
				}
				return union.Candidate{SHA: s.failedSHA, ArtifactDigest: s.built[s.failedSHA]}, nil
			})
			s.untilStopped()
			if got := s.stopReason(); got != "probe-artifact-missing" {
				t.Fatalf("stop = %q, want probe-artifact-missing", got)
			}
			rec := s.recovery(2)
			if _, ok := confirmLoOf(t, rec); ok {
				t.Errorf("a passing-bound probe ran: %+v", rec.Probes)
			}
			assertNoChangeBlamed(t, s, rec)
		})
	}
}

func TestRecovery_ConfirmLoIsDecidedBeforeSourceRevision(t *testing.T) { // REC-2, P4
	t.Parallel()
	t.Run("a source revision that appears later is not used", func(t *testing.T) {
		t.Parallel()
		s := newScene(t, nil)
		s.mergeBuild()
		s.mergedStatus()
		started := 0
		s.until(150, "the passing-bound probe starts", func() bool {
			if !s.hasRecovery(2) {
				return false
			}
			if _, ok := confirmLoOf(t, s.recovery(2)); !ok {
				return false
			}
			started = len(s.cands.requests())
			return true
		})
		s.withoutC2()
		s.untilRecovered()
		rec := s.recovery(2)
		if rec.Method != "inverse" || len(s.inv.submitted()) != 1 {
			t.Fatalf("method = %q, submissions = %+v: want the inverse", rec.Method, s.inv.submitted())
		}
		if len(s.seqsOfKind("replacement")) != 1 {
			t.Errorf("replacements = %v", s.seqsOfKind("replacement"))
		}
		for _, req := range s.cands.requests()[started:] {
			if len(req.Excludes) > 0 {
				t.Errorf("a source revision was asked for after the passing-bound probe started: %+v", req)
			}
		}
	})
	for _, verdict := range []string{"bad", "inconclusive"} {
		t.Run("a stored passing-bound probe that is "+verdict, func(t *testing.T) {
			t.Parallel()
			s := newScene(t, nil)
			eligible := s.sched().LastEligible
			s.until(150, "the passing-bound probe starts", func() bool {
				return s.hasRecovery(2) && len(probesOfRole(s.recovery(2), "confirm-lo")) == 1
			})
			plantProbe(s.rig, 2, "confirm-lo", verdict)
			s.withoutC2()
			s.untilStopped()
			if got := s.stopReason(); got != "recovery-row-damaged" {
				t.Fatalf("stop = %q, want recovery-row-damaged", got)
			}
			assertNothingEjected(t, s.rig, s.recovery(2))
			assertEligibleUnchanged(t, s.rig, eligible)
			if len(s.seqsOfKind("replacement")) != 0 || len(s.inv.submitted()) != 0 {
				t.Error("a replacement ran or an inverse was submitted")
			}
		})
	}
}

// A running recovery tampered into the inverse phase with no good passing-bound probe stops the line and submits nothing:
// the decode refuses the row, so no inverse is asked for on the strength of a stored phase alone (REC-2, P4).
func TestRecovery_TamperedInverseWithoutConfirmLoStopsTheLine(t *testing.T) { // REC-2, P4
	t.Parallel()
	s := newScene(t, nil)
	eligible := s.sched().LastEligible
	s.until(150, "the confirming probe is bad", func() bool {
		if !s.hasRecovery(2) {
			return false
		}
		rec := s.recovery(2)
		i := probesOfRole(rec, "confirm")
		return len(i) == 1 && rec.Probes[i[0]].Verdict == "bad"
	})
	s.tamper("rec:"+repoHex(s.repo)+":2", func(o jsonObject) {
		o.set("phase", "inverse")
		o.set("culprits", []any{map[string]any{
			"node": "I_1", "number": s.culprit().Number, "reason": "culprit",
			"change": map[string]any{"number": s.culprit().Number, "node": "I_1", "sha": sha(5)},
		}})
		delete(o.m, "current")
	})
	s.tamper("sched:"+repoHex(s.repo), func(o jsonObject) { o.set("current", "") })
	s.untilStopped()
	if got := s.stopReason(); got != "recovery-row-damaged" {
		t.Fatalf("stop = %q, want recovery-row-damaged", got)
	}
	if len(s.inv.submitted()) != 0 {
		t.Errorf("an inverse was submitted: %+v", s.inv.submitted())
	}
	assertEligibleUnchanged(t, s.rig, eligible)
}

func TestRecovery_WaitingReplacementLeavesNoCulpritOnLaterStop(t *testing.T) { // REC-2, REC-4
	t.Parallel()
	s := newScene(t, nil)
	s.ci(flakyPassCI(s, sha(4)))
	s.until(150, "the culprit is confirmed", func() bool {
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
	// Pass 1: a source revision exists, but the tree of its build cannot be read, so the replacement waits.
	s.withoutC2()
	s.trees.failAt(sha(4), errNoBuild)
	s.until(30, "the replacement waits", func() bool { return s.recovery(2).PortFailing != "" })
	if rec := s.recovery(2); len(rec.Culprits) != 1 || s.sched().Stop != nil {
		t.Fatalf("recovery = %+v: want the culprit of the waiting replacement", rec)
	}
	// Pass 2: the source revision is gone and the tree is back. The passing-bound probe runs, and fails.
	s.exclude = nil
	s.trees.failAt(sha(4), nil)
	s.untilStopped()
	if got := s.stopReason(); got != "pass-not-reproduced" {
		t.Fatalf("stop = %q, want pass-not-reproduced", got)
	}
	rec := s.recovery(2)
	if len(rec.Culprits) != 0 {
		t.Errorf("culprits = %+v: the stopped row keeps the culprit of a replacement that never started", rec.Culprits)
	}
	assertNoChangeBlamed(t, s, rec)
}

func TestRecovery_SourceRevisionNeedsNoPassingBoundProbe(t *testing.T) { // REC-2
	t.Parallel()
	s := newScene(t, nil)
	s.withoutC2()
	s.untilRecovered()
	rec := s.recovery(2)
	if rec.Method != "source-revision" {
		t.Fatalf("method = %q", rec.Method)
	}
	if got := probesOfRole(rec, "confirm-lo"); len(got) != 0 {
		t.Errorf("passing-bound probes = %v, want none", got)
	}
}

func TestRecovery_PassingBoundConfirmInconclusiveOrCapped(t *testing.T) { // REC-2, REC-4, P4
	t.Parallel()
	// The second run of C1 (the first confirms nothing yet: the search ran it) is the passing-bound probe.
	secondRunOf := func(s *scene, commit string, conclusion func(j union.Job) candidate.Conclusion) func(union.Job) candidate.Conclusion {
		var once firstRuns
		return func(j union.Job) candidate.Conclusion {
			if j.Source == commit && !once.isFirst(j.Source, j.Train) {
				return conclusion(j)
			}
			if j.Gate.CheckID == "unit" && s.bad[j.Source] {
				return candidate.ConclusionFailure
			}
			return candidate.ConclusionSuccess
		}
	}
	tests := map[string]struct {
		cfg    func(*union.Config)
		second func(j union.Job) candidate.Conclusion
		want   string
	}{
		"a result that is not definite": {
			second: func(union.Job) candidate.Conclusion { return candidate.ConclusionNeutral },
			want:   "probe-inconclusive",
		},
		"a failure of a gate outside the search gates": {
			second: func(j union.Job) candidate.Conclusion {
				if j.Gate.CheckID == "e2e" {
					return candidate.ConclusionFailure
				}
				return candidate.ConclusionSuccess
			},
			want: "probe-unrelated-failure",
		},
		"MaxProbes used up before it": {
			cfg:    func(c *union.Config) { c.MaxProbes = 3 },
			second: func(union.Job) candidate.Conclusion { return candidate.ConclusionSuccess },
			want:   "probe-cap",
		},
	}
	for name, tc := range tests {
		t.Run(name, func(t *testing.T) {
			t.Parallel()
			s := newSceneWith(t, tc.cfg, nil)
			s.ci(secondRunOf(s, sha(4), tc.second))
			s.untilStopped()
			if got := s.stopReason(); got != tc.want {
				t.Fatalf("stop = %q, want %q", got, tc.want)
			}
			rec := s.recovery(2)
			if tc.want == "probe-cap" {
				if _, ok := confirmLoOf(t, rec); ok || len(rec.Probes) != 3 {
					t.Errorf("probes = %+v: want the three that used the cap and no passing-bound probe", rec.Probes)
				}
			} else if i, ok := confirmLoOf(t, rec); !ok || rec.Probes[i].Verdict != "inconclusive" {
				t.Errorf("probes = %+v: want an inconclusive passing-bound probe", rec.Probes)
			}
			assertNoChangeBlamed(t, s, rec)
		})
	}
}

// gateDigestsOf are the sorted digests of the gates of the check IDs among the jobs of the train.
func gateDigestsOf(r *rig, train string, checks ...string) []string {
	var out []string
	jobs := r.jobsOf(train)
	for i := range jobs {
		if slices.Contains(checks, jobs[i].Gate.CheckID) {
			out = append(out, union.GateDigestForTest(jobs[i].Gate))
		}
	}
	slices.Sort(out)
	return slices.Compact(out)
}

// confirmSignature identifies the configuration a job runs, to tell a train's first run of it from a later one.
func switchSignature(j union.Job) string {
	return flagVariant(j, "featA") + "/" + flagVariant(j, "featB") + "/" + flagVariant(j, "prereq")
}

// unitAndE2E fails the gates the way a test says: for a job that has the culprit on, the failed train fails unit and
// e2e, the first train of another configuration fails the gates first, and every later train of it the gates later.
func unitAndE2E(r *rig, culprit string, first, later []string) func(union.Job) candidate.Conclusion {
	var once firstRuns
	return func(j union.Job) candidate.Conclusion {
		if flagVariant(j, culprit) != "on" || (j.Gate.CheckID != "unit" && j.Gate.CheckID != "e2e") {
			return candidate.ConclusionSuccess
		}
		failing := first
		switch {
		case j.Train == trainID(r, 1):
			failing = []string{"unit", "e2e"}
		case !once.isFirst(switchSignature(j), j.Train):
			failing = later
		}
		if slices.Contains(failing, j.Gate.CheckID) {
			return candidate.ConclusionFailure
		}
		return candidate.ConclusionSuccess
	}
}

func TestRecovery_ConfirmMustReproduceTheGateThatFailedAtHi(t *testing.T) { // REC-1, REC-2, P4
	t.Parallel()
	t.Run("switched", func(t *testing.T) {
		t.Parallel()
		// A is in the middle of the order, so the search ends on a probe at Hi, and the confirm repeats it.
		r, a, b, c := threeFeatures(t)
		r.ci(unitAndE2E(r, "featA", []string{"unit"}, []string{"e2e"}))
		r.startTrain()
		r.settled()
		if got := r.stopReason(); got != "failure-not-reproduced" {
			t.Fatalf("stop = %q, want failure-not-reproduced", got)
		}
		rec := r.recovery(1)
		confirm := rec.Probes[soleProbe(t, rec, "confirm")]
		if confirm.Verdict != "inconclusive" || len(confirm.Gates) != 0 || confirm.Index != rec.Hi || rec.Hi == len(rec.Order) {
			t.Errorf("confirming probe = %+v, hi = %d of %d", confirm, rec.Hi, len(rec.Order))
		}
		assertNothingEjected(t, r, rec, a, b, c)
	})
	t.Run("unflagged", func(t *testing.T) {
		t.Parallel()
		s := newScene(t, nil)
		eligible := s.sched().LastEligible
		var once firstRuns
		s.ci(func(j union.Job) candidate.Conclusion {
			if !s.bad[j.Source] || (j.Gate.CheckID != "unit" && j.Gate.CheckID != "e2e") {
				return candidate.ConclusionSuccess
			}
			failing := []string{"unit"}
			switch {
			case j.Train == trainID(s.rig, 2):
				failing = []string{"unit", "e2e"}
			case !once.isFirst(j.Source, j.Train):
				failing = []string{"e2e"}
			}
			if slices.Contains(failing, j.Gate.CheckID) {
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
		if confirm.Verdict != "inconclusive" || len(confirm.Gates) != 0 || confirm.Index != rec.Hi || rec.Hi == len(rec.Changes) {
			t.Errorf("confirming probe = %+v, hi = %d of %d", confirm, rec.Hi, len(rec.Changes))
		}
		assertNothingEjected(t, s.rig, rec)
		assertEligibleUnchanged(t, s.rig, eligible)
		if len(s.inv.submitted()) != 0 {
			t.Error("an inverse was submitted")
		}
	})
	t.Run("a confirm that fails the same gate goes on", func(t *testing.T) {
		t.Parallel()
		r, a, _, _ := threeFeatures(t)
		r.ci(unitAndE2E(r, "featA", []string{"unit"}, []string{"unit"}))
		r.startTrain()
		r.settled()
		if got := r.stopReason(); got != "" {
			t.Fatalf("stop = %q, want the recovery to go on", got)
		}
		rec := r.recovery(1)
		confirm := rec.Probes[soleProbe(t, rec, "confirm")]
		if confirm.Verdict != "bad" || len(confirm.Gates) != 1 || rec.Phase != "recovered" || len(rec.Culprits) != 1 || rec.Culprits[0].Node != a.issue.NodeID {
			t.Errorf("confirming probe = %+v, recovery = %+v", confirm, rec)
		}
	})
}

func TestRecovery_ConfirmAtHeadMatchesFailedTrainGates(t *testing.T) { // REC-1, P4
	t.Parallel()
	// The last feature is the culprit, so Hi never moves: the confirm repeats the failed train, and it is bad when it fails
	// a gate the failed train failed, though not all of them.
	r, _, b, _ := threeFeatures(t)
	r.ci(unitAndE2E(r, "featB", []string{"e2e"}, []string{"e2e"}))
	r.startTrain()
	r.settled()
	rec := r.recovery(1)
	if rec.Hi != len(rec.Order) {
		t.Fatalf("hi = %d of %d: the search must end at the failed train's configuration", rec.Hi, len(rec.Order))
	}
	confirm := rec.Probes[soleProbe(t, rec, "confirm")]
	want := gateDigestsOf(r, confirm.Train, "e2e")
	if confirm.Verdict != "bad" || len(want) != 1 || !slices.Equal(confirm.Gates, want) {
		t.Errorf("confirming probe = %+v, want bad with the gates %v", confirm, want)
	}
	if got := r.stopReason(); got != "" || len(rec.Culprits) != 1 || rec.Culprits[0].Node != b.issue.NodeID {
		t.Errorf("stop = %q, culprits = %+v", got, rec.Culprits)
	}
}

func TestRecovery_BadProbeRecordsItsSearchGates(t *testing.T) { // REC-1, SEC-11
	t.Parallel()
	t.Run("bad and good", func(t *testing.T) {
		t.Parallel()
		r, _, _, _ := threeFeatures(t)
		r.ci(func(j union.Job) candidate.Conclusion {
			if (j.Gate.CheckID == "unit" || j.Gate.CheckID == "e2e") && flagVariant(j, "featB") == "on" {
				return candidate.ConclusionFailure
			}
			return candidate.ConclusionSuccess
		})
		r.startTrain()
		r.settled()
		rec := r.recovery(1)
		bad, good := 0, 0
		for _, p := range rec.Probes {
			switch p.Verdict {
			case "bad":
				bad++
				if want := gateDigestsOf(r, p.Train, "unit", "e2e"); len(want) != 2 || !slices.Equal(p.Gates, want) {
					t.Errorf("bad probe %+v: gates are not the sorted digests %v of what failed", p, want)
				}
			case "good":
				good++
				if len(p.Gates) != 0 {
					t.Errorf("good probe %+v has gates", p)
				}
			}
		}
		if bad == 0 || good == 0 {
			t.Errorf("%d bad and %d good probes in %+v", bad, good, rec.Probes)
		}
	})
	t.Run("inconclusive", func(t *testing.T) {
		t.Parallel()
		r, _, _, _ := threeFeatures(t)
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
			t.Fatalf("stop = %q", got)
		}
		assertInconclusiveProbesHaveNoGates(t, r.recovery(1))
	})
}

func assertInconclusiveProbesHaveNoGates(t *testing.T, rec recView) {
	t.Helper()
	found := false
	for _, p := range rec.Probes {
		if len(p.Gates) != 0 {
			t.Errorf("probe %+v has gates", p)
		}
		found = found || p.Verdict == "inconclusive"
	}
	if !found {
		t.Errorf("no inconclusive probe in %+v", rec.Probes)
	}
}

func TestRecovery_PassNotReproducedPageListsTheProbe(t *testing.T) { // REC-4
	t.Parallel()
	s := flakyPassScene(t)
	eligible := s.sched().LastEligible
	s.untilStopped()
	s.tick()
	pages := s.pager.lineStopPages()
	if len(pages) != 1 || pages[0].Stop.Reason != "pass-not-reproduced" {
		t.Fatalf("pages = %+v, want one with the reason", pages)
	}
	// flakyPassCI fails the unit gate of the rerun at Lo.
	if !slices.Contains(pages[0].Stop.FailingChecks, "unit") {
		t.Errorf("failing checks = %v, want the check the rerun at Lo failed", pages[0].Stop.FailingChecks)
	}
	if eligible == nil || pages[0].Stop.LastEligibleManifest != eligible.Exact {
		t.Errorf("last eligible manifest = %q, want %+v", pages[0].Stop.LastEligibleManifest, eligible)
	}
	var loManifest string
	if i, ok := confirmLoOf(t, s.recovery(2)); ok {
		loManifest = s.recovery(2).Probes[i].Manifest
	}
	kinds := map[string]int{}
	for _, at := range pages[0].Stop.Attempts {
		kinds[at.Kind]++
	}
	if kinds["confirming-pass-probe"] != 1 {
		t.Errorf("attempt kinds = %v, want one confirming-pass-probe", kinds)
	}
	for _, at := range pages[0].Stop.Attempts {
		if at.Kind == "confirming-pass-probe" && (loManifest == "" || at.Manifest != loManifest) {
			t.Errorf("confirming-pass-probe attempt = %+v, want the manifest %q of the confirm-lo probe", at, loManifest)
		}
	}
}
