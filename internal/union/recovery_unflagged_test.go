// Copyright 2026 The Lightsout Authors
// SPDX-License-Identifier: Apache-2.0

package union_test

import (
	"errors"
	"os"
	"slices"
	"strconv"
	"strings"
	"testing"
	"time"

	"github.com/elliott-davis/lightsout/internal/candidate"
	"github.com/elliott-davis/lightsout/internal/forge"
	"github.com/elliott-davis/lightsout/internal/install"
	"github.com/elliott-davis/lightsout/internal/union"
)

// scene is a repository whose release defaults broke somewhere in the commits since its last qualified train: the base
// (sha 3), then C1 (sha 4), C2 (sha 5) and C3 (sha 6), the head the failed train ran on.
type scene struct {
	*rig
	failedSHA string
	// bad are the commits whose build fails the release defaults, definitely.
	bad map[string]bool
	// built are the commits that have a build, with its artifact.
	built map[string]string
	// changes are the factory-merged changes in order, and the issues behind their numbers.
	changes []union.Change
	issues  []forge.Issue
	// exclude answers a request that excludes a commit, and merged one that contains an inverse merge. Their zero is none.
	exclude func(union.CandidateRequest) (union.Candidate, error)
	merged  func(union.CandidateRequest) (union.Candidate, error)
	e       *feature
	// beforeStart runs before the failed train starts: a proposal to queue, say.
	beforeStart func(s *scene)
}

var errNoBuild = errors.New("no build")

// newScene qualifies train 1 on the base, sets the commits up, and starts train 2 for a new feature on the head. The
// train's CI is the scene's: a build in bad fails the unit gate, whatever the switches.
func newScene(t *testing.T, mut func(*scene)) *scene {
	t.Helper()
	return newSceneWith(t, nil, mut)
}

// newSceneWith is [newScene] with a change to the service's configuration.
func newSceneWith(t *testing.T, cfg func(*union.Config), mut func(*scene)) *scene {
	t.Helper()
	r := newRigWith(t, rigOpts{cfg: cfg})
	s := &scene{rig: r, failedSHA: sha(6), bad: map[string]bool{sha(5): true, sha(6): true}, built: map[string]string{}}
	d := r.newFeature("d", "featA")
	r.pass(d, "run-d")
	r.startTrain()
	r.ci(allSuccess)
	if v := r.finishTrain(); v.State != "qualified" {
		t.Fatalf("the base train = %s", v.State)
	}
	author, err := r.fg.AddActor(t.Context(), "u-change", forge.ActorUser)
	if err != nil {
		t.Fatal(err)
	}
	for i, c := range []string{sha(4), sha(5), sha(6)} {
		issue, ierr := r.fg.AddIssue(t.Context(), r.repo, author, "Change "+strconv.Itoa(i+1), "body")
		if ierr != nil {
			t.Fatal(ierr)
		}
		s.issues = append(s.issues, issue)
		s.changes = append(s.changes, union.Change{Number: issue.Number, Node: issue.NodeID, SHA: c})
		s.built[c] = digest(int(c[0] - '0'))
		r.trees.set(c, mkTree(t, r.flags))
		r.anc.denyPair(c, sha(3)) // the base does not contain it
	}
	s.built[sha(3)] = digest(1)
	if mut != nil {
		mut(s)
	}
	r.changes.set(s.changes, nil)
	r.cands.answer(func(req union.CandidateRequest) (union.Candidate, error) {
		switch {
		case req.At != "":
			if dg, ok := s.built[req.At]; ok {
				return union.Candidate{SHA: req.At, ArtifactDigest: dg}, nil
			}
			return union.Candidate{}, union.ErrCandidateUnavailable
		case len(req.Excludes) > 0:
			if s.exclude != nil {
				return s.exclude(req)
			}
			return union.Candidate{}, union.ErrCandidateUnavailable
		case s.merged != nil && slices.Contains(req.Contains, sha(9)):
			return s.merged(req)
		}
		return union.Candidate{SHA: s.failedSHA, ArtifactDigest: s.built[s.failedSHA]}, nil
	})
	r.ci(func(j union.Job) candidate.Conclusion {
		if s.bad[j.Source] && j.Gate.CheckID == "unit" {
			return candidate.ConclusionFailure
		}
		return candidate.ConclusionSuccess
	})
	s.e = r.newFeature("e", "featB")
	r.pass(s.e, "run-e")
	r.clock.Advance(3 * time.Hour)
	if s.beforeStart != nil {
		s.beforeStart(s)
	}
	r.startTrain()
	return s
}

