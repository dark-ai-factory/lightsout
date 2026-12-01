// Copyright 2026 The Lightsout Authors
// SPDX-License-Identifier: Apache-2.0

package candidate

import (
	"cmp"
	"context"
	"errors"
	"fmt"
	"maps"
	"slices"
	"strings"

	"github.com/elliott-davis/lightsout/internal/contract"
	"github.com/elliott-davis/lightsout/internal/switches"
)

// Leg is one configuration of the PIP-5 matrix: the Union gates run against every leg of a train, so a feature
// that only works with its neighbours on, or off, is caught before it can reach a release.
type Leg string

// Legs, in the fixed order of the matrix.
const (
	// LegReleaseDefaults is every switch at its release default.
	LegReleaseDefaults Leg = "release-defaults"
	// LegAllOn has every accepted switch on, and the prerequisites they need.
	LegAllOn Leg = "all-on"
	// LegAllOff has every accepted switch off, and the prerequisites they need.
	LegAllOff Leg = "all-off"
	// LegExact is the proposed configuration, which is what the release will be.
	LegExact Leg = "exact"
)

// Legs returns the legs in their fixed order.
func Legs() []Leg { return []Leg{LegReleaseDefaults, LegAllOn, LegAllOff, LegExact} }

func (l Leg) rank() int { return slices.Index(Legs(), l) }

// CodeNotSwitchable marks an accepted switch that has no on and off variant to set: it is not a boolean flag with
// exactly one true variant and exactly one false variant, defined by flagd.
const CodeNotSwitchable Code = "not-switchable"

// CodeUnacceptedSwitch marks an exact proposal that sets a switch no accepted feature owns to anything but its
// release default (resolved and untargeted) or, for a boolean switch, off: only an accepted switch may be turned on,
// and no dependency exempts one (PIP-5, SEC-11).
const CodeUnacceptedSwitch Code = "unaccepted-switch"

// CodeUnsatisfiableExtreme marks an all-on or all-off leg that a dependency makes unsatisfiable. Every dependency is
// caller-supplied in v1, so the leg is rejected rather than left without a manifest, or a proposal could drop a leg
// PIP-5 requires (PIP-5, SEC-11). WI-26a may make it informational again for dependencies from the plan. The detail
// is the closure codes (UnsatConflictsAccepted, UnsatConflictsPrerequisite, UnsatUnacceptedPrerequisite).
const CodeUnsatisfiableExtreme Code = "unsatisfiable-extreme"

// Unsatisfiable codes, which are static: the repository's switch names are never in them.
const (
	// UnsatConflictsAccepted says a dependency requires an accepted switch to have the value the leg does not give it.
	UnsatConflictsAccepted = "conflicts-with-accepted-switch"
	// UnsatConflictsPrerequisite says two dependencies require different values of one switch.
	UnsatConflictsPrerequisite = "conflicts-with-prerequisite"
	// UnsatUnacceptedPrerequisite says the closure would turn on a switch no accepted feature owns, which no leg may do.
	UnsatUnacceptedPrerequisite = "unaccepted-prerequisite"
)

// Proposal is an explicit configuration: the variant of each switch it sets. A switch not in it keeps its release
// default. A non-nil Proposal with no values is the release-defaults configuration.
type Proposal struct {
	Values map[string]string
}

// MatrixInput is everything [BuildMatrix] needs: an [Input] without a Proposal, the keys of the accepted
// features' switches and the exact proposal.
type MatrixInput struct {
	Input
	// Accepted are the distinct switch keys of the accepted features, at most [MaxProposal]. It must not be nil;
	// it may be empty (a train of a proposal alone).
	Accepted []string
	// Exact is the proposed configuration. nil means the factory default: every accepted switch on, the same as
	// the all-on leg. A non-nil Exact with no values is release defaults, not all-on.
	Exact *Proposal
}

// MatrixRejectError is returned by [BuildMatrix] when a leg that must be built was rejected: release-defaults,
// exact, all-on or all-off. An all-on or all-off leg whose dependencies are unsatisfiable is rejected with
// [CodeUnsatisfiableExtreme]. Legs holds the [RejectError] of each.
type MatrixRejectError struct {
	Legs map[Leg]*RejectError
}

