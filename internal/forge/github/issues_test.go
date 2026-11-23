// Copyright 2026 The Lightsout Authors
// SPDX-License-Identifier: Apache-2.0

package github_test

import (
	"errors"
	"net/http"
	"strconv"
	"testing"
	"time"

	"github.com/google/go-cmp/cmp"

	"github.com/elliott-davis/lightsout/internal/forge"
)

const issue7 = `{"number":7,"node_id":"I_7","user":` + userJSON + `,"title":"t","body":"b","state":"open",
 "labels":[{"name":"bug"},{"name":"type:feature"}],"type":{"name":"Feature"},
 "created_at":"2026-01-01T00:00:00Z","updated_at":"2026-01-02T00:00:00Z",
 "repository_url":"https://api.github.com/repos/acme/app",
 "parent_issue_url":"https://api.github.com/repos/acme/app/issues/3"}`

func issueNode(extra string) string {
	return `[{"__typename":"Issue","id":"I_7","number":7,"repository":{"databaseId":1000},` + extra + `}]`
}

func TestGetIssueEditState(t *testing.T) { // SEC-10
	t.Parallel()
	tests := []struct {
		name  string
		nodes string
		want  forge.EditState
		from  forge.RepoID
	}{
		{"never edited", issueNode(`"lastEditedAt":null,"timelineItems":{"nodes":[]}`), forge.EditOriginal, ""},
		{"edited", issueNode(`"lastEditedAt":"2026-01-03T00:00:00Z","timelineItems":{"nodes":[]}`), forge.EditEdited, ""},
		{"edit state not stated is unknown, never original", issueNode(`"timelineItems":{"nodes":[]}`), forge.EditUnknown, ""},
		{"transferred from a visible repo", issueNode(`"lastEditedAt":null,"timelineItems":{"nodes":[{"fromRepository":{"databaseId":55}}]}`), forge.EditOriginal, "55"},
		{"transferred from a repo the token cannot see", issueNode(`"lastEditedAt":null,"timelineItems":{"nodes":[{"fromRepository":null}]}`), forge.EditOriginal, "0"},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			t.Parallel()
			f := newFixtureServer(t)
			f.json(repoAPI+"/issues/7", issue7)
			f.graphql(tt.nodes)
			got, err := f.client().GetIssue(t.Context(), repoID, 7)
			if err != nil {
				t.Fatal(err)
			}
			if got.Edit != tt.want || got.TransferredFrom != tt.from {
				t.Fatalf("Edit = %v, TransferredFrom = %q, want %v, %q", got.Edit, got.TransferredFrom, tt.want, tt.from)
			}
			want := forge.Issue{
				Repo: repoID, Number: 7, NodeID: "I_7", Author: forge.Actor{Forge: "github", ID: "5", Login: "alice", Kind: forge.ActorUser},
				Title: "t", Body: "b", Type: "Feature", Labels: []string{"bug", "type:feature"}, State: forge.IssueOpen, Parent: 3,
				Edit: tt.want, TransferredFrom: tt.from,
				Created: time.Date(2026, 1, 1, 0, 0, 0, 0, time.UTC), Updated: time.Date(2026, 1, 2, 0, 0, 0, 0, time.UTC),
			}
			if diff := cmp.Diff(want, got); diff != "" {
				t.Fatalf("GetIssue (-want +got):\n%s", diff)
			}
		})
	}
}

func TestGetIssueRejectsWrongAnswers(t *testing.T) { // SEC-10
	t.Parallel()
	f := newFixtureServer(t)
	f.json(repoAPI+"/issues/8", issue7) // number 7 answered for 8
	f.status(repoAPI+"/issues/9", 301, ``, map[string]string{"Location": "/repositories/2000/issues/1"})
	c := f.client()
	if _, err := c.GetIssue(t.Context(), repoID, 8); !errors.Is(err, forge.ErrIncomplete) {
		t.Fatalf("GetIssue(mismatched number) error = %v, want ErrIncomplete", err)
	}
	// An issue transferred away is not at its old address, so it is not found there.
	if _, err := c.GetIssue(t.Context(), repoID, 9); !errors.Is(err, forge.ErrNotFound) {
		t.Fatalf("GetIssue(transferred) error = %v, want ErrNotFound", err)
	}
	for _, n := range []int{0, -3} {
		if _, err := c.GetIssue(t.Context(), repoID, n); !errors.Is(err, forge.ErrNotFound) {
			t.Fatalf("GetIssue(%d) error = %v, want ErrNotFound", n, err)
		}
	}
}

