// Copyright 2026 The Lightsout Authors
// SPDX-License-Identifier: Apache-2.0

package github

import (
	"context"
	"errors"
	"fmt"
	"net/url"
	"slices"
	"strconv"
	"strings"

	"github.com/elliott-davis/lightsout/internal/forge"
)

// knownRuleType reports the ruleset rule types this adapter has looked at. A rule of any other type means the rules
// were not all understood, and BranchRules is then not Complete. The ones that matter to the factory are
// required_status_checks and merge_queue.
func knownRuleType(t string) bool {
	switch t {
	case "creation", "update", "deletion", "required_linear_history", "merge_queue", "required_deployments",
		"required_signatures", "pull_request", "required_status_checks", "non_fast_forward", "commit_message_pattern",
		"commit_author_email_pattern", "committer_email_pattern", "branch_name_pattern", "tag_name_pattern",
		"file_path_restriction", "max_file_path_length", "file_extension_restriction", "max_file_size", "workflows",
		"code_scanning", "copilot_code_review":
		return true
	}
	return false
}

type branchRuleDTO struct {
	Type       string `json:"type"`
	RulesetID  int64  `json:"ruleset_id"`
	Parameters struct {
		MergeMethod          string `json:"merge_method"`
		GroupingStrategy     string `json:"grouping_strategy"`
		RequiredStatusChecks []struct {
			Context       string `json:"context"`
			IntegrationID *int64 `json:"integration_id"`
		} `json:"required_status_checks"`
	} `json:"parameters"`
}

type rulesetDTO struct {
	ID          int64  `json:"id"`
	Enforcement string `json:"enforcement"`
	// BypassActors is a pointer: GitHub returns the list only to a caller that may write the ruleset, so with a
	// read token the key is absent, which is not the same as an empty list.
	BypassActors *[]struct {
		ActorType string `json:"actor_type"`
		ActorID   *int64 `json:"actor_id"`
	} `json:"bypass_actors"`
}

type protectionDTO struct {
	RequiredStatusChecks *struct {
		Contexts []string `json:"contexts"`
		Checks   []struct {
			Context string `json:"context"`
			AppID   *int64 `json:"app_id"`
		} `json:"checks"`
	} `json:"required_status_checks"`
	EnforceAdmins *struct {
		Enabled bool `json:"enabled"`
	} `json:"enforce_admins"`
	RequiredPullRequestReviews *struct {
		Bypass *struct {
			Users []userDTO `json:"users"`
			Teams []struct {
				ID int64 `json:"id"`
			} `json:"teams"`
			Apps []struct {
				ID int64 `json:"id"`
			} `json:"apps"`
		} `json:"bypass_pull_request_allowances"`
	} `json:"required_pull_request_reviews"`
}

// BranchRules implements [forge.RulesReader] from the repository's rulesets (including organization rulesets that
// apply) and the classic branch protection, merged. Reading rulesets and protection needs the Administration
// read permission. An unknown branch is ErrNotFound. A branch with no rules is an empty, Complete set, and the
// consumer must treat that as a failing install (WI-08, WI-18). Complete is false when a rule type was not
// understood, because the adapter must not claim a rule set it only partly mapped.
//
// A ruleset's bypass list never holds individual users (its actor types are roles, teams, apps, deploy keys and
// organization admins), so any entry sets BypassOther. EnforceAdmins is true only when no ruleset lets
// organization admins or repository roles bypass and classic protection (if any) includes administrators.
func (c *Client) BranchRules(ctx context.Context, repo forge.RepoID, branch string) (forge.BranchRules, error) {
	return c.branchRules(ctx, repo, branch, c)
}

