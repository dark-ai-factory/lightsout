// Copyright 2026 The Lightsout Authors
// SPDX-License-Identifier: Apache-2.0

package verify

import (
	"crypto/sha256"
	"encoding/hex"
	"slices"
	"strconv"

	"github.com/elliott-davis/lightsout/internal/forge"
)

// ActivationCheckName is the contract-activation check. Requiring it on the default branch would block every product
// pull request on a check only proposals produce.
const ActivationCheckName = "lightsout/contract-activation"

// RulesMode is what the install check decided about the branch rules.
type RulesMode string

// Rules modes.
const (
	// RulesDark means the rules hold, and dark merge is allowed.
	RulesDark RulesMode = "dark"
	// RulesLightsOn means the rules hold only as far as they are known: a ruleset's bypass list was not shown, so
	// every merge needs a lights-on approval (CON-8, #25). It is still a working factory, just not dark.
	RulesLightsOn RulesMode = "lights-on"
	// RulesAdvisory means the rules hold except that lightsout/verify is not required at all, and the install config
	// lists the repository (verify.advisoryRepos). The verdict is informational, the factory never enqueues, and every
	// check says so.
	RulesAdvisory RulesMode = "advisory"
	// RulesRefused means the install is not safe: no pull request verifies, and every merge is blocked (SEC-2).
	RulesRefused RulesMode = "refused"
)

// enqueues says whether the factory may put a pull request in the merge queue under the mode. It is an allowlist, so
// advisory, refused and any mode this build does not know never enqueue: with the check not required, a factory
// pull request would merge on CI alone (SEC-2).
func (m RulesMode) enqueues() bool { return m == RulesDark || m == RulesLightsOn }

// Rules reasons. A reason is a fixed word.
const (
	ReasonEmptyRules           = "empty-rules"
	ReasonEnforcementInactive  = "enforcement-not-active"
	ReasonNoMergeQueue         = "no-merge-queue"
	ReasonMergeMethod          = "merge-method-not-merge"
	ReasonGrouping             = "grouping-not-allgreen"
	ReasonVerifyNotRequired    = "verify-check-not-pinned"
	ReasonVerifyAdvisory       = "verify-check-advisory"
	ReasonActivationRequired   = "activation-check-required"
	ReasonRulesIncomplete      = "rules-incomplete"
	ReasonAgentBypass          = "agent-reachable-bypass"
	ReasonAppBypass            = "app-bypass"
	ReasonListHidden           = "bypass-list-unknown"
	ReasonDirectPushUnverified = "direct-push-not-ruled-out"
	ReasonAdminBypass          = "human-admin-bypass"
	ReasonAdminsNotEnforced    = "admins-not-enforced"
	ReasonUnpinnedCheck        = "required-check-unpinned"
	// ReasonQueueUnreadable and ReasonMergesUnreadable are set by the repository pass, not by CheckRules: the forge
	// could not show the merge queue or the merged pull requests completely, which refuses the install (SEC-2).
	ReasonQueueUnreadable  = "merge-queue-unreadable"
	ReasonMergesUnreadable = "observed-merges-unreadable"
)

// RulesDecision is the install check's verdict on the branch rules.
type RulesDecision struct {
	Mode    RulesMode
	Reasons []string
	// Digest is the digest of the rules as read, the CurrentRevision of the repository row.
	Digest string
}

// RulesDigest is the digest of the rules as the forge reported them, in a canonical encoding.
func RulesDigest(r forge.BranchRules) string {
	w := newDigest("lightsout/verify-rules/v1")
	checks := slices.Clone(r.RequiredChecks)
	slices.SortFunc(checks, func(a, b forge.RequiredCheck) int {
		if a.Context != b.Context {
			if a.Context < b.Context {
				return -1
			}
			return 1
		}
		if a.AppID < b.AppID {
			return -1
		} else if a.AppID > b.AppID {
			return 1
		}
		return 0
	})
	for _, c := range checks {
		w.str(c.Context).str(c.AppID)
	}
	w.str(strconv.FormatBool(r.MergeQueueRequired)).str(r.MergeMethod.String()).str(r.MergeGrouping.String())
	for _, b := range r.Bypass {
		w.str(b.Kind.String()).str(b.ID)
	}
	for _, a := range r.BypassActors {
		w.str(a.Forge).str(a.ID).str(strconv.Itoa(int(a.Kind)))
	}
	w.str(strconv.FormatBool(r.BypassOther)).str(strconv.FormatBool(r.BypassUnknown)).str(strconv.FormatBool(r.EnforceAdmins))
	w.str(r.Enforcement.String()).str(strconv.FormatBool(r.Complete))
	sum := sha256.Sum256(w.b)
	return hex.EncodeToString(sum[:])
}

