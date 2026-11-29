// Copyright 2026 The Lightsout Authors
// SPDX-License-Identifier: Apache-2.0

package union_test

import (
	"bytes"
	"errors"
	"slices"
	"strconv"
	"strings"
	"testing"
	"time"

	"github.com/elliott-davis/lightsout/internal/candidate"
	"github.com/elliott-davis/lightsout/internal/forge"
	"github.com/elliott-davis/lightsout/internal/union"
)

// forgeries are ways CI's word of a failure can lack what a failure needs: a live failing job of this job's commit.
func forgeries() map[string]func(ex *union.Execution) {
	return map[string]func(ex *union.Execution){
		"a failure with no jobs":                  func(ex *union.Execution) { ex.Jobs = nil },
		"a failure whose only live job succeeded": func(ex *union.Execution) { ex.Jobs[0].Conclusion = forge.ConclusionSuccess },
		"a failure whose newest attempt is a mismatch": func(ex *union.Execution) {
			ex.Configuration = "sha256:" + strings.Repeat("e", 64) // it ran another configuration
		},
		"a failure with a job on another commit": func(ex *union.Execution) { ex.Jobs[0].CandidateSHA = sha(15) },
	}
}

// failingExecution is CI's word that the job's gate failed, with the failing job behind it.
func failingExecution(repo forge.RepoID, j union.Job) union.Execution {
	return union.Execution{
		Gate: j.Gate, Source: j.Source, Artifact: j.Artifact, Configuration: j.Configuration, Conclusion: candidate.ConclusionFailure,
		Evidence: "ci-run-" + strconv.Itoa(j.Attempt),
		Jobs:     []forge.JobExecution{{Repo: repo, CandidateSHA: j.Source, Conclusion: forge.ConclusionFailure, RunID: "run-" + j.Key[len(j.Key)-6:], JobID: "job-1", RunAttempt: "1"}},
	}
}

// succeedingExecution is CI's word that the job's gate passed.
func succeedingExecution(repo forge.RepoID, j union.Job) union.Execution {
	ex := failingExecution(repo, j)
	ex.Conclusion, ex.Jobs[0].Conclusion = candidate.ConclusionSuccess, forge.ConclusionSuccess
	return ex
}

// switchedForged runs the three-feature scene whose B-on failure is forged, and returns the rig after a dozen re-reads.
func switchedForged(t *testing.T, forgery func(ex *union.Execution)) *rig {
	t.Helper()
	r, _, _, _ := threeFeatures(t)
	r.results.set(func(j union.Job) (union.Execution, bool) {
		if j.Gate.CheckID != "unit" || flagVariant(j, "featB") != "on" {
			return succeedingExecution(r.repo, j), true
		}
		ex := failingExecution(r.repo, j)
		forgery(&ex)
		return ex, true
	})
	r.startTrain()
	for range 12 {
		r.tick()
	}
	return r
}

// A failure with no live failing job behind it is no evidence about the code: it blocks, and starts no recovery (SEC-11,
// REC-1).
func TestRecovery_JoblessFailureStartsNoSwitchedRecovery(t *testing.T) { // SEC-11, REC-1
	t.Parallel()
	for name, forgery := range forgeries() {
		t.Run(name, func(t *testing.T) {
			t.Parallel()
			r := switchedForged(t, forgery)
			r.wantState(1, "blocked")
			if s := r.sched(); s.Recovery != "" || r.hasRecovery(1) || len(r.audits("recovery-started")) != 0 || len(r.seqsOfKind("probe")) != 0 {
				t.Errorf("a recovery started on forged evidence: %+v", s)
			}
		})
	}
}

// The same for the release defaults: no recovery, no port called (SEC-11, REC-2).
func TestRecovery_JoblessFailureStartsNoUnflaggedRecovery(t *testing.T) { // SEC-11, REC-2
	t.Parallel()
	for name, forgery := range forgeries() {
		t.Run(name, func(t *testing.T) {
			t.Parallel()
			s := newScene(t, nil)
			s.results.set(func(j union.Job) (union.Execution, bool) {
				if j.Gate.CheckID != "unit" || !s.bad[j.Source] {
					return succeedingExecution(s.repo, j), true
				}
				ex := failingExecution(s.repo, j)
				forgery(&ex)
				return ex, true
			})
			for range 12 {
				s.tick()
			}
			s.wantState(2, "blocked")
			if x := s.sched(); x.Recovery != "" || s.hasRecovery(2) || len(s.audits("recovery-started")) != 0 {
				t.Errorf("a recovery started on forged evidence: %+v", x)
			}
			if len(s.inv.submitted()) != 0 || len(s.rig.changes.calls) != 0 {
				t.Errorf("the ports were called: %d inverses, %d changes", len(s.inv.submitted()), len(s.rig.changes.calls))
			}
		})
	}
}

