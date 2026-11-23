// Copyright 2026 The Lightsout Authors
// SPDX-License-Identifier: Apache-2.0

package github_test

import (
	"errors"
	"testing"

	"github.com/google/go-cmp/cmp"

	"github.com/elliott-davis/lightsout/internal/forge"
)

func prJSON(state string, merged bool, headRepo string) string {
	m := "false"
	if merged {
		m = "true"
	}
	return `{"number":4,"state":"` + state + `","merged":` + m + `,"draft":true,"user":` + userJSON + `,
	 "head":{"ref":"factory/x","sha":"` + sha1a + `","repo":` + headRepo + `},
	 "base":{"ref":"main","sha":"` + sha1b + `","repo":{"id":1000}}}`
}

func TestGetPullRequest(t *testing.T) { // SEC-3
	t.Parallel()
	tests := []struct {
		name, body string
		state      forge.PRState
		headRepo   forge.RepoID
	}{
		{"open, same repo", prJSON("open", false, `{"id":1000}`), forge.PROpen, "1000"},
		{"fork", prJSON("open", false, `{"id":2000}`), forge.PROpen, "2000"},
		{"deleted fork has no head repo", prJSON("closed", false, `null`), forge.PRClosed, ""},
		{"merged", prJSON("closed", true, `{"id":1000}`), forge.PRMerged, "1000"},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			t.Parallel()
			f := newFixtureServer(t)
			f.json(repoAPI+"/pulls/4", tt.body)
			got, err := f.client().GetPullRequest(t.Context(), repoID, 4)
			if err != nil {
				t.Fatal(err)
			}
			want := forge.PullRequest{
				Repo: repoID, Number: 4, Author: forge.Actor{Forge: "github", ID: "5", Login: "alice", Kind: forge.ActorUser},
				HeadRepo: tt.headRepo, HeadRef: "factory/x", HeadSHA: sha1a, BaseRef: "main", BaseSHA: sha1b, State: tt.state, Draft: true,
			}
			if diff := cmp.Diff(want, got); diff != "" {
				t.Fatalf("GetPullRequest (-want +got):\n%s", diff)
			}
		})
	}
	t.Run("an answer for another repository or a short SHA is refused", func(t *testing.T) {
		t.Parallel()
		f := newFixtureServer(t)
		f.json(repoAPI+"/pulls/4", `{"number":4,"state":"open","head":{"ref":"x","sha":"abc","repo":{"id":1000}},"base":{"ref":"main","sha":"`+sha1b+`","repo":{"id":1000}}}`)
		f.json(repoAPI+"/pulls/5", `{"number":5,"state":"open","head":{"ref":"x","sha":"`+sha1a+`"},"base":{"ref":"main","sha":"`+sha1b+`","repo":{"id":3}}}`)
		for _, n := range []int{4, 5} {
			if _, err := f.client().GetPullRequest(t.Context(), repoID, n); !errors.Is(err, forge.ErrIncomplete) {
				t.Errorf("GetPullRequest(%d) error = %v, want ErrIncomplete", n, err)
			}
		}
	})
}

func TestReviews(t *testing.T) { // SEC-10
	t.Parallel()
	review := func(id int, node, state string) string {
		return `{"id":` + itoa(id) + `,"node_id":"` + node + `","user":` + userJSON + `,"body":"lgtm","state":"` + state + `","commit_id":"` + sha1a + `","submitted_at":"2026-03-01T00:00:00Z"}`
	}
	f := newFixtureServer(t)
	f.json(repoAPI+"/pulls/4/reviews", "["+review(11, "R_11", "APPROVED")+","+review(12, "R_12", "DISMISSED")+","+review(13, "R_13", "PENDING")+"]")
	f.graphql(`[{"__typename":"PullRequestReview","id":"R_11","lastEditedAt":"2026-03-02T00:00:00Z"},{"__typename":"PullRequestReview","id":"R_12","lastEditedAt":null},null]`)
	got, err := f.client().ListReviews(t.Context(), repoID, 4)
	if err != nil || len(got) != 3 {
		t.Fatalf("ListReviews = %+v, %v", got, err)
	}
	wantStates := []forge.ReviewState{forge.ReviewApproved, forge.ReviewDismissed, forge.ReviewStateUnknown}
	wantEdits := []forge.EditState{forge.EditEdited, forge.EditOriginal, forge.EditUnknown}
	for i := range got {
		if got[i].State != wantStates[i] || got[i].Edit != wantEdits[i] || got[i].CommitSHA != sha1a || got[i].PR != 4 || got[i].Repo != repoID {
			t.Errorf("review %d = %+v, want state %v edit %v", i, got[i], wantStates[i], wantEdits[i])
		}
	}
	g := newFixtureServer(t)
	g.json(repoAPI+"/pulls/4/reviews/11", review(11, "R_11", "APPROVED"))
	g.json(repoAPI+"/pulls/4/reviews/12", review(11, "R_11", "APPROVED")) // answers 11 for 12
	g.graphql(`[{"__typename":"PullRequestReview","id":"R_11","lastEditedAt":"2026-03-02T00:00:00Z"}]`)
	if r, err := g.client().GetReview(t.Context(), repoID, 4, "11"); err != nil || r.Edit != forge.EditEdited || r.Body != "lgtm" {
		t.Fatalf("GetReview = %+v, %v", r, err)
	}
	if _, err := g.client().GetReview(t.Context(), repoID, 4, "12"); !errors.Is(err, forge.ErrIncomplete) {
		t.Fatalf("GetReview(mismatched ID) error = %v, want ErrIncomplete", err)
	}
	if _, err := g.client().GetReview(t.Context(), repoID, 4, "99"); !errors.Is(err, forge.ErrNotFound) {
		t.Fatalf("GetReview(unknown) error = %v, want ErrNotFound", err)
	}
	if _, err := g.client().GetReview(t.Context(), "2000", 4, "11"); !errors.Is(err, forge.ErrNotFound) {
		t.Fatalf("GetReview(other repo) error = %v, want ErrNotFound", err)
	}
}
