// Copyright 2026 The Lightsout Authors
// SPDX-License-Identifier: Apache-2.0

package overlap_test

import (
	"slices"
	"testing"

	"github.com/elliott-davis/lightsout/internal/overlap"
)

func withDeclared(t *testing.T, change string, declared []string, paths ...string) overlap.Footprint {
	t.Helper()
	var cs []overlap.Change
	for _, p := range paths {
		cs = append(cs, overlap.Change{Path: p})
	}
	f, err := overlap.Classify(change, "feature-"+change, cs, nil, declared)
	if err != nil {
		t.Fatalf("Classify: %v", err)
	}
	return f
}

func TestOverlap_DeclaredMatchesOriginalSpelling(t *testing.T) { // PIP-10
	t.Parallel()
	// ß folds to ss, so the folded key of db/ß.sql is db/ss.sql: a one-character wildcard reaches the file only by its
	// original spelling, and a two-character one only by the folded key.
	for _, tc := range []struct {
		name    string
		pattern string
		files   []string
	}{
		{"original spelling", "db/?.sql", []string{"db/ß.sql"}},
		{"folded key", "db/??.sql", []string{"db/ß.sql"}},
		{"two spellings of one key", "db/?.sql", []string{"db/ss.sql", "db/ß.sql"}},
		{"two spellings, folded pattern", "db/??.sql", []string{"db/ß.sql", "db/ss.sql"}},
		// Case differs in the directory, the extension, or both, where the key (db/ss.sql) lost the length and the written
		// pair lost the case: only the lower-cased pattern against the NFC, rune-lower-cased spelling reaches it.
		{"pattern upper-case directory", "DB/?.sql", []string{"db/ß.sql"}},
		{"pattern upper-case extension", "db/?.SQL", []string{"db/ß.sql"}},
		{"file upper-case directory", "db/?.sql", []string{"DB/ß.sql"}},
		{"both mixed case", "DB/a?.sql", []string{"Db/Aß.sql"}},
		// Each segment decides alone: a trailing dot or a case difference in one segment and a length-changing fold in another.
		{"dotted directory, wildcard counts characters", "docs/?.sql", []string{"docs./ß.sql"}},
		{"folded directory, wildcard counts characters", "strasse/?.sql", []string{"straße/ß.sql"}},
		{"upper-case directory, dotted file", "docs/?.sql", []string{"DOCS/ß.sql."}},
		{"key of one segment, spelling of another", "docs/?x/?.sql", []string{"docs/Ax./ß.sql"}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			decl := withDeclared(t, "decl", []string{tc.pattern}, "other/file.go")
			files := withDeclared(t, "files", nil, tc.files...)
			for dir, c := range map[string]overlap.Conflict{"declaring first": overlap.Overlap(decl, files), "declaring second": overlap.Overlap(files, decl)} {
				if !c.Any() || !slices.Equal(c.Declared, []string{tc.pattern}) {
					t.Errorf("%s: %q against %q = %+v, want the pattern in Declared", dir, tc.pattern, tc.files, c)
				}
			}
		})
	}
	// A pattern that reaches no spelling does not match.
	for _, tc := range []struct {
		pattern string
		files   []string
	}{
		{"db/?.sql", []string{"db/abc.sql", "db/ab.sqlx"}},
		{"docs/??.sql", []string{"docs/ß.sql.x"}},
		{"docs/?.sql", []string{"docs/ß.sqlx", "docs./ßß.sql"}},
		{"docs/?x/?.sql", []string{"docs/Ax./ßß.sql", "docs/Axx./ß.sql"}},
		{"strasse/?.sql", []string{"strasse2/ß.sql", "other/ß.sql"}},
	} {
		decl := withDeclared(t, "decl", []string{tc.pattern}, "other/file.go")
		files := withDeclared(t, "files", nil, tc.files...)
		for dir, c := range map[string]overlap.Conflict{"declaring first": overlap.Overlap(decl, files), "declaring second": overlap.Overlap(files, decl)} {
			if c.Any() {
				t.Errorf("%s: %q against %q overlap: %+v", dir, tc.pattern, tc.files, c)
			}
		}
	}
}

func TestOverlap_InvalidKeyFileMatchesEveryPattern(t *testing.T) { // PIP-10
	t.Parallel()
	// A file named only by an invisible character folds to nothing: it cannot be told apart from any other, so a
	// pattern whose literal prefix is elsewhere still conflicts with it, as does another file that folds to nothing.
	hidden := withDeclared(t, "hidden", nil, "docs/\u200b")
	for _, pattern := range []string{"src/**/*.go", "src/main.go", "**/*.md", "*/x?"} {
		decl := withDeclared(t, "decl", []string{pattern}, "other/file.go")
		for _, c := range []overlap.Conflict{overlap.Overlap(decl, hidden), overlap.Overlap(hidden, decl)} {
			if !slices.Equal(c.Declared, []string{pattern}) {
				t.Errorf("pattern %q: conflict = %+v, want it declared against the file that folds to nothing", pattern, c)
			}
		}
	}
	if c := overlap.Overlap(hidden, withDeclared(t, "both", nil, "docs/\u200b")); !c.Any() {
		t.Error("two files that fold to nothing do not conflict")
	}
}
