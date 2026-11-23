// Copyright 2026 The Lightsout Authors
// SPDX-License-Identifier: Apache-2.0

package github_test

import (
	"errors"
	"fmt"
	"net/http"
	"slices"
	"strconv"
	"strings"
	"testing"
	"time"

	"github.com/elliott-davis/lightsout/internal/forge"
	"github.com/elliott-davis/lightsout/internal/forge/github"
)

const userJSON = `{"id":5,"login":"alice","type":"User","node_id":"U_5"}`

func TestErrorMapping(t *testing.T) { // INTG-1
	t.Parallel()
	reset := strconv.FormatInt(testNow.Add(90*time.Second).Unix(), 10)
	tests := []struct {
		name    string
		code    int
		body    string
		headers map[string]string
		check   func(t *testing.T, err error)
	}{
		{"404 is not found", 404, `{"message":"Not Found"}`, nil, wantIs(forge.ErrNotFound)},
		{
			"secondary limit with Retry-After", 403,
			`{"message":"You have exceeded a secondary rate limit.","documentation_url":"https://docs.github.com/rest/overview/rate-limits-for-the-rest-api#about-secondary-rate-limits"}`,
			map[string]string{"Retry-After": "17"},
			wantRetry(17 * time.Second),
		},
		{
			"secondary limit with only a reset time", 403,
			`{"message":"abuse","documentation_url":"https://docs.github.com/rest/overview/rate-limits-for-the-rest-api#abuse-rate-limits"}`,
			map[string]string{"X-RateLimit-Reset": reset},
			wantRetry(90 * time.Second),
		},
		{
			"primary limit uses the reset time", 403, `{"message":"API rate limit exceeded"}`,
			map[string]string{"X-RateLimit-Remaining": "0", "X-RateLimit-Reset": reset},
			wantRetry(90 * time.Second),
		},
		{"429 with Retry-After", 429, `{"message":"slow down"}`, map[string]string{"Retry-After": "5"}, wantRetry(5 * time.Second)},
		{"429 with no hint waits the default", 429, `{"message":"slow down"}`, nil, wantRetry(time.Minute)},
		{
			"a reset in the past is not a negative wait", 403, `{"message":"API rate limit exceeded"}`,
			map[string]string{"X-RateLimit-Remaining": "0", "X-RateLimit-Reset": "1"},
			wantRetry(0),
		},
		{"plain 403 is forbidden", 403, `{"message":"Resource not accessible by integration"}`, nil, wantIs(forge.ErrForbidden)},
		{"5xx is not a missing object", 502, `{"message":"bad gateway"}`, nil, func(t *testing.T, err error) {
			t.Helper()
			var api *github.APIError
			if !errors.As(err, &api) || api.Status != 502 || errors.Is(err, forge.ErrNotFound) {
				t.Fatalf("error = %v, want an APIError with status 502", err)
			}
		}},
		{
			"a redirect (a moved object) is not found", 301, `{"message":"Moved Permanently"}`,
			map[string]string{"Location": "/repositories/9/issues/1"},
			wantIs(forge.ErrNotFound),
		},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			t.Parallel()
			f := newFixtureServer(t)
			f.status("/user/5", tt.code, tt.body, tt.headers)
			a, err := f.client().GetActor(t.Context(), "5")
			if a != (forge.Actor{}) {
				t.Errorf("an error came with a result: %+v", a)
			}
			tt.check(t, err)
		})
	}
}

func wantIs(want error) func(*testing.T, error) {
	return func(t *testing.T, err error) {
		t.Helper()
		if !errors.Is(err, want) {
			t.Fatalf("error = %v, want %v", err, want)
		}
	}
}

func wantRetry(d time.Duration) func(*testing.T, error) {
	return func(t *testing.T, err error) {
		t.Helper()
		var rl *forge.RateLimitError
		if !errors.As(err, &rl) || !errors.Is(err, forge.ErrRateLimited) || rl.RetryAfter != d {
			t.Fatalf("error = %v, want a RateLimitError with RetryAfter %v", err, d)
		}
	}
}

// A rate limit answer must not leave the client refusing later calls by wall-clock state: the injected clock rules.
func TestRateLimitIsNotRemembered(t *testing.T) { // INTG-1
	t.Parallel()
	f := newFixtureServer(t)
	calls := 0
	f.on("/user/5", func(w http.ResponseWriter, _ *http.Request) {
		calls++
		if calls == 1 {
			w.Header().Set("Retry-After", "3")
			w.WriteHeader(http.StatusTooManyRequests)
			return
		}
		_, _ = w.Write([]byte(userJSON))
	})
	c := f.client()
	if _, err := c.GetActor(t.Context(), "5"); !errors.Is(err, forge.ErrRateLimited) {
		t.Fatalf("first call error = %v", err)
	}
	if a, err := c.GetActor(t.Context(), "5"); err != nil || a.ID != "5" {
		t.Fatalf("second call = %+v, %v: the client must ask again instead of refusing from remembered state", a, err)
	}
}

