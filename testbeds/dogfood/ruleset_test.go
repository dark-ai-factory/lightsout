// Copyright 2026 The Lightsout Authors
// SPDX-License-Identifier: Apache-2.0

package dogfood_test

import (
	"encoding/json"
	"os"
	"regexp"
	"slices"
	"strings"
	"testing"

	"github.com/google/go-cmp/cmp"

	"github.com/elliott-davis/lightsout/internal/forge"
	"github.com/elliott-davis/lightsout/internal/install"
	"github.com/elliott-davis/lightsout/internal/verify"
	"github.com/elliott-davis/lightsout/testbeds/dogfood"
)

var jobPattern = regexp.MustCompile(`(?m)^  ([a-z][a-z0-9_-]*):\s*$`)

func TestRulesetBody_MatchesCIJobsAndOmitsVerify(t *testing.T) {
	t.Parallel()
	ci, err := os.ReadFile("../../.github/workflows/ci.yml")
	if err != nil {
		t.Fatal(err)
	}
	// The jobs are the top-level keys under "jobs:".
	_, jobs, ok := strings.Cut(string(ci), "\njobs:\n")
	if !ok {
		t.Fatal("ci.yml has no jobs")
	}
	var want []string
	for _, m := range jobPattern.FindAllStringSubmatch(jobs, -1) {
		if m[1] != "vuln" { // needs the network, and a new CVE would block every merge
			want = append(want, m[1])
		}
	}
	slices.Sort(want)
	got := slices.Clone(dogfood.RequiredJobs())
	slices.Sort(got)
	if diff := cmp.Diff(want, got); diff != "" {
		t.Fatalf("required jobs vs ci.yml jobs minus vuln (-want +got):\n%s", diff)
	}
	body, err := dogfood.RulesetBody()
	if err != nil {
		t.Fatal(err)
	}
	if strings.Contains(string(body), verify.CheckName) {
		t.Fatalf("the ruleset requires %s, which must stay advisory", verify.CheckName)
	}
	var rs struct {
		Name         string `json:"name"`
		Target       string `json:"target"`
		Enforcement  string `json:"enforcement"`
		BypassActors []struct {
			ActorID    int    `json:"actor_id"`
			ActorType  string `json:"actor_type"`
			BypassMode string `json:"bypass_mode"`
		} `json:"bypass_actors"`
		Conditions struct {
			RefName struct {
				Include []string `json:"include"`
			} `json:"ref_name"`
		} `json:"conditions"`
		Rules []struct {
			Type       string         `json:"type"`
			Parameters map[string]any `json:"parameters"`
		} `json:"rules"`
	}
	if err = json.Unmarshal(body, &rs); err != nil {
		t.Fatal(err)
	}
	if rs.Name != dogfood.RulesetName || rs.Target != "branch" || rs.Enforcement != "active" || !slices.Equal(rs.Conditions.RefName.Include, []string{"refs/heads/main"}) {
		t.Fatalf("ruleset header = %+v", rs)
	}
	if len(rs.BypassActors) != 1 || rs.BypassActors[0].ActorID != 5 || rs.BypassActors[0].ActorType != "RepositoryRole" || rs.BypassActors[0].BypassMode != "always" {
		t.Fatalf("bypass actors = %+v, want the admin role only", rs.BypassActors)
	}
	var queue map[string]any
	for _, r := range rs.Rules {
		if r.Type == "merge_queue" {
			queue = r.Parameters
		}
	}
	for k, v := range map[string]any{
		"merge_method": "MERGE", "grouping_strategy": "ALLGREEN", "max_entries_to_build": 5.0, "min_entries_to_merge": 1.0,
		"max_entries_to_merge": 5.0, "min_entries_to_merge_wait_minutes": 0.0, "check_response_timeout_minutes": 60.0,
	} {
		if queue[k] != v {
			t.Errorf("merge_queue.%s = %v, want %v", k, queue[k], v)
		}
	}
}

func TestRulesetBody_IsAdvisoryUnderCheckRules(t *testing.T) { // SEC-2
	t.Parallel()
	var checks []forge.RequiredCheck
	for _, j := range dogfood.RequiredJobs() {
		checks = append(checks, forge.RequiredCheck{Context: j, AppID: "15368"})
	}
	// What the ruleset auditor would report for the ruleset: the merge queue, the checks, and the admin role bypass.
	rules := forge.BranchRules{
		RequiredChecks: checks, MergeQueueRequired: true, MergeMethod: forge.MergeMethodMerge, MergeGrouping: forge.MergeGroupingAllGreen,
		Bypass:      []forge.BypassEntry{{Kind: forge.BypassKindRepositoryRole, ID: "5"}},
		Enforcement: forge.EnforcementActive, Complete: true,
	}
	d := verify.CheckRulesAdvisory(rules, "5978872")
	want := []string{verify.ReasonVerifyAdvisory, verify.ReasonAdminBypass, verify.ReasonAdminsNotEnforced}
	if d.Mode != verify.RulesAdvisory || !slices.Equal(d.Reasons, want) {
		t.Fatalf("CheckRulesAdvisory = %+v, want advisory with %v", d, want)
	}
	if d := verify.CheckRules(rules, "5978872"); d.Mode != verify.RulesRefused {
		t.Fatalf("without the advisory declaration the same rules are %+v, want refused", d)
	}
}

func TestInstallYAML_ParsesAndIsInScope(t *testing.T) {
	t.Parallel()
	data, err := os.ReadFile("install.yaml")
	if err != nil {
		t.Fatal(err)
	}
	cfg, err := install.Parse(data)
	if err != nil {
		t.Fatalf("install.yaml: %v", err)
	}
	if got := cfg.AdvisoryRepos(); !slices.Equal(got, []string{"1467020095"}) {
		t.Errorf("AdvisoryRepos = %v, want the dogfood repository", got)
	}
	ctl, ok := cfg.ControlIssue()
	if !ok || ctl.Repo != "1467020095" || ctl.Number < 1 {
		t.Errorf("ControlIssue = %+v, %v, want an issue of the dogfood repository", ctl, ok)
	}
	if cfg.Installation().ID != "187156627" || cfg.Installation().Forge != "github" {
		t.Errorf("Installation = %+v", cfg.Installation())
	}
}