// Error prints the legs and their reasons, each clipped and quoted like [RejectError.Error].
func (e *MatrixRejectError) Error() string {
	var b strings.Builder
	b.WriteString("candidate matrix rejected")
	for _, l := range slices.SortedFunc(maps.Keys(e.Legs), func(a, b Leg) int { return cmp.Compare(a.rank(), b.rank()) }) {
		b.WriteString("; " + string(l) + ": " + strings.TrimPrefix(e.Legs[l].Error(), "candidate rejected; "))
	}
	return b.String()
}

// Has reports whether any leg has a kept reason with the code.
func (e *MatrixRejectError) Has(c Code) bool {
	for _, re := range e.Legs {
		if re.Has(c) {
			return true
		}
	}
	return false
}

// Matrix is the manifests of the four legs. Legs with identical configurations share one manifest, so the gates run
// once for them. An unsatisfiable all-on or all-off leg has no manifest: [BuildMatrix] rejects such a leg, so one
// only comes from [MatrixOf] (stored rows), and [QualifyMatrix] blocks it.
type Matrix struct {
	legs  map[Leg]Manifest
	unsat map[Leg][]string
	// variants are the resolved on and off variants of the accepted keys of a built matrix. A matrix rebuilt by
	// [MatrixOf] has none.
	variants map[string]OnOff
}

// OnOff are the names of the variants that switch a boolean flag on and off.
type OnOff struct {
	On, Off string
}

// SwitchVariants returns the on and off variant of each accepted switch that has both, for a matrix made by
// [BuildMatrix]. A matrix rebuilt by [MatrixOf] returns nil: the names are not part of a manifest.
func (mx Matrix) SwitchVariants() map[string]OnOff { return maps.Clone(mx.variants) }

// Leg returns the manifest of the leg, or false for an unsatisfiable one.
func (mx Matrix) Leg(l Leg) (Manifest, bool) {
	m, ok := mx.legs[l]
	return m, ok
}

// Unsatisfiable returns why the leg has no manifest: static codes, or nil for a built leg.
func (mx Matrix) Unsatisfiable(l Leg) []string { return slices.Clone(mx.unsat[l]) }

// Exact returns the manifest of the proposed configuration.
func (mx Matrix) Exact() Manifest { return mx.legs[LegExact] }

// Manifests returns the distinct manifests, sorted by ID.
func (mx Matrix) Manifests() []Manifest {
	seen := map[string]bool{}
	var out []Manifest
	for l := range mx.legs {
		m := mx.legs[l]
		if !seen[m.id] {
			seen[m.id] = true
			out = append(out, m)
		}
	}
	slices.SortFunc(out, func(a, b Manifest) int { return strings.Compare(a.id, b.id) })
	return out
}

// LegsOf returns the legs whose manifest has the ID, in matrix order.
func (mx Matrix) LegsOf(id string) []Leg {
	var out []Leg
	for _, l := range Legs() {
		if m, ok := mx.legs[l]; ok && m.id == id {
			out = append(out, l)
		}
	}
	return out
}

