// Copyright 2026 The Lightsout Authors
// SPDX-License-Identifier: Apache-2.0

package specplan

import (
	"fmt"
	"regexp"
	"strconv"
	"strings"
)

var (
	switchIDRe  = regexp.MustCompile(`^[a-z][a-z0-9]*(-[a-z0-9]+)*$`)
	issueKeyRe  = regexp.MustCompile(`^issue-\d+$`)
	switchIDMin = 3
	switchIDMax = 64
)

// ValidateSwitchID checks a feature switch key (FLG-1): flagd-friendly lower-case words joined by single hyphens,
// 3 to 64 bytes. The "issue-<n>" form is the key of an unflagged task or fix and is never a switch.
func ValidateSwitchID(id string) error {
	if len(id) < switchIDMin || len(id) > switchIDMax || !switchIDRe.MatchString(id) {
		return bad("switch", "must be 3 to 64 bytes of lower-case words joined by hyphens")
	}
	if issueKeyRe.MatchString(id) {
		return bad("switch", "the issue-<n> form is reserved for unflagged work")
	}
	return nil
}

// TakenBy reports whether id equals one of the existing keys, ignoring case as folded by Unicode (so the Kelvin sign
// matches "k"): a forge or a flag system may compare keys that way (FLG-1).
func TakenBy(id string, existing []string) bool {
	for _, e := range existing {
		if strings.EqualFold(id, e) {
			return true
		}
	}
	return false
}

// IssueKey is the key of the unflagged work of issue n.
func IssueKey(n int) string { return "issue-" + strconv.Itoa(n) }

// BranchName is the branch a coder works on for one pull request of the plan: "lightsout/<key>/pr/<prID>". It is in
// a namespace of its own, so no pull request ID can name a spec ref (INT-5, SEC-3).
func BranchName(key, prID string) string { return "lightsout/" + key + "/pr/" + prID }

// SpecRef is the ref the spec of one plan revision is committed under. It uses the whole revision, so each revision
// has a ref of its own that no other revision can share and a retry never moves another revision's. The shape is
// "lightsout/<key>/spec/<revision>", apart from the "pr/" namespace of [BranchName].
func SpecRef(key, planRevision string) string {
	return fmt.Sprintf("lightsout/%s/spec/%s", key, planRevision)
}