func (s *scene) untilStopped() {
	s.t.Helper()
	s.until(150, "the line stops", func() bool { return s.sched().Stop != nil })
}

func (s *scene) untilRecovered() {
	s.t.Helper()
	s.until(150, "the recovery ends", func() bool {
		x := s.sched()
		return x.Current == "" && x.Recovery == "" && x.Seq > 2 && len(x.Owed) == 0
	})
}

// culprit is the second change, C2: the first commit whose build fails.
func (s *scene) culprit() union.Change { return s.changes[1] }

// withoutC2 answers the request for a build without C2 with C1's.
func (s *scene) withoutC2() {
	s.exclude = func(req union.CandidateRequest) (union.Candidate, error) {
		if !slices.Equal(req.Excludes, []string{sha(5)}) {
			return union.Candidate{}, errNoBuild
		}
		return union.Candidate{SHA: sha(4), ArtifactDigest: s.built[sha(4)]}, nil
	}
	s.anc.denyPair(sha(5), sha(4)) // C1's build does not contain C2
}

// mergeBuild makes the build of the inverse's merge available: commit 9.
func (s *scene) mergeBuild() {
	s.trees.set(sha(9), mkTree(s.t, s.flags))
	s.merged = func(union.CandidateRequest) (union.Candidate, error) {
		return union.Candidate{SHA: sha(9), ArtifactDigest: digest(9)}, nil
	}
	s.mergeIsNew()
}

// mergeIsNew says the inverse's merge (commit 9) and head (commit 8) are new: the failed commit does not contain them.
func (s *scene) mergeIsNew() {
	s.anc.denyPair(sha(9), sha(6))
	s.anc.denyPair(sha(8), sha(6))
}

func (s *scene) mergedStatus() {
	s.inv.say(1, union.InverseStatus{State: union.InverseMerged, PR: 77, Head: sha(8), MergeSHA: sha(9), VerifyRun: "verify-1"})
}

