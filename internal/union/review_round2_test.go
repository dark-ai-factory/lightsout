// Copyright 2026 The Lightsout Authors
// SPDX-License-Identifier: Apache-2.0

package union_test

import (
	"bytes"
	"errors"
	"maps"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/elliott-davis/lightsout/internal/candidate"
	"github.com/elliott-davis/lightsout/internal/install"
	"github.com/elliott-davis/lightsout/internal/union"
)

// exactFlags are the variants of the exact manifest of the train, from the jobs dispatched for it.
func (r *rig) exactFlags(train trainView) map[string]string {
	r.t.Helper()
	got := map[string]string{}
	jobs := r.jobsOf(train.ID)
	for i := range jobs {
		if j := &jobs[i]; j.Manifest == train.Legs["exact"] {
			for _, f := range j.Flags {
				got[f.Key] = f.Variant
			}
		}
	}
	return got
}

// A proposal with no values leaves the failed exact configuration's own values empty: the replacement is still built
// from them (REC-1).
func TestRecovery_EmptyProposalValuesDoNotPanic(t *testing.T) { // REC-1
	t.Parallel()
	r, a, b, c := threeFeatures(t)
	refs := []union.FeatureRef{}
	for _, f := range []*feature{a, b, c} {
		refs = append(refs, union.FeatureRef{Node: f.issue.NodeID, Number: f.issue.Number})
	}
	if err := r.svc.Propose(t.Context(), r.repo, union.ProposalRequest{Ref: "none", Members: refs, Values: map[string]string{}}); err != nil {
		t.Fatal(err)
	}
	r.startTrain()
	r.ci(failsWhen("prereq"))
	r.settled()
	rec := r.recovery(1)
	if rec.Kind != "switched" || rec.Phase != "recovered" || len(rec.Culprits) != 1 || rec.Culprits[0].Node != c.issue.NodeID {
		t.Fatalf("recovery = %+v (stop %q)", rec, r.stopReason())
	}
	repl := r.train(r.sched().Seq)
	if repl.Kind != "replacement" || repl.State != "qualified" || !slices.Equal(repl.Ejects, []string{c.issue.NodeID}) {
		t.Fatalf("replacement = %+v", repl)
	}
	if got := r.exactFlags(repl)["prereq"]; got != "off" {
		t.Errorf("the replacement's exact manifest has prereq = %q, want off", got)
	}
}

// hourlyUntilStopOf re-reads an hour apart until the line stops. It fails when the
// line does not stop within the limit.
func (r *rig) hourlyUntilStopOf(limit int) {
	r.t.Helper()
	for range limit {
		r.clock.Advance(time.Hour)
		r.mustReread()
		if r.sched().Stop != nil {
			return
		}
	}
	r.t.Fatalf("the line did not stop in %d hours: schedule %+v", limit, r.sched())
}

// assertStoppedWithOnePage checks what a stop on a port that failed leaves: the owner paged once, once audited as failing.
func (r *rig) assertStoppedWithOnePage(reason string) {
	r.t.Helper()
	if got := r.stopReason(); got != reason {
		r.t.Fatalf("stop = %q, want %q", got, reason)
	}
	r.tick()
	r.tick()
	if pages := r.pager.lineStopPages(); len(pages) != 1 || pages[0].Stop.Reason != reason {
		r.t.Errorf("pages = %+v, want one for %s", pages, reason)
	}
	if got := r.audits("recovery-port-failing"); len(got) != 1 {
		r.t.Errorf("recovery-port-failing audits = %+v, want one", got)
	}
}

