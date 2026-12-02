// Copyright 2026 The Lightsout Authors
// SPDX-License-Identifier: Apache-2.0

package acceptance

import (
	"context"
	"errors"
	"fmt"
	"slices"
	"strconv"
	"time"

	"github.com/elliott-davis/lightsout/internal/audit"
	"github.com/elliott-davis/lightsout/internal/authz"
	"github.com/elliott-davis/lightsout/internal/forge"
	"github.com/elliott-davis/lightsout/internal/holdout"
	"github.com/elliott-davis/lightsout/internal/install"
	"github.com/elliott-davis/lightsout/internal/intake"
	"github.com/elliott-davis/lightsout/internal/loop"
	"github.com/elliott-davis/lightsout/internal/store"
)

// VerbClearRunnerBlock is the command an installation admin posts on a feature issue to clear a runner-unavailable
// block: "/lightsout clear-runner-block <block revision>" (PIP-15, P6).
const VerbClearRunnerBlock = "clear-runner-block"

// InstallSource supplies the current install config. It is read at every execution and never cached, so an admin
// removed from the install config cannot clear a block after the next revision (SEC-10).
type InstallSource interface {
	Current(ctx context.Context) (*install.Config, error)
}

// ClearDeps are the collaborators of a [Clearer]. All are required.
type ClearDeps struct {
	Store   store.Store
	Plans   Plans
	Intents Intents
	Install InstallSource
	// Denials records authorization denials outside the loop's transaction.
	Denials authz.Auditor
	Repos   RepoSource
	Clock   func() time.Time
}

// ClearConfig configures a [Clearer]. Forge, InstallID and BuildVersion are required.
type ClearConfig struct {
	// Forge is the forge name, such as "github". The install config must carry the same one.
	Forge string
	// InstallID is this installation's ID. The install config must carry the same one.
	InstallID string
	// BuildVersion is the factory's build version, for the audit log.
	BuildVersion string
}

// Clearer is the operator's exit from a runner-unavailable block: an installation admin posts the clear command with
// the block revision from the blocked receipt (PIP-15, P6). It authorizes at execution against the current install
// config, the exact block, and the live intent (SEC-10, NFR-5, INT-9), and commits the lift in the same transaction as
// the grant. The woken pass settles the note, and the pass after posts the receipt and starts the run.
type Clearer struct {
	d   ClearDeps
	cfg ClearConfig
}

var _ loop.IssueHandler = (*Clearer)(nil)

// NewClearer returns a clearer.
func NewClearer(d ClearDeps, cfg ClearConfig) (*Clearer, error) {
	switch {
	case d.Store == nil:
		return nil, errors.New("acceptance: nil store")
	case d.Plans == nil:
		return nil, errors.New("acceptance: nil plans")
	case d.Intents == nil:
		return nil, errors.New("acceptance: nil intents")
	case d.Install == nil:
		return nil, errors.New("acceptance: nil install source")
	case d.Denials == nil:
		return nil, errors.New("acceptance: nil denial auditor")
	case d.Repos == nil:
		return nil, errors.New("acceptance: nil repo source")
	case d.Clock == nil:
		return nil, errors.New("acceptance: nil clock")
	case cfg.Forge == "" || cfg.InstallID == "" || cfg.BuildVersion == "":
		return nil, errors.New("acceptance: a forge, an install ID and a build version are required")
	}
	return &Clearer{d: d, cfg: cfg}, nil
}

// IssueVerbs returns the command for the router's IssueVerbs. It is not a control verb, so it is fenced while the
// installation is halted.
func (c *Clearer) IssueVerbs() []loop.IssueVerb {
	return []loop.IssueVerb{{Name: VerbClearRunnerBlock, Operation: authz.OpClearRunnerBlock, Handler: c}}
}

// currentConfig reads the install config and fails closed unless it is this installation's: not nil, with a revision,
// and with the same install ID and forge (the rules of the halt service).
func (c *Clearer) currentConfig(ctx context.Context) (*install.Config, error) {
	return currentInstallConfig(ctx, c.d.Install, c.cfg.InstallID, c.cfg.Forge)
}

