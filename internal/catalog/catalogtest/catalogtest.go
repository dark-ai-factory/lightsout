// Copyright 2026 The Lightsout Authors
// SPDX-License-Identifier: Apache-2.0

// Package catalogtest helps tests build install configs whose roles are pinned to the real catalog templates and
// qualified over the resulting tuples.
package catalogtest

import (
	"fmt"
	"regexp"
	"strings"
	"testing"

	"github.com/elliott-davis/lightsout/internal/catalog"
	"github.com/elliott-davis/lightsout/internal/harness"
	"github.com/elliott-davis/lightsout/internal/install"
	"github.com/elliott-davis/lightsout/internal/install/installtest"
)

// InstallRevision is the install revision [Qualified] gives its config, so the config has a baseline.
const InstallRevision = "d4d4d4d4d4d4d4d4d4d4d4d4d4d4d4d4d4d4d4d4"

var (
	templateRE = regexp.MustCompile(`(template: \{ digest: ")sha256:[0-9a-f]{64}(" \})`)
	policyRE   = regexp.MustCompile(`(harness: \{ name: ([a-z-]+), version: "[^"]*", digest: "[^"]*", policy: ")sha256:[0-9a-f]{64}(" \})`)
	qualRE     = regexp.MustCompile(`(\n\s+qualification: ")[^"]*(")`)
	suitesRE   = regexp.MustCompile(`(?m)^qualificationSuites:\n( {2}- .*\n)+`)
)

// Source returns the catalog of the embedded templates as a [catalog.Source].
func Source(tb testing.TB) catalog.Source {
	tb.Helper()
	cat, err := catalog.New()
	if err != nil {
		tb.Fatalf("catalog.New: %v", err)
	}
	return cat
}

// TemplateFor returns the catalog template a role runs: the one of its own name, or the specialist template for a
// known agent.
func TemplateFor(tb testing.TB, cat *catalog.Catalog, cfg *install.Config, role string) catalog.Template {
	tb.Helper()
	rev, err := cfg.WithRevision(InstallRevision)
	if err != nil {
		tb.Fatal(err)
	}
	baseline, err := rev.Baseline()
	if err != nil {
		tb.Fatal(err)
	}
	name := role
	for _, k := range baseline.KnownAgents {
		if k == role {
			name = catalog.NameSpecialistReviewer
		}
	}
	t, ok := cat.ByName(name)
	if !ok {
		tb.Fatalf("catalog has no template %q for role %q", name, role)
	}
	return t
}

// roleSpan returns the half-open byte range of role's block in a fixture whose roles are keyed at two spaces.
func roleSpan(tb testing.TB, doc, role string) (int, int) {
	tb.Helper()
	start := strings.Index(doc, "\n  "+role+":\n")
	if start < 0 {
		tb.Fatalf("fixture has no role %q", role)
	}
	start++
	end := len(doc)
	rest := doc[start+1:]
	if m := regexp.MustCompile(`\n {2}[A-Za-z0-9-]+:\n`).FindStringIndex(rest); m != nil {
		end = start + 1 + m[0] + 1
	}
	return start, end
}

// PinTemplates rewrites the template digest of every enabled role of doc to the real catalog digest of its template.
func PinTemplates(tb testing.TB, doc []byte) []byte {
	tb.Helper()
	cat, err := catalog.New()
	if err != nil {
		tb.Fatal(err)
	}
	cfg, err := install.Parse(doc)
	if err != nil {
		tb.Fatalf("Parse: %v", err)
	}
	text := string(doc)
	for _, role := range cfg.Roles() {
		t := TemplateFor(tb, cat, cfg, role)
		s, e := roleSpan(tb, text, role)
		block := templateRE.ReplaceAllString(text[s:e], "${1}"+t.Digest()+"${2}")
		text = text[:s] + block + text[e:]
	}
	return []byte(text)
}

// PinSuites rewrites the qualificationSuites block of doc to accept [installtest.SuiteRevision] for the template
// digest of each enabled role, once per distinct digest, in role order.
func PinSuites(tb testing.TB, doc []byte) []byte {
	tb.Helper()
	cfg, err := install.Parse(doc)
	if err != nil {
		tb.Fatalf("Parse: %v", err)
	}
	var block strings.Builder
	block.WriteString("qualificationSuites:\n")
	seen := map[string]bool{}
	for _, role := range cfg.Roles() {
		profile, _ := cfg.Role(role)
		d := profile.Profile.Template.Digest
		if seen[d] {
			continue
		}
		seen[d] = true
		fmt.Fprintf(&block, "  - { template: %q, revision: %q }\n", d, installtest.SuiteRevision)
	}
	if !suitesRE.Match(doc) {
		tb.Fatal("fixture lacks a block-style qualificationSuites list")
	}
	return suitesRE.ReplaceAllLiteral(doc, []byte(block.String()))
}

// PinPolicies rewrites the harness policy digest of every role of doc to harness.PolicyDigest of its harness.
func PinPolicies(tb testing.TB, doc []byte) []byte {
	tb.Helper()
	return []byte(policyRE.ReplaceAllStringFunc(string(doc), func(m string) string {
		sub := policyRE.FindStringSubmatch(m)
		d := harness.PolicyDigest(harness.Kind(sub[2]))
		if d == "" {
			tb.Fatalf("harness %q has no policy digest", sub[2])
		}
		return sub[1] + d + sub[3]
	}))
}

// PinQualifications signs a pass record for every enabled role of doc over its current tuple, puts it in store and
// writes its digest into the role's qualification line. It also pins the accepted suites ([PinSuites]), because a
// record is admitted only for the template whose suite it ran.
func PinQualifications(tb testing.TB, doc []byte, signer *installtest.Signer, store *installtest.Store) []byte {
	tb.Helper()
	cfg, err := install.Parse(doc)
	if err != nil {
		tb.Fatalf("Parse: %v", err)
	}
	doc = PinSuites(tb, doc)
	text := string(doc)
	for _, role := range cfg.Roles() {
		profile, _ := cfg.Role(role)
		data, digest := installtest.Encode(signer.Record(profile.TupleDigest(), install.ResultPass))
		if store != nil {
			store.Put(data)
		}
		s, e := roleSpan(tb, text, role)
		block := qualRE.ReplaceAllString(text[s:e], "${1}"+digest+"${2}")
		text = text[:s] + block + text[e:]
	}
	return []byte(text)
}

// Qualified rewrites doc so that every enabled role runs the real catalog template of its role, signs a pass record
// per role over the new tuple, puts it in store, writes the record digests into doc and parses it. The config carries
// [InstallRevision]. It accepts [installtest.SuiteRevision] for each role's template.
func Qualified(tb testing.TB, doc []byte, signer *installtest.Signer, store *installtest.Store) *install.Config {
	tb.Helper()
	doc = PinTemplates(tb, doc)
	doc = PinQualifications(tb, doc, signer, store)
	cfg, err := install.Parse(doc)
	if err != nil {
		tb.Fatalf("Parse: %v", err)
	}
	cfg, err = cfg.WithRevision(InstallRevision)
	if err != nil {
		tb.Fatal(err)
	}
	return cfg
}
