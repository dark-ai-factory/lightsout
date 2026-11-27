// Copyright 2026 The Lightsout Authors
// SPDX-License-Identifier: Apache-2.0

package secregress_test

import (
	"context"
	"crypto/ed25519"
	"crypto/sha256"
	"encoding/json"
	"errors"
	"fmt"
	"log/slog"
	"maps"
	"strconv"
	"time"

	"github.com/elliott-davis/lightsout/internal/activation"
	"github.com/elliott-davis/lightsout/internal/audit"
	"github.com/elliott-davis/lightsout/internal/authz"
	"github.com/elliott-davis/lightsout/internal/codeowners"
	"github.com/elliott-davis/lightsout/internal/contract"
	"github.com/elliott-davis/lightsout/internal/forge"
	"github.com/elliott-davis/lightsout/internal/forge/fake"
	"github.com/elliott-davis/lightsout/internal/forge/gittree"
	"github.com/elliott-davis/lightsout/internal/intake"
	"github.com/elliott-davis/lightsout/internal/loop"
	"github.com/elliott-davis/lightsout/internal/review"
	"github.com/elliott-davis/lightsout/internal/shape"
	"github.com/elliott-davis/lightsout/internal/store"
	"github.com/elliott-davis/lightsout/internal/verify"
)

const (
	// rootYAML is the repository's root contract: everything is writable.
	rootYAML = "apiVersion: factory/v1alpha1\nkind: Contract\npaths:\n  writable: ['**']\n"
	// declaration is the impact and recovery section the verdict needs of a pull request body.
	declaration = "intro\n\n## Impact\nwhat changes\n\n## Recovery\nrevert it\n"
	// pinnedCIApp is the App the branch rules pin the "ci" required check to.
	pinnedCIApp = "15368"
	// foreignApp is an App that is not pinned anywhere.
	foreignApp = "99"
	buildVer   = "sec11-build"
)

// planOptions and planOpt configure the plane's verifier.
type (
	planOptions struct{ auditedRules bool }
	planOpt     func(*planOptions)
)

// withAuditedRules makes the branch rules readable with their bypass lists, as with the ruleset auditor (#25), so a
// merge needs no lights-on approval. Without it every merge needs the owner's approval.
func withAuditedRules(o *planOptions) { o.auditedRules = true }

// treeWith is the app repository's main tree with the given CODEOWNERS.
func (p *plane) treeWith(owners string) map[string]string {
	return map[string]string{".factory.yaml": rootYAML, "CODEOWNERS": owners, "README.md": "hello\n", "svc/main.go": "package svc\n"}
}

// policySource is the verifier's PolicySource: the policy compiled from main's contracts and CODEOWNERS and the
// install baseline, read fresh on every call, as an activation at the trusted base would be.
type policySource struct{ p *plane }

func (s policySource) Active(ctx context.Context, repo forge.RepoID) (*activation.Active, error) {
	main, err := s.p.fg.ResolveRef(ctx, repo, "refs/heads/main")
	if err != nil {
		return nil, err
	}
	cfg, err := s.p.src.Current(ctx)
	if err != nil {
		return nil, err
	}
	baseline, err := cfg.Baseline()
	if err != nil {
		return nil, err
	}
	ref := func(check string) contract.GateRef {
		return contract.GateRef{
			ProducerID: fake.ForgeName + "-app:" + gateApp, WorkflowID: contract.WorkflowID(string(repo) + "/" + gateWFPath),
			WorkflowRevision: gatePin, CheckID: check,
		}
	}
	baseline.Verify = []contract.Gate{{Name: "secret-scan", GateRef: ref("secret-scan"), Mandatory: true}}
	baseline.Union = []contract.Gate{{Name: "smoke", GateRef: ref("smoke"), Mandatory: true}}
	parser, err := contract.NewParser()
	if err != nil {
		return nil, err
	}
	fsys, err := s.p.fg.Tree(ctx, repo, main)
	if err != nil {
		return nil, err
	}
	set, err := contract.Load(ctx, fsys, parser, main)
	if err != nil {
		return nil, err
	}
	pol, err := contract.Compile(set, baseline, cfg.Defaults())
	if err != nil {
		return nil, err
	}
	owners, err := codeowners.Load(ctx, s.p.fg, repo, main)
	if err != nil {
		return nil, err
	}
	return &activation.Active{Revision: main, Generation: 1, Policy: pol, Owners: owners}, nil
}

