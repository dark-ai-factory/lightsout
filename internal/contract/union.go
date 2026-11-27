// Copyright 2026 The Lightsout Authors
// SPDX-License-Identifier: Apache-2.0

package contract

import (
	"fmt"
	"slices"
)

// UnionEffective is the effective Union policy of the whole repository, for a candidate that is not tied to one
// change (PIP-5, CON-2). A train carries many features, so the Union gates it must pass are the superset of the
// obligations of every contract stack: the baseline's stack and the stack of every compiled contract, merged the
// way [Policy.Resolve] merges the stacks of the paths of a change. It walks no paths, so it has no path limit.
//
// Union obligations depend only on the stack of contracts, never on a path-scoped override (the overrides are the
// stale, abandoned and review-budget values), so every stack is included once and the result needs no per-path
// variant. Conflicts are the Union conflicts of the merged set: two stacks that pin the same gate at different
// revisions conflict, conservatively, because a train may carry a change under either. VerifyGates, Oracles and
// the other lists stay empty: a train has no Verify stage. The result is meant for [candidate.Build], which reads
// Revision, InstallRevision, UnionGates and Conflicts and nothing else.
//
// [candidate.Build]: github.com/elliott-davis/lightsout/internal/candidate.Build
func (p *Policy) UnionEffective() (*Effective, error) {
	total := &workBudget{limit: p.resolveBudget}
	stacks := []*stackData{p.root}
	for _, dir := range p.tree.dirs {
		l := p.tree.levels[dir]
		if l.data == nil {
			// A contract that collides with another has no stack (Compile rejects it), so this is defense in depth.
			if _, collides := p.tree.collide[dir]; !collides {
				return nil, fmt.Errorf("union policy: the stack of %s was not built", l.file)
			}
			continue
		}
		stacks = append(stacks, l.data)
	}
	var union []Obligation
	for _, d := range stacks {
		if total.spent += d.size(); total.over() {
			return nil, fmt.Errorf("union policy: %w", ErrTooComplex)
		}
		union = append(union, cloneObligations(d.union)...)
	}
	if total.spent += workUnits(len(union)); total.over() {
		return nil, fmt.Errorf("union policy: %w", ErrTooComplex)
	}
	eff := &Effective{Revision: p.revision, InstallRevision: p.base.InstallRevision, UnionGates: mergeObligations(union)}
	var pins []pin
	for i := range eff.UnionGates {
		o := &eff.UnionGates[i]
		pins = append(pins, pin{o.Gate.Key(), o.Gate.WorkflowRevision, o.Sources})
	}
	eff.Conflicts = stageConflicts("union", pins)
	slices.SortFunc(eff.Conflicts, func(a, b Conflict) int { return compareKeys(a.Key, b.Key) })
	return eff, nil
}
