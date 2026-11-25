// Copyright 2026 The Lightsout Authors
// SPDX-License-Identifier: Apache-2.0

package specplan

import "github.com/elliott-davis/lightsout/internal/nonswitch"

// Kind is what the plan is for.
type Kind string

// Kinds.
const (
	KindFeature Kind = "feature"
	KindTask    Kind = "task"
	KindFix     Kind = "fix"
)

// Plan is the spec writer's plan for one issue: the spec, the pull requests that build it and their order, an
// explicit completeness flag (INT-16) and a cost estimate (COST-1). It is untrusted until [Validate] accepts it.
type Plan struct {
	Kind Kind   `json:"kind"`
	Key  string `json:"key"`
	// Issue is the number of the issue the plan is for.
	Issue int `json:"issue"`
	// ScenarioRevision and ScenarioIDs are the approved scenarios a feature's plan covers. A task or fix has none.
	ScenarioRevision string     `json:"scenario_revision"`
	ScenarioIDs      []string   `json:"scenario_ids"`
	Spec             []SpecItem `json:"spec"`
	PRs              []PR       `json:"prs"`
	// Complete says the plan is the whole of the work: only then can acceptance start once every pull request merged.
	Complete bool     `json:"complete"`
	Estimate Estimate `json:"estimate"`
}

// SpecItem is one requirement of the spec and the scenarios that check it.
type SpecItem struct {
	ID        string   `json:"id"`
	Text      string   `json:"text"`
	Scenarios []string `json:"scenarios"`
}

// PR is one pull request of the plan.
type PR struct {
	ID    string `json:"id"`
	Title string `json:"title"`
	// DependsOn lists the PRs that must merge first.
	DependsOn []string `json:"depends_on"`
	SpecItems []string `json:"spec_items"`
	// AddsSwitch marks the one pull request of a feature that introduces its switch, default off (INT-14).
	AddsSwitch bool `json:"adds_switch"`
	// CrossContracts are the leaf contract files the pull request must cross (INT-18).
	CrossContracts []string `json:"cross_contracts"`
	// BudgetJustification justifies going over the review budget (INT-19).
	BudgetJustification string `json:"budget_justification"`
	// NonSwitchable declares a change that cannot sit behind the switch (PIP-9).
	NonSwitchable *Declared `json:"non_switchable"`
}

// Recovery is the rollback or forward-recovery plan of a [Declared].
type Recovery struct {
	Kind  string   `json:"kind"`
	Steps []string `json:"steps"`
}

// Migration ties a declaration to an expand/contract migration.
type Migration struct {
	ID    string `json:"id"`
	Phase string `json:"phase"`
}

// Declared is a [nonswitch.Declaration] minus the change and the pull request number, which the plan does not know
// until the pull request exists.
type Declared struct {
	Category     string     `json:"category"`
	Rationale    string     `json:"rationale"`
	Paths        []string   `json:"paths"`
	Effects      []string   `json:"effects"`
	Callers      []string   `json:"callers"`
	RolloutOrder []string   `json:"rollout_order"`
	Recovery     Recovery   `json:"recovery"`
	Migration    *Migration `json:"migration"`
}

// Estimate is the planner's cost estimate (COST-1).
type Estimate struct {
	Tokens     int64 `json:"tokens"`
	GPUSeconds int64 `json:"gpu_seconds"`
	CIMinutes  int64 `json:"ci_minutes"`
}

// declaration materializes d for a change and pull request number.
func (d *Declared) declaration(change string, number int) *nonswitch.Declaration {
	out := &nonswitch.Declaration{
		Change: change, PR: number, Category: nonswitch.Category(d.Category), Rationale: d.Rationale,
		Paths: append([]string(nil), d.Paths...), Effects: append([]string(nil), d.Effects...),
		Callers: append([]string(nil), d.Callers...), RolloutOrder: append([]string(nil), d.RolloutOrder...),
		Recovery: nonswitch.Recovery{Kind: nonswitch.RecoveryKind(d.Recovery.Kind), Steps: append([]string(nil), d.Recovery.Steps...)},
	}
	if d.Migration != nil {
		out.Migration = &nonswitch.Migration{ID: d.Migration.ID, Phase: nonswitch.Phase(d.Migration.Phase)}
	}
	return out
}

// Clone returns a deep copy of p.
func (p *Plan) Clone() *Plan {
	c := *p
	c.ScenarioIDs = append([]string(nil), p.ScenarioIDs...)
	c.Spec = make([]SpecItem, len(p.Spec))
	for i, s := range p.Spec {
		s.Scenarios = append([]string(nil), s.Scenarios...)
		c.Spec[i] = s
	}
	c.PRs = make([]PR, len(p.PRs))
	for i := range p.PRs {
		r := p.PRs[i]
		r.DependsOn = append([]string(nil), r.DependsOn...)
		r.SpecItems = append([]string(nil), r.SpecItems...)
		r.CrossContracts = append([]string(nil), r.CrossContracts...)
		if r.NonSwitchable != nil {
			d := *r.NonSwitchable
			d.Paths = append([]string(nil), d.Paths...)
			d.Effects = append([]string(nil), d.Effects...)
			d.Callers = append([]string(nil), d.Callers...)
			d.RolloutOrder = append([]string(nil), d.RolloutOrder...)
			d.Recovery.Steps = append([]string(nil), d.Recovery.Steps...)
			if d.Migration != nil {
				m := *d.Migration
				d.Migration = &m
			}
			r.NonSwitchable = &d
		}
		c.PRs[i] = r
	}
	return &c
}

// PR returns the pull request with the ID, or nil.
func (p *Plan) PR(id string) *PR {
	for i := range p.PRs {
		if p.PRs[i].ID == id {
			return &p.PRs[i]
		}
	}
	return nil
}