// A probe that fails on forged evidence is not a bad one: the verdict is inconclusive and no change is blamed (SEC-11, REC-2).
func TestRecovery_JoblessFailureOfAProbeIsNotBad(t *testing.T) { // SEC-11, REC-2
	t.Parallel()
	for name, forgery := range forgeries() {
		t.Run(name, func(t *testing.T) {
			t.Parallel()
			s := newScene(t, nil)
			s.results.set(func(j union.Job) (union.Execution, bool) {
				switch {
				case j.Gate.CheckID != "unit":
					return succeedingExecution(s.repo, j), true
				case j.Source == sha(4): // C1, an innocent commit, probed
					ex := failingExecution(s.repo, j)
					forgery(&ex)
					return ex, true
				case s.bad[j.Source]:
					return failingExecution(s.repo, j), true
				}
				return succeedingExecution(s.repo, j), true
			})
			s.untilStopped()
			if got := s.stopReason(); got != "probe-inconclusive" {
				t.Fatalf("stop = %q, want probe-inconclusive", got)
			}
			rec := s.recovery(2)
			if len(rec.Probes) != 1 || rec.Probes[0].Verdict != "inconclusive" {
				t.Errorf("probes = %+v, want the one inconclusive", rec.Probes)
			}
			if len(s.inv.submitted()) != 0 || len(s.audits("change-ejected")) != 0 {
				t.Error("an innocent change was blamed on forged evidence")
			}
		})
	}
}

// portCase is a port that fails or answers something malformed from the start of the recovery.
type portCase struct {
	reason  string
	timeout time.Duration
	mut     func(*scene)
	arm     func(*scene)
	// noProbes says the recovery never got as far as a probe.
	noProbes bool
}

func badAttempt(union.InverseRequest) (union.InverseStatus, error) {
	return union.InverseStatus{Attempt: 99, State: union.InversePending}, nil
}

func inverseDown(union.InverseRequest) (union.InverseStatus, error) {
	return union.InverseStatus{}, errors.New("secret internal host is down")
}

