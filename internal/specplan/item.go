// Copyright 2026 The Lightsout Authors
// SPDX-License-Identifier: Apache-2.0

package specplan

import (
	"github.com/elliott-davis/lightsout/internal/nonswitch"
	"github.com/elliott-davis/lightsout/internal/shape"
)

// Declaration returns the non-switchable declaration of a pull request of the plan for the change and number it is
// bound to, or nil for a switchable pull request (or one the plan does not have). With no change yet (change "" and
// number 0) the declaration is not valid on its own, which is what the history of an unbound pull request observes.
func (p *Plan) Declaration(prID, change string, number int) *nonswitch.Declaration {
	r := p.PR(prID)
	if r == nil || r.NonSwitchable == nil {
		return nil
	}
	return r.NonSwitchable.declaration(change, number)
}

// Item returns what WI-18 judges a pull request by, from the plan revision it was recorded under. It fails for a pull
// request the plan does not have, for an empty revision and for a declaration that is not valid once the change and
// number are filled in.
func (p *Plan) Item(prID, change string, number int, revision string) (shape.PlanItem, error) {
	r := p.PR(prID)
	switch {
	case r == nil:
		return shape.PlanItem{}, bad("pr", "not a pull request of the plan")
	case revision == "":
		return shape.PlanItem{}, bad("revision", "a plan item needs the revision it came from")
	}
	it := shape.PlanItem{
		Change: change, PR: number, Revision: revision, CrossContracts: append([]string(nil), r.CrossContracts...),
		BudgetJustification: r.BudgetJustification,
	}
	if decl := p.Declaration(prID, change, number); decl != nil {
		if err := decl.Validate(); err != nil {
			return shape.PlanItem{}, &Error{Field: "prs.non_switchable", Reason: "the declaration is invalid", Cause: err}
		}
		it.NonSwitchable = decl.Isolation()
	}
	return it, nil
}

// ExpandOf returns the ID of the expand-phase pull request of the migration that pull request prID is the contract
// phase of. It returns false when prID is not a contract phase, and when the plan has no other pull request that is
// the expand phase of the same migration ID or has more than one. Verify uses it to choose the expand change of a
// contract from the contract's own approved plan, never from an adapter's say-so, which is why a contract and its
// expand must be in the same plan in v1 (PIP-9, SEC-11).
func (p *Plan) ExpandOf(prID string) (string, bool) {
	r := p.PR(prID)
	if r == nil || r.NonSwitchable == nil {
		return "", false
	}
	m := r.NonSwitchable.Migration
	if m == nil || m.Phase != string(nonswitch.PhaseContract) {
		return "", false
	}
	found := ""
	for i := range p.PRs {
		o := &p.PRs[i]
		if o.ID == prID || o.NonSwitchable == nil {
			continue
		}
		om := o.NonSwitchable.Migration
		if om == nil || om.ID != m.ID || om.Phase != string(nonswitch.PhaseExpand) {
			continue
		}
		if found != "" {
			return "", false
		}
		found = o.ID
	}
	return found, found != ""
}