func TestPaginationNeverReturnsPartialLists(t *testing.T) { // INTG-1
	t.Parallel()
	comment := func(id int) string {
		return fmt.Sprintf(`{"id":%d,"node_id":"IC_%d","user":%s,"body":"b","created_at":"2026-01-01T00:00:00Z","issue_url":"https://api.github.com/repos/o/r/issues/3"}`, id, id, userJSON)
	}
	nodes := `[{"__typename":"IssueComment","id":"IC_1","lastEditedAt":null},{"__typename":"IssueComment","id":"IC_2","lastEditedAt":null}]`
	path := repoAPI + "/issues/3/comments"

	t.Run("two pages are joined", func(t *testing.T) {
		t.Parallel()
		f := newFixtureServer(t)
		f.linkPages(path, "["+comment(1)+"]", "["+comment(2)+"]")
		f.graphql(nodes)
		got, err := f.client().ListComments(t.Context(), repoID, 3)
		if err != nil || len(got) != 2 || got[0].ID != "1" || got[1].ID != "2" {
			t.Fatalf("ListComments = %+v, %v", got, err)
		}
	})
	t.Run("a page that fails is an error and no list", func(t *testing.T) {
		t.Parallel()
		f := newFixtureServer(t)
		f.on(path, func(w http.ResponseWriter, r *http.Request) {
			if r.URL.Query().Get("page") == "2" {
				w.WriteHeader(http.StatusInternalServerError)
				return
			}
			w.Header().Set("Link", `<http://x.invalid/?page=2>; rel="next"`)
			_, _ = w.Write([]byte("[" + comment(1) + "]"))
		})
		got, err := f.client().ListComments(t.Context(), repoID, 3)
		if err == nil || got != nil {
			t.Fatalf("ListComments = %+v, %v, want an error and no partial list", got, err)
		}
	})
	t.Run("a missing page in the links is incomplete", func(t *testing.T) {
		t.Parallel()
		f := newFixtureServer(t)
		f.on(path, func(w http.ResponseWriter, r *http.Request) {
			next := map[string]string{"": "2", "1": "2", "2": "4"}[r.URL.Query().Get("page")] // page 3 is skipped
			w.Header().Set("Link", `<http://x.invalid/?page=`+next+`>; rel="next"`)
			_, _ = w.Write([]byte("[" + comment(1) + "]"))
		})
		got, err := f.client().ListComments(t.Context(), repoID, 3)
		if !errors.Is(err, forge.ErrIncomplete) || got != nil {
			t.Fatalf("ListComments = %+v, %v, want ErrIncomplete", got, err)
		}
	})
	t.Run("more pages than the bound is incomplete", func(t *testing.T) {
		t.Parallel()
		f := newFixtureServer(t)
		f.on(path, func(w http.ResponseWriter, r *http.Request) {
			page, _ := strconv.Atoi(r.URL.Query().Get("page"))
			w.Header().Set("Link", fmt.Sprintf(`<http://x.invalid/?page=%d>; rel="next"`, page+1))
			_, _ = w.Write([]byte("[]"))
		})
		got, err := f.client(func(c *github.Config) { c.MaxPages = 3 }).ListComments(t.Context(), repoID, 3)
		if !errors.Is(err, forge.ErrIncomplete) || got != nil {
			t.Fatalf("ListComments = %+v, %v, want ErrIncomplete", got, err)
		}
	})
	t.Run("a total count the pages do not add up to is incomplete", func(t *testing.T) {
		t.Parallel()
		f := newFixtureServer(t)
		f.json(repoAPI+"/commits/"+sha1a+"/check-runs", `{"total_count":2,"check_runs":[{"id":1,"name":"x","head_sha":"`+sha1a+`","status":"completed","conclusion":"success","app":{"id":3}}]}`)
		got, err := f.client().ListCheckRuns(t.Context(), repoID, sha1a)
		if !errors.Is(err, forge.ErrIncomplete) || got != nil {
			t.Fatalf("ListCheckRuns = %+v, %v, want ErrIncomplete", got, err)
		}
	})
}

