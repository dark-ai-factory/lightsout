// Copyright 2026 The Lightsout Authors
// SPDX-License-Identifier: Apache-2.0

package verify_test

import (
	"testing"

	"github.com/elliott-davis/lightsout/internal/forge"
	"github.com/elliott-davis/lightsout/internal/forge/gittree"
)

// ready builds a dark, passing change in a merge group of one: every gate and every other required check has succeeded
// on the candidate. The change is a human pull request: the oracle and the non-switchable evaluation belong to factory
// pull requests (docs/design/verify.md), and Decide's tests cover them.
func ready(t *testing.T, r *rig) (pr int, cand string) {
	t.Helper()
	pr = r.addPR(r.alice, map[string]string{"svc/b/new.go": "package b\n"}, false)
	g := r.queue(pr)
	cand = g.Members[0].CandidateSHA
	r.passCI(cand)
	return pr, cand
}

func TestVerify_PassOnlyWithMatchingMergeGroupEvidence(t *testing.T) { // PIP-2
	t.Parallel()
	forEachStore(t, func(t *testing.T, mk storeMaker) {
		t.Helper()
		r := newRig(t, mk)
		pr, cand := ready(t, r)
		r.tick(pr) // the intent
		if r.successes(cand) != 0 {
			t.Fatalf("a success after one round: %+v", r.runs(cand))
		}
		r.tick(pr) // the publish
		if r.successes(cand) != 1 || r.candidateState(pr, cand) != "published" {
			t.Fatalf("successes = %d, state %s, want one published pass (runs %+v)", r.successes(cand), r.candidateState(pr, cand), r.runs(cand))
		}
		r.ticks(2, pr)
		if r.successes(cand) != 1 {
			t.Errorf("a pass that stands is published once: %d successes", r.successes(cand))
		}
	})
}

func TestVerify_SkippedJobInGreenWorkflowBlocks(t *testing.T) { // PIP-2
	memOnly(t, func(t *testing.T, r *rig) {
		t.Helper()
		r.noGate = true
		pr := r.addPR(r.alice, map[string]string{"svc/b/new.go": "package b\n"}, false)
		g := r.queue(pr)
		cand := g.Members[0].CandidateSHA
		r.passCI(cand)
		r.addExec(cand, "secret-scan", forge.ConclusionSkipped)
		r.ticks(3, pr)
		if r.successes(cand) != 0 || r.latest(cand).Conclusion != forge.ConclusionFailure {
			t.Fatalf("a skipped job gave runs %+v", r.runs(cand))
		}
	})
}

func TestVerify_NeutralMissingStaleForeignBlock(t *testing.T) { // PIP-2, SEC-11
	t.Parallel()
	for name, evidence := range map[string]func(r *rig, cand, tip string){
		"neutral": func(r *rig, cand, _ string) { r.addExec(cand, "secret-scan", forge.ConclusionNeutral) },
		"missing": func(*rig, string, string) {},
		"stale":   func(r *rig, _, _ string) { r.addExec(r.mainSHA, "secret-scan", forge.ConclusionSuccess) },
		"foreign": func(r *rig, cand, _ string) {
			err := r.fg.AddJobExecution(r.t.Context(), forge.JobExecution{
				Repo: r.repo, CandidateSHA: cand, Event: "merge_group", ProducerAppID: "99", WorkflowRepo: r.repo, WorkflowPath: wfPath,
				WorkflowCommit: wfRevision, JobKey: "secret-scan", RunID: "run-x", RunAttempt: "1", JobID: "job-x",
				Started: r.clock.Now(), Completed: r.clock.Now(), Conclusion: forge.ConclusionSuccess, Provenance: forge.ProvenanceComplete,
			})
			if err != nil {
				t.Fatal(err)
			}
		},
	} {
		t.Run(name, func(t *testing.T) {
			memOnly(t, func(t *testing.T, r *rig) {
				t.Helper()
				r.noGate = true
				pr := r.addPR(r.alice, map[string]string{"svc/b/new.go": "package b\n"}, false)
				g := r.queue(pr)
				cand := g.Members[0].CandidateSHA
				r.passCI(cand)
				evidence(r, cand, g.CandidateSHA)
				r.ticks(3, pr)
				if r.successes(cand) != 0 || r.candidateState(pr, cand) == "published" || r.candidateState(pr, cand) == "intent" {
					t.Fatalf("%s evidence gave runs %+v, state %s", name, r.runs(cand), r.candidateState(pr, cand))
				}
			})
		})
	}
}

