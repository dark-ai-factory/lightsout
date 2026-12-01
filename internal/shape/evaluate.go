// Copyright 2026 The Lightsout Authors
// SPDX-License-Identifier: Apache-2.0

package shape

import (
	"cmp"
	"slices"
	"strings"

	"github.com/elliott-davis/lightsout/internal/authz"
	"github.com/elliott-davis/lightsout/internal/contract"
	"github.com/elliott-davis/lightsout/internal/forge"
	"github.com/elliott-davis/lightsout/internal/pathglob"
)

// Gate IDs. They are stable strings: contracts, checks and WI-18 refer to them. WI-18 must set
// review.Config.SizeGateID to [GateReviewBudget], so that a reviewer's split request names the size gate (INT-20).
const (
	GateProtectedPath   = "factory/protected-path"         // CON-6
	GatePathAccess      = "factory/path-access"            // CON-7
	GateCodeowners      = "factory/codeowners"             // CON-7, CON-2: the trusted CODEOWNERS must load
	GateOwnerArea       = "factory/shape-owner-area"       // INT-18
	GateGeneratedSource = "factory/shape-generated-source" // INT-18
	GateNonSwitchable   = "factory/shape-non-switchable"   // INT-18, PIP-9
	GateReviewBudget    = "factory/review-budget"          // INT-19
)

// Disposition is the outcome of a gate or of the whole change, ordered error > blocked > needs-authorization > pass.
type Disposition string

// Dispositions.
const (
	// Pass means the gate holds.
	Pass Disposition = "pass"
	// NeedsAuthorization means the gate holds only with an owner's approval. It is never Pass. WI-18 may merge only
	// after it authorizes every Decision.RequiredApprovals target at execution time, in the same state transition as
	// the merge. Nothing in this package can satisfy it, and it authorizes nothing.
	NeedsAuthorization Disposition = "needs-authorization"
	// Blocked is terminal for this evidence: repair the cause.
	Blocked Disposition = "blocked"
	// Error means the input is unusable.
	Error Disposition = "error"
)

func (d Disposition) rank() int {
	switch d {
	case Pass:
		return 0
	case NeedsAuthorization:
		return 1
	case Blocked:
		return 2
	case Error:
		return 3
	default:
		return 3 // an unknown disposition is as bad as an error
	}
}

// Reason says why a gate did not pass.
type Reason string

// Reasons. A reason is a fixed word, never repository text.
const (
	ReasonNone                  Reason = ""
	ReasonInvalidInput          Reason = "invalid-input"
	ReasonProtectedPath         Reason = "protected-path"
	ReasonProtectedIndirect     Reason = "protected-location-indirect"
	ReasonAmbiguousPath         Reason = "ambiguous-path"
	ReasonInvalidPath           Reason = "invalid-path"
	ReasonTooComplex            Reason = "too-complex"
	ReasonEmptyChange           Reason = "empty-change"
	ReasonUncovered             Reason = "uncovered"
	ReasonForbidden             Reason = "forbidden"
	ReasonNotWritable           Reason = "not-writable"
	ReasonMixedAccess           Reason = "mixed-access"
	ReasonNoPathOwner           Reason = "no-path-owner"
	ReasonPathException         Reason = "path-exception"
	ReasonCodeownersUnavailable Reason = "codeowners-unavailable"
	ReasonCodeownersInvalid     Reason = "codeowners-invalid"
	ReasonMultipleOwnerAreas    Reason = "multiple-owner-areas"
	ReasonGeneratedWithoutSrc   Reason = "generated-without-source"
	ReasonInvalidDeclaration    Reason = "invalid-declaration"
	ReasonNotIsolated           Reason = "not-isolated"
	ReasonOverBudget            Reason = "over-budget"
	ReasonBudgetUnknown         Reason = "budget-unknown"
)

