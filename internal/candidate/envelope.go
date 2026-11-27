// Copyright 2026 The Lightsout Authors
// SPDX-License-Identifier: Apache-2.0

package candidate

import (
	"bytes"
	"crypto/sha256"
	"encoding/base64"
	"encoding/binary"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"slices"
	"strings"
	"unicode/utf8"

	"github.com/elliott-davis/lightsout/internal/forge"
)

// EnvelopeFormat is the format tag of an [Envelope] (FLG-3).
const EnvelopeFormat = "lightsout.candidate.envelope/v1"

const envelopeDomain = "lightsout/candidate/envelope/v1"

// Envelope is the stored form of a [Manifest]: its canonical bytes, its ID and the provenance the verifier vouched
// for, under a digest that covers all of them (FLG-3). The ID covers the canonical bytes only, so the same artifact
// verified again by another builder is the same candidate with another envelope digest. The digest is unkeyed: it
// detects damage and a partial edit, not an attacker who can rewrite the whole row (see docs/design/union.md).
type Envelope struct {
	Format string `json:"format"`
	ID     string `json:"id"`
	// Canonical is the canonical form, in standard base64.
	Canonical  string             `json:"canonical"`
	Provenance EnvelopeProvenance `json:"provenance"`
	// Digest is "sha256:" and the hex SHA-256 of the domain-prefixed, length-prefixed fields above.
	Digest string `json:"digest"`
}

// EnvelopeProvenance is [Provenance] with its claim spelled out.
type EnvelopeProvenance struct {
	Forge    string `json:"forge"`
	Repo     string `json:"repo"`
	Source   string `json:"source"`
	Digest   string `json:"digest"`
	Builder  string `json:"builder"`
	Evidence string `json:"evidence"`
}

func (p EnvelopeProvenance) fields() []string {
	return []string{p.Forge, p.Repo, p.Source, p.Digest, p.Builder, p.Evidence}
}

// envelopeDigest hashes the ID, the canonical bytes and the six provenance fields, each preceded by its length as a
// uvarint, so no field can run into the next.
func envelopeDigest(id string, canonical []byte, p EnvelopeProvenance) string {
	h := sha256.New()
	h.Write([]byte(envelopeDomain))
	put := func(b []byte) {
		h.Write(binary.AppendUvarint(nil, uint64(len(b))))
		h.Write(b)
	}
	put([]byte(id))
	put(canonical)
	for _, f := range p.fields() {
		put([]byte(f))
	}
	return "sha256:" + hex.EncodeToString(h.Sum(nil))
}

// Envelope returns the manifest's envelope. It fails for the zero manifest and for provenance that is not clean
// text, which a [Manifest] from [Build] never has.
func (m Manifest) Envelope() (Envelope, error) {
	if m.id == "" {
		return Envelope{}, fmt.Errorf("%w: zero manifest", ErrInvalidEnvelope)
	}
	if !cleanText(m.prov.Builder) || !cleanText(m.prov.Evidence) {
		return Envelope{}, fmt.Errorf("%w: provenance has no usable builder or evidence", ErrInvalidEnvelope)
	}
	e := Envelope{
		Format: EnvelopeFormat, ID: m.id, Canonical: base64.StdEncoding.EncodeToString(m.canonical),
		Provenance: EnvelopeProvenance{
			Forge: m.forge, Repo: string(m.repo), Source: m.source, Digest: m.artifact,
			Builder: m.prov.Builder, Evidence: m.prov.Evidence,
		},
	}
	e.Digest = envelopeDigest(e.ID, m.canonical, e.Provenance)
	return e, nil
}

func badEnvelope(why string) error { return fmt.Errorf("%w: %s", ErrInvalidEnvelope, why) }

// Decode rebuilds the manifest an envelope holds, or returns [ErrInvalidEnvelope]. Nothing is trusted: the format,
// the base64, the ID against the canonical bytes, the strict decoding of the canonical document, the re-sealing of
// the decoded manifest to the same bytes, the provenance against the manifest and the digest are all checked.
func Decode(e Envelope) (Manifest, error) {
	if e.Format != EnvelopeFormat {
		return Manifest{}, badEnvelope("unknown format")
	}
	canonical, err := base64.StdEncoding.Strict().DecodeString(e.Canonical)
	if err != nil || base64.StdEncoding.EncodeToString(canonical) != e.Canonical {
		// The decoder skips line breaks, so the text must also be exactly what the encoder writes.
		return Manifest{}, badEnvelope("canonical is not base64")
	}
	if sum := sha256.Sum256(canonical); e.ID != "sha256:"+hex.EncodeToString(sum[:]) {
		return Manifest{}, badEnvelope("the ID is not the digest of the canonical form")
	}
	doc, err := decodeCanonical(canonical)
	if err != nil {
		return Manifest{}, err
	}
	m, err := manifestOf(doc)
	if err != nil {
		return Manifest{}, err
	}
	sealed, err := seal(m)
	if err != nil {
		return Manifest{}, badEnvelope("the manifest cannot be encoded")
	}
	if !bytes.Equal(sealed.canonical, canonical) || sealed.id != e.ID {
		return Manifest{}, badEnvelope("the canonical form is not canonical")
	}
	p := e.Provenance
	if p.Forge != m.forge || p.Repo != string(m.repo) || p.Source != m.source || p.Digest != m.artifact {
		return Manifest{}, badEnvelope("the provenance names another artifact")
	}
	if !cleanText(p.Builder) || !cleanText(p.Evidence) {
		return Manifest{}, badEnvelope("the provenance has no usable builder or evidence")
	}
	if e.Digest != envelopeDigest(e.ID, canonical, p) {
		return Manifest{}, badEnvelope("the digest does not match")
	}
	sealed.prov = Provenance{
		ArtifactClaim: ArtifactClaim{Forge: p.Forge, Repo: forge.RepoID(p.Repo), Source: p.Source, Digest: p.Digest},
		Builder:       p.Builder, Evidence: p.Evidence,
	}
	return sealed, nil
}