func TestRecovery_UnflaggedCulpritSourceRevision(t *testing.T) { // REC-2
	t.Parallel()
	s := newScene(t, nil)
	s.withoutC2()
	s.untilRecovered()
	rec := s.recovery(2)
	if rec.Kind != "unflagged" || rec.Phase != "recovered" || rec.Method != "source-revision" || len(rec.Culprits) != 1 || rec.Culprits[0].Change == nil || rec.Culprits[0].Change.SHA != sha(5) {
		t.Fatalf("recovery = %+v", rec)
	}
	if len(rec.Probes) != 3 || rec.Probes[0].Index != 1 || rec.Probes[0].Verdict != "good" || rec.Probes[1].Index != 2 || rec.Probes[1].Verdict != "bad" ||
		rec.Probes[2].Index != 2 || rec.Probes[2].Role != "confirm" || rec.Probes[2].Verdict != "bad" {
		t.Errorf("probes = %+v, want C1 good, C2 bad, then C2 confirmed bad", rec.Probes)
	}
	var at []string
	for _, req := range s.cands.requests() {
		if req.At != "" {
			at = append(at, req.At)
		}
	}
	if !slices.Equal(at, []string{sha(4), sha(5), sha(5)}) {
		t.Errorf("the commits probed = %v", at)
	}
	for _, seq := range s.seqsOfKind("probe") {
		p := s.train(seq)
		if len(p.Features) != 0 {
			t.Errorf("probe %d has features %+v: a probe carries none", seq, p.Features)
		}
		for _, j := range s.jobsOf(p.ID) {
			if j.Manifest != p.Legs["release-defaults"] {
				t.Errorf("probe %d dispatched %s, want the release-defaults leg alone", seq, j.Manifest)
			}
		}
	}
	repl := s.train(s.sched().Seq)
	if repl.Kind != "replacement" || repl.State != "qualified" || repl.Candidate.SHA != sha(4) {
		t.Fatalf("replacement = %+v", repl)
	}
	last := s.cands.requests()
	if req := last[len(last)-1]; !slices.Equal(req.Excludes, []string{sha(5)}) || len(req.Contains) == 0 {
		t.Errorf("the build without the culprit was asked for as %+v", req)
	}
	// The culprit's change is ejected, with its label and receipt, and the others are left alone.
	if got := s.audits("change-ejected"); len(got) != 1 || got[0].Attrs["number"] != strconv.Itoa(s.culprit().Number) || got[0].Attrs["method"] != "source-revision" {
		t.Fatalf("change-ejected audits = %+v", got)
	}
	cs, err := s.fg.ListComments(t.Context(), s.repo, s.culprit().Number)
	if err != nil || len(cs) != 1 || !strings.HasPrefix(cs[0].Body, repl.marker("change-ejected")+"\n") {
		t.Fatalf("receipts on the change = %+v, %v", cs, err)
	}
	if is, _ := s.fg.GetIssue(t.Context(), s.repo, s.culprit().Number); !slices.Contains(is.Labels, "lightsout:union-ejected") {
		t.Errorf("labels = %v", is.Labels)
	}
	for _, i := range []int{0, 2} {
		if is, _ := s.fg.GetIssue(t.Context(), s.repo, s.changes[i].Number); slices.Contains(is.Labels, "lightsout:union-ejected") {
			t.Errorf("change %d is labelled ejected", i+1)
		}
	}
	// E qualifies on the recovered build: the replacement carried the failed train's features.
	if q, err := s.svc.SwitchQualification(t.Context(), s.repo, s.e.issue.NodeID); err != nil || q.Status != "union-qualified" {
		t.Errorf("E = %+v, %v", q, err)
	}
}

func TestRecovery_UnflaggedInverse(t *testing.T) { // REC-2, REC-3
	t.Parallel()
	s := newScene(t, nil)
	s.mergeBuild()
	s.mergedStatus()
	s.untilRecovered()
	rec := s.recovery(2)
	if rec.Phase != "recovered" || rec.Method != "inverse" || rec.Inverse == nil || rec.Inverse.Attempt != 1 || rec.Inverse.MergeSHA != sha(9) {
		t.Fatalf("recovery = %+v", rec)
	}
	subs := s.inv.submitted()
	if len(subs) != 1 || subs[0].Attempt != 1 || subs[0].Change.SHA != sha(5) || subs[0].Train != rec.Failed ||
		subs[0].Key != "union-inverse:"+s.sched().Epoch+":"+rec.ID+":1" {
		t.Fatalf("submissions = %+v", subs)
	}
	repl := s.train(s.sched().Seq)
	if repl.Kind != "replacement" || repl.State != "qualified" || repl.Candidate.SHA != sha(9) {
		t.Fatalf("replacement = %+v", repl)
	}
	if got := s.audits("change-ejected"); len(got) != 1 || got[0].Attrs["method"] != "inverse" {
		t.Errorf("change-ejected audits = %+v", got)
	}
	if got := s.audits("inverse-submitted"); len(got) != 1 {
		t.Errorf("inverse-submitted audits = %+v", got)
	}
	assertReceiptCitesConfirmingProbe(t, s, s.culprit(), rec.Probes[soleProbe(t, rec, "confirm")].Train)
}

