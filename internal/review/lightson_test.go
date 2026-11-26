// Copyright 2026 The Lightsout Authors
// SPDX-License-Identifier: Apache-2.0

package review_test

import (
	"context"
	"errors"
	"strings"
	"testing"
	"time"

	"github.com/google/go-cmp/cmp"

	"github.com/elliott-davis/lightsout/internal/audit"
	"github.com/elliott-davis/lightsout/internal/authz"
	"github.com/elliott-davis/lightsout/internal/forge"
	"github.com/elliott-davis/lightsout/internal/loop"
	"github.com/elliott-davis/lightsout/internal/review"
)

type allowRoles struct{}

func (allowRoles) HasRole(context.Context, authz.Principal, authz.Role, authz.Target) (bool, error) {
	return true, nil
}

type nopDenials struct{}

func (nopDenials) Append(context.Context, audit.Record) (audit.Entry, error) {
	return audit.Entry{}, nil
}

func TestLightsOnTargets_SubjectIsChangeNode(t *testing.T) { // SEC-10
	t.Parallel()
	now := time.Date(2026, 6, 1, 12, 0, 0, 0, time.UTC)
	head := strings.Repeat("a", 40)
	sha := "sha256:" + strings.Repeat("b", 64)
	tgt := review.Target{Forge: "github", Repo: "acme/app", PR: 7, Change: "PR_node7", HeadSHA: head}
	targets, err := review.LightsOnTargets("github", tgt, review.Approval{Generation: 1, ImpactRevision: sha, RecoveryRevision: sha}, [][]string{{"a/x.go"}, {"b/y.go"}})
	if err != nil || len(targets) != 2 {
		t.Fatalf("LightsOnTargets = %v, %v", targets, err)
	}
	// The location of the comment, built the way the router's routeChange builds it.
	c := forge.Comment{
		ID: "c1", Repo: "acme/app", Issue: 7, Author: forge.Actor{Forge: "github", ID: "9", Login: "owner", Kind: forge.ActorUser},
		Created: now, Edit: forge.EditOriginal,
	}
	pr := forge.Issue{Repo: "acme/app", Number: 7, NodeID: "PR_node7", IsPullRequest: true}
	loc := authz.Location{
		Scope:   authz.Scope{Kind: authz.ScopeRepo, ID: string(c.Repo)},
		Subject: audit.Subject{Kind: audit.SubjectChange, Repo: string(c.Repo), ID: pr.NodeID},
	}
	a, err := authz.New(authz.Config{Forge: "github", InstallID: "install"}, allowRoles{}, nopDenials{}, func() time.Time { return now })
	if err != nil {
		t.Fatal(err)
	}
	for _, tg := range targets {
		d := loop.CommentDecision("github", c, loc, authz.OpApproveLightsOn, loop.Command{Verb: "approve-lights-on", Revision: tg.Revision})
		if diff := cmp.Diff(d.Location, authz.Location{Scope: tg.Scope, Subject: tg.Subject}); diff != "" {
			t.Errorf("the target's place differs from the comment's (-comment +target):\n%s", diff)
		}
		if err := a.Check(t.Context(), d, tg); err != nil {
			t.Errorf("Check = %v, want no denial", err)
		}
		// The old subject, the PR number, is a different place.
		old := tg
		old.Subject.ID = "7"
		var de *authz.DeniedError
		if err := a.Check(t.Context(), d, old); !errors.As(err, &de) || de.Reason != authz.ReasonWrongPlace {
			t.Errorf("Check with the PR number as subject = %v, want wrong-place", err)
		}
	}
	// A target without a change node is refused.
	tgt.Change = ""
	if _, err := review.LightsOnTargets("github", tgt, review.Approval{}, [][]string{{"a"}}); !errors.Is(err, review.ErrNoChangeNode) {
		t.Errorf("empty change error = %v, want ErrNoChangeNode", err)
	}
}
