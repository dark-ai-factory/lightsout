// Copyright 2026 The Lightsout Authors
// SPDX-License-Identifier: Apache-2.0

package verify_test

import (
	"slices"
	"testing"

	"github.com/elliott-davis/lightsout/internal/forge"
	"github.com/elliott-davis/lightsout/internal/verify"
)

const factoryApp = "4242"

// goodRules are rules the install check accepts as dark.
func goodRules() forge.BranchRules {
	return forge.BranchRules{
		RequiredChecks:     []forge.RequiredCheck{{Context: verify.CheckName, AppID: factoryApp}, {Context: "ci", AppID: "15368"}},
		MergeQueueRequired: true,
		MergeMethod:        forge.MergeMethodMerge,
		MergeGrouping:      forge.MergeGroupingAllGreen,
		EnforceAdmins:      true,
		Enforcement:        forge.EnforcementActive,
		Complete:           true,
	}
}

func TestCheckRules_Dark(t *testing.T) { // SEC-2
	t.Parallel()
	d := verify.CheckRules(goodRules(), factoryApp)
	if d.Mode != verify.RulesDark || len(d.Reasons) != 0 || len(d.Digest) != 64 {
		t.Fatalf("CheckRules = %+v, want a dark decision with no reasons", d)
	}
}

func TestCheckRules_RefusedReasons(t *testing.T) { // SEC-2, #25
	t.Parallel()
	tests := []struct {
		name   string
		mut    func(*forge.BranchRules)
		reason string
	}{
		{"enforcement evaluate", func(r *forge.BranchRules) { r.Enforcement = forge.EnforcementEvaluate }, verify.ReasonEnforcementInactive},
		{"enforcement disabled", func(r *forge.BranchRules) { r.Enforcement = forge.EnforcementDisabled }, verify.ReasonEnforcementInactive},
		{"enforcement unknown", func(r *forge.BranchRules) { r.Enforcement = forge.EnforcementUnknown }, verify.ReasonEnforcementInactive},
		{"no merge queue", func(r *forge.BranchRules) { r.MergeQueueRequired = false }, verify.ReasonNoMergeQueue},
		{"squash", func(r *forge.BranchRules) { r.MergeMethod = forge.MergeMethodSquash }, verify.ReasonMergeMethod},
		{"rebase", func(r *forge.BranchRules) { r.MergeMethod = forge.MergeMethodRebase }, verify.ReasonMergeMethod},
		{"unknown method", func(r *forge.BranchRules) { r.MergeMethod = forge.MergeMethodUnknown }, verify.ReasonMergeMethod},
		{"headgreen", func(r *forge.BranchRules) { r.MergeGrouping = forge.MergeGroupingHeadGreen }, verify.ReasonGrouping},
		{"unknown grouping", func(r *forge.BranchRules) { r.MergeGrouping = forge.MergeGroupingUnknown }, verify.ReasonGrouping},
		{"verify check missing", func(r *forge.BranchRules) { r.RequiredChecks = r.RequiredChecks[1:] }, verify.ReasonVerifyNotRequired},
		{"verify check unpinned", func(r *forge.BranchRules) { r.RequiredChecks[0].AppID = "" }, verify.ReasonVerifyNotRequired},
		{"verify check pinned to another app", func(r *forge.BranchRules) { r.RequiredChecks[0].AppID = "1" }, verify.ReasonVerifyNotRequired},
		{"activation check required", func(r *forge.BranchRules) {
			r.RequiredChecks = append(r.RequiredChecks, forge.RequiredCheck{Context: verify.ActivationCheckName, AppID: factoryApp})
		}, verify.ReasonActivationRequired},
		{"incomplete", func(r *forge.BranchRules) { r.Complete = false }, verify.ReasonRulesIncomplete},
		{"another required check unpinned", func(r *forge.BranchRules) {
			r.RequiredChecks = append(r.RequiredChecks, forge.RequiredCheck{Context: "ci"}) // PIP-2
		}, verify.ReasonUnpinnedCheck},
		{"integration bypass", func(r *forge.BranchRules) {
			r.Bypass = []forge.BypassEntry{{Kind: forge.BypassKindIntegration, ID: "9"}}
		}, verify.ReasonAgentBypass},
		{"deploy key bypass", func(r *forge.BranchRules) { r.Bypass = []forge.BypassEntry{{Kind: forge.BypassKindDeployKey}} }, verify.ReasonAgentBypass},
		{"team bypass", func(r *forge.BranchRules) { r.Bypass = []forge.BypassEntry{{Kind: forge.BypassKindTeam, ID: "7"}} }, verify.ReasonAgentBypass},
		{"write role bypass", func(r *forge.BranchRules) {
			r.Bypass = []forge.BypassEntry{{Kind: forge.BypassKindRepositoryRole, ID: "4"}}
		}, verify.ReasonAgentBypass},
		{"role with no id", func(r *forge.BranchRules) { r.Bypass = []forge.BypassEntry{{Kind: forge.BypassKindRepositoryRole}} }, verify.ReasonAgentBypass},
		{"unknown kind", func(r *forge.BranchRules) { r.Bypass = []forge.BypassEntry{{Kind: forge.BypassKindUnknown, ID: "1"}} }, verify.ReasonAgentBypass},
		{"app in the classic list", func(r *forge.BranchRules) {
			r.BypassActors = []forge.Actor{{Forge: "github", ID: "1", Kind: forge.ActorApp}}
		}, verify.ReasonAppBypass},
		{"user entry in a ruleset", func(r *forge.BranchRules) { r.Bypass = []forge.BypassEntry{{Kind: forge.BypassKindUser, ID: "31"}} }, verify.ReasonAgentBypass},
		{"user entry with no id", func(r *forge.BranchRules) { r.Bypass = []forge.BypassEntry{{Kind: forge.BypassKindUser}} }, verify.ReasonAgentBypass},
		{"bypass kind this build does not know", func(r *forge.BranchRules) {
			r.Bypass = []forge.BypassEntry{{Kind: forge.BypassKind(99), ID: "1"}} // for example an enterprise actor type
		}, verify.ReasonAgentBypass},
		{"unknown actor in the classic list", func(r *forge.BranchRules) {
			r.BypassActors = []forge.Actor{{Forge: "github", ID: "1", Kind: forge.ActorUnknown}}
		}, verify.ReasonAppBypass},
		{"actor kind this build does not know", func(r *forge.BranchRules) {
			r.BypassActors = []forge.Actor{{Forge: "github", ID: "1", Kind: forge.ActorKind(99)}} // for example an enterprise account
		}, verify.ReasonAppBypass},
		{"bot in the classic list", func(r *forge.BranchRules) {
			r.BypassActors = []forge.Actor{{Forge: "github", ID: "1", Kind: forge.ActorBot}}
		}, verify.ReasonAppBypass},
	}
	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			r := goodRules()
			r.RequiredChecks = slices.Clone(r.RequiredChecks)
			tc.mut(&r)
			d := verify.CheckRules(r, factoryApp)
			if d.Mode != verify.RulesRefused || !slices.Contains(d.Reasons, tc.reason) {
				t.Fatalf("CheckRules = %+v, want refused with %s", d, tc.reason)
			}
		})
	}
	if d := verify.CheckRules(goodRules(), ""); d.Mode != verify.RulesRefused {
		t.Errorf("no factory app ID: %+v, want refused", d)
	}
}

