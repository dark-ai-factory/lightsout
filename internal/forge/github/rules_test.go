// Copyright 2026 The Lightsout Authors
// SPDX-License-Identifier: Apache-2.0

package github_test

import (
	"errors"
	"fmt"
	"net/http"
	"strings"
	"testing"

	"github.com/google/go-cmp/cmp"

	"github.com/elliott-davis/lightsout/internal/forge"
)

func rulesFixture(f *fixtureServer, rules, ruleset, protection string) {
	f.json(repoAPI+"/branches/main", `{"name":"main","protected":true}`)
	f.json(repoAPI+"/rules/branches/main", rules)
	if ruleset != "" {
		f.json(repoAPI+"/rulesets/77", ruleset)
	}
	if protection == "" {
		f.status(repoAPI+"/branches/main/protection", 404, `{"message":"Branch not protected"}`, nil)
	} else {
		f.json(repoAPI+"/branches/main/protection", protection)
	}
}

func TestBranchRulesEmptyIsCompleteAndEmpty(t *testing.T) { // SEC-5, WI-08 note: an empty set is a failing install
	t.Parallel()
	f := newFixtureServer(t)
	rulesFixture(f, `[]`, "", "")
	got, err := f.client().BranchRules(t.Context(), repoID, "refs/heads/main")
	if err != nil {
		t.Fatal(err)
	}
	if diff := cmp.Diff(forge.BranchRules{Complete: true}, got); diff != "" {
		t.Fatalf("empty rules (-want +got):\n%s", diff)
	}
	if _, err := f.client().BranchRules(t.Context(), repoID, "no-such-branch"); !errors.Is(err, forge.ErrNotFound) {
		t.Fatalf("BranchRules(unknown branch) error = %v, want ErrNotFound", err)
	}
}

func TestBranchRulesFromRulesetsAndProtection(t *testing.T) { // SEC-5
	t.Parallel()
	f := newFixtureServer(t)
	rulesFixture(f,
		`[{"type":"merge_queue","ruleset_id":77,"ruleset_source_type":"Repository","ruleset_source":"acme/app","parameters":{"merge_method":"MERGE","grouping_strategy":"ALLGREEN"}},
		  {"type":"required_status_checks","ruleset_id":77,"ruleset_source_type":"Repository","ruleset_source":"acme/app",
		   "parameters":{"required_status_checks":[{"context":"factory/verdict","integration_id":123},{"context":"unpinned"}]}},
		  {"type":"deletion","ruleset_id":77,"ruleset_source_type":"Repository","ruleset_source":"acme/app"}]`,
		`{"id":77,"enforcement":"active","bypass_actors":[{"actor_id":5,"actor_type":"Integration","bypass_mode":"always"}]}`,
		`{"required_status_checks":{"contexts":["legacy","factory/verdict"],"checks":[{"context":"factory/verdict","app_id":123},{"context":"legacy","app_id":-1}]},
		  "enforce_admins":{"enabled":true},
		  "required_pull_request_reviews":{"bypass_pull_request_allowances":{"users":[{"id":9,"login":"boss","type":"User"}],"teams":[],"apps":[]}}}`)
	got, err := f.client().BranchRules(t.Context(), repoID, "main")
	if err != nil {
		t.Fatal(err)
	}
	want := forge.BranchRules{
		RequiredChecks:     []forge.RequiredCheck{{Context: "factory/verdict", AppID: "123"}, {Context: "unpinned"}, {Context: "legacy"}},
		MergeQueueRequired: true,
		MergeMethod:        forge.MergeMethodMerge,
		MergeGrouping:      forge.MergeGroupingAllGreen,
		Bypass:             []forge.BypassEntry{{Kind: forge.BypassKindIntegration, ID: "5"}, {Kind: forge.BypassKindUser, ID: "9"}},
		BypassActors:       []forge.Actor{{Forge: "github", ID: "9", Login: "boss", Kind: forge.ActorUser}},
		BypassOther:        true, // the ruleset's bypass entry is an app
		EnforceAdmins:      true,
		Enforcement:        forge.EnforcementActive,
		Complete:           true,
	}
	if diff := cmp.Diff(want, got); diff != "" {
		t.Fatalf("BranchRules (-want +got):\n%s", diff)
	}
}

