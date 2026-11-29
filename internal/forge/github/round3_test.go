// Copyright 2026 The Lightsout Authors
// SPDX-License-Identifier: Apache-2.0

package github_test

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"io/fs"
	"net/http"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/elliott-davis/lightsout/internal/forge"
	"github.com/elliott-davis/lightsout/internal/forge/github"
)

func clientFor(t *testing.T, ts *tokenServer, clock *fakeClock) *github.Client {
	t.Helper()
	src, err := ts.sources(t, clock).Source(readSpec())
	if err != nil {
		t.Fatal(err)
	}
	c, err := github.New(github.Config{BaseURL: ts.srv.URL + "/", Tokens: src, Clock: clock.now})
	if err != nil {
		t.Fatal(err)
	}
	return c
}

// ---- the REST object and its GraphQL node must be the same object ----

func TestGetIssueNeedsItsGraphQLNode(t *testing.T) { // SEC-10
	t.Parallel()
	notFound := `{"data":{"nodes":[null]},"errors":[{"type":"NOT_FOUND","message":"Could not resolve to a node","path":["nodes",0]}]}`
	tests := map[string]string{
		"node not found (reads as never transferred)": notFound,
		"node null without an error":                  `{"data":{"nodes":[null]}}`,
		"another repository":                          `{"data":{"nodes":[{"__typename":"Issue","id":"I_7","number":7,"repository":{"databaseId":2000},"lastEditedAt":null,"timelineItems":{"nodes":[]}}]}}`,
		"another number":                              `{"data":{"nodes":[{"__typename":"Issue","id":"I_7","number":9,"repository":{"databaseId":1000},"lastEditedAt":null,"timelineItems":{"nodes":[]}}]}}`,
		"another object type":                         `{"data":{"nodes":[{"__typename":"PullRequest","id":"I_7","number":7,"repository":{"databaseId":1000},"lastEditedAt":null}]}}`,
		"no repository":                               `{"data":{"nodes":[{"__typename":"Issue","id":"I_7","number":7,"lastEditedAt":null}]}}`,
	}
	for name, body := range tests {
		t.Run(name, func(t *testing.T) {
			t.Parallel()
			f := newFixtureServer(t)
			f.json(repoAPI+"/issues/7", issue7)
			f.json("/graphql", body)
			got, err := f.client().GetIssue(t.Context(), repoID, 7)
			if !errors.Is(err, forge.ErrIncomplete) || got.Number != 0 {
				t.Fatalf("GetIssue = %+v, %v, want ErrIncomplete and no issue", got, err)
			}
		})
	}
}

func TestGraphQLNotFoundIsToleratedOnlyForANullNodeAtItsIndex(t *testing.T) { // SEC-10
	t.Parallel()
	node := `{"__typename":"IssueComment","id":"IC_101","lastEditedAt":null}`
	tests := map[string]string{
		"a present node":            `{"data":{"nodes":[` + node + `]},"errors":[{"type":"NOT_FOUND","message":"x","path":["nodes",0]}]}`,
		"another path":              `{"data":{"nodes":[` + node + `]},"errors":[{"type":"NOT_FOUND","message":"x","path":["viewer","login"]}]}`,
		"an index out of range":     `{"data":{"nodes":[` + node + `]},"errors":[{"type":"NOT_FOUND","message":"x","path":["nodes",5]}]}`,
		"a node path outside nodes": `{"data":{"nodes":[null]},"errors":[{"type":"NOT_FOUND","message":"x","path":["viewer",0]}]}`,
		"a fractional index":        `{"data":{"nodes":[null]},"errors":[{"type":"NOT_FOUND","message":"x","path":["nodes",0.5]}]}`,
	}
	for name, body := range tests {
		t.Run(name, func(t *testing.T) {
			t.Parallel()
			f := newFixtureServer(t)
			f.json(repoAPI+"/issues/comments/101", commentA)
			f.json("/graphql", body)
			c, err := f.client().GetComment(t.Context(), repoID, "101")
			if !errors.Is(err, forge.ErrIncomplete) || c.ID != "" {
				t.Fatalf("GetComment = %+v, %v, want ErrIncomplete", c, err)
			}
		})
	}
}

// ---- pull requests ----