func TestRecovery_UnlistedCommitNotBlamedOnListedChange(t *testing.T) { // REC-2
	t.Parallel()
	// base -> C1 -> X -> C2: X is a commit the factory did not merge, and it is the first that fails.
	s := newScene(t, func(s *scene) {
		x := s.changes[1]
		x.Number, x.Node = 0, ""
		s.changes = []union.Change{s.changes[0], x, s.changes[2]}
	})
	s.untilStopped()
	if got := s.stopReason(); got != "unattributed-change" {
		t.Fatalf("stop = %q", got)
	}
	for _, c := range s.changes {
		if c.Number == 0 {
			continue
		}
		if is, _ := s.fg.GetIssue(t.Context(), s.repo, c.Number); slices.Contains(is.Labels, "lightsout:union-ejected") {
			t.Errorf("change #%d is labelled ejected although the first bad commit is not one the factory merged", c.Number)
		}
	}
	if len(s.audits("change-ejected")) != 0 || len(s.inv.submitted()) != 0 {
		t.Error("a change was ejected or an inverse asked for")
	}
}

func TestRecovery_ProbeCandidateNotAtCommitRejected(t *testing.T) { // REC-2
	t.Parallel()
	s := newScene(t, nil)
	s.cands.answer(func(req union.CandidateRequest) (union.Candidate, error) {
		if req.At != "" {
			return union.Candidate{SHA: sha(7), ArtifactDigest: digest(7)}, nil // a build of another commit
		}
		return union.Candidate{SHA: sha(6), ArtifactDigest: digest(6)}, nil
	})
	s.untilStopped()
	if got := s.stopReason(); got != "probe-artifact-missing" {
		t.Fatalf("stop = %q", got)
	}
	if len(s.seqsOfKind("probe")) != 0 {
		t.Error("a probe ran on a build of another commit")
	}
}

func TestRecovery_ChangeEjectedOnlyOnSuccess(t *testing.T) { // REC-2, REC-3
	t.Parallel()
	s := newScene(t, nil)
	s.mergeBuild()
	s.mergedStatus()
	s.bad[sha(9)] = true // the replacement fails too
	s.untilStopped()
	if got := s.stopReason(); got != "replacement-failed" {
		t.Fatalf("stop = %q", got)
	}
	if len(s.audits("change-ejected")) != 0 {
		t.Error("a change was audited as ejected")
	}
	cs, _ := s.fg.ListComments(t.Context(), s.repo, s.culprit().Number)
	is, _ := s.fg.GetIssue(t.Context(), s.repo, s.culprit().Number)
	if len(cs) != 0 || slices.Contains(is.Labels, "lightsout:union-ejected") {
		t.Errorf("the change was answered: comments %+v, labels %v", cs, is.Labels)
	}
	if n := len(s.seqsOfKind("replacement")); n != 1 {
		t.Errorf("%d replacements: there are no further rounds", n)
	}
}

func TestRecovery_IssueEditCannotEject(t *testing.T) { // REC-2, SEC-10
	t.Parallel()
	t.Run("a number that is another node's is never answered", func(t *testing.T) {
		t.Parallel()
		s := newScene(t, func(s *scene) { s.changes[1].Node = "PR_other" })
		s.withoutC2()
		s.untilRecovered()
		cs, _ := s.fg.ListComments(t.Context(), s.repo, s.culprit().Number)
		is, _ := s.fg.GetIssue(t.Context(), s.repo, s.culprit().Number)
		if len(cs) != 0 || slices.Contains(is.Labels, "lightsout:union-ejected") {
			t.Errorf("comments %+v, labels %v", cs, is.Labels)
		}
	})
	t.Run("a forged receipt does not stand for the factory's", func(t *testing.T) {
		t.Parallel()
		s := newScene(t, nil)
		s.withoutC2()
		forger, err := s.fg.AddActor(t.Context(), "u-forger", forge.ActorUser)
		if err != nil {
			t.Fatal(err)
		}
		s.until(60, "the replacement runs", func() bool { return s.sched().Current != "" && s.train(s.sched().Seq).Kind == "replacement" })
		repl := s.train(s.sched().Seq)
		forged := repl.marker("change-ejected") + "\nejected"
		if _, err = s.fg.AddComment(t.Context(), s.repo, s.culprit().Number, forger, forged); err != nil {
			t.Fatal(err)
		}
		s.untilRecovered()
		own := 0
		cs, _ := s.fg.ListComments(t.Context(), s.repo, s.culprit().Number)
		for _, c := range cs {
			if c.Author.ID == s.cfg.FactoryActorID && strings.HasPrefix(c.Body, repl.marker("change-ejected")) {
				own++
			}
		}
		if own != 1 {
			t.Errorf("the factory posted %d receipts, want its own one", own)
		}
	})
}