// MatrixOf rebuilds a matrix from storage. It checks what [BuildMatrix] guarantees, so a damaged or mixed set of
// manifests is refused: release-defaults and exact are required, all-on and all-off are each built or
// unsatisfiable and never both, every leg pins the same forge, repo, source, artifact, policy, flag set, release
// defaults and dependencies, and the release-defaults leg has exactly its own release defaults as values.
func MatrixOf(legs map[Leg]Manifest, unsat map[Leg][]string) (Matrix, error) {
	bad := func(format string, args ...any) (Matrix, error) {
		return Matrix{}, fmt.Errorf("%w: matrix: %s", ErrInvalidInput, fmt.Sprintf(format, args...))
	}
	for l := range legs {
		if l.rank() < 0 {
			return bad("unknown leg")
		}
	}
	for l, codes := range unsat {
		if l != LegAllOn && l != LegAllOff {
			return bad("only all-on and all-off can be unsatisfiable")
		}
		if len(codes) == 0 {
			return bad("an unsatisfiable leg needs a reason")
		}
		if _, built := legs[l]; built {
			return bad("%s is both built and unsatisfiable", l)
		}
	}
	for _, l := range []Leg{LegReleaseDefaults, LegExact} {
		if _, ok := legs[l]; !ok {
			return bad("%s is missing", l)
		}
	}
	for _, l := range []Leg{LegAllOn, LegAllOff} {
		_, built := legs[l]
		if !built && len(unsat[l]) == 0 {
			return bad("%s is neither built nor unsatisfiable", l)
		}
	}
	first := legs[LegReleaseDefaults]
	for l := range legs {
		m := legs[l]
		switch {
		case m.id == "":
			return bad("%s is the zero manifest", l)
		case m.forge != first.forge || m.repo != first.repo || m.source != first.source || m.artifact != first.artifact:
			return bad("%s pins another forge, repo, source or artifact", l)
		case m.policy.Revision != first.policy.Revision || m.policy.InstallRevision != first.policy.InstallRevision ||
			!slices.Equal(m.policy.UnionGates, first.policy.UnionGates):
			return bad("%s pins another policy", l)
		case m.flagSet != first.flagSet:
			return bad("%s pins another flag set", l)
		case !slices.Equal(m.defaults, first.defaults):
			return bad("%s has other release defaults", l)
		case !slices.Equal(m.deps, first.deps):
			return bad("%s has other dependencies", l)
		}
	}
	if !slices.Equal(first.flags, first.defaults) {
		return bad("release-defaults does not have its own release defaults as values")
	}
	mx := Matrix{legs: maps.Clone(legs), unsat: map[Leg][]string{}}
	for l, codes := range unsat {
		mx.unsat[l] = slices.Clone(codes)
	}
	return mx, nil
}

func checkMatrixInput(trees TreeReader, verifier ArtifactVerifier, in MatrixInput) error {
	switch {
	case in.Proposal != nil:
		return invalid("a matrix input has no Proposal: set Accepted and Exact")
	case in.Accepted == nil:
		return invalid("accepted switches are required, even if empty")
	case len(in.Accepted) > MaxProposal:
		return invalid("too many accepted switches")
	case in.Exact != nil && in.Exact.Values == nil:
		return invalid("an exact proposal needs values, even if empty")
	}
	if err := checkInput(trees, verifier, in.Input); err != nil {
		return err
	}
	seen := make(map[string]bool, len(in.Accepted))
	for _, k := range in.Accepted {
		if k == "" || len(k) > maxKey || !validUTF8(k) || seen[k] {
			return invalid("accepted switches must be distinct keys of at most 1024 bytes")
		}
		seen[k] = true
	}
	if in.Exact != nil {
		for k, v := range in.Exact.Values {
			if len(k) > maxKey || len(v) > maxKey {
				return invalid("a proposed key or variant is too long")
			}
		}
	}
	return nil
}

// onOff returns the variant names of the key's on and off values, or false when the key is not switchable: it
// needs a flagd definition with exactly one variant whose value is JSON true and exactly one whose value is JSON
// false. Variant values decide, never the names.
func onOff(sw switches.Switch) (on, off string, ok bool) {
	if sw.Status() == switches.StatusConflicting {
		return "", "", false
	}
	def := firstFlagd(sw)
	if def == nil {
		return "", "", false
	}
	nOn, nOff := 0, 0
	for name, v := range def.Variants {
		switch v {
		case true:
			nOn++
			on = name
		case false:
			nOff++
			off = name
		}
	}
	if nOn != 1 || nOff != 1 || on == "" || off == "" {
		return "", "", false
	}
	return on, off, true
}

// SwitchOnOff returns the variant names of the switch's on and off values, by the same rule the PIP-5 matrix uses: a
// flagd definition with exactly one variant whose value is JSON true and exactly one whose value is JSON false, and
// no conflict. Anything else is not ok. Acceptance serves the on variant (PIP-3).
func SwitchOnOff(sw switches.Switch) (on, off string, ok bool) { return onOff(sw) }

