// Copyright 2026 The Lightsout Authors
// SPDX-License-Identifier: Apache-2.0

package verify_test

import (
	"strings"
	"testing"

	"github.com/elliott-davis/lightsout/internal/activation"
	"github.com/elliott-davis/lightsout/internal/forge"
	"github.com/elliott-davis/lightsout/internal/intake"
	"github.com/elliott-davis/lightsout/internal/specplan"
)

// blocked checks that the candidate never passes and its latest run is a failure naming the reason.
func blocked(t *testing.T, r *rig, cand, reason string) {
	t.Helper()
	l := r.latest(cand)
	if r.successes(cand) != 0 || l.Conclusion != forge.ConclusionFailure || !strings.Contains(l.Output.Summary, reason) {
		t.Fatalf("want a failure naming %q, got %+v", reason, r.runs(cand))
	}
}

// ---- SEC-4: the baseline scans are the factory's ----

func TestVerify_FailedSecretScanBlocks(t *testing.T) { // SEC-4
	memOnly(t, func(t *testing.T, r *rig) {
		t.Helper()
		r.noGate = true
		pr := r.addPR(r.alice, map[string]string{"svc/b/new.go": "package b\n"}, false)
		cand := r.queue(pr).Members[0].CandidateSHA
		r.passCI(cand)
		r.addExec(cand, "secret-scan", forge.ConclusionFailure)
		r.ticks(3, pr)
		blocked(t, r, cand, "gate-not-passed")
	})
}

func TestVerify_MissingDependencyScanBlocks(t *testing.T) { // SEC-4
	memOnly(t, func(t *testing.T, r *rig) {
		t.Helper()
		r.gates = []string{"secret-scan", "dependency-scan"}
		r.setPolicy(r.pol.active.Revision)
		pr := r.addPR(r.alice, map[string]string{"svc/b/new.go": "package b\n"}, false)
		r.noGate = true
		cand := r.queue(pr).Members[0].CandidateSHA
		r.passCI(cand)
		r.passGate(cand, "secret-scan") // the dependency scan never ran
		r.ticks(3, pr)
		if r.successes(cand) != 0 {
			t.Fatalf("passed without the dependency scan: %+v", r.runs(cand))
		}
		r.passGate(cand, "dependency-scan")
		r.ticks(3, pr)
		if r.successes(cand) != 1 {
			t.Errorf("did not pass with both scans: %+v", r.runs(cand))
		}
	})
}

func TestVerify_BaselineScansAreFactoryOwned(t *testing.T) { // SEC-4, CON-4
	memOnly(t, func(t *testing.T, r *rig) {
		t.Helper()
		// A change that edits the contract to weaken the scans touches a protected path: it cannot merge.
		pr := r.addPR(r.alice, map[string]string{".factory.yaml": rootYAML + "agents:\n  verify: []\n"}, false)
		cand := r.queue(pr).Members[0].CandidateSHA
		r.passCI(cand)
		r.ticks(3, pr)
		blocked(t, r, cand, "shape-blocked")
	})
}

// ---- NFR-6: provenance trailers ----

func TestVerify_AgentCommitWithoutTrailerBlocks(t *testing.T) { // NFR-6
	memOnly(t, func(t *testing.T, r *rig) {
		t.Helper()
		r.msg = "change without a trailer"
		pr := r.addPR(r.alice, map[string]string{"svc/b/new.go": "package b\n"}, true)
		cand := r.queue(pr).Members[0].CandidateSHA
		r.passCI(cand)
		r.ticks(3, pr)
		blocked(t, r, cand, verifyReason("provenance-trailer-missing"))
	})
}

func verifyReason(s string) string { return s }

func TestVerify_ContractTrailerRequiredAlongsideAssistedBy(t *testing.T) { // NFR-6
	r := newRig(t, memStore, func(o *rigOpts) {
		o.files = map[string]string{".factory.yaml": rootYAML + "provenance:\n  trailers: [Reviewed-by]\n"}
	})
	t.Parallel()
	pr := r.addPR(r.alice, map[string]string{"svc/b/new.go": "package b\n"}, true) // Assisted-by only
	cand := r.queue(pr).Members[0].CandidateSHA
	r.passCI(cand)
	r.ticks(3, pr)
	blocked(t, r, cand, "provenance-trailer-missing")
}

func TestVerify_HumanPRNotCheckedForTrailer(t *testing.T) { // NFR-6
	memOnly(t, func(t *testing.T, r *rig) {
		t.Helper()
		pr, cand := ready(t, r) // a human pull request: its commit has no trailer
		r.ticks(2, pr)
		if r.successes(cand) != 1 {
			t.Errorf("a human pull request was held to the trailers: %+v", r.runs(cand))
		}
	})
}