func TestRecovery_CandidateStillContainingChangeRejected(t *testing.T) { // REC-2
	t.Parallel()
	s := newScene(t, func(s *scene) {
		// The port answers with the head itself, which contains C2: the proof refuses it.
		s.exclude = func(union.CandidateRequest) (union.Candidate, error) {
			return union.Candidate{SHA: sha(6), ArtifactDigest: digest(6)}, nil
		}
	})
	s.until(100, "an inverse is asked for", func() bool { return len(s.inv.submitted()) > 0 })
	if rec := s.recovery(2); rec.Phase != "inverse" || rec.Method != "inverse" {
		t.Errorf("recovery = %+v", rec)
	}
	for _, seq := range s.seqsOfKind("replacement") {
		t.Errorf("replacement %d ran on a candidate that still has the change", seq)
	}
}

func TestRecovery_ForgedInverseMergeRejected(t *testing.T) { // REC-2, REC-3, SEC-11
	t.Parallel()
	tests := map[string]struct {
		prepare func(s *scene)
		status  union.InverseStatus
	}{
		"a merge that does not contain the failed commit": {
			prepare: func(s *scene) { s.anc.denyPair(sha(6), sha(9)) },
			status:  union.InverseStatus{State: union.InverseMerged, Head: sha(8), MergeSHA: sha(9), VerifyRun: "verify-1"},
		},
		"a merge that does not contain the head of the attempt": {
			prepare: func(s *scene) { s.anc.denyPair(sha(8), sha(9)) },
			status:  union.InverseStatus{State: union.InverseMerged, Head: sha(8), MergeSHA: sha(9), VerifyRun: "verify-1"},
		},
		"a merge with no verify run": {
			status: union.InverseStatus{State: union.InverseMerged, Head: sha(8), MergeSHA: sha(9)},
		},
		// A head, merge or verify run that is malformed is refused when the status is read, and waited out: see
		// TestRecovery_MalformedInverseStatusIsWaitedOut.
	}
	for name, tc := range tests {
		t.Run(name, func(t *testing.T) {
			t.Parallel()
			s := newScene(t, nil)
			s.mergeBuild()
			if tc.prepare != nil {
				tc.prepare(s)
			}
			s.inv.say(1, tc.status)
			s.untilStopped()
			if got := s.stopReason(); got != "inverse-unverified" {
				t.Fatalf("stop = %q", got)
			}
			if len(s.seqsOfKind("replacement")) != 0 || len(s.audits("change-ejected")) != 0 {
				t.Error("a forged merge was used")
			}
		})
	}
}

func TestRecovery_FlaggedCulpritStops(t *testing.T) { // REC-2
	t.Parallel()
	s := newScene(t, func(s *scene) { s.changes[1].Flagged = true })
	s.untilStopped()
	if got := s.stopReason(); got != "flagged-change-fails-release-defaults" {
		t.Fatalf("stop = %q", got)
	}
	if len(s.inv.submitted()) != 0 || len(s.audits("change-ejected")) != 0 {
		t.Error("a flagged change was inverted or ejected")
	}
}