// A tree that cannot be read is no verdict: the recovery waits for it, and stops the line only when that lasts the
// timeout (REC-4).
func TestRecovery_MatrixThatCannotBeBuiltStopsAtTheTimeout(t *testing.T) { // REC-4, REC-1, REC-2
	t.Parallel()
	t.Run("a switched probe", func(t *testing.T) {
		t.Parallel()
		r, _, _, _ := threeFeatures(t)
		r.ci(failsWhen("featB"))
		r.startTrain()
		r.until(60, "the recovery began", func() bool { return r.sched().Recovery != "" && r.sched().Current == "" })
		// The failed train's own tree was read: only the probes' sources fail now.
		r.trees.failAt(r.train(1).Candidate.SHA, errors.New("secret tree store is down"))
		r.until(10, "the failure is recorded", func() bool { return !r.recovery(1).PortFailingSince.IsZero() })
		first := r.recovery(1).PortFailingSince
		r.hourlyUntilStopOf(80)
		if lasted := r.sched().Stop.Since.Sub(first); lasted < union.DefaultArtifactTimeout {
			t.Errorf("the line stopped %v after the first failure, want at least %v", lasted, union.DefaultArtifactTimeout)
		}
		if len(r.seqsOfKind("probe")) != 0 {
			t.Error("a probe ran on a tree that could not be read")
		}
		r.assertStoppedWithOnePage("probe-rejected")
	})
	t.Run("an unflagged inverse replacement", func(t *testing.T) {
		t.Parallel()
		s := newScene(t, nil)
		s.mergeBuild()
		s.mergedStatus()
		s.trees.failAt(sha(9), errors.New("secret tree store is down"))
		s.until(150, "the failure is recorded", func() bool { return s.hasRecovery(2) && !s.recovery(2).PortFailingSince.IsZero() })
		first := s.recovery(2).PortFailingSince
		s.hourlyUntilStopOf(80)
		if lasted := s.sched().Stop.Since.Sub(first); lasted < union.DefaultArtifactTimeout {
			t.Errorf("the line stopped %v after the first failure, want at least %v", lasted, union.DefaultArtifactTimeout)
		}
		s.assertStoppedWithOnePage("replacement-failed")
		if len(s.seqsOfKind("replacement")) != 0 {
			t.Error("a replacement ran on a tree that could not be read")
		}
	})
}

// The decision to use an inverse is committed before the port is asked: a Submit whose answer is lost is asked again with
// the same key, and a build of the source revision that turns up in between is not taken instead (REC-2, REC-3).
func TestRecovery_InverseDecisionSurvivesALostSubmit(t *testing.T) { // REC-2, REC-3
	t.Parallel()
	s := newScene(t, nil)
	s.mergeBuild()
	s.mergedStatus()
	failed := false
	s.inv.answerSubmit(func(req union.InverseRequest) (union.InverseStatus, error) {
		if !failed {
			failed = true
			return union.InverseStatus{}, errors.New("the answer was lost")
		}
		return union.InverseStatus{Attempt: req.Attempt, State: union.InversePending}, nil
	})
	s.until(100, "the inverse is asked for", func() bool { return len(s.inv.submitted()) >= 1 })
	if rec := s.recovery(2); rec.Phase != "inverse" || rec.Method != "inverse" {
		t.Fatalf("recovery = %+v: the decision to use an inverse was not committed", rec)
	}
	// A build without the culprit exists now: the recovery already chose, and does not look again.
	s.withoutC2()
	s.untilRecovered()
	rec := s.recovery(2)
	if rec.Method != "inverse" || rec.Inverse == nil || rec.Inverse.MergeSHA != sha(9) || rec.Phase != "recovered" {
		t.Fatalf("recovery = %+v", rec)
	}
	subs := s.inv.submitted()
	if len(subs) < 2 || subs[0].Key != subs[1].Key || subs[0].Attempt != 1 || subs[1].Attempt != 1 {
		t.Errorf("submissions = %+v, want the same attempt and key asked for again", subs)
	}
	excludes := 0
	for _, req := range s.cands.requests() {
		if len(req.Excludes) > 0 {
			excludes++
		}
	}
	if excludes != 1 {
		t.Errorf("%d builds without the culprit were asked for: the source revision is not consulted again once an inverse is chosen", excludes)
	}
	if repl := s.train(s.sched().Seq); repl.Kind != "replacement" || repl.Candidate.SHA != sha(9) {
		t.Errorf("replacement = %+v, want the inverse's merge", repl)
	}
	if got := s.audits("change-ejected"); len(got) != 1 || got[0].Attrs["method"] != "inverse" {
		t.Errorf("change-ejected audits = %+v", got)
	}
}

