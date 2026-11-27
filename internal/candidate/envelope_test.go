// Copyright 2026 The Lightsout Authors
// SPDX-License-Identifier: Apache-2.0

package candidate

import (
	"bytes"
	"crypto/sha256"
	"encoding/base64"
	"encoding/hex"
	"encoding/json"
	"errors"
	"strings"
	"testing"

	"github.com/google/go-cmp/cmp"
	"github.com/google/go-cmp/cmp/cmpopts"
)

func mustEnvelope(t *testing.T, m Manifest) Envelope {
	t.Helper()
	e, err := m.Envelope()
	if err != nil {
		t.Fatalf("Envelope: %v", err)
	}
	return e
}

func TestEnvelope_RoundTrip(t *testing.T) { // FLG-3
	t.Parallel()
	f := newFixture(t)
	f.in.Proposal = map[string]string{"featA": "on"}
	f.in.Dependencies = []Dependency{{Switch: "featA", When: "on", Requires: "featB", Is: "off"}}
	m := f.mustBuild(t)
	e := mustEnvelope(t, m)
	got, err := Decode(e)
	if err != nil {
		t.Fatalf("Decode: %v", err)
	}
	if got.ID() != m.ID() || !bytes.Equal(got.Canonical(), m.Canonical()) {
		t.Errorf("decoded ID = %s, want %s", got.ID(), m.ID())
	}
	if diff := cmp.Diff(m, got, cmp.AllowUnexported(Manifest{}), cmpopts.EquateEmpty()); diff != "" {
		t.Errorf("manifest (-want +got):\n%s", diff)
	}
	if got.Provenance() != m.Provenance() || got.Configuration() != m.Configuration() {
		t.Errorf("provenance or configuration changed")
	}
	// The empty-proposal manifest has empty lists, not nil ones, in the canonical form.
	g := newFixture(t)
	g.in.Policy = effOf(sha(10), sha(11))
	e2 := mustEnvelope(t, g.mustBuild(t))
	if _, err := Decode(e2); err != nil {
		t.Errorf("Decode of a manifest with no gates: %v", err)
	}
}

func TestEnvelope_ZeroManifestHasNone(t *testing.T) {
	t.Parallel()
	if _, err := (Manifest{}).Envelope(); !errors.Is(err, ErrInvalidEnvelope) {
		t.Errorf("err = %v, want ErrInvalidEnvelope", err)
	}
}

// reseal makes an envelope self-consistent around new canonical bytes: the ID and digest follow, so only the strict
// decoding and re-sealing checks can refuse it.
func reseal(e Envelope, canonical []byte) Envelope {
	sum := sha256.Sum256(canonical)
	e.ID = "sha256:" + hex.EncodeToString(sum[:])
	e.Canonical = base64.StdEncoding.EncodeToString(canonical)
	e.Digest = envelopeDigest(e.ID, canonical, e.Provenance)
	return e
}

func TestDecode_TamperIsInvalid(t *testing.T) { // FLG-3
	t.Parallel()
	m := newFixture(t).mustBuild(t)
	e := mustEnvelope(t, m)
	canon := m.Canonical()
	tests := map[string]func(*Envelope){
		"format": func(e *Envelope) { e.Format = "lightsout.candidate.envelope/v2" },
		"id":     func(e *Envelope) { e.ID = "sha256:" + strings.Repeat("0", 64) },
		"canonical": func(e *Envelope) {
			e.Canonical = base64.StdEncoding.EncodeToString(append(canon[:len(canon)-1:len(canon)-1], ' ', '}'))
		},
		"not base64":               func(e *Envelope) { e.Canonical = "!!!" },
		"base64 with a line break": func(e *Envelope) { e.Canonical += "\n" },
		"forge":                    func(e *Envelope) { e.Provenance.Forge = "gitlab" },
		"repo":                     func(e *Envelope) { e.Provenance.Repo = "R_other" },
		"source":                   func(e *Envelope) { e.Provenance.Source = sha(5) },
		"artifact":                 func(e *Envelope) { e.Provenance.Digest = digest2 },
		"builder":                  func(e *Envelope) { e.Provenance.Builder = "evil-builder" },
		"evidence":                 func(e *Envelope) { e.Provenance.Evidence = "forged" },
		"blank builder":            func(e *Envelope) { e.Provenance.Builder = " " },
		"digest":                   func(e *Envelope) { e.Digest = "sha256:" + strings.Repeat("1", 64) },
		"empty digest":             func(e *Envelope) { e.Digest = "" },
		"unknown field": func(e *Envelope) {
			*e = reseal(*e, []byte(strings.Replace(string(canon), `"format":"lightsout.candidate/v1",`, `"format":"lightsout.candidate/v1","extra":1,`, 1)))
		},
		"trailing data": func(e *Envelope) { *e = reseal(*e, append(append([]byte{}, canon...), ' ', '{', '}')) },
		"wrong canonical format": func(e *Envelope) {
			*e = reseal(*e, []byte(strings.Replace(string(canon), "lightsout.candidate/v1", "lightsout.candidate/v2", 1)))
		},
		"not re-sealable (whitespace)": func(e *Envelope) { *e = reseal(*e, append(append([]byte{}, canon...), '\n')) },
		"null list": func(e *Envelope) {
			*e = reseal(*e, []byte(strings.Replace(string(canon), `"dependencies":[]`, `"dependencies":null`, 1)))
		},
	}
	for name, mut := range tests {
		t.Run(name, func(t *testing.T) {
			t.Parallel()
			bad := e
			mut(&bad)
			if _, err := Decode(bad); !errors.Is(err, ErrInvalidEnvelope) {
				t.Errorf("Decode err = %v, want ErrInvalidEnvelope", err)
			}
		})
	}
	if _, err := Decode(e); err != nil {
		t.Errorf("the untouched envelope: %v", err)
	}
}

