// Copyright 2026 The Lightsout Authors
// SPDX-License-Identifier: Apache-2.0

package fix

import (
	"cmp"
	"encoding/json"
	"errors"
	"slices"
	"strings"

	"github.com/elliott-davis/lightsout/internal/contract"
	"github.com/elliott-davis/lightsout/internal/forge"
	"github.com/elliott-davis/lightsout/internal/oracle"
)

// Code names one reason an unflagged fix is refused.
type Code string

// Refusal codes (INT-10, INT-17).
const (
	// CodeSwitchRequired: a contract on a touched stack sets fixes.requireSwitch. The fix must be a switched Feature.
	CodeSwitchRequired Code = "switch-required"
	// CodeConflict: the change pins one gate at two revisions, which no run can satisfy.
	CodeConflict Code = "conflict"
	// CodeNoFixClass: a touched path is uncovered, or its stack has no unflagged fix classes opened by its topmost
	// contract. Nothing authorizes an unflagged fix there.
	CodeNoFixClass Code = "no-fix-class"
	// CodeProtectedPath: a touched path is protected.
	CodeProtectedPath Code = "protected-path"
	// CodeReproducerPath: the reproducer is not among the resolved paths, or is not a writable, unprotected path.
	CodeReproducerPath Code = "reproducer-path"
	// CodeOracleMismatch: the record's oracle and case manifest are not an oracle of the effective contract.
	CodeOracleMismatch Code = "oracle-mismatch"
	// CodeOutsideClass: a delta matches no class at some level of a touched stack.
	CodeOutsideClass Code = "outside-class"
)

// maxRefusalPaths bounds the paths a [Refusal] lists, and maxRefusalSources the contract files. Total and
// SourcesTotal say how many there are.
const (
	maxRefusalPaths   = 20
	maxRefusalSources = 20
)

// ClassMatch names a class that admitted a record at one fix level: the contract file that declares it and its name.
// The names are raw contract text: a renderer must escape them.
type ClassMatch struct {
	Source string `json:"source"`
	Class  string `json:"class"`
}

// Authorization is what [AuthorizeMatched] returns: the oracle's authorization and the classes that admitted the
// record (INT-17: QE records the matching authorization).
type Authorization struct {
	Oracle oracle.FixAuthorization
	// Matches are the classes that admitted at least one delta at some level of a touched stack, without
	// duplicates, sorted by source and then class name.
	Matches []ClassMatch
}

// StackOpen reports whether the stack can authorize an unflagged fix at all: it is covered, its topmost contract
// declares the first fix level, every level declares at least one class, and the topmost fix level's contract pins an
// oracle (see [pinnedAtTop]): without one no record can ever match, so the stack is closed. A contract compiler guarantees a child
// cannot open classes under a silent root, and this check fails closed even so (INT-17, SEC-11). Both [Authorize] and
// the proposal-time assessment use it, so they always agree.
func StackOpen(sp *contract.StackPolicy) bool {
	if sp == nil || len(sp.Stack) == 0 || len(sp.FixLevels) == 0 || sp.FixLevels[0].Source != sp.Stack[0] {
		return false
	}
	if slices.ContainsFunc(sp.FixLevels, func(lv contract.FixLevel) bool { return len(lv.Classes) == 0 }) {
		return false
	}
	return slices.ContainsFunc(sp.Oracles, func(ob contract.OracleObligation) bool {
		return slices.Contains(ob.Sources, sp.FixLevels[0].Source)
	})
}

// pinnedAtTop reports whether the stack's oracle obligations include the record's oracle, pinned by the contract that
// opened the classes (the topmost fix level). A contract pins at most one oracle, so this is unambiguous. A child
// contract that pins its own oracle can therefore not reuse the root's classes for it (CON-12, INT-17, SEC-11).
func pinnedAtTop(sp *contract.StackPolicy, rec *Record) bool {
	return slices.ContainsFunc(sp.Oracles, func(ob contract.OracleObligation) bool {
		return ob.Oracle.GateRef == rec.Oracle && ob.Oracle.CaseManifest.SHA256 == rec.CaseManifest &&
			slices.Contains(ob.Sources, sp.FixLevels[0].Source)
	})
}