// PlanItem is what the plan says about this pull request. WI-18 supplies it from the spec writer's plan (WI-20) and
// the non-switchable declaration (WI-17). A nil PlanItem is no plan: no crossing is declared, nothing is justified
// and the change is switchable.
type PlanItem struct {
	// Change must equal the snapshot's change node ID and PR its pull request number.
	Change string
	PR     int
	// Revision is the plan revision this item came from. It is required.
	Revision string
	// CrossContracts are the leaf contract files the plan says this pull request must cross (INT-18).
	CrossContracts []string
	// BudgetJustification, when not blank, is the plan's justification for going over the review budget (INT-19).
	BudgetJustification string
	// NonSwitchable is the declaration of a non-switchable change, or nil for a switchable one (PIP-9).
	NonSwitchable *NonSwitchable
}

// NonSwitchable declares the paths a non-switchable change is isolated to.
type NonSwitchable struct {
	// Paths are pathglob patterns. Every changed path, both sides of a rename included, must match one.
	Paths []string
}

// Detail is the numbers and flags behind a result.
type Detail struct {
	// Lines, Budget and BudgetSource are set on the review-budget result. Lines are hand-written lines added plus
	// deleted. Uncertain means the count is an upper bound.
	Lines        int
	Budget       int
	BudgetSource string
	Uncertain    bool
	// Justified says the plan's justification let an over-budget change pass.
	Justified bool
	// NotApplicable says the gate does not apply to this change.
	NotApplicable bool
	// Areas are the owner area keys, set on the owner-area result.
	Areas []string
}

// Result is the verdict of one gate. Paths are raw repository text: escape them before output.
type Result struct {
	GateID      string
	Disposition Disposition
	Reason      Reason
	Paths       []string // sorted
	Detail      Detail
}

// Decision is the result of [Evaluate]. It binds to the change, the PR head, the baseline and candidate commits, and
// both policy revisions. Results has one entry per gate, sorted by GateID.
type Decision struct {
	Forge           string
	Repo            forge.RepoID
	Change          string
	PR              int
	HeadSHA         string
	BaselineSHA     string
	CandidateSHA    string
	PolicyRevision  string
	InstallRevision string
	PlanRevision    string
	Disposition     Disposition
	// Reasons are decision-level reasons: invalid-input.
	Reasons []Reason
	Results []Result
	// RequiredApprovals are the path-exception approvals, one per CODEOWNERS rule. They are set only when the whole
	// decision is needs-authorization. This package never authorizes them: see [NeedsAuthorization].
	RequiredApprovals []authz.Target
}

// Evaluate decides every shape gate for a snapshot. It is pure and deterministic. A nil snapshot, or a plan whose
// change or pull request differs from the snapshot's or whose revision is empty, is an error with
// [ReasonInvalidInput]: the plan of another change must never excuse this one.
func Evaluate(s *Snapshot, plan *PlanItem) Decision {
	if s == nil || s.forge == "" || s.repo == "" || s.change == "" || s.pr < 1 || s.prHead == "" || s.baseline == "" ||
		s.candidate == "" || s.policyRevision == "" {
		// Only Collect makes a snapshot with an identity: a zero value, or anything missing one, is no snapshot.
		return Decision{Disposition: Error, Reasons: []Reason{ReasonInvalidInput}}
	}
	d := Decision{
		Forge: s.forge, Repo: s.repo, Change: s.change, PR: s.pr, HeadSHA: s.prHead, BaselineSHA: s.baseline,
		CandidateSHA: s.candidate, PolicyRevision: s.policyRevision, InstallRevision: s.installRevision,
	}
	if plan != nil {
		if plan.Change != s.change || plan.PR != s.pr || plan.Revision == "" {
			d.Disposition, d.Reasons = Error, []Reason{ReasonInvalidInput}
			return d
		}
		d.PlanRevision = plan.Revision
	}
	access, approvals := s.pathAccess()
	d.Results = []Result{
		s.protectedPath(), access, s.codeowners(), s.ownerArea(plan), s.generatedSource(), s.nonSwitchable(plan),
		s.reviewBudget(plan),
	}
	slices.SortFunc(d.Results, func(a, b Result) int { return cmp.Compare(a.GateID, b.GateID) })
	d.Disposition = Pass
	for i := range d.Results {
		if r := d.Results[i].Disposition; r.rank() > d.Disposition.rank() {
			d.Disposition = r
		}
	}
	if d.Disposition == NeedsAuthorization {
		d.RequiredApprovals = approvals
	}
	return d
}