// BuildMatrix builds the four manifests of the PIP-5 matrix from one verified artifact and one read of the tree.
//
// Each accepted key is set to its on variant in the all-on leg and its off variant in the all-off leg. A key that is
// not boolean with one true and one false variant is not switchable and rejects the legs that set it. The
// prerequisite closure then adds what the dependencies require: when a dependency's trigger has the value it names
// in the leg, the switch it requires is set to the required variant, repeatedly, each key at most once. A leg whose
// closure needs an accepted switch at the other value, or one switch at two values, or would turn on a switch no
// accepted feature owns, is unsatisfiable. Every dependency is caller-supplied in v1, so an unsatisfiable extreme is
// a rejection of that leg with [CodeUnsatisfiableExtreme] and the closure codes in its detail, not a leg left without
// a manifest (PIP-5, SEC-11). Release-defaults and exact are built as they are: a dependency their values break is
// a rejection, as in [Build].
//
// A leg that is rejected makes the result a [*MatrixRejectError]. A malformed input wraps
// [ErrInvalidInput]. Infrastructure errors are returned wrapped.
func BuildMatrix(ctx context.Context, trees TreeReader, verifier ArtifactVerifier, in MatrixInput) (Matrix, error) {
	if err := checkMatrixInput(trees, verifier, in); err != nil {
		return Matrix{}, err
	}
	b, err := prepare(ctx, trees, verifier, in.Input)
	if err != nil {
		return Matrix{}, err
	}
	lb := &legBuilder{b: b, rejected: map[Leg]*RejectError{}, built: map[Leg]Manifest{}}
	if berr := lb.build(LegReleaseDefaults, nil); berr != nil {
		return Matrix{}, berr
	}
	if berr := lb.setAcceptedLegs(in); berr != nil {
		return Matrix{}, berr
	}
	// Every leg must be built: an unsatisfiable extreme is a rejection too.
	if len(lb.rejected) > 0 {
		return Matrix{}, &MatrixRejectError{Legs: lb.rejected}
	}
	mx, err := MatrixOf(lb.built, nil)
	if err != nil {
		return Matrix{}, err
	}
	mx.variants = lb.variants
	return mx, nil
}

// legBuilder collects the outcome of each leg of one matrix.
type legBuilder struct {
	b        *builder
	rejected map[Leg]*RejectError
	built    map[Leg]Manifest
	variants map[string]OnOff
}

// build builds one leg: a rejection is recorded, any other error is returned.
func (lb *legBuilder) build(l Leg, values map[string]string) error {
	m, err := lb.b.manifest(values)
	var re *RejectError
	switch {
	case errors.As(err, &re):
		lb.rejected[l] = re
		return nil
	case err != nil:
		return fmt.Errorf("build %s leg: %w", l, err)
	}
	lb.built[l] = m
	return nil
}

// switchValues resolves the on and off variant of every accepted key. A key that has none is a reason, and the
// legs that set it are rejected.
func (b *builder) switchValues(accepted []string) (on, off map[string]string, bad reasons) {
	on, off = map[string]string{}, map[string]string{}
	if !b.flagsOK {
		return on, off, nil
	}
	for _, key := range accepted {
		sw, known := b.set.Switches[key]
		if !known {
			bad.add(CodeUnknownFlag, key, "")
			continue
		}
		onV, offV, ok := onOff(sw)
		if !ok {
			bad.add(CodeNotSwitchable, key, "")
			continue
		}
		on[key], off[key] = onV, offV
	}
	return on, off, bad
}

