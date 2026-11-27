// Copyright 2026 The Lightsout Authors
// SPDX-License-Identifier: Apache-2.0

package candidate

import (
	"cmp"
	"context"
	"crypto/sha256"
	"encoding/hex"
	"errors"
	"fmt"
	"maps"
	"regexp"
	"slices"
	"strings"
	"unicode"
	"unicode/utf8"

	"github.com/elliott-davis/lightsout/internal/contract"
	"github.com/elliott-davis/lightsout/internal/forge"
	"github.com/elliott-davis/lightsout/internal/switches"
)

const valueDomain = "lightsout/candidate/value/v1\n"

var (
	forgeToken = regexp.MustCompile(`^[a-z0-9-]{1,64}$`)
	commitSHA  = regexp.MustCompile(`^(?:[0-9a-f]{40}|[0-9a-f]{64})$`)
	sha256Ref  = regexp.MustCompile(`^sha256:[0-9a-f]{64}$`)
)

// maxText is the longest Builder or Evidence string.
const maxText = 256

func invalid(why string) error { return fmt.Errorf("%w: %s", ErrInvalidInput, why) }

// validRepo reports whether r looks like a stable repository ID: 1 to 256 bytes, with no '/', whitespace or
// control or format character.
func validRepo(r forge.RepoID) bool {
	s := string(r)
	if s == "" || len(s) > 256 || !utf8.ValidString(s) {
		return false
	}
	for _, c := range s {
		if c == '/' || unicode.IsSpace(c) || isHidden(c) {
			return false
		}
	}
	return true
}

// cleanText reports whether s is a non-blank string of at most [maxText] bytes with no control character.
func cleanText(s string) bool {
	if len(s) > maxText || !utf8.ValidString(s) || strings.TrimSpace(s) == "" {
		return false
	}
	return !strings.ContainsFunc(s, isHidden)
}

// isHidden reports whether r is a control or format character (zero-width, bidi, BOM), which can hide or
// reorder text.
func isHidden(r rune) bool { return unicode.IsControl(r) || unicode.Is(unicode.Cf, r) }

func checkInput(trees TreeReader, verifier ArtifactVerifier, in Input) error {
	switch {
	case !forgeToken.MatchString(in.Forge):
		return invalid("forge must be a lowercase token of 1 to 64 bytes")
	case !validRepo(in.Repo):
		return invalid("repo must be a stable ID of 1 to 256 bytes with no '/', whitespace, control or format character")
	case !commitSHA.MatchString(in.Source):
		return invalid("source must be a lowercase hex commit of 40 or 64 digits")
	case !sha256Ref.MatchString(in.ArtifactDigest):
		return invalid("artifact digest must be sha256: and 64 lowercase hex digits")
	case in.Policy == nil:
		return invalid("policy is required")
	case !commitSHA.MatchString(in.Policy.Revision):
		return invalid("policy revision must be a lowercase hex commit of 40 or 64 digits")
	case !commitSHA.MatchString(in.Policy.InstallRevision):
		return invalid("policy install revision must be a lowercase hex commit of 40 or 64 digits")
	case trees == nil:
		return invalid("tree reader is required")
	case verifier == nil:
		return invalid("artifact verifier is required")
	}
	for i := range in.Policy.UnionGates {
		if !validGate(in.Policy.UnionGates[i].Gate.GateRef) {
			return invalid("every union gate needs a producer, workflow, check and workflow revision commit")
		}
	}
	for k, v := range in.Proposal {
		if len(k) > maxKey || len(v) > maxKey {
			return invalid("a proposed key or variant is too long")
		}
	}
	for _, d := range in.Dependencies {
		if len(d.Switch) > maxKey || len(d.When) > maxKey || len(d.Requires) > maxKey || len(d.Is) > maxKey {
			return invalid("a dependency field is too long")
		}
	}
	return nil
}

// maxKey is the longest proposal key or variant and the longest Dependency field.
const maxKey = 1024

// cleanID reports whether s is a non-blank string of at most [maxKey] bytes, valid UTF-8, with no control
// character.
func cleanID(s string) bool {
	if len(s) > maxKey || !utf8.ValidString(s) || strings.TrimSpace(s) == "" {
		return false
	}
	return !strings.ContainsFunc(s, isHidden)
}

// validGate reports whether g is a usable gate identity: clean text IDs and a workflow revision that is a commit.
func validGate(g contract.GateRef) bool {
	return cleanID(g.ProducerID) && cleanID(string(g.WorkflowID)) && cleanID(g.CheckID) &&
		commitSHA.MatchString(g.WorkflowRevision)
}