func TestIssueViewOfAPullRequestIsFlagged(t *testing.T) { // INTG-1
	t.Parallel()
	pr := strings.Replace(issue7, `"number":7,`, `"number":7,"pull_request":{"url":"https://api.github.com/repos/acme/app/pulls/7"},`, 1)
	f := newFixtureServer(t)
	f.json(repoAPI+"/issues/7", pr)
	f.graphql(`[{"__typename":"PullRequest","id":"I_7","number":7,"repository":{"databaseId":1000},"lastEditedAt":null}]`)
	got, err := f.client().GetIssue(t.Context(), repoID, 7)
	if err != nil || !got.IsPullRequest {
		t.Fatalf("GetIssue(pull request) = %+v, %v, want IsPullRequest", got, err)
	}
	g := newFixtureServer(t)
	g.json(repoAPI+"/issues/7", issue7)
	g.graphql(issueNode(`"lastEditedAt":null,"timelineItems":{"nodes":[]}`))
	if got, err := g.client().GetIssue(t.Context(), repoID, 7); err != nil || got.IsPullRequest {
		t.Fatalf("GetIssue(issue) = %+v, %v", got, err)
	}
	// The REST answer says pull request and the node says issue: not the same object.
	h := newFixtureServer(t)
	h.json(repoAPI+"/issues/7", pr)
	h.graphql(issueNode(`"lastEditedAt":null,"timelineItems":{"nodes":[]}`))
	if _, err := h.client().GetIssue(t.Context(), repoID, 7); !errors.Is(err, forge.ErrIncomplete) {
		t.Fatalf("error = %v, want ErrIncomplete", err)
	}
}

// ---- a refused fresh token ----

func TestPersistent401DoesNotMintPerCall(t *testing.T) { // SEC-10
	t.Parallel()
	clock := &fakeClock{t: testNow}
	ts := newTokenServer(t, clock)
	ts.status("/user/6", 401, `{"message":"Bad credentials"}`, nil)
	c := clientFor(t, ts, clock)
	for range 10 {
		if _, err := c.GetActor(t.Context(), "6"); !errors.Is(err, forge.ErrForbidden) {
			t.Fatalf("error = %v", err)
		}
	}
	if n := ts.requests.Load(); n != 2 {
		t.Fatalf("10 calls to a refusing route minted %d tokens, want 2 (the first, and one retry)", n)
	}
	clock.advance(time.Minute) // the backoff has passed: one more retry is allowed
	_, _ = c.GetActor(t.Context(), "6")
	if n := ts.requests.Load(); n != 3 {
		t.Fatalf("%d tokens minted after the backoff, want 3", n)
	}
}

func TestInvalidateDropsOnlyThatToken(t *testing.T) { // SEC-10
	t.Parallel()
	clock := &fakeClock{t: testNow}
	ts := newTokenServer(t, clock)
	src, _ := ts.sources(t, clock).Source(readSpec())
	first, err := src.Token(t.Context())
	if err != nil {
		t.Fatal(err)
	}
	src.Invalidate("some-other-token")
	if again, _ := src.Token(t.Context()); again != first || ts.requests.Load() != 1 {
		t.Fatalf("a refusal of another token dropped this one (%d requests)", ts.requests.Load())
	}
	src.Invalidate(first)
	if second, _ := src.Token(t.Context()); second == first || ts.requests.Load() != 2 {
		t.Fatalf("the refused token was kept (%d requests)", ts.requests.Load())
	}
}

// Many requests refused with the same token cause one refresh.
func TestConcurrent401SharesOneRefresh(t *testing.T) { // SEC-10
	t.Parallel()
	clock := &fakeClock{t: testNow}
	ts := newTokenServer(t, clock)
	ts.on("/user/5", func(w http.ResponseWriter, r *http.Request) {
		if r.Header.Get("Authorization") == "Bearer ghs_token1" {
			w.WriteHeader(http.StatusUnauthorized)
			_, _ = w.Write([]byte(`{"message":"Bad credentials"}`))
			return
		}
		_, _ = w.Write([]byte(userJSON))
	})
	c := clientFor(t, ts, clock)
	var wg sync.WaitGroup
	var fails atomic.Int32
	for range 32 {
		wg.Go(func() {
			if _, err := c.GetActor(t.Context(), "5"); err != nil {
				fails.Add(1)
			}
		})
	}
	wg.Wait()
	if fails.Load() != 0 || ts.requests.Load() != 2 {
		t.Fatalf("mints %d, failures %d; want 2 mints and no failure", ts.requests.Load(), fails.Load())
	}
}

