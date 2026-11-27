// Copyright 2026 The Lightsout Authors
// SPDX-License-Identifier: Apache-2.0

package secregress_test

import (
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/elliott-davis/lightsout/internal/contract"
	"github.com/elliott-davis/lightsout/internal/forge"
	"github.com/elliott-davis/lightsout/internal/forge/fake"
	"github.com/elliott-davis/lightsout/internal/forge/gittree"
	"github.com/elliott-davis/lightsout/internal/gate"
	"github.com/elliott-davis/lightsout/internal/store/storetest"
)

const (
	gateCheck  = "unit-tests"
	gateApp    = "1" // the producer the contracts name
	gateWFPath = ".github/workflows/gate.yml"
	gatePin    = "a4ac7e7ccc7544f12d78ba75fd84289a903511f3"
)

// gateWorld is a repository whose root contract declares a mandatory unit-tests gate, with a pull request in a merge
// group, and the merge-group evidence of every other mandatory gate already in.
type gateWorld struct {
	t         *testing.T
	fg        *fake.Forge
	clock     *storetest.Clock
	repo      forge.RepoID
	eff       *contract.Effective
	target    gate.Target
	head      string
	candidate string
}

// entries is a tree of the files.
func entries(files map[string]string) []gittree.Entry {
	var es []gittree.Entry
	for p, d := range files {
		es = append(es, gittree.Entry{Path: p, Mode: gittree.ModeBlob, Data: []byte(d)})
	}
	return es
}

func newGateWorld(t *testing.T) *gateWorld {
	t.Helper()
	ctx := t.Context()
	clock := storetest.NewClock()
	w := &gateWorld{t: t, clock: clock, fg: fake.New(func() time.Time { return clock.Now().UTC() })}
	var err error
	if w.repo, err = w.fg.AddRepo(ctx, "svc", false); err != nil {
		t.Fatal(err)
	}
	author, err := w.fg.AddActor(ctx, "alice", forge.ActorUser)
	if err != nil {
		t.Fatal(err)
	}
	workflowID := string(w.repo) + "/" + gateWFPath
	main := map[string]string{
		".factory.yaml": "apiVersion: factory/v1alpha1\nkind: Contract\npaths:\n  writable: ['**']\ngates:\n  verify:\n" +
			"    - name: " + gateCheck + "\n      producerId: " + fake.ForgeName + "-app:" + gateApp + "\n      workflowId: \"" + workflowID + "\"\n" +
			"      workflowRevision: '" + gatePin + "'\n      checkId: " + gateCheck + "\n      mandatory: true\n",
		"README.md": "hello\n", "svc/main.go": "package svc\n",
	}
	mainSHA, err := w.fg.CommitTree(ctx, w.repo, nil, "main", entries(main))
	if err != nil {
		t.Fatal(err)
	}
	if err = w.fg.SetRef(ctx, w.repo, "refs/heads/main", mainSHA); err != nil {
		t.Fatal(err)
	}
	change := map[string]string{"svc/a.go": "package svc\n"}
	for p, d := range main {
		if _, ok := change[p]; !ok {
			change[p] = d
		}
	}
	headSHA, err := w.fg.CommitTree(ctx, w.repo, []string{mainSHA}, "change", entries(change))
	if err != nil {
		t.Fatal(err)
	}
	if err = w.fg.SetRef(ctx, w.repo, "refs/heads/work", headSHA); err != nil {
		t.Fatal(err)
	}
	pr, err := w.fg.AddPullRequest(ctx, w.repo, author, w.repo, "work", "main")
	if err != nil {
		t.Fatal(err)
	}
	if _, err = w.fg.Enqueue(ctx, w.repo, pr.Number, pr.HeadSHA); err != nil {
		t.Fatal(err)
	}
	if _, err = w.fg.FormGroup(ctx, w.repo, []int{pr.Number}, [][]gittree.Entry{entries(change)}); err != nil {
		t.Fatal(err)
	}
	groups, err := w.fg.MergeGroups(ctx, w.repo)
	if err != nil || len(groups) != 1 {
		t.Fatalf("merge groups: %+v, %v", groups, err)
	}
	w.head, w.candidate = pr.HeadSHA, groups[0].Members[0].CandidateSHA

	w.eff = w.resolve(mainSHA, workflowID)
	w.target = gate.Target{Forge: fake.ForgeName, Repo: w.repo, PR: pr.Number, HeadSHA: w.head, CandidateSHA: w.candidate}

	// Genuine merge-group successes for every mandatory obligation but the one under test.
	var checks []string
	for i := range w.eff.VerifyGates {
		if g := w.eff.VerifyGates[i].Gate; g.Mandatory {
			checks = append(checks, g.CheckID)
		}
	}
	slices.Sort(checks)
	if !slices.Contains(checks, gateCheck) || len(checks) != 3 {
		t.Fatalf("mandatory obligations = %v, want secret-scan, dep-scan and %s", checks, gateCheck)
	}
	for _, check := range checks {
		if check != gateCheck {
			w.add(w.genuine(check, w.candidate))
		}
	}
	return w
}

