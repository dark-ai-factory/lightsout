// Copyright 2026 The Lightsout Authors
// SPDX-License-Identifier: Apache-2.0

package verify_test

import (
	"slices"
	"testing"

	"github.com/elliott-davis/lightsout/internal/forge"
	"github.com/elliott-davis/lightsout/internal/verify"
)

// advisoryRules are goodRules without the requirement for lightsout/verify, with a shown bypass list.
func advisoryRules() forge.BranchRules {
	r := goodRules()
	r.RequiredChecks = []forge.RequiredCheck{{Context: "ci", AppID: "15368"}}
	return r
}

func TestCheckRules_AdvisoryMode(t *testing.T) { // SEC-2
	t.Parallel()
	r := advisoryRules()
	r.EnforceAdmins = false
	r.Bypass = []forge.BypassEntry{{Kind: forge.BypassKindRepositoryRole, ID: "5"}}
	d := verify.CheckRulesAdvisory(r, factoryApp)
	want := []string{verify.ReasonVerifyAdvisory, verify.ReasonAdminBypass, verify.ReasonAdminsNotEnforced}
	if d.Mode != verify.RulesAdvisory || !slices.Equal(d.Reasons, want) {
		t.Fatalf("CheckRulesAdvisory = %+v, want advisory with %v", d, want)
	}
}

func TestCheckRules_AdvisoryKeepsEveryOtherRefusal(t *testing.T) { // SEC-2
	t.Parallel()
	tests := []struct {
		name   string
		mut    func(*forge.BranchRules)
		app    string
		reason string
	}{
		{"no merge queue", func(r *forge.BranchRules) { r.MergeQueueRequired = false }, factoryApp, verify.ReasonNoMergeQueue},
		{"squash", func(r *forge.BranchRules) { r.MergeMethod = forge.MergeMethodSquash }, factoryApp, verify.ReasonMergeMethod},
		{"headgreen", func(r *forge.BranchRules) { r.MergeGrouping = forge.MergeGroupingHeadGreen }, factoryApp, verify.ReasonGrouping},
		{"enforcement inactive", func(r *forge.BranchRules) { r.Enforcement = forge.EnforcementEvaluate }, factoryApp, verify.ReasonEnforcementInactive},
		{"incomplete", func(r *forge.BranchRules) { r.Complete = false }, factoryApp, verify.ReasonRulesIncomplete},
		{"agent bypass", func(r *forge.BranchRules) {
			r.Bypass = []forge.BypassEntry{{Kind: forge.BypassKindIntegration, ID: "9"}}
		}, factoryApp, verify.ReasonAgentBypass},
		{"app bypass", func(r *forge.BranchRules) {
			r.BypassActors = []forge.Actor{{Forge: "github", ID: "1", Kind: forge.ActorApp}}
		}, factoryApp, verify.ReasonAppBypass},
		{"unpinned check", func(r *forge.BranchRules) {
			r.RequiredChecks = append(r.RequiredChecks, forge.RequiredCheck{Context: "lint"})
		}, factoryApp, verify.ReasonUnpinnedCheck},
		{"activation required", func(r *forge.BranchRules) {
			r.RequiredChecks = append(r.RequiredChecks, forge.RequiredCheck{Context: verify.ActivationCheckName, AppID: factoryApp})
		}, factoryApp, verify.ReasonActivationRequired},
		{"verify pinned to another App", func(r *forge.BranchRules) {
			r.RequiredChecks = append(r.RequiredChecks, forge.RequiredCheck{Context: verify.CheckName, AppID: "1"})
		}, factoryApp, verify.ReasonVerifyNotRequired},
		{"verify with no App", func(r *forge.BranchRules) {
			r.RequiredChecks = append(r.RequiredChecks, forge.RequiredCheck{Context: verify.CheckName})
		}, factoryApp, verify.ReasonVerifyNotRequired},
		{"empty factory App ID", func(*forge.BranchRules) {}, "", verify.ReasonVerifyNotRequired},
	}
	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			r := advisoryRules()
			tc.mut(&r)
			d := verify.CheckRulesAdvisory(r, tc.app)
			if d.Mode != verify.RulesRefused || !slices.Contains(d.Reasons, tc.reason) {
				t.Fatalf("CheckRulesAdvisory = %+v, want refused with %s", d, tc.reason)
			}
		})
	}
}

func TestCheckRules_AdvisoryNeedsAuditedBypassList(t *testing.T) { // SEC-2, #25
	t.Parallel()
	r := advisoryRules()
	r.BypassUnknown, r.BypassOther, r.EnforceAdmins = true, true, false
	d := verify.CheckRulesAdvisory(r, factoryApp)
	want := []string{verify.ReasonVerifyNotRequired, verify.ReasonListHidden}
	if d.Mode != verify.RulesRefused || !slices.Equal(d.Reasons, want) {
		t.Fatalf("CheckRulesAdvisory = %+v, want refused with %v", d, want)
	}
}

func TestCheckRules_AdvisoryIgnoredWhenVerifyRequired(t *testing.T) { // SEC-2
	t.Parallel()
	d := verify.CheckRulesAdvisory(goodRules(), factoryApp)
	if d.Mode != verify.RulesDark || slices.Contains(d.Reasons, verify.ReasonVerifyAdvisory) {
		t.Fatalf("CheckRulesAdvisory(verify required) = %+v, want dark", d)
	}
}

func TestCheckRules_NoAdvisoryStillRefusesMissingVerify(t *testing.T) { // SEC-2
	t.Parallel()
	d := verify.CheckRules(advisoryRules(), factoryApp)
	if d.Mode != verify.RulesRefused || !slices.Contains(d.Reasons, verify.ReasonVerifyNotRequired) {
		t.Fatalf("CheckRules = %+v, want refused with %s", d, verify.ReasonVerifyNotRequired)
	}
}