func TestRecovery_BaseProbedWhenPolicyMoved(t *testing.T) { // REC-2
	t.Parallel()
	moved := func(s *scene) { // before train 2 starts
		s.pol.set(policyView(sha(20), sha(11), unionGate("unit", sha(12), true), unionGate("e2e", sha(13), true), unionGate("lint", sha(14), false)))
		s.setActive(sha(20))
	}
	t.Run("the base passes under the new policy", func(t *testing.T) {
		t.Parallel()
		s := newScene(t, moved)
		s.withoutC2()
		s.untilRecovered()
		rec := s.recovery(2)
		if !rec.BaseProbed || len(rec.Probes) != 4 || rec.Probes[0].Index != 0 || rec.Probes[0].Verdict != "good" || rec.Phase != "recovered" {
			t.Fatalf("recovery = %+v", rec)
		}
		var at []string
		for _, req := range s.cands.requests() {
			if req.At != "" {
				at = append(at, req.At)
			}
		}
		if at[0] != sha(3) {
			t.Errorf("the first commit probed = %v, want the base", at)
		}
	})
	t.Run("the base fails under the new policy", func(t *testing.T) {
		t.Parallel()
		s := newScene(t, func(s *scene) { moved(s); s.bad[sha(3)] = true })
		s.untilStopped()
		if got := s.stopReason(); got != "eligible-base-fails" {
			t.Fatalf("stop = %q", got)
		}
		if rec := s.recovery(2); rec.BaseProbed || len(rec.Probes) != 1 {
			t.Errorf("recovery = %+v", rec)
		}
	})
}

func TestRecovery_NoEligibleManifestStops(t *testing.T) { // REC-2
	t.Parallel()
	r, _ := oneFeatureTrain(t)
	r.startTrain()
	r.ci(func(j union.Job) candidate.Conclusion {
		if j.Gate.CheckID == "unit" {
			return candidate.ConclusionFailure
		}
		return candidate.ConclusionSuccess
	})
	r.settled()
	if got := r.stopReason(); got != "no-eligible-manifest" {
		t.Fatalf("stop = %q", got)
	}
	if len(r.changes.calls) != 0 {
		t.Error("the changes were listed with no base")
	}
	// Without the port for changes the reason is its own.
	r2 := newRigWith(t, rigOpts{mut: func(d *union.Deps) { d.Changes = nil }})
	d := r2.newFeature("a", "featA")
	r2.pass(d, "run-a")
	r2.startTrain()
	r2.ci(allSuccess)
	r2.finishTrain()
	d2 := r2.newFeature("b", "featB")
	r2.pass(d2, "run-b")
	r2.clock.Advance(3 * time.Hour)
	r2.startTrain()
	r2.ci(func(j union.Job) candidate.Conclusion {
		if j.Gate.CheckID == "unit" {
			return candidate.ConclusionFailure
		}
		return candidate.ConclusionSuccess
	})
	r2.settled()
	if got := r2.stopReason(); got != "changes-unavailable" {
		t.Fatalf("stop = %q", got)
	}
}

// installRetries reads the repair limit the way production does: from a parsed install config whose timers set
// inverseRetries to 2.
func installRetries(t *testing.T) int {
	t.Helper()
	raw, err := os.ReadFile("../install/testdata/valid.yaml")
	if err != nil {
		t.Fatal(err)
	}
	cfg, err := install.Parse([]byte(strings.Replace(string(raw), "  sameGateFailures: 3\n", "  sameGateFailures: 3\n  inverseRetries: 2\n", 1)))
	if err != nil {
		t.Fatal(err)
	}
	if n := cfg.Timers().InverseRetries; n != 2 {
		t.Fatalf("retries = %d", n)
	}
	return cfg.Timers().InverseRetries
}

