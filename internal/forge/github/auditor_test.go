// Copyright 2026 The Lightsout Authors
// SPDX-License-Identifier: Apache-2.0

package github_test

import (
	"errors"
	"net/http"
	"net/http/httptest"
	"slices"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"github.com/google/go-cmp/cmp"

	"github.com/elliott-davis/lightsout/internal/forge"
	"github.com/elliott-davis/lightsout/internal/forge/github"
)

func newAuditor(t *testing.T, url string) *github.RulesAuditor {
	t.Helper()
	reader, err := github.New(github.Config{BaseURL: url + "/", Tokens: staticToken("read-token"), Clock: func() time.Time { return testNow }})
	if err != nil {
		t.Fatal(err)
	}
	a, err := github.NewRulesAuditor(github.AuditorConfig{BaseURL: url + "/", TokenProvider: staticToken("auditor-token"), Reader: reader, Clock: func() time.Time { return testNow }})
	if err != nil {
		t.Fatal(err)
	}
	return a
}

func TestRulesAuditor_RefusesNonGET(t *testing.T) { // SEC-2 #25
	t.Parallel()
	var seen atomic.Int32
	srv := httptest.NewServer(http.HandlerFunc(func(http.ResponseWriter, *http.Request) { seen.Add(1) }))
	t.Cleanup(srv.Close)
	rt := github.GetOnlyTransport(http.DefaultTransport)
	for _, m := range []string{http.MethodPost, http.MethodPut, http.MethodPatch, http.MethodDelete} {
		req, err := http.NewRequestWithContext(t.Context(), m, srv.URL+"/repos/x", strings.NewReader("{}"))
		if err != nil {
			t.Fatal(err)
		}
		if resp, err := rt.RoundTrip(req); err == nil || !errors.Is(err, github.ErrAuditorReadOnly) {
			if resp != nil {
				_ = resp.Body.Close()
			}
			t.Fatalf("%s: err = %v, want ErrAuditorReadOnly", m, err)
		}
	}
	if n := seen.Load(); n != 0 {
		t.Fatalf("the server saw %d requests, want 0", n)
	}
}

func TestRulesAuditor_ReadsBypassActors(t *testing.T) { // SEC-2 #25
	t.Parallel()
	f := newFixtureServer(t)
	rulesFixture(f, `[{"type":"merge_queue","ruleset_id":77,"parameters":{"merge_method":"MERGE","grouping_strategy":"ALLGREEN"}}]`,
		`{"id":77,"enforcement":"active","bypass_actors":[{"actor_id":5,"actor_type":"RepositoryRole"}]}`, "")
	a := newAuditor(t, f.srv.URL)
	got, err := a.BranchRules(t.Context(), repoID, "main")
	if err != nil {
		t.Fatal(err)
	}
	if diff := cmp.Diff([]forge.BypassEntry{{Kind: forge.BypassKindRepositoryRole, ID: "5"}}, got.Bypass); diff != "" || got.BypassUnknown {
		t.Fatalf("Bypass (-want +got):\n%s unknown=%t", diff, got.BypassUnknown)
	}
	want := map[string]string{"metadata": "read", "administration": "write"}
	if diff := cmp.Diff(want, github.AuditorPermissions()); diff != "" {
		t.Fatalf("AuditorPermissions (-want +got):\n%s", diff)
	}
}

func TestRulesAuditor_AdminTokenOnlyOnRulesetGET_SEC2(t *testing.T) {
	t.Parallel()
	f := newFixtureServer(t)
	rulesFixture(f, `[{"type":"merge_queue","ruleset_id":77,"parameters":{"merge_method":"MERGE","grouping_strategy":"ALLGREEN"}}]`,
		`{"id":77,"enforcement":"active","bypass_actors":[]}`, "")
	if _, err := newAuditor(t, f.srv.URL).BranchRules(t.Context(), repoID, "main"); err != nil {
		t.Fatal(err)
	}
	f.mu.Lock()
	defer f.mu.Unlock()
	for i, p := range f.paths {
		wantTok := "Bearer read-token"
		if p == repoAPI+"/rulesets/77" {
			wantTok = "Bearer auditor-token"
		}
		if f.auth[i] != wantTok {
			t.Errorf("%s carried %q, want %q", p, f.auth[i], wantTok)
		}
	}
	for _, p := range []string{"/branches/main", "/rules/branches/main", "/branches/main/protection", "/rulesets/77"} {
		if !slices.Contains(f.paths, repoAPI+p) {
			t.Errorf("no request for %s", p)
		}
	}
}