// currentInstallConfig reads the install config from src and fails closed unless it is this installation's (the
// Clearer's and the Raiser's shared rule).
func currentInstallConfig(ctx context.Context, src InstallSource, installID, forgeName string) (*install.Config, error) {
	cfg, err := src.Current(ctx)
	if err != nil {
		return nil, fmt.Errorf("read install config: %w", err)
	}
	if cfg == nil || cfg.Revision() == "" || cfg.Installation().ID != installID || cfg.Installation().Forge != forgeName {
		return nil, errors.New("acceptance: install config is not this installation's")
	}
	return cfg, nil
}

// operatorAuthorizer builds the authorizer of an operator command from the install config just read, so the admin list
// is the current one (SEC-10).
func operatorAuthorizer(icfg *install.Config, repos RepoSource, forgeName string, denials authz.Auditor, clock func() time.Time) (*authz.Authorizer, error) {
	roles := operatorRoles{admins: icfg.Admins(), repos: slices.Clone(repos.Repositories()), forge: forgeName}
	az, err := authz.New(icfg.AuthzConfig(), roles, denials, clock)
	if err != nil {
		return nil, fmt.Errorf("build authorizer: %w", err)
	}
	return az, nil
}

// operatorRoles grants the admin role to the install config's admins, in the managed repositories only. It does no I/O
// and matches (forge, ID), never a login.
type operatorRoles struct {
	admins []install.Person
	repos  []string
	forge  string
}

// HasRole implements authz.RoleSource.
func (o operatorRoles) HasRole(_ context.Context, p authz.Principal, r authz.Role, t authz.Target) (bool, error) {
	if p.Kind != authz.PrincipalUser || r != authz.RoleAdmin || t.Scope.Kind != authz.ScopeRepo || !slices.Contains(o.repos, t.Scope.ID) {
		return false, nil
	}
	return p.Forge == o.forge && slices.Contains(o.admins, install.Person{Forge: p.Forge, ID: p.ID}), nil
}

// HandleIssueCommand implements [loop.IssueHandler].
//
// The install config is read now and the authorizer is built from it, so the admin list is the current one. The state
// the command is checked against (the issue, the plan and the live intent) is read now too, and the transaction reads
// the feature row again and aims the authorization at the current block's revision only if the clear stands. Otherwise it
// aims at a revision no block has, so the command is denied as stale and audited, for an admin and a non-admin alike. Only
// a grant writes, and the write is a compare-and-swap on the row's version: a pass that committed first makes the clear
// roll back with its grant, and it is denied on its retry.
func (c *Clearer) HandleIssueCommand(ctx context.Context, cmd loop.IssueCommand) (func(ctx context.Context, tx store.Txn) error, error) {
	d := cmd.Decision
	if d.Operation != authz.OpClearRunnerBlock {
		return nil, fmt.Errorf("acceptance: unexpected operation %q", d.Operation)
	}
	icfg, err := c.currentConfig(ctx)
	if err != nil {
		return nil, err
	}
	az, err := operatorAuthorizer(icfg, c.d.Repos, c.cfg.Forge, c.d.Denials, c.d.Clock)
	if err != nil {
		return nil, err
	}
	issue := cmd.Issue
	view, verr := c.d.Plans.Plan(ctx, issue.NodeID)
	planStands := verr == nil
	if verr != nil && !errors.Is(verr, intake.ErrStaleDraft) {
		return nil, fmt.Errorf("read plan: %w", verr)
	}
	live, err := c.d.Intents.Current(ctx, holdout.SuiteID{Repo: issue.Repo, Issue: issue.Number})
	if err != nil {
		return nil, fmt.Errorf("read live intent: %w", err)
	}
	return func(ctx context.Context, tx store.Txn) error {
		return c.clear(ctx, tx, az, d, issue, view, planStands, live)
	}, nil
}

