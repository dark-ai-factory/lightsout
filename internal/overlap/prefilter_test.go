// Copyright 2026 The Lightsout Authors
// SPDX-License-Identifier: Apache-2.0

package overlap

import (
	"math/rand/v2"
	"slices"
	"strings"
	"testing"
)

// matchesSpelling is the per-segment match of the pattern against one spelling, with no budget.
func matchesSpelling(m *declMatcher, spelling string) bool {
	return m.match(m.formsOf(spelling, lowerForm(spelling), key(spelling)))
}

// The prefilter must never reject a path the per-segment matcher accepts: it only spares the matcher the paths it cannot
// match (PIP-10).
func TestMayMatch_NeverRejectsAMatch(t *testing.T) { // PIP-10
	t.Parallel()
	patterns := []string{
		"a", "a/b", "*", "a/*", "**", "**/x*", "**/*x", "x*y", "**/x*y/z", "a/**/b", "**/a?b", "*/*.go", "a/**", "?", "a*a", "**/a*a",
		"src/**/*.go", "**/**/y?", "*x*", "db/?.sql", "DB/?.sql", "db/?.SQL", "docs/?.sql", "strasse/?.sql", "docs/?x/?.sql",
		"docs/??.sql", "**/?.sql", "db/??.sql", "A?/b", "**/a./?", "a.?",
	}
	paths := []string{
		"a", "a/b", "b", "x", "xy", "x/y", "a/x", "a/b/c", "a/x/b", "q/xz", "q/zx", "q/xyz/z", "q/axb", "aa", "a/aa", "a/a", "src/a/b.go",
		"src/b.go", "d/e.go", "e.go", "y1", "q/y1", "r/q/y1", "xx", "ax", "xa",
		"db/ß.sql", "DB/ß.sql", "db/ss.sql", "docs/ß.sql", "docs./ß.sql", "DOCS/ß.sql.", "docs/Ax./ß.sql", "docs/ß.sql.x", "straße/ß.sql",
		"A./b", "a../b", "a..", "a./x", "Aß/b", "x/a./y",
	}
	check := func(pat, p string) {
		t.Helper()
		m, ok := newDeclMatcher(pat)
		if !ok {
			t.Fatalf("newDeclMatcher(%q) not ok", pat)
		}
		if matchesSpelling(m, p) && !m.may(p, lowerForm(p), key(p)) {
			t.Errorf("may(%q) rejects %q, which the pattern matches", pat, p)
		}
	}
	for _, pat := range patterns {
		for _, p := range paths {
			check(pat, p)
		}
	}
	// A random comparison over small alphabets that include a length-changing fold, a trailing dot and a case difference.
	rng := rand.New(rand.NewPCG(1, 2))
	patSegs := []string{"a", "b", "ss", "?", "*", "**", "a?", "?s", "??", "*.", "a.", "x?", "?.sql", "B", "A*"}
	pathSegs := []string{"a", "A", "b", "ß", "ss", "SS", "a.", "A.", "ß.", "x1", "ß.sql", "S.sql", "é", "e\u0301"}
	join := func(alphabet []string, maxSegs int) string {
		n := 1 + rng.IntN(maxSegs)
		segs := make([]string, n)
		for i := range segs {
			segs[i] = alphabet[rng.IntN(len(alphabet))]
		}
		return strings.Join(segs, "/")
	}
	for range 4000 {
		check(join(patSegs, 4), join(pathSegs, 4))
	}
}

// A literal segment equal after the lower-case form is equal by key: the inverted index looks a pattern's folded literals up
// among the segments of the keys, so a literal that one of the forms matches has to be found there (PIP-10).
func TestSegmentKey_InvariantUnderLowerForm(t *testing.T) { // PIP-10
	t.Parallel()
	for r := rune(0); r < 0x20000; r++ {
		if r >= 0xD800 && r < 0xE000 {
			continue
		}
		for _, s := range []string{"a" + string(r) + "b", "a" + string(r) + ".", string(r) + " "} {
			if key(s) != key(lowerForm(s)) {
				t.Fatalf("key(%q) = %q, but key(lowerForm) = %q", s, key(s), key(lowerForm(s)))
			}
		}
	}
}

// A match is charged by runes, as pathglob documents it, for each distinct form tried, and the prefilter is charged len+1 of
// each form's text before it runs. A pair whose cost is exact gets the exact answer (no match) with that budget and fails
// closed, naming the pattern, with one unit less (PIP-10).
func TestOverlap_BudgetEdge(t *testing.T) { // PIP-10
	t.Parallel()
	mk := func(change string, declared []string, file string) Footprint {
		f, err := Classify(change, "feature-"+change, []Change{{Path: file}}, nil, declared)
		if err != nil {
			t.Fatalf("Classify: %v", err)
		}
		return f
	}
	for _, tc := range []struct {
		name, pattern, file string
		// cost is the units one probe takes, by hand. A form is one pattern spelling against one text.
		cost, scan int64
	}{
		// One form (the pattern, the spelling, its lower form and its key are alike): the prefilter scans 1+4 bytes, the
		// matcher takes (2+1) x (4+1) for the 2 runes of the pattern against the 4 runes of the path.
		{"one form", "a/?", "a/bc", 5 + 15, 5},
		// Three forms: the prefilter scans 1+7+7+7 bytes (the key db/ssxz is 7), the matcher takes (6+1) x (6+1) twice and
		// (6+1) x (7+1) for the key.
		{"three forms", "DB/?*y?", "db/ßxz", 22 + 49 + 49 + 56, 22},
	} {
		decl, files := mk("decl", []string{tc.pattern}, "other/x.go"), mk("files", nil, tc.file)
		for _, c := range []struct {
			units int64
			want  []string
		}{{tc.cost, nil}, {tc.cost + 1, nil}, {tc.cost - 1, []string{tc.pattern}}, {tc.scan - 1, []string{tc.pattern}}, {tc.scan, []string{tc.pattern}}, {0, []string{tc.pattern}}} {
			for dir, pair := range map[string][2]Footprint{"declaring first": {decl, files}, "declaring second": {files, decl}} {
				got, sp := overlapMeasured(pair[0], pair[1], c.units)
				if !slices.Equal(got.Declared, c.want) {
					t.Errorf("%s, budget %d, %s: Declared = %v, want %v", tc.name, c.units, dir, got.Declared, c.want)
				}
				if sp.Units > c.units {
					t.Errorf("%s, budget %d, %s: spent %d, over the budget", tc.name, c.units, dir, sp.Units)
				}
				if c.units >= tc.cost && (sp.Units != tc.cost || sp.Exhausted) {
					t.Errorf("%s, budget %d, %s: spent %d (exhausted %v), want exactly %d", tc.name, c.units, dir, sp.Units, sp.Exhausted, tc.cost)
				}
				if c.units < tc.cost && !sp.Exhausted {
					t.Errorf("%s, budget %d, %s: not exhausted", tc.name, c.units, dir)
				}
			}
		}
	}
}