// branchRules is BranchRules with the ruleset read (and only that read) sent through rulesets, which may be a
// client with another token: the ruleset-auditor's, which alone may see a bypass list (#25).
func (c *Client) branchRules(ctx context.Context, repo forge.RepoID, branch string, rulesets *Client) (forge.BranchRules, error) {
	rp, err := repoPath(repo)
	if err != nil {
		return forge.BranchRules{}, err
	}
	branch = strings.TrimPrefix(branch, "refs/heads/")
	bpath, err := refPath(branch)
	if err != nil {
		return forge.BranchRules{}, err
	}
	if _, err = c.get(ctx, "get branch", rp+"/branches/"+bpath, nil, &struct{}{}); err != nil {
		return forge.BranchRules{}, err
	}
	rules, err := listArray[branchRuleDTO](ctx, c, "list branch rules", rp+"/rules/branches/"+bpath, nil)
	if err != nil {
		return forge.BranchRules{}, err
	}
	out := forge.BranchRules{Complete: true, EnforceAdmins: true}
	seenChecks := map[forge.RequiredCheck]bool{}
	queueSeen := false
	addCheck := func(rc forge.RequiredCheck) {
		if !seenChecks[rc] {
			seenChecks[rc] = true
			out.RequiredChecks = append(out.RequiredChecks, rc)
		}
	}
	rulesetKeys := map[string]rulesetKey{}
	for i := range rules {
		r := &rules[i]
		if !knownRuleType(r.Type) {
			out.Complete = false
		}
		switch r.Type {
		case "merge_queue":
			out.MergeQueueRequired = true
			applyQueueRule(&out, &queueSeen, r)
		case "required_status_checks":
			for _, sc := range r.Parameters.RequiredStatusChecks {
				rc := forge.RequiredCheck{Context: sc.Context}
				if sc.IntegrationID != nil && *sc.IntegrationID > 0 {
					rc.AppID = strconv.FormatInt(*sc.IntegrationID, 10)
				}
				addCheck(rc)
			}
		}
		if r.RulesetID <= 0 {
			out.Complete = false
			continue
		}
		rulesetKeys[strconv.FormatInt(r.RulesetID, 10)] = rulesetKey{r.RulesetID}
	}
	ids := make([]string, 0, len(rulesetKeys))
	for id := range rulesetKeys {
		ids = append(ids, id)
	}
	slices.Sort(ids)
	for _, id := range ids {
		if err := rulesets.applyRuleset(ctx, rp, rulesetKeys[id], &out); err != nil {
			return forge.BranchRules{}, err
		}
	}
	if err := c.applyProtection(ctx, rp, bpath, addCheck, &out); err != nil {
		return forge.BranchRules{}, err
	}
	out.Bypass = normalizeBypass(out.Bypass)
	if out.Enforcement == forge.EnforcementUnknown {
		out.EnforceAdmins = false // no rule source held admins to anything
	}
	return out, nil
}

type rulesetKey struct{ id int64 }

// enforcementRank orders enforcement from weakest to strongest.
func enforcementRank(e forge.RuleEnforcement) int {
	switch e {
	case forge.EnforcementDisabled:
		return 1
	case forge.EnforcementEvaluate:
		return 2
	case forge.EnforcementActive:
		return 3
	case forge.EnforcementUnknown:
		return 0
	}
	return 0
}

// mergeEnforcement combines the enforcement of two rule sources into the weakest of them, so the result does not
// depend on the order the sources are read: the branch counts as enforced only if every source is.
func mergeEnforcement(have, got forge.RuleEnforcement) forge.RuleEnforcement {
	if have == forge.EnforcementUnknown || enforcementRank(got) < enforcementRank(have) {
		return got
	}
	return have
}

// applyRuleset reads one ruleset's enforcement and bypass list into out. It reads through the repository route with
// includes_parents, which needs only repository permission and also serves organization rulesets that apply. A
// failed read of a ruleset the rules named is never "unknown branch": it is ErrIncomplete. The branch rules route
// returns only enforced rules, so any other enforcement makes the answer weaker (the weakest source wins).
func (c *Client) applyRuleset(ctx context.Context, rp string, k rulesetKey, out *forge.BranchRules) error {
	var rs rulesetDTO
	_, err := c.get(ctx, "get ruleset", rp+"/rulesets/"+strconv.FormatInt(k.id, 10), url.Values{"includes_parents": {"true"}}, &rs)
	if isNotFound(err) {
		return fmt.Errorf("github: ruleset %d named by the branch rules cannot be read: %w", k.id, forge.ErrIncomplete)
	}
	if err != nil {
		return err
	}
	if rs.ID != k.id {
		return fmt.Errorf("github: ruleset %d: the answer is for ruleset %d: %w", k.id, rs.ID, forge.ErrIncomplete)
	}
	switch rs.Enforcement {
	case "active":
		out.Enforcement = mergeEnforcement(out.Enforcement, forge.EnforcementActive)
	case "evaluate":
		out.Enforcement = mergeEnforcement(out.Enforcement, forge.EnforcementEvaluate)
	case "disabled":
		out.Enforcement = mergeEnforcement(out.Enforcement, forge.EnforcementDisabled)
	default:
		out.Complete = false
	}
	if rs.BypassActors == nil {
		// Not shown to this token: assume the worst. The consumer decides what an unknown list means (#25).
		out.BypassUnknown, out.BypassOther, out.EnforceAdmins = true, true, false
		return nil
	}
	for _, b := range *rs.BypassActors {
		out.BypassOther = true
		e := forge.BypassEntry{Kind: bypassKindOf(b.ActorType)}
		if b.ActorID != nil {
			e.ID = strconv.FormatInt(*b.ActorID, 10)
		}
		out.Bypass = append(out.Bypass, e)
		if !bypassTypeExcludesAdmins(b.ActorType) {
			out.EnforceAdmins = false
		}
	}
	return nil
}