func portCases() map[string]portCase {
	return map[string]portCase{
		"changes with a negative number": {
			reason: "changes-unavailable", timeout: union.DefaultArtifactTimeout, noProbes: true,
			mut: func(s *scene) { s.changes[0].Number = -1 },
		},
		"changes that fail": {
			reason: "changes-unavailable", timeout: union.DefaultArtifactTimeout, noProbes: true,
			arm: func(s *scene) { s.rig.changes.set(s.changes, errors.New("secret internal host is down")) },
		},
		"an inverse that cannot be submitted": {
			reason: "inverse-unavailable", timeout: union.DefaultArtifactTimeout,
			arm: func(s *scene) { s.inv.answerSubmit(inverseDown) },
		},
		// The repair of a conflict is asked for again and again: the port that answered well on the way (the status of attempt
		// 1) must not restart the clock of the one that keeps failing (REC-3, REC-4).
		"a repair that cannot be submitted after a conflict": {
			reason: "inverse-unavailable", timeout: union.DefaultArtifactTimeout,
			arm: func(s *scene) {
				s.inv.say(1, union.InverseStatus{State: union.InverseConflict})
				s.inv.answerSubmit(func(req union.InverseRequest) (union.InverseStatus, error) {
					if req.Attempt >= 2 {
						return union.InverseStatus{}, errors.New("secret internal host is down")
					}
					return union.InverseStatus{Attempt: req.Attempt, State: union.InversePending}, nil
				})
			},
		},
		"an inverse submitted with an oversized verify run": {
			reason: "inverse-unavailable", timeout: union.DefaultArtifactTimeout,
			arm: func(s *scene) {
				s.inv.answerSubmit(func(req union.InverseRequest) (union.InverseStatus, error) {
					return union.InverseStatus{Attempt: req.Attempt, State: union.InversePending, VerifyRun: strings.Repeat("v", 2<<20)}, nil
				})
			},
		},
		"an inverse status with an oversized verify run": {
			reason: "inverse-unverified", timeout: union.DefaultInverseTimeout,
			arm: func(s *scene) {
				s.inv.answerStatus(func(req union.InverseRequest) (union.InverseStatus, error) {
					return union.InverseStatus{Attempt: req.Attempt, State: union.InversePending, VerifyRun: strings.Repeat("v", 2<<20)}, nil
				})
			},
		},
		"an inverse status with an oversized head": {
			reason: "inverse-unverified", timeout: union.DefaultInverseTimeout,
			arm: func(s *scene) {
				s.inv.answerStatus(func(req union.InverseRequest) (union.InverseStatus, error) {
					return union.InverseStatus{Attempt: req.Attempt, State: union.InverseMerged, Head: strings.Repeat("a", 2<<20), MergeSHA: sha(9), VerifyRun: "verify-1"}, nil
				})
			},
		},
		"an inverse status with a head that is not a commit": {
			reason: "inverse-unverified", timeout: union.DefaultInverseTimeout,
			arm: func(s *scene) {
				s.inv.answerStatus(func(req union.InverseRequest) (union.InverseStatus, error) {
					return union.InverseStatus{Attempt: req.Attempt, State: union.InverseMerged, Head: "main", MergeSHA: sha(9), VerifyRun: "verify-1"}, nil
				})
			},
		},
		"an inverse status with a merge that is not a commit": {
			reason: "inverse-unverified", timeout: union.DefaultInverseTimeout,
			arm: func(s *scene) {
				s.inv.answerStatus(func(req union.InverseRequest) (union.InverseStatus, error) {
					return union.InverseStatus{Attempt: req.Attempt, State: union.InverseMerged, Head: sha(8), MergeSHA: "HEAD", VerifyRun: "verify-1"}, nil
				})
			},
		},
		"an inverse status with a verify run that is not an ID": {
			reason: "inverse-unverified", timeout: union.DefaultInverseTimeout,
			arm: func(s *scene) {
				s.inv.answerStatus(func(req union.InverseRequest) (union.InverseStatus, error) {
					return union.InverseStatus{Attempt: req.Attempt, State: union.InverseMerged, Head: sha(8), MergeSHA: sha(9), VerifyRun: "not an id"}, nil
				})
			},
		},
		"an inverse submitted for another attempt": {
			reason: "inverse-unavailable", timeout: union.DefaultArtifactTimeout,
			arm: func(s *scene) { s.inv.answerSubmit(badAttempt) },
		},
		"an inverse status for another attempt": {
			reason: "inverse-unverified", timeout: union.DefaultInverseTimeout,
			arm: func(s *scene) { s.inv.answerStatus(badAttempt) },
		},
		"an inverse status that fails": {
			reason: "inverse-unverified", timeout: union.DefaultInverseTimeout,
			arm: func(s *scene) { s.inv.answerStatus(inverseDown) },
		},
		"an inverse status that is unknown": {
			reason: "inverse-unverified", timeout: union.DefaultInverseTimeout,
			arm: func(s *scene) {
				s.inv.answerStatus(func(req union.InverseRequest) (union.InverseStatus, error) {
					return union.InverseStatus{Attempt: req.Attempt, State: "weird"}, nil
				})
			},
		},
		"an inverse status with a negative pull request": {
			reason: "inverse-unverified", timeout: union.DefaultInverseTimeout,
			arm: func(s *scene) {
				s.inv.answerStatus(func(req union.InverseRequest) (union.InverseStatus, error) {
					return union.InverseStatus{Attempt: req.Attempt, State: union.InversePending, PR: -1}, nil
				})
			},
		},
	}
}

// hourlyUntilStop re-reads an hour apart until the line stops, and returns when the port first failed.
func (s *scene) hourlyUntilStop() time.Time {
	s.t.Helper()
	var first time.Time
	for range 80 {
		s.clock.Advance(time.Hour)
		s.mustReread()
		if first.IsZero() && s.hasRecovery(2) {
			first = s.recovery(2).PortFailingSince
		}
		if s.sched().Stop != nil {
			break
		}
	}
	return first
}