// Every identity value placed in a path is escaped, so none can add a segment, a query, a fragment or a traversal.
func TestHostileValuesAreEscaped(t *testing.T) { // INTG-1, SEC-10
	t.Parallel()
	hostile := []string{"a/b?x=1#frag", "x y", "a%2Fb", "q;r", "..%2f..", "ünï", "a\\b"}
	for _, v := range hostile {
		t.Run(v, func(t *testing.T) {
			t.Parallel()
			f := newFixtureServer(t)
			f.json("/user/5", `{"id":5,"login":`+mustJSON(t, v)+`,"type":"User"}`)
			f.json(repoAPI, `{"id":1000,"name":"app","owner":{"login":"acme"}}`)
			c := f.client()
			_, _ = c.IsTeamMember(t.Context(), v, v, "5")
			_, _ = c.RepoPermission(t.Context(), repoID, "5")
			_, _ = c.GetTeam(t.Context(), v, "owners")
			_, _ = c.GetTeam(t.Context(), "acme", v)
			_, _ = c.ResolveRef(t.Context(), repoID, "refs/heads/"+v)
			_, _ = c.BranchRules(t.Context(), repoID, v)
			for _, p := range f.requests() {
				if strings.Contains(p, "/../") || strings.HasSuffix(p, "/..") || strings.ContainsAny(p, "?# \\") {
					t.Errorf("unescaped hostile value in request path %q", p)
				}
			}
			if len(f.requests()) == 0 {
				t.Fatal("no request was made")
			}
		})
	}
	t.Run("a traversal segment is refused before any request", func(t *testing.T) {
		t.Parallel()
		f := newFixtureServer(t)
		c := f.client()
		for _, v := range []string{"..", "a/../b"} {
			if _, err := c.GetTeam(t.Context(), "acme", v); !errors.Is(err, forge.ErrInvalid) {
				t.Errorf("GetTeam(%q) error = %v, want ErrInvalid", v, err)
			}
		}
		if _, err := c.GetTeam(t.Context(), "acme", ""); !errors.Is(err, forge.ErrInvalid) {
			t.Errorf("GetTeam(empty) error = %v, want ErrInvalid", err)
		}
		if got := f.requests(); len(got) != 0 {
			t.Errorf("requests = %v, want none", got)
		}
	})
	t.Run("the exact escaped path is sent", func(t *testing.T) {
		t.Parallel()
		f := newFixtureServer(t)
		f.json("/user/5", `{"id":5,"login":"a/b?x=1#f","type":"User"}`)
		_, _ = f.client().IsTeamMember(t.Context(), "acme", "owners", "5")
		want := "/orgs/a%2Fb%3Fx=1%23f/teams/owners/members"
		_, _ = f.client().IsTeamMember(t.Context(), "a/b?x=1#f", "owners", "5")
		if got := f.requests(); !slices.Contains(got, want) {
			t.Fatalf("requests = %v, want one to be %s", got, want)
		}
	})
}

func TestTokenIsSentOnlyToTheAPIOrigin(t *testing.T) { // SEC-9
	t.Parallel()
	other := newFixtureServer(t)
	other.json("/stolen", `{}`)
	f := newFixtureServer(t)
	f.status("/user/5", http.StatusFound, ``, map[string]string{"Location": other.srv.URL + "/stolen"})
	_, err := f.client().GetActor(t.Context(), "5")
	if !errors.Is(err, forge.ErrNotFound) {
		t.Fatalf("error = %v, want ErrNotFound for a redirect", err)
	}
	if got := other.requests(); len(got) != 0 {
		t.Fatalf("a redirect was followed to another origin: %v", got)
	}
	if f.auth[0] != "Bearer tok" {
		t.Fatalf("Authorization = %q, want the installation token", f.auth[0])
	}
}

func TestGraphQLEndpointFollowsTheBaseURL(t *testing.T) { // INTG-1
	t.Parallel()
	f := newFixtureServer(t)
	// GitHub Enterprise Server: REST under /api/v3/, GraphQL at /api/graphql.
	f.json("/api/v3/repositories/"+repoID+"/issues/comments/9", `{"id":9,"node_id":"IC_9","user":`+userJSON+`,"body":"b","created_at":"2026-01-01T00:00:00Z","issue_url":"https://ghe/api/v3/repos/o/r/issues/4"}`)
	f.json("/api/graphql", `{"data":{"nodes":[{"__typename":"IssueComment","id":"IC_9","lastEditedAt":null}]}}`)
	c := f.client(func(c *github.Config) { c.BaseURL += "api/v3/" })
	got, err := c.GetComment(t.Context(), repoID, "9")
	if err != nil || got.Issue != 4 || got.Edit != forge.EditOriginal {
		t.Fatalf("GetComment = %+v, %v", got, err)
	}
	if m := f.unexpected(); len(m) != 0 {
		t.Fatalf("unexpected requests: %v", m)
	}
}

func TestNewRejectsBadConfig(t *testing.T) {
	t.Parallel()
	clock := func() time.Time { return testNow }
	for name, cfg := range map[string]github.Config{
		"no trailing slash": {BaseURL: "https://api.github.com", Tokens: staticToken("t"), Clock: clock},
		"relative":          {BaseURL: "/api/", Tokens: staticToken("t"), Clock: clock},
		"no tokens":         {BaseURL: "https://api.github.com/", Clock: clock},
		"no clock":          {BaseURL: "https://api.github.com/", Tokens: staticToken("t")},
	} {
		if _, err := github.New(cfg); err == nil {
			t.Errorf("%s: New succeeded", name)
		}
	}
}
