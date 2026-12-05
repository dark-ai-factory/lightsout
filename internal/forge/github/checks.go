// Copyright 2026 The Lightsout Authors
// SPDX-License-Identifier: Apache-2.0

package github

import (
	"context"
	"fmt"
	"net/url"
	"slices"
	"strconv"
	"strings"
	"time"

	"github.com/elliott-davis/lightsout/internal/forge"
)

// filterAll is the value of the check-run and jobs filter that includes every attempt, not only the latest.
const filterAll = "all"

type checkRunDTO struct {
	ID         int64     `json:"id"`
	Name       string    `json:"name"`
	HeadSHA    string    `json:"head_sha"`
	Status     string    `json:"status"`
	Conclusion *string   `json:"conclusion"`
	Started    time.Time `json:"started_at"`
	Completed  time.Time `json:"completed_at"`
	App        *struct {
		ID int64 `json:"id"`
	} `json:"app"`
	Output struct {
		Title   *string `json:"title"`
		Summary *string `json:"summary"`
		Text    *string `json:"text"`
	} `json:"output"`
}

type checkRunsDTO struct {
	Total     int           `json:"total_count"`
	CheckRuns []checkRunDTO `json:"check_runs"`
}

// checkConclusion maps a check run or job conclusion. GitHub's stale, action_required and startup_failure are
// completed outcomes that are not a success, and an unknown value is not a success either: all are
// ConclusionFailure, never ConclusionNone and never a pass (PIP-2). A null conclusion is ConclusionNone.
func checkConclusion(s *string) forge.CheckConclusion {
	if s == nil || *s == "" {
		return forge.ConclusionNone
	}
	switch *s {
	case "success":
		return forge.ConclusionSuccess
	case "neutral":
		return forge.ConclusionNeutral
	case "cancelled":
		return forge.ConclusionCancelled
	case "skipped":
		return forge.ConclusionSkipped
	case "timed_out":
		return forge.ConclusionTimedOut
	}
	return forge.ConclusionFailure
}

func checkStatus(s string) forge.CheckStatus {
	switch s {
	case "queued", "waiting", "requested", "pending":
		return forge.CheckQueued
	case "in_progress":
		return forge.CheckInProgress
	case "completed":
		return forge.CheckCompleted
	}
	return forge.CheckStatusUnknown
}

func deref(s *string) string {
	if s == nil {
		return ""
	}
	return *s
}

func (d *checkRunDTO) checkRun(repo forge.RepoID) forge.CheckRun {
	cr := forge.CheckRun{
		ID: strconv.FormatInt(d.ID, 10), Repo: repo, HeadSHA: d.HeadSHA, Name: d.Name,
		Status: checkStatus(d.Status), Conclusion: checkConclusion(d.Conclusion), Started: d.Started, Completed: d.Completed,
		Output: forge.CheckOutput{Title: deref(d.Output.Title), Summary: deref(d.Output.Summary), Text: deref(d.Output.Text)},
	}
	if d.App != nil && d.App.ID > 0 {
		cr.ProducerAppID = strconv.FormatInt(d.App.ID, 10)
	}
	return cr
}

func (c *Client) checkRunDTOs(ctx context.Context, rp, sha string) ([]checkRunDTO, error) {
	if !isFullSHA(sha) {
		return nil, fmt.Errorf("check runs need a full commit SHA, got %q: %w", sha, forge.ErrInvalid)
	}
	return pageAll(ctx, c, "list check runs", rp+"/commits/"+url.PathEscape(sha)+"/check-runs", url.Values{"filter": {filterAll}},
		func(r *checkRunsDTO) []checkRunDTO { return r.CheckRuns }, func(r *checkRunsDTO) int { return r.Total })
}