// The inverse's status is read as before, but a repair is recorded as intended and asked for by the next re-read: the
// install default of three retries is one inverse and three repairs, and then the line stops (REC-3).
func TestRecovery_DefaultRetriesAskFourTimes(t *testing.T) { // REC-3
	t.Parallel()
	s := newScene(t, nil)
	if s.cfg.InverseRetries != install.DefaultInverseRetries {
		t.Fatalf("the rig's retries = %d, want the install default %d", s.cfg.InverseRetries, install.DefaultInverseRetries)
	}
	if install.MaxInverseRetries != union.MaxInverseRetries {
		t.Fatalf("install allows %d retries, the recovery row remembers %d", install.MaxInverseRetries, union.MaxInverseRetries)
	}
	s.inv.answerStatus(func(req union.InverseRequest) (union.InverseStatus, error) {
		return union.InverseStatus{Attempt: req.Attempt, State: union.InverseConflict}, nil
	})
	s.untilStopped()
	if got := s.stopReason(); got != "inverse-conflict-cap" {
		t.Fatalf("stop = %q", got)
	}
	subs := s.inv.submitted()
	if len(subs) != 4 {
		t.Fatalf("%d submissions, want 1 inverse and 3 repairs", len(subs))
	}
	for i, req := range subs {
		if req.Attempt != i+1 {
			t.Errorf("submission %d is attempt %d", i, req.Attempt)
		}
	}
	if len(s.audits("inverse-repair-requested")) != 3 {
		t.Errorf("repair audits = %d, want 3", len(s.audits("inverse-repair-requested")))
	}
}

// A list longer than the limit is refused for its length alone, before a single change of it is looked at (SEC-1, REC-2).
func TestRecovery_TooManyChangesStopsBeforeValidation(t *testing.T) { // REC-2, SEC-1
	t.Parallel()
	s := newScene(t, func(s *scene) {
		s.changes = nil
		for range union.MaxSuspects + 1 {
			s.changes = append(s.changes, union.Change{Number: -1, SHA: "not a commit"})
		}
	})
	s.untilStopped()
	if got := s.stopReason(); got != "too-many-changes" {
		t.Fatalf("stop = %q, want too-many-changes", got)
	}
	if len(s.audits("recovery-port-failing")) != 0 {
		t.Error("the list was waited out as a port failure")
	}
}

// An explicit value of the proposal that equals a flag's untargeted default at the failed revision is kept by the
// recovery as the proposer set it, so a replacement on another revision, where the default is another, serves it (REC-2).
func TestRecovery_UnflaggedReplacementKeepsExplicitProposalValues(t *testing.T) { // REC-2
	t.Parallel()
	s := newScene(t, func(s *scene) {
		// S is off by default at the base and at C2 and C3, on at C1: the change that fails flips the default.
		s.flags["S"] = offBool
		for _, c := range []string{sha(3), sha(5), sha(6), sha(9)} {
			s.trees.set(c, mkTree(t, s.flags))
		}
		onFlags := maps.Clone(s.flags)
		onFlags["S"] = onBool
		s.trees.set(sha(4), mkTree(t, onFlags))
		s.beforeStart = func(s *scene) {
			err := s.svc.Propose(t.Context(), s.repo, union.ProposalRequest{
				Ref: "explicit-s", Members: []union.FeatureRef{{Node: s.e.issue.NodeID, Number: s.e.issue.Number}},
				Values: map[string]string{"S": "off"},
			})
			if err != nil {
				t.Fatal(err)
			}
		}
	})
	s.withoutC2()
	s.untilRecovered()
	rec := s.recovery(2)
	if rec.Kind != "unflagged" || rec.Phase != "recovered" || rec.Method != "source-revision" {
		t.Fatalf("recovery = %+v (stop %q)", rec, s.stopReason())
	}
	if rec.Target["S"] != "off" {
		t.Errorf("the recovery's target = %v, want the proposal's S = off", rec.Target)
	}
	repl := s.train(s.sched().Seq)
	if repl.Kind != "replacement" || repl.State != "qualified" || repl.Candidate.SHA != sha(4) {
		t.Fatalf("replacement = %+v", repl)
	}
	if got := s.exactFlags(repl)["S"]; got != "off" {
		t.Errorf("the replacement's exact manifest has S = %q, want off as the proposal set it", got)
	}
}