func TestVerify_TargetIsMemberCandidateNotGroupTip(t *testing.T) { // PIP-2, INT-14
	memOnly(t, func(t *testing.T, r *rig) {
		t.Helper()
		r.noGate = true
		p0 := r.addPR(r.alice, map[string]string{"svc/b/one.go": "package b\n"}, false)
		p1 := r.addPR(r.alice, map[string]string{"svc/b/two.go": "package b\n"}, false)
		g := r.queue(p0, p1)
		m0, m1 := g.Members[0].CandidateSHA, g.Members[1].CandidateSHA
		r.passCI(m0)
		r.passCI(m1)
		r.passGate(m1, "secret-scan") // only the group tip ran its gate
		r.ticks(4, p0, p1)
		if r.successes(m0) != 0 {
			t.Errorf("the first member passed on its successor's evidence: %+v", r.runs(m0))
		}
		if r.successes(m1) != 0 {
			t.Errorf("the tip passed although its predecessor never published: %+v", r.runs(m1))
		}
		r.passGate(m0, "secret-scan")
		r.ticks(6, p0, p1)
		if r.successes(m0) != 1 || r.successes(m1) != 1 {
			t.Errorf("successes = %d and %d once both ran their own gates", r.successes(m0), r.successes(m1))
		}
	})
}

func TestVerify_NewQueueHeadNeedsNewRun(t *testing.T) { // PIP-2
	memOnly(t, func(t *testing.T, r *rig) {
		t.Helper()
		p0 := r.addPR(r.alice, map[string]string{"svc/b/one.go": "package b\n"}, false)
		p1 := r.addPR(r.alice, map[string]string{"svc/b/two.go": "package b\n"}, false)
		g := r.queue(p0, p1)
		for _, m := range g.Members {
			r.passCI(m.CandidateSHA)
		}
		r.ticks(6, p0, p1)
		if r.successes(g.Members[1].CandidateSHA) != 1 {
			t.Fatalf("the group did not pass: %+v", r.runs(g.Members[1].CandidateSHA))
		}
		// The first member leaves: the rest are rebuilt on a new candidate, which has run nothing.
		tree := map[string]string{}
		for k, v := range r.main {
			tree[k] = v
		}
		for k, v := range r.changes[p1] {
			tree[k] = v
		}
		var es []gittree.Entry
		for p, d := range tree {
			es = append(es, gittree.Entry{Path: p, Mode: gittree.ModeBlob, Data: []byte(d)})
		}
		ng, err := r.fg.EjectMember(t.Context(), r.repo, g.CandidateSHA, p0, [][]gittree.Entry{es})
		if err != nil {
			t.Fatal(err)
		}
		fresh := ng.Members[0].CandidateSHA
		r.ticks(4, p1)
		if r.successes(fresh) != 0 {
			t.Fatalf("a success on the rebuilt candidate with no run: %+v", r.runs(fresh))
		}
		r.passGate(fresh, "secret-scan")
		r.passCI(fresh)
		r.ticks(4, p1)
		if r.successes(fresh) != 1 {
			t.Errorf("the rebuilt candidate did not pass once it ran: %+v", r.runs(fresh))
		}
	})
}

func TestVerify_ReevaluatesGateBeforePublishing(t *testing.T) { // PIP-2, SEC-10
	memOnly(t, func(t *testing.T, r *rig) {
		t.Helper()
		pr, cand := ready(t, r)
		r.tick(pr) // intent
		if st := r.candidateState(pr, cand); st != "intent" {
			t.Fatalf("state = %s, want intent", st)
		}
		// The gate runs again and fails between the intent and the publish.
		if err := r.fg.AddJobExecution(t.Context(), forge.JobExecution{
			Repo: r.repo, CandidateSHA: cand, Event: "merge_group", ProducerAppID: "1", WorkflowRepo: r.repo, WorkflowPath: wfPath,
			WorkflowCommit: wfRevision, JobKey: "secret-scan", RunID: "run-" + cand[:6], RunAttempt: "2", JobID: "job-again",
			Started: r.clock.Now(), Completed: r.clock.Now(), Conclusion: forge.ConclusionFailure, Provenance: forge.ProvenanceComplete,
		}); err != nil {
			t.Fatal(err)
		}
		r.tick(pr)
		if r.successes(cand) != 0 || r.candidateState(pr, cand) == "published" {
			t.Fatalf("published over a gate that failed: %+v (state %s)", r.runs(cand), r.candidateState(pr, cand))
		}
		if r.latest(cand).Conclusion != forge.ConclusionFailure {
			t.Errorf("the latest run = %+v, want a failure", r.latest(cand))
		}
	})
}

func TestVerify_OtherRequiredChecksGreenBeforePublish(t *testing.T) { // PIP-2
	memOnly(t, func(t *testing.T, r *rig) {
		t.Helper()
		pr := r.addPR(r.alice, map[string]string{"svc/b/new.go": "package b\n"}, false)
		cand := r.queue(pr).Members[0].CandidateSHA
		r.ticks(4, pr)
		if r.successes(cand) != 0 || r.candidateState(pr, cand) == "intent" || r.candidateState(pr, cand) == "published" {
			t.Fatalf("passed with the other required check missing: %+v", r.runs(cand))
		}
		r.passCI(cand)
		r.ticks(3, pr)
		if r.successes(cand) != 1 {
			t.Errorf("did not pass once the other check was green: %+v", r.runs(cand))
		}
	})
}