func TestDecode_RefusesMalformedPins(t *testing.T) {
	t.Parallel()
	m := newFixture(t).mustBuild(t)
	e := mustEnvelope(t, m)
	canon := string(m.Canonical())
	for name, doc := range map[string]string{
		"source": strings.Replace(canon, `"source":"`+m.Source()+`"`, `"source":"main"`, 1),
		"mode":   strings.Replace(canon, `"mode":"defined"`, `"mode":"magic"`, 1),
	} {
		if _, err := Decode(reseal(e, []byte(doc))); !errors.Is(err, ErrInvalidEnvelope) {
			t.Errorf("%s: err = %v", name, err)
		}
	}
}

// reordered is an envelope with its keys in another order at every level, as PostgreSQL's JSONB stores them.
type reordered struct {
	Provenance struct {
		Evidence string `json:"evidence"`
		Builder  string `json:"builder"`
		Digest   string `json:"digest"`
		Source   string `json:"source"`
		Repo     string `json:"repo"`
		Forge    string `json:"forge"`
	} `json:"provenance"`
	Digest    string `json:"digest"`
	Canonical string `json:"canonical"`
	ID        string `json:"id"`
	Format    string `json:"format"`
}

func TestDecode_JSONBKeyReorderStillDecodes(t *testing.T) { // FLG-3
	t.Parallel()
	m := newFixture(t).mustBuild(t)
	e := mustEnvelope(t, m)
	var r reordered
	r.Format, r.ID, r.Canonical, r.Digest = e.Format, e.ID, e.Canonical, e.Digest
	r.Provenance.Forge, r.Provenance.Repo, r.Provenance.Source = e.Provenance.Forge, e.Provenance.Repo, e.Provenance.Source
	r.Provenance.Digest, r.Provenance.Builder, r.Provenance.Evidence = e.Provenance.Digest, e.Provenance.Builder, e.Provenance.Evidence
	raw, err := json.Marshal(r)
	if err != nil {
		t.Fatal(err)
	}
	if bytes.Index(raw, []byte(`"provenance"`)) > bytes.Index(raw, []byte(`"format"`)) {
		t.Fatal("the keys are not reordered")
	}
	var back Envelope
	if err = json.Unmarshal(raw, &back); err != nil {
		t.Fatalf("reordered envelope: %v (%s)", err, raw)
	}
	got, err := Decode(back)
	if err != nil || got.ID() != m.ID() {
		t.Errorf("Decode of the reordered envelope = %v, %v", got.ID(), err)
	}
}

func TestEnvelope_ProvenanceChangeKeepsIDChangesDigest(t *testing.T) { // FLG-3
	t.Parallel()
	f := newFixture(t)
	a := f.mustBuild(t)
	f.ver.fn = func(c ArtifactClaim) (Provenance, error) {
		return Provenance{ArtifactClaim: c, Builder: "other-builder", Evidence: "attestation-2"}, nil
	}
	b := f.mustBuild(t)
	if a.ID() != b.ID() {
		t.Fatalf("the provenance changed the ID: %s, %s", a.ID(), b.ID())
	}
	ea, eb := mustEnvelope(t, a), mustEnvelope(t, b)
	if ea.Digest == eb.Digest {
		t.Error("the envelope digest ignores the provenance")
	}
	if ea.ID != eb.ID || ea.Canonical != eb.Canonical {
		t.Error("the canonical form differs")
	}
}