// assertStopNamesChecks checks that the stop row and the page of the line stop name the checks.
func (r *rig) assertStopNamesChecks(want []string) {
	r.t.Helper()
	st := r.sched().Stop
	if st == nil {
		r.t.Fatal("the line is not stopped")
	}
	if !slices.Equal(st.FailingChecks, want) {
		r.t.Errorf("the stop row names checks %v, want %v", st.FailingChecks, want)
	}
	r.tick()
	r.tick()
	pages := r.pager.lineStopPages()
	if len(pages) != 1 || !slices.Equal(pages[0].Stop.FailingChecks, want) {
		r.t.Errorf("pages = %+v, want one naming %v", pages, want)
	}
}

// A probe's own failing checks are named by the stop it causes, besides those of the failed train (REC-4).
func TestRecovery_StopNamesTheChecksOfTheProbe(t *testing.T) { // REC-4
	t.Parallel()
	t.Run("a switched probe with every switch off still fails", func(t *testing.T) {
		t.Parallel()
		r := newRig(t)
		a := r.newFeature("a", "featA")
		b := r.newFeature("b", "featB")
		r.pass(a, "run-a")
		r.pass(b, "run-b")
		r.ci(func(j union.Job) candidate.Conclusion {
			switch {
			case j.Gate.CheckID == "unit" && flagVariant(j, "featB") == "on" && j.Train == trainID(r, 1):
				return candidate.ConclusionFailure
			case j.Train != trainID(r, 1) && (j.Gate.CheckID == "e2e" || j.Gate.CheckID == "unit"):
				// The probe fails the gate the failed train failed, and another one besides.
				return candidate.ConclusionFailure
			}
			return candidate.ConclusionSuccess
		})
		r.startTrain()
		for range 80 {
			if r.sched().Stop != nil {
				break
			}
			r.clock.Advance(7 * time.Hour)
			r.mustReread()
		}
		if got := r.stopReason(); got != "inconclusive-switches-off" {
			t.Fatalf("stop = %q", got)
		}
		r.assertStopNamesChecks([]string{"e2e", "unit"})
	})
	t.Run("an unflagged base that fails under a moved policy", func(t *testing.T) {
		t.Parallel()
		s := newScene(t, func(s *scene) {
			s.pol.set(policyView(sha(20), sha(11), unionGate("unit", sha(12), true), unionGate("e2e", sha(13), true), unionGate("lint", sha(14), false)))
			s.setActive(sha(20))
		})
		// The base fails another check than the failed train's.
		s.ci(func(j union.Job) candidate.Conclusion {
			switch {
			case j.Gate.CheckID == "unit" && s.bad[j.Source]:
				return candidate.ConclusionFailure
			case j.Source == sha(3) && (j.Gate.CheckID == "e2e" || j.Gate.CheckID == "unit"):
				return candidate.ConclusionFailure
			}
			return candidate.ConclusionSuccess
		})
		s.untilStopped()
		if got := s.stopReason(); got != "eligible-base-fails" {
			t.Fatalf("stop = %q", got)
		}
		s.assertStopNamesChecks([]string{"e2e", "unit"})
	})
}

