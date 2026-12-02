// Copyright 2026 The Lightsout Authors
// SPDX-License-Identifier: Apache-2.0

package acceptance

import (
	"context"
	"errors"
	"fmt"
	"strconv"
	"time"

	"github.com/elliott-davis/lightsout/internal/audit"
	"github.com/elliott-davis/lightsout/internal/authz"
	"github.com/elliott-davis/lightsout/internal/forge"
	"github.com/elliott-davis/lightsout/internal/holdout"
	"github.com/elliott-davis/lightsout/internal/intake"
	"github.com/elliott-davis/lightsout/internal/loop"
	"github.com/elliott-davis/lightsout/internal/store"
	"github.com/elliott-davis/lightsout/internal/suitecap"
)

// VerbRaiseSuiteCap is the command an installation admin posts on a feature issue to raise a stuck holdout suite's
// revision limit: "/lightsout raise-suite-cap <revision>" (PIP-15, INT-9, P6).
const VerbRaiseSuiteCap = "raise-suite-cap"

// SuiteStatuses is the part of the holdout store the Raiser reads. [Holdouts] and *holdout.Store implement it.
type SuiteStatuses interface {
	Status(ctx context.Context, cred holdout.Credential, suite holdout.SuiteID) (holdout.SuiteStatus, error)
}

// RaiseDeps are the collaborators of a [Raiser]. All are required.
type RaiseDeps struct {
	Store   store.Store
	Plans   Plans
	Install InstallSource
	// Denials records authorization denials outside the loop's transaction.
	Denials authz.Auditor
	Repos   RepoSource
	Clock   func() time.Time
	// Holdouts reads the suite's live status with the scheduler's credential.
	Holdouts    SuiteStatuses
	Credentials Credentials
}

// RaiseConfig configures a [Raiser]. Forge, InstallID and BuildVersion are required.
type RaiseConfig struct {
	// Forge is the forge name, such as "github". The install config must carry the same one.
	Forge string
	// InstallID is this installation's ID. The install config must carry the same one.
	InstallID string
	// BuildVersion is the factory's build version, for the audit log.
	BuildVersion string
}

// Raiser is the owner's way out of a suite that holds its revision limit: an installation admin posts the raise
// command with the revision from the capped receipt, and the suite's limit goes up by [holdout.RevisionRaiseStep], at
// most to [holdout.MaxRevisions] (PIP-15, INT-9, P6). It authorizes at execution against the current install config
// and the exact limit the suite holds now, and commits the raise in the same transaction as the grant (SEC-10, NFR-5).
// It never reads or writes the feature's acceptance row: the limit lives in its own row ([suitecap]).
//
// Lock order: the re-read subject, then the audit chain head (the authorization), then a compare-and-swap put of the
// cap row. A raise that lost a race to another raise fails the put and rolls back with its grant.
type Raiser struct {
	d   RaiseDeps
	cfg RaiseConfig
}

var _ loop.IssueHandler = (*Raiser)(nil)

// NewRaiser returns a raiser.
func NewRaiser(d RaiseDeps, cfg RaiseConfig) (*Raiser, error) {
	switch {
	case d.Store == nil:
		return nil, errors.New("acceptance: nil store")
	case d.Plans == nil:
		return nil, errors.New("acceptance: nil plans")
	case d.Install == nil:
		return nil, errors.New("acceptance: nil install source")
	case d.Denials == nil:
		return nil, errors.New("acceptance: nil denial auditor")
	case d.Repos == nil:
		return nil, errors.New("acceptance: nil repo source")
	case d.Clock == nil:
		return nil, errors.New("acceptance: nil clock")
	case d.Holdouts == nil:
		return nil, errors.New("acceptance: nil holdouts")
	case d.Credentials == nil:
		return nil, errors.New("acceptance: nil credentials")
	case cfg.Forge == "" || cfg.InstallID == "" || cfg.BuildVersion == "":
		return nil, errors.New("acceptance: a forge, an install ID and a build version are required")
	}
	return &Raiser{d: d, cfg: cfg}, nil
}

// IssueVerbs returns the command for the router's IssueVerbs. It is not a control verb, so it is fenced while the
// installation is halted.
func (r *Raiser) IssueVerbs() []loop.IssueVerb {
	return []loop.IssueVerb{{Name: VerbRaiseSuiteCap, Operation: authz.OpRaiseSuiteCap, Handler: r}}
}