// installRevisions is the verifier's InstallSource: the revision of the install config the plane serves.
type installRevisions struct{ src *installSource }

func (s installRevisions) InstallRevision(ctx context.Context, _ forge.RepoID) (string, error) {
	cfg, err := s.src.Current(ctx)
	if err != nil {
		return "", err
	}
	return cfg.Revision(), nil
}

// noPlans is the verifier's PlanSource: no pull request here is a factory pull request.
type noPlans struct{}

func (noPlans) PullRequestPlan(context.Context, forge.RepoID, forge.PullRequest) (intake.PlanView, string, bool, error) {
	return intake.PlanView{}, "", false, nil
}

// noProposals is the verifier's ProposalSource: no change here is a protected contract proposal.
type noProposals struct{}

func (noProposals) IsProposal(context.Context, forge.RepoID, string) (bool, error) { return false, nil }

// approvingReviews is the verifier's ReviewSource: every reviewer role of the policy approved the change, signed with
// its own key, so reviews never decide a verdict in this suite.
type approvingReviews struct{ now func() time.Time }

func (f approvingReviews) ReviewInputs(_ context.Context, req verify.ReviewRequest) (verify.ReviewInputs, error) {
	snap := review.Snapshot{Manifests: map[string]review.Manifest{}, CoderSessions: []string{"coder-1"}, StateVersion: "sv-1", Complete: true}
	keys := review.Keys{}
	items := []review.Item{{Kind: review.KindSpec, Digest: "sha256:s"}}
	for _, c := range req.Changed {
		switch c.Status {
		case forge.FileRemoved:
			items = append(items, review.Item{Kind: review.KindDiff, Path: c.Path, Side: review.SideBase, Digest: "sha256:b"})
		case forge.FileRenamed, forge.FileCopied:
			items = append(items,
				review.Item{Kind: review.KindDiff, Path: c.Path, Side: review.SideHead, Digest: "sha256:h"},
				review.Item{Kind: review.KindDiff, Path: c.OldPath, Side: review.SideBase, Digest: "sha256:b"})
		case forge.FileStatusUnknown, forge.FileAdded, forge.FileModified, forge.FileModeChanged:
			items = append(items, review.Item{Kind: review.KindDiff, Path: c.Path, Digest: "sha256:d"})
		}
	}
	snap.Rounds = []review.Round{{ID: "r1", Seq: 1, HeadSHA: req.Target.HeadSHA, State: review.RoundDispatched}}
	for _, rq := range req.Policy.Reviewers {
		snap.Rounds[0].Roles = append(snap.Rounds[0].Roles, rq.Role)
	}
	for i, rq := range req.Policy.Reviewers {
		session := rq.Role + "-s"
		keyID := "k-" + session
		sum := sha256.Sum256([]byte(keyID))
		priv := ed25519.NewKeyFromSeed(sum[:])
		keys[keyID] = review.Key{Pub: ed25519.PublicKey(priv[32:]), Session: session, Kind: review.KeyReviewer}
		m := review.Manifest{HeadSHA: req.Target.HeadSHA, Items: items}
		id := fmt.Sprintf("a%d", i+1)
		snap.Manifests[id] = m
		as := review.Assignment{
			ID: id, Forge: req.Target.Forge, Repo: req.Target.Repo, PR: req.Target.PR, HeadSHA: req.Target.HeadSHA, RoundID: "r1",
			Role: rq.Role, Profile: "profile", ManifestDigest: m.Digest(), Purpose: review.PurposeReview, Session: session, RoundSeq: 1,
		}
		snap.Assignments = append(snap.Assignments, as)
		a := review.Attestation{
			AssignmentID: id, AssignmentDigest: as.Digest(), Verdict: review.VerdictApprove, At: f.now().Add(-10 * time.Minute), KeyID: keyID,
		}
		if req.Policy.SecuritySignoffRequired && rq.Role == req.Policy.SecurityReviewer {
			a.SensitiveSignoff = req.Policy.SensitivePaths
		}
		a.Signature = ed25519.Sign(priv, a.SigningPayload())
		snap.Attestations = append(snap.Attestations, a)
	}
	return verify.ReviewInputs{
		Snapshot: snap, Keys: keys,
		Config: review.Config{ReviewRounds: 3, VerifyAttempts: 3, VerifyTimeout: 24 * time.Hour, SizeGateID: shape.GateReviewBudget, PRReviewer: "pr-reviewer"},
	}, nil
}

