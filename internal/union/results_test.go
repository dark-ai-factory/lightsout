// Copyright 2026 The Lightsout Authors
// SPDX-License-Identifier: Apache-2.0

package union_test

import (
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/elliott-davis/lightsout/internal/candidate"
	"github.com/elliott-davis/lightsout/internal/forge"
	"github.com/elliott-davis/lightsout/internal/union"
)

func oneFeatureTrain(t *testing.T) (*rig, *feature) {
	t.Helper()
	r := newRig(t)
	a := r.newFeature("a", "featA")
	r.pass(a, "run-a")
	return r, a
}

// attemptsOf counts the jobs a train recorded for a gate, by attempt number.
func attemptsOf(v trainView, check string) []string {
	var out []string
	for _, j := range v.Jobs {
		if j.Gate.CheckID != check {
			continue
		}
		c := "in-flight"
		if j.Recorded != nil {
			c = j.Recorded.Conclusion
		}
		out = append(out, c)
	}
	return out
}

func TestTrain_RetriesOnlyInfrastructureConclusionsAndCaps(t *testing.T) { // P6
	t.Parallel()
	r, _ := oneFeatureTrain(t)
	v0 := r.startTrain()
	r.results.set(func(j union.Job) (union.Execution, bool) {
		c := candidate.ConclusionFailure // a real failure is not retried
		if j.Gate.CheckID == "unit" {
			c = candidate.ConclusionCancelled // the infrastructure keeps failing
		}
		return union.Execution{
			Gate: j.Gate, Source: j.Source, Artifact: j.Artifact, Configuration: j.Configuration, Conclusion: c, Evidence: "ci-run",
			Jobs: []forge.JobExecution{{Repo: r.repo, CandidateSHA: j.Source, Conclusion: forge.ConclusionFailure, RunID: "run-1", JobID: "job-" + j.Key, RunAttempt: "1"}},
		}, true
	})
	v := r.finishTrain()
	if v.State != "blocked" {
		t.Fatalf("state = %s", v.State)
	}
	// Every manifest: unit tried up to the cap and every try kept; e2e once.
	perManifest := map[string][]string{}
	for _, j := range v.Jobs {
		if j.Gate.CheckID == "unit" {
			perManifest[j.Manifest] = append(perManifest[j.Manifest], j.Recorded.Conclusion)
		}
	}
	for m, got := range perManifest {
		if !slices.Equal(got, []string{"cancelled", "cancelled", "cancelled"}) {
			t.Errorf("unit attempts of %s = %v, want three kept", m, got)
		}
	}
	if got := attemptsOf(v, "e2e"); len(got) != len(v.Manifests) {
		t.Errorf("e2e attempts = %v: a failure was retried", got)
	}
	// A recorded job is never read again, and every attempt was dispatched once under its own key.
	seen := map[string]int{}
	r.results.mu.Lock()
	for _, j := range r.results.reads {
		seen[j.Key]++
	}
	r.results.mu.Unlock()
	for k, n := range seen {
		if n != 1 {
			t.Errorf("job %s was read %d times", k, n)
		}
	}
	keys := map[string]bool{}
	for _, j := range r.disp.unique() {
		keys[j.Key] = true
	}
	if want := len(v.Manifests) * (3 + 1); len(keys) != want {
		t.Errorf("distinct jobs = %d, want %d", len(keys), want)
	}
	// Every attempt read costs (COST-5), the cancelled and the failed ones included, each attributed to the train.
	r.costs.mu.Lock()
	if len(r.costs.calls) != len(keys) {
		t.Errorf("cost calls = %d, want one per attempt read (%d)", len(r.costs.calls), len(keys))
	}
	for i, c := range r.costs.calls {
		if c.Repo != r.repo || c.Train != v0.ID || len(r.costs.jobs[i]) != 1 {
			t.Errorf("attribution = %+v, jobs = %+v", c, r.costs.jobs[i])
		}
	}
	r.costs.mu.Unlock()
	// Retried attempts are numbered after the earlier ones.
	for _, j := range r.disp.unique() {
		if j.Gate.CheckID == "unit" && j.Attempt > 3 {
			t.Errorf("attempt %d is over the cap", j.Attempt)
		}
	}
}