// A 401 on the GraphQL POST is retried with the same body.
func TestGraphQL401ReplaysTheBody(t *testing.T) { // SEC-10
	t.Parallel()
	clock := &fakeClock{t: testNow}
	ts := newTokenServer(t, clock)
	ts.json(repoAPI+"/issues/comments/9", `{"id":9,"node_id":"IC_9","user":`+userJSON+`,"body":"b","created_at":"2026-01-01T00:00:00Z","issue_url":"https://api.github.com/repos/o/r/issues/4"}`)
	var bodies []string
	var mu sync.Mutex
	ts.on("/graphql", func(w http.ResponseWriter, r *http.Request) {
		b, _ := io.ReadAll(r.Body)
		mu.Lock()
		bodies = append(bodies, string(b))
		mu.Unlock()
		if r.Header.Get("Authorization") == "Bearer ghs_token1" {
			w.WriteHeader(http.StatusUnauthorized)
			_, _ = w.Write([]byte(`{"message":"Bad credentials"}`))
			return
		}
		var q struct {
			Variables struct {
				IDs []string `json:"ids"`
			} `json:"variables"`
		}
		if err := json.Unmarshal(b, &q); err != nil || len(q.Variables.IDs) != 1 {
			w.WriteHeader(http.StatusBadRequest)
			return
		}
		_, _ = w.Write([]byte(`{"data":{"nodes":[{"__typename":"IssueComment","id":"IC_9","lastEditedAt":null}]}}`))
	})
	got, err := clientFor(t, ts, clock).GetComment(t.Context(), repoID, "9")
	if err != nil || got.Edit != forge.EditOriginal || len(bodies) != 2 || bodies[0] != bodies[1] || bodies[1] == "" {
		t.Fatalf("GetComment = %+v, %v; bodies %q", got, err, bodies)
	}
}

// A refresh that fails inside the margin falls back to the cached token until it expires.
func TestFailedRefreshUsesTheCachedTokenUntilItExpires(t *testing.T) { // SEC-10
	t.Parallel()
	clock := &fakeClock{t: testNow}
	ts := newTokenServer(t, clock)
	src, _ := ts.sources(t, clock).Source(readSpec())
	first, err := src.Token(t.Context())
	if err != nil {
		t.Fatal(err)
	}
	ts.status("/app/installations/42/access_tokens", http.StatusBadGateway, `{}`, nil)
	clock.advance(56 * time.Minute) // 4 minutes left: inside the 5 minute margin, not expired
	if got, err := src.Token(t.Context()); err != nil || got != first {
		t.Fatalf("Token = %q, %v, want the cached token", got, err)
	}
	clock.advance(5 * time.Minute) // expired
	if got, err := src.Token(t.Context()); err == nil || got != "" {
		t.Fatalf("Token = %q, %v, want the refresh error once the token expired", got, err)
	}
}

// ---- links ----

func TestMoreLinkVariantsAreIncomplete(t *testing.T) { // INTG-1
	t.Parallel()
	for _, link := range []string{
		`<https://api.github.com/x?page=2>; rel=next`,
		`<https://api.github.com/x?page=2>; rel="prev next"`,
		`<https://api.github.com/x?page=3>; rel="next"`,
		`<https://api.github.com/x?page=2>; REL = "NEXT"`,
	} {
		t.Run(link, func(t *testing.T) {
			t.Parallel()
			f := newFixtureServer(t)
			f.on(repoAPI+"/issues/7/comments", func(w http.ResponseWriter, r *http.Request) {
				if r.URL.Query().Get("page") == "1" {
					w.Header().Set("Link", link)
				}
				_, _ = w.Write([]byte("[" + commentA + "]"))
			})
			f.graphql(`[{"__typename":"IssueComment","id":"IC_101","lastEditedAt":null}]`)
			if got, err := f.client().ListComments(t.Context(), repoID, 7); !errors.Is(err, forge.ErrIncomplete) || got != nil {
				t.Fatalf("ListComments = %d comments, %v, want ErrIncomplete", len(got), err)
			}
		})
	}
}