func TestBranchRulesAdminBypassAndOrgRulesets(t *testing.T) { // SEC-5
	t.Parallel()
	f := newFixtureServer(t)
	f.json(repoAPI+"/branches/main", `{"name":"main"}`)
	f.json(repoAPI+"/rules/branches/main", `[{"type":"required_status_checks","ruleset_id":77,"ruleset_source_type":"Organization","ruleset_source":"acme",
	  "parameters":{"required_status_checks":[{"context":"ci","integration_id":1}]}}]`)
	// An organization ruleset is read through the repository route with includes_parents, which needs only
	// repository permission, never through /orgs/{org}/rulesets.
	f.on(repoAPI+"/rulesets/77", func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Query().Get("includes_parents") != "true" {
			t.Errorf("query = %q, want includes_parents=true", r.URL.RawQuery)
		}
		_, _ = w.Write([]byte(`{"id":77,"enforcement":"active","bypass_actors":[{"actor_type":"OrganizationAdmin"}]}`))
	})
	f.status(repoAPI+"/branches/main/protection", 404, `{"message":"Branch not protected"}`, nil)
	got, err := f.client().BranchRules(t.Context(), repoID, "main")
	if err != nil {
		t.Fatal(err)
	}
	if got.EnforceAdmins || !got.BypassOther || len(got.BypassActors) != 0 || !got.Complete || got.Enforcement != forge.EnforcementActive {
		t.Fatalf("rules = %+v: an organization-admin bypass must clear EnforceAdmins", got)
	}
	for _, p := range f.requests() {
		if strings.HasPrefix(p, "/orgs/") {
			t.Errorf("an organization route was used: %s", p)
		}
	}
}

// GitHub shows bypass_actors only to a caller that may write the ruleset. With a read token the key is absent, which
// must not read as "no bypass".
func TestBranchRules_BypassUnknownWithReadToken(t *testing.T) { // SEC-5, WI-18
	t.Parallel()
	f := newFixtureServer(t)
	rulesFixture(f, `[{"type":"merge_queue","ruleset_id":77,"ruleset_source_type":"Repository","parameters":{"merge_method":"MERGE","grouping_strategy":"ALLGREEN"}}]`, `{"id":77,"enforcement":"active"}`,
		`{"enforce_admins":{"enabled":true}}`)
	got, err := f.client().BranchRules(t.Context(), repoID, "main")
	if err != nil {
		t.Fatal(err)
	}
	if !got.Complete || !got.BypassUnknown || !got.BypassOther || got.EnforceAdmins {
		t.Fatalf("rules = %+v, want Complete=true, BypassUnknown=true, BypassOther=true, EnforceAdmins=false", got)
	}
}

func TestBranchRulesSubReadFailuresAreNotUnknownBranch(t *testing.T) { // SEC-5
	t.Parallel()
	t.Run("a ruleset that 404s", func(t *testing.T) {
		t.Parallel()
		f := newFixtureServer(t)
		f.json(repoAPI+"/branches/main", `{"name":"main"}`)
		f.json(repoAPI+"/rules/branches/main", `[{"type":"deletion","ruleset_id":77}]`)
		got, err := f.client().BranchRules(t.Context(), repoID, "main")
		if !errors.Is(err, forge.ErrIncomplete) || errors.Is(err, forge.ErrNotFound) || got.Complete {
			t.Fatalf("BranchRules = %+v, %v, want ErrIncomplete and not ErrNotFound", got, err)
		}
	})
	t.Run("a protection 404 with another message", func(t *testing.T) {
		t.Parallel()
		f := newFixtureServer(t)
		f.json(repoAPI+"/branches/main", `{"name":"main"}`)
		f.json(repoAPI+"/rules/branches/main", `[]`)
		f.status(repoAPI+"/branches/main/protection", 404, `{"message":"Not Found"}`, nil)
		got, err := f.client().BranchRules(t.Context(), repoID, "main")
		if !errors.Is(err, forge.ErrIncomplete) || errors.Is(err, forge.ErrNotFound) || got.Complete {
			t.Fatalf("BranchRules = %+v, %v, want ErrIncomplete and not ErrNotFound", got, err)
		}
	})
}

// The enforcement of several sources is the weakest one, whatever the order they are read in: the branch is enforced
// only if every source is.
func TestBranchRulesEnforcementIsOrderIndependent(t *testing.T) { // SEC-5
	t.Parallel()
	for name, enf := range map[string][2]string{"evaluate first": {"evaluate", "active"}, "evaluate last": {"active", "evaluate"}} {
		t.Run(name, func(t *testing.T) {
			t.Parallel()
			f := newFixtureServer(t)
			f.json(repoAPI+"/branches/main", `{"name":"main"}`)
			f.json(repoAPI+"/rules/branches/main", `[{"type":"deletion","ruleset_id":77},{"type":"update","ruleset_id":78}]`)
			f.json(repoAPI+"/rulesets/77", `{"id":77,"enforcement":"`+enf[0]+`","bypass_actors":[]}`)
			f.json(repoAPI+"/rulesets/78", `{"id":78,"enforcement":"`+enf[1]+`","bypass_actors":[]}`)
			f.json(repoAPI+"/branches/main/protection", `{"enforce_admins":{"enabled":true}}`)
			got, err := f.client().BranchRules(t.Context(), repoID, "main")
			if err != nil || got.Enforcement != forge.EnforcementEvaluate {
				t.Fatalf("BranchRules = %+v, %v, want enforcement evaluate", got, err)
			}
		})
	}
}

