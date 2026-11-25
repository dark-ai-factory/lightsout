// Copyright 2026 The Lightsout Authors
// SPDX-License-Identifier: Apache-2.0

package specplan

import "slices"

// Ready returns the sorted IDs of the pull requests that are not merged and whose dependencies have all merged
// (INT-14). Independent pull requests are ready together.
func Ready(p *Plan, merged map[string]bool) []string {
	var out []string
	for i := range p.PRs {
		r := &p.PRs[i]
		if merged[r.ID] {
			continue
		}
		ok := true
		for _, d := range r.DependsOn {
			if !merged[d] {
				ok = false
				break
			}
		}
		if ok {
			out = append(out, r.ID)
		}
	}
	slices.Sort(out)
	return out
}

// ReadyForAcceptance is true only if the plan is explicitly complete and every pull request merged (INT-16). A plan
// whose pull requests all merged but that is not complete never starts acceptance.
func ReadyForAcceptance(p *Plan, merged map[string]bool) bool {
	if !p.Complete || len(p.PRs) == 0 {
		return false
	}
	for i := range p.PRs {
		if !merged[p.PRs[i].ID] {
			return false
		}
	}
	return true
}