// Approved is a fix record and what it is approved against. The ID is the record's [Revision]: the authorization is
// bound to it and to the issue.
type Approved struct {
	ID     string
	Repo   forge.RepoID
	Issue  int
	Record Record
}

// Refusal is one reason a record is refused. Paths, Sources and Deltas are raw repository text and indexes: a
// renderer must escape them.
type Refusal struct {
	Code Code
	// Paths are at most 20 of the paths concerned, sorted. Total is how many there are.
	Paths []string
	Total int
	// Sources are at most 20 of the contract files concerned, shallowest first: the ones that set requireSwitch, the
	// level that excludes a delta, or the pins in conflict. SourcesTotal is how many there are.
	Sources      []string
	SourcesTotal int
	// Deltas are the indexes of the record's deltas that no class admits.
	Deltas []int
}

// RefusalError is returned by [Authorize] when the record is not authorized. It lists every reason, sorted by code.
// Error() holds no untrusted value.
type RefusalError struct {
	Reasons []Refusal
}

func (e *RefusalError) Error() string {
	codes := make([]string, len(e.Reasons))
	for i, r := range e.Reasons {
		codes[i] = string(r.Code)
	}
	return "fix: not authorized: " + strings.Join(codes, ", ")
}

// Has reports whether one of the reasons has the code.
func (e *RefusalError) Has(c Code) bool {
	return slices.ContainsFunc(e.Reasons, func(r Refusal) bool { return r.Code == c })
}

// refusals collects reasons, then orders them.
type refusals struct {
	byCode map[Code]*refusalSet
}

type refusalSet struct {
	paths   map[string]bool
	sources map[string]bool
	deltas  map[int]bool
}

func (rs *refusals) add(c Code) *refusalSet {
	if rs.byCode == nil {
		rs.byCode = map[Code]*refusalSet{}
	}
	s := rs.byCode[c]
	if s == nil {
		s = &refusalSet{paths: map[string]bool{}, sources: map[string]bool{}, deltas: map[int]bool{}}
		rs.byCode[c] = s
	}
	return s
}

func (s *refusalSet) path(p ...string) {
	for _, x := range p {
		s.paths[x] = true
	}
}

func (s *refusalSet) source(p ...string) {
	for _, x := range p {
		s.sources[x] = true
	}
}

func (rs *refusals) err() error {
	if len(rs.byCode) == 0 {
		return nil
	}
	var out []Refusal
	for c, s := range rs.byCode {
		r := Refusal{Code: c, Total: len(s.paths), SourcesTotal: len(s.sources)}
		paths := make([]string, 0, len(s.paths))
		for p := range s.paths {
			paths = append(paths, p)
		}
		slices.Sort(paths)
		r.Paths = paths[:min(len(paths), maxRefusalPaths)]
		for src := range s.sources {
			r.Sources = append(r.Sources, src)
		}
		slices.SortFunc(r.Sources, func(a, b string) int {
			return cmp.Or(cmp.Compare(strings.Count(a, "/"), strings.Count(b, "/")), strings.Compare(a, b))
		})
		r.Sources = r.Sources[:min(len(r.Sources), maxRefusalSources)]
		for d := range s.deltas {
			r.Deltas = append(r.Deltas, d)
		}
		slices.Sort(r.Deltas)
		out = append(out, r)
	}
	slices.SortFunc(out, func(a, b Refusal) int { return strings.Compare(string(a.Code), string(b.Code)) })
	return &RefusalError{Reasons: out}
}