// ListCheckRuns implements [forge.CheckReader]: every check run on the commit from every app, each with its true
// producer app ID (CON-4, SEC-11). It is display data, never gate evidence.
func (c *Client) ListCheckRuns(ctx context.Context, repo forge.RepoID, sha string) ([]forge.CheckRun, error) {
	rp, err := repoPath(repo)
	if err != nil {
		return nil, err
	}
	ds, err := c.checkRunDTOs(ctx, rp, sha)
	if err != nil {
		return nil, err
	}
	out := make([]forge.CheckRun, len(ds))
	for i := range ds {
		out[i] = ds[i].checkRun(repo)
	}
	return out, nil
}

type workflowRunDTO struct {
	ID         int64  `json:"id"`
	RunAttempt int    `json:"run_attempt"`
	Event      string `json:"event"`
	HeadSHA    string `json:"head_sha"`
	Path       string `json:"path"`
	Repository *struct {
		ID int64 `json:"id"`
	} `json:"repository"`
	// Referenced is a pointer: an absent key (an answer that does not say) is not the same as an empty list.
	Referenced *[]struct {
		Path string `json:"path"`
	} `json:"referenced_workflows"`
}

type workflowRunsDTO struct {
	Total int              `json:"total_count"`
	Runs  []workflowRunDTO `json:"workflow_runs"`
}

type jobDTO struct {
	ID         int64     `json:"id"`
	RunID      int64     `json:"run_id"`
	RunAttempt int       `json:"run_attempt"`
	Name       string    `json:"name"`
	Status     string    `json:"status"`
	Conclusion *string   `json:"conclusion"`
	HeadSHA    string    `json:"head_sha"`
	Started    time.Time `json:"started_at"`
	Completed  time.Time `json:"completed_at"`
}

type jobsDTO struct {
	Total int      `json:"total_count"`
	Jobs  []jobDTO `json:"jobs"`
}

// commitRunEvents are the events whose workflow file is read at the run's head commit, so the run's head SHA is
// the executed workflow's commit. A pull_request run executes the merge commit, which no run field names.
func commitRunEvents(event string) bool { return event == eventMergeGroup || event == "push" }

// ListJobExecutions implements [forge.CheckReader]: the GitHub Actions jobs of every run at the commit, all
// attempts. It lists Actions jobs only, and fills a field only from the API for that very job:
//
//   - ProducerAppID comes from the job's check run, joined by ID and checked by name and commit.
//   - The workflow's repo and path come from the run. Its commit is the run's head commit only for events that run
//     the commit itself (push and merge_group).
//   - A run that calls reusable workflows has callee jobs that the jobs API does not tie to their callee file
//     (that needs a job-scoped claim such as the OIDC job_workflow_sha), so every job of such a run keeps the
//     callee fields empty and is Incomplete.
//
// Conclusions that are not a success never read as none, and every older attempt of the same job names the latest
// one in SupersededBy.
func (c *Client) ListJobExecutions(ctx context.Context, repo forge.RepoID, sha string) ([]forge.JobExecution, error) {
	rp, err := repoPath(repo)
	if err != nil {
		return nil, err
	}
	crs, err := c.checkRunDTOs(ctx, rp, sha)
	if err != nil {
		return nil, err
	}
	checks := make(map[int64]*checkRunDTO, len(crs))
	for i := range crs {
		checks[crs[i].ID] = &crs[i]
	}
	runs, err := pageAll(ctx, c, "list workflow runs", rp+"/actions/runs", url.Values{"head_sha": {sha}},
		func(r *workflowRunsDTO) []workflowRunDTO { return r.Runs }, func(r *workflowRunsDTO) int { return r.Total })
	if err != nil {
		return nil, err
	}
	var out []forge.JobExecution
	for i := range runs {
		run := &runs[i]
		if run.HeadSHA != sha || run.Repository == nil || strconv.FormatInt(run.Repository.ID, 10) != string(repo) {
			continue // another commit or repository: not evidence about this one
		}
		jobs, err := pageAll(ctx, c, "list jobs", rp+"/actions/runs/"+strconv.FormatInt(run.ID, 10)+"/jobs", url.Values{"filter": {filterAll}},
			func(r *jobsDTO) []jobDTO { return r.Jobs }, func(r *jobsDTO) int { return r.Total })
		if err != nil {
			return nil, err
		}
		for j := range jobs {
			if jobs[j].RunID != run.ID {
				return nil, fmt.Errorf("github: list jobs: job %d belongs to run %d, not %d: %w", jobs[j].ID, jobs[j].RunID, run.ID, forge.ErrIncomplete)
			}
			out = append(out, jobExecution(repo, sha, run, &jobs[j], checks[jobs[j].ID]))
		}
	}
	markSuperseded(out)
	return out, nil
}