// Offset pages are not a snapshot: an item deleted between page reads shifts the later ones up, and one is skipped.
// twoPageList serves four comments on two pages. From the third request on (the re-reads) the first item of the page
// named by deleted is gone, so what follows it moves up.
func twoPageList(f *fixtureServer, deleted string) {
	item := func(id int) string {
		return fmt.Sprintf(`{"id":%d,"node_id":"IC_%d","user":%s,"body":"b","created_at":"2026-01-01T00:00:00Z","issue_url":"https://api.github.com/repos/o/r/issues/3"}`, id, id, userJSON)
	}
	var reads atomic.Int32
	f.on(repoAPI+"/issues/3/comments", func(w http.ResponseWriter, r *http.Request) {
		n := reads.Add(1)
		page := r.URL.Query().Get("page")
		items := []string{item(3), item(4)}
		switch {
		case page == "1" && n > 2 && deleted == "p1":
			items = []string{item(2), item(3)}
		case page == "1":
			items = []string{item(1), item(2)}
		case n > 2 && deleted == "p2":
			items = []string{item(4)}
		}
		if page == "1" {
			w.Header().Set("Link", `<http://x.invalid/?page=2>; rel="next"`)
		}
		_, _ = w.Write([]byte("[" + strings.Join(items, ",") + "]"))
	})
}

// Offset pages are not a snapshot: an item deleted between page reads shifts the later ones up, and one is skipped.
func TestListChangedWhileReadIsIncomplete(t *testing.T) { // INTG-1
	t.Parallel()
	for name, deleted := range map[string]string{"a deletion on the first page": "p1", "a deletion on the last page": "p2", "no change": "none"} {
		t.Run(name, func(t *testing.T) {
			t.Parallel()
			f := newFixtureServer(t)
			twoPageList(f, deleted)
			f.graphqlEcho()
			got, err := f.client().ListComments(t.Context(), repoID, 3)
			if deleted == "none" {
				if err != nil || len(got) != 4 {
					t.Fatalf("an unchanged two-page list: ListComments = %d, %v", len(got), err)
				}
				return
			}
			if !errors.Is(err, forge.ErrIncomplete) || got != nil {
				t.Fatalf("ListComments = %d, %v, want ErrIncomplete", len(got), err)
			}
		})
	}
}

// ---- rulesets ----

func TestRulesetAnswerMustBeTheOneAskedFor(t *testing.T) { // SEC-5
	t.Parallel()
	f := newFixtureServer(t)
	rulesFixture(f, `[{"type":"deletion","ruleset_id":77}]`, `{"id":12,"enforcement":"active","bypass_actors":[]}`, "")
	if got, err := f.client().BranchRules(t.Context(), repoID, "main"); !errors.Is(err, forge.ErrIncomplete) || got.Complete {
		t.Fatalf("BranchRules = %+v, %v, want ErrIncomplete", got, err)
	}
	g := newFixtureServer(t)
	rulesFixture(g, `[{"type":"deletion","ruleset_id":77}]`, `{"enforcement":"active","bypass_actors":[]}`, "") // no id at all
	if _, err := g.client().BranchRules(t.Context(), repoID, "main"); !errors.Is(err, forge.ErrIncomplete) {
		t.Fatalf("error = %v, want ErrIncomplete for an answer with no id", err)
	}
}

func TestBypassTypesThatClearEnforceAdmins(t *testing.T) { // SEC-5
	t.Parallel()
	for typ, clears := range map[string]bool{
		"OrganizationAdmin": true, "RepositoryRole": true, "EnterpriseOwner": true, "Team": true, "SomethingNew": true,
		"Integration": false, "DeployKey": false,
	} {
		t.Run(typ, func(t *testing.T) {
			t.Parallel()
			f := newFixtureServer(t)
			rulesFixture(f, `[{"type":"deletion","ruleset_id":77}]`, `{"id":77,"enforcement":"active","bypass_actors":[{"actor_type":"`+typ+`"}]}`, `{"enforce_admins":{"enabled":true}}`)
			got, err := f.client().BranchRules(t.Context(), repoID, "main")
			if err != nil || !got.BypassOther || got.EnforceAdmins == clears {
				t.Fatalf("BranchRules = %+v, %v: %s should clear EnforceAdmins = %v", got, err, typ, clears)
			}
		})
	}
}

// ---- more coverage from the review ----

