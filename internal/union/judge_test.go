// Copyright 2026 The Lightsout Authors
// SPDX-License-Identifier: Apache-2.0

package union_test

import (
	"slices"
	"strings"
	"testing"

	"github.com/elliott-davis/lightsout/internal/candidate"
	"github.com/elliott-davis/lightsout/internal/forge"
	"github.com/elliott-davis/lightsout/internal/union"
)

const (
	judgeWorkflow = ".github/workflows/ci.yml"
	judgeApp      = "app-1"
)

// attemptJob is one attempt of the unit job as CI reports it.
func attemptJob(r *rig, j union.Job, conclusion forge.CheckConclusion, jobID, attempt string) forge.JobExecution {
	return forge.JobExecution{
		Repo: r.repo, CandidateSHA: j.Source, Conclusion: conclusion, RunID: "r1", JobID: jobID, RunAttempt: attempt,
		JobKey: "unit", ProducerAppID: judgeApp, WorkflowRepo: r.repo, WorkflowPath: judgeWorkflow,
		WorkflowCommit: strings.Repeat("a", 40), Event: "merge_group",
	}
}

// answerUnit makes the unit gate answer with the execution mk builds and every other gate succeed cleanly.
func answerUnit(r *rig, mk func(j union.Job) union.Execution) {
	r.results.set(func(j union.Job) (union.Execution, bool) {
		if j.Gate.CheckID == "unit" {
			return mk(j), true
		}
		return union.Execution{
			Gate: j.Gate, Source: j.Source, Artifact: j.Artifact, Configuration: j.Configuration,
			Conclusion: candidate.ConclusionSuccess, Evidence: "ci-run",
			Jobs: []forge.JobExecution{{
				Repo: r.repo, CandidateSHA: j.Source, Conclusion: forge.ConclusionSuccess, RunID: "r2", JobID: "e1", RunAttempt: "1",
				JobKey: "e2e", ProducerAppID: judgeApp, WorkflowRepo: r.repo, WorkflowPath: judgeWorkflow,
			}},
		}, true
	})
}

func successExecution(j union.Job, jobs ...forge.JobExecution) union.Execution {
	return union.Execution{
		Gate: j.Gate, Source: j.Source, Artifact: j.Artifact, Configuration: j.Configuration,
		Conclusion: candidate.ConclusionSuccess, Evidence: "ci-run", Jobs: jobs,
	}
}

func unitJobsOf(v trainView) []int {
	var out []int
	for _, j := range v.Jobs {
		if j.Gate.CheckID == "unit" {
			out = append(out, j.Attempt)
		}
	}
	return out
}