// Authorize judges an unflagged fix against the current effective contract and returns the oracle's authorization
// for exactly the deltas of the record (INT-17, INT-10).
//
// eff must be resolved over the change's paths together with the record's reproducer path: the reproducer is a file
// the fix changes, so it must sit on a writable path under the same owner's classes. A caller that resolves without
// the reproducer path gets a reproducer-path refusal. Authorize reads eff and never changes it.
//
// An invalid argument (a nil or revisionless eff, a bad ID, a missing repo or issue, an invalid record) returns an
// error wrapping [ErrInvalid]. Otherwise every reason the record is refused is collected, not only the first, and
// returned as a *[RefusalError]:
//
//   - switch-required: a touched stack sets fixes.requireSwitch.
//   - conflict: the change pins a gate at two revisions.
//   - no-fix-class: a path is uncovered, or its stack is not [StackOpen] (no fix levels, the topmost contract is not
//     the first level, or some level declares no class), or a path names a stack that eff does not have.
//   - protected-path: a touched path is protected.
//   - reproducer-path: the reproducer is not among eff's paths, is not writable, or is protected.
//   - oracle-mismatch: no oracle of eff has the record's gate reference and case manifest, or, on some touched
//     stack, that oracle is not pinned by the topmost fix level (FixLevels[0].Source).
//   - outside-class: on some stack, a delta is not matched at every level by one class whose boundaries, operations
//     and fields list the delta's, byte for byte.
//
// The result is never cached: the merge re-derives it from the recorded record and the then-current eff.
func Authorize(eff *contract.Effective, a Approved) (oracle.FixAuthorization, error) {
	out, err := AuthorizeMatched(eff, a)
	return out.Oracle, err
}

// AuthorizeMatched is [Authorize] that also reports which class admitted the record at each fix level, so the
// recorded fix names the authorization it matched (INT-17).
func AuthorizeMatched(eff *contract.Effective, a Approved) (Authorization, error) {
	switch {
	case eff == nil || eff.Revision == "":
		return Authorization{}, bad("effective", "missing or without a revision")
	case !hex64.MatchString(a.ID):
		return Authorization{}, bad("id", "must be 64 lowercase hex digits")
	case a.Repo == "":
		return Authorization{}, bad("repo", "must not be empty")
	case a.Issue <= 0:
		return Authorization{}, bad("issue", "must be positive")
	}
	rec := &a.Record
	if err := rec.Validate(); err != nil {
		return Authorization{}, err
	}
	var rs refusals
	if eff.FixSwitchRequired {
		s := rs.add(CodeSwitchRequired)
		s.source(eff.FixSwitchSources...)
	}
	if len(eff.Conflicts) > 0 {
		s := rs.add(CodeConflict)
		for _, c := range eff.Conflicts {
			s.source(c.Sources...)
		}
	}
	matches := checkStacks(eff, rec, &rs)
	for i := range eff.Paths {
		if eff.Paths[i].Protected {
			rs.add(CodeProtectedPath).path(eff.Paths[i].Path)
		}
	}
	checkReproducer(eff, rec, &rs)
	if !slices.ContainsFunc(eff.Oracles, func(o contract.OracleObligation) bool {
		return o.Oracle.GateRef == rec.Oracle && o.Oracle.CaseManifest.SHA256 == rec.CaseManifest
	}) {
		rs.add(CodeOracleMismatch)
	}
	if err := rs.err(); err != nil {
		return Authorization{}, err
	}
	return Authorization{
		Oracle: oracle.FixAuthorization{
			ID: a.ID, Repo: a.Repo, Issue: a.Issue, ContractRevision: eff.Revision,
			Oracle: rec.Oracle.Key(), OracleRevision: rec.Oracle.WorkflowRevision, CaseManifest: rec.CaseManifest,
			Deltas: oracleDeltas(rec.Deltas),
		},
		Matches: matches,
	}, nil
}

