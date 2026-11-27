// Copyright 2026 The Lightsout Authors
// SPDX-License-Identifier: Apache-2.0

package candidate

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"io/fs"
	"slices"

	"github.com/elliott-davis/lightsout/internal/contract"
	"github.com/elliott-davis/lightsout/internal/forge"
)

// Limits on one [Build].
const (
	// MaxDependencies is the most dependencies one input may declare.
	MaxDependencies = 1024
	// MaxProposal is the most flag values one input may propose.
	MaxProposal = 4096
	// MaxReasons is the most reasons a [RejectError] keeps. The rest are counted in Omitted.
	MaxReasons = 256
)

// TreeReader reads the source tree of a commit.
type TreeReader interface {
	Tree(ctx context.Context, repo forge.RepoID, sha string) (fs.FS, error)
}

// ArtifactVerifier checks that a customer CI artifact digest was built from a source commit. A denial wraps
// [ErrUnverifiedArtifact]; any other error means the check could not be made. The production verifier is a later
// item: nothing here trusts a claim that has not passed one.
type ArtifactVerifier interface {
	VerifyArtifact(ctx context.Context, c ArtifactClaim) (Provenance, error)
}

// ArtifactClaim says that the artifact with Digest was built from Source of Repo on Forge.
type ArtifactClaim struct {
	Forge  string
	Repo   forge.RepoID
	Source string
	Digest string
}

// Provenance is what a verifier vouches for: the claim it checked, who built the artifact and the evidence
// (such as an attestation reference). It is not part of the manifest ID.
type Provenance struct {
	ArtifactClaim
	Builder  string
	Evidence string
}

// Dependency says that when Switch resolves to variant When, Requires must resolve to variant Is.
type Dependency struct {
	Switch   string
	When     string
	Requires string
	Is       string
}

// Mode says how a flag's value is determined.
type Mode string

// Flag modes.
const (
	// ModeDefined means flagd evaluates the definition as written, so targeting may apply. Variant and Value are
	// the default variant's, or empty when there is none; targeting may serve another variant. The source commit
	// pins the definition, and FlagSet pins its digest.
	ModeDefined Mode = "defined"
	// ModeFixed means the factory serves Variant unconditionally: state ENABLED, defaultVariant Variant and no
	// targeting.
	ModeFixed Mode = "fixed"
	// ModeCodeDefault means flagd serves no value (the flag is DISABLED, has no default variant and no targeting, or
	// is only in the OpenFeature manifest), so the call-site default of the pinned artifact applies. Variant and Value are
	// empty.
	ModeCodeDefault Mode = "code-default"
)

// FlagValue is the value of one switch.
type FlagValue struct {
	Key     string
	Mode    Mode
	Variant string
	// Value is "sha256:" and the hex SHA-256 of the domain-prefixed JSON encoding of the variant's value.
	Value string
}

// Obligation is a Union gate and whether it is mandatory.
type Obligation struct {
	Gate      contract.GateRef
	Mandatory bool
}

// PolicyPin is the effective policy a manifest was built under. UnionGates are pinned because an
// [contract.Effective] is scoped to the touched paths: another change under the same revisions can resolve other
// gates, and a result for one set of gates must not count for another.
type PolicyPin struct {
	Revision        string
	InstallRevision string
	UnionGates      []Obligation
}

// Input is everything [Build] needs.
type Input struct {
	Forge          string
	Repo           forge.RepoID
	Source         string
	ArtifactDigest string
	Policy         *contract.Effective
	// Proposal maps switch key to the variant the change proposes. A switch not in it keeps its release default.
	Proposal     map[string]string
	Dependencies []Dependency
}

// Manifest is an immutable candidate. The zero Manifest has an empty ID and is never valid. Accessors return
// copies.
type Manifest struct {
	id        string
	canonical []byte
	forge     string
	repo      forge.RepoID
	source    string
	artifact  string
	policy    PolicyPin
	flagSet   string
	defaults  []FlagValue
	flags     []FlagValue
	deps      []Dependency
	prov      Provenance
}

// ID is "sha256:" and the hex SHA-256 of the canonical form. It is empty for the zero Manifest.
func (m Manifest) ID() string { return m.id }

// Forge is the forge kind the repository lives on.
func (m Manifest) Forge() string { return m.forge }

// Repo is the stable repository ID.
func (m Manifest) Repo() forge.RepoID { return m.repo }

// Source is the pinned source commit.
func (m Manifest) Source() string { return m.source }

// ArtifactDigest is the pinned customer CI artifact digest.
func (m Manifest) ArtifactDigest() string { return m.artifact }

// Policy is the pinned effective policy.
func (m Manifest) Policy() PolicyPin {
	p := m.policy
	p.UnionGates = slices.Clone(p.UnionGates)
	return p
}

// FlagSet is the [switches.Set.Digest] of the source tree.
//
// [switches.Set.Digest]: github.com/elliott-davis/lightsout/internal/switches.Set.Digest
func (m Manifest) FlagSet() string { return m.flagSet }

// ReleaseDefaults is the value every switch would have with no proposal (the release-defaults configuration), sorted by key.
func (m Manifest) ReleaseDefaults() []FlagValue { return slices.Clone(m.defaults) }

// Flags is the complete resolved value of every switch, sorted by key.
func (m Manifest) Flags() []FlagValue { return slices.Clone(m.flags) }

// Dependencies are the declared dependencies, sorted.
func (m Manifest) Dependencies() []Dependency { return slices.Clone(m.deps) }

// Provenance is what the verifier vouched for. It is not part of the ID.
func (m Manifest) Provenance() Provenance { return m.prov }

// Canonical returns the bytes the ID hashes.
func (m Manifest) Canonical() []byte { return slices.Clone(m.canonical) }

const configurationDomain = "lightsout/candidate/configuration/v1\n"

// Configuration is the identity of the switch values the manifest runs with: "sha256:" and the hex SHA-256 of the
// domain-prefixed canonical JSON of [Manifest.Flags]. Manifests of the PIP-5 matrix that resolve the same values
// share it, and a result for one configuration never counts for another. It is empty for the zero Manifest.
func (m Manifest) Configuration() string {
	if m.id == "" {
		return ""
	}
	b, err := encodeJSON(canonicalFlags(m.flags))
	if err != nil {
		return "" // cannot happen: the values are plain strings; an empty identity never matches a result
	}
	sum := sha256.Sum256(append([]byte(configurationDomain), b...))
	return "sha256:" + hex.EncodeToString(sum[:])
}
