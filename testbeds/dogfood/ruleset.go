// Copyright 2026 The Lightsout Authors
// SPDX-License-Identifier: Apache-2.0

package dogfood

import (
	"encoding/json"
	"fmt"
)

// ActionsAppID is the integration ID of GitHub Actions, which produces the repository's CI checks.
const ActionsAppID = 15368

// RequiredJobs are the CI jobs the ruleset requires, in the order of .github/workflows/ci.yml. vuln is left out: it
// needs the network, and a new CVE would block every merge. lightsout/verify is deliberately absent: it is advisory
// until the owner says otherwise.
func RequiredJobs() []string { return []string{"lint", "test", "postgres", "actionlint", "dco"} }

// RulesetBody is the request body that creates the merge-queue ruleset for main. The bypass actor is the repository
// admin role (actor_id 5), which is a human role; it is what the owner's own enqueue uses.
func RulesetBody() ([]byte, error) {
	checks := make([]map[string]any, len(RequiredJobs()))
	for i, j := range RequiredJobs() {
		checks[i] = map[string]any{"context": j, "integration_id": ActionsAppID}
	}
	body := map[string]any{
		"name":        RulesetName,
		"target":      "branch",
		"enforcement": "active",
		"conditions":  map[string]any{"ref_name": map[string]any{"include": []string{"refs/heads/main"}, "exclude": []string{}}},
		"bypass_actors": []map[string]any{
			{"actor_id": 5, "actor_type": "RepositoryRole", "bypass_mode": "always"},
		},
		"rules": []map[string]any{
			{"type": "merge_queue", "parameters": map[string]any{
				"merge_method":                      "MERGE",
				"grouping_strategy":                 "ALLGREEN",
				"max_entries_to_build":              5,
				"min_entries_to_merge":              1,
				"max_entries_to_merge":              5,
				"min_entries_to_merge_wait_minutes": 0,
				"check_response_timeout_minutes":    60,
			}},
			{"type": "required_status_checks", "parameters": map[string]any{
				"strict_required_status_checks_policy": false,
				"required_status_checks":               checks,
			}},
		},
	}
	out, err := json.Marshal(body)
	if err != nil {
		return nil, fmt.Errorf("encode ruleset: %w", err)
	}
	return out, nil
}
