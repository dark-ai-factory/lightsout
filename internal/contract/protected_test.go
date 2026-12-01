// Copyright 2026 The Lightsout Authors
// SPDX-License-Identifier: Apache-2.0

package contract

import (
	"errors"
	"slices"
	"strings"
	"testing"

	"github.com/google/go-cmp/cmp"
)

func protectedPolicy(t *testing.T, protected ...string) *Policy {
	t.Helper()
	b := testBaseline()
	b.Protected = protected
	p, err := compileWith(t, b, tc{"", writableAll})
	if err != nil {
		t.Fatal(err)
	}
	return p
}

func TestProtectedLocations_LiteralPrefixesAndAncestors(t *testing.T) { // CON-6
	t.Parallel()
	p := protectedPolicy(t, ".github/workflows/**", ".github/actions/**", ".github/CODEOWNERS", "CODEOWNERS", "docs/CODEOWNERS", "oracle/**/x.yml", "**/secret", "*.pem")
	want := []string{".github", ".github/CODEOWNERS", ".github/actions", ".github/workflows", "CODEOWNERS", "docs", "docs/CODEOWNERS", "oracle"}
	if diff := cmp.Diff(want, p.ProtectedLocations()); diff != "" {
		t.Errorf("ProtectedLocations (-want +got):\n%s", diff)
	}
	got := p.ProtectedLocations()
	got[0] = "mutated"
	if p.ProtectedLocations()[0] == "mutated" {
		t.Error("ProtectedLocations returned the policy's own slice")
	}
}

func TestProtectedAncestor(t *testing.T) { // CON-6
	t.Parallel()
	p := protectedPolicy(t, ".github/workflows/**", ".github/CODEOWNERS", "docs/CODEOWNERS")
	tests := []struct {
		name string
		path string
		want bool
	}{
		{"exact ancestor", ".github", true},
		{"exact directory", ".github/workflows", true},
		{"exact file location", ".github/CODEOWNERS", true},
		{"case variant of ancestor", ".GitHub", true},
		{"case variant of nested directory", ".github/Workflows", true},
		{"trailing dot variant", ".github.", true},
		{"combining mark variant", "do\u0302cs", true},
		{"precomposed variant", "d\u00f4cs", true},
		{"invisible character variant", ".git\u200bhub", true},
		{"unrelated sibling", ".githubx", false},
		{"unrelated sibling below", ".githubx/foo", false},
		{"a file below the directory is the patterns' business", ".github/workflows/x.yml", false},
		{"other directory", "src", false},
		{"invalid path", "a//b", false},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			t.Parallel()
			if got := p.ProtectedAncestor(tt.path); got != tt.want {
				t.Errorf("ProtectedAncestor(%q) = %v, want %v", tt.path, got, tt.want)
			}
		})
	}
}

func TestProtectedLeafLocations(t *testing.T) { // CON-6
	t.Parallel()
	p := protectedPolicy(t, ".github/workflows/**", "ci/release.yml", "oracle/**/x.yml")
	want := []string{".github/CODEOWNERS", "CODEOWNERS", "ci/release.yml", "docs/CODEOWNERS"}
	if diff := cmp.Diff(want, p.ProtectedLeafLocations()); diff != "" {
		t.Errorf("ProtectedLeafLocations (-want +got):\n%s", diff)
	}
	all := p.ProtectedLocations()
	for _, dir := range []string{".github", ".github/workflows", "ci", "docs", "oracle"} {
		found := false
		for _, l := range all {
			found = found || l == dir
		}
		if !found {
			t.Errorf("ProtectedLocations lacks the directory %q: %v", dir, all)
		}
	}
}

// An install that protects CODEOWNERS only with a wildcard pattern still gets the CODEOWNERS locations and their
// ancestors guarded in every folded form.
func TestProtectedAncestor_CoversCodeownersLocationsWhateverThePatterns(t *testing.T) { // CON-6, CON-2
	t.Parallel()
	p := protectedPolicy(t, "**/CODEOWNERS")
	for _, path := range []string{"Docs", ".GitHub", "docs", ".github", "DOCS/codeowners", ".github/CODEOWNERS", "codeowners"} {
		if !p.ProtectedAncestor(path) {
			t.Errorf("ProtectedAncestor(%q) = false, want true", path)
		}
	}
	for _, path := range []string{"docsx", ".githubx", "src"} {
		if p.ProtectedAncestor(path) {
			t.Errorf("ProtectedAncestor(%q) = true, want false", path)
		}
	}
}

