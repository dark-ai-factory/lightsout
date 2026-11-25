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