// assertNothingOfThePortRecorded checks that no audit record holds what the port said.
func (s *scene) assertNothingOfThePortRecorded() {
	s.t.Helper()
	for _, target := range []string{"line-stop", "recovery-port-failing"} {
		entries := s.audits(target)
		for i := range entries {
			for k, v := range entries[i].Attrs {
				if strings.Contains(v, "secret") || strings.Contains(k, "secret") {
					s.t.Errorf("the %s record holds what the port said: %s=%s", target, k, v)
				}
			}
		}
	}
}

// assertPagedOnceAndNothingUsed checks what a stop on a failing port leaves: the owner paged once, by a later re-read, and
// nothing the port said used or recorded.
func (s *scene) assertPagedOnceAndNothingUsed(tc portCase) {
	s.t.Helper()
	if len(s.pager.lineStopPages()) != 0 {
		s.t.Error("the owner was paged by the re-read that stopped the line")
	}
	s.tick()
	s.tick()
	pages := s.pager.lineStopPages()
	if len(pages) != 1 || pages[0].Stop.Reason != tc.reason {
		s.t.Fatalf("pages = %+v, want one for %s", pages, tc.reason)
	}
	if tc.noProbes && len(s.seqsOfKind("probe")) != 0 {
		s.t.Error("a probe ran on a list that was never used")
	}
	if len(s.seqsOfKind("replacement")) != 0 || len(s.audits("change-ejected")) != 0 {
		s.t.Error("a replacement ran or a change was ejected")
	}
	if got := s.audits("recovery-port-failing"); len(got) != 1 || got[0].Attrs["reason"] != tc.reason {
		s.t.Fatalf("recovery-port-failing audits = %+v", got)
	}
	// What the port said never reached the recovery row, whatever its size (SEC-1).
	if row, ok := s.rowRaw("rec:" + repoHex(s.repo) + ":2"); ok && len(row.Payload) > 64<<10 {
		s.t.Errorf("the recovery row is %d bytes: it holds what the port said", len(row.Payload))
	}
	if inv := s.recovery(2).Inverse; inv != nil && (len(inv.Head) > 64 || len(inv.VerifyRun) > 64) {
		s.t.Error("the recovery row holds an oversized head or verify run")
	}
	s.assertNothingOfThePortRecorded()
}

// A port that fails or answers something malformed is waited out and asked again, and stops the line, with the owner
// paged once, when that lasts the timeout (REC-4). What the port said is never recorded.
func TestRecovery_PortFailureStopsTheLineAfterTheTimeout(t *testing.T) { // REC-4, SEC-11
	t.Parallel()
	for name, tc := range portCases() {
		t.Run(name, func(t *testing.T) {
			t.Parallel()
			s := newScene(t, tc.mut)
			if tc.arm != nil {
				tc.arm(s)
			}
			first := s.hourlyUntilStop()
			if got := s.stopReason(); got != tc.reason {
				t.Fatalf("stop = %q, want %q", got, tc.reason)
			}
			if first.IsZero() {
				t.Fatal("the failure was never recorded")
			}
			if lasted := s.sched().Stop.Since.Sub(first); lasted < tc.timeout || lasted >= tc.timeout+2*time.Hour {
				t.Errorf("the line stopped %v after the first failure, want about %v", lasted, tc.timeout)
			}
			s.assertPagedOnceAndNothingUsed(tc)
		})
	}
}

// The line does not stop before the timeout: a port that fails for less than it does not stop it, and a good answer
// clears the run (REC-4).
func TestRecovery_PortFailureWaitsTheTimeout(t *testing.T) { // REC-4
	t.Parallel()
	s := newScene(t, nil)
	s.rig.changes.set(s.changes, errors.New("down"))
	s.until(30, "the failure is recorded", func() bool { return s.hasRecovery(2) && !s.recovery(2).PortFailingSince.IsZero() })
	since := s.recovery(2).PortFailingSince
	s.clock.Advance(time.Hour)
	s.mustReread()
	if s.sched().Stop != nil {
		t.Fatal("the line stopped at the first retry")
	}
	if got := s.recovery(2).PortFailingSince; !got.Equal(since) {
		t.Errorf("the run began again: %v -> %v", since, got)
	}
	// The port recovers: the run is cleared and the search goes on.
	s.rig.changes.set(s.changes, nil)
	s.until(60, "the search began", func() bool { return len(s.seqsOfKind("probe")) > 0 })
	if got := s.recovery(2).PortFailingSince; !got.IsZero() {
		t.Errorf("the run was not cleared: %v", got)
	}
}

