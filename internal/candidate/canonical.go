// Copyright 2026 The Lightsout Authors
// SPDX-License-Identifier: Apache-2.0

package candidate

import (
	"bytes"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"slices"

	"github.com/elliott-davis/lightsout/internal/contract"
)

const canonicalFormat = "lightsout.candidate/v1"

// Field names a pinned input that differs between two manifests.
type Field string

// Fields, in the order [Diff] reports them.
const (
	FieldForge           Field = "forge"
	FieldRepo            Field = "repo"
	FieldSource          Field = "source"
	FieldArtifact        Field = "artifact"
	FieldPolicy          Field = "policy"
	FieldFlagSet         Field = "flagSet"
	FieldReleaseDefaults Field = "releaseDefaults"
	FieldFlags           Field = "flags"
	FieldDependencies    Field = "dependencies"
)

// Diff returns the pinned inputs that differ between a and b, in a fixed order. It is nil if and only if the IDs
// are equal.
func Diff(a, b Manifest) []Field {
	if a.id == b.id {
		return nil
	}
	var out []Field
	add := func(differs bool, f Field) {
		if differs {
			out = append(out, f)
		}
	}
	add(a.forge != b.forge, FieldForge)
	add(a.repo != b.repo, FieldRepo)
	add(a.source != b.source, FieldSource)
	add(a.artifact != b.artifact, FieldArtifact)
	add(a.policy.Revision != b.policy.Revision || a.policy.InstallRevision != b.policy.InstallRevision ||
		!slices.Equal(a.policy.UnionGates, b.policy.UnionGates), FieldPolicy)
	add(a.flagSet != b.flagSet, FieldFlagSet)
	add(!slices.Equal(a.defaults, b.defaults), FieldReleaseDefaults)
	add(!slices.Equal(a.flags, b.flags), FieldFlags)
	add(!slices.Equal(a.deps, b.deps), FieldDependencies)
	return out
}

// The canonical form is a fixed-order struct, never a map, so the bytes do not depend on map iteration. Provenance
// is left out on purpose: verifying the same artifact again, by another builder or with other evidence, must not
// mint a new candidate and orphan its results. A later item stores provenance in an integrity-checked envelope
// beside the manifest.
type canonicalDoc struct {
	Format          string          `json:"format"`
	Forge           string          `json:"forge"`
	Repo            string          `json:"repo"`
	Source          string          `json:"source"`
	Artifact        string          `json:"artifact"`
	Policy          canonicalPolicy `json:"policy"`
	FlagSet         string          `json:"flagSet"`
	ReleaseDefaults []canonicalFlag `json:"releaseDefaults"`
	Flags           []canonicalFlag `json:"flags"`
	Dependencies    []canonicalDep  `json:"dependencies"`
}

type canonicalPolicy struct {
	Revision        string          `json:"revision"`
	InstallRevision string          `json:"installRevision"`
	UnionGates      []canonicalGate `json:"unionGates"`
}

type canonicalGate struct {
	ProducerID       string `json:"producerId"`
	WorkflowID       string `json:"workflowId"`
	WorkflowRevision string `json:"workflowRevision"`
	CheckID          string `json:"checkId"`
	Mandatory        bool   `json:"mandatory"`
}

type canonicalFlag struct {
	Key     string `json:"key"`
	Mode    Mode   `json:"mode"`
	Variant string `json:"variant"`
	Value   string `json:"value"`
}

type canonicalDep struct {
	Switch   string `json:"switch"`
	When     string `json:"when"`
	Requires string `json:"requires"`
	Is       string `json:"is"`
}

// seal returns m with the canonical bytes and the ID computed once. The slices of m must already be sorted.
func seal(m Manifest) (Manifest, error) {
	doc := canonicalDoc{
		Format: canonicalFormat, Forge: m.forge, Repo: string(m.repo), Source: m.source, Artifact: m.artifact,
		Policy:          canonicalPolicy{Revision: m.policy.Revision, InstallRevision: m.policy.InstallRevision, UnionGates: make([]canonicalGate, 0, len(m.policy.UnionGates))},
		FlagSet:         m.flagSet,
		ReleaseDefaults: canonicalFlags(m.defaults),
		Flags:           canonicalFlags(m.flags),
		Dependencies:    make([]canonicalDep, 0, len(m.deps)),
	}
	for _, o := range m.policy.UnionGates {
		doc.Policy.UnionGates = append(doc.Policy.UnionGates, canonicalGate{
			ProducerID: o.Gate.ProducerID, WorkflowID: string(o.Gate.WorkflowID), WorkflowRevision: o.Gate.WorkflowRevision,
			CheckID: o.Gate.CheckID, Mandatory: o.Mandatory,
		})
	}
	for _, d := range m.deps {
		doc.Dependencies = append(doc.Dependencies, canonicalDep(d))
	}
	b, err := encodeJSON(doc)
	if err != nil {
		return Manifest{}, err
	}
	sum := sha256.Sum256(b)
	m.canonical, m.id = b, "sha256:"+hex.EncodeToString(sum[:])
	return m, nil
}

func gateOf(g canonicalGate) contract.GateRef {
	return contract.GateRef{ProducerID: g.ProducerID, WorkflowID: contract.WorkflowID(g.WorkflowID), WorkflowRevision: g.WorkflowRevision, CheckID: g.CheckID}
}

func canonicalFlags(in []FlagValue) []canonicalFlag {
	out := make([]canonicalFlag, 0, len(in))
	for _, f := range in {
		out = append(out, canonicalFlag(f))
	}
	return out
}

// encodeJSON encodes v without HTML escaping and without the trailing newline.
func encodeJSON(v any) ([]byte, error) {
	var buf bytes.Buffer
	enc := json.NewEncoder(&buf)
	enc.SetEscapeHTML(false)
	if err := enc.Encode(v); err != nil {
		return nil, err
	}
	return bytes.TrimSuffix(buf.Bytes(), []byte("\n")), nil
}