// newVerifier builds the production verifier over the plane's fake forge, store, audit log and halt gate, sets the
// app repository's branch rules and writes the active-policy row.
func (p *plane) newVerifier(denials *audit.Log, scope *loop.StaticScope, log *slog.Logger, now func() time.Time, o planOptions) *verify.Verifier {
	p.t.Helper()
	rules := forge.BranchRules{
		RequiredChecks: []forge.RequiredCheck{
			{Context: verify.CheckName, AppID: p.fg.FactoryAppID()},
			{Context: "ci", AppID: pinnedCIApp},
		},
		MergeQueueRequired: true, MergeMethod: forge.MergeMethodMerge, MergeGrouping: forge.MergeGroupingAllGreen,
		EnforceAdmins: true, Enforcement: forge.EnforcementActive, Complete: true,
	}
	if !o.auditedRules {
		rules.BypassUnknown, rules.BypassOther, rules.EnforceAdmins = true, true, false
	}
	if err := p.fg.SetBranchRules(p.t.Context(), p.appRepo, "main", rules); err != nil {
		p.t.Fatal(err)
	}
	p.putPolicyRow()
	v, err := verify.New(verify.Deps{
		Store: p.st, Forge: p.fg, Rules: p.fg, Policy: policySource{p}, Install: installRevisions{p.src}, Plans: noPlans{},
		Proposals: noProposals{}, Reviews: approvingReviews{now}, Identities: p.fg, Denials: denials, Halt: p.gate, Repos: scope,
		Clock: now, Logger: log,
	}, verify.Config{
		Forge: fake.ForgeName, FactoryAppID: p.fg.FactoryAppID(), FactoryActorID: "wl-factory", TemplateVersion: buildVer,
		RulesAudited: o.auditedRules, Authz: p.src.cfg.AuthzConfig(),
	})
	if err != nil {
		p.t.Fatal(err)
	}
	return v
}

// putPolicyRow writes the activation's repository row: the active revision, which is main's commit.
func (p *plane) putPolicyRow() {
	p.t.Helper()
	rev, err := p.fg.ResolveRef(p.t.Context(), p.appRepo, "refs/heads/main")
	if err != nil {
		p.t.Fatal(err)
	}
	err = p.st.Tx(p.t.Context(), func(ctx context.Context, tx store.Txn) error {
		cur, gerr := tx.Get(ctx, store.KindRepo, string(p.appRepo))
		row := store.Row{Kind: store.KindRepo, ID: string(p.appRepo), Repo: string(p.appRepo), CurrentRevision: rev, SchemaVersion: 1, Payload: []byte(`{"v":1}`)}
		if errors.Is(gerr, store.ErrNotFound) {
			_, perr := tx.Put(ctx, row, 0, "")
			return perr
		}
		if gerr != nil {
			return gerr
		}
		_, perr := tx.Put(ctx, row, cur.Version, cur.CurrentRevision)
		return perr
	})
	if err != nil {
		p.t.Fatal(err)
	}
}