func TestTrain_RetrySucceedsAfterInfrastructureFailure(t *testing.T) { // P6
	t.Parallel()
	r, _ := oneFeatureTrain(t)
	r.startTrain()
	r.ci(func(j union.Job) candidate.Conclusion {
		if j.Gate.CheckID == "unit" && j.Attempt == 1 {
			return candidate.ConclusionCancelled
		}
		return candidate.ConclusionSuccess
	})
	v := r.finishTrain()
	if v.State != "qualified" {
		t.Fatalf("state = %s %v", v.State, v.Reasons)
	}
	if got := attemptsOf(v, "unit"); len(got) != 4 || count(got, "cancelled") != 2 || count(got, "success") != 2 {
		t.Errorf("unit attempts = %v, want a cancelled and a successful attempt per manifest", got)
	}
	for _, j := range v.Jobs {
		if j.Gate.CheckID == "unit" && j.Attempt == 1 && j.Recorded.Conclusion != "cancelled" {
			t.Errorf("the earlier attempt was rewritten: %+v", j)
		}
	}
}

func TestTrain_MismatchedExecutionNeverPasses(t *testing.T) { // PIP-2, CON-4
	t.Parallel()
	mutate := map[string]func(*union.Execution){
		"source":        func(e *union.Execution) { e.Source = sha(9) },
		"artifact":      func(e *union.Execution) { e.Artifact = digest(9) },
		"configuration": func(e *union.Execution) { e.Configuration = digest(9) },
		"gate":          func(e *union.Execution) { e.Gate.WorkflowRevision = sha(9) },
		"gate producer": func(e *union.Execution) { e.Gate.ProducerID = "app-evil" },
		"gate workflow": func(e *union.Execution) { e.Gate.WorkflowID = "wf/other.yml" }, // SEC-11
		"gate check":    func(e *union.Execution) { e.Gate.CheckID = "other-check" },     // SEC-11
		"factory-only conclusion": func(e *union.Execution) {
			e.Conclusion = candidate.ConclusionStale
		},
		"unknown conclusion": func(e *union.Execution) { e.Conclusion = "passed" },
		"hostile evidence":   func(e *union.Execution) { e.Evidence = "ok\x1b[31m" },
		"empty evidence":     func(e *union.Execution) { e.Evidence = "" },
	}
	for name, mut := range mutate {
		t.Run(name, func(t *testing.T) {
			t.Parallel()
			wantMismatchBlocks(t, mut)
		})
	}
}

// wantMismatchBlocks runs a train whose unit gate answers with a result that mut spoils, and asserts the result is
// recorded as anything but a pass and the train does not qualify.
func wantMismatchBlocks(t *testing.T, mut func(*union.Execution)) {
	t.Helper()
	r, _ := oneFeatureTrain(t)
	r.startTrain()
	r.results.set(func(j union.Job) (union.Execution, bool) {
		ex := union.Execution{
			Gate: j.Gate, Source: j.Source, Artifact: j.Artifact, Configuration: j.Configuration,
			Conclusion: candidate.ConclusionSuccess, Evidence: "ci-run",
		}
		if j.Gate.CheckID == "unit" {
			mut(&ex)
		}
		return ex, true
	})
	v := r.finishTrain()
	if v.State != "blocked" {
		t.Fatalf("state = %s: a mismatched execution passed", v.State)
	}
	for _, j := range v.Jobs {
		if j.Gate.CheckID != "unit" {
			continue
		}
		if j.Recorded == nil || j.Recorded.Conclusion == "success" {
			t.Errorf("job %+v was recorded as passing", j)
			continue
		}
		if j.Recorded.Conclusion == "mismatch" && j.Recorded.Evidence != "factory-mismatch" {
			t.Errorf("mismatch evidence = %q: the factory records its own", j.Recorded.Evidence)
		}
	}
	if n := len(r.audits("union-result-mismatch")); n == 0 {
		t.Error("a mismatch was not audited")
	}
	if ok, _ := r.svc.Qualified(t.Context(), r.repo, v.Legs["exact"]); ok {
		t.Error("a blocked train qualified its exact manifest")
	}
}

// wantMismatchRecorded asserts a blocked train whose every job was recorded as an audited mismatch, never a pass.
func wantMismatchRecorded(t *testing.T, r *rig, v trainView) {
	t.Helper()
	if v.State != "blocked" {
		t.Fatalf("state = %s: a success without a live job passed", v.State)
	}
	for _, j := range v.Jobs {
		if j.Recorded == nil || j.Recorded.Conclusion != "mismatch" {
			t.Errorf("job %+v was not recorded as a mismatch", j)
		}
	}
	if len(r.audits("union-result-mismatch")) == 0 {
		t.Error("a mismatch was not audited")
	}
	if ok, _ := r.svc.Qualified(t.Context(), r.repo, v.Legs["exact"]); ok {
		t.Error("a blocked train qualified its exact manifest")
	}
}