// A list of changes that is not the chain the port promised is never used: the search would blame a change that did not
// break the build (SEC-11, REC-2).
func TestRecovery_ChangesOutOfOrderAreRefused(t *testing.T) { // SEC-11, REC-2
	t.Parallel()
	tests := map[string]func(s *scene){
		// C2 comes first, but C2 is not an ancestor of C1.
		"a change ahead of its ancestor": func(s *scene) {
			s.changes = []union.Change{s.changes[1], s.changes[0], s.changes[2]}
			s.anc.denyPair(sha(5), sha(4))
		},
		// The list ends on C2, not the failed head C3, and C3 is no ancestor of C2.
		"the failed head reordered": func(s *scene) {
			s.changes = []union.Change{s.changes[0], s.changes[2], s.changes[1]}
			s.anc.denyPair(sha(6), sha(5))
		},
		"the base itself listed": func(s *scene) {
			s.changes = append([]union.Change{{Number: 0, SHA: sha(3)}}, s.changes...)
		},
	}
	for name, mut := range tests {
		t.Run(name, func(t *testing.T) {
			t.Parallel()
			s := newScene(t, mut)
			s.untilStopped()
			if got := s.stopReason(); got != "changes-inconsistent" {
				t.Fatalf("stop = %q", got)
			}
			if len(s.inv.submitted()) != 0 || len(s.seqsOfKind("probe")) != 0 {
				t.Errorf("the list was used: %d inverses, %d probes", len(s.inv.submitted()), len(s.seqsOfKind("probe")))
			}
		})
	}
}

// An inverse whose merge is already in the failed commit, or whose head is, is no inverse (SEC-11, REC-3).
func TestRecovery_InverseMergeInTheFailedCommitIsRefused(t *testing.T) { // SEC-11, REC-3
	t.Parallel()
	s := newScene(t, nil)
	s.inv.say(1, union.InverseStatus{State: union.InverseMerged, PR: 77, Head: sha(5), MergeSHA: sha(6), VerifyRun: "verify-1"})
	s.untilStopped()
	if got := s.stopReason(); got != "inverse-unverified" {
		t.Fatalf("stop = %q", got)
	}
	if len(s.audits("change-ejected")) != 0 || len(s.seqsOfKind("replacement")) != 0 {
		t.Error("the change was ejected by an inverse that is the failed commit")
	}
}

// A list of changes the port got wrong is never used, whatever is wrong with it (SEC-11, REC-2): each is refused, no
// probe starts, and the line stops when it lasts the timeout.
func TestRecovery_MalformedChangesAreNeverUsed(t *testing.T) { // SEC-11, REC-2
	t.Parallel()
	tests := map[string]func(s *scene){
		"a negative number":                 func(s *scene) { s.changes[0].Number = -1 },
		"a number with an invalid node":     func(s *scene) { s.changes[0].Node = "" },
		"a node without a number":           func(s *scene) { s.changes[0].Number, s.changes[0].Node = 0, "I_x" },
		"a malformed commit":                func(s *scene) { s.changes[0].SHA = "not-a-commit" },
		"a commit twice":                    func(s *scene) { s.changes[1].SHA = s.changes[0].SHA },
		"a number twice":                    func(s *scene) { s.changes[1].Number = s.changes[0].Number },
		"a node that is not plain text":     func(s *scene) { s.changes[0].Node = "<b>" },
		"a commit that is a short prefix":   func(s *scene) { s.changes[0].SHA = s.changes[0].SHA[:12] },
		"a commit in the wrong letter case": func(s *scene) { s.changes[0].SHA = strings.ToUpper(strings.Repeat("a", 40)) },
	}
	for name, mut := range tests {
		t.Run(name, func(t *testing.T) {
			t.Parallel()
			s := newScene(t, mut)
			for range 20 {
				s.clock.Advance(time.Hour)
				s.mustReread()
				if s.sched().Stop != nil {
					break
				}
			}
			if got := s.stopReason(); got != "changes-unavailable" {
				t.Fatalf("stop = %q", got)
			}
			if len(s.seqsOfKind("probe")) != 0 || len(s.inv.submitted()) != 0 {
				t.Error("a malformed list was used")
			}
		})
	}
}

