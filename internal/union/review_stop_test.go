// Copyright 2026 The Lightsout Authors
// SPDX-License-Identifier: Apache-2.0

package union_test

import (
	"bytes"
	"slices"
	"strconv"
	"strings"
	"testing"
	"time"

	"github.com/elliott-davis/lightsout/internal/candidate"
	"github.com/elliott-davis/lightsout/internal/union"
)

// The page of an all-off stop names the checks that failed, fixed when the stop was made (REC-4).
func TestLineStop_AllOffStopPageNamesFailingChecks(t *testing.T) { // REC-4
	t.Parallel()
	tc := inconclusiveCases()["inconclusive-all-off"]
	r := newRigWith(t, rigOpts{cfg: tc.cfg})
	r.flags["featA"] = onBool
	r.trees.set(sha(3), mkTree(t, r.flags))
	a := r.newFeature("a", "featA")
	b := r.newFeature("b", "featB")
	r.pass(a, "run-a")
	r.pass(b, "run-b")
	tc.setup(r, a, b)
	r.startTrain()
	for range 80 {
		if r.sched().Stop != nil {
			break
		}
		r.clock.Advance(7 * time.Hour)
		r.mustReread()
	}
	if got := r.stopReason(); got != "inconclusive-all-off" {
		t.Fatalf("stop = %q", got)
	}
	r.tick()
	pages := r.pager.lineStopPages()
	if len(pages) != 1 || !slices.Equal(pages[0].Stop.FailingChecks, []string{"unit"}) {
		t.Fatalf("pages = %+v, want one that names the unit check", pages)
	}
}

// The page of a stop on a failed replacement names the checks of the original failure and those the replacement failed
// (REC-4).
func TestLineStop_ReplacementFailureNamesBothChecks(t *testing.T) { // REC-4
	t.Parallel()
	r, _, _, _ := threeFeatures(t)
	r.ci(failsWhen("featB"))
	r.startTrain()
	r.until(60, "the replacement runs", func() bool {
		s := r.sched()
		return s.Current != "" && r.train(s.Seq).Kind == "replacement"
	})
	// The replacement fails another check than the original.
	r.ci(func(j union.Job) candidate.Conclusion {
		if j.Gate.CheckID == "e2e" {
			return candidate.ConclusionFailure
		}
		return candidate.ConclusionSuccess
	})
	r.settled()
	if got := r.stopReason(); got != "replacement-failed" {
		t.Fatalf("stop = %q", got)
	}
	r.tick()
	pages := r.pager.lineStopPages()
	if len(pages) != 1 || !slices.Equal(pages[0].Stop.FailingChecks, []string{"e2e", "unit"}) {
		t.Fatalf("pages = %+v, want both checks", pages)
	}
	// The attempts list each probe with the switches it had on, and the replacement with its exact manifest and verdict.
	rec := r.recovery(1)
	var probes, replacements int
	for _, a := range pages[0].Stop.Attempts {
		switch a.Kind {
		case "probe", "confirming-probe", "solo-probe":
			if a.Train != rec.Probes[probes].Train || a.Manifest != rec.Probes[probes].Manifest || !slices.Equal(a.Switches, rec.Probes[probes].Switches) {
				t.Errorf("probe attempt %d = %+v, want %+v", probes, a, rec.Probes[probes])
			}
			probes++
		case "replacement":
			replacements++
			repl := r.train(seqOfTrain(t, rec.Replacement))
			if a.Train != rec.Replacement || a.Manifest != repl.Legs["exact"] || a.Verdict != "blocked" || len(a.Switches) == 0 {
				t.Errorf("replacement attempt = %+v, want exact manifest %s, blocked", a, repl.Legs["exact"])
			}
		}
	}
	if probes != len(rec.Probes) || replacements != 1 {
		t.Errorf("%d probes and %d replacements listed, want %d and 1", probes, replacements, len(rec.Probes))
	}
}

func seqOfTrain(t *testing.T, id string) int {
	t.Helper()
	i := strings.LastIndexByte(id, ':')
	n, err := strconv.Atoi(id[i+1:])
	if err != nil {
		t.Fatal(err)
	}
	return n
}

// A stopped line starts a train again when the install revision alone changed (REC-4).
func TestLineStop_InstallRevisionChangeRestartsTheLine(t *testing.T) { // REC-4
	t.Parallel()
	s := stoppedScene(t)
	s.tick()
	seq := s.sched().Seq
	s.pol.set(policyView(sha(10), sha(21), unionGate("unit", sha(12), true), unionGate("e2e", sha(13), true), unionGate("lint", sha(14), false)))
	for range 3 {
		s.clock.Advance(3 * time.Hour)
		s.mustReread()
	}
	if s.sched().Seq == seq {
		t.Errorf("a changed install revision started no train: seq still %d", seq)
	}
}