func TestBranchRulesAreIncompleteWhenNotUnderstood(t *testing.T) { // SEC-5
	t.Parallel()
	tests := []struct {
		name, rules, ruleset string
	}{
		{"unknown rule type", `[{"type":"brand_new_rule","ruleset_id":77,"ruleset_source_type":"Repository"}]`, `{"id":77,"enforcement":"active","bypass_actors":[]}`},
		{"rule without a ruleset", `[{"type":"deletion"}]`, ``},
		{"unknown enforcement", `[{"type":"deletion","ruleset_id":77,"ruleset_source_type":"Repository"}]`, `{"id":77,"enforcement":"someday","bypass_actors":[]}`},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			t.Parallel()
			f := newFixtureServer(t)
			rulesFixture(f, tt.rules, tt.ruleset, "")
			got, err := f.client().BranchRules(t.Context(), repoID, "main")
			if err != nil || got.Complete {
				t.Fatalf("BranchRules = %+v, %v, want an answer that is not Complete", got, err)
			}
		})
	}
}

func TestBranchRulesNeverAnswerFromAPartOfTheSources(t *testing.T) { // SEC-5
	t.Parallel()
	f := newFixtureServer(t)
	f.json(repoAPI+"/branches/main", `{"name":"main"}`)
	f.json(repoAPI+"/rules/branches/main", `[]`)
	f.status(repoAPI+"/branches/main/protection", 403, `{"message":"Resource not accessible by integration"}`, nil)
	got, err := f.client().BranchRules(t.Context(), repoID, "main")
	if !errors.Is(err, forge.ErrForbidden) || got.Complete {
		t.Fatalf("BranchRules = %+v, %v, want ErrForbidden when branch protection cannot be read", got, err)
	}
}

func TestRepositoryRoleBypassClearsEnforceAdmins(t *testing.T) { // SEC-5
	t.Parallel()
	f := newFixtureServer(t)
	rulesFixture(f, `[{"type":"pull_request","ruleset_id":77}]`,
		`{"id":77,"enforcement":"active","bypass_actors":[{"actor_id":5,"actor_type":"RepositoryRole","bypass_mode":"always"}]}`, "")
	got, err := f.client().BranchRules(t.Context(), repoID, "main")
	if err != nil || got.EnforceAdmins || !got.BypassOther {
		t.Fatalf("BranchRules = %+v, %v", got, err)
	}
}

const queueRule = `{"type":"merge_queue","ruleset_id":77,"parameters":{"merge_method":%q,"grouping_strategy":%q}}`

func TestBranchRules_MergeMethodAndGrouping(t *testing.T) { // SEC-2
	t.Parallel()
	tests := []struct {
		name      string
		rules     string
		method    forge.MergeMethod
		grouping  forge.MergeGrouping
		complete  bool
		wantQueue bool
	}{
		{"merge allgreen", fmt.Sprintf(queueRule, "MERGE", "ALLGREEN"), forge.MergeMethodMerge, forge.MergeGroupingAllGreen, true, true},
		{"squash headgreen", fmt.Sprintf(queueRule, "SQUASH", "HEADGREEN"), forge.MergeMethodSquash, forge.MergeGroupingHeadGreen, true, true},
		{"rebase", fmt.Sprintf(queueRule, "REBASE", "ALLGREEN"), forge.MergeMethodRebase, forge.MergeGroupingAllGreen, true, true},
		{"unknown method", fmt.Sprintf(queueRule, "FANCY", "ALLGREEN"), forge.MergeMethodUnknown, forge.MergeGroupingAllGreen, false, true},
		{"unknown grouping", fmt.Sprintf(queueRule, "MERGE", "SOMEGREEN"), forge.MergeMethodMerge, forge.MergeGroupingUnknown, false, true},
		{"absent parameters", `{"type":"merge_queue","ruleset_id":77}`, forge.MergeMethodUnknown, forge.MergeGroupingUnknown, false, true},
		{
			"two rules that disagree", fmt.Sprintf(queueRule, "MERGE", "ALLGREEN") + "," + fmt.Sprintf(queueRule, "SQUASH", "ALLGREEN"),
			forge.MergeMethodMerge, forge.MergeGroupingAllGreen, false, true,
		},
		{
			"two rules that agree", fmt.Sprintf(queueRule, "MERGE", "ALLGREEN") + "," + fmt.Sprintf(queueRule, "MERGE", "ALLGREEN"),
			forge.MergeMethodMerge, forge.MergeGroupingAllGreen, true, true,
		},
	}
	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			f := newFixtureServer(t)
			rulesFixture(f, "["+tc.rules+"]", `{"id":77,"enforcement":"active","bypass_actors":[]}`, "")
			got, err := f.client().BranchRules(t.Context(), repoID, "main")
			if err != nil {
				t.Fatal(err)
			}
			if got.MergeMethod != tc.method || got.MergeGrouping != tc.grouping || got.Complete != tc.complete || got.MergeQueueRequired != tc.wantQueue {
				t.Fatalf("rules = %+v, want method %s grouping %s complete %t", got, tc.method, tc.grouping, tc.complete)
			}
		})
	}
}

