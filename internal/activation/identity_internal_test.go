// Copyright 2026 The Lightsout Authors
// SPDX-License-Identifier: Apache-2.0

package activation

import (
	"crypto/sha256"
	"encoding/binary"
	"encoding/hex"
	"strconv"
	"testing"
)

func baseIdentity() identity {
	return identity{
		Forge: "github", InstallID: "inst-1", Repo: "r1", Node: "PR_node_1", PR: 7, Generation: 3,
		TrustedBase: "b0b0b0b0b0b0b0b0b0b0b0b0b0b0b0b0b0b0b0b0", Head: "c1c1c1c1c1c1c1c1c1c1c1c1c1c1c1c1c1c1c1c1",
		InstallRevision: "e2e2e2e2e2e2e2e2e2e2e2e2e2e2e2e2e2e2e2e2", TrustDigest: "feedface",
		Areas: []Area{
			{Key: "rev:CODEOWNERS:1", Paths: []string{".factory.yaml", "a/.factory.yaml"}},
			{Key: "rev:CODEOWNERS:2", Paths: []string{"svc/.factory.yaml"}},
		},
	}
}

// The digest is the documented encoding: the domain string, then each field with an 8-byte big-endian length. CON-2.
func TestIdentity_DigestIsTheDocumentedEncoding_CON2(t *testing.T) {
	t.Parallel()
	id := baseIdentity()
	h := sha256.New()
	put := func(s string) {
		var n [8]byte
		binary.BigEndian.PutUint64(n[:], uint64(len(s)))
		h.Write(n[:])
		h.Write([]byte(s))
	}
	put("lightsout/contract-activation/v1")
	for _, f := range []string{"github", "inst-1", "r1", "PR_node_1", "7", "3", id.TrustedBase, id.Head, id.InstallRevision, "feedface", "2"} {
		put(f)
	}
	for _, a := range id.Areas {
		put(a.Key)
		put(strconv.Itoa(len(a.Paths)))
		for _, p := range a.Paths {
			put(p)
		}
	}
	if got, want := id.digest(), hex.EncodeToString(h.Sum(nil)); got != want {
		t.Errorf("digest = %s, want %s", got, want)
	}
	h = sha256.New()
	put("lightsout/contract-activation-area/v1")
	put("plan")
	put("key")
	if got, want := areaRevision("plan", "key"), hex.EncodeToString(h.Sum(nil)); got != want {
		t.Errorf("area revision = %s, want %s", got, want)
	}
}

// Every bound field changes the plan digest, and with it every area revision. A command copied across forges,
// installs, repositories, pull requests, generations, bases, heads, install revisions or trust digests is stale.
// SEC-10, CON-2.
func TestIdentity_EveryBoundFieldChangesDigestAndAreaRevisions_SEC10(t *testing.T) {
	t.Parallel()
	mutations := map[string]func(*identity){
		"forge":            func(i *identity) { i.Forge = "gitlab" },
		"install ID":       func(i *identity) { i.InstallID = "inst-2" },
		"repository ID":    func(i *identity) { i.Repo = "r2" },
		"change node ID":   func(i *identity) { i.Node = "PR_node_2" },
		"PR number":        func(i *identity) { i.PR = 8 },
		"generation":       func(i *identity) { i.Generation = 4 },
		"trusted base":     func(i *identity) { i.TrustedBase = "d3d3d3d3d3d3d3d3d3d3d3d3d3d3d3d3d3d3d3d3" },
		"head":             func(i *identity) { i.Head = "d3d3d3d3d3d3d3d3d3d3d3d3d3d3d3d3d3d3d3d3" },
		"install revision": func(i *identity) { i.InstallRevision = "d3d3d3d3d3d3d3d3d3d3d3d3d3d3d3d3d3d3d3d3" },
		"trust digest":     func(i *identity) { i.TrustDigest = "feedfacf" },
		"area key":         func(i *identity) { i.Areas[0].Key = "rev:CODEOWNERS:3" },
		"area path":        func(i *identity) { i.Areas[1].Paths[0] = "svc/other/.factory.yaml" },
		"extra area path":  func(i *identity) { i.Areas[1].Paths = append(i.Areas[1].Paths, "x/.factory.yaml") },
		"fewer areas":      func(i *identity) { i.Areas = i.Areas[:1] },
		"path moved to the other area": func(i *identity) {
			i.Areas[0].Paths, i.Areas[1].Paths = i.Areas[0].Paths[:1], append([]string{"a/.factory.yaml"}, i.Areas[1].Paths...)
		},
	}
	base := baseIdentity()
	baseDigest := base.digest()
	seen := map[string]string{"base": baseDigest}
	for name, mutate := range mutations {
		id := baseIdentity()
		mutate(&id)
		d := id.digest()
		if d == baseDigest {
			t.Errorf("changing the %s leaves the digest unchanged", name)
		}
		if other, dup := seen[d]; dup {
			t.Errorf("changing the %s collides with %s", name, other)
		}
		seen[d] = name
		if areaRevision(d, "k") == areaRevision(baseDigest, "k") {
			t.Errorf("changing the %s leaves the area revision unchanged", name)
		}
	}
	if areaRevision(baseDigest, "k1") == areaRevision(baseDigest, "k2") {
		t.Error("two areas of one plan share a revision")
	}
}

// Length prefixes make the encoding unambiguous: moving bytes between adjacent fields changes the digest. SEC-10.
func TestIdentity_FieldBoundariesAreUnambiguous_SEC10(t *testing.T) {
	t.Parallel()
	a, b := baseIdentity(), baseIdentity()
	a.Forge, a.InstallID = "ab", "c"
	b.Forge, b.InstallID = "a", "bc"
	if a.digest() == b.digest() {
		t.Error("shifting a byte between forge and install ID keeps the digest")
	}
	c, d := baseIdentity(), baseIdentity()
	c.Areas = []Area{{Key: "k", Paths: []string{"a", "bc"}}}
	d.Areas = []Area{{Key: "k", Paths: []string{"ab", "c"}}}
	if c.digest() == d.digest() {
		t.Error("shifting a byte between two paths keeps the digest")
	}
}