// pinObligations returns the Union obligations of eff sorted by gate and without duplicates. A gate declared
// both mandatory and advisory is mandatory. [Build] and [Qualify] both use it, so they agree on the set.
func pinObligations(eff *contract.Effective) []Obligation {
	out := make([]Obligation, 0, len(eff.UnionGates))
	at := make(map[contract.GateRef]int, len(eff.UnionGates))
	for i := range eff.UnionGates {
		o := &eff.UnionGates[i]
		ref := o.Gate.GateRef
		if i, seen := at[ref]; seen {
			out[i].Mandatory = out[i].Mandatory || o.Gate.Mandatory
			continue
		}
		at[ref] = len(out)
		out = append(out, Obligation{Gate: ref, Mandatory: o.Gate.Mandatory})
	}
	slices.SortFunc(out, func(a, b Obligation) int { return compareGate(a.Gate, b.Gate) })
	return out
}

func compareGate(a, b contract.GateRef) int {
	return cmp.Or(
		cmp.Compare(a.ProducerID, b.ProducerID),
		cmp.Compare(a.WorkflowID, b.WorkflowID),
		cmp.Compare(a.CheckID, b.CheckID),
		cmp.Compare(a.WorkflowRevision, b.WorkflowRevision),
	)
}

// valueDigest hashes one variant value with its domain prefix.
func valueDigest(v any) (string, error) {
	b, err := encodeJSON(v)
	if err != nil {
		return "", fmt.Errorf("encode flag value: %w", err)
	}
	sum := sha256.Sum256(append([]byte(valueDomain), b...))
	return "sha256:" + hex.EncodeToString(sum[:]), nil
}

// Build pins the input into a [Manifest], or returns a [*RejectError] saying why it must not become a candidate.
//
// A malformed input wraps [ErrInvalidInput] and is returned before the verifier or the tree is consulted. An
// error from the tree reader, from [switches.Detect] or from a verifier that could not decide is returned wrapped,
// with no manifest. Everything else that PIP-14 forbids is gathered into one RejectError, so one run reports all of
// it. The flag resolution rules are in docs/design/candidate.md.
func Build(ctx context.Context, trees TreeReader, verifier ArtifactVerifier, in Input) (Manifest, error) {
	if err := checkInput(trees, verifier, in); err != nil {
		return Manifest{}, err
	}
	b, err := prepare(ctx, trees, verifier, in)
	if err != nil {
		return Manifest{}, err
	}
	return b.manifest(in.Proposal)
}

// builder is what every manifest of one source, artifact and policy shares: the verified provenance, the policy
// pin and the detected switches. [BuildMatrix] builds each leg from one builder, so the tree is read and the
// artifact verified once.
type builder struct {
	in   Input
	base Manifest
	set  switches.Set
	// rs are the reasons that hold for every manifest of the builder: a policy conflict, a denied artifact and
	// flag problems.
	rs reasons
	// flagsOK is false when the switch set has problems, so no value can be resolved.
	flagsOK bool
}

// prepare is the part of [Build] that does not depend on the proposal. The input has been checked.
func prepare(ctx context.Context, trees TreeReader, verifier ArtifactVerifier, in Input) (*builder, error) {
	b := &builder{in: in, base: Manifest{forge: in.Forge, repo: in.Repo, source: in.Source, artifact: in.ArtifactDigest}}

	if len(in.Policy.Conflicts) > 0 {
		b.rs.add(CodePolicyConflict, "", fmt.Sprintf("%d conflicts", len(in.Policy.Conflicts)))
	} else {
		b.base.policy = PolicyPin{Revision: in.Policy.Revision, InstallRevision: in.Policy.InstallRevision, UnionGates: pinObligations(in.Policy)}
	}

	prov, err := verify(ctx, verifier, ArtifactClaim{Forge: in.Forge, Repo: in.Repo, Source: in.Source, Digest: in.ArtifactDigest}, &b.rs)
	if err != nil {
		return nil, err
	}
	b.base.prov = prov

	tree, err := trees.Tree(ctx, in.Repo, in.Source)
	if err != nil {
		return nil, fmt.Errorf("read source tree: %w", err)
	}
	b.set, err = switches.Detect(ctx, tree, switches.DefaultLimits())
	if err != nil {
		return nil, fmt.Errorf("detect switches: %w", err)
	}
	// Opaque entries are not rejected: the ID pins Source, so a submodule bump changes it. Flags behind a gitlink
	// are a documented limit of the switches scan.
	if len(b.set.Problems) > 0 {
		b.rs.add(CodeFlagProblems, "", fmt.Sprintf("%d problems", len(b.set.Problems)))
		return b, nil
	}
	if b.base.flagSet, err = b.set.Digest(); err != nil {
		return nil, fmt.Errorf("digest switch set: %w", err)
	}
	b.flagsOK = true
	return b, nil
}