// checkStacks reports no-fix-class, oracle-mismatch (the record's oracle is not pinned by the topmost fix level) and outside-class, and returns the classes that admitted the record. The classes
// are the same for every path on a stack, so each stack is checked once. A path whose stack index is out of range is
// refused: nothing can be said about its classes (SEC-11).
func checkStacks(eff *contract.Effective, rec *Record, rs *refusals) []ClassMatch {
	if len(eff.Paths) == 0 {
		rs.add(CodeNoFixClass)
		return nil
	}
	if len(eff.Uncovered) > 0 {
		rs.add(CodeNoFixClass).path(eff.Uncovered...)
	}
	pathsOf := make(map[int][]string, len(eff.Stacks))
	for i := range eff.Paths {
		pp := &eff.Paths[i]
		if pp.StackIndex < 0 || pp.StackIndex >= len(eff.Stacks) {
			rs.add(CodeNoFixClass).path(pp.Path)
			continue
		}
		pathsOf[pp.StackIndex] = append(pathsOf[pp.StackIndex], pp.Path)
	}
	matched := map[ClassMatch]bool{}
	for si := range eff.Stacks {
		sp := &eff.Stacks[si]
		paths := pathsOf[si]
		if len(paths) == 0 {
			continue
		}
		if !StackOpen(sp) {
			rs.add(CodeNoFixClass).path(paths...)
			continue
		}
		if !pinnedAtTop(sp, rec) {
			om := rs.add(CodeOracleMismatch)
			om.path(paths...)
			om.source(sp.FixLevels[0].Source)
		}
		for _, lv := range sp.FixLevels {
			var missed []int
			for i := range rec.Deltas {
				class, ok := admittingClass(&lv, &rec.Deltas[i])
				if !ok {
					missed = append(missed, i)
					continue
				}
				matched[ClassMatch{Source: lv.Source, Class: class}] = true
			}
			if len(missed) == 0 {
				continue
			}
			s := rs.add(CodeOutsideClass)
			s.path(paths...)
			s.source(lv.Source)
			for _, i := range missed {
				s.deltas[i] = true
			}
		}
	}
	out := make([]ClassMatch, 0, len(matched))
	for m := range matched {
		out = append(out, m)
	}
	slices.SortFunc(out, func(a, b ClassMatch) int {
		return cmp.Or(strings.Compare(a.Source, b.Source), strings.Compare(a.Class, b.Class))
	})
	return out
}

// admittingClass returns the first class of the level that lists the delta's boundary, operation and field.
func admittingClass(lv *contract.FixLevel, d *Delta) (string, bool) {
	i := slices.IndexFunc(lv.Classes, func(c contract.FixClass) bool {
		return slices.Contains(c.Boundaries, d.Boundary) && slices.Contains(c.Operations, d.Operation) && slices.Contains(c.Fields, d.Field)
	})
	if i < 0 {
		return "", false
	}
	return lv.Classes[i].Name, true
}

func checkReproducer(eff *contract.Effective, rec *Record, rs *refusals) {
	i, found := slices.BinarySearchFunc(eff.Paths, rec.Reproducer.Path, func(p contract.PathPolicy, path string) int {
		return strings.Compare(p.Path, path)
	})
	if !found || eff.Paths[i].Access != contract.AccessWritable || eff.Paths[i].Protected {
		rs.add(CodeReproducerPath).path(rec.Reproducer.Path)
	}
}

func oracleDeltas(in []Delta) []oracle.Delta {
	out := make([]oracle.Delta, len(in))
	for i := range in {
		d := &in[i]
		out[i] = oracle.Delta{
			Case: d.Case, Boundary: d.Boundary, Record: d.Record, Operation: d.Operation, Field: d.Field,
			Before: d.Before.value(), After: d.After.value(),
		}
	}
	return out
}

// value converts to what oracle.Delta holds: nil, bool, string or json.Number.
func (s *Scalar) value() any {
	switch s.Kind {
	case KindBool:
		return s.Text == "true"
	case KindString:
		return s.Text
	case KindNumber:
		return json.Number(s.Text)
	default:
		return nil
	}
}

// ErrNotAuthorized is wrapped by every [*RefusalError].
var ErrNotAuthorized = errors.New("fix: not authorized")

// Is makes errors.Is(err, ErrNotAuthorized) true for a refusal.
func (e *RefusalError) Is(target error) bool { return target == ErrNotAuthorized }
