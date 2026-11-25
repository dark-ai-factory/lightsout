// Copyright 2026 The Lightsout Authors
// SPDX-License-Identifier: Apache-2.0

package specplan

import (
	"regexp"

	"github.com/elliott-davis/lightsout/internal/pathglob"
)

// Bounds of a plan.
const (
	MaxPRs            = 64
	MaxSpecItems      = 128
	MaxCrossContracts = 32
	maxTitle          = 200
	maxSpecText       = 4096
	maxJustification  = 2048
	maxEstimate       = int64(1e15)
	maxScenarioIDs    = MaxScenarios
)

var (
	tokenID       = regexp.MustCompile(`^[a-z0-9][a-z0-9-]{0,31}$`)
	scenarioRevRe = regexp.MustCompile(`^[0-9a-f]{64}$`)
)

// Validate checks a plan and fails closed with an [*Error] that wraps [ErrInvalid]. The error names the field and never
// echoes a value (SEC-1).
func Validate(p *Plan) error {
	if p == nil {
		return bad("plan", "missing")
	}
	switch p.Kind {
	case KindFeature, KindTask, KindFix:
	default:
		return bad("kind", "unknown kind")
	}
	if p.Issue < 1 {
		return bad("issue", "must be at least 1")
	}
	if err := validateKey(p); err != nil {
		return err
	}
	if err := validateEstimate(p.Estimate); err != nil {
		return err
	}
	ids, err := validateSpec(p)
	if err != nil {
		return err
	}
	if err := validatePRs(p, ids); err != nil {
		return err
	}
	if p.Complete {
		return validateComplete(p)
	}
	return nil
}

func validateKey(p *Plan) error {
	if p.Kind != KindFeature {
		if p.Key != IssueKey(p.Issue) {
			return bad("key", "an unflagged plan is keyed by its issue")
		}
		if p.ScenarioRevision != "" || len(p.ScenarioIDs) != 0 {
			return bad("scenarios", "only a feature has scenarios")
		}
		return nil
	}
	if err := ValidateSwitchID(p.Key); err != nil {
		return err
	}
	if !scenarioRevRe.MatchString(p.ScenarioRevision) {
		return bad("scenario_revision", "must be 64 lower-case hex digits")
	}
	if len(p.ScenarioIDs) < 1 || len(p.ScenarioIDs) > maxScenarioIDs {
		return bad("scenario_ids", "want 1 to 32 scenario IDs")
	}
	seen := map[string]bool{}
	for _, id := range p.ScenarioIDs {
		if !scenarioID.MatchString(id) || seen[id] {
			return bad("scenario_ids", "an ID is invalid or repeated")
		}
		seen[id] = true
	}
	return nil
}

func validateEstimate(e Estimate) error {
	for _, v := range []int64{e.Tokens, e.GPUSeconds, e.CIMinutes} {
		if v < 0 || v > maxEstimate {
			return bad("estimate", "each value must be between 0 and 1e15")
		}
	}
	if e.Tokens == 0 && e.GPUSeconds == 0 && e.CIMinutes == 0 {
		return bad("estimate", "a plan must estimate its cost")
	}
	return nil
}

// validateSpec checks the spec items and returns their IDs.
func validateSpec(p *Plan) (map[string]bool, error) {
	if len(p.Spec) < 1 || len(p.Spec) > MaxSpecItems {
		return nil, bad("spec", "want 1 to 128 items")
	}
	scen := map[string]bool{}
	for _, id := range p.ScenarioIDs {
		scen[id] = true
	}
	ids := make(map[string]bool, len(p.Spec))
	for _, it := range p.Spec {
		if !tokenID.MatchString(it.ID) || ids[it.ID] {
			return nil, bad("spec.id", "must be unique and match [a-z0-9][a-z0-9-]{0,31}")
		}
		ids[it.ID] = true
		if !validText(it.Text, maxSpecText) {
			return nil, bad("spec.text", "must be printable text of 1 to 4096 bytes")
		}
		if p.Kind != KindFeature && len(it.Scenarios) != 0 {
			return nil, bad("spec.scenarios", "only a feature has scenarios")
		}
		seen := map[string]bool{}
		for _, s := range it.Scenarios {
			if !scen[s] || seen[s] {
				return nil, bad("spec.scenarios", "must be distinct scenarios of the approved set")
			}
			seen[s] = true
		}
	}
	return ids, nil
}

func validatePRs(p *Plan, specIDs map[string]bool) error {
	if len(p.PRs) < 1 || len(p.PRs) > MaxPRs {
		return bad("prs", "want 1 to 64 pull requests")
	}
	byID := make(map[string]*PR, len(p.PRs))
	for i := range p.PRs {
		r := &p.PRs[i]
		if !tokenID.MatchString(r.ID) || byID[r.ID] != nil {
			return bad("prs.id", "must be unique and match [a-z0-9][a-z0-9-]{0,31}")
		}
		byID[r.ID] = r
	}
	for i := range p.PRs {
		if err := validatePR(p, &p.PRs[i], byID, specIDs); err != nil {
			return err
		}
	}
	if err := checkAcyclic(p); err != nil {
		return err
	}
	return validateSwitchPR(p, byID)
}