// The page and the stop of a line left stopped after an upgrade name the last train that qualified, though the schedule
// never remembered one (REC-4).
func TestUpgrade_StopNamesTheLastEligibleOfTheIndex(t *testing.T) { // REC-4
	t.Parallel()
	upgraded := func(t *testing.T, mut func(r *rig)) (*rig, trainView) {
		t.Helper()
		r := newRig(t)
		if mut != nil {
			mut(r)
		}
		r.newFeature("a", "featA")
		loadUpgradeFixture(t, r)
		base := r.train(1)
		b := r.newFeature("b", "featB")
		r.pass(b, "run-b")
		r.clock.Advance(3 * time.Hour)
		return r, base
	}
	assertNamesBase := func(t *testing.T, r *rig, base trainView, reason string) {
		t.Helper()
		st := r.sched().Stop
		if st == nil || st.Reason != reason || st.LastEligible != base.Legs["exact"] {
			t.Fatalf("stop = %+v, want %s naming the base %s", st, reason, base.Legs["exact"])
		}
		r.tick()
		if pages := r.pager.lineStopPages(); len(pages) != 1 || pages[0].Stop.LastEligibleManifest != base.Legs["exact"] {
			t.Errorf("pages = %+v, want the base's exact manifest %s", pages, base.Legs["exact"])
		}
	}
	t.Run("a switched failure", func(t *testing.T) {
		t.Parallel()
		r, base := upgraded(t, nil)
		r.ci(func(j union.Job) candidate.Conclusion {
			switch {
			case j.Gate.CheckID == "unit" && flagVariant(j, "featB") == "on" && j.Train == trainID(r, 2):
				return candidate.ConclusionFailure
			case j.Train != trainID(r, 2) && (j.Gate.CheckID == "e2e" || j.Gate.CheckID == "unit"):
				return candidate.ConclusionFailure
			}
			return candidate.ConclusionSuccess
		})
		r.startTrain()
		for range 80 {
			if r.sched().Stop != nil {
				break
			}
			r.clock.Advance(7 * time.Hour)
			r.mustReread()
		}
		assertNamesBase(t, r, base, "inconclusive-switches-off")
	})
	t.Run("an all-off-only failure", func(t *testing.T) {
		t.Parallel()
		r, base := upgraded(t, func(r *rig) {
			// B is on by default, so all-off differs from the release defaults and is the only leg that fails.
			r.flags["featB"] = onBool
			r.trees.set(sha(3), mkTree(t, r.flags))
		})
		r.ci(unitFails(func(j union.Job) bool { return flagVariant(j, "featB") == "off" }))
		r.startTrain()
		for range 80 {
			if r.sched().Stop != nil {
				break
			}
			r.clock.Advance(7 * time.Hour)
			r.mustReread()
		}
		assertNamesBase(t, r, base, "inconclusive-all-off")
	})
}

// A recovery that stopped with a replacement that blocked announces nothing, whatever the schedule says is owed: a label
// and a receipt are written to the forge only for a replacement that qualified (SEC-10, SEC-11, REC-1).
func TestRecovery_OwedAnnouncementOfAStoppedRecoveryPostsNothing(t *testing.T) { // REC-1, SEC-11
	t.Parallel()
	s := newScene(t, nil)
	s.mergeBuild()
	s.mergedStatus()
	s.bad[sha(9)] = true // the replacement fails
	s.untilStopped()
	rec := s.recovery(2)
	if rec.Phase != "stopped" || rec.Replacement == "" {
		t.Fatalf("recovery = %+v", rec)
	}
	s.tick()
	s.tick()
	s.tamper("sched:"+repoHex(s.repo), func(m jsonObject) { m.set("owed", []string{rec.ID}) })
	s.clock.Advance(time.Hour)
	s.mustReread()
	cs, _ := s.fg.ListComments(t.Context(), s.repo, s.culprit().Number)
	is, _ := s.fg.GetIssue(t.Context(), s.repo, s.culprit().Number)
	if len(cs) != 0 || slices.Contains(is.Labels, "lightsout:union-ejected") {
		t.Errorf("the culprit was answered: comments %+v, labels %v", cs, is.Labels)
	}
	if got := s.audits("ejection-announcement-lost"); len(got) != 1 {
		t.Errorf("ejection-announcement-lost audits = %+v, want one", got)
	}
	if got := s.sched().Owed; len(got) != 0 {
		t.Errorf("owed = %v, want it given up", got)
	}
}