func TestJudge_SupersessionMustBeLaterAttemptOfSameJob(t *testing.T) { // PIP-2, SEC-11
	t.Parallel()
	// A failing job is hidden behind a superseder, with a live success beside it: mut spoils the pair.
	cases := map[string]func(failed, live *forge.JobExecution){
		"self attempt":            func(f, _ *forge.JobExecution) { f.SupersededBy = "attempt:1" },
		"self job id":             func(f, _ *forge.JobExecution) { f.SupersededBy = "j1" },
		"unrelated job id":        func(_, l *forge.JobExecution) { l.JobKey = "lint" },
		"another run":             func(_, l *forge.JobExecution) { l.RunID = "r2" },
		"equal attempt":           func(_, l *forge.JobExecution) { l.RunAttempt = "1" },
		"earlier attempt":         func(f, _ *forge.JobExecution) { f.RunAttempt = "3" },
		"attempt not a number":    func(_, l *forge.JobExecution) { l.RunAttempt = "x" },
		"attempt leading zero":    func(f, _ *forge.JobExecution) { f.RunAttempt = "01" },
		"older attempt malformed": func(f, _ *forge.JobExecution) { f.RunAttempt = "0" },
		"empty job key":           func(f, l *forge.JobExecution) { f.JobKey, l.JobKey = "", "" },
		"empty run":               func(f, l *forge.JobExecution) { f.RunID, l.RunID = "", "" },
		"another producer":        func(_, l *forge.JobExecution) { l.ProducerAppID = "app-2" },
		"another workflow repo":   func(_, l *forge.JobExecution) { l.WorkflowRepo = "evil/other" },
		"another workflow path":   func(_, l *forge.JobExecution) { l.WorkflowPath = ".github/workflows/evil.yml" },
		"older without producer":  func(f, _ *forge.JobExecution) { f.ProducerAppID = "" },
		"attempt hint mismatch":   func(f, _ *forge.JobExecution) { f.SupersededBy = "attempt:7" },
		"hint attempt empty":      func(f, _ *forge.JobExecution) { f.SupersededBy = "attempt:" },
		"hint attempt zero pad":   func(f, _ *forge.JobExecution) { f.SupersededBy = "attempt:02" },
		"hint attempt plus":       func(f, _ *forge.JobExecution) { f.SupersededBy = "attempt:+2" },
		"hint attempt space":      func(f, _ *forge.JobExecution) { f.SupersededBy = "attempt: 2" },
		"hint attempt zero":       func(f, _ *forge.JobExecution) { f.SupersededBy = "attempt:0" },
		"hint attempt negative":   func(f, _ *forge.JobExecution) { f.SupersededBy = "attempt:-1" },
		"older without event":     func(f, _ *forge.JobExecution) { f.Event = "" },
		// SEC-11: a failure is not hidden behind a job of another workflow version, another trigger, or unbound provenance.
		"another workflow commit": func(_, l *forge.JobExecution) { l.WorkflowCommit = strings.Repeat("b", 40) },
		"another event":           func(_, l *forge.JobExecution) { l.Event = "workflow_dispatch" },
		"older without commit":    func(f, _ *forge.JobExecution) { f.WorkflowCommit = "" },
	}
	for name, mut := range cases {
		t.Run(name, func(t *testing.T) {
			t.Parallel()
			wantBadSupersession(t, mut)
		})
	}

	passes := map[string]func(r *rig, source string) []forge.JobExecution{
		"fake forge shapes": func(r *rig, source string) []forge.JobExecution {
			// The fake marks the older attempt as superseded by "attempt:2" when the later one has no job ID.
			for _, je := range []forge.JobExecution{
				attemptJob(r, union.Job{Source: source}, forge.ConclusionFailure, "", "1"),
				attemptJob(r, union.Job{Source: source}, forge.ConclusionSuccess, "", "2"),
			} {
				if err := r.fg.AddJobExecution(r.t.Context(), je); err != nil {
					r.t.Fatal(err)
				}
			}
			out, err := r.fg.ListJobExecutions(r.t.Context(), r.repo, source)
			if err != nil {
				r.t.Fatal(err)
			}
			return out
		},
		"adapter shapes": func(r *rig, source string) []forge.JobExecution {
			// The GitHub adapter names the latest attempt's job ID.
			failed := attemptJob(r, union.Job{Source: source}, forge.ConclusionFailure, "j1", "1")
			failed.SupersededBy = "j2"
			return []forge.JobExecution{failed, attemptJob(r, union.Job{Source: source}, forge.ConclusionSuccess, "j2", "2")}
		},
	}
	for name, jobsOf := range passes {
		t.Run(name, func(t *testing.T) {
			t.Parallel()
			r, _ := oneFeatureTrain(t)
			v0 := r.startTrain()
			jobs := jobsOf(r, v0.Candidate.SHA)
			if !slices.ContainsFunc(jobs, func(j forge.JobExecution) bool { return j.SupersededBy != "" }) {
				t.Fatalf("jobs = %+v: no attempt is marked superseded", jobs)
			}
			answerUnit(r, func(j union.Job) union.Execution { return successExecution(j, jobs...) })
			if v := r.finishTrain(); v.State != "qualified" {
				t.Errorf("state = %s: a retried job that then passed is a pass", v.State)
			}
		})
	}
}

