// Copyright 2026 The Lightsout Authors
// SPDX-License-Identifier: Apache-2.0

package github_test

import (
	"errors"
	"testing"

	"github.com/google/go-cmp/cmp"

	"github.com/elliott-davis/lightsout/internal/forge"
)

func checksFixture(f *fixtureServer) {
	f.json(repoAPI+"/commits/"+sha1c+"/check-runs", "check_runs.json")
	f.json(repoAPI+"/actions/runs", "actions_runs.json")
	for _, id := range []string{"10", "20", "30", "40"} {
		f.json(repoAPI+"/actions/runs/"+id+"/jobs", "actions_jobs_"+id+".json")
	}
}

func TestListCheckRunsKeepsTheTrueProducer(t *testing.T) { // CON-4, SEC-11
	t.Parallel()
	f := newFixtureServer(t)
	checksFixture(f)
	got, err := f.client().ListCheckRuns(t.Context(), repoID, sha1c)
	if err != nil || len(got) != 10 {
		t.Fatalf("ListCheckRuns = %d runs, %v", len(got), err)
	}
	byID := map[string]forge.CheckRun{}
	for _, c := range got {
		byID[c.ID] = c
	}
	// The foreign app's run is named like the Actions job 401 and keeps its own producer (SEC-11).
	if g := byID["999"]; g.Name != "gate" || g.ProducerAppID != "4242" {
		t.Fatalf("foreign check run = %+v", g)
	}
	if g := byID["103"]; g.ProducerAppID != "15368" || g.Conclusion != forge.ConclusionSuccess || g.Status != forge.CheckCompleted {
		t.Fatalf("actions check run = %+v", g)
	}
	// stale, action_required and startup_failure are completed non-successes, never "no conclusion" (PIP-2).
	for _, id := range []string{"500", "501", "105"} {
		if c := byID[id]; c.Status != forge.CheckCompleted || c.Conclusion == forge.ConclusionNone || c.Conclusion == forge.ConclusionSuccess {
			t.Errorf("check run %s = %+v, want a completed non-success", id, c)
		}
	}
}

// jobsByID reads the fixture's job executions by job ID.
func jobsByID(t *testing.T) map[string]forge.JobExecution {
	t.Helper()
	f := newFixtureServer(t)
	checksFixture(f)
	got, err := f.client().ListJobExecutions(t.Context(), repoID, sha1c)
	if err != nil {
		t.Fatal(err)
	}
	byID := map[string]forge.JobExecution{}
	for i := range got {
		byID[got[i].JobID] = got[i]
	}
	if len(got) != len(byID) || len(got) != 8 {
		t.Fatalf("got %d job executions: %+v", len(got), got)
	}
	for i := range got {
		j := &got[i]
		if j.Provenance == forge.ProvenanceComplete && (j.ProducerAppID == "" || j.WorkflowRepo == "" || j.WorkflowPath == "" || j.WorkflowCommit == "" || j.RunAttempt == "") {
			t.Errorf("job %s is Complete with a missing field: %+v", j.JobID, *j)
		}
	}
	return byID
}

func TestJobExecutionCompleteJobNamesEveryField(t *testing.T) { // PIP-2
	t.Parallel()
	got := jobsByID(t)["101"]
	want := forge.JobExecution{
		Repo: repoID, CandidateSHA: sha1c, Event: "merge_group", ProducerAppID: "15368", WorkflowRepo: repoID,
		WorkflowPath: ".github/workflows/ci.yml", WorkflowCommit: sha1c, RunID: "10", RunAttempt: "1",
		Provenance: forge.ProvenanceComplete, JobKey: "test (linux, 1.22)", JobID: "101", Conclusion: forge.ConclusionFailure,
		Started: got.Started, Completed: got.Completed,
	}
	if diff := cmp.Diff(want, got); diff != "" {
		t.Fatalf("job 101 (-want +got):\n%s", diff)
	}
	if got.Started.IsZero() || got.Completed.IsZero() {
		t.Fatal("times were dropped")
	}
}

func TestJobExecutionRerunSupersedesOnlyItsOwnLeg(t *testing.T) { // PIP-2
	t.Parallel()
	byID := jobsByID(t)
	if byID["101"].SupersededBy != "" || byID["103"].SupersededBy != "" || byID["104"].SupersededBy != "" {
		t.Errorf("legs that were not rerun were marked: 101=%q 103=%q 104=%q", byID["101"].SupersededBy, byID["103"].SupersededBy, byID["104"].SupersededBy)
	}
	if byID["102"].SupersededBy != "103" || byID["102"].Conclusion != forge.ConclusionFailure {
		t.Errorf("mac attempt 1 = %+v, want superseded by 103", byID["102"])
	}
	if byID["103"].RunAttempt != "2" || byID["103"].Conclusion != forge.ConclusionSuccess || byID["103"].Provenance != forge.ProvenanceComplete {
		t.Errorf("mac attempt 2 = %+v", byID["103"])
	}
}