// setAcceptedLegs builds the all-on, all-off and exact legs.
func (lb *legBuilder) setAcceptedLegs(in MatrixInput) error {
	exactDone := false
	on, off, bad := lb.b.switchValues(in.Accepted)
	lb.variants = map[string]OnOff{}
	for k, v := range on {
		lb.variants[k] = OnOff{On: v, Off: off[k]}
	}
	if in.Exact != nil {
		if un := lb.b.unacceptedSwitches(in.Accepted, in.Exact.Values); len(un) > 0 {
			var re *RejectError
			if !errors.As(un.err(), &re) {
				return errors.New("candidate: no rejection for an unaccepted switch")
			}
			lb.rejected[LegExact] = re
			exactDone = true
		}
	}
	if len(bad) > 0 {
		var re *RejectError
		if !errors.As(bad.err(), &re) {
			return errors.New("candidate: no rejection for a non-switchable key")
		}
		lb.rejected[LegAllOn], lb.rejected[LegAllOff] = re, re
		if in.Exact == nil {
			lb.rejected[LegExact] = re
			return nil
		}
		if exactDone {
			return nil
		}
		return lb.build(LegExact, in.Exact.Values)
	}
	// A default exact proposal is all-on. If all-on is unsatisfiable it is built as the raw values, so the broken
	// dependency is reported by the same check as any other.
	exact := maps.Clone(on)
	for _, side := range []struct {
		leg    Leg
		values map[string]string
	}{{LegAllOn, on}, {LegAllOff, off}} {
		values, codes := lb.b.closure(in.Accepted, side.values)
		if len(codes) > 0 {
			var rs reasons
			rs.add(CodeUnsatisfiableExtreme, "", strings.Join(codes, ","))
			var re *RejectError
			if !errors.As(rs.err(), &re) {
				return errors.New("candidate: no rejection for an unsatisfiable extreme")
			}
			lb.rejected[side.leg] = re
			continue
		}
		if side.leg == LegAllOn {
			exact = values
		}
		if err := lb.build(side.leg, values); err != nil {
			return err
		}
	}
	if in.Exact != nil {
		exact = in.Exact.Values
	}
	if exactDone {
		return nil
	}
	return lb.build(LegExact, exact)
}

// unacceptedSwitches are the proposed values of switches no accepted feature owns that are not what the switch
// already has or an explicit off: the release default variant when it is resolved and untargeted, or the off variant
// of a boolean switch (exemptUnaccepted). A dependency never exempts a key: the caller supplies every dependency
// today, so a dormant or firing one cannot turn an unaccepted switch on (PIP-5, SEC-11). A key or variant the tree
// lacks is left to the build, which rejects it with its own code.
func (b *builder) unacceptedSwitches(accepted []string, values map[string]string) reasons {
	var out reasons
	if !b.flagsOK {
		return out
	}
	var throwaway reasons
	defaults, err := resolve(b.set, nil, &throwaway)
	if err != nil {
		return out
	}
	for _, key := range slices.Sorted(maps.Keys(values)) {
		sw, known := b.set.Switches[key]
		if slices.Contains(accepted, key) || !known || !hasVariant(sw, values[key]) {
			continue
		}
		if b.exemptUnaccepted(sw, defaults, key, values[key]) {
			continue
		}
		out.add(CodeUnacceptedSwitch, key, "")
	}
	return out
}

// exemptUnaccepted reports whether an unaccepted switch may have the variant v: it is the release default when that
// is resolved and untargeted (valueIn), or the off variant of a boolean switch.
func (b *builder) exemptUnaccepted(sw switches.Switch, defaults resolved, key, v string) bool {
	if d := valueIn(b.set, defaults, nil, key); d != "" && d == v {
		return true
	}
	_, off, ok := onOff(sw)
	return ok && off == v
}

// closure applies the prerequisite closure to the leg's values. It returns the closed values, or the codes why the
// leg is unsatisfiable (the caller rejects the leg with [CodeUnsatisfiableExtreme]). The leg's values are not changed. A key the closure adds that no accepted feature owns and
// that is not exempt (exemptUnaccepted) makes the leg unsatisfiable with UnsatUnacceptedPrerequisite, so no leg turns
// on a switch no feature earned.
func (b *builder) closure(accepted []string, values map[string]string) (map[string]string, []string) {
	out := maps.Clone(values)
	if out == nil {
		out = map[string]string{}
	}
	if len(b.in.Dependencies) > MaxDependencies {
		return out, nil // the leg's build rejects it as too many dependencies
	}
	var throwaway reasons
	defaults, err := resolve(b.set, nil, &throwaway)
	if err != nil {
		defaults = resolved{}
	}
	sorted := slices.Clone(b.in.Dependencies)
	slices.SortFunc(sorted, compareDeps)
	sorted = slices.DeleteFunc(sorted, func(d Dependency) bool { return !b.validDependency(d) }) // the build rejects those
	// The closure does not depend on the order of the dependencies. First it runs to a fixed point over the
	// dependencies whose trigger is set explicitly in the leg. Then it applies those whose trigger is still at its
	// release default, and runs the first phase again. Each pass reads a snapshot, so a dependency applied earlier in
	// the pass cannot change what a later one sees. Last, every dependency is checked against the closed values.
	for range 2*len(sorted) + 2 {
		explicit := b.closePass(sorted, out, defaults, true)
		if !explicit {
			if !b.closePass(sorted, out, defaults, false) {
				break
			}
		}
	}
	var codes []string
	for _, key := range slices.Sorted(maps.Keys(out)) {
		if _, in := values[key]; in || slices.Contains(accepted, key) {
			continue
		}
		if !b.exemptUnaccepted(b.set.Switches[key], defaults, key, out[key]) {
			codes = appendCode(codes, UnsatUnacceptedPrerequisite)
		}
	}
	for _, d := range sorted {
		if valueIn(b.set, defaults, out, d.Switch) != d.When {
			continue
		}
		cur := valueIn(b.set, defaults, out, d.Requires)
		switch {
		case cur == d.Is:
		case slices.Contains(accepted, d.Requires) && values[d.Requires] == cur:
			codes = appendCode(codes, UnsatConflictsAccepted)
		default:
			codes = appendCode(codes, UnsatConflictsPrerequisite)
		}
	}
	slices.Sort(codes)
	return out, codes
}