func TestCheckRules_AdminBypassDark(t *testing.T) { // SEC-2, #25
	t.Parallel()
	r := goodRules()
	r.EnforceAdmins = false
	r.Bypass = []forge.BypassEntry{{Kind: forge.BypassKindOrgAdmin}, {Kind: forge.BypassKindRepositoryRole, ID: "5"}}
	d := verify.CheckRules(r, factoryApp)
	if d.Mode != verify.RulesDark || !slices.Contains(d.Reasons, verify.ReasonAdminBypass) || !slices.Contains(d.Reasons, verify.ReasonAdminsNotEnforced) {
		t.Fatalf("CheckRules = %+v, want dark with the human bypass listed", d)
	}
}

func TestCheckRules_BypassUnknownLightsOn(t *testing.T) { // #25
	t.Parallel()
	r := goodRules()
	r.BypassUnknown, r.BypassOther, r.EnforceAdmins = true, true, false
	d := verify.CheckRules(r, factoryApp)
	if d.Mode != verify.RulesLightsOn || !slices.Contains(d.Reasons, verify.ReasonListHidden) {
		t.Fatalf("CheckRules = %+v, want lights-on", d)
	}
	// An unknown list does not excuse a known agent bypass in another ruleset.
	r.Bypass = []forge.BypassEntry{{Kind: forge.BypassKindIntegration, ID: "9"}}
	if d := verify.CheckRules(r, factoryApp); d.Mode != verify.RulesRefused {
		t.Errorf("an unknown list with a known agent bypass: %+v, want refused", d)
	}
}

func TestCheckRules_EmptyRulesRefused(t *testing.T) { // SEC-2
	t.Parallel()
	d := verify.CheckRules(forge.BranchRules{Complete: true}, factoryApp)
	if d.Mode != verify.RulesRefused || !slices.Contains(d.Reasons, verify.ReasonEmptyRules) {
		t.Fatalf("CheckRules(empty) = %+v, want refused", d)
	}
	if d := verify.CheckRules(forge.BranchRules{}, factoryApp); d.Mode != verify.RulesRefused {
		t.Errorf("CheckRules(zero) = %+v, want refused", d)
	}
}

func TestRulesDigest_ChangesWithEveryField(t *testing.T) { // SEC-2
	t.Parallel()
	base := verify.RulesDigest(goodRules())
	for name, mut := range map[string]func(*forge.BranchRules){
		"queue":   func(r *forge.BranchRules) { r.MergeQueueRequired = false },
		"method":  func(r *forge.BranchRules) { r.MergeMethod = forge.MergeMethodSquash },
		"bypass":  func(r *forge.BranchRules) { r.Bypass = []forge.BypassEntry{{Kind: forge.BypassKindTeam, ID: "1"}} },
		"unknown": func(r *forge.BranchRules) { r.BypassUnknown = true },
		"check":   func(r *forge.BranchRules) { r.RequiredChecks = r.RequiredChecks[:1] },
	} {
		r := goodRules()
		r.RequiredChecks = slices.Clone(r.RequiredChecks)
		mut(&r)
		if verify.RulesDigest(r) == base {
			t.Errorf("%s: the digest did not change", name)
		}
	}
}

func TestCheckRules_LightsOnSaysDirectPushNotRuledOut_SEC2(t *testing.T) {
	t.Parallel()
	r := goodRules()
	r.BypassUnknown, r.BypassOther, r.EnforceAdmins = true, true, false
	d := verify.CheckRules(r, factoryApp)
	if d.Mode != verify.RulesLightsOn || len(d.Reasons) < 2 || d.Reasons[0] != verify.ReasonListHidden || d.Reasons[1] != verify.ReasonDirectPushUnverified {
		t.Fatalf("CheckRules = %+v, want lights-on with [list hidden, direct push not ruled out]", d)
	}
}