func TestRecovery_InverseRepairCap(t *testing.T) { // REC-3
	t.Parallel()
	retries := installRetries(t)
	s := newScene(t, func(s *scene) { s.cfg.InverseRetries = retries })
	s.svc = s.serviceWith(func(c *union.Config) { c.InverseRetries = retries })
	for attempt := 1; attempt <= 3; attempt++ {
		s.inv.say(attempt, union.InverseStatus{State: union.InverseConflict, PR: 70 + attempt})
	}
	s.untilStopped()
	if got := s.stopReason(); got != "inverse-conflict-cap" {
		t.Fatalf("stop = %q", got)
	}
	subs := s.inv.submitted()
	if len(subs) != 3 {
		t.Fatalf("%d submissions, want the inverse and two repairs", len(subs))
	}
	keys := map[string]bool{}
	for i, req := range subs {
		keys[req.Key] = true
		if req.Attempt != i+1 || !strings.HasSuffix(req.Key, ":"+strconv.Itoa(i+1)) {
			t.Errorf("submission %d = %+v", i, req)
		}
	}
	if len(keys) != 3 {
		t.Errorf("keys = %v, want one for each attempt", keys)
	}
	if got := s.audits("inverse-repair-requested"); len(got) != 2 {
		t.Errorf("repair audits = %d", len(got))
	}
	if len(s.seqsOfKind("replacement")) != 0 {
		t.Error("a replacement ran")
	}
}

func TestRecovery_RepairedInverseMustPassVerify(t *testing.T) { // REC-3
	t.Parallel()
	t.Run("a merged repair with no verify run is refused", func(t *testing.T) {
		t.Parallel()
		s := newScene(t, nil)
		s.mergeBuild()
		s.inv.say(1, union.InverseStatus{State: union.InverseConflict})
		s.inv.say(2, union.InverseStatus{State: union.InverseMerged, Head: sha(8), MergeSHA: sha(9)})
		s.untilStopped()
		if got := s.stopReason(); got != "inverse-unverified" {
			t.Fatalf("stop = %q", got)
		}
		if len(s.seqsOfKind("replacement")) != 0 {
			t.Error("an unverified merge was used")
		}
	})
	t.Run("a status for an earlier attempt is never used", func(t *testing.T) {
		t.Parallel()
		s := newScene(t, nil)
		s.mergeBuild()
		s.inv.say(1, union.InverseStatus{State: union.InverseConflict})
		s.until(100, "the repair is asked for", func() bool { return len(s.inv.submitted()) == 2 })
		// The port answers about attempt 1, which was merged, while attempt 2 is the one in hand.
		s.inv.mu.Lock()
		s.inv.statusFn = func(union.InverseRequest) (union.InverseStatus, error) {
			return union.InverseStatus{Attempt: 1, State: union.InverseMerged, Head: sha(8), MergeSHA: sha(9), VerifyRun: "verify-1"}, nil
		}
		s.inv.mu.Unlock()
		// The status is refused and never used: the port is treated as failing, and the line stops when that lasts the
		// inverse timeout (REC-4).
		for range 3 {
			s.clock.Advance(time.Minute)
			s.mustReread()
		}
		if rec := s.recovery(2); rec.Phase != "inverse" || rec.Inverse.Attempt != 2 || rec.Inverse.State == "merged" {
			t.Errorf("recovery = %+v: the earlier attempt's status was taken", rec)
		}
		s.until(40, "the inverse timeout", func() bool { s.clock.Advance(time.Hour); return s.sched().Stop != nil })
		if got := s.stopReason(); got != "inverse-unverified" {
			t.Errorf("stop = %q", got)
		}
		if len(s.seqsOfKind("replacement")) != 0 {
			t.Error("a replacement ran on an earlier attempt's merge")
		}
	})
}

func TestRecovery_MissingReplacementArtifactStops(t *testing.T) { // REC-3
	t.Parallel()
	s := newScene(t, nil)
	s.mergedStatus() // merged, but its build never arrives
	s.mergeIsNew()
	s.merged = func(union.CandidateRequest) (union.Candidate, error) {
		return union.Candidate{}, union.ErrCandidateUnavailable
	}
	s.until(100, "the merge is waited for", func() bool { return s.hasRecovery(2) && !s.recovery(2).WaitingSince.IsZero() })
	s.clock.Advance(5 * time.Hour)
	s.mustReread()
	if s.sched().Stop != nil {
		t.Fatal("the line stopped before the artifact timeout")
	}
	s.clock.Advance(2 * time.Hour)
	s.mustReread()
	if got := s.stopReason(); got != "replacement-artifact-missing" {
		t.Fatalf("stop = %q", got)
	}
	if len(s.seqsOfKind("replacement")) != 0 {
		t.Error("a replacement ran with no build")
	}
}