// A normal train never runs beside a recovery: a kind-less running row while the schedule points at a probing recovery is
// damage, and writes nothing a qualified train writes (REC-4, SEC-11).
func TestRecovery_NormalTrainAlongsideRecoveryStopsTheLine(t *testing.T) { // REC-4
	t.Parallel()
	r, a, b, c := threeFeatures(t)
	r.ci(failsWhen("featB"))
	r.startTrain()
	r.until(60, "a probe is running", func() bool { return r.sched().Recovery != "" && r.sched().Current != "" })
	probe := r.sched().Current
	r.tamper("train:"+repoHex(r.repo)+":"+probe[strings.LastIndex(probe, ":")+1:], func(m jsonObject) {
		delete(m.m, "kind")
		delete(m.m, "recovery")
	})
	featRow := func(f *feature) string {
		row, ok := r.rowRaw("feat:" + repoHex(r.repo) + ":" + nodeHash(f.issue.NodeID))
		if !ok {
			return ""
		}
		return string(row.Payload)
	}
	before := map[string]string{}
	for _, f := range []*feature{a, b, c} {
		before[f.key] = featRow(f)
	}
	r.mustReread()
	if got := r.stopReason(); got != "recovery-row-damaged" {
		t.Fatalf("stop = %q (schedule %+v)", got, r.sched())
	}
	for _, f := range []*feature{a, b, c} {
		if featRow(f) != before[f.key] {
			t.Errorf("the feature row of %s was written", f.key)
		}
		if slices.Contains(r.labels(f), "lightsout:union-qualified") {
			t.Errorf("%s is labelled qualified", f.key)
		}
	}
	for seq := 2; r.hasTrain(seq); seq++ {
		if _, ok := r.rowRaw("qual:" + repoHex(r.repo) + ":" + strings.TrimPrefix(r.train(seq).Legs["exact"], "sha256:")); ok && r.train(seq).State == "qualified" {
			t.Errorf("train %d qualified", seq)
		}
	}
}

// A train that was running when the upgrade came has no epoch: what it recorded predates the live-failing-job rule, so it
// is no definite evidence, and the train blocks as before without starting a recovery (SEC-11, REC-1).
func TestUpgrade_PreEpochFailureStartsNoRecovery(t *testing.T) { // REC-1, SEC-11
	t.Parallel()
	r, _ := oneFeatureTrain(t)
	r.startTrain()
	r.tamper("train:"+repoHex(r.repo)+":1", func(m jsonObject) {
		delete(m.m, "epoch")
		jobs, ok := m.m["jobs"].([]any)
		if !ok || len(jobs) == 0 {
			t.Fatal("the train has no jobs")
		}
		for _, j := range jobs {
			job, isObject := j.(map[string]any)
			if !isObject {
				t.Fatal("a job is not an object")
			}
			job["recorded"] = map[string]any{"conclusion": "failure", "evidence": "legacy-ci"}
		}
	})
	r.tamper("sched:"+repoHex(r.repo), func(m jsonObject) { delete(m.m, "epoch") })
	r.mustReread()
	r.wantState(1, "blocked")
	if s := r.sched(); s.Recovery != "" || s.Stop != nil || r.hasRecovery(1) || len(r.audits("recovery-started")) != 0 || len(r.seqsOfKind("probe")) != 0 {
		t.Errorf("a recovery started on a failure that predates the epoch: %+v", s)
	}
}

// A schedule row with no version, a null one or one that is not an integer is broken and rebuilt with a stop; an integer
// version that is not this one fails closed and is never overwritten (REC-4).
func TestSchedule_MissingVersionRebuiltOtherVersionFailsClosed(t *testing.T) { // REC-4
	t.Parallel()
	setup := func(t *testing.T) *rig {
		t.Helper()
		r, _ := oneFeatureTrain(t)
		r.startTrain()
		r.ci(allSuccess)
		r.finishTrain()
		return r
	}
	for name, payload := range map[string]string{
		"no fields":        `{}`,
		"a null version":   `{"v":null,"repo":"x"}`,
		"a string version": `{"v":"1"}`,
		"a fractional one": `{"v":1.5}`,
	} {
		t.Run(name, func(t *testing.T) {
			t.Parallel()
			r := setup(t)
			r.rawPut("sched:"+repoHex(r.repo), []byte(payload))
			r.mustReread()
			if s := r.sched(); s.Stop == nil || s.Stop.Reason != "schedule-damaged" {
				t.Fatalf("schedule = %+v, want it rebuilt with a schedule-damaged stop", s)
			}
			r.tick()
			if pages := r.pager.lineStopPages(); len(pages) != 1 || pages[0].Stop.Reason != "schedule-damaged" {
				t.Errorf("pages = %+v, want one", pages)
			}
		})
	}
	t.Run("another integer version", func(t *testing.T) {
		t.Parallel()
		r := setup(t)
		id := "sched:" + repoHex(r.repo)
		r.rawPut(id, []byte(`{"v":2}`))
		before := bytes.Clone(r.rowBytes(id))
		for range 3 {
			r.clock.Advance(3 * time.Hour)
			if err := r.reread(); !errors.Is(err, union.ErrCorrupt) {
				t.Fatalf("reread = %v, want ErrCorrupt", err)
			}
		}
		r.assertFailsClosed(id, before)
	})
}

