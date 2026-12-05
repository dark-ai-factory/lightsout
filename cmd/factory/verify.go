// Copyright 2026 The Lightsout Authors
// SPDX-License-Identifier: Apache-2.0

package main

import (
	"context"
	"crypto"
	"errors"
	"fmt"
	"strconv"

	"github.com/elliott-davis/lightsout/internal/activation"
	"github.com/elliott-davis/lightsout/internal/audit"
	"github.com/elliott-davis/lightsout/internal/contract"
	"github.com/elliott-davis/lightsout/internal/forge"
	"github.com/elliott-davis/lightsout/internal/forge/github"
	"github.com/elliott-davis/lightsout/internal/halt"
	"github.com/elliott-davis/lightsout/internal/intake"
	"github.com/elliott-davis/lightsout/internal/loop"
	"github.com/elliott-davis/lightsout/internal/verify"
	"github.com/elliott-davis/lightsout/internal/version"
)

// permRead is the read level of a GitHub permission.
const permRead = "read"

// errProposalGatesUnwired is what the proposal gate evidence answers until WI-11b.
var errProposalGatesUnwired = errors.New("the contract proposal gate evidence is not wired (WI-11b)")

// verifyForge is the forge verify sees: every read (QueueEntries included) goes to the read client, the check run
// writes (create, and the update that completes a stale run as cancelled) go to the write client, the label writes go
// to the label writer with its own token and route allowlist (pull_requests:write never reaches the write client), and
// Enqueue goes to the queue writer, with its own token. Dequeue is not exposed (decision #145). Verify reaches Enqueue
// only for a factory pull request of a plan, which needs WI-19a.
type verifyForge struct {
	*github.Client
	writer *github.Client
	labels *github.LabelWriter
	queue  *github.QueueWriter
}

func (f verifyForge) UpdateCheckRun(ctx context.Context, repo forge.RepoID, id string, status forge.CheckStatus, conclusion forge.CheckConclusion, out *forge.CheckOutput) (forge.CheckRun, error) {
	return f.writer.UpdateCheckRun(ctx, repo, id, status, conclusion, out)
}

func (f verifyForge) CreateCheckRun(ctx context.Context, repo forge.RepoID, in forge.CheckRunInput) (forge.CheckRun, error) {
	return f.writer.CreateCheckRun(ctx, repo, in)
}

func (f verifyForge) AddLabels(ctx context.Context, repo forge.RepoID, number int, labels ...string) error {
	return f.labels.AddLabels(ctx, repo, number, labels...)
}

func (f verifyForge) RemoveLabel(ctx context.Context, repo forge.RepoID, number int, label string) error {
	return f.labels.RemoveLabel(ctx, repo, number, label)
}

func (f verifyForge) Enqueue(ctx context.Context, repo forge.RepoID, pr int, expectedHeadSHA string) (forge.QueueEntry, error) {
	return f.queue.Enqueue(ctx, repo, pr, expectedHeadSHA)
}

// refusedProposalGates answers that no gate evidence exists, so no contract proposal activates. The production CON-6
// evidence is WI-11b (#30).
type refusedProposalGates struct{}

func (refusedProposalGates) ProposalGates(context.Context, *contract.Policy, forge.RepoID, int, string, []string) (bool, error) {
	return false, errProposalGatesUnwired
}

// noPlans says no pull request belongs to a plan. WI-19a swaps in *intake.Service. Until then a lightsout/... head with
// no binding blocks as agent-branch-unbound.
type noPlans struct{}

func (noPlans) PullRequestPlan(context.Context, forge.RepoID, forge.PullRequest) (intake.PlanView, string, bool, error) {
	return intake.PlanView{}, "", false, nil
}

// noReviews says reviewers were never dispatched. WI-18b replaces it.
type noReviews struct{}

func (noReviews) ReviewInputs(context.Context, verify.ReviewRequest) (verify.ReviewInputs, error) {
	return verify.ReviewInputs{}, verify.ErrNoReviews
}

// rulesByRepo reads the branch rules of each repository through that repository's ruleset auditor. A repository with
// none is an error, never a fallback to the read token (SEC-2, #25).
type rulesByRepo map[forge.RepoID]*github.RulesAuditor