// A train started on a changed candidate that blocks again is not tried again on the same inputs, and a later candidate is
// tried (REC-4).
func TestLineStop_ResumeThatBlockedIsNotRerun(t *testing.T) { // REC-4
	t.Parallel()
	s := stoppedScene(t)
	s.tick()
	s.failedSHA = sha(7)
	s.trees.set(sha(7), mkTree(t, s.flags))
	s.built[sha(7)] = digest(7)
	s.bad[sha(7)] = true
	stopSeq := s.sched().Seq
	s.until(60, "a train runs on the new candidate", func() bool { return s.sched().Seq == stopSeq+1 && s.sched().Current == "" })
	if got := s.train(stopSeq + 1); got.State != "blocked" || got.RecoveryStarted {
		t.Fatalf("train = %+v", got)
	}
	blocked := s.sched().Seq
	for range 3 {
		s.clock.Advance(3 * time.Hour)
		s.mustReread()
		if s.sched().Seq != blocked || s.sched().Current != "" {
			t.Fatalf("schedule = %+v: the inputs that blocked were tried again", s.sched())
		}
	}
	if s.sched().Stop == nil {
		t.Fatal("the stop was lifted by a train that blocked")
	}
	// A third candidate is another input.
	s.failedSHA = sha(8)
	s.trees.set(sha(8), mkTree(t, s.flags))
	s.built[sha(8)] = digest(8)
	s.bad[sha(8)] = true
	s.clock.Advance(3 * time.Hour)
	s.mustReread()
	if s.sched().Seq != blocked+1 {
		t.Errorf("schedule = %+v: a new candidate started no train", s.sched())
	}
}

// A recovery row that breaks what its kind relies on is damaged: the line stops, and nothing indexes past a list
// (REC-4).
func TestLineStop_PlantedRecoveryRowStopsTheLine(t *testing.T) { // REC-4
	t.Parallel()
	tests := map[string]func(m jsonObject){
		"a search bound past the changes":         func(m jsonObject) { m.set("hi", 99) },
		"an inverse phase with no change":         func(m jsonObject) { m.set("phase", "inverse") },
		"a switch-off method on an unflagged":     func(m jsonObject) { m.set("method", "switch-off") },
		"a source-revision method with no change": func(m jsonObject) { m.set("method", "source-revision") },
	}
	for name, edit := range tests {
		t.Run(name, func(t *testing.T) {
			t.Parallel()
			s := newScene(t, nil)
			s.until(30, "the recovery began", func() bool { return s.hasRecovery(2) && s.sched().Recovery != "" })
			id := "rec:" + repoHex(s.repo) + ":2"
			s.tamper(id, edit)
			before := bytes.Clone(s.rowBytes(id))
			s.mustReread()
			if got := s.stopReason(); got != "recovery-row-damaged" {
				t.Fatalf("stop = %q", got)
			}
			if !bytes.Equal(before, s.rowBytes(id)) {
				t.Error("the damaged recovery row was rewritten")
			}
			if len(s.inv.submitted()) != 0 {
				t.Error("an inverse was asked for on a damaged row")
			}
		})
	}
}

// A replacement of one recovery is not carried by another's: a schedule that points to a recovery that already ended while
// the replacement of a later one runs stops the line, and ejects nothing (REC-4).
func TestLineStop_ReplacementOfAnotherRecoveryStopsTheLine(t *testing.T) { // REC-4
	t.Parallel()
	r, _, _, _ := threeFeatures(t)
	r.ci(failsWhen("featB"))
	r.startTrain()
	r.settled()
	ejected := len(r.audits("feature-ejected"))
	if ejected != 1 || !r.hasRecovery(1) {
		t.Fatalf("the first recovery did not end in an ejection: %d", ejected)
	}
	// A new feature fails on its own switch: a second recovery runs a replacement.
	e := r.newFeature("e", "featA")
	r.pass(e, "run-e")
	r.ci(failsWhen("featA"))
	r.clock.Advance(3 * time.Hour)
	r.startTrain()
	r.until(80, "the second recovery's replacement runs", func() bool {
		s := r.sched()
		return s.Current != "" && r.train(s.Seq).Kind == "replacement"
	})
	if rec := r.sched().Recovery; rec == "" || rec == "r:"+repoHex(r.repo)+":1" {
		t.Fatalf("recovery = %q", rec)
	}
	// The schedule is made to point at the first recovery, which recovered.
	r.tamper("sched:"+repoHex(r.repo), func(m jsonObject) { m.set("recovery", "r:"+repoHex(r.repo)+":1") })
	r.mustReread()
	if got := r.stopReason(); got != "recovery-row-damaged" {
		t.Fatalf("stop = %q", got)
	}
	if got := len(r.audits("feature-ejected")); got != ejected {
		t.Errorf("%d feature-ejected audits, want the first recovery's %d alone", got, ejected)
	}
}

// A schedule's recovery pointer to a recovery that ended is damaged even while nothing runs (REC-4).
func TestLineStop_PointerToAnEndedRecoveryStopsTheLine(t *testing.T) { // REC-4
	t.Parallel()
	r, _, _, _ := threeFeatures(t)
	r.ci(failsWhen("featB"))
	r.startTrain()
	r.settled()
	r.tamper("sched:"+repoHex(r.repo), func(m jsonObject) { m.set("recovery", "r:"+repoHex(r.repo)+":1") })
	r.clock.Advance(time.Hour)
	r.mustReread()
	if got := r.stopReason(); got != "recovery-row-damaged" {
		t.Fatalf("stop = %q", got)
	}
}