func TestVerify_TooManyCommitsBlocksThatPROnly(t *testing.T) { // NFR-6
	memOnly(t, func(t *testing.T, r *rig) {
		t.Helper()
		big := r.addPR(r.alice, map[string]string{"svc/b/big.go": "package b\n"}, true)
		other := r.addPR(r.alice, map[string]string{"svc/b/ok.go": "package b\n"}, false)
		g := r.queue(big, other)
		for _, m := range g.Members {
			r.passCI(m.CandidateSHA)
		}
		r.flaky.mu.Lock()
		r.flaky.shortHead[g.Members[0].HeadSHA] = true
		r.flaky.mu.Unlock()
		r.ticks(4, big, other)
		blocked(t, r, g.Members[0].CandidateSHA, "inputs-incomplete")
		if r.successes(g.Members[1].CandidateSHA) != 0 {
			// The other member waits for the first one to publish (SEC-2) but is not itself blocked as incomplete.
			t.Errorf("a success behind an unpublished member: %+v", r.runs(g.Members[1].CandidateSHA))
		}
		if l := r.latest(g.Members[1].CandidateSHA); strings.Contains(l.Output.Summary, "inputs-incomplete") {
			t.Errorf("the other pull request is blocked as incomplete: %+v", l)
		}
	})
}

// ---- notes of earlier items ----

func TestVerify_AgentSpecEditRefused(t *testing.T) { // INT-5
	memOnly(t, func(t *testing.T, r *rig) {
		t.Helper()
		pr := r.addPR(r.alice, map[string]string{specplan.SpecDir + "/issue-12/spec.md": "# changed\n"}, true)
		cand := r.queue(pr).Members[0].CandidateSHA
		r.passCI(cand)
		r.ticks(3, pr)
		blocked(t, r, cand, "spec-path-edited")
	})
}

func TestVerify_FixKindFailsClosed(t *testing.T) { // INT-10
	memOnly(t, func(t *testing.T, r *rig) {
		t.Helper()
		pr := r.addPR(r.alice, map[string]string{"svc/b/fix.go": "package b\n"}, true)
		r.plans.mu.Lock()
		p := r.plans.by[pr]
		p.view.Kind = intake.TypeFix
		r.plans.by[pr] = p
		r.plans.mu.Unlock()
		cand := r.queue(pr).Members[0].CandidateSHA
		r.passCI(cand)
		r.ticks(3, pr)
		blocked(t, r, cand, "fix-merge-unwired")
	})
}

func TestVerify_NoActivePolicyBlocks(t *testing.T) { // CON-2
	memOnly(t, func(t *testing.T, r *rig) {
		t.Helper()
		pr, cand := ready(t, r)
		r.pol.mu.Lock()
		r.pol.err = activation.ErrNoActivePolicy
		r.pol.mu.Unlock()
		r.ticks(3, pr)
		blocked(t, r, cand, "no-active-policy")
	})
}

func TestVerify_ProposalSkipped(t *testing.T) { // CON-6
	memOnly(t, func(t *testing.T, r *rig) {
		t.Helper()
		pr, cand := ready(t, r)
		issue, err := r.fg.GetIssue(t.Context(), r.repo, pr)
		if err != nil {
			t.Fatal(err)
		}
		r.props.nodes[issue.NodeID] = true
		r.ticks(3, pr)
		if len(r.runs(cand)) != 0 {
			t.Errorf("a protected proposal got check runs: %+v", r.runs(cand))
		}
		if _, ok := r.prRow(pr); ok {
			t.Error("a protected proposal got a verify row")
		}
	})
}

func TestVerify_SwitchPRMustAddExactlyPlanKey(t *testing.T) { // INT-14, FLG-1
	memOnly(t, func(t *testing.T, r *rig) {
		t.Helper()
		flag := `{"$schema":"https://flagd.dev/schema/v0/flags.json","flags":{"other-key":{"state":"ENABLED","variants":{"on":true,"off":false},"defaultVariant":"off"}}}`
		pr := r.addPR(r.alice, map[string]string{"flags/demo.flagd.json": flag}, true)
		r.plans.mu.Lock()
		p := r.plans.by[pr]
		p.view.Kind, p.view.Key = intake.TypeFeature, "dark-mode"
		p.view.Plan = &specplan.Plan{
			Kind: specplan.KindFeature, Key: "dark-mode", Issue: 12, Spec: []specplan.SpecItem{{ID: "s1", Text: "do it", Scenarios: []string{"a"}}},
			PRs:      []specplan.PR{{ID: p.pr, Title: "switch", SpecItems: []string{"s1"}, AddsSwitch: true}},
			Complete: true, ScenarioRevision: "sr", ScenarioIDs: []string{"a"},
		}
		r.plans.by[pr] = p
		r.plans.mu.Unlock()
		cand := r.queue(pr).Members[0].CandidateSHA
		r.passCI(cand)
		r.ticks(3, pr)
		blocked(t, r, cand, "switch-introduction")
	})
}