func inSorted(sorted []string, p string) bool {
	_, ok := slices.BinarySearch(sorted, p)
	return ok
}

func block(gate string, reason Reason, paths []string) Result {
	return Result{GateID: gate, Disposition: Blocked, Reason: reason, Paths: sortedUnique(paths)}
}

func pass(gate string) Result { return Result{GateID: gate, Disposition: Pass} }

// unresolved is the result of a gate that needs the resolved paths when they could not be resolved.
func (s *Snapshot) unresolved(gate string) Result {
	return block(gate, Reason(s.resolveErr), nil)
}

// protectedPath is CON-6: a product change that touches a protected path fails, whatever else it does and even when
// it touches nothing else. Only a separately identified proposal goes to the activation path, and the caller routes
// by the pull request's identity, never by the content of this check.
func (s *Snapshot) protectedPath() Result {
	paths := slices.Clone(s.protectedChanges)
	if s.eff != nil {
		for i := range s.eff.Paths {
			if s.eff.Paths[i].Protected {
				paths = append(paths, s.eff.Paths[i].Path)
			}
		}
	}
	switch {
	case len(paths) > 0:
		return block(GateProtectedPath, ReasonProtectedPath, append(paths, s.indirect...))
	case len(s.indirect) > 0:
		// A protected location is a symlink or a submodule, or lies below one: a change can edit what it points at
		// through another path, whatever it touches here. The repository must be repaired first.
		return block(GateProtectedPath, ReasonProtectedIndirect, s.indirect)
	case s.linksTooComplex:
		return block(GateProtectedPath, ReasonTooComplex, nil)
	case s.eff == nil:
		return s.unresolved(GateProtectedPath)
	}
	return pass(GateProtectedPath)
}

// pathAccess is CON-7. Protected paths are the protected-path gate's, so they are left out here.
func (s *Snapshot) pathAccess() (Result, []authz.Target) {
	if s.eff == nil {
		return s.unresolved(GatePathAccess), nil
	}
	var uncovered, forbidden, none, writable, readOnly, ambiguous []string
	for i := range s.eff.Paths {
		pp := &s.eff.Paths[i]
		switch {
		case pp.Protected:
		case !pp.Covered:
			uncovered = append(uncovered, pp.Path)
		case pp.Access == contract.AccessForbidden:
			forbidden = append(forbidden, pp.Path)
		case pp.Access == contract.AccessNone:
			none = append(none, pp.Path)
		case pp.Access == contract.AccessReadOnly:
			readOnly = append(readOnly, pp.Path)
			if pp.AccessFolded || inSorted(s.collided, pp.Path) {
				ambiguous = append(ambiguous, pp.Path)
			}
		case pp.Access == contract.AccessWritable:
			writable = append(writable, pp.Path)
		default:
			forbidden = append(forbidden, pp.Path) // an unknown access level is no access
		}
	}
	switch {
	case len(uncovered) > 0:
		return block(GatePathAccess, ReasonUncovered, uncovered), nil
	case len(forbidden) > 0:
		return block(GatePathAccess, ReasonForbidden, forbidden), nil
	case len(none) > 0:
		return block(GatePathAccess, ReasonNotWritable, none), nil
	case len(readOnly) == 0:
		return pass(GatePathAccess), nil
	case len(ambiguous) > 0:
		// The contract read the path through a folded form, but CODEOWNERS does not fold: it would route the path to
		// another owner than the one the contract's pattern meant. Fail closed rather than ask the wrong person.
		return block(GatePathAccess, ReasonAmbiguousPath, ambiguous), nil
	case len(writable) > 0:
		return block(GatePathAccess, ReasonMixedAccess, readOnly), nil
	case s.ownersErr:
		return block(GatePathAccess, ReasonCodeownersUnavailable, readOnly), nil
	case len(s.unowned) > 0:
		return block(GatePathAccess, ReasonNoPathOwner, s.unowned), nil
	}
	return Result{GateID: GatePathAccess, Disposition: NeedsAuthorization, Reason: ReasonPathException, Paths: sortedUnique(readOnly)}, s.approvals()
}