// TestJudge_SupersessionJobKeySharedByTwoJobs: a job key shared by two jobs of one attempt (a duplicate name, a matrix
// with a static name) is no supersession, so a failing sibling is never hidden behind a re-run of another job.
func TestJudge_SupersessionJobKeySharedByTwoJobs(t *testing.T) { // PIP-2, SEC-11
	t.Parallel()
	run := func(t *testing.T, jobsOf func(mk func(c forge.CheckConclusion, id, attempt string) forge.JobExecution) []forge.JobExecution) trainView {
		t.Helper()
		r, _ := oneFeatureTrain(t)
		r.startTrain()
		answerUnit(r, func(j union.Job) union.Execution {
			return successExecution(j, jobsOf(func(c forge.CheckConclusion, id, attempt string) forge.JobExecution {
				return attemptJob(r, j, c, id, attempt)
			})...)
		})
		return r.finishTrain()
	}
	wantBlocked := func(t *testing.T, v trainView) {
		t.Helper()
		if v.State == "qualified" {
			t.Fatalf("state = %s: a failure was hidden behind a job of the same name", v.State)
		}
		n := 0
		for _, j := range v.Jobs {
			if j.Gate.CheckID != "unit" {
				continue
			}
			n++
			if j.Recorded == nil || j.Recorded.Conclusion != "mismatch" || j.Note != "supersession" {
				t.Errorf("job %+v: want a mismatch with note supersession", j)
			}
		}
		if n == 0 {
			t.Fatal("no unit job was recorded")
		}
	}
	t.Run("sibling at the superseded attempt", func(t *testing.T) {
		t.Parallel()
		wantBlocked(t, run(t, func(mk func(forge.CheckConclusion, string, string) forge.JobExecution) []forge.JobExecution {
			x := mk(forge.ConclusionFailure, "x1", "1")
			x.SupersededBy = "y2"
			y := mk(forge.ConclusionSuccess, "y1", "1")
			y.SupersededBy = "y2"
			return []forge.JobExecution{x, y, mk(forge.ConclusionSuccess, "y2", "2")}
		}))
	})
	t.Run("two jobs at the superseder attempt", func(t *testing.T) {
		t.Parallel()
		wantBlocked(t, run(t, func(mk func(forge.CheckConclusion, string, string) forge.JobExecution) []forge.JobExecution {
			x := mk(forge.ConclusionFailure, "x1", "1")
			x.SupersededBy = "y2"
			return []forge.JobExecution{x, mk(forge.ConclusionSuccess, "y2", "2"), mk(forge.ConclusionSuccess, "z2", "2")}
		}))
	})
	t.Run("a single job re-run still qualifies", func(t *testing.T) {
		t.Parallel()
		v := run(t, func(mk func(forge.CheckConclusion, string, string) forge.JobExecution) []forge.JobExecution {
			x := mk(forge.ConclusionFailure, "j1", "1")
			x.SupersededBy = "j2"
			return []forge.JobExecution{x, mk(forge.ConclusionSuccess, "j2", "2")}
		})
		if v.State != "qualified" {
			t.Errorf("state = %s: a job that was re-run and then passed is a pass", v.State)
		}
	})
}

// wantBadSupersession hides a failing job behind a superseder that mut spoils, and asserts the train is blocked, the job
// is a final mismatch noted supersession, audited, and starts no recovery.
func wantBadSupersession(t *testing.T, mut func(failed, live *forge.JobExecution)) {
	t.Helper()
	r, _ := oneFeatureTrain(t)
	r.startTrain()
	answerUnit(r, func(j union.Job) union.Execution {
		failed := attemptJob(r, j, forge.ConclusionFailure, "j1", "1")
		failed.SupersededBy = "j2"
		live := attemptJob(r, j, forge.ConclusionSuccess, "j2", "2")
		mut(&failed, &live)
		return successExecution(j, failed, live)
	})
	v := r.finishTrain()
	if v.State != "blocked" {
		t.Fatalf("state = %s: a failure hidden behind a bad supersession passed", v.State)
	}
	n := 0
	for _, j := range v.Jobs {
		if j.Gate.CheckID != "unit" {
			continue
		}
		n++
		if j.Recorded == nil || j.Recorded.Conclusion != "mismatch" || j.Note != "supersession" {
			t.Errorf("job %+v: want a mismatch with note supersession", j)
		}
	}
	if n == 0 {
		t.Fatal("no unit job was recorded")
	}
	if got := unitJobsOf(v); slices.Max(got) != 1 {
		t.Errorf("unit attempts = %v: a bad supersession is final and must not be retried", got)
	}
	if len(r.audits("union-result-mismatch")) == 0 {
		t.Error("a mismatch was not audited")
	}
	if v.RecoveryStarted || r.hasRecovery(1) {
		t.Error("a recovery started for a result that is no evidence about the code")
	}
}

func TestJudge_DirtyEvidence(t *testing.T) { // P6, PIP-2, SEC-11
	t.Parallel()
	conclusions := []candidate.Conclusion{
		candidate.ConclusionSuccess, candidate.ConclusionFailure, candidate.ConclusionCancelled,
		candidate.ConclusionNeutral, candidate.ConclusionSkipped,
	}
	evidences := map[string]string{"clean": "ci-run", "newline": "a\nb", "bidi": "\u202e", "blank": "   "}
	for _, c := range conclusions {
		for name, ev := range evidences {
			t.Run(string(c)+"/"+name, func(t *testing.T) {
				t.Parallel()
				wantEvidenceHandled(t, c, ev, name != "clean")
			})
		}
	}
}

// liveJobsFor are the live jobs an execution of the conclusion needs behind it (SEC-11).
func liveJobsFor(r *rig, j union.Job, c candidate.Conclusion) []forge.JobExecution {
	switch c {
	case candidate.ConclusionSuccess:
		return []forge.JobExecution{attemptJob(r, j, forge.ConclusionSuccess, "j1", "1")}
	case candidate.ConclusionFailure:
		return []forge.JobExecution{attemptJob(r, j, forge.ConclusionFailure, "j1", "1")}
	case candidate.ConclusionCancelled, candidate.ConclusionNeutral, candidate.ConclusionSkipped,
		candidate.ConclusionTimedOut, candidate.ConclusionStale, candidate.ConclusionMismatch:
	}
	return nil
}