func TestVerify_NoFeaturePRInheritsDarkMergeEvidence(t *testing.T) { // INT-14
	memOnly(t, func(t *testing.T, r *rig) {
		t.Helper()
		r.noGate = true
		p0 := r.addPR(r.alice, map[string]string{"svc/b/one.go": "package b\n"}, false)
		p1 := r.addPR(r.alice, map[string]string{"svc/b/two.go": "package b\n"}, false)
		g := r.queue(p0, p1)
		r.passCI(g.Members[0].CandidateSHA)
		r.passCI(g.Members[1].CandidateSHA)
		// Only the first member's candidate ran: the second, built on it, inherits nothing.
		r.passGate(g.Members[0].CandidateSHA, "secret-scan")
		r.ticks(6, p0, p1)
		if r.successes(g.Members[0].CandidateSHA) != 1 {
			t.Fatalf("the first member did not pass: %+v", r.runs(g.Members[0].CandidateSHA))
		}
		if r.successes(g.Members[1].CandidateSHA) != 0 {
			t.Errorf("the second member passed on its predecessor's evidence: %+v", r.runs(g.Members[1].CandidateSHA))
		}
	})
}

func TestVerify_UnapprovedPlanRevisionGetsNoCredit(t *testing.T) { // INT-18
	memOnly(t, func(t *testing.T, r *rig) {
		t.Helper()
		// A pull request on a factory branch whose plan does not stand (the source says it is not a factory pull request):
		// it is never enqueued by the factory, and gets none of a factory pull request's credit.
		branch := specplan.BranchName("issue-12", "t1")
		r.setRef("refs/heads/"+branch, r.mainSHA)
		sha := r.commit([]string{r.mainSHA}, map[string]string{"README.md": "edit\n"}, "edit")
		r.setRef("refs/heads/"+branch, sha)
		pr, err := r.fg.AddPullRequest(t.Context(), r.repo, r.alice, r.repo, branch, "main")
		if err != nil {
			t.Fatal(err)
		}
		r.tick(pr.Number)
		if es, _ := r.fg.QueueEntries(t.Context(), r.repo); len(es) != 0 {
			t.Errorf("the factory queued a pull request whose plan does not stand: %+v", es)
		}
	})
}

func TestVerify_FailedDependencyScanBlocks(t *testing.T) { // SEC-4
	memOnly(t, func(t *testing.T, r *rig) {
		t.Helper()
		r.gates = []string{"secret-scan", "dependency-scan"}
		r.setPolicy(r.pol.active.Revision)
		r.noGate = true
		pr := r.addPR(r.alice, map[string]string{"svc/b/new.go": "package b\n"}, false)
		cand := r.queue(pr).Members[0].CandidateSHA
		r.passCI(cand)
		r.passGate(cand, "secret-scan")
		r.addExec(cand, "dependency-scan", forge.ConclusionFailure)
		r.ticks(3, pr)
		blocked(t, r, cand, "gate-not-passed")
		if l := r.labels(pr); len(l) != 1 || l[0] != "blocked" {
			t.Errorf("labels = %v, want blocked", l)
		}
	})
}

func TestVerify_NewSwitchNotOffBlocks(t *testing.T) { // FLG-2
	memOnly(t, func(t *testing.T, r *rig) {
		t.Helper()
		// A pull request that adds a switch which is enabled and on by default. Gates and CI pass.
		pr := r.addPR(r.dave, map[string]string{"flags/new.flagd.json": flagOn}, false)
		cand := r.queue(pr).Members[0].CandidateSHA
		r.passCI(cand)
		r.ticks(3, pr)
		blocked(t, r, cand, "switches-blocked")
		// An owner's approval does not clear a block: there is no target to approve.
		_ = r.approve(pr, r.carol, "approve-lights-on", strings.Repeat("a", 64))
		r.ticks(3, pr)
		blocked(t, r, cand, "switches-blocked")
		if r.grants() != 0 {
			t.Errorf("grants = %d, want none", r.grants())
		}
	})
}