// manifest resolves the proposal against the builder's switches and seals the manifest, or returns the reasons it
// must be rejected. The shared reasons come first, so every manifest of the builder reports them.
func (b *builder) manifest(proposal map[string]string) (Manifest, error) {
	rs := slices.Clone(b.rs)
	m := b.base
	if b.flagsOK {
		res, err := resolve(b.set, proposal, &rs)
		if err != nil {
			return Manifest{}, err
		}
		m.defaults, m.flags = res.defaults, res.flags
		m.deps = checkDependencies(b.set, res, b.in.Dependencies, &rs)
	}
	if rerr := rs.err(); rerr != nil {
		return Manifest{}, rerr
	}
	sealed, err := seal(m)
	if err != nil {
		return Manifest{}, fmt.Errorf("encode canonical form: %w", err)
	}
	return sealed, nil
}

// verify asks the verifier about the claim. A denial, or provenance that does not match the claim, adds a reason.
// Any other error means the check could not be made and is returned.
func verify(ctx context.Context, v ArtifactVerifier, claim ArtifactClaim, rs *reasons) (Provenance, error) {
	p, err := v.VerifyArtifact(ctx, claim)
	switch {
	case errors.Is(err, ErrUnverifiedArtifact):
		rs.add(CodeUnverifiedArtifact, "", "verifier denied the artifact")
		return Provenance{}, nil
	case err != nil:
		return Provenance{}, fmt.Errorf("verify artifact: %w", err)
	}
	// Values are never echoed: they come from the verifier, not from this input.
	switch {
	case p.ArtifactClaim != claim:
		rs.add(CodeUnverifiedArtifact, "", "provenance is for another forge, repo, source or digest")
	case !cleanText(p.Builder):
		rs.add(CodeUnverifiedArtifact, "", "provenance has no usable builder")
	case !cleanText(p.Evidence):
		rs.add(CodeUnverifiedArtifact, "", "provenance has no usable evidence")
	default:
		return p, nil
	}
	return Provenance{}, nil
}

type resolved struct {
	defaults []FlagValue
	flags    []FlagValue
	byKey    map[string]FlagValue // resolved values; a conflicting key is absent
}

// firstFlagd returns the first flagd definition of sw. Definitions are sorted by path, so a manifest can sort
// before it.
func firstFlagd(sw switches.Switch) *switches.Definition {
	for i := range sw.Definitions {
		if sw.Definitions[i].Kind == switches.KindFlagd {
			return &sw.Definitions[i]
		}
	}
	return nil
}

func resolve(set switches.Set, proposal map[string]string, rs *reasons) (resolved, error) {
	res := resolved{byKey: make(map[string]FlagValue, len(set.Switches))}
	if len(proposal) > MaxProposal {
		rs.add(CodeTooManyProposals, "", fmt.Sprintf("%d proposed values", len(proposal)))
		proposal = nil
	}
	for _, key := range slices.Sorted(maps.Keys(proposal)) {
		if _, known := set.Switches[key]; !known || !utf8.ValidString(key) {
			rs.add(CodeUnknownFlag, key, "")
		}
	}
	res.defaults, res.flags = []FlagValue{}, []FlagValue{}
	for _, key := range set.Keys() {
		sw := set.Switches[key]
		if sw.Status() == switches.StatusConflicting {
			rs.add(CodeMissingFlagValue, key, "conflicting definitions")
			continue
		}
		def := firstFlagd(sw)
		rd, err := releaseDefault(key, def)
		if err != nil {
			return resolved{}, err
		}
		val := rd
		if v, proposed := proposal[key]; proposed {
			if val, err = propose(key, v, def, rd, rs); err != nil {
				return resolved{}, err
			}
		}
		res.defaults = append(res.defaults, rd)
		res.flags = append(res.flags, val)
		res.byKey[key] = val
	}
	return res, nil
}

