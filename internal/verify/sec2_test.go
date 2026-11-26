// Copyright 2026 The Lightsout Authors
// SPDX-License-Identifier: Apache-2.0

package verify_test

import (
	"strings"
	"testing"
	"time"

	"github.com/elliott-davis/lightsout/internal/forge"
	"github.com/elliott-davis/lightsout/internal/store"
	"github.com/elliott-davis/lightsout/internal/store/memstore"
	"github.com/elliott-davis/lightsout/internal/verify"
)

func TestVerify_RulesRefusedBlocksEveryMerge(t *testing.T) { // SEC-2, #25
	t.Parallel()
	for name, mut := range map[string]func(*forge.BranchRules){
		"no queue":  func(r *forge.BranchRules) { r.MergeQueueRequired = false },
		"unpinned":  func(r *forge.BranchRules) { r.RequiredChecks[0].AppID = "" },
		"squash":    func(r *forge.BranchRules) { r.MergeMethod = forge.MergeMethodSquash },
		"headgreen": func(r *forge.BranchRules) { r.MergeGrouping = forge.MergeGroupingHeadGreen },
		"app bypass": func(r *forge.BranchRules) {
			r.BypassActors = []forge.Actor{{Forge: forgeName, ID: "1", Kind: forge.ActorApp}}
		},
		"deploy key": func(r *forge.BranchRules) { r.Bypass = []forge.BypassEntry{{Kind: forge.BypassKindDeployKey}} },
		"team":       func(r *forge.BranchRules) { r.Bypass = []forge.BypassEntry{{Kind: forge.BypassKindTeam, ID: "3"}} },
		"write role": func(r *forge.BranchRules) {
			r.Bypass = []forge.BypassEntry{{Kind: forge.BypassKindRepositoryRole, ID: "4"}}
		},
		"evaluate": func(r *forge.BranchRules) { r.Enforcement = forge.EnforcementEvaluate },
		"empty":    func(r *forge.BranchRules) { *r = forge.BranchRules{Complete: true} },
		"activation check": func(r *forge.BranchRules) {
			r.RequiredChecks = append(r.RequiredChecks, forge.RequiredCheck{Context: verify.ActivationCheckName, AppID: "1"})
		},
	} {
		t.Run(name, func(t *testing.T) {
			t.Parallel()
			r := newRig(t, memStore, func(o *rigOpts) { o.rules = mut })
			pr, cand := ready(t, r)
			r.ticks(4, pr)
			if r.successes(cand) != 0 || r.latest(cand).Conclusion != forge.ConclusionFailure {
				t.Fatalf("a merge was not blocked: %+v", r.runs(cand))
			}
			// The pull request head says so too.
			head, err := r.fg.GetPullRequest(t.Context(), r.repo, pr)
			if err != nil {
				t.Fatal(err)
			}
			if got := r.latest(head.HeadSHA); got.Conclusion != forge.ConclusionFailure || !strings.Contains(got.Output.Title, "Install rules refused") {
				t.Errorf("the admission on the head = %+v, want a failure that names the install rules", got)
			}
			if l := r.labels(pr); len(l) != 1 || l[0] != "blocked" {
				t.Errorf("labels = %v, want blocked", l)
			}
		})
	}
}

func TestVerify_NoAuditorRequiresLightsOn(t *testing.T) { // #25, CON-8
	memOnly(t, func(t *testing.T, r *rig) {
		t.Helper()
		// Rebuild with an unaudited reader whose bypass list is hidden.
		r2 := newRig(t, memStore, func(o *rigOpts) { o.unaudited, o.rules = true, lightsOnRules })
		_ = r
		pr, cand := ready(t, r2)
		r2.ticks(3, pr)
		if r2.successes(cand) != 0 {
			t.Fatalf("a dark merge without an auditor: %+v", r2.runs(cand))
		}
		out := r2.latest(cand).Output.Summary
		if !strings.Contains(out, verify.ReasonDeclarationMissing) || !strings.Contains(out, "lights-on") {
			t.Errorf("the verdict does not say the merge needs lights-on:\n%s", out)
		}
		// With the declaration and the owner's approval of the exact head, it passes.
		r2.setBody(pr, declaration)
		r2.tick(pr)
		ts := r2.targetsOf(pr)
		if len(ts) == 0 {
			t.Fatal("no approval target after the declaration")
		}
		for _, tg := range ts {
			if err := r2.approve(pr, r2.carol, "approve-lights-on", tg.Revision); err != nil {
				t.Fatal(err)
			}
		}
		r2.ticks(3, pr)
		if r2.successes(cand) != 1 {
			t.Errorf("did not pass with the approval: %+v", r2.runs(cand))
		}
	})
}