// queue puts the pull request in an active merge group with its declaration, the merge-group evidence of its mandatory
// gate and the pinned "ci" check: everything the verdict needs but the owner's approval. It returns the candidate.
func (p *plane) queue(pr pullRequest) string {
	cand := p.group(pr)
	p.passGate(cand)
	p.passCI(cand)
	return cand
}

// group puts the pull request in an active merge group, with its declaration, and returns the candidate.
func (p *plane) group(pr pullRequest) string {
	p.t.Helper()
	ctx := p.t.Context()
	if err := p.fg.EditIssue(ctx, p.appRepo, pr.Number, declaration); err != nil {
		p.t.Fatal(err)
	}
	if _, err := p.fg.Enqueue(ctx, p.appRepo, pr.Number, p.head(pr)); err != nil {
		p.t.Fatal(err)
	}
	g, err := p.fg.FormGroup(ctx, p.appRepo, []int{pr.Number}, [][]gittree.Entry{entries(p.trees[pr.Number])})
	if err != nil {
		p.t.Fatal(err)
	}
	return g.Members[0].CandidateSHA
}

// execution is a successful job execution of the gate's pinned workflow, produced by app, on the candidate.
func (p *plane) execution(candidate, check, app string) forge.JobExecution {
	now := p.clock.Now()
	return forge.JobExecution{
		Repo: p.appRepo, CandidateSHA: candidate, Event: "merge_group", ProducerAppID: app, WorkflowRepo: p.appRepo, WorkflowPath: gateWFPath,
		WorkflowCommit: gatePin, JobKey: check, RunID: "run-" + app + candidate[:6], RunAttempt: "1", JobID: "job-" + app + check + candidate[:6],
		Started: now, Completed: now.Add(time.Minute), Conclusion: forge.ConclusionSuccess, Provenance: forge.ProvenanceComplete,
	}
}

// addExecution records the job execution.
func (p *plane) addExecution(je forge.JobExecution) {
	p.t.Helper()
	if err := p.fg.AddJobExecution(p.t.Context(), je); err != nil {
		p.t.Fatal(err)
	}
}

// passGate records the genuine execution of the mandatory gate on the candidate.
func (p *plane) passGate(candidate string) {
	p.t.Helper()
	p.addExecution(p.execution(candidate, "secret-scan", gateApp))
}

// passCI makes the "ci" required check succeed on the candidate as the App the rules pin.
func (p *plane) passCI(candidate string) { p.t.Helper(); p.ciAs(candidate, pinnedCIApp) }

// ciAs posts a successful "ci" check run on the candidate as the App.
func (p *plane) ciAs(candidate, app string) {
	p.t.Helper()
	now := p.clock.Now()
	_, err := p.fg.AddCheckRun(p.t.Context(), forge.CheckRun{
		Repo: p.appRepo, HeadSHA: candidate, Name: "ci", ProducerAppID: app, Status: forge.CheckCompleted, Conclusion: forge.ConclusionSuccess,
		Started: now, Completed: now,
	})
	if err != nil {
		p.t.Fatal(err)
	}
}

// look is one round of the loop's verify work for the pull request: the repository pass, then the pull request's
// re-read, each run in a store transaction as the loop runs them. The first look consumes a pending approval at intent
// time, the second publishes.
func (p *plane) look(pr pullRequest) {
	p.t.Helper()
	ctx := p.t.Context()
	p.clock.Advance(time.Second)
	fn, err := p.v.RereadRepo(ctx, p.appRepo)
	if err != nil {
		p.t.Fatalf("repository pass: %v", err)
	}
	if fn != nil {
		if err = p.st.Tx(ctx, fn); err != nil {
			p.t.Fatalf("repository pass transaction: %v", err)
		}
	}
	fn, err = p.v.RereadPullRequest(ctx, p.appRepo, pr.Number)
	if err != nil {
		p.t.Fatalf("re-read of pull request %d: %v", pr.Number, err)
	}
	if fn != nil {
		if err = p.st.Tx(ctx, fn); err != nil {
			p.t.Fatalf("re-read transaction of pull request %d: %v", pr.Number, err)
		}
	}
}