// releaseDefault is the value flagd serves for the key as defined, or code-default when it serves none.
func releaseDefault(key string, def *switches.Definition) (FlagValue, error) {
	if def == nil || def.State == switches.StateDisabled {
		return FlagValue{Key: key, Mode: ModeCodeDefault}, nil
	}
	if !def.HasDefaultVariant {
		if def.HasTargeting {
			// Targeting may still serve a variant, so the value is defined by the flag, but there is no default.
			return FlagValue{Key: key, Mode: ModeDefined}, nil
		}
		return FlagValue{Key: key, Mode: ModeCodeDefault}, nil
	}
	d, err := valueDigest(def.Variants[def.DefaultVariant])
	if err != nil {
		return FlagValue{}, err
	}
	return FlagValue{Key: key, Mode: ModeDefined, Variant: def.DefaultVariant, Value: d}, nil
}

// propose resolves one proposed variant. A proposal that equals the flag as defined keeps the defined release
// default, so identical configurations share an ID (PIP-5).
func propose(key, variant string, def *switches.Definition, rd FlagValue, rs *reasons) (FlagValue, error) {
	if def == nil {
		rs.add(CodeNotConfigurable, key, "no flagd definition to set")
		return rd, nil
	}
	if variant == "" {
		// flagd treats a defaultVariant of "" as absent, so the call-site default would be served.
		rs.add(CodeUnknownVariant, key, "the empty variant cannot be served")
		return rd, nil
	}
	v, ok := def.Variants[variant]
	if !ok {
		rs.add(CodeUnknownVariant, key, variant)
		return rd, nil
	}
	if def.State == switches.StateEnabled && !def.HasTargeting && def.HasDefaultVariant && variant == def.DefaultVariant {
		return rd, nil
	}
	d, err := valueDigest(v)
	if err != nil {
		return FlagValue{}, err
	}
	return FlagValue{Key: key, Mode: ModeFixed, Variant: variant, Value: d}, nil
}

func hasVariant(sw switches.Switch, variant string) bool {
	def := firstFlagd(sw)
	if def == nil || variant == "" {
		return false
	}
	_, ok := def.Variants[variant]
	return ok
}

func checkDependencies(set switches.Set, res resolved, deps []Dependency, rs *reasons) []Dependency {
	if len(deps) > MaxDependencies {
		rs.add(CodeTooManyDependencies, "", fmt.Sprintf("%d dependencies", len(deps)))
		return nil
	}
	out := slices.Clone(deps)
	if out == nil {
		out = []Dependency{}
	}
	slices.SortFunc(out, func(a, b Dependency) int {
		return cmp.Or(cmp.Compare(a.Switch, b.Switch), cmp.Compare(a.When, b.When), cmp.Compare(a.Requires, b.Requires), cmp.Compare(a.Is, b.Is))
	})
	// A value is known only when it is fixed, or defined by a flag with no targeting: targeting can serve any
	// variant, so a defined value with targeting is unknown.
	known := func(key string, v FlagValue) bool {
		switch v.Mode {
		case ModeFixed:
			return true
		case ModeDefined:
			def := firstFlagd(set.Switches[key])
			return def != nil && !def.HasTargeting
		case ModeCodeDefault:
			return false
		}
		return false
	}
	for i, d := range out {
		trigger, okT := set.Switches[d.Switch]
		required, okR := set.Switches[d.Requires]
		switch {
		case !okT || !okR:
			rs.addDep(CodeInvalidDependency, d, "switch or required switch is not a key")
			continue
		case d.Switch == d.Requires:
			rs.addDep(CodeInvalidDependency, d, "switch depends on itself")
			continue
		case !hasVariant(trigger, d.When) || !hasVariant(required, d.Is):
			rs.addDep(CodeInvalidDependency, d, "a dependency variant is not a variant of its switch")
			continue
		case i > 0 && out[i-1] == d:
			rs.addDep(CodeInvalidDependency, d, "duplicate dependency")
			continue
		}
		t, okT := res.byKey[d.Switch]
		r, okR := res.byKey[d.Requires]
		if !okT || !okR {
			continue // a conflicting key is already rejected as a missing value
		}
		switch {
		case !known(d.Switch, t):
			rs.addDep(CodeUnsatisfiedDep, d, "trigger value not known")
		case t.Variant != d.When:
		case !known(d.Requires, r):
			rs.addDep(CodeUnsatisfiedDep, d, "required value not known")
		case r.Variant != d.Is:
			rs.addDep(CodeUnsatisfiedDep, d, "required switch does not have the required variant")
		}
	}
	return out
}