func decodeCanonical(b []byte) (canonicalDoc, error) {
	var doc canonicalDoc
	dec := json.NewDecoder(bytes.NewReader(b))
	dec.DisallowUnknownFields()
	if err := dec.Decode(&doc); err != nil {
		return canonicalDoc{}, badEnvelope("the canonical form is not a manifest")
	}
	if _, err := dec.Token(); !errors.Is(err, io.EOF) {
		return canonicalDoc{}, badEnvelope("the canonical form has trailing data")
	}
	if doc.Format != canonicalFormat {
		return canonicalDoc{}, badEnvelope("the canonical form has another format")
	}
	return doc, nil
}

// manifestOf rebuilds a manifest from its canonical document and checks what [Build] guarantees: the shapes of the
// pinned values, the sort order and the absence of duplicates.
func manifestOf(doc canonicalDoc) (Manifest, error) {
	m := Manifest{
		forge: doc.Forge, repo: forge.RepoID(doc.Repo), source: doc.Source, artifact: doc.Artifact, flagSet: doc.FlagSet,
		policy: PolicyPin{Revision: doc.Policy.Revision, InstallRevision: doc.Policy.InstallRevision, UnionGates: make([]Obligation, 0, len(doc.Policy.UnionGates))},
	}
	switch {
	case !forgeToken.MatchString(m.forge) || !validRepo(m.repo):
		return Manifest{}, badEnvelope("the forge or repo is malformed")
	case !commitSHA.MatchString(m.source) || !sha256Ref.MatchString(m.artifact) || !sha256Ref.MatchString(m.flagSet):
		return Manifest{}, badEnvelope("the source, artifact or flag set is malformed")
	case !commitSHA.MatchString(m.policy.Revision) || !commitSHA.MatchString(m.policy.InstallRevision):
		return Manifest{}, badEnvelope("a policy revision is malformed")
	}
	for _, g := range doc.Policy.UnionGates {
		o := Obligation{Gate: gateOf(g), Mandatory: g.Mandatory}
		if !validGate(o.Gate) {
			return Manifest{}, badEnvelope("a union gate is malformed")
		}
		if n := len(m.policy.UnionGates); n > 0 && compareGate(m.policy.UnionGates[n-1].Gate, o.Gate) >= 0 {
			return Manifest{}, badEnvelope("the union gates are not sorted and distinct")
		}
		m.policy.UnionGates = append(m.policy.UnionGates, o)
	}
	var err error
	if m.defaults, err = flagsOf(doc.ReleaseDefaults); err != nil {
		return Manifest{}, err
	}
	if m.flags, err = flagsOf(doc.Flags); err != nil {
		return Manifest{}, err
	}
	m.deps = make([]Dependency, 0, len(doc.Dependencies))
	for _, d := range doc.Dependencies {
		dep := Dependency(d)
		if !validUTF8(dep.Switch, dep.When, dep.Requires, dep.Is) {
			return Manifest{}, badEnvelope("a dependency is malformed")
		}
		if n := len(m.deps); n > 0 && compareDeps(m.deps[n-1], dep) >= 0 {
			return Manifest{}, badEnvelope("the dependencies are not sorted and distinct")
		}
		m.deps = append(m.deps, dep)
	}
	return m, nil
}

// validUTF8 reports whether every string is valid UTF-8: keys and variants are names from the repository's own
// flag files, which [Build] accepts as they are.
func validUTF8(ss ...string) bool {
	return !slices.ContainsFunc(ss, func(s string) bool { return !utf8.ValidString(s) })
}

func compareDeps(a, b Dependency) int {
	return slices.Compare([]string{a.Switch, a.When, a.Requires, a.Is}, []string{b.Switch, b.When, b.Requires, b.Is})
}

func flagsOf(in []canonicalFlag) ([]FlagValue, error) {
	out := make([]FlagValue, 0, len(in))
	for _, f := range in {
		v := FlagValue(f)
		switch v.Mode {
		case ModeDefined, ModeFixed, ModeCodeDefault:
		default:
			return nil, badEnvelope("a flag has an unknown mode")
		}
		if !validUTF8(v.Key, v.Variant) || (v.Value != "" && !sha256Ref.MatchString(v.Value)) {
			return nil, badEnvelope("a flag is malformed")
		}
		if n := len(out); n > 0 && strings.Compare(out[n-1].Key, v.Key) >= 0 {
			return nil, badEnvelope("the flags are not sorted and distinct")
		}
		out = append(out, v)
	}
	return out, nil
}
