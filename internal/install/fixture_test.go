// Copyright 2026 The Lightsout Authors
// SPDX-License-Identifier: Apache-2.0

package install_test

import (
	"flag"
	"os"
	"regexp"
	"slices"
	"strings"
	"testing"

	"github.com/elliott-davis/lightsout/internal/catalog"
	"github.com/elliott-davis/lightsout/internal/catalog/catalogtest"
	"github.com/elliott-davis/lightsout/internal/contract"
	"github.com/elliott-davis/lightsout/internal/harness"
	"github.com/elliott-davis/lightsout/internal/install"
	"github.com/elliott-davis/lightsout/internal/install/installtest"
)

var update = flag.Bool("update", false, "rewrite the template and policy digests, the qualifier key and the qualification digests of testdata/valid.yaml")

const validPath = "testdata/valid.yaml"

// fixtureRoles are the roles of testdata/valid.yaml in file order.
var fixtureRoles = []string{"coder", "pr-reviewer", "security-reviewer", "payments-specialist"}

func qualifier() *installtest.Signer { return installtest.NewSigner("q1", "fixture") }

func validYAML(t *testing.T) string {
	t.Helper()
	data, err := os.ReadFile(validPath)
	if err != nil {
		t.Fatal(err)
	}
	return string(data)
}

func mustParse(t *testing.T, doc string) *install.Config {
	t.Helper()
	cfg, err := install.Parse([]byte(doc))
	if err != nil {
		t.Fatalf("Parse: %v", err)
	}
	return cfg
}

// replaceOnce replaces the one occurrence of old in doc, failing if there is not exactly one.
func replaceOnce(t *testing.T, doc, old, repl string) string {
	t.Helper()
	if n := strings.Count(doc, old); n != 1 {
		t.Fatalf("%q occurs %d times in the fixture, want 1", old, n)
	}
	return strings.Replace(doc, old, repl, 1)
}

var keyLine = regexp.MustCompile(`(?m)(\{ id: q1, key: )"[^"]*"`)

// TestFixture_IsCurrent keeps testdata/valid.yaml in step with the code that defines what it pins: each role's
// template digest is the real catalog digest of its template, each harness policy digest is harness.PolicyDigest,
// and the qualifier key and qualification digests cover the profiles in it. A fixture whose records are stale would
// make every admission test fail for the wrong reason. Run with -update after changing a profile, a template or the
// launch policy. -update rewrites, in this order: the template digests, the policy digests, then the qualification
// digests.
func TestFixture_IsCurrent(t *testing.T) { // NFR-2
	doc := validYAML(t)
	if *update {
		data := catalogtest.PinTemplates(t, []byte(doc))
		data = catalogtest.PinPolicies(t, data)
		data = catalogtest.PinQualifications(t, data, qualifier(), nil)
		doc = keyLine.ReplaceAllString(string(data), `${1}"`+qualifier().PublicKey()+`"`)
		if err := os.WriteFile(validPath, []byte(doc), 0o600); err != nil {
			t.Fatal(err)
		}
	}
	cfg := mustParse(t, doc)
	cat, err := catalog.New()
	if err != nil {
		t.Fatal(err)
	}
	for _, role := range fixtureRoles {
		profile, ok := cfg.Role(role)
		if !ok {
			t.Fatalf("fixture lacks role %s", role)
		}
		_, digest := installtest.Encode(qualifier().Record(profile.TupleDigest(), install.ResultPass))
		if profile.Qualification != digest {
			t.Errorf("role %s: qualification is %s, want %s (run go test ./internal/install -run Fixture -update)", role, profile.Qualification, digest)
		}
		if want := catalogtest.TemplateFor(t, cat, cfg, role).Digest(); profile.Profile.Template.Digest != want {
			t.Errorf("role %s: template digest is %s, want the catalog's %s (run with -update)", role, profile.Profile.Template.Digest, want)
		}
		if want := harness.PolicyDigest(harness.Kind(profile.Profile.Harness.Name)); profile.Profile.Harness.Policy != want {
			t.Errorf("role %s: harness policy is %s, want %s (run with -update)", role, profile.Profile.Harness.Policy, want)
		}
	}
	for _, role := range fixtureRoles {
		profile, _ := cfg.Role(role)
		want := install.AcceptedSuite{Template: profile.Profile.Template.Digest, Revision: installtest.SuiteRevision}
		if !slices.Contains(cfg.QualificationSuites(), want) {
			t.Errorf("role %s: the fixture does not accept the suite revision %s its records carry for template %s", role, want.Revision, want.Template)
		}
	}
	if !strings.Contains(doc, qualifier().PublicKey()) {
		t.Errorf("the fixture does not list the fixture signer's key (run with -update)")
	}
}

// fixtureRevision is the install revision baselineOf gives a config that has none.
const fixtureRevision = "d4d4d4d4d4d4d4d4d4d4d4d4d4d4d4d4d4d4d4d4"

// baselineOf returns cfg's baseline, giving a config without an install revision fixtureRevision first.
func baselineOf(t *testing.T, cfg *install.Config) contract.Baseline {
	t.Helper()
	if cfg.Revision() == "" {
		var err error
		if cfg, err = cfg.WithRevision(fixtureRevision); err != nil {
			t.Fatal(err)
		}
	}
	b, err := cfg.Baseline()
	if err != nil {
		t.Fatal(err)
	}
	return b
}

// coderPins returns the coder's template and harness policy digests in the fixture. The template digest is the
// coder's alone among the roles, and again in qualificationSuites.
func coderPins(t *testing.T) (template, policy string) {
	t.Helper()
	coder, ok := mustParse(t, validYAML(t)).Role("coder")
	if !ok {
		t.Fatal("fixture lacks the coder")
	}
	return coder.Profile.Template.Digest, coder.Profile.Harness.Policy
}