// closePass applies, against a snapshot of out, every dependency whose trigger has the value it names and whose
// required switch is not set yet: with explicitOnly, those whose trigger is set in out, otherwise those whose trigger
// is not (it is at its release default). The first of the sorted dependencies wins a key. It reports whether a key was set.
func (b *builder) closePass(sorted []Dependency, out map[string]string, defaults resolved, explicitOnly bool) bool {
	snapshot := maps.Clone(out)
	changed := false
	for _, d := range sorted {
		if _, set := snapshot[d.Switch]; set != explicitOnly {
			continue
		}
		if valueIn(b.set, defaults, snapshot, d.Switch) != d.When {
			continue
		}
		if _, set := out[d.Requires]; !set {
			out[d.Requires] = d.Is
			changed = true
		}
	}
	return changed
}

func appendCode(codes []string, c string) []string {
	if slices.Contains(codes, c) {
		return codes
	}
	return append(codes, c)
}

// validDependency reports whether the dependency names switches of the tree and variants they have: the others are
// rejected by the build.
func (b *builder) validDependency(d Dependency) bool {
	trigger, okT := b.set.Switches[d.Switch]
	required, okR := b.set.Switches[d.Requires]
	return okT && okR && d.Switch != d.Requires && hasVariant(trigger, d.When) && hasVariant(required, d.Is)
}

// valueIn is the variant a switch has in a leg: the leg's own, else the release default when it is known.
func valueIn(set switches.Set, defaults resolved, leg map[string]string, key string) string {
	if v, ok := leg[key]; ok {
		return v
	}
	if fv, ok := defaults.byKey[key]; ok && fv.Mode == ModeDefined {
		if def := firstFlagd(set.Switches[key]); def != nil && !def.HasTargeting {
			return fv.Variant
		}
	}
	return ""
}

// MatrixQualification is the verdict on a whole matrix.
type MatrixQualification struct {
	Verdict Verdict
	// Exact is the ID of the exact manifest.
	Exact string
	// Legs is one entry per leg, in matrix order.
	Legs []LegQualification
	// Failing are the distinct configurations with a failing mandatory gate.
	Failing []FailingConfiguration
	Reasons []string
}

// LegQualification is one leg's result. An unsatisfiable leg (from [MatrixOf]) has no manifest and a zero Q: it is
// neither green nor pending, and it blocks.
type LegQualification struct {
	Leg           Leg
	Manifest      string
	Unsatisfiable []string
	Q             Qualification
}

// FailingConfiguration is a configuration with failing gates, and the legs that share it.
type FailingConfiguration struct {
	Legs     []Leg
	Manifest string
	Gates    []contract.GateRef
}

