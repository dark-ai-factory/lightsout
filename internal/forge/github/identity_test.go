// Copyright 2026 The Lightsout Authors
// SPDX-License-Identifier: Apache-2.0

package github_test

import (
	"errors"
	"fmt"
	"net/http"
	"strconv"
	"strings"
	"testing"

	"github.com/elliott-davis/lightsout/internal/forge"
	"github.com/elliott-davis/lightsout/internal/forge/github"
)

func TestGetActorIsByStableID(t *testing.T) { // SEC-10
	t.Parallel()
	f := newFixtureServer(t)
	f.json("/user/5", `{"id":5,"login":"alice-renamed","type":"User","node_id":"U_5"}`)
	f.json("/user/6", `{"id":6,"login":"ci[bot]","type":"Bot"}`)
	f.json("/user/7", `{"id":8,"login":"someone-else","type":"User"}`)
	c := f.client()
	a, err := c.GetActor(t.Context(), "5")
	if want := (forge.Actor{Forge: "github", ID: "5", Login: "alice-renamed", Kind: forge.ActorUser}); err != nil || a != want {
		t.Fatalf("GetActor(5) = %+v, %v, want %+v", a, err, want)
	}
	if b, err := c.GetActor(t.Context(), "6"); err != nil || b.Kind != forge.ActorBot {
		t.Fatalf("GetActor(6) = %+v, %v, want a bot", b, err)
	}
	// An answer for another account than the one asked is never returned as the asked one.
	if _, err := c.GetActor(t.Context(), "7"); !errors.Is(err, forge.ErrIncomplete) {
		t.Fatalf("GetActor(7) error = %v, want ErrIncomplete", err)
	}
	// A deleted account is not found, and a login is never an ID: no request is made for it.
	if _, err := c.GetActor(t.Context(), "9"); !errors.Is(err, forge.ErrNotFound) {
		t.Fatalf("GetActor(9) error = %v, want ErrNotFound", err)
	}
	before := len(f.requests())
	for _, bad := range []string{"alice", "", "../5", "5/x", "0", "-1"} {
		if _, err := c.GetActor(t.Context(), bad); !errors.Is(err, forge.ErrNotFound) {
			t.Errorf("GetActor(%q) error = %v, want ErrNotFound", bad, err)
		}
	}
	if len(f.requests()) != before {
		t.Fatal("a non-numeric actor ID reached the forge")
	}
}

func TestIsTeamMember(t *testing.T) { // SEC-10, WI-09 note: pending is not a member
	t.Parallel()
	const members = "/orgs/acme/teams/owners/members"
	tests := []struct {
		name    string
		setup   func(f *fixtureServer)
		want    bool
		wantErr error
	}{
		{"active member", func(f *fixtureServer) {
			f.json(members, `[{"id":1,"login":"x"},{"id":5,"login":"alice","type":"User"}]`)
		}, true, nil},
		{"on the second page", func(f *fixtureServer) {
			f.linkPages(members, `[{"id":1,"login":"x"}]`, `[{"id":5,"login":"alice"}]`)
		}, true, nil},
		{"a pending invitation is not listed, so not a member", func(f *fixtureServer) { f.json(members, `[{"id":1,"login":"x"}]`) }, false, nil},
		{"a member whose login is alice but whose ID differs", func(f *fixtureServer) { f.json(members, `[{"id":6,"login":"alice"}]`) }, false, nil},
		{"unknown team", func(f *fixtureServer) { f.status(members, 404, `{"message":"Not Found"}`, nil) }, false, nil},
		{"a failure is an error, not false", func(f *fixtureServer) { f.status(members, 500, `{}`, nil) }, false, errAny},
		{"rate limited", func(f *fixtureServer) { f.status(members, 429, `{}`, map[string]string{"Retry-After": "2"}) }, false, forge.ErrRateLimited},
		{"a second page that fails is an error", func(f *fixtureServer) {
			f.on(members, func(w http.ResponseWriter, r *http.Request) {
				if r.URL.Query().Get("page") == "2" {
					w.WriteHeader(http.StatusInternalServerError)
					return
				}
				w.Header().Set("Link", `<http://x.invalid/?page=2>; rel="next"`)
				_, _ = w.Write([]byte(`[{"id":1}]`))
			})
		}, false, errAny},
		{"a team too big for the page bound is incomplete", func(f *fixtureServer) {
			f.on(members, func(w http.ResponseWriter, r *http.Request) {
				page, _ := strconv.Atoi(r.URL.Query().Get("page"))
				w.Header().Set("Link", fmt.Sprintf(`<http://x.invalid/?page=%d>; rel="next"`, page+1))
				_, _ = w.Write([]byte(`[{"id":1}]`))
			})
		}, false, forge.ErrIncomplete},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			t.Parallel()
			f := newFixtureServer(t)
			f.json("/user/5", `{"id":5,"login":"alice","type":"User"}`)
			tt.setup(f)
			got, err := f.client(func(c *github.Config) { c.MaxPages = 5 }).IsTeamMember(t.Context(), "acme", "owners", "5")
			if got != tt.want || (tt.wantErr == nil) != (err == nil) || (tt.wantErr != nil && !errors.Is(tt.wantErr, errAny) && !errors.Is(err, tt.wantErr)) {
				t.Fatalf("IsTeamMember = %v, %v, want %v, %v", got, err, tt.want, tt.wantErr)
			}
			for _, p := range f.requests() {
				if strings.Contains(p, "/memberships/") {
					t.Errorf("a login-based route was used: %s", p)
				}
			}
		})
	}
	t.Run("a revoked account is no member", func(t *testing.T) {
		t.Parallel()
		f := newFixtureServer(t)
		got, err := f.client().IsTeamMember(t.Context(), "acme", "owners", "5")
		if got || err != nil {
			t.Fatalf("IsTeamMember = %v, %v, want false, nil", got, err)
		}
	})
}