func (c *Clearer) clear(ctx context.Context, tx store.Txn, az *authz.Authorizer, d authz.Decision, issue forge.Issue, view intake.PlanView, planStands bool, live holdout.IntentState) error {
	// The wake comes first, for lock order: the re-read subject before the acceptance rows.
	if err := loop.WantReread(ctx, tx, loop.AcceptanceSubject(c.cfg.Forge, issue.Repo, issue.Number)); err != nil {
		return err
	}
	node := issue.NodeID
	held, err := getRow(ctx, tx, featureRowID(node))
	if err != nil {
		return err
	}
	row, foreign, err := decodeFeature(held, issue.Repo, node, issue.Number)
	if err != nil {
		return err
	}
	lheld, err := getRow(ctx, tx, ledgerRowID(node, issue.Repo, issue.Number))
	if err != nil {
		return err
	}
	ledger, err := decodeLedger(lheld, issue.Repo, issue.Number)
	if err != nil {
		return err
	}
	// The clear stands only for a feature at this place that is blocked as runner-unavailable with a snapshot of the
	// block, that no stronger block holds, and whose live intent is the plan's. The row's own intent revision is not
	// compared: an older one is left for the next pass's reset (INT-9).
	stands := held.exists && foreign == nil && row.State == stateBlocked && row.WaitReason == waitRunnerGone && row.RunnerBlock != nil &&
		len(row.Offenders) == 0 && len(carriedIn(row.Carried, issue.Repo)) == 0 && !row.CarriedOverflow && !ledger.Overflow &&
		issue.State == forge.IssueOpen && !issue.IsPullRequest && node != "" &&
		planStands && view.Kind == intake.TypeFeature && view.Repo == issue.Repo && view.Number == issue.Number && liveConfirms(live, view)
	revision := differentBlockRevision(node, d.Revision)
	if stands {
		revision = blockRevision(node, issue.Repo, issue.Number, *row.RunnerBlock)
	}
	target := authz.Target{
		Operation: authz.OpClearRunnerBlock,
		Scope:     authz.Scope{Kind: authz.ScopeRepo, ID: string(issue.Repo)},
		Subject:   audit.Subject{Kind: audit.SubjectIssue, Repo: string(issue.Repo), ID: node},
		Revision:  revision,
	}
	grant, err := az.Authorize(ctx, tx, d, target)
	if err != nil {
		return err
	}
	if !stands {
		return errors.New("acceptance: authorization granted a clear that does not stand") // unreachable: the target revision matches no block
	}
	from := row.liftRunnerBlock(liftOperatorClear)
	if row.IntentRevision == "" {
		row.IntentRevision = live.Approved
	}
	note := *row.Lifted
	row.V = payloadVersion
	if perr := putRow(ctx, tx, featureRowID(node), issue.Repo, row, held); perr != nil {
		return perr
	}
	_, err = tx.Append(ctx, audit.Record{
		Actor:           audit.Actor{Kind: audit.ActorFactory, ID: auditActorID},
		TemplateVersion: c.cfg.BuildVersion,
		Subject:         audit.Subject{Kind: audit.SubjectIssue, Repo: string(issue.Repo), ID: node},
		Action:          audit.ActionStateTransition,
		Target:          row.State,
		Outcome:         "ok",
		Attrs: map[string]string{
			"from": from, attrBasis: basisRunnerLifted, "lift": liftOperatorClear, "blocked_run": note.BlockRun,
			"decision_id": grant.DecisionID, "grant_seq": strconv.FormatUint(grant.Seq, 10),
			"repairs": strconv.Itoa(row.Repairs), "repairs_attempted": strconv.Itoa(note.Attempted),
			"intent_revision": view.Intent.Revision, "runner_lifts": strconv.Itoa(row.RunnerLifts),
			attrPlanRevision: view.Revision,
		},
	})
	if err != nil {
		return fmt.Errorf("append acceptance record: %w", err)
	}
	return nil
}