func TestTrain_SuccessWithoutLiveJobIsNotPass(t *testing.T) { // PIP-2, CON-4, SEC-11
	t.Parallel()
	cases := map[string]struct {
		jobs func(r *rig, j union.Job) []forge.JobExecution
	}{
		"no jobs": {jobs: func(*rig, union.Job) []forge.JobExecution { return nil }},
		"dangling superseded": {jobs: func(r *rig, j union.Job) []forge.JobExecution {
			return []forge.JobExecution{
				{Repo: r.repo, CandidateSHA: j.Source, Conclusion: forge.ConclusionFailure, RunID: "r1", JobID: "j1", RunAttempt: "1", SupersededBy: "nowhere"},
				{Repo: r.repo, CandidateSHA: j.Source, Conclusion: forge.ConclusionSuccess, RunID: "r1", JobID: "j2", RunAttempt: "2"},
			}
		}},
		"only superseded jobs": {jobs: func(r *rig, j union.Job) []forge.JobExecution {
			return []forge.JobExecution{
				{Repo: r.repo, CandidateSHA: j.Source, Conclusion: forge.ConclusionSuccess, RunID: "r1", JobID: "j1", RunAttempt: "1", SupersededBy: "attempt:2"},
			}
		}},
		"job of another repo": {jobs: func(_ *rig, j union.Job) []forge.JobExecution {
			return []forge.JobExecution{{Repo: "evil/other", CandidateSHA: j.Source, Conclusion: forge.ConclusionSuccess, RunID: "r1", JobID: "j1", RunAttempt: "1"}}
		}},
	}
	for name, tc := range cases {
		t.Run(name, func(t *testing.T) {
			t.Parallel()
			r, _ := oneFeatureTrain(t)
			r.startTrain()
			r.results.set(func(j union.Job) (union.Execution, bool) {
				ex := union.Execution{
					Gate: j.Gate, Source: j.Source, Artifact: j.Artifact, Configuration: j.Configuration,
					Conclusion: candidate.ConclusionSuccess, Evidence: "ci-run", Jobs: tc.jobs(r, j),
				}
				return ex, true
			})
			v := r.finishTrain()
			wantMismatchRecorded(t, r, v)
			if name == "dangling superseded" {
				// A bad supersession is final: it is not retried, and the note names it.
				for _, j := range v.Jobs {
					if j.Note != "supersession" || j.Attempt != 1 {
						t.Errorf("job %+v: want note supersession and no retry", j)
					}
				}
			}
			if name == "job of another repo" {
				r.costs.mu.Lock()
				n := len(r.costs.calls)
				r.costs.mu.Unlock()
				if n != 0 {
					t.Errorf("%d cost records for a job of another repository", n)
				}
			}
		})
	}
}

func TestTrain_NeutralSkippedNotPass(t *testing.T) { // PIP-2
	t.Parallel()
	for _, c := range []candidate.Conclusion{candidate.ConclusionNeutral, candidate.ConclusionSkipped} {
		t.Run(string(c), func(t *testing.T) {
			t.Parallel()
			r, _ := oneFeatureTrain(t)
			r.startTrain()
			r.ci(func(j union.Job) candidate.Conclusion {
				if j.Gate.CheckID == "unit" {
					return c
				}
				return candidate.ConclusionSuccess
			})
			v := r.finishTrain()
			if v.State != "blocked" {
				t.Fatalf("state = %s", v.State)
			}
			if got := attemptsOf(v, "unit"); len(got) != len(v.Manifests) {
				t.Errorf("unit attempts = %v: a final conclusion was retried", got)
			}
		})
	}
}