// A suspended account is not a live identity: not found as an actor, no access, no membership. (GitHub Enterprise
// Server reports suspended_at.)
func TestSuspendedAccount(t *testing.T) { // SEC-10
	t.Parallel()
	f := newFixtureServer(t)
	f.json("/user/5", `{"id":5,"login":"alice","type":"User","suspended_at":"2026-05-01T00:00:00Z"}`)
	f.json(repoAPI, `{"id":1000,"name":"app","owner":{"login":"acme"}}`)
	f.json(repoAPI+"/collaborators/alice/permission", `{"permission":"admin","user":{"id":5,"permissions":{"admin":true}}}`)
	f.json("/orgs/acme/teams/owners/members", `[{"id":5,"login":"alice","suspended_at":"2026-05-01T00:00:00Z"}]`)
	c := f.client()
	if _, err := c.GetActor(t.Context(), "5"); !errors.Is(err, forge.ErrNotFound) {
		t.Errorf("GetActor error = %v, want ErrNotFound", err)
	}
	if p, err := c.RepoPermission(t.Context(), repoID, "5"); err != nil || p != forge.PermNone {
		t.Errorf("RepoPermission = %v, %v, want none", p, err)
	}
	if m, err := c.IsTeamMember(t.Context(), "acme", "owners", "5"); err != nil || m {
		t.Errorf("IsTeamMember = %v, %v, want false", m, err)
	}
	// A member entry that is suspended does not count even if the account read did not say so.
	g := newFixtureServer(t)
	g.json("/user/5", userJSON)
	g.json("/orgs/acme/teams/owners/members", `[{"id":5,"login":"alice","suspended_at":"2026-05-01T00:00:00Z"}]`)
	if m, err := g.client().IsTeamMember(t.Context(), "acme", "owners", "5"); err != nil || m {
		t.Errorf("IsTeamMember(suspended list entry) = %v, %v, want false", m, err)
	}
}

var errAny = errors.New("any error")