func (m rulesByRepo) BranchRules(ctx context.Context, repo forge.RepoID, branch string) (forge.BranchRules, error) {
	a, ok := m[repo]
	if !ok {
		return forge.BranchRules{}, fmt.Errorf("no ruleset auditor for repository %s", repo)
	}
	return a.BranchRules(ctx, repo, branch)
}

var _ forge.RulesReader = rulesByRepo(nil)

// connectAuditor proves and builds the ruleset auditor (#25): a separate App with its own installation and key. The
// auditor's token has administration:write, which GitHub requires to show a ruleset's bypass list, so it is held only
// here, in the value this returns, and goes only to verify.Deps.Rules. These checks guard against code mistakes. They
// are not a compromise boundary: a compromise of this process yields the key (WI-18r).
func connectAuditor(ctx context.Context, o *serveOptions, env serveEnv, w *wiring, gc *githubClients) (rulesByRepo, error) {
	key, err := github.ParsePrivateKey(w.secrets.auditorPEM)
	if err != nil {
		return nil, fmt.Errorf("ruleset auditor key: %w", err)
	}
	if eq, ok := key.Public().(interface{ Equal(crypto.PublicKey) bool }); !ok || eq.Equal(w.key.Public()) {
		return nil, errors.New("the ruleset auditor's key is the factory's key (or cannot be compared): the auditor must be a separate App with its own key")
	}
	ts, err := github.NewTokenSources(github.TokenConfig{
		AppID: o.auditorAppID, Key: key, BaseURL: o.apiURL, HTTPClient: env.HTTPClient, Clock: env.Now, Logger: env.Logger,
	})
	if err != nil {
		return nil, fmt.Errorf("ruleset auditor: %w", err)
	}
	app, err := ts.App(ctx)
	if err != nil {
		return nil, fmt.Errorf("ruleset auditor: %w", err)
	}
	// The canonical App ID, not the key, tells two Apps apart: one App can have two keys.
	if strconv.FormatInt(app.ID, 10) == gc.appID {
		return nil, errors.New("the ruleset auditor App is the factory App: the auditor must be a separate App")
	}
	if strconv.FormatInt(app.ID, 10) != o.auditorAppID {
		return nil, fmt.Errorf("the auditor credentials belong to GitHub App %d, not %s", app.ID, o.auditorAppID)
	}
	auditorInstall, err := strconv.ParseInt(o.auditorInstallationID, 10, 64)
	if err != nil {
		return nil, errors.New("--github-auditor-installation-id must be a number")
	}
	inst, err := ts.Installation(ctx, auditorInstall)
	if err != nil {
		return nil, fmt.Errorf("ruleset auditor installation: %w", err)
	}
	if cerr := checkAuditorInstallation(inst); cerr != nil {
		return nil, cerr
	}
	env.Logger.InfoContext(ctx, "rules_auditor_installation", "repository_selection", inst.RepositorySelection)
	out := make(rulesByRepo, len(w.repos))
	for _, id := range w.repos {
		src, serr := ts.Source(github.TokenSpec{InstallationID: auditorInstall, RepoIDs: []int64{id}, Permissions: github.AuditorPermissions()})
		if serr != nil {
			return nil, fmt.Errorf("ruleset auditor token source: %w", serr)
		}
		if _, terr := src.Token(ctx); terr != nil {
			return nil, fmt.Errorf("mint the ruleset auditor token for repository %d: %w", id, terr)
		}
		a, aerr := github.NewRulesAuditor(github.AuditorConfig{
			BaseURL: o.apiURL, TokenProvider: src, HTTPClient: env.HTTPClient, Clock: env.Now, Logger: env.Logger, Reader: gc.reader,
		})
		if aerr != nil {
			return nil, aerr
		}
		out[forge.RepoID(strconv.FormatInt(id, 10))] = a
	}
	return out, nil
}

// checkAuditorInstallation refuses an installation that grants anything but metadata:read and administration. An App
// with more would hold more than the auditor needs.
func checkAuditorInstallation(inst github.Installation) error {
	admin := false
	for name, level := range inst.Permissions {
		switch {
		case name == "metadata" && level == permRead:
		case name == "administration" && (level == permRead || level == "write"):
			admin = true
		default:
			return fmt.Errorf("the ruleset auditor installation grants %s:%s: it may hold only metadata:read and administration", name, level)
		}
	}
	if !admin {
		return errors.New("the ruleset auditor installation has no administration permission")
	}
	return nil
}

