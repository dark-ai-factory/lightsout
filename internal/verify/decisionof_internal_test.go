// Copyright 2026 The Lightsout Authors
// SPDX-License-Identifier: Apache-2.0

package verify

import (
	"context"
	"strings"
	"testing"

	"github.com/elliott-davis/lightsout/internal/forge"
	"github.com/elliott-davis/lightsout/internal/loop"
)

// commentForge answers GetComment and GetIssue from a fixed set; any other method panics on the nil embedded interface.
type commentForge struct {
	Forge
	comments map[string]forge.Comment
}

func (f commentForge) GetComment(_ context.Context, _ forge.RepoID, id string) (forge.Comment, error) {
	c, ok := f.comments[id]
	if !ok {
		return forge.Comment{}, forge.ErrNotFound
	}
	return c, nil
}

func (commentForge) GetIssue(_ context.Context, repo forge.RepoID, number int) (forge.Issue, error) {
	return forge.Issue{Repo: repo, Number: number, NodeID: "PR_node"}, nil
}

func TestDecisionOf_PendingEntryIsOnlyAPointer(t *testing.T) { // SEC-10
	t.Parallel()
	rev := strings.Repeat("a", 64)
	other := strings.Repeat("b", 64)
	const repo, pr = forge.RepoID("r1"), 7
	good := forge.Comment{ID: "c1", Repo: repo, Issue: pr, Body: "/lightsout approve-lights-on " + rev, Author: forge.Actor{ID: "9", Kind: forge.ActorUser}}
	with := func(mod func(*forge.Comment)) forge.Comment { c := good; mod(&c); return c }
	entry := pendingApproval{Comment: "c1", Op: VerbApproveLightsOn, Revision: rev}
	tests := []struct {
		name    string
		comment forge.Comment
		entry   pendingApproval
		present bool
	}{
		{"the comment as recorded", good, entry, true},
		{"a body that names another revision", with(func(c *forge.Comment) { c.Body = "/lightsout approve-lights-on " + other }), entry, false},
		{"a body that names another verb", with(func(c *forge.Comment) { c.Body = "/lightsout approve-path-exception " + rev }), entry, false},
		{"a body that is no command", with(func(c *forge.Comment) { c.Body = "looks good to me" }), entry, false},
		{"a body with text around the command", with(func(c *forge.Comment) { c.Body = "LGTM\n/lightsout approve-lights-on " + rev }), entry, false},
		{"a comment of another pull request", with(func(c *forge.Comment) { c.Issue = pr + 1 }), entry, false},
		{"a comment of another repository", with(func(c *forge.Comment) { c.Repo = "r2" }), entry, false},
		{"a comment with another ID", with(func(c *forge.Comment) { c.ID = "c2" }), entry, false},
		{"an entry for another revision", good, pendingApproval{Comment: "c1", Op: VerbApproveLightsOn, Revision: other}, false},
		{"an entry for another operation", good, pendingApproval{Comment: "c1", Op: VerbApprovePathException, Revision: rev}, false},
		{"a comment that is gone", good, pendingApproval{Comment: "c404", Op: VerbApproveLightsOn, Revision: rev}, false},
	}
	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			g, err := loop.NewGrammar(map[string]bool{VerbApproveLightsOn: false, VerbApprovePathException: false})
			if err != nil {
				t.Fatal(err)
			}
			v := &Verifier{cfg: Config{Forge: "fake"}, d: Deps{Forge: commentForge{comments: map[string]forge.Comment{tc.comment.ID: tc.comment, "c1": tc.comment}}}, grammar: g}
			d, present, err := v.decisionOf(t.Context(), repo, pr, tc.entry)
			if err != nil {
				t.Fatal(err)
			}
			if present != tc.present {
				t.Fatalf("present = %t, want %t", present, tc.present)
			}
			if present && (d.Location.Subject.ID != "PR_node" || d.Location.Scope.ID != string(repo)) {
				t.Errorf("decision location = %+v, want the pull request's own place", d.Location)
			}
		})
	}
}