func TestRulesAuditor_RefusesOtherPaths_SEC2(t *testing.T) {
	t.Parallel()
	var seen atomic.Int32
	srv := httptest.NewServer(http.HandlerFunc(func(http.ResponseWriter, *http.Request) { seen.Add(1) }))
	t.Cleanup(srv.Close)
	rt := github.GetOnlyTransport(http.DefaultTransport)
	for _, p := range []string{
		"/repositories/1000/branches/main", "/repositories/1000/rules/branches/main", "/repositories/1000/rulesets",
		"/repositories/1000/rulesets/77/history", "/repos/o/r/rulesets/77", "/repositories/x/rulesets/77", "/app",
	} {
		req, err := http.NewRequestWithContext(t.Context(), http.MethodGet, srv.URL+p, http.NoBody)
		if err != nil {
			t.Fatal(err)
		}
		if resp, err := rt.RoundTrip(req); !errors.Is(err, github.ErrAuditorReadOnly) {
			if resp != nil {
				_ = resp.Body.Close()
			}
			t.Errorf("GET %s: err = %v, want ErrAuditorReadOnly", p, err)
		}
	}
	for _, p := range []string{"/repositories/1000/rulesets/77", "/api/v3/repositories/1000/rulesets/77"} {
		req, _ := http.NewRequestWithContext(t.Context(), http.MethodGet, srv.URL+p, http.NoBody)
		resp, err := rt.RoundTrip(req)
		if err != nil {
			t.Errorf("GET %s refused: %v", p, err)
			continue
		}
		_ = resp.Body.Close()
	}
	if n := seen.Load(); n != 2 {
		t.Fatalf("the server saw %d requests, want 2 (only the ruleset reads)", n)
	}
}

func TestRulesAuditor_NeedsReader(t *testing.T) {
	t.Parallel()
	if _, err := github.NewRulesAuditor(github.AuditorConfig{BaseURL: "https://x/", TokenProvider: staticToken("t")}); err == nil {
		t.Fatal("a nil Reader was accepted")
	}
}

func TestRulesAuditor_HoldsNoWriteCapability(t *testing.T) { // SEC-2 #25
	t.Parallel()
	var a any = (*github.RulesAuditor)(nil)
	if _, ok := a.(forge.CheckWriter); ok {
		t.Error("RulesAuditor is a CheckWriter")
	}
	if _, ok := a.(forge.IssueWriter); ok {
		t.Error("RulesAuditor is an IssueWriter")
	}
	if _, ok := a.(forge.MergeQueue); ok {
		t.Error("RulesAuditor is a MergeQueue")
	}
	if _, ok := a.(forge.BranchPusher); ok {
		t.Error("RulesAuditor is a BranchPusher")
	}
}

func TestRulesAuditor_ClientRefusesWrites(t *testing.T) { // SEC-2 #25
	t.Parallel()
	var seen atomic.Int32
	srv := httptest.NewServer(http.HandlerFunc(func(http.ResponseWriter, *http.Request) { seen.Add(1) }))
	t.Cleanup(srv.Close)
	// The client the auditor really sends through: the token transport over the GET-only one.
	hc := github.AuditorHTTPClient(newAuditor(t, srv.URL))
	for _, m := range []string{http.MethodPost, http.MethodPut, http.MethodPatch, http.MethodDelete} {
		req, err := http.NewRequestWithContext(t.Context(), m, srv.URL+"/repos/o/r/rulesets", strings.NewReader("{}"))
		if err != nil {
			t.Fatal(err)
		}
		resp, err := hc.Do(req)
		if resp != nil {
			_ = resp.Body.Close()
		}
		if err == nil || !errors.Is(err, github.ErrAuditorReadOnly) {
			t.Errorf("%s through the auditor's client: err = %v, want ErrAuditorReadOnly", m, err)
		}
	}
	if n := seen.Load(); n != 0 {
		t.Errorf("the server saw %d write requests, want 0", n)
	}
}