func TestGetIssueByNodeID(t *testing.T) { // INTG-1
	t.Parallel()
	f := newFixtureServer(t)
	f.json(repoAPI+"/issues/7", issue7)
	f.graphql(issueNode(`"lastEditedAt":null,"timelineItems":{"nodes":[]}`))
	got, err := f.client().GetIssueByNodeID(t.Context(), "I_7")
	if err != nil || got.Number != 7 || got.Repo != repoID {
		t.Fatalf("GetIssueByNodeID = %+v, %v", got, err)
	}
	// A node that is not an issue (a pull request, a comment) or that is gone is not found.
	g := newFixtureServer(t)
	g.graphql(`[{"__typename":"PullRequest","id":"I_7"}]`)
	if _, err := g.client().GetIssueByNodeID(t.Context(), "I_7"); !errors.Is(err, forge.ErrNotFound) {
		t.Fatalf("GetIssueByNodeID(PR) error = %v, want ErrNotFound", err)
	}
	h := newFixtureServer(t)
	h.graphql(`[null]`)
	if _, err := h.client().GetIssueByNodeID(t.Context(), "I_7"); !errors.Is(err, forge.ErrNotFound) {
		t.Fatalf("GetIssueByNodeID(gone) error = %v, want ErrNotFound", err)
	}
}

func subIssue(n int, node, parent string) string {
	return `{"number":` + itoa(n) + `,"node_id":"` + node + `","user":` + userJSON + `,"title":"c","state":"open","labels":[],` +
		`"created_at":"2026-01-01T00:00:00Z","updated_at":"2026-01-01T00:00:00Z","repository_url":"https://api.github.com/repos/acme/app",` +
		`"parent_issue_url":"` + parent + `"}`
}

func subNode(node string, repo int) string {
	return subNodeN(node, 0, repo)
}

// subNodeN is the node of a sub-issue; number 0 means the number of the fixture's child with that node ID.
func subNodeN(node string, number, repo int) string {
	if number == 0 {
		number = map[string]int{"I_11": 11, "I_12": 12}[node]
	}
	return `{"__typename":"Issue","id":"` + node + `","number":` + itoa(number) + `,"repository":{"databaseId":` + itoa(repo) + `},"lastEditedAt":null}`
}

func TestSubIssues(t *testing.T) { // INTG-1
	t.Parallel()
	f := newFixtureServer(t)
	f.linkPages(repoAPI+"/issues/3/sub_issues",
		"["+subIssue(11, "I_11", "https://api.github.com/repos/acme/app/issues/3")+"]",
		"["+subIssue(12, "I_12", "https://api.github.com/repos/other/app/issues/3")+"]")
	f.graphql(`[` + subNode("I_11", 1000) + `,` + subNode("I_12", 1000) + `]`)
	got, err := f.client().ListSubIssues(t.Context(), repoID, 3)
	if err != nil || len(got) != 2 {
		t.Fatalf("ListSubIssues = %+v, %v", got, err)
	}
	for _, i := range got {
		if i.Parent != 3 || i.Edit != forge.EditOriginal || i.Repo != repoID {
			t.Errorf("sub-issue %d: parent %d, edit %v, repo %s", i.Number, i.Parent, i.Edit, i.Repo)
		}
	}
}

// A child that lives in another repository must not come back as an issue of the parent's repository.
func TestSubIssueInAnotherRepoIsRefused(t *testing.T) { // INTG-1, SEC-10
	t.Parallel()
	f := newFixtureServer(t)
	f.json(repoAPI+"/issues/3/sub_issues", "["+subIssue(11, "I_11", "https://api.github.com/repos/acme/app/issues/3")+","+subIssue(12, "I_12", "x")+"]")
	f.graphql(`[` + subNode("I_11", 1000) + `,` + subNode("I_12", 2000) + `]`)
	got, err := f.client().ListSubIssues(t.Context(), repoID, 3)
	if !errors.Is(err, forge.ErrUnsupported) || got != nil {
		t.Fatalf("ListSubIssues = %+v, %v, want ErrUnsupported and no list", got, err)
	}
	// A child whose repository could not be read is not assumed to be local.
	g := newFixtureServer(t)
	g.json(repoAPI+"/issues/3/sub_issues", "["+subIssue(11, "I_11", "x")+"]")
	g.graphql(`[null]`)
	if got, err := g.client().ListSubIssues(t.Context(), repoID, 3); !errors.Is(err, forge.ErrIncomplete) || got != nil {
		t.Fatalf("ListSubIssues(unknown repo) = %+v, %v, want ErrIncomplete", got, err)
	}
}

func itoa(n int) string { return strconv.Itoa(n) }