// CheckRules is the install check (SEC-2, #25). It decides whether the branch rules let the factory's verdict be the
// only way to merge:
//   - Refused: the ruleset is not active, there is no merge queue, the queue's method is not merge or its grouping is
//     not allgreen, the factory's check is not required from the factory's own App, the contract-activation check is
//     required, a required check is not pinned to an App, the rules are not complete, or any bypass entry is reachable by an agent (an App, a bot, a deploy key,
//     a team, a write role, an unknown kind). An empty rule set is refused.
//   - LightsOn: the rules hold and a ruleset's bypass list was not shown, so a bypass cannot be ruled out. The
//     reasons say so: the list is hidden and a direct push that bypasses the merge queue is not ruled out.
//   - Dark: otherwise. Human-only bypass (organization admins, the admin role) and admins not being held to the rules
//     are listed as informational reasons.
func CheckRules(r forge.BranchRules, factoryAppID string) RulesDecision {
	return checkRules(r, factoryAppID, false)
}

// CheckRulesAdvisory is [CheckRules] for a repository the install config lists as advisory (verify.advisoryRepos). The
// one difference: when lightsout/verify is not a required check at all, the rules are not refused for that alone. If
// everything else holds and the bypass list was shown, the mode is [RulesAdvisory]. Every other refusal stays, and a
// hidden bypass list refuses, because advisory is only safe with the auditor's view of who can bypass. A check that is
// required but pinned to another App, or with no App, is still refused.
func CheckRulesAdvisory(r forge.BranchRules, factoryAppID string) RulesDecision {
	return checkRules(r, factoryAppID, true)
}

func checkRules(r forge.BranchRules, factoryAppID string, advisory bool) RulesDecision {
	d := RulesDecision{Digest: RulesDigest(r)}
	var refused, info []string
	if len(r.RequiredChecks) == 0 && !r.MergeQueueRequired && len(r.Bypass) == 0 && len(r.BypassActors) == 0 {
		refused = append(refused, ReasonEmptyRules)
	}
	if r.Enforcement != forge.EnforcementActive {
		refused = append(refused, ReasonEnforcementInactive)
	}
	if !r.MergeQueueRequired {
		refused = append(refused, ReasonNoMergeQueue)
	}
	if r.MergeMethod != forge.MergeMethodMerge {
		refused = append(refused, ReasonMergeMethod)
	}
	if r.MergeGrouping != forge.MergeGroupingAllGreen {
		refused = append(refused, ReasonGrouping)
	}
	gap := advisory && factoryAppID != "" && !slices.ContainsFunc(r.RequiredChecks, func(c forge.RequiredCheck) bool { return c.Context == CheckName })
	if !gap && (factoryAppID == "" || !slices.Contains(r.RequiredChecks, forge.RequiredCheck{Context: CheckName, AppID: factoryAppID})) {
		refused = append(refused, ReasonVerifyNotRequired)
	}
	// A required check with no App is satisfied by a run of any source, including an agent's (PIP-2): the
	// [forge.RequiredCheck] contract says an unpinned check must be rejected.
	if slices.ContainsFunc(r.RequiredChecks, func(c forge.RequiredCheck) bool { return c.AppID == "" }) {
		refused = append(refused, ReasonUnpinnedCheck)
	}
	if slices.ContainsFunc(r.RequiredChecks, func(c forge.RequiredCheck) bool { return c.Context == ActivationCheckName }) {
		refused = append(refused, ReasonActivationRequired)
	}
	if !r.Complete {
		refused = append(refused, ReasonRulesIncomplete)
	}
	if slices.ContainsFunc(r.Bypass, forge.BypassEntry.AgentReachable) {
		refused = append(refused, ReasonAgentBypass)
	}
	// Only an individual user is a human in the classic list: an App, a bot, and any kind this build does not know (an
	// enterprise account, a kind a later adapter adds) fails closed.
	if slices.ContainsFunc(r.BypassActors, func(a forge.Actor) bool { return a.Kind != forge.ActorUser }) {
		refused = append(refused, ReasonAppBypass)
	}
	if len(refused) > 0 {
		if gap {
			refused = append(refused, ReasonVerifyNotRequired)
		}
		d.Mode, d.Reasons = RulesRefused, refused
		return d
	}
	if gap && r.BypassUnknown {
		d.Mode, d.Reasons = RulesRefused, []string{ReasonVerifyNotRequired, ReasonListHidden}
		return d
	}
	if slices.ContainsFunc(r.Bypass, func(b forge.BypassEntry) bool { return !b.AgentReachable() }) {
		info = append(info, ReasonAdminBypass)
	}
	if !r.EnforceAdmins && !r.BypassUnknown {
		info = append(info, ReasonAdminsNotEnforced)
	}
	if gap {
		d.Mode, d.Reasons = RulesAdvisory, append([]string{ReasonVerifyAdvisory}, info...)
		return d
	}
	if r.BypassUnknown {
		d.Mode, d.Reasons = RulesLightsOn, append([]string{ReasonListHidden, ReasonDirectPushUnverified}, info...)
		return d
	}
	d.Mode, d.Reasons = RulesDark, info
	return d
}