// wantEvidenceHandled runs a train whose unit gate concludes c with evidence ev and checks how the result was recorded.
func wantEvidenceHandled(t *testing.T, c candidate.Conclusion, ev string, dirty bool) {
	t.Helper()
	r, a := oneFeatureTrain(t)
	r.startTrain()
	answerUnit(r, func(j union.Job) union.Execution {
		return union.Execution{
			Gate: j.Gate, Source: j.Source, Artifact: j.Artifact, Configuration: j.Configuration, Conclusion: c, Evidence: ev,
			Jobs: liveJobsFor(r, j, c),
		}
	})
	v := r.finishTrain()
	if v.State == "qualified" && (c != candidate.ConclusionSuccess || dirty) {
		t.Fatalf("state = %s: only a clean success passes", v.State)
	}
	wantRecordedAs(t, v, c, ev, dirty)
	perManifest := len(unitJobsOf(v)) / len(v.Manifests)
	wantAttempts := 1
	if c == candidate.ConclusionCancelled || c == candidate.ConclusionSuccess && dirty {
		wantAttempts = r.cfg.MaxAttempts
	}
	if perManifest != wantAttempts {
		t.Errorf("unit attempts per manifest = %d, want %d", perManifest, wantAttempts)
	}
	if wantRedacted, got := dirty && c != candidate.ConclusionSuccess, len(r.audits("union-result-redacted")); (got > 0) != wantRedacted {
		t.Errorf("%d redaction audits, want some = %v", got, wantRedacted)
	}
	if dirty && strings.TrimSpace(ev) != "" {
		comments := r.comments(a)
		for i := range comments {
			if strings.Contains(comments[i].Body, ev) {
				t.Errorf("a receipt carries the raw evidence %q:\n%s", ev, comments[i].Body)
			}
		}
	}
}

// wantRecordedAs checks every unit job of the train as judge records it for the conclusion and evidence.
func wantRecordedAs(t *testing.T, v trainView, c candidate.Conclusion, ev string, dirty bool) {
	t.Helper()
	for _, j := range v.Jobs {
		if j.Gate.CheckID != "unit" {
			continue
		}
		if j.Recorded == nil {
			t.Fatalf("job %+v has no result", j)
		}
		conclusion, evidence, note := string(c), ev, ""
		switch {
		case dirty && c == candidate.ConclusionSuccess:
			conclusion, evidence, note = "mismatch", "factory-mismatch", "evidence"
		case dirty:
			evidence, note = "factory-redacted", "evidence-redacted"
		}
		if j.Recorded.Conclusion != conclusion || j.Recorded.Evidence != evidence || j.Note != note {
			t.Errorf("job = %+v, want %s with evidence %q and note %q", j, conclusion, evidence, note)
		}
	}
}

func TestJudge_DirtyFailureStillStartsRecovery(t *testing.T) { // P6, PIP-2, REC-1
	t.Parallel()
	r, _, b, _ := threeFeatures(t)
	r.results.set(func(j union.Job) (union.Execution, bool) {
		ex := union.Execution{
			Gate: j.Gate, Source: j.Source, Artifact: j.Artifact, Configuration: j.Configuration,
			Conclusion: candidate.ConclusionSuccess, Evidence: "ci-run",
			Jobs: []forge.JobExecution{attemptJob(r, j, forge.ConclusionSuccess, "j1", "1")},
		}
		if j.Gate.CheckID == "unit" && flagVariant(j, "featB") == "on" {
			ex.Conclusion, ex.Evidence = candidate.ConclusionFailure, "bad\nevidence"
			ex.Jobs = []forge.JobExecution{attemptJob(r, j, forge.ConclusionFailure, "j1", "1")}
		}
		return ex, true
	})
	r.startTrain()
	r.settled()
	failed := r.wantState(1, "blocked")
	if !failed.RecoveryStarted || !r.hasRecovery(1) {
		t.Fatalf("no recovery began for a definite failure with dirty evidence: %+v", failed)
	}
	if rec := r.recovery(1); len(rec.Culprits) != 1 || rec.Culprits[0].Node != b.issue.NodeID {
		t.Errorf("culprits = %+v, want B", rec.Culprits)
	}
	if len(r.audits("union-result-redacted")) == 0 {
		t.Error("the redaction was not audited")
	}
}