func TestTrain_JobTimeoutCountsAsAttempt(t *testing.T) {
	t.Parallel()
	r, _ := oneFeatureTrain(t)
	r.startTrain()
	// No result ever arrives. Each timeout is an attempt of its own, and the cap ends the retries.
	for range 3 {
		r.clock.Advance(7 * time.Hour)
		r.mustReread()
	}
	r.clock.Advance(7 * time.Hour)
	r.mustReread()
	s := r.sched()
	v := r.train(s.Seq)
	if v.State != "blocked" {
		t.Fatalf("state = %s (%s)", v.State, v.Reason)
	}
	for _, j := range v.Jobs {
		if j.Recorded == nil || j.Recorded.Conclusion != "timed-out" || j.Recorded.Evidence != "factory-timeout" {
			t.Errorf("job %+v", j)
		}
	}
	if got := attemptsOf(v, "unit"); len(got) != len(v.Manifests)*3 {
		t.Errorf("unit attempts = %d, want the cap for each manifest", len(got))
	}
	// A result that arrives before the deadline is read, not timed out.
	r2, _ := oneFeatureTrain(t)
	r2.startTrain()
	r2.clock.Advance(5 * time.Hour)
	r2.ci(allSuccess)
	r2.mustReread()
	r2.wantState(1, "qualified")
}

func TestTrain_RecordsTrainCost(t *testing.T) { // COST-5
	t.Parallel()
	r, _ := oneFeatureTrain(t)
	v := r.startTrain()
	r.ci(allSuccess)
	done := r.finishTrain()
	if !done.CostRecorded {
		t.Error("CostRecorded is not set")
	}
	r.costs.mu.Lock()
	defer r.costs.mu.Unlock()
	if len(r.costs.calls) != len(r.disp.unique()) {
		t.Fatalf("cost calls = %d, want one per attempt read (%d)", len(r.costs.calls), len(r.disp.unique()))
	}
	for i, c := range r.costs.calls {
		if c.Repo != r.repo || c.Train != v.ID || c.Feature != "" || len(r.costs.jobs[i]) != 1 || r.costs.jobs[i][0].Repo != r.repo {
			t.Errorf("attribution = %+v, jobs = %+v", c, r.costs.jobs[i])
		}
	}
	// The receipt shows the train's cost.
	last := r.comments(r.feats["a"])
	if body := last[len(last)-1].Body; !strings.Contains(body, "Cost: 90 CI seconds") {
		t.Errorf("receipt:\n%s", body)
	}
}

func TestTrain_NoCostsDepIsOptional(t *testing.T) {
	t.Parallel()
	r := newRigWith(t, rigOpts{noCosts: true})
	a := r.newFeature("a", "featA")
	r.pass(a, "run-a")
	r.startTrain()
	r.ci(allSuccess)
	if v := r.finishTrain(); v.State != "qualified" || v.CostRecorded {
		t.Errorf("state = %s, cost recorded = %v", v.State, v.CostRecorded)
	}
}

func count(s []string, v string) int {
	n := 0
	for _, x := range s {
		if x == v {
			n++
		}
	}
	return n
}

func TestTrain_MismatchedExecutionCostNotRecorded(t *testing.T) { // COST-5
	t.Parallel()
	r, _ := oneFeatureTrain(t)
	v := r.startTrain()
	costCalls := func() int {
		r.costs.mu.Lock()
		defer r.costs.mu.Unlock()
		n := 0
		for _, a := range r.costs.calls {
			if a.Train == v.ID {
				n++
			}
		}
		return n
	}
	// Attempt 1 answers with an execution of another gate, which carries a job: not this train's work. Later attempts
	// are cancelled and match the job: they cost.
	r.results.set(func(j union.Job) (union.Execution, bool) {
		ex := union.Execution{
			Gate: j.Gate, Source: j.Source, Artifact: j.Artifact, Configuration: j.Configuration,
			Conclusion: candidate.ConclusionCancelled, Evidence: "ci-run",
			Jobs: []forge.JobExecution{{Repo: r.repo, CandidateSHA: j.Source, Conclusion: forge.ConclusionSuccess, RunID: "run-" + j.Key[len(j.Key)-6:], JobID: "job-1", RunAttempt: "1"}},
		}
		if j.Attempt == 1 {
			ex.Gate.CheckID = "other-check"
		}
		return ex, true
	})
	r.tick()
	if n := costCalls(); n != 0 {
		t.Fatalf("%d cost records for executions of another gate", n)
	}
	for _, j := range r.train(1).Jobs {
		if j.Attempt == 1 && (j.Recorded == nil || j.Recorded.Conclusion != "mismatch") {
			t.Fatalf("attempt 1 = %+v, want a mismatch", j.Recorded)
		}
	}
	r.tick()
	if n := costCalls(); n == 0 {
		t.Error("a cancelled execution of the job was not recorded: it cost")
	}
}
