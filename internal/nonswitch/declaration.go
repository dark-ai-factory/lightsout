// Copyright 2026 The Lightsout Authors
// SPDX-License-Identifier: Apache-2.0

package nonswitch

import (
	"errors"
	"fmt"
	"regexp"
	"slices"
	"strings"
	"unicode"
	"unicode/utf8"

	"github.com/elliott-davis/lightsout/internal/oracle"
	"github.com/elliott-davis/lightsout/internal/pathglob"
	"github.com/elliott-davis/lightsout/internal/review"
	"github.com/elliott-davis/lightsout/internal/shape"
)

// Limits on a declaration. They bound untrusted plan data.
const (
	maxChange      = 256
	maxRationale   = 4096
	maxText        = 2048
	maxPaths       = 64
	maxEffects     = 32
	maxSteps       = 32
	maxCallers     = 256
	maxRolloutList = 256
	maxIdentifier  = 256
)

// Category is the kind of non-switchable change.
type Category string

// Categories.
const (
	CategorySchema        Category = "schema"
	CategoryData          Category = "data"
	CategoryProto         Category = "proto"
	CategoryAPI           Category = "api"
	CategoryConfiguration Category = "configuration"
	CategoryDependency    Category = "dependency"
)

func (c Category) valid() bool {
	switch c {
	case CategorySchema, CategoryData, CategoryProto, CategoryAPI, CategoryConfiguration, CategoryDependency:
		return true
	default:
		return false
	}
}

// RecoveryKind says how the change is undone or repaired.
type RecoveryKind string

// Recovery kinds.
const (
	RecoveryRollback RecoveryKind = "rollback"
	RecoveryForward  RecoveryKind = "forward"
)

// Phase is the phase of a migration. A migration ships as separate expand and contract trains.
type Phase string

// Phases.
const (
	PhaseExpand   Phase = "expand"
	PhaseContract Phase = "contract"
)

// Recovery is the rollback or forward-recovery plan.
type Recovery struct {
	Kind RecoveryKind
	// Steps are in order.
	Steps []string
}

// Migration ties a change to one expand/contract migration.
type Migration struct {
	ID    string
	Phase Phase
}

// Declaration is the plan's declaration that a change is non-switchable (PIP-9). It is untrusted plan data: it is
// validated with [Declaration.Validate] and every string in it is raw text.
type Declaration struct {
	// Change and PR name the change the declaration is for.
	Change    string
	PR        int
	Category  Category
	Rationale string
	// Paths are pathglob patterns the change is isolated to. Every changed path must match one (INT-18).
	Paths []string
	// Effects are the effects of the change. Callers are the affected callers, and RolloutOrder the order they roll
	// out in. Recovery is the rollback or forward-recovery plan.
	Effects      []string
	Callers      []string
	RolloutOrder []string
	Recovery     Recovery
	Migration    *Migration
}

// Clone returns a deep copy of the declaration, or nil for nil.
func (d *Declaration) Clone() *Declaration {
	if d == nil {
		return nil
	}
	c := cloneDeclaration(d)
	return &c
}

// ErrInvalidDeclaration is wrapped by every [DeclarationError].
var ErrInvalidDeclaration = errors.New("nonswitch: invalid declaration")

// DeclarationError says which field of a declaration is invalid and why. It never echoes the field's value, which is
// untrusted.
type DeclarationError struct {
	Field  string
	Reason string
}

func (e *DeclarationError) Error() string {
	return "nonswitch: invalid declaration: " + e.Field + ": " + e.Reason
}

// Unwrap returns [ErrInvalidDeclaration].
func (e *DeclarationError) Unwrap() error { return ErrInvalidDeclaration }

func bad(field, reason string) error { return &DeclarationError{Field: field, Reason: reason} }

var migrationID = regexp.MustCompile(`^[a-z0-9][a-z0-9._-]{0,63}$`)

// Validate fails closed: it returns a *[DeclarationError] for the first field that is out of bounds.
func (d *Declaration) Validate() error {
	switch {
	case d == nil:
		return bad("declaration", "missing")
	case len(d.Change) > maxChange || !validToken(d.Change):
		return bad("change", "must be 1 to 256 bytes of valid text without whitespace or control characters")
	case d.PR < 1:
		return bad("pr", "must be at least 1")
	case !d.Category.valid():
		return bad("category", "unknown category")
	}
	if !validText(d.Rationale, maxRationale) {
		return bad("rationale", "must be non-blank text of at most 4096 bytes")
	}
	if err := validatePaths(d.Paths); err != nil {
		return err
	}
	if err := validTexts("effects", d.Effects, 1, maxEffects); err != nil {
		return err
	}
	if d.Recovery.Kind != RecoveryRollback && d.Recovery.Kind != RecoveryForward {
		return bad("recovery.kind", "unknown recovery kind")
	}
	if err := validTexts("recovery.steps", d.Recovery.Steps, 1, maxSteps); err != nil {
		return err
	}
	if err := validIdentifiers("callers", d.Callers, 0, maxCallers); err != nil {
		return err
	}
	if err := validIdentifiers("rolloutOrder", d.RolloutOrder, 1, maxRolloutList); err != nil {
		return err
	}
	if m := d.Migration; m != nil {
		if !migrationID.MatchString(m.ID) {
			return bad("migration.id", "must match [a-z0-9][a-z0-9._-]{0,63}")
		}
		if m.Phase != PhaseExpand && m.Phase != PhaseContract {
			return bad("migration.phase", "unknown phase")
		}
	}
	return nil
}