// Reasons a [MatrixQualification] gives, besides those of [Qualify].
const (
	ReasonFailingConfiguration = "failing-configuration"
	// ReasonMixedProposalFailed says the exact proposal fails although all-on and all-off are both built and green:
	// the proposed mix is what breaks.
	ReasonMixedProposalFailed = "mixed-proposal-failed"
	// ReasonUnsatisfiableExtreme says an extreme has no manifest because its dependencies are unsatisfiable. It blocks:
	// every dependency is caller-supplied in v1, so a dropped leg must not qualify (PIP-5, SEC-11). [BuildMatrix]
	// rejects such a matrix, so this only arises from a matrix rebuilt by [MatrixOf].
	ReasonUnsatisfiableExtreme = "unsatisfiable-extreme"
)

// QualifyMatrix qualifies every distinct manifest of the matrix once, against the same results, and combines the
// legs. Legs that share a manifest share its evidence. The verdict is an error if any leg is an error, else blocked
// if any leg is blocked or unsatisfiable, else pending if any leg is pending, else qualified. An unsatisfiable leg is
// never green and never pending: it blocks even when every built leg is green or pending.
func QualifyMatrix(mx Matrix, eff *contract.Effective, results []Result) MatrixQualification {
	mq := MatrixQualification{Exact: mx.Exact().id}
	// A matrix always has its release-defaults and exact manifests: one without them (a zero Matrix) is nothing to
	// qualify, and must never read as qualified.
	_, hasDefaults := mx.Leg(LegReleaseDefaults)
	_, hasExact := mx.Leg(LegExact)
	if !hasDefaults || !hasExact {
		mq.Verdict, mq.Reasons = VerdictError, []string{ReasonInvalidManifest}
		return mq
	}
	byID := map[string]Qualification{}
	manifests := mx.Manifests()
	for i := range manifests {
		byID[manifests[i].id] = Qualify(manifests[i], eff, results)
	}
	var reasons []string
	addReason := func(r string) {
		if !slices.Contains(reasons, r) {
			reasons = append(reasons, r)
		}
	}
	for _, l := range Legs() {
		lq := LegQualification{Leg: l}
		if m, ok := mx.Leg(l); ok {
			lq.Manifest, lq.Q = m.id, byID[m.id]
		} else {
			lq.Unsatisfiable = mx.Unsatisfiable(l)
			if len(lq.Unsatisfiable) > 0 {
				addReason(ReasonUnsatisfiableExtreme)
			}
		}
		mq.Legs = append(mq.Legs, lq)
	}
	for i := range manifests {
		m := &manifests[i]
		q := byID[m.id]
		for _, r := range q.Reasons {
			if r != ReasonFailingExactConfig {
				addReason(r)
			}
		}
		if len(q.Failing) == 0 {
			continue
		}
		legs := mx.LegsOf(m.id)
		mq.Failing = append(mq.Failing, FailingConfiguration{Legs: legs, Manifest: m.id, Gates: slices.Clone(q.Failing)})
		if m.id == mq.Exact {
			addReason(ReasonFailingExactConfig)
		} else {
			addReason(ReasonFailingConfiguration)
		}
	}
	slices.SortFunc(mq.Failing, func(a, b FailingConfiguration) int { return cmp.Compare(a.Legs[0].rank(), b.Legs[0].rank()) })
	if exact := byID[mq.Exact]; len(exact.Failing) > 0 && extremeGreen(mx, byID, LegAllOn) && extremeGreen(mx, byID, LegAllOff) {
		addReason(ReasonMixedProposalFailed)
	}
	mq.Verdict = combine(mq.Legs)
	mq.Reasons = reasons
	return mq
}

// combine is the verdict of the legs: an error if any is, else blocked, else pending, else qualified. A leg with no
// manifest has no verdict of its own, but an unsatisfiable one blocks.
func combine(legs []LegQualification) Verdict {
	has := map[Verdict]bool{}
	for i := range legs {
		if legs[i].Manifest != "" {
			has[legs[i].Q.Verdict] = true
		} else if len(legs[i].Unsatisfiable) > 0 {
			has[VerdictBlocked] = true
		}
	}
	for _, v := range []Verdict{VerdictError, VerdictBlocked, VerdictPending} {
		if has[v] {
			return v
		}
	}
	return VerdictQualified
}

// extremeGreen reports whether the leg is built and qualified.
func extremeGreen(mx Matrix, byID map[string]Qualification, l Leg) bool {
	m, ok := mx.Leg(l)
	return ok && byID[m.id].Verdict == VerdictQualified
}