// codeowners fails when the trusted CODEOWNERS could not be loaded or verified.
func (s *Snapshot) codeowners() Result {
	if s.ownersErr {
		return block(GateCodeowners, ReasonCodeownersInvalid, nil)
	}
	return pass(GateCodeowners)
}

// ownerArea is INT-18's cross-owner rule: a change that touches contracts under more than one owner area fails
// unless the plan lists every touched leaf contract as one it crosses.
func (s *Snapshot) ownerArea(plan *PlanItem) Result {
	switch {
	case s.eff == nil:
		return s.unresolved(GateOwnerArea)
	case s.ownersErr:
		return block(GateOwnerArea, ReasonCodeownersUnavailable, nil)
	}
	r := pass(GateOwnerArea)
	var contracts, paths []string
	for _, a := range s.areas {
		r.Detail.Areas = append(r.Detail.Areas, a.key)
		contracts = append(contracts, a.contracts...)
		paths = append(paths, a.paths...)
	}
	if len(s.areas) <= 1 {
		return r
	}
	if plan != nil && !slices.ContainsFunc(contracts, func(c string) bool { return !slices.Contains(plan.CrossContracts, c) }) {
		return r
	}
	b := block(GateOwnerArea, ReasonMultipleOwnerAreas, paths)
	b.Detail = r.Detail
	return b
}

// generatedSource is INT-18's generated-without-source rule, in the v1 approximation: a change in which every file
// has independent evidence of being generated, and so no hand-written source, fails. The contract's generated flag and
// a header only in the candidate are never evidence. The trusted generator mapping that would say which source a
// generated file belongs to is issue #33.
func (s *Snapshot) generatedSource() Result {
	if s.eff == nil {
		return s.unresolved(GateGeneratedSource)
	}
	if len(s.files) == 0 || slices.ContainsFunc(s.files, func(f fileShape) bool { return !f.independent }) {
		return pass(GateGeneratedSource)
	}
	paths := make([]string, 0, len(s.files))
	for _, f := range s.files {
		paths = append(paths, f.path)
	}
	return block(GateGeneratedSource, ReasonGeneratedWithoutSrc, paths)
}

// nonSwitchable is INT-18 and PIP-9: a non-switchable change touches only the paths it declares. Isolating two
// logical changes inside one file is WI-17's evidence and WI-18's enforcement.
func (s *Snapshot) nonSwitchable(plan *PlanItem) Result {
	if plan == nil || plan.NonSwitchable == nil {
		r := pass(GateNonSwitchable)
		r.Detail.NotApplicable = true
		return r
	}
	if s.eff == nil {
		// The paths are unknown, so isolation cannot be shown.
		return s.unresolved(GateNonSwitchable)
	}
	decl := plan.NonSwitchable.Paths
	if len(decl) == 0 {
		return block(GateNonSwitchable, ReasonInvalidDeclaration, nil)
	}
	pats := make([]pathglob.Pattern, 0, len(decl))
	for _, text := range decl {
		p, err := pathglob.Compile(text)
		if err != nil {
			return block(GateNonSwitchable, ReasonInvalidDeclaration, nil)
		}
		pats = append(pats, p)
	}
	var stray []string
	for _, p := range s.touched {
		if !slices.ContainsFunc(pats, func(g pathglob.Pattern) bool { return g.Match(p) }) {
			stray = append(stray, p)
		}
	}
	if len(stray) > 0 {
		return block(GateNonSwitchable, ReasonNotIsolated, stray)
	}
	return pass(GateNonSwitchable)
}

// reviewBudget is INT-19: hand-written lines against the smallest budget of any touched path. Going over blocks
// unless the plan justifies it.
func (s *Snapshot) reviewBudget(plan *PlanItem) Result {
	if s.eff == nil {
		return block(GateReviewBudget, ReasonBudgetUnknown, nil)
	}
	r := pass(GateReviewBudget)
	r.Detail = Detail{Lines: s.handWritten, Budget: s.budget, BudgetSource: s.budgetFrom, Uncertain: s.uncertain}
	if s.handWritten <= s.budget {
		return r
	}
	if plan != nil && strings.TrimSpace(plan.BudgetJustification) != "" {
		r.Detail.Justified = true
		return r
	}
	r.Disposition, r.Reason = Blocked, ReasonOverBudget
	return r
}