// applyProtection merges classic branch protection. Only a 404 whose message is exactly "Branch not protected" adds
// nothing. A 403 (no Administration read) is an error, never an answer from rulesets alone.
func (c *Client) applyProtection(ctx context.Context, rp, bpath string, addCheck func(forge.RequiredCheck), out *forge.BranchRules) error {
	var p protectionDTO
	_, err := c.get(ctx, "get branch protection", rp+"/branches/"+bpath+"/protection", nil, &p)
	if nf, ok := errors.AsType[*notFoundError](err); ok && nf.Message == "Branch not protected" {
		return nil
	}
	if isNotFound(err) {
		// Any other 404 (a missing repository, a route the token cannot see) does not say "not protected".
		return fmt.Errorf("github: branch protection cannot be read: %w", forge.ErrIncomplete)
	}
	if err != nil {
		return err
	}
	out.Enforcement = mergeEnforcement(out.Enforcement, forge.EnforcementActive)
	if p.EnforceAdmins == nil || !p.EnforceAdmins.Enabled {
		out.EnforceAdmins = false
		out.Bypass = append(out.Bypass, forge.BypassEntry{Kind: forge.BypassKindOrgAdmin})
	}
	if sc := p.RequiredStatusChecks; sc != nil {
		pinned := map[string]bool{}
		for _, ch := range sc.Checks {
			rc := forge.RequiredCheck{Context: ch.Context}
			if ch.AppID != nil && *ch.AppID > 0 {
				rc.AppID = strconv.FormatInt(*ch.AppID, 10)
			}
			pinned[ch.Context] = true
			addCheck(rc)
		}
		for _, ctxName := range sc.Contexts {
			if !pinned[ctxName] {
				addCheck(forge.RequiredCheck{Context: ctxName})
			}
		}
	}
	if pr := p.RequiredPullRequestReviews; pr != nil && pr.Bypass != nil {
		for i := range pr.Bypass.Users {
			out.BypassActors = append(out.BypassActors, pr.Bypass.Users[i].actor())
			out.Bypass = append(out.Bypass, forge.BypassEntry{Kind: forge.BypassKindUser, ID: strconv.FormatInt(pr.Bypass.Users[i].ID, 10)})
		}
		for _, t := range pr.Bypass.Teams {
			out.Bypass = append(out.Bypass, forge.BypassEntry{Kind: forge.BypassKindTeam, ID: strconv.FormatInt(t.ID, 10)})
		}
		for _, a := range pr.Bypass.Apps {
			out.Bypass = append(out.Bypass, forge.BypassEntry{Kind: forge.BypassKindIntegration, ID: strconv.FormatInt(a.ID, 10)})
		}
		if len(pr.Bypass.Teams) > 0 || len(pr.Bypass.Apps) > 0 {
			out.BypassOther = true
		}
	}
	return nil
}

// bypassTypeExcludesAdmins lists the bypass actor types that are known not to let an administrator bypass: an App
// and a deploy key. Every other type (OrganizationAdmin, RepositoryRole, EnterpriseOwner, Team, which may hold
// administrators, and any type this adapter has not seen) clears EnforceAdmins.
func bypassTypeExcludesAdmins(t string) bool { return t == "Integration" || t == "DeployKey" }

func mergeMethodOf(v string) forge.MergeMethod {
	switch v {
	case "MERGE":
		return forge.MergeMethodMerge
	case "SQUASH":
		return forge.MergeMethodSquash
	case "REBASE":
		return forge.MergeMethodRebase
	}
	return forge.MergeMethodUnknown
}

func mergeGroupingOf(v string) forge.MergeGrouping {
	switch v {
	case "ALLGREEN":
		return forge.MergeGroupingAllGreen
	case "HEADGREEN":
		return forge.MergeGroupingHeadGreen
	}
	return forge.MergeGroupingUnknown
}

// bypassKindOf maps a ruleset bypass actor_type. A type this adapter has not seen is unknown.
func bypassKindOf(t string) forge.BypassKind {
	switch t {
	case "OrganizationAdmin":
		return forge.BypassKindOrgAdmin
	case "RepositoryRole":
		return forge.BypassKindRepositoryRole
	case "Team":
		return forge.BypassKindTeam
	case "Integration":
		return forge.BypassKindIntegration
	case "DeployKey":
		return forge.BypassKindDeployKey
	}
	return forge.BypassKindUnknown
}

// normalizeBypass sorts the entries and removes duplicates.
func normalizeBypass(in []forge.BypassEntry) []forge.BypassEntry {
	if len(in) == 0 {
		return nil
	}
	slices.SortFunc(in, func(a, b forge.BypassEntry) int {
		if a.Kind != b.Kind {
			return int(a.Kind) - int(b.Kind)
		}
		return strings.Compare(a.ID, b.ID)
	})
	return slices.Compact(in)
}

// applyQueueRule reads one merge_queue rule's merge method and grouping into out. A value that is unknown or absent,
// or that disagrees with an earlier merge_queue rule, leaves the answer not Complete.
func applyQueueRule(out *forge.BranchRules, seen *bool, r *branchRuleDTO) {
	mm, gs := mergeMethodOf(r.Parameters.MergeMethod), mergeGroupingOf(r.Parameters.GroupingStrategy)
	switch {
	case mm == forge.MergeMethodUnknown || gs == forge.MergeGroupingUnknown:
		out.Complete = false
	case *seen && (mm != out.MergeMethod || gs != out.MergeGrouping):
		out.Complete = false
	}
	if !*seen {
		out.MergeMethod, out.MergeGrouping = mm, gs
	}
	*seen = true
}