// resolve compiles the policy the way the factory does, from the contracts of the trusted base and the install
// baseline, and resolves it for the change. The baseline gates are written in the identity forms the evaluator
// documents.
func (w *gateWorld) resolve(mainSHA, workflowID string) *contract.Effective {
	w.t.Helper()
	ctx := w.t.Context()
	cfg := installConfig(w.t, installRev1, []string{"1"}, "ops", 1)
	baseline, err := cfg.Baseline()
	if err != nil {
		w.t.Fatal(err)
	}
	baseline.Verify = nil
	for _, name := range []string{"secret-scan", "dep-scan"} {
		baseline.Verify = append(baseline.Verify, contract.Gate{Name: name, Mandatory: true, GateRef: contract.GateRef{
			ProducerID: fake.ForgeName + "-app:" + gateApp, WorkflowID: contract.WorkflowID(workflowID), WorkflowRevision: gatePin, CheckID: name,
		}})
	}
	parser, err := contract.NewParser()
	if err != nil {
		w.t.Fatal(err)
	}
	fsys, err := w.fg.Tree(ctx, w.repo, mainSHA)
	if err != nil {
		w.t.Fatal(err)
	}
	set, err := contract.Load(ctx, fsys, parser, mainSHA)
	if err != nil {
		w.t.Fatal(err)
	}
	pol, err := contract.Compile(set, baseline, cfg.Defaults())
	if err != nil {
		w.t.Fatal(err)
	}
	eff, err := pol.Resolve([]string{"svc/a.go"})
	if err != nil {
		w.t.Fatal(err)
	}
	return eff
}

// genuine is the execution a successful run of the check's pinned workflow by the pinned producer leaves.
func (w *gateWorld) genuine(check, sha string) forge.JobExecution {
	now := w.clock.Now()
	return forge.JobExecution{
		Repo: w.repo, CandidateSHA: sha, Event: "merge_group", ProducerAppID: gateApp, WorkflowRepo: w.repo, WorkflowPath: gateWFPath,
		WorkflowCommit: gatePin, JobKey: check, RunID: "run-" + check, RunAttempt: "1", JobID: "job-" + check,
		Started: now, Completed: now.Add(time.Minute), Conclusion: forge.ConclusionSuccess, Provenance: forge.ProvenanceComplete,
	}
}

func (w *gateWorld) add(je forge.JobExecution) {
	w.t.Helper()
	if err := w.fg.AddJobExecution(w.t.Context(), je); err != nil {
		w.t.Fatal(err)
	}
}

// evaluate reads the evidence from the forge at sha, as the verifier does, and evaluates it for the candidate.
func (w *gateWorld) evaluate(shas ...string) gate.Decision {
	w.t.Helper()
	ev := gate.Evidence{Complete: true}
	for _, sha := range shas {
		execs, err := w.fg.ListJobExecutions(w.t.Context(), w.repo, sha)
		if err != nil {
			w.t.Fatal(err)
		}
		ev.Executions = append(ev.Executions, execs...)
	}
	return gate.Evaluate(w.eff, w.target, ev)
}