// looks runs n looks.
func (p *plane) looks(pr pullRequest, n int) {
	p.t.Helper()
	for range n {
		p.look(pr)
	}
}

// lightsOnRevision is the revision the lights-on approval of the pull request names now, as the verdict requires it.
func (p *plane) lightsOnRevision(pr pullRequest) string {
	p.t.Helper()
	ts, err := p.v.RequiredApprovals(p.t.Context(), p.appRepo, pr.Number)
	if err != nil {
		p.t.Fatal(err)
	}
	var revs []string
	for i := range ts {
		if ts[i].Operation == authz.OpApproveLightsOn {
			revs = append(revs, ts[i].Revision)
		}
	}
	if len(revs) != 1 {
		p.t.Fatalf("required approvals = %+v, want exactly one lights-on", ts)
	}
	return revs[0]
}

// pending is the number of approvals the verify row of the pull request holds as pending evidence.
func (p *plane) pending(pr pullRequest) int {
	p.t.Helper()
	var row store.Row
	err := p.st.Tx(p.t.Context(), func(ctx context.Context, tx store.Txn) error {
		var gerr error
		row, gerr = tx.Get(ctx, store.KindVerify, string(p.appRepo)+"/n"+strconv.Itoa(pr.Number))
		return gerr
	})
	if errors.Is(err, store.ErrNotFound) {
		return 0
	}
	if err != nil {
		p.t.Fatal(err)
	}
	var st struct {
		Pending []json.RawMessage `json:"pending"`
	}
	if err = json.Unmarshal(row.Payload, &st); err != nil {
		p.t.Fatal(err)
	}
	return len(st.Pending)
}

// wantPending checks the number of pending approvals of the pull request.
func (p *plane) wantPending(pr pullRequest, n int) {
	p.t.Helper()
	if got := p.pending(pr); got != n {
		p.t.Fatalf("pending approvals = %d, want %d", got, n)
	}
}

// runs are the factory's verify check runs on the sha, oldest first.
func (p *plane) runs(sha string) []forge.CheckRun {
	p.t.Helper()
	all, err := p.fg.ListCheckRuns(p.t.Context(), p.appRepo, sha)
	if err != nil {
		p.t.Fatal(err)
	}
	var out []forge.CheckRun
	for i := range all {
		if all[i].Name == verify.CheckName && all[i].ProducerAppID == p.fg.FactoryAppID() {
			out = append(out, all[i])
		}
	}
	return out
}

// successes is the number of successful verify check runs on the sha.
func (p *plane) successes(sha string) int {
	n := 0
	runs := p.runs(sha)
	for i := range runs {
		if runs[i].Conclusion == forge.ConclusionSuccess {
			n++
		}
	}
	return n
}

// wantNoPass checks that no verify success exists on any of the candidates and nothing merged. A success on a pull
// request head is only the admission mark, so heads are not passed here.
func (p *plane) wantNoPass(shas ...string) {
	p.t.Helper()
	for _, sha := range shas {
		if n := p.successes(sha); n != 0 {
			p.t.Errorf("%d verify successes on %s: %+v", n, sha, p.runs(sha))
		}
	}
	merges, err := p.fg.ObservedMerges(p.t.Context(), p.appRepo)
	if err != nil {
		p.t.Fatal(err)
	}
	if len(merges) != 0 {
		p.t.Errorf("merges = %+v, want none", merges)
	}
}

// repush moves the pull request's head to another commit of the same tree, as a push that changes nothing would.
func (p *plane) repush(pr pullRequest) {
	p.t.Helper()
	sha := p.commit([]string{p.head(pr)}, maps.Clone(p.trees[pr.Number]), "push")
	if err := p.fg.SetPullRequestHead(p.t.Context(), p.appRepo, pr.Number, sha); err != nil {
		p.t.Fatal(err)
	}
}