// validText reports whether s is a text item: valid UTF-8, no control character (C0 other than newline and tab,
// DEL, C1), no invisible format character (Cf) and not blank.
func validText(s string, limit int) bool {
	if len(s) < 1 || len(s) > limit || !utf8.ValidString(s) || strings.TrimSpace(s) == "" {
		return false
	}
	for _, r := range s {
		if r == '\n' || r == '\t' {
			continue
		}
		if unicode.IsControl(r) || unicode.Is(unicode.Cf, r) {
			return false
		}
	}
	return true
}

func validTexts(field string, items []string, lo, hi int) error {
	if len(items) < lo || len(items) > hi {
		return bad(field, fmt.Sprintf("must have %d to %d items", lo, hi))
	}
	for _, s := range items {
		if !validText(s, maxText) {
			return bad(field, "an item must be non-blank text of at most 2048 bytes")
		}
	}
	return nil
}

// validToken reports whether s is an identifier: 1 to 256 bytes of valid UTF-8 without whitespace, control
// characters or invisible format characters (Cf).
func validToken(s string) bool {
	return len(s) >= 1 && len(s) <= maxIdentifier && utf8.ValidString(s) &&
		!strings.ContainsFunc(s, func(r rune) bool { return unicode.IsSpace(r) || unicode.IsControl(r) || unicode.Is(unicode.Cf, r) })
}

func validIdentifiers(field string, items []string, lo, hi int) error {
	if len(items) < lo || len(items) > hi {
		return bad(field, fmt.Sprintf("must have %d to %d items", lo, hi))
	}
	seen := make(map[string]bool, len(items))
	for _, s := range items {
		if !validToken(s) {
			return bad(field, "an item must be 1 to 256 bytes without whitespace or control characters")
		}
		if seen[s] {
			return bad(field, "duplicate item")
		}
		seen[s] = true
	}
	return nil
}

func validatePaths(paths []string) error {
	if len(paths) < 1 || len(paths) > maxPaths {
		return bad("paths", "must have 1 to 64 patterns")
	}
	seen := make(map[string]bool, len(paths))
	for _, p := range paths {
		if _, err := pathglob.Compile(p); err != nil {
			return bad("paths", "an invalid pattern")
		}
		if seen[p] {
			return bad("paths", "duplicate pattern")
		}
		seen[p] = true
		first, _, _ := strings.Cut(p, "/")
		if strings.ContainsAny(first, "*?") {
			return bad("paths", "a pattern is too broad: its first segment must be literal")
		}
	}
	return nil
}

// jsonMigration and jsonDeclaration are the fixed-order encodings of a declaration.
type jsonMigration struct {
	ID    string `json:"id"`
	Phase string `json:"phase"`
}

func migrationJSON(m *Migration) *jsonMigration {
	if m == nil {
		return nil
	}
	return &jsonMigration{m.ID, string(m.Phase)}
}

// declarationJSON is the fixed-order encoding of a declaration.
type declarationJSON struct {
	Change        string         `json:"change"`
	PR            int            `json:"pr"`
	Category      string         `json:"category"`
	Rationale     string         `json:"rationale"`
	Paths         []string       `json:"paths"`
	Effects       []string       `json:"effects"`
	Callers       []string       `json:"callers"`
	RolloutOrder  []string       `json:"rolloutOrder"`
	RecoveryKind  string         `json:"recoveryKind"`
	RecoverySteps []string       `json:"recoverySteps"`
	Migration     *jsonMigration `json:"migration"`
}

// json returns the encoding with Paths, Effects and Callers sorted, because their order carries no meaning.
// RolloutOrder and the recovery steps keep their order.
func (d *Declaration) json() declarationJSON {
	return declarationJSON{
		d.Change, d.PR, string(d.Category), d.Rationale, sortedCopy(d.Paths), sortedCopy(d.Effects), sortedCopy(d.Callers),
		listCopy(d.RolloutOrder), string(d.Recovery.Kind), listCopy(d.Recovery.Steps), migrationJSON(d.Migration),
	}
}

// Digest returns "sha256:" and the hex digest of every field of the declaration, under its own domain. It is meant
// for a valid declaration: [Declaration.Validate] first.
func (d *Declaration) Digest() string {
	return "sha256:" + hexSum(canonical(declarationDomain, d.json()))
}

// Coverage is what the oracle could not observe, as disclosed to the owner. Reasons holds only oracle-incomplete and
// oracle-missing, sorted. Gaps are sorted by path, each with its Missing sorted. It binds the approval to the exact
// gap (see [Declaration.ImpactRevision]).
type Coverage struct {
	Reasons []oracle.Reason
	Gaps    []oracle.Gap
}