// HandleIssueCommand implements [loop.IssueHandler].
//
// The install config, the plan view and the suite's live status are read now, outside the transaction. The transaction
// reads the cap row again, and aims the authorization at the revision of the limit the suite holds only if the raise
// stands: the issue is open, the plan is this feature's, the suite is at its limit, that limit is the cap row's, and it
// is below the ceiling. Otherwise it aims at a revision no limit has, so the command is denied as stale and audited,
// for an admin and a non-admin alike. A status that cannot be read makes the raise not stand; the denial is still
// audited.
func (r *Raiser) HandleIssueCommand(ctx context.Context, cmd loop.IssueCommand) (func(ctx context.Context, tx store.Txn) error, error) {
	d := cmd.Decision
	if d.Operation != authz.OpRaiseSuiteCap {
		return nil, fmt.Errorf("acceptance: unexpected operation %q", d.Operation)
	}
	icfg, err := currentInstallConfig(ctx, r.d.Install, r.cfg.InstallID, r.cfg.Forge)
	if err != nil {
		return nil, err
	}
	az, err := operatorAuthorizer(icfg, r.d.Repos, r.cfg.Forge, r.d.Denials, r.d.Clock)
	if err != nil {
		return nil, err
	}
	issue := cmd.Issue
	view, verr := r.d.Plans.Plan(ctx, issue.NodeID)
	planStands := verr == nil
	if verr != nil && !errors.Is(verr, intake.ErrStaleDraft) {
		return nil, fmt.Errorf("read plan: %w", verr)
	}
	st, statusOK := r.liveStatus(ctx, issue)
	return func(ctx context.Context, tx store.Txn) error {
		return r.raise(ctx, tx, az, d, issue, view, planStands, st, statusOK)
	}, nil
}

// liveStatus reads the suite's status with the scheduler credential. Any failure makes the raise not stand.
func (r *Raiser) liveStatus(ctx context.Context, issue forge.Issue) (holdout.SuiteStatus, bool) {
	cred, err := r.d.Credentials.SchedulerCredential(ctx, issue.Repo)
	if err != nil {
		return holdout.SuiteStatus{}, false
	}
	st, err := r.d.Holdouts.Status(ctx, cred, holdout.SuiteID{Repo: issue.Repo, Issue: issue.Number})
	if err != nil {
		return holdout.SuiteStatus{}, false
	}
	return st, true
}

func (r *Raiser) raise(ctx context.Context, tx store.Txn, az *authz.Authorizer, d authz.Decision, issue forge.Issue, view intake.PlanView, planStands bool, st holdout.SuiteStatus, statusOK bool) error {
	// The wake comes first, for lock order: the re-read subject before the acceptance rows.
	if err := loop.WantReread(ctx, tx, loop.AcceptanceSubject(r.cfg.Forge, issue.Repo, issue.Number)); err != nil {
		return err
	}
	node := issue.NodeID
	suite := holdout.SuiteID{Repo: issue.Repo, Issue: issue.Number}
	cur, held, err := suitecap.Get(ctx, tx, suite)
	if err != nil {
		return err
	}
	stands := issue.State == forge.IssueOpen && !issue.IsPullRequest && node != "" &&
		planStands && view.Kind == intake.TypeFeature && view.Repo == issue.Repo && view.Number == issue.Number &&
		statusOK && st.AtLimit && st.Limit == cur.Limit && cur.Limit < holdout.MaxRevisions
	revision := suitecap.DifferentRevision(node, d.Revision)
	if stands {
		revision = suitecap.Revision(node, suite, cur.Limit)
	}
	target := authz.Target{
		Operation: authz.OpRaiseSuiteCap,
		Scope:     authz.Scope{Kind: authz.ScopeRepo, ID: string(issue.Repo)},
		Subject:   audit.Subject{Kind: audit.SubjectIssue, Repo: string(issue.Repo), ID: node},
		Revision:  revision,
	}
	grant, err := az.Authorize(ctx, tx, d, target)
	if err != nil {
		return err
	}
	if !stands {
		return errors.New("acceptance: authorization granted a raise that does not stand") // unreachable: the target revision matches no limit
	}
	next, err := cur.Raised(grant.DecisionID, grant.Seq, r.d.Clock())
	if err != nil {
		return err
	}
	if perr := suitecap.Put(ctx, tx, suite, next, held); perr != nil {
		return perr
	}
	_, err = tx.Append(ctx, audit.Record{
		Actor:           audit.Actor{Kind: audit.ActorFactory, ID: auditActorID},
		TemplateVersion: r.cfg.BuildVersion,
		Subject:         audit.Subject{Kind: audit.SubjectIssue, Repo: string(issue.Repo), ID: node},
		Action:          audit.ActionStateTransition,
		Target:          "suite-cap",
		Outcome:         "ok",
		Attrs: map[string]string{
			attrBasis: basisSuiteCapRaised, "from_limit": strconv.Itoa(cur.Limit), "to_limit": strconv.Itoa(next.Limit),
			"decision_id": grant.DecisionID, "grant_seq": strconv.FormatUint(grant.Seq, 10), attrPlanRevision: view.Revision,
		},
	})
	if err != nil {
		return fmt.Errorf("append acceptance record: %w", err)
	}
	return nil
}
