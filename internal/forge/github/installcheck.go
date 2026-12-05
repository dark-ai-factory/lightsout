// Copyright 2026 The Lightsout Authors
// SPDX-License-Identifier: Apache-2.0

package github

import (
	"fmt"
	"slices"
	"strconv"
	"strings"
)

// Webhook event names the factory reads or needs.
const (
	eventMergeGroup  = "merge_group"
	eventPullRequest = "pull_request"
)

// InstallationNeeds is what the factory needs of its App's installation: the permissions at their lowest sufficient
// level, and the webhook events the App must subscribe to.
type InstallationNeeds struct {
	Permissions map[string]string
	Events      []string
}

// FactoryNeeds is what the factory needs of its installation today. The permissions are the union of the token sets
// it mints ([ReadPermissions], [WritePermissions] and [LabelPermissions]), at the highest level any of them asks
// for, plus merge_queues:read. The merge_group event subscription needs merge_queues read. The write level of
// [QueuePermissions] joins the union when WI-19a wires Enqueue, as [PushPermissions] will for WI-12ha.
//
// The events are sorted, and each is here for a reason:
//   - branch_protection_configuration, branch_protection_rule and repository_ruleset: the rules the verdict depends
//     on change under the factory, and github.md requires these events to see it.
//   - check_run: wakes a pending verdict when CI finishes.
//   - issue_comment: halt and resume commands arrive as comments (SEC-6).
//   - merge_group: the queue's candidates.
//   - pull_request: wakes verify.
func FactoryNeeds() InstallationNeeds {
	perms := map[string]string{}
	for _, set := range []map[string]string{ReadPermissions(), WritePermissions(), LabelPermissions(), {"merge_queues": levelRead}} {
		for name, level := range set {
			if levelRank(level) > levelRank(perms[name]) {
				perms[name] = level
			}
		}
	}
	return InstallationNeeds{
		Permissions: perms,
		Events: []string{
			"branch_protection_configuration", "branch_protection_rule", "check_run", "issue_comment", eventMergeGroup,
			eventPullRequest, "repository_ruleset",
		},
	}
}

// The kinds of [InstallationProblem], in the order they sort.
const (
	ProblemEventMissing          = "event-missing"
	ProblemInstallationSuspended = "installation-suspended"
	ProblemPermissionMissing     = "permission-missing"
	ProblemPermissionTooHigh     = "permission-too-high"
	ProblemPermissionTooLow      = "permission-too-low"
)

// InstallationProblem is one way an installation falls short of what the factory needs. Name is always the
// factory's own string (a permission or event it knows). Have is read, write, admin, "" (not granted) or "unknown";
// a level the answer spelled any other way is never echoed.
type InstallationProblem struct {
	Kind, Name, Have, Want string
}

// OwnerAction is the fixed sentence that tells the owner what to do about the problem. It holds only the factory's
// own strings.
func (p InstallationProblem) OwnerAction() string {
	switch p.Kind {
	case ProblemPermissionMissing, ProblemPermissionTooLow:
		return fmt.Sprintf("grant the factory App %s: %s and accept the pending permission request on the installation", p.Name, p.Want)
	case ProblemEventMissing:
		return fmt.Sprintf("subscribe the factory App to %s and accept the pending permission request on the installation", p.Name)
	case ProblemPermissionTooHigh:
		return fmt.Sprintf("lower the factory App's %s permission to %s", p.Name, orNone(p.Want))
	case ProblemInstallationSuspended:
		return "unsuspend the factory App's installation"
	}
	return "fix the factory App's installation"
}

func (p InstallationProblem) String() string {
	return fmt.Sprintf("%s %s (has %s, needs %s): %s", p.Kind, p.Name, orNone(p.Have), orNone(p.Want), p.OwnerAction())
}

// orNone names an empty level.
func orNone(level string) string {
	if level == "" {
		return "none"
	}
	return level
}

// InstallationError says an installation does not grant what the factory needs.
type InstallationError struct {
	InstallationID int64
	// Problems are sorted by kind, then name.
	Problems []InstallationProblem
}

func (e *InstallationError) Error() string {
	items := make([]string, len(e.Problems))
	for i, p := range e.Problems {
		items[i] = p.String()
	}
	return "github installation " + strconv.FormatInt(e.InstallationID, 10) + " does not grant what the factory needs: " + strings.Join(items, "; ")
}

// tooHighWatched are the permissions the check refuses above what the factory needs: each one could write code or
// workflows or change the rules the verdict stands on (SEC-3). A permission the factory does not need at all is at
// level 0, so any grant of it is too high.
var tooHighWatched = []string{permAdministration, permContents, "workflows"}

// knownLevel is the level named as the factory knows it, or "unknown".
func knownLevel(level string) string {
	if levelRank(level) == 0 {
		return "unknown"
	}
	return level
}

// CheckInstallation compares an installation with what the factory needs and returns an *[InstallationError] naming
// every shortfall, or nil. It checks that the grants and subscriptions are in place. It does not show that the
// forge delivers the events.
//
// The too-high rule is scoped to the union of the token sets: contents:write, for one, becomes allowed when the push
// token is wired and joins the needs.
func CheckInstallation(inst Installation, needs InstallationNeeds) error {
	var problems []InstallationProblem
	if inst.SuspendedAt != "" {
		problems = append(problems, InstallationProblem{Kind: ProblemInstallationSuspended, Name: "installation"})
	}
	for name, want := range needs.Permissions {
		have, granted := inst.Permissions[name]
		switch {
		case !granted || have == "":
			problems = append(problems, InstallationProblem{Kind: ProblemPermissionMissing, Name: name, Want: want})
		case levelRank(have) < levelRank(want):
			problems = append(problems, InstallationProblem{Kind: ProblemPermissionTooLow, Name: name, Have: knownLevel(have), Want: want})
		}
	}
	for _, name := range tooHighWatched {
		have, want := inst.Permissions[name], needs.Permissions[name]
		// A level the factory does not recognize on a permission it does not need is refused, not read as none.
		if (want == "" && have != "") || levelRank(have) > levelRank(want) {
			problems = append(problems, InstallationProblem{Kind: ProblemPermissionTooHigh, Name: name, Have: knownLevel(have), Want: want})
		}
	}
	for _, ev := range needs.Events {
		if !slices.Contains(inst.Events, ev) {
			problems = append(problems, InstallationProblem{Kind: ProblemEventMissing, Name: ev})
		}
	}
	if len(problems) == 0 {
		return nil
	}
	slices.SortFunc(problems, func(a, b InstallationProblem) int {
		return strings.Compare(a.Kind+"\x00"+a.Name, b.Kind+"\x00"+b.Name)
	})
	return &InstallationError{InstallationID: inst.ID, Problems: problems}
}