// CoverageOf returns the coverage of an oracle decision. It deep-copies and sorts, and never returns nil slices.
func CoverageOf(d *oracle.Decision) Coverage {
	c := Coverage{Reasons: []oracle.Reason{}, Gaps: []oracle.Gap{}}
	if d == nil {
		return c
	}
	c.Gaps = d.Gaps
	for _, r := range d.Reasons {
		if (r == oracle.ReasonOracleIncomplete || r == oracle.ReasonOracleMissing) && !slices.Contains(c.Reasons, r) {
			c.Reasons = append(c.Reasons, r)
		}
	}
	return c.normalized()
}

// normalized returns a deep copy of c with its reasons, gaps and missing observables sorted, never nil.
func (c Coverage) normalized() Coverage {
	out := Coverage{Reasons: sortedCopy(c.Reasons), Gaps: make([]oracle.Gap, 0, len(c.Gaps))}
	for _, g := range c.Gaps {
		out.Gaps = append(out.Gaps, oracle.Gap{Path: g.Path, Missing: sortedCopy(g.Missing)})
	}
	slices.SortFunc(out.Gaps, func(a, b oracle.Gap) int { return strings.Compare(a.Path, b.Path) })
	return out
}

type jsonGap struct {
	Path    string   `json:"path"`
	Missing []string `json:"missing"`
}

type jsonCoverage struct {
	Reasons []string  `json:"reasons"`
	Gaps    []jsonGap `json:"gaps"`
}

func coverageJSON(c Coverage) jsonCoverage {
	n := c.normalized()
	out := jsonCoverage{Reasons: make([]string, len(n.Reasons)), Gaps: make([]jsonGap, len(n.Gaps))}
	for i, r := range n.Reasons {
		out.Reasons[i] = string(r)
	}
	for i, g := range n.Gaps {
		m := make([]string, len(g.Missing))
		for j, o := range g.Missing {
			m[j] = string(o)
		}
		out.Gaps[i] = jsonGap{g.Path, m}
	}
	return out
}

// impactPayload is what the owner approves as the impact: the purpose tag, change ID, category, rationale, effects, isolation
// paths, migration and the coverage gap. The purpose tag keeps it distinct from a CON-8 lights-on impact digest.
type impactPayload struct {
	Purpose   string         `json:"purpose"`
	Change    string         `json:"change"`
	Category  string         `json:"category"`
	Rationale string         `json:"rationale"`
	Effects   []string       `json:"effects"`
	Paths     []string       `json:"paths"`
	Migration *jsonMigration `json:"migration"`
	Coverage  jsonCoverage   `json:"coverage"`
}

func (d *Declaration) impact(cov Coverage) impactPayload {
	return impactPayload{
		Purpose: "pip-9", Change: d.Change, Category: string(d.Category), Rationale: d.Rationale, Effects: sortedCopy(d.Effects),
		Paths: sortedCopy(d.Paths), Migration: migrationJSON(d.Migration), Coverage: coverageJSON(cov),
	}
}

// ImpactRevision returns "sha256:" and the hex digest of the impact the owner approves, including the coverage gap
// disclosed to them. A restored identical gap at the same head gives the same revision: the owner approved exactly
// that disclosed state.
func (d *Declaration) ImpactRevision(cov Coverage) string {
	return "sha256:" + hexSum(canonical(impactDomain, d.impact(cov)))
}

// RecoveryRevision returns "sha256:" and the hex digest of the recovery plan: its kind and its steps in order.
func (d *Declaration) RecoveryRevision() string {
	return "sha256:" + hexSum(canonical(recoveryDomain, struct {
		Kind  string   `json:"kind"`
		Steps []string `json:"steps"`
	}{string(d.Recovery.Kind), listCopy(d.Recovery.Steps)}))
}

// Isolation returns the declaration for [shape.PlanItem].NonSwitchable (INT-18), with the paths cloned.
func (d *Declaration) Isolation() *shape.NonSwitchable {
	return &shape.NonSwitchable{Paths: slices.Clone(d.Paths)}
}

// Approval returns the approval data for [review.Snapshot].NonSwitchable. It fails when the declaration is invalid,
// when h is not the history of this exact declaration, or when the generation is below 1.
func (d *Declaration) Approval(h History, cov Coverage) (review.Approval, error) {
	if err := d.Validate(); err != nil {
		return review.Approval{}, err
	}
	if h.Digest != d.Digest() {
		return review.Approval{}, errors.New("nonswitch: history is for another declaration")
	}
	if h.Generation < 1 {
		return review.Approval{}, errors.New("nonswitch: history generation below 1")
	}
	return review.Approval{
		Generation:       h.Generation,
		ImpactRevision:   d.ImpactRevision(cov),
		RecoveryRevision: d.RecoveryRevision(),
		Callers:          slices.Clone(d.Callers),
		RolloutOrder:     slices.Clone(d.RolloutOrder),
	}, nil
}