// newVerifier builds the activator and the verify orchestrator. With the auditor flags the rules come from the
// auditor, else from the read client and every merge needs lights-on (#25).
func newVerifier(ctx context.Context, o *serveOptions, env serveEnv, w *wiring, gc *githubClients, parts verifyParts) (*verify.Verifier, error) {
	var rules forge.RulesReader = gc.reader
	audited := false
	if o.auditorConfigured() {
		byRepo, err := connectAuditor(ctx, o, env, w, gc)
		if err != nil {
			return nil, err
		}
		rules, audited = byRepo, true
	} else {
		env.Logger.WarnContext(ctx, "rules_auditor_not_configured: every merge needs lights-on, direct pushes are not ruled out, "+
			"and lights-on approvals are unavailable until WI-36c lands, so pull requests block (decision #25)")
	}
	baseline, err := w.cfg.Baseline()
	if err != nil {
		return nil, fmt.Errorf("install baseline: %w", err)
	}
	parser, err := contract.NewParser()
	if err != nil {
		return nil, fmt.Errorf("contract parser: %w", err)
	}
	act, err := activation.New(activation.Deps{
		Forge: gc.reader, Identities: gc.reader, State: w.st, Denials: parts.audit, Clock: env.Now, Parser: parser, Gates: refusedProposalGates{},
	}, activation.Config{
		Forge: githubForgeName, InstallID: w.cfg.Installation().ID, InstallRevision: w.cfg.Revision(), BuildVersion: version.String(),
		Baseline: baseline, Defaults: w.cfg.Defaults(), Registry: w.cfg.GateRegistry(), Authz: w.cfg.AuthzConfig(),
		DefaultBranch: func(ctx context.Context, repo forge.RepoID) (string, error) {
			r, gerr := gc.reader.GetRepo(ctx, repo)
			if gerr != nil {
				return "", fmt.Errorf("get repo: %w", gerr)
			}
			if r.DefaultBranch == "" {
				return "", errors.New("the repository has no default branch")
			}
			return "refs/heads/" + r.DefaultBranch, nil
		},
	})
	if err != nil {
		return nil, fmt.Errorf("activator: %w", err)
	}
	advisory := make([]forge.RepoID, 0, len(w.cfg.AdvisoryRepos()))
	for _, id := range w.cfg.AdvisoryRepos() {
		advisory = append(advisory, forge.RepoID(id))
	}
	v, err := verify.New(verify.Deps{
		Store: w.st, Forge: verifyForge{Client: gc.reader, writer: gc.writer, labels: gc.labels, queue: gc.queue}, Rules: rules, Policy: act, Proposals: act,
		Install: staticInstall{cfg: w.cfg}, Plans: noPlans{}, Reviews: noReviews{}, Identities: gc.reader, Denials: parts.audit,
		Halt: parts.gate, Repos: parts.scope, Clock: env.Now, Logger: env.Logger,
	}, verify.Config{
		Forge: githubForgeName, FactoryAppID: gc.appID, FactoryActorID: gc.botID, TemplateVersion: version.String(),
		RulesAudited: audited, AdvisoryRepos: advisory, WatchFrom: w.startedAt, Authz: w.cfg.AuthzConfig(),
	})
	if err != nil {
		return nil, fmt.Errorf("verify: %w", err)
	}
	return v, nil
}

// verifyParts are the pieces of wire() that verify shares.
type verifyParts struct {
	audit *audit.Log
	gate  *halt.Gate
	scope *loop.StaticScope
}

// serveTasks are the loop's periodic tasks: the event repair scan, the halt service's two, verify's halt
// revocation (SEC-6) and verify's departed-candidate drain (PIP-2).
func serveTasks(events *loop.Events, svc *halt.Service, v *verify.Verifier) []loop.Task {
	return []loop.Task{events.Task(), svc.Task(), svc.FenceTask(), v.Task(), v.DepartedTask()}
}
