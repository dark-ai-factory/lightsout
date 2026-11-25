// Copyright 2026 The Lightsout Authors
// SPDX-License-Identifier: Apache-2.0

package intake

import (
	"context"
	"errors"
	"fmt"
	"slices"

	"github.com/elliott-davis/lightsout/internal/activation"
	"github.com/elliott-davis/lightsout/internal/contract"
	"github.com/elliott-davis/lightsout/internal/fix"
	"github.com/elliott-davis/lightsout/internal/forge"
	"github.com/elliott-davis/lightsout/internal/pathglob"
)

// Refusal codes (INT-12). They say why an idea cannot be built under the active contracts, and each has fixed
// unblock text: refusal never carries model or repository text.
const (
	codeNoContract    = "no-contract"
	codeForbidden     = "forbidden-paths"
	codeNotWritable   = "not-writable"
	codeMultiRepo     = "multi-repo"
	codeUnresolvable  = "paths-unresolvable"
	codeInfeasible    = "infeasible"
	maxReasonPaths    = 25 // paths named in one reason, so a refusal stays bounded
	noteProtected     = "protected"
	noteReadOnly      = "read-only"
	maxRefusalPathLen = 512 // bytes of one path shown in a refusal
)

// unblockText is the fixed advice for each refusal code. It matches what Verify would block on for the same paths
// (internal/shape, path access and protected paths).
func unblockText(code string) string {
	switch code {
	case codeNoContract:
		return "Add or activate a contract that covers these paths, approved by its owners (CON-2)."
	case codeForbidden:
		return "Avoid these paths, or a contract owner changes the contract."
	case codeNotWritable:
		return "The covering contract grants no write access to these paths. A contract owner changes it."
	case codeMultiRepo:
		return "Open one issue per repository."
	case codeUnresolvable:
		return "Narrow the paths: they are too many or too complex to check."
	case codeFixNeedsSwitch:
		return "The owner of these paths requires a switch for every change here, so this can not ship as an unflagged fix: propose it as a Feature."
	case codeNoFixClass:
		return "The owner of these paths has not opened unflagged fixes here: propose it as a Feature."
	case codeInfeasible:
		return "The refinement found the idea cannot be built as described. Change the idea and reply."
	}
	return ""
}

// note is something the ideator should know about paths that are allowed.
type note struct {
	Code  string
	Paths []string
	// Total is how many paths the note is about, of which Paths holds at most maxReasonPaths.
	Total int
}

// assessment is the feasibility of a set of paths under the active policy.
type assessment struct {
	// Generation is the active policy generation the assessment was made under (0 when there is none).
	Generation int
	Reasons    []reason
	Notes      []note
}

// assess classifies every path exactly as the path-access gate does (internal/shape, pathAccess), so an idea that
// passes here is not blocked there for coverage or access. A repository with no usable active policy covers
// nothing. A failure that a retry may clear is returned and never becomes a refusal.
//
// Verify resolves the whole change at once, under a budget for all its paths together, so once the paths pass one by
// one each unit (an idea's paths, or one child's) is resolved as Verify will see it, and one that is too complex is
// unresolvable (INT-12).
//
// typ is the idea's type. A fix is also checked against the owner's fix policy (INT-10, INT-17), so a fix that can never
// be authorized is refused here, where the ideator can still propose it as a Feature, and not after QE has recorded it.
func (s *Service) assess(ctx context.Context, repo forge.RepoID, paths []string, units [][]string, otherRepos []string, typ string) (assessment, error) {
	ap, err := s.d.Policies.ActivePolicy(ctx, repo)
	var be *activation.BlockedError
	noPolicy := errors.Is(err, activation.ErrNoActivePolicy) || errors.As(err, &be)
	if err != nil && !noPolicy {
		return assessment{}, fmt.Errorf("read active policy: %w", err)
	}
	var a assessment
	paths = sortedUnique(paths)
	var uncovered, forbidden, none, unresolvable, protected, readOnly []string
	if noPolicy {
		uncovered = paths
	} else {
		a.Generation = ap.Generation
		for _, p := range paths {
			pp, perr := s.forPath(ap.Policy, p)
			switch {
			case errors.Is(perr, contract.ErrTooComplex) || errors.Is(perr, pathglob.ErrInvalidPath):
				unresolvable = append(unresolvable, p)
				continue
			case perr != nil:
				return assessment{}, fmt.Errorf("resolve path: %w", perr)
			}
			switch {
			case pp.Protected:
				protected = append(protected, p)
			case !pp.Covered:
				uncovered = append(uncovered, p)
			case pp.Access == contract.AccessForbidden:
				forbidden = append(forbidden, p)
			case pp.Access == contract.AccessNone:
				none = append(none, p)
			case pp.Access == contract.AccessReadOnly:
				readOnly = append(readOnly, p)
			case pp.Access == contract.AccessWritable:
			default:
				forbidden = append(forbidden, p) // an unknown access level is no access
			}
		}
	}
	var needsSwitch, noClass []string
	if !noPolicy {
		extra, rerr := s.unresolvableUnits(ap.Policy, units, uncovered, forbidden, none, unresolvable)
		if rerr != nil {
			return assessment{}, rerr
		}
		unresolvable = sortedUnique(append(unresolvable, extra...))
		if typ == TypeFix {
			needsSwitch, noClass, rerr = s.fixEligibility(ap.Policy, units, uncovered, forbidden, none, unresolvable)
			if rerr != nil {
				return assessment{}, rerr
			}
		}
	}
	add := func(code string, list []string) {
		if len(list) > 0 {
			a.Reasons = append(a.Reasons, reasonOf(code, a.Generation, list))
		}
	}
	add(codeNoContract, uncovered)
	add(codeForbidden, forbidden)
	add(codeNotWritable, none)
	add(codeUnresolvable, unresolvable)
	add(codeFixNeedsSwitch, needsSwitch)
	add(codeNoFixClass, noClass)
	if len(otherRepos) > 0 {
		add(codeMultiRepo, sortedUnique(otherRepos))
	}
	if len(protected) > 0 {
		a.Notes = append(a.Notes, note{Code: noteProtected, Paths: bound(protected), Total: len(protected)})
	}
	if len(readOnly) > 0 {
		a.Notes = append(a.Notes, note{Code: noteReadOnly, Paths: bound(readOnly), Total: len(readOnly)})
	}
	return a, nil
}