// What the change-ejected audit and receipt carry (REC-2, REC-3, REC-4): the replacement's commit and artifact and, for an
// inverse, the pull request, the merge and the verify run.
func TestRecovery_ChangeEjectionCarriesItsEvidence(t *testing.T) { // REC-2, REC-4
	t.Parallel()
	t.Run("source revision", func(t *testing.T) {
		t.Parallel()
		s := newScene(t, nil)
		s.withoutC2()
		s.untilRecovered()
		got := s.audits("change-ejected")
		if len(got) != 1 || got[0].Attrs["replacement_sha"] != sha(4) || got[0].Attrs["replacement_artifact"] != digest(4) {
			t.Fatalf("change-ejected audits = %+v", got)
		}
		if _, set := got[0].Attrs["verify_run"]; set {
			t.Error("a source revision names a verify run")
		}
	})
	t.Run("inverse", func(t *testing.T) {
		t.Parallel()
		s := newScene(t, nil)
		s.mergeBuild()
		s.mergedStatus()
		s.untilRecovered()
		got := s.audits("change-ejected")
		if len(got) != 1 {
			t.Fatalf("change-ejected audits = %+v", got)
		}
		want := map[string]string{
			"replacement_sha": sha(9), "replacement_artifact": digest(9), "inverse_pr": "77", "merge_sha": sha(9), "verify_run": "verify-1",
		}
		for k, v := range want {
			if got[0].Attrs[k] != v {
				t.Errorf("attr %s = %q, want %q", k, got[0].Attrs[k], v)
			}
		}
		cs, err := s.fg.ListComments(t.Context(), s.repo, s.culprit().Number)
		if err != nil || len(cs) != 1 || !strings.Contains(cs[0].Body, "verify-1") || !strings.Contains(cs[0].Body, "#77") || !strings.Contains(cs[0].Body, sha(9)) {
			t.Errorf("receipt = %+v, %v", cs, err)
		}
	})
}

// A page after repeated conflicts lists every attempt of the inverse change with its pull request (REC-2, REC-4).
func TestLineStop_PageListsEveryInverseAttempt(t *testing.T) { // REC-2, REC-4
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
	s.tick()
	pages := s.pager.lineStopPages()
	if len(pages) != 1 {
		t.Fatalf("pages = %+v", pages)
	}
	var prs []int
	for _, a := range pages[0].Stop.Attempts {
		if a.Kind == "inverse" {
			prs = append(prs, a.PR)
			if a.Verdict != "conflict" || a.Change != s.culprit().Number {
				t.Errorf("inverse attempt = %+v", a)
			}
		}
	}
	if !slices.Equal(prs, []int{71, 72, 73}) {
		t.Errorf("the inverse attempts' pull requests = %v, want three", prs)
	}
	rec := s.recovery(2)
	if len(rec.InverseHistory) != 3 {
		t.Errorf("inverse history = %+v", rec.InverseHistory)
	}
}