// The receipt of a replacement names the recovery configuration it ran, not the factory default (REC-1).
func TestRecovery_ReplacementReceiptNamesTheRecoveryConfiguration(t *testing.T) { // REC-1
	t.Parallel()
	r, a, _, _ := threeFeatures(t)
	r.ci(failsWhen("featB"))
	r.startTrain()
	r.settled()
	repl := r.train(r.sched().Seq)
	if repl.Kind != "replacement" || repl.State != "qualified" {
		t.Fatalf("replacement = %+v", repl)
	}
	found := false
	for _, c := range r.comments(a) {
		if !strings.HasPrefix(c.Body, repl.marker("qualified")) {
			continue
		}
		found = true
		if strings.Contains(c.Body, "factory default") {
			t.Errorf("the receipt of the replacement names the factory default:\n%s", c.Body)
		}
		if !strings.Contains(c.Body, "configuration: recovery") || !strings.Contains(c.Body, repl.Legs["exact"]) {
			t.Errorf("the receipt does not name the recovery configuration and its exact manifest:\n%s", c.Body)
		}
	}
	if !found {
		t.Error("the replacement posted no receipt on A")
	}
}

// Ejection happens only through a replacement proved to exclude the commit: a culprit that left the queue or was labelled
// ejected by someone else is not taken as ejected (REC-2).
func TestRecovery_ChangeNotEjectedBeforeAProvedReplacement(t *testing.T) { // REC-2
	t.Parallel()
	s := newScene(t, nil)
	s.until(100, "the inverse is asked for", func() bool { return len(s.inv.submitted()) > 0 })
	if err := s.fg.AddLabels(t.Context(), s.repo, s.culprit().Number, "lightsout:union-ejected"); err != nil {
		t.Fatal(err)
	}
	for range 20 {
		s.tick()
	}
	if len(s.audits("change-ejected")) != 0 || len(s.seqsOfKind("replacement")) != 0 || s.sched().Stop != nil {
		t.Fatalf("a change was ejected or replaced with no build that excludes it: audits %d, replacements %v, stop %q",
			len(s.audits("change-ejected")), s.seqsOfKind("replacement"), s.stopReason())
	}
	s.mergeBuild()
	s.mergedStatus()
	s.untilRecovered()
	repl := s.train(s.sched().Seq)
	if repl.Kind != "replacement" || repl.State != "qualified" || repl.Candidate.SHA != sha(9) {
		t.Fatalf("replacement = %+v", repl)
	}
	if got := s.audits("change-ejected"); len(got) != 1 || got[0].Attrs["replacement_sha"] != sha(9) {
		t.Errorf("change-ejected audits = %+v, want one through the proved replacement", got)
	}
}

// A replacement whose artifact the verifier refuses never starts: the line stops (REC-2, REC-3).
func TestRecovery_UnverifiedReplacementArtifactStopsTheLine(t *testing.T) { // REC-2, REC-3
	t.Parallel()
	s := newScene(t, nil)
	s.mergeBuild()
	s.mergedStatus()
	s.ver.mu.Lock()
	s.ver.denyDigest = digest(9)
	s.ver.mu.Unlock()
	s.untilStopped()
	if got := s.stopReason(); got != "replacement-failed" {
		t.Fatalf("stop = %q", got)
	}
	if len(s.seqsOfKind("replacement")) != 0 || len(s.audits("change-ejected")) != 0 {
		t.Error("a replacement ran on an artifact the verifier refused")
	}
	s.tick()
	s.tick()
	if pages := s.pager.lineStopPages(); len(pages) != 1 || pages[0].Stop.Reason != "replacement-failed" {
		t.Errorf("pages = %+v, want one", pages)
	}
}