func TestVerify_SuccessOnlyThroughIntent(t *testing.T) { // SEC-2
	memOnly(t, func(t *testing.T, r *rig) {
		t.Helper()
		pr, cand := ready(t, r)
		if err := r.repoPass(); err != nil {
			t.Fatal(err)
		}
		if err := r.reread(pr); err != nil {
			t.Fatal(err)
		}
		if r.successes(cand) != 0 || r.candidateState(pr, cand) != "intent" {
			t.Fatalf("after one re-read: state %s, runs %+v", r.candidateState(pr, cand), r.runs(cand))
		}
		if r.auditCount("verify-pass-intent") != 1 || r.auditCount("verify-published") != 0 {
			t.Errorf("audit: %d intents, %d publications after the first re-read", r.auditCount("verify-pass-intent"), r.auditCount("verify-published"))
		}
		if err := r.reread(pr); err != nil {
			t.Fatal(err)
		}
		if r.successes(cand) != 1 || r.auditCount("verify-published") != 1 {
			t.Errorf("after the second: %d successes, %d publications", r.successes(cand), r.auditCount("verify-published"))
		}
		// The intent came first in the chain.
		var order []string
		for _, e := range r.entries() {
			if strings.HasPrefix(e.Target, "verify-") {
				order = append(order, e.Target)
			}
		}
		if len(order) != 2 || order[0] != "verify-pass-intent" || order[1] != "verify-published" {
			t.Errorf("audit order = %v", order)
		}
	})
}

func TestVerify_NeverPublishesNeutralOrSkipped(t *testing.T) { // PIP-2, SEC-2
	memOnly(t, func(t *testing.T, r *rig) {
		t.Helper()
		r.noGate = true
		pr := r.addPR(r.alice, map[string]string{"svc/b/new.go": "package b\n"}, false)
		g := r.queue(pr)
		cand := g.Members[0].CandidateSHA
		check := func(stage string) {
			t.Helper()
			for _, run := range r.runs(cand) {
				if run.Conclusion == forge.ConclusionNeutral || run.Conclusion == forge.ConclusionSkipped || run.Conclusion == forge.ConclusionCancelled || run.Conclusion == forge.ConclusionTimedOut {
					t.Fatalf("%s: a %s run: %+v", stage, run.Conclusion, run)
				}
			}
		}
		r.ticks(2, pr)
		check("no evidence")
		r.passGate(cand, "secret-scan")
		r.ticks(2, pr)
		check("gate passed, check missing")
		r.passCI(cand)
		r.ticks(3, pr)
		check("passed")
		r.advancePolicy()
		r.tick(pr)
		check("revoked")
	})
}

func TestVerify_LaterMemberWaitsForPublishedEarlier(t *testing.T) { // SEC-2
	memOnly(t, func(t *testing.T, r *rig) {
		t.Helper()
		p0 := r.addPR(r.alice, map[string]string{"svc/b/one.go": "package b\n"}, false)
		p1 := r.addPR(r.alice, map[string]string{"svc/b/two.go": "package b\n"}, false)
		g := r.queue(p0, p1)
		m0, m1 := g.Members[0].CandidateSHA, g.Members[1].CandidateSHA
		r.passCI(m0)
		r.passCI(m1)
		if err := r.repoPass(); err != nil {
			t.Fatal(err)
		}
		if err := r.reread(p0); err != nil { // M0: intent only
			t.Fatal(err)
		}
		if err := r.reread(p1); err != nil {
			t.Fatal(err)
		}
		if r.candidateState(p0, m0) != "intent" || r.candidateState(p1, m1) == "intent" || r.candidateState(p1, m1) == "published" {
			t.Fatalf("M0 %s, M1 %s: a later member recorded an intent over an unpublished one", r.candidateState(p0, m0), r.candidateState(p1, m1))
		}
		// M0's gate runs again and fails: its intent is withdrawn, and M1 never publishes.
		if err := r.fg.AddJobExecution(t.Context(), forge.JobExecution{
			Repo: r.repo, CandidateSHA: m0, Event: "merge_group", ProducerAppID: "1", WorkflowRepo: r.repo, WorkflowPath: wfPath,
			WorkflowCommit: wfRevision, JobKey: "secret-scan", RunID: "run-" + m0[:6], RunAttempt: "2", JobID: "job-again",
			Started: r.clock.Now(), Completed: r.clock.Now(), Conclusion: forge.ConclusionFailure, Provenance: forge.ProvenanceComplete,
		}); err != nil {
			t.Fatal(err)
		}
		r.ticks(3, p0, p1)
		if r.candidateState(p0, m0) == "published" || r.successes(m0) != 0 || r.successes(m1) != 0 {
			t.Errorf("M0 %s with %d successes and M1 with %d", r.candidateState(p0, m0), r.successes(m0), r.successes(m1))
		}
	})
}