// Every way a recovery gives up after it chose a culprit leaves the change unejected: one page, no audit of an ejection and
// no label on the change (REC-3).
func TestRecovery_GivingUpEjectsNothing(t *testing.T) { // REC-3
	t.Parallel()
	tests := map[string]struct {
		reason string
		run    func(t *testing.T) *scene
	}{
		"inverse-conflict-cap": {"inverse-conflict-cap", func(t *testing.T) *scene {
			t.Helper()
			retries := installRetries(t)
			s := newScene(t, func(s *scene) { s.cfg.InverseRetries = retries })
			s.svc = s.serviceWith(func(c *union.Config) { c.InverseRetries = retries })
			for attempt := 1; attempt <= 3; attempt++ {
				s.inv.say(attempt, union.InverseStatus{State: union.InverseConflict, PR: 70 + attempt})
			}
			s.untilStopped()
			return s
		}},
		"inverse-verify-failed": {"inverse-verify-failed", func(t *testing.T) *scene {
			t.Helper()
			s := newScene(t, nil)
			s.inv.say(1, union.InverseStatus{State: union.InverseVerifyFailed, PR: 70})
			s.untilStopped()
			return s
		}},
		"replacement-artifact-missing": {"replacement-artifact-missing", func(t *testing.T) *scene {
			t.Helper()
			s := newScene(t, nil)
			s.mergedStatus()
			s.mergeIsNew()
			s.merged = func(union.CandidateRequest) (union.Candidate, error) {
				return union.Candidate{}, union.ErrCandidateUnavailable
			}
			s.until(100, "the merge is waited for", func() bool { return s.hasRecovery(2) && !s.recovery(2).WaitingSince.IsZero() })
			s.clock.Advance(7 * time.Hour)
			s.mustReread()
			return s
		}},
		"replacement-failed": {"replacement-failed", func(t *testing.T) *scene {
			t.Helper()
			s := newScene(t, nil)
			s.exclude = func(union.CandidateRequest) (union.Candidate, error) {
				return union.Candidate{SHA: sha(7), ArtifactDigest: digest(7)}, nil
			}
			s.trees.set(sha(7), mkTree(t, s.flags))
			s.anc.denyPair(sha(5), sha(7))
			s.bad[sha(7)] = true
			s.untilStopped()
			return s
		}},
	}
	for name, tc := range tests {
		t.Run(name, func(t *testing.T) {
			t.Parallel()
			s := tc.run(t)
			if got := s.stopReason(); got != tc.reason {
				t.Fatalf("stop = %q, want %q", got, tc.reason)
			}
			s.tick()
			pages := s.pager.lineStopPages()
			if len(pages) != 1 || pages[0].Stop.Reason != tc.reason {
				t.Fatalf("pages = %+v", pages)
			}
			s.tick()
			if len(s.pager.lineStopPages()) != 1 {
				t.Error("the owner was paged again")
			}
			if len(s.audits("change-ejected")) != 0 {
				t.Error("a change was audited as ejected")
			}
			if is, err := s.fg.GetIssue(t.Context(), s.repo, s.culprit().Number); err != nil || slices.Contains(is.Labels, "lightsout:union-ejected") {
				t.Errorf("the culprit change is labelled %v, %v", is.Labels, err)
			}
			if cs, err := s.fg.ListComments(t.Context(), s.repo, s.culprit().Number); err != nil || len(cs) != 0 {
				t.Errorf("the culprit change was answered: %+v, %v", cs, err)
			}
		})
	}
}

// A new proposal, while a recovery runs or after it stopped the line, does not change the recovery, eject anything or
// lift the stop (REC-2).
func TestRecovery_NewProposalLeavesAnUnflaggedRecoveryAlone(t *testing.T) { // REC-2
	t.Parallel()
	propose := func(s *scene) {
		t.Helper()
		d := s.feats["d"]
		err := s.svc.Propose(t.Context(), s.repo, union.ProposalRequest{
			Ref: "other", Members: []union.FeatureRef{{Node: d.issue.NodeID, Number: d.issue.Number}}, Values: map[string]string{"featA": "on"},
		})
		if err != nil {
			t.Fatal(err)
		}
	}
	recID := "rec:%s:2"
	t.Run("while it runs", func(t *testing.T) {
		t.Parallel()
		s := newScene(t, nil)
		s.until(100, "an inverse is asked for", func() bool { return len(s.inv.submitted()) == 1 })
		id := strings.Replace(recID, "%s", repoHex(s.repo), 1)
		before := bytes.Clone(s.rowBytes(id))
		propose(s)
		for range 3 {
			s.tick()
		}
		if !bytes.Equal(before, s.rowBytes(id)) {
			t.Error("the recovery row changed")
		}
		if len(s.audits("change-ejected")) != 0 || s.sched().Stop != nil || s.recovery(2).Phase != "inverse" {
			t.Errorf("schedule = %+v", s.sched())
		}
	})
	t.Run("after the stop", func(t *testing.T) {
		t.Parallel()
		s := stoppedScene(t)
		id := strings.Replace(recID, "%s", repoHex(s.repo), 1)
		s.tick()
		before := bytes.Clone(s.rowBytes(id))
		propose(s)
		for range 3 {
			s.clock.Advance(3 * time.Hour)
			s.mustReread()
		}
		if !bytes.Equal(before, s.rowBytes(id)) {
			t.Error("the recovery row changed")
		}
		if st := s.sched().Stop; st == nil || st.Reason != "inverse-timeout" {
			t.Errorf("stop = %+v", st)
		}
		if len(s.audits("change-ejected")) != 0 {
			t.Error("a change was ejected")
		}
	})
}