func validatePR(p *Plan, r *PR, byID map[string]*PR, specIDs map[string]bool) error {
	if !validLine(r.Title, maxTitle) {
		return bad("prs.title", "must be one printable line of 1 to 200 bytes")
	}
	seen := map[string]bool{}
	for _, d := range r.DependsOn {
		if d == r.ID || byID[d] == nil || seen[d] {
			return bad("prs.depends_on", "must name other pull requests of the plan, once each")
		}
		seen[d] = true
	}
	if len(r.SpecItems) < 1 {
		return bad("prs.spec_items", "a pull request cites at least one spec item")
	}
	seen = map[string]bool{}
	for _, s := range r.SpecItems {
		if !specIDs[s] || seen[s] {
			return bad("prs.spec_items", "must cite existing spec items, once each")
		}
		seen[s] = true
	}
	if len(r.CrossContracts) > MaxCrossContracts {
		return bad("prs.cross_contracts", "at most 32")
	}
	for _, c := range r.CrossContracts {
		if pathglob.ValidatePath(c) != nil {
			return bad("prs.cross_contracts", "an invalid path")
		}
	}
	if len(r.BudgetJustification) > maxJustification {
		return bad("prs.budget_justification", "at most 2048 bytes")
	}
	if p.Kind != KindFeature && r.AddsSwitch {
		return bad("prs.adds_switch", "only a feature adds a switch")
	}
	if r.NonSwitchable != nil {
		if err := r.NonSwitchable.declaration("plan", 1).Validate(); err != nil {
			return &Error{Field: "prs.non_switchable", Reason: "the declaration is invalid", Cause: err}
		}
	}
	return nil
}

// checkAcyclic fails when the dependency graph has a cycle.
func checkAcyclic(p *Plan) error {
	indeg := make(map[string]int, len(p.PRs))
	users := make(map[string][]string, len(p.PRs))
	for i := range p.PRs {
		r := &p.PRs[i]
		indeg[r.ID] = len(r.DependsOn)
		for _, d := range r.DependsOn {
			users[d] = append(users[d], r.ID)
		}
	}
	var queue []string
	for id, n := range indeg {
		if n == 0 {
			queue = append(queue, id)
		}
	}
	done := 0
	for len(queue) > 0 {
		id := queue[0]
		queue = queue[1:]
		done++
		for _, u := range users[id] {
			indeg[u]--
			if indeg[u] == 0 {
				queue = append(queue, u)
			}
		}
	}
	if done != len(p.PRs) {
		return bad("prs.depends_on", "the dependencies form a cycle")
	}
	return nil
}

// validateSwitchPR checks INT-14: exactly one pull request adds the switch, it comes first, and the others build on it.
func validateSwitchPR(p *Plan, byID map[string]*PR) error {
	if p.Kind != KindFeature {
		return nil
	}
	var first *PR
	for i := range p.PRs {
		if !p.PRs[i].AddsSwitch {
			continue
		}
		if first != nil {
			return bad("prs.adds_switch", "exactly one pull request adds the switch")
		}
		first = &p.PRs[i]
	}
	switch {
	case first == nil:
		return bad("prs.adds_switch", "exactly one pull request adds the switch")
	case len(first.DependsOn) != 0:
		return bad("prs.adds_switch", "the pull request that adds the switch depends on nothing")
	case first.NonSwitchable != nil:
		return bad("prs.adds_switch", "the pull request that adds the switch is switchable")
	}
	for i := range p.PRs {
		if p.PRs[i].ID != first.ID && !reaches(&p.PRs[i], first.ID, byID, map[string]bool{}) {
			return bad("prs.depends_on", "every other pull request depends on the one that adds the switch")
		}
	}
	return nil
}

// reaches reports whether r depends, transitively, on the pull request target. The graph is acyclic.
func reaches(r *PR, target string, byID map[string]*PR, seen map[string]bool) bool {
	for _, d := range r.DependsOn {
		if d == target {
			return true
		}
		if seen[d] {
			continue
		}
		seen[d] = true
		if reaches(byID[d], target, byID, seen) {
			return true
		}
	}
	return false
}

// validateComplete checks what an explicitly complete plan promises (INT-16, INT-5).
func validateComplete(p *Plan) error {
	cited := map[string]bool{}
	for i := range p.PRs {
		for _, s := range p.PRs[i].SpecItems {
			cited[s] = true
		}
	}
	for _, it := range p.Spec {
		if !cited[it.ID] {
			return bad("spec", "a complete plan has a pull request for every spec item")
		}
	}
	if p.Kind != KindFeature {
		return nil
	}
	covered := map[string]bool{}
	for _, it := range p.Spec {
		for _, s := range it.Scenarios {
			covered[s] = true
		}
	}
	for _, id := range p.ScenarioIDs {
		if !covered[id] {
			return bad("spec.scenarios", "a complete plan covers every approved scenario")
		}
	}
	return nil
}