func TestGraphQLNodesBatched(t *testing.T) { // INTG-1
	t.Parallel()
	f := newFixtureServer(t)
	var items []string
	for i := 1; i <= 101; i++ {
		items = append(items, fmt.Sprintf(`{"id":%d,"node_id":"IC_%d","user":%s,"body":"b","created_at":"2026-01-01T00:00:00Z","issue_url":"https://api.github.com/repos/o/r/issues/3"}`, i, i, userJSON))
	}
	f.json(repoAPI+"/issues/3/comments", "["+strings.Join(items, ",")+"]")
	var sizes []int
	var mu sync.Mutex
	f.on("/graphql", func(w http.ResponseWriter, r *http.Request) {
		var q struct {
			Variables struct {
				IDs []string `json:"ids"`
			} `json:"variables"`
		}
		if err := json.NewDecoder(r.Body).Decode(&q); err != nil {
			t.Error(err)
		}
		mu.Lock()
		sizes = append(sizes, len(q.Variables.IDs))
		mu.Unlock()
		nodes := make([]string, len(q.Variables.IDs))
		for i, id := range q.Variables.IDs {
			nodes[i] = `{"__typename":"IssueComment","id":"` + id + `","lastEditedAt":null}`
		}
		_, _ = w.Write([]byte(`{"data":{"nodes":[` + strings.Join(nodes, ",") + `]}}`))
	})
	got, err := f.client().ListComments(t.Context(), repoID, 3)
	if err != nil || len(got) != 101 || len(sizes) != 3 || sizes[0] != 40 || sizes[1] != 40 || sizes[2] != 21 {
		t.Fatalf("ListComments = %d, %v; batches %v", len(got), err, sizes)
	}
}

func TestGraphQLAnswerOverTheCapIsIncomplete(t *testing.T) { // INTG-1
	t.Parallel()
	const capBytes = 16 << 20 // graphqlMaxAnswer
	f := newFixtureServer(t)
	f.json(repoAPI+"/issues/3/comments", `[{"id":1,"node_id":"IC_1","user":`+userJSON+`,"body":"b","created_at":"2026-01-01T00:00:00Z","issue_url":"https://api.github.com/repos/o/r/issues/3"}]`)
	f.on("/graphql", func(w http.ResponseWriter, _ *http.Request) {
		// A valid-looking prefix, cut by the cap: it must never be parsed.
		answer := `{"data":{"nodes":[]},"pad":"` + strings.Repeat("x", capBytes) + `"}`
		_, _ = w.Write([]byte(answer[:capBytes+1]))
	})
	_, err := f.client().ListComments(t.Context(), repoID, 3)
	isErr(t, err, forge.ErrIncomplete)
	if !strings.Contains(err.Error(), "answer over") {
		t.Fatalf("error = %v, want it to say the answer is over the cap", err)
	}
}

func TestLazyReadAfterTheContextEnded(t *testing.T) { // INTG-1
	t.Parallel()
	content := "* @alice\n"
	f := newFixtureServer(t)
	f.commit(sha1a, sha1b)
	f.json(repoAPI+"/git/trees/"+sha1b, treeJSON(false, entry{"CODEOWNERS", "100644", "blob", gitBlobSHA(content), len(content)}))
	f.blob(content)
	ctx, cancel := context.WithCancel(t.Context())
	tr, err := f.client().Tree(ctx, repoID, sha1a)
	if err != nil {
		t.Fatal(err)
	}
	cancel()
	b, err := fs.ReadFile(tr, "CODEOWNERS")
	if err != nil || string(b) != content {
		t.Fatalf("ReadFile after cancel = %q, %v", b, err)
	}
}

func TestGraphQLOnAnotherOriginGetsNoToken(t *testing.T) { // SEC-9
	t.Parallel()
	f := newFixtureServer(t)
	g := newFixtureServer(t)
	f.json(repoAPI+"/issues/comments/101", commentA)
	g.graphql(`[{"__typename":"IssueComment","id":"IC_101","lastEditedAt":null}]`)
	c := f.client(func(cfg *github.Config) { cfg.GraphQLURL = g.srv.URL + "/graphql" })
	if _, err := c.GetComment(t.Context(), repoID, "101"); err != nil {
		t.Fatal(err)
	}
	g.mu.Lock()
	defer g.mu.Unlock()
	for _, a := range g.auth {
		if a != "" {
			t.Fatalf("Authorization %q sent to another origin", a)
		}
	}
}
