// Copyright 2026 The Lightsout Authors
// SPDX-License-Identifier: Apache-2.0

package github_test

import (
	"errors"
	"net/http"
	"net/http/httptest"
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
	a, err := github.NewRulesAuditor(github.AuditorConfig{BaseURL: url + "/", TokenProvider: staticToken("auditor-token"), Clock: func() time.Time { return testNow }})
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
	for _, a := range f.auth {
		if a != "Bearer auditor-token" {
			t.Fatalf("Authorization = %q, want the auditor's token", a)
		}
	}
	if got := github.AuditorPermissions(); len(got) != 1 || got["administration"] != "write" {
		t.Fatalf("AuditorPermissions = %v, want administration:write only", got)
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