// jobExecution builds one record. Provenance is Complete only when no field had to be left out or guessed.
func jobExecution(repo forge.RepoID, sha string, run *workflowRunDTO, job *jobDTO, check *checkRunDTO) forge.JobExecution {
	je := forge.JobExecution{
		Repo: repo, CandidateSHA: sha, Event: run.Event, JobKey: job.Name,
		RunID: strconv.FormatInt(run.ID, 10), JobID: strconv.FormatInt(job.ID, 10),
		Started: job.Started, Completed: job.Completed, Conclusion: checkConclusion(job.Conclusion),
	}
	if job.RunAttempt > 0 {
		je.RunAttempt = strconv.Itoa(job.RunAttempt)
	}
	complete := job.HeadSHA == sha && job.RunAttempt > 0 && job.Name != "" && run.Event != "" && isFullSHA(sha)
	if check != nil && check.Name == job.Name && check.HeadSHA == sha && check.App != nil && check.App.ID > 0 {
		je.ProducerAppID = strconv.FormatInt(check.App.ID, 10)
	} else {
		complete = false
	}
	path, _, _ := strings.Cut(run.Path, "@")
	switch {
	case run.Referenced == nil:
		complete = false // the answer does not say whether reusable workflows were called
	case len(*run.Referenced) > 0:
		complete = false // callee identity is not bound to this job
	case !strings.HasPrefix(path, ".github/workflows/"):
		// A run's own workflow lives in this repository under .github/workflows. Any other path (such as
		// owner/repo/.github/workflows/x.yml) names a file elsewhere, which is not this repository's file.
		complete = false
	default:
		je.WorkflowRepo = repo
		je.WorkflowPath = path
		if commitRunEvents(run.Event) && isFullSHA(run.HeadSHA) {
			je.WorkflowCommit = run.HeadSHA
		} else {
			complete = false
		}
	}
	if complete {
		je.Provenance = forge.ProvenanceComplete
	}
	return je
}

// markSuperseded sets SupersededBy on every attempt of a job (same run and rendered name) that has a later
// attempt, to the latest attempt's job ID. A re-run of one matrix leg supersedes only that leg.
func markSuperseded(jobs []forge.JobExecution) {
	type key struct{ run, name string }
	latest := map[key]int{}
	attempt := func(j *forge.JobExecution) int {
		n, _ := strconv.Atoi(j.RunAttempt)
		return n
	}
	for i := range jobs {
		k := key{jobs[i].RunID, jobs[i].JobKey}
		if cur, ok := latest[k]; !ok || attempt(&jobs[i]) > attempt(&jobs[cur]) {
			latest[k] = i
		}
	}
	for i := range jobs {
		l := latest[key{jobs[i].RunID, jobs[i].JobKey}]
		if attempt(&jobs[i]) < attempt(&jobs[l]) {
			jobs[i].SupersededBy = jobs[l].JobID
		}
	}
	slices.SortStableFunc(jobs, func(a, b forge.JobExecution) int {
		if c := strings.Compare(a.RunID, b.RunID); c != 0 {
			return c
		}
		return strings.Compare(a.JobID, b.JobID)
	})
}