func TestBranchRules_BypassEntries(t *testing.T) { // SEC-2, #25
	t.Parallel()
	f := newFixtureServer(t)
	rulesFixture(f, "["+fmt.Sprintf(queueRule, "MERGE", "ALLGREEN")+"]",
		`{"id":77,"enforcement":"active","bypass_actors":[
		  {"actor_id":4,"actor_type":"RepositoryRole"},{"actor_id":5,"actor_type":"RepositoryRole"},{"actor_type":"OrganizationAdmin"},
		  {"actor_id":7,"actor_type":"Team"},{"actor_id":7,"actor_type":"Team"},{"actor_id":9,"actor_type":"Integration"},
		  {"actor_type":"DeployKey"},{"actor_id":1,"actor_type":"EnterpriseOwner"}]}`,
		`{"enforce_admins":{"enabled":false},
		  "required_pull_request_reviews":{"bypass_pull_request_allowances":{"users":[{"id":3,"login":"u","type":"User"}],"teams":[{"id":8}],"apps":[{"id":10}]}}}`)
	got, err := f.client().BranchRules(t.Context(), repoID, "main")
	if err != nil {
		t.Fatal(err)
	}
	want := []forge.BypassEntry{
		{Kind: forge.BypassKindUnknown, ID: "1"},
		{Kind: forge.BypassKindOrgAdmin},
		{Kind: forge.BypassKindRepositoryRole, ID: "4"},
		{Kind: forge.BypassKindRepositoryRole, ID: "5"},
		{Kind: forge.BypassKindTeam, ID: "7"},
		{Kind: forge.BypassKindTeam, ID: "8"},
		{Kind: forge.BypassKindIntegration, ID: "10"},
		{Kind: forge.BypassKindIntegration, ID: "9"},
		{Kind: forge.BypassKindDeployKey},
		{Kind: forge.BypassKindUser, ID: "3"},
	}
	if diff := cmp.Diff(want, got.Bypass); diff != "" {
		t.Fatalf("Bypass (-want +got):\n%s", diff)
	}
	if got.BypassUnknown || got.EnforceAdmins {
		t.Fatalf("rules = %+v, want a known list and EnforceAdmins=false", got)
	}
}

func TestBypassEntry_AgentReachableMatchesTestbed(t *testing.T) { // #25
	t.Parallel()
	tests := []struct {
		e    forge.BypassEntry
		want bool
	}{
		{forge.BypassEntry{Kind: forge.BypassKindOrgAdmin}, false},
		{forge.BypassEntry{Kind: forge.BypassKindRepositoryRole, ID: "5"}, false},
		{forge.BypassEntry{Kind: forge.BypassKindRepositoryRole, ID: "4"}, true},
		{forge.BypassEntry{Kind: forge.BypassKindRepositoryRole}, true},
		{forge.BypassEntry{Kind: forge.BypassKindTeam, ID: "5"}, true},
		{forge.BypassEntry{Kind: forge.BypassKindIntegration, ID: "1"}, true},
		{forge.BypassEntry{Kind: forge.BypassKindDeployKey}, true},
		{forge.BypassEntry{Kind: forge.BypassKindUser, ID: "1"}, true},
		{forge.BypassEntry{Kind: forge.BypassKindUnknown}, true},
	}
	for _, tc := range tests {
		if got := tc.e.AgentReachable(); got != tc.want {
			t.Errorf("%s#%s AgentReachable = %t, want %t", tc.e.Kind, tc.e.ID, got, tc.want)
		}
	}
}