func (w *gateWorld) unitTests(d gate.Decision) gate.ObligationResult {
	w.t.Helper()
	for i := range d.Obligations {
		if d.Obligations[i].Name == gateCheck {
			return d.Obligations[i]
		}
	}
	w.t.Fatalf("no %s obligation in %+v", gateCheck, d.Obligations)
	return gate.ObligationResult{}
}

// A check that merely carries the gate's name never satisfies it: the evaluator takes the producer, the workflow, its
// pinned revision, the candidate and the merge-group event from the forge's record of the job, not from the name
// (SEC-11, PIP-2, CON-4).
func TestSEC11_SameNameForeignCheckBlocks(t *testing.T) { // SEC-11, PIP-2, CON-4
	t.Parallel()
	for _, tt := range []struct {
		name string
		// add records the evidence under test and returns the SHAs the evidence is read from.
		add    func(w *gateWorld) []string
		reason gate.Reason
		// evidence is the extra reason the obligation carries, if any.
		evidence []gate.Reason
	}{
		{
			name: "another producer app",
			add: func(w *gateWorld) []string {
				je := w.genuine(gateCheck, w.candidate)
				je.ProducerAppID = "99"
				w.add(je)
				return []string{w.candidate}
			},
			reason: gate.ReasonMissing, evidence: []gate.Reason{gate.ReasonForeign},
		},
		{
			name: "another workflow file in the same repository",
			add: func(w *gateWorld) []string {
				je := w.genuine(gateCheck, w.candidate)
				je.WorkflowPath = ".github/workflows/planted.yml"
				w.add(je)
				return []string{w.candidate}
			},
			reason: gate.ReasonMissing, evidence: []gate.Reason{gate.ReasonUnpinned},
		},
		{
			name: "the pinned workflow at another revision",
			add: func(w *gateWorld) []string {
				je := w.genuine(gateCheck, w.candidate)
				je.WorkflowCommit = strings.Repeat("c", 40)
				w.add(je)
				return []string{w.candidate}
			},
			reason: gate.ReasonMissing, evidence: []gate.Reason{gate.ReasonUnpinned},
		},
		{
			name: "the pinned workflow path in a fork",
			add: func(w *gateWorld) []string {
				je := w.genuine(gateCheck, w.candidate)
				je.WorkflowRepo = w.repo + "-fork"
				w.add(je)
				return []string{w.candidate}
			},
			reason: gate.ReasonMissing, evidence: []gate.Reason{gate.ReasonUnpinned},
		},
		{
			// If the head's records are mixed into the evidence, the evaluator still refuses them. (The verifier never lists
			// the head: see TestSEC11_SameNameForeignCheckBlocksTheVerifier.)
			name: "run at the head mixed into the evidence",
			add: func(w *gateWorld) []string {
				w.add(w.genuine(gateCheck, w.head))
				return []string{w.candidate, w.head}
			},
			reason: gate.ReasonMissing, evidence: []gate.Reason{gate.ReasonStaleCandidate},
		},
		{
			name: "workflow_dispatch on the candidate",
			add: func(w *gateWorld) []string {
				je := w.genuine(gateCheck, w.candidate)
				je.Event = "workflow_dispatch"
				w.add(je)
				return []string{w.candidate}
			},
			reason: gate.ReasonMissing, evidence: []gate.Reason{gate.ReasonStaleCandidate},
		},
		{
			name: "foreign success next to a genuine failure",
			add: func(w *gateWorld) []string {
				fail := w.genuine(gateCheck, w.candidate)
				fail.Conclusion = forge.ConclusionFailure
				w.add(fail)
				foreign := w.genuine(gateCheck, w.candidate)
				foreign.ProducerAppID, foreign.RunID, foreign.JobID, foreign.RunAttempt = "99", "run-foreign", "job-foreign", "2"
				w.add(foreign)
				return []string{w.candidate}
			},
			reason: gate.ReasonFailed,
		},
		{
			name:   "no evidence at all",
			add:    func(w *gateWorld) []string { return []string{w.candidate} },
			reason: gate.ReasonMissing,
		},
	} {
		t.Run(tt.name, func(t *testing.T) {
			t.Parallel()
			w := newGateWorld(t)
			d := w.evaluate(tt.add(w)...)
			if d.Disposition == gate.Pass {
				t.Fatalf("the change passes: %+v", d)
			}
			o := w.unitTests(d)
			if o.Disposition == gate.Pass || o.Disposition != gate.Blocked || o.Reason != tt.reason {
				t.Errorf("%s obligation = %s/%q, want blocked/%q", gateCheck, o.Disposition, o.Reason, tt.reason)
			}
			if !slices.Equal(o.Evidence, tt.evidence) {
				t.Errorf("evidence = %v, want %v", o.Evidence, tt.evidence)
			}
			for i := range d.Obligations {
				if other := &d.Obligations[i]; other.Name != gateCheck && other.Disposition != gate.Pass {
					t.Errorf("genuine obligation %s = %s/%q", other.Name, other.Disposition, other.Reason)
				}
			}
		})
	}

	t.Run("the genuine producer passes", func(t *testing.T) {
		t.Parallel()
		w := newGateWorld(t)
		w.add(w.genuine(gateCheck, w.candidate))
		d := w.evaluate(w.candidate)
		if d.Disposition != gate.Pass {
			t.Fatalf("disposition = %s, reasons %v, obligations %+v", d.Disposition, d.Reasons, d.Obligations)
		}
		if o := w.unitTests(d); o.Disposition != gate.Pass {
			t.Errorf("%s obligation = %s/%q", gateCheck, o.Disposition, o.Reason)
		}
	})
}

