// Copyright 2026 The Lightsout Authors
// SPDX-License-Identifier: Apache-2.0

package notify

import (
	"context"
	"time"

	"github.com/elliott-davis/lightsout/internal/activation"
	"github.com/elliott-davis/lightsout/internal/codeowners"
	"github.com/elliott-davis/lightsout/internal/forge"
	"github.com/elliott-davis/lightsout/internal/install"
	"github.com/elliott-davis/lightsout/internal/intake"
	"github.com/elliott-davis/lightsout/internal/runrecord"
)

// Totals answers what a feature or a team has cost, as [cost.Meter] does.
type Totals interface {
	Feature(ctx context.Context, node string) (runrecord.Totals, error)
	Team(ctx context.Context, team string, from, to time.Time) (runrecord.Totals, error)
	Sum(ctx context.Context, f runrecord.Filter) (runrecord.Totals, error)
}

// PlanSource reads a feature's plan, as [intake.Service.Plan] does.
type PlanSource interface {
	Plan(ctx context.Context, node string) (intake.PlanView, error)
}

// SubjectSource reads who a notice is about, as [intake.Service.NoticeSubject] does.
type SubjectSource interface {
	NoticeSubject(ctx context.Context, issue forge.Issue) (intake.NoticeSubject, error)
}

// PolicySource reads a repository's active policy, as [activation.Activator.Active] does.
type PolicySource interface {
	Active(ctx context.Context, repo forge.RepoID) (*activation.Active, error)
}

// MentionVetter answers which owners of the paths may be mentioned, as [codeowners.RoleSource.MentionableOwners] does.
type MentionVetter interface {
	MentionableOwners(ctx context.Context, paths []string) ([]codeowners.Owner, error)
}

// Forge is the part of the forge the notifier uses.
type Forge interface {
	GetIssueByNodeID(ctx context.Context, nodeID string) (forge.Issue, error)
	ListComments(ctx context.Context, repo forge.RepoID, issue int) ([]forge.Comment, error)
	CreateComment(ctx context.Context, repo forge.RepoID, issue int, body string) (forge.Comment, error)
	GetActor(ctx context.Context, id string) (forge.Actor, error)
}

// InstallSource supplies the current install config.
type InstallSource interface {
	Current(ctx context.Context) (*install.Config, error)
}

// OwnersFrom returns an Owners function that reads CODEOWNERS from the active policy and vets the owners through ids.
// The RoleSource it builds lives for one call, as a CODEOWNERS snapshot must (CON-2).
func OwnersFrom(ids codeowners.IdentityReader) func(ctx context.Context, a *activation.Active) MentionVetter {
	return func(_ context.Context, a *activation.Active) MentionVetter {
		return codeowners.NewRoleSource(a.Owners, ids)
	}
}