const (
	commentA = `{"id":101,"node_id":"IC_101","user":` + userJSON + `,"body":"hello","created_at":"2026-01-01T00:00:00Z","issue_url":"https://api.github.com/repos/acme/app/issues/7"}`
	commentB = `{"id":102,"node_id":"IC_102","user":` + userJSON + `,"body":"edited","created_at":"2026-01-01T00:00:00Z","issue_url":"https://api.github.com/repos/acme/app/issues/7"}`
)

func TestCommentEditAndDeleteState(t *testing.T) { // SEC-10
	t.Parallel()
	f := newFixtureServer(t)
	f.json(repoAPI+"/issues/7/comments", "["+commentA+","+commentB+"]")
	// One batch for both comments, in request order: the second was edited.
	f.graphql(`[{"__typename":"IssueComment","id":"IC_101","lastEditedAt":null},{"__typename":"IssueComment","id":"IC_102","lastEditedAt":"2026-02-01T00:00:00Z"}]`)
	got, err := f.client().ListComments(t.Context(), repoID, 7)
	if err != nil || len(got) != 2 {
		t.Fatalf("ListComments = %+v, %v", got, err)
	}
	if got[0].Edit != forge.EditOriginal || got[1].Edit != forge.EditEdited || got[1].Issue != 7 || got[0].Author.ID != "5" {
		t.Fatalf("comments = %+v", got)
	}
	// A deleted comment is absent from the list and is not found when re-read.
	g := newFixtureServer(t)
	g.json(repoAPI+"/issues/7/comments", "["+commentA+"]")
	g.graphql(`[{"__typename":"IssueComment","id":"IC_101","lastEditedAt":null}]`)
	if got, err := g.client().ListComments(t.Context(), repoID, 7); err != nil || len(got) != 1 {
		t.Fatalf("ListComments after delete = %+v, %v", got, err)
	}
	if _, err := g.client().GetComment(t.Context(), repoID, "102"); !errors.Is(err, forge.ErrNotFound) {
		t.Fatalf("GetComment(deleted) error = %v, want ErrNotFound", err)
	}
	// A missing issue is not found.
	if _, err := g.client().ListComments(t.Context(), repoID, 99); !errors.Is(err, forge.ErrNotFound) {
		t.Fatalf("ListComments(no issue) error = %v, want ErrNotFound", err)
	}
	// A comment whose edit state the forge does not state is unknown, never original.
	h := newFixtureServer(t)
	h.json(repoAPI+"/issues/comments/101", commentA)
	h.graphql(`[{"__typename":"IssueComment","id":"IC_101"}]`)
	if c, err := h.client().GetComment(t.Context(), repoID, "101"); err != nil || c.Edit != forge.EditUnknown || c.Issue != 7 {
		t.Fatalf("GetComment(no edit state) = %+v, %v", c, err)
	}
	// A GraphQL answer for other nodes than the ones asked is not trusted for them.
	k := newFixtureServer(t)
	k.json(repoAPI+"/issues/comments/101", commentA)
	k.graphql(`[{"__typename":"IssueComment","id":"IC_999","lastEditedAt":null}]`)
	if c, err := k.client().GetComment(t.Context(), repoID, "101"); err != nil || c.Edit != forge.EditUnknown {
		t.Fatalf("GetComment(foreign node answered) = %+v, %v, want EditUnknown", c, err)
	}
}

func TestGraphQLFailuresAreNotPartialResults(t *testing.T) { // SEC-10, INTG-1
	t.Parallel()
	tests := []struct {
		name string
		h    http.HandlerFunc
		want error
	}{
		{"rate limited inside a 200", func(w http.ResponseWriter, _ *http.Request) {
			_, _ = w.Write([]byte(`{"errors":[{"type":"RATE_LIMITED","message":"API rate limit exceeded"}]}`))
		}, forge.ErrRateLimited},
		{"fewer nodes than asked", func(w http.ResponseWriter, _ *http.Request) {
			_, _ = w.Write([]byte(`{"data":{"nodes":[]}}`))
		}, forge.ErrIncomplete},
		{"malformed", func(w http.ResponseWriter, _ *http.Request) { _, _ = w.Write([]byte(`{`)) }, forge.ErrIncomplete},
		{"server error", func(w http.ResponseWriter, _ *http.Request) { w.WriteHeader(http.StatusBadGateway) }, errAny},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			t.Parallel()
			f := newFixtureServer(t)
			f.json(repoAPI+"/issues/comments/101", commentA)
			f.on("/graphql", tt.h)
			c, err := f.client().GetComment(t.Context(), repoID, "101")
			if err == nil || (!errors.Is(tt.want, errAny) && !errors.Is(err, tt.want)) || c.ID != "" {
				t.Fatalf("GetComment = %+v, %v, want an error matching %v and no comment", c, err, tt.want)
			}
		})
	}
}