func TestJobExecutionConclusions(t *testing.T) { // PIP-2
	t.Parallel()
	byID := jobsByID(t)
	if j := byID["104"]; j.Conclusion != forge.ConclusionSkipped || j.Started.IsZero() {
		t.Errorf("a skipped job with a start time = %+v, want it to stay skipped", j)
	}
	if c := byID["105"].Conclusion; c == forge.ConclusionNone || c == forge.ConclusionSuccess {
		t.Errorf("startup_failure conclusion = %v, want a completed non-success", c)
	}
}

func TestJobExecutionIncompleteProvenance(t *testing.T) { // PIP-2, CON-4, SEC-11
	t.Parallel()
	byID := jobsByID(t)
	// A job of a reusable-workflow run: the callee is not bound to the job, so it is not named.
	if j := byID["201"]; j.Provenance != forge.ProvenanceIncomplete || j.WorkflowRepo != "" || j.WorkflowPath != "" || j.WorkflowCommit != "" ||
		j.Conclusion != forge.ConclusionSuccess || j.ProducerAppID != "15368" {
		t.Errorf("job 201 = %+v", j)
	}
	// A pull_request job runs the merge commit, which no field names.
	if j := byID["301"]; j.Provenance != forge.ProvenanceIncomplete || j.WorkflowCommit != "" || j.WorkflowPath != ".github/workflows/ci.yml" || j.Event != "pull_request" {
		t.Errorf("job 301 = %+v", j)
	}
	// A same-name check from another app is not the job's check run.
	if j := byID["401"]; j.Provenance != forge.ProvenanceIncomplete || j.ProducerAppID != "" {
		t.Errorf("job 401 = %+v: the producer must come only from the check run with the job's own ID", j)
	}
}

func TestListJobExecutionsIgnoresOtherCommitsAndFailsWhole(t *testing.T) { // PIP-2
	t.Parallel()
	t.Run("a job list that fails is an error and no list", func(t *testing.T) {
		t.Parallel()
		f := newFixtureServer(t)
		checksFixture(f)
		f.status(repoAPI+"/actions/runs/30/jobs", 500, `{}`, nil)
		if got, err := f.client().ListJobExecutions(t.Context(), repoID, sha1c); err == nil || got != nil {
			t.Fatalf("ListJobExecutions = %d jobs, %v, want an error and no partial list", len(got), err)
		}
	})
	t.Run("a run of another commit is not evidence", func(t *testing.T) {
		t.Parallel()
		f := newFixtureServer(t)
		f.json(repoAPI+"/commits/"+sha1c+"/check-runs", `{"total_count":0,"check_runs":[]}`)
		f.json(repoAPI+"/actions/runs", `{"total_count":1,"workflow_runs":[{"id":1,"event":"push","head_sha":"`+sha1b+`","run_attempt":1,"path":"x.yml","repository":{"id":1000}}]}`)
		got, err := f.client().ListJobExecutions(t.Context(), repoID, sha1c)
		if err != nil || len(got) != 0 {
			t.Fatalf("ListJobExecutions = %+v, %v", got, err)
		}
	})
	t.Run("a job that belongs to another run is incomplete", func(t *testing.T) {
		t.Parallel()
		f := newFixtureServer(t)
		checksFixture(f)
		f.json(repoAPI+"/actions/runs/40/jobs", `{"total_count":1,"jobs":[{"id":401,"run_id":10,"run_attempt":1,"name":"gate","head_sha":"`+sha1c+`"}]}`)
		if _, err := f.client().ListJobExecutions(t.Context(), repoID, sha1c); !errors.Is(err, forge.ErrIncomplete) {
			t.Fatalf("error = %v, want ErrIncomplete", err)
		}
	})
	t.Run("a short SHA is refused without a request", func(t *testing.T) {
		t.Parallel()
		f := newFixtureServer(t)
		if _, err := f.client().ListJobExecutions(t.Context(), repoID, "main"); !errors.Is(err, forge.ErrInvalid) {
			t.Fatalf("error = %v, want ErrInvalid", err)
		}
		if len(f.requests()) != 0 {
			t.Fatalf("requests: %v", f.requests())
		}
	})
}