func TestPathPolicy_AccessFoldedOnlyWhenNothingMatchedAsWritten(t *testing.T) { // CON-7, SEC-10
	t.Parallel()
	p := mustCompile(t, tc{"", "paths:\n  writable: ['**']\n  readOnly: ['api/**']\n  forbidden: ['deploy/**']\n"})
	tests := []struct {
		name   string
		path   string
		access Access
		folded bool
	}{
		{"read-only as written", "api/billing/spec.yml", AccessReadOnly, false},
		{"writable as written", "src/x.go", AccessWritable, false},
		{"forbidden as written", "deploy/x", AccessForbidden, false},
		{"case variant", "API/billing/spec.yml", AccessReadOnly, true},
		{"zero-width space variant", "a\u200bpi/billing/spec.yml", AccessReadOnly, true},
		{"trailing dot variant", "api./billing/spec.yml", AccessReadOnly, true},
		{"combining mark variant", "ap\u0301i/billing/spec.yml", AccessReadOnly, true},
		{"forbidden by case only", "Deploy/x", AccessForbidden, true},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			t.Parallel()
			pp, err := p.ForPath(tt.path)
			if err != nil {
				t.Fatal(err)
			}
			if pp.Access != tt.access || pp.AccessFolded != tt.folded {
				t.Errorf("access = %v, folded = %v; want %v, %v", pp.Access, pp.AccessFolded, tt.access, tt.folded)
			}
			eff, err := p.Resolve([]string{tt.path})
			if err != nil {
				t.Fatal(err)
			}
			if eff.Paths[0].AccessFolded != tt.folded {
				t.Errorf("Resolve folded = %v, want %v", eff.Paths[0].AccessFolded, tt.folded)
			}
		})
	}
}

func TestSegmentKey(t *testing.T) { // CON-7, SEC-10
	t.Parallel()
	same := []string{"billing", "Billing", "BILLING", "billing.", "b\u00edlling", "bi\u0301lling", "bil\u200bling"}
	for _, s := range same {
		if SegmentKey(s) != SegmentKey("billing") {
			t.Errorf("SegmentKey(%q) differs from billing", s)
		}
	}
	for _, s := range []string{"billing2", "bil-ling", "illing", "bills"} {
		if SegmentKey(s) == SegmentKey("billing") {
			t.Errorf("SegmentKey(%q) equals billing", s)
		}
	}
}

func linksPolicy(t *testing.T) *Policy {
	t.Helper()
	return protectedPolicy(t, ".github/workflows/**", "CODEOWNERS", "**/Makefile", "**/.claude/**", "**/CLAUDE.md", "**/vendor/**", "docs/**/.*")
}

func TestProtectedLinks(t *testing.T) { // CON-6, SEC-1
	t.Parallel()
	p := linksPolicy(t)
	included := []string{"Makefile", "MAKEFILE", ".claude", "sub/.claude", "sub/CLAUDE.md", "vendor", ".github", ".GitHub", "docs/x", ".factory.yaml"}
	excluded := []string{"sub", "notes/link", "README.md", ".githubx", "src/x.md"}
	for _, path := range included {
		t.Run("included "+path, func(t *testing.T) {
			t.Parallel()
			got, err := p.ProtectedLinks([]string{path})
			if err != nil || len(got) != 1 {
				t.Errorf("ProtectedLinks(%q) = %v, %v, want the path", path, got, err)
			}
		})
	}
	for _, path := range excluded {
		t.Run("excluded "+path, func(t *testing.T) {
			t.Parallel()
			got, err := p.ProtectedLinks([]string{path})
			if err != nil || len(got) != 0 {
				t.Errorf("ProtectedLinks(%q) = %v, %v, want none", path, got, err)
			}
		})
	}
	t.Run("sorted and deduplicated", func(t *testing.T) {
		t.Parallel()
		got, err := p.ProtectedLinks([]string{"vendor", "src/x.md", "Makefile", "vendor", ".claude", "Makefile"})
		if err != nil {
			t.Fatal(err)
		}
		if diff := cmp.Diff([]string{".claude", "Makefile", "vendor"}, got); diff != "" {
			t.Errorf("ProtectedLinks (-want +got):\n%s", diff)
		}
	})
}

func TestProtectedLinks_FailsClosed(t *testing.T) { // CON-6, SEC-1
	t.Parallel()
	t.Run("too many paths", func(t *testing.T) {
		t.Parallel()
		paths := make([]string, MaxResolvePaths+1)
		for i := range paths {
			paths[i] = "src/x.md"
		}
		if _, err := linksPolicy(t).ProtectedLinks(paths); !errors.Is(err, ErrTooComplex) {
			t.Errorf("err = %v, want ErrTooComplex", err)
		}
	})
	t.Run("over budget", func(t *testing.T) {
		t.Parallel()
		p := linksPolicy(t)
		p.resolveBudget = 1
		if _, err := p.ProtectedLinks([]string{"src/x.md", "src/y.md"}); !errors.Is(err, ErrTooComplex) {
			t.Errorf("err = %v, want ErrTooComplex", err)
		}
	})
	t.Run("uncomputable forms are included", func(t *testing.T) {
		t.Parallel()
		// U+023A grows when lower-cased: valid as written, too long in the folded forms (see fold_test.go).
		long := "a/" + strings.Repeat("\u023a", 100)
		paths := []string{long, "a/\u200b/x", "a/.../x"}
		got, err := linksPolicy(t).ProtectedLinks(paths)
		if err != nil {
			t.Fatal(err)
		}
		want := slices.Clone(paths)
		slices.Sort(want)
		if diff := cmp.Diff(want, got); diff != "" {
			t.Errorf("ProtectedLinks (-want +got):\n%s", diff)
		}
	})
}
