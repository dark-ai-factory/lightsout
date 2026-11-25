// Copyright 2026 The Lightsout Authors
// SPDX-License-Identifier: Apache-2.0

package specplan

import "regexp"

// Bounds of the scenarios of a feature.
const (
	MaxScenarios     = 32
	maxScenarioTitle = 200
	maxStepLines     = 8
	maxStepBytes     = 500
)

var scenarioID = regexp.MustCompile(`^[a-z][a-z0-9-]{0,31}$`)

// Scenario is one QE scenario in the given/when/then form. It has no layer: QE picks the layer when it binds the
// scenario to a holdout (INT-21).
type Scenario struct {
	ID    string   `json:"id"`
	Title string   `json:"title"`
	Given []string `json:"given"`
	When  []string `json:"when"`
	Then  []string `json:"then"`
}

// ValidateScenarios checks the scenarios of a feature. The error wraps [ErrInvalid] and never echoes text. An ID
// matches what holdout.Binding.ScenarioID accepts.
func ValidateScenarios(sc []Scenario) error {
	if len(sc) < 1 || len(sc) > MaxScenarios {
		return bad("scenarios", "want 1 to 32 scenarios")
	}
	seen := make(map[string]bool, len(sc))
	for i := range sc {
		s := &sc[i]
		if !scenarioID.MatchString(s.ID) || seen[s.ID] {
			return bad("scenarios.id", "must be unique and match [a-z][a-z0-9-]{0,31}")
		}
		seen[s.ID] = true
		if !validLine(s.Title, maxScenarioTitle) {
			return bad("scenarios.title", "must be one printable line of 1 to 200 bytes")
		}
		for _, part := range []struct {
			name  string
			lines []string
		}{{"scenarios.given", s.Given}, {"scenarios.when", s.When}, {"scenarios.then", s.Then}} {
			if len(part.lines) < 1 || len(part.lines) > maxStepLines {
				return bad(part.name, "want 1 to 8 lines")
			}
			for _, l := range part.lines {
				if !validLine(l, maxStepBytes) {
					return bad(part.name, "a line must be printable text of 1 to 500 bytes")
				}
			}
		}
	}
	return nil
}

// ValidScenarioID reports whether id is a scenario ID.
func ValidScenarioID(id string) bool { return scenarioID.MatchString(id) }