func TestRecovery_InverseTimeoutStops(t *testing.T) { // REC-3
	t.Parallel()
	s := newScene(t, nil)
	s.until(100, "an inverse is asked for", func() bool { return len(s.inv.submitted()) == 1 })
	s.clock.Advance(23 * time.Hour)
	s.mustReread()
	if s.sched().Stop != nil {
		t.Fatal("the line stopped before the inverse timeout")
	}
	s.clock.Advance(2 * time.Hour)
	s.mustReread()
	if got := s.stopReason(); got != "inverse-timeout" {
		t.Fatalf("stop = %q", got)
	}
	for _, st := range []struct {
		state  union.InverseState
		reason string
	}{{union.InverseVerifyFailed, "inverse-verify-failed"}, {union.InverseClosed, "inverse-closed"}} {
		s2 := newScene(t, nil)
		s2.inv.say(1, union.InverseStatus{State: st.state})
		s2.untilStopped()
		if got := s2.stopReason(); got != st.reason {
			t.Errorf("stop = %q, want %q", got, st.reason)
		}
	}
}

func TestRecovery_FailedReplacementQualificationStops(t *testing.T) { // REC-3
	t.Parallel()
	s := newScene(t, nil)
	s.exclude = func(union.CandidateRequest) (union.Candidate, error) {
		return union.Candidate{SHA: sha(7), ArtifactDigest: digest(7)}, nil
	}
	s.trees.set(sha(7), mkTree(t, s.flags))
	s.anc.denyPair(sha(5), sha(7))
	s.bad[sha(7)] = true // the build without the culprit fails too
	s.untilStopped()
	if got := s.stopReason(); got != "replacement-failed" {
		t.Fatalf("stop = %q", got)
	}
	if n := len(s.seqsOfKind("replacement")); n != 1 || len(s.inv.submitted()) != 0 {
		t.Errorf("%d replacements, %d inverses: there are no further rounds", n, len(s.inv.submitted()))
	}
}

func TestRecovery_SourceRevisionOffHistoryRefused(t *testing.T) { // REC-2, SEC-11
	t.Parallel()
	s := newScene(t, nil)
	s.exclude = func(req union.CandidateRequest) (union.Candidate, error) {
		if !slices.Equal(req.Excludes, []string{sha(5)}) {
			return union.Candidate{}, errNoBuild
		}
		return union.Candidate{SHA: sha(7), ArtifactDigest: digest(7)}, nil
	}
	s.trees.set(sha(7), mkTree(t, s.flags))
	s.anc.denyPair(sha(5), sha(7)) // it lacks the culprit and contains the failed train's commits
	s.anc.denyPair(sha(7), sha(6)) // but it is not an ancestor of the failed commit: it is off its history
	s.until(150, "an inverse is submitted", func() bool { return len(s.inv.submitted()) > 0 })
	rec := s.recovery(2)
	if rec.Phase != "inverse" || rec.Method != "inverse" {
		t.Errorf("recovery = phase %q, method %q, want the inverse", rec.Phase, rec.Method)
	}
	for _, seq := range s.seqsOfKind("replacement") {
		if s.train(seq).Candidate.SHA == sha(7) {
			t.Errorf("replacement %d runs on the off-history build", seq)
		}
	}
	if got := s.audits("change-ejected"); len(got) != 0 {
		t.Errorf("change-ejected audits = %+v", got)
	}
	if x := s.sched(); x.LastEligible != nil && s.train(x.LastEligible.Seq).Candidate.SHA == sha(7) {
		t.Errorf("LastEligible = %+v is on the off-history build", x.LastEligible)
	}
}