// The same attacks through the production verifier, which collects the evidence itself: a required check from another
// App and a gate execution from another producer never pass the change, and the pinned App's check with the genuine
// execution does (SEC-11, PIP-2, CON-4).
func TestSEC11_SameNameForeignCheckBlocksTheVerifier(t *testing.T) { // SEC-11, PIP-2, CON-4
	t.Parallel()
	forEachStore(t, func(t *testing.T, mk storeMaker) {
		t.Helper()
		// The rules are audited and show no bypass, so a pass needs no lights-on approval: only the evidence decides.
		for _, tt := range []struct {
			name string
			// evidence records the candidate's evidence, which is wrong in one way.
			evidence func(p *plane, pr pullRequest, cand string)
		}{
			{
				name: "required check posted by another App",
				evidence: func(p *plane, _ pullRequest, cand string) {
					p.passGate(cand)
					p.ciAs(cand, foreignApp)
				},
			},
			{
				name: "gate execution of another producer",
				evidence: func(p *plane, _ pullRequest, cand string) {
					p.addExecution(p.execution(cand, "secret-scan", foreignApp))
					p.passCI(cand)
				},
			},
			{
				// The verifier lists execution evidence at the candidate only, so a run at the head is never seen.
				name: "genuine gate execution at the pull request head only",
				evidence: func(p *plane, pr pullRequest, cand string) {
					p.addExecution(p.execution(p.head(pr), "secret-scan", gateApp))
					p.passCI(cand)
				},
			},
		} {
			t.Run(tt.name, func(t *testing.T) {
				t.Parallel()
				p := newPlane(t, mk, withAuditedRules)
				pr := p.addPR(p.carol, svcFiles)
				cand := p.group(pr)
				tt.evidence(p, pr, cand)
				p.looks(pr, 4)
				p.wantNoPass(cand)
				if got := p.runs(cand); len(got) > 0 && got[len(got)-1].Conclusion == forge.ConclusionSuccess {
					t.Errorf("the candidate's latest verify check = %+v", got[len(got)-1])
				}
				if h := p.runs(p.head(pr)); len(h) == 0 || h[len(h)-1].Conclusion != forge.ConclusionFailure {
					t.Errorf("the head's verify check = %+v, want the blocked verdict", h)
				}
			})
		}

		t.Run("the pinned App's check and the genuine execution pass", func(t *testing.T) {
			t.Parallel()
			p := newPlane(t, mk, withAuditedRules)
			pr := p.addPR(p.carol, svcFiles)
			cand := p.queue(pr)
			p.looks(pr, 4)
			if n := p.successes(cand); n != 1 {
				t.Fatalf("verify successes on the candidate = %d, want 1 (runs %+v)", n, p.runs(cand))
			}
		})
	})
}