func TestPermissions(t *testing.T) { // SEC-10
	t.Parallel()
	f := newFixtureServer(t)
	f.json("/user/5", `{"id":5,"login":"alice","type":"User"}`)
	f.json(repoAPI, `{"id":1000,"name":"app","owner":{"login":"Acme"},"default_branch":"trunk"}`)
	f.json(repoAPI+"/collaborators/alice/permission", `{"permission":"write","user":{"id":5,"permissions":{"admin":false,"maintain":true,"push":true,"triage":true,"pull":true}}}`)
	f.json("/orgs/acme/teams/owners", `{"slug":"owners","privacy":"closed","organization":{"login":"Acme"}}`)
	f.json("/orgs/acme/teams/ghosts", `{"slug":"ghosts","privacy":"secret","organization":{"login":"Acme"}}`)
	f.json("/orgs/acme/teams/owners/repos/Acme/app", `{"id":1000,"permissions":{"admin":false,"maintain":false,"push":false,"triage":true,"pull":true}}`)
	c := f.client()

	if r, err := c.GetRepo(t.Context(), repoID); err != nil || r != (forge.Repo{ID: repoID, Name: "app", Owner: "Acme", DefaultBranch: "trunk"}) {
		t.Fatalf("GetRepo = %+v, %v", r, err)
	}
	if _, err := c.GetRepo(t.Context(), "no-such-repo"); !errors.Is(err, forge.ErrNotFound) {
		t.Fatalf("GetRepo(name) error = %v, want ErrNotFound", err)
	}
	// The flags keep maintain apart from write, which the legacy single word cannot.
	if p, err := c.RepoPermission(t.Context(), repoID, "5"); err != nil || p != forge.PermMaintain {
		t.Fatalf("RepoPermission = %v, %v, want maintain", p, err)
	}
	if _, err := c.RepoPermission(t.Context(), repoID, "6"); !errors.Is(err, forge.ErrNotFound) {
		t.Fatalf("RepoPermission(revoked) error = %v, want ErrNotFound", err)
	}
	if _, err := c.RepoPermission(t.Context(), "2000", "5"); !errors.Is(err, forge.ErrNotFound) {
		t.Fatalf("RepoPermission(unknown repo) error = %v, want ErrNotFound", err)
	}
	if tm, err := c.GetTeam(t.Context(), "acme", "owners"); err != nil || tm != (forge.Team{Org: "acme", Slug: "owners", Privacy: forge.PrivacyVisible}) {
		t.Fatalf("GetTeam = %+v, %v", tm, err)
	}
	if tm, err := c.GetTeam(t.Context(), "acme", "ghosts"); err != nil || tm.Privacy != forge.PrivacySecret {
		t.Fatalf("GetTeam(secret) = %+v, %v", tm, err)
	}
	if _, err := c.GetTeam(t.Context(), "acme", "nobody"); !errors.Is(err, forge.ErrNotFound) {
		t.Fatalf("GetTeam(unknown) error = %v, want ErrNotFound", err)
	}
	if p, err := c.TeamRepoPermission(t.Context(), repoID, "acme", "owners"); err != nil || p != forge.PermTriage {
		t.Fatalf("TeamRepoPermission = %v, %v, want triage", p, err)
	}
	// A team with no access (404 on its repo route) has none, and an unknown repository is still an error.
	if p, err := c.TeamRepoPermission(t.Context(), repoID, "acme", "strangers"); err != nil || p != forge.PermNone {
		t.Fatalf("TeamRepoPermission(no access) = %v, %v, want none", p, err)
	}
	if _, err := c.TeamRepoPermission(t.Context(), "2000", "acme", "owners"); !errors.Is(err, forge.ErrNotFound) {
		t.Fatalf("TeamRepoPermission(unknown repo) error = %v, want ErrNotFound", err)
	}
}

func TestPermissionFailsClosed(t *testing.T) { // SEC-10
	t.Parallel()
	f := newFixtureServer(t)
	f.json("/user/5", `{"id":5,"login":"alice","type":"User"}`)
	f.json("/user/6", `{"id":6,"login":"bob","type":"User"}`)
	f.json(repoAPI, `{"id":1000,"name":"app","owner":{"login":"acme"}}`)
	// The answer names another account than the one asked.
	f.json(repoAPI+"/collaborators/alice/permission", `{"permission":"admin","user":{"id":99,"permissions":{"admin":true}}}`)
	// No permission flags, and a legacy word this adapter does not know: unknown, never a level.
	f.json(repoAPI+"/collaborators/bob/permission", `{"permission":"custom-role","user":{"id":6}}`)
	c := f.client()
	if p, err := c.RepoPermission(t.Context(), repoID, "5"); !errors.Is(err, forge.ErrIncomplete) || p.AtLeast(forge.PermRead) {
		t.Fatalf("RepoPermission(mismatched account) = %v, %v, want ErrIncomplete", p, err)
	}
	if p, err := c.RepoPermission(t.Context(), repoID, "6"); err != nil || p != forge.PermUnknown || p.AtLeast(forge.PermRead) {
		t.Fatalf("RepoPermission(custom role) = %v, %v, want unknown", p, err)
	}
}