func TestVerify_MergeWithoutVerdictAudited(t *testing.T) { // SEC-2
	memOnly(t, func(t *testing.T, r *rig) {
		t.Helper()
		pr, cand := ready(t, r)
		r.tick(pr) // an intent: no pass was published
		head, _ := r.fg.GetPullRequest(t.Context(), r.repo, pr)
		m := forge.ObservedMerge{Repo: r.repo, PR: pr, HeadSHA: head.HeadSHA, MergedCommit: cand, MergedBy: r.carol}
		if err := r.fg.RecordMerge(t.Context(), r.repo, m); err != nil {
			t.Fatal(err)
		}
		r.tick(pr)
		if n := r.auditCount("merge-without-verdict"); n != 1 {
			t.Fatalf("merge-without-verdict records = %d, want 1", n)
		}
		r.tick(pr) // seen again: recorded once
		if n := r.auditCount("merge-without-verdict"); n != 1 {
			t.Errorf("merge-without-verdict records = %d after another pass, want 1", n)
		}
		if len(r.rec.merges) != 1 || r.rec.merges[0].HadPass {
			t.Errorf("observer = %+v, want one merge with no pass", r.rec.merges)
		}
	})
}

func TestVerify_CrashAfterPublishNoFalseBreach(t *testing.T) { // SEC-2
	memOnly(t, func(t *testing.T, r *rig) {
		t.Helper()
		pr, cand := ready(t, r)
		r.tick(pr) // the intent
		if err := r.repoPass(); err != nil {
			t.Fatal(err)
		}
		// The success reaches the forge, then the transaction that records it never runs (a crash).
		if _, err := r.v.RereadPullRequest(t.Context(), r.repo, pr); err != nil {
			t.Fatal(err)
		}
		if r.successes(cand) != 1 || r.candidateState(pr, cand) != "intent" {
			t.Fatalf("setup: %d successes, state %s", r.successes(cand), r.candidateState(pr, cand))
		}
		head, _ := r.fg.GetPullRequest(t.Context(), r.repo, pr)
		m := forge.ObservedMerge{Repo: r.repo, PR: pr, HeadSHA: head.HeadSHA, MergedCommit: cand, MergedBy: r.carol}
		if err := r.fg.RecordMerge(t.Context(), r.repo, m); err != nil {
			t.Fatal(err)
		}
		r.tick(pr)
		if n := r.auditCount("merge-without-verdict"); n != 0 {
			t.Errorf("a false breach: %d records", n)
		}
		if r.successes(cand) != 1 {
			t.Errorf("a duplicate success: %d", r.successes(cand))
		}
	})
}

func TestVerify_FactoryNeverEnqueuesHumanPR(t *testing.T) { // INT-14
	memOnly(t, func(t *testing.T, r *rig) {
		t.Helper()
		human := r.addPR(r.alice, map[string]string{"svc/b/h.go": "package b\n"}, false)
		factory := r.addPR(r.alice, map[string]string{"svc/b/f.go": "package b\n"}, true)
		draft := r.addPR(r.alice, map[string]string{"svc/b/d.go": "package b\n"}, true)
		if err := r.fg.SetPullRequestDraft(t.Context(), r.repo, draft, true); err != nil {
			t.Fatal(err)
		}
		r.tick(human, factory, draft)
		es, err := r.fg.QueueEntries(t.Context(), r.repo)
		if err != nil {
			t.Fatal(err)
		}
		var queued []int
		for _, e := range es {
			queued = append(queued, e.PR)
		}
		if len(queued) != 1 || queued[0] != factory {
			t.Fatalf("queued = %v, want only the factory pull request %d", queued, factory)
		}
	})
}

// memStore is a storeMaker for the in-memory store.
func memStore(t *testing.T, clock func() time.Time) store.Store {
	t.Helper()
	st, err := memstore.New(clock)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = st.Close() })
	return st
}