func bound(list []string) []string {
	if len(list) > maxReasonPaths {
		list = list[:maxReasonPaths]
	}
	return slices.Clone(list)
}

// reasonOf builds a reason that names at most maxReasonPaths of the paths, the policy generation and the total.
func reasonOf(code string, generation int, list []string) reason {
	return reason{
		Code: code, Paths: bound(list), Total: len(list),
		Detail: fmt.Sprintf("policy generation %d, %d in total", generation, len(list)),
	}
}

// sameReasons reports whether two reason lists say the same thing: the same codes, paths and totals. The policy
// generation in a detail is left out, so a new generation that finds the same reasons is not a new refusal. An
// infeasible reason has no paths, and its detail is the explanation, which does count.
func sameReasons(a, b []reason) bool {
	return slices.EqualFunc(a, b, func(x, y reason) bool {
		if x.Code != y.Code || x.Total != y.Total || !slices.Equal(x.Paths, y.Paths) {
			return false
		}
		return x.Code != codeInfeasible || x.Detail == y.Detail
	})
}

// unresolvableUnits returns the paths of every unit that is too complex to resolve together. A unit with a path that
// already has a reason (the lists in blocked) is left out: it is refused for that.
func (s *Service) unresolvableUnits(pol *contract.Policy, units [][]string, blocked ...[]string) ([]string, error) {
	has := map[string]bool{}
	for _, list := range blocked {
		for _, p := range list {
			has[p] = true
		}
	}
	var out []string
	for _, unit := range units {
		if len(unit) == 0 || slices.ContainsFunc(unit, func(p string) bool { return has[p] }) {
			continue
		}
		_, err := s.resolve(pol, unit)
		switch {
		case errors.Is(err, contract.ErrTooComplex):
			out = append(out, unit...)
		case err != nil:
			return nil, fmt.Errorf("resolve change: %w", err)
		}
	}
	return out, nil
}

// fixEligibility returns the paths of the units that a fix can never be authorized for: where a contract requires a
// switch, and where the stack is not [fix.StackOpen]: the topmost contract opens no unflagged fixes, pins no oracle, or some level declares no class (INT-10, INT-17). A unit that has a
// path with another reason, or is too complex to resolve, is left out: it is refused for that.
func (s *Service) fixEligibility(pol *contract.Policy, units [][]string, blocked ...[]string) (needsSwitch, noClass []string, err error) {
	has := map[string]bool{}
	for _, list := range blocked {
		for _, p := range list {
			has[p] = true
		}
	}
	for _, unit := range units {
		if len(unit) == 0 || slices.ContainsFunc(unit, func(p string) bool { return has[p] }) {
			continue
		}
		eff, rerr := s.resolve(pol, unit)
		switch {
		case errors.Is(rerr, contract.ErrTooComplex):
			continue
		case rerr != nil:
			return nil, nil, fmt.Errorf("resolve change: %w", rerr)
		}
		for i := range eff.Paths {
			pp := &eff.Paths[i]
			switch {
			case pp.FixSwitchRequired:
				needsSwitch = append(needsSwitch, pp.Path)
			case pp.StackIndex < 0 || pp.StackIndex >= len(eff.Stacks) || !fix.StackOpen(&eff.Stacks[pp.StackIndex]):
				noClass = append(noClass, pp.Path)
			}
		}
	}
	return sortedUnique(needsSwitch), sortedUnique(noClass), nil
}
