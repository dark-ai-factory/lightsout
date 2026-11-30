// Copyright 2026 The Lightsout Authors
// SPDX-License-Identifier: Apache-2.0

package overlap

import (
	"math/rand/v2"
	"strings"
	"testing"

	"github.com/elliott-davis/lightsout/internal/pathglob"
)

// The indexed match (the inverted index, the literal-prefix narrowing and the prefilter) must give the answer of the
// plain per-segment matcher run on every file, and never fewer hits than the rule before WI-26d, which matched the folded
// pattern against each file's key with pathglob (PIP-10).
func TestDeclaredHit_AgreesWithBruteForce(t *testing.T) { // PIP-10
	t.Parallel()
	rng := rand.New(rand.NewPCG(7, 11))
	patSegs := []string{
		"a", "b", "ss", "A", "SS", "ß", "a.", "a-b", "a.b", "x-", "?", "*", "**", "a?", "?s", "??", "*.", "x?", "?.sql", "*.go", "B", "A*", "é", "é",
		"d-*", "*-d", "s*s", "ß*",
	}
	fileSegs := []string{
		"a", "A", "b", "B", "ß", "ss", "SS", "a.", "A.", "ß.", "a-b", "a.b", "x-", "x1", "ß.sql", "S.sql", "é", "é", "d-x", "x-d", "ssaß", "e.go", "straße",
	}
	join := func(alphabet []string, maxSegs int) string {
		segs := make([]string, 1+rng.IntN(maxSegs))
		for i := range segs {
			segs[i] = alphabet[rng.IntN(len(alphabet))]
		}
		return strings.Join(segs, "/")
	}
	for range 5000 {
		pat := join(patSegs, 4)
		files := make([]string, 1+rng.IntN(6))
		for i := range files {
			files[i] = join(fileSegs, 4)
		}
		checkAgainstBruteForce(t, pat, files)
	}
}

// checkAgainstBruteForce compares declaredHit of the pattern over the files with the plain matcher run on every file.
func checkAgainstBruteForce(t *testing.T, pat string, files []string) {
	t.Helper()
	d := newIndex(Footprint{Declared: []string{pat}}).decls[0]
	other := newIndex(Footprint{Files: files})
	got := declaredHit(d, other, &budget{left: 1 << 62})
	if d.m == nil {
		if !got {
			t.Fatalf("pattern %q cannot be matched reliably, yet declaredHit = false", pat)
		}
		return
	}
	invalid := false
	want := false
	for _, f := range files {
		k := key(f)
		if !validKey(k) {
			invalid = true
			continue
		}
		if d.m.match(d.m.formsOf(f, lowerForm(f), k)) {
			want = true
		}
	}
	if invalid {
		if !got {
			t.Fatalf("pattern %q, files %q: a file with an invalid key is matched by every pattern", pat, files)
		}
		return
	}
	if got != want {
		t.Fatalf("pattern %q, files %q: declaredHit = %v, brute force = %v", pat, files, got, want)
	}
	if folded, ok := foldPattern(pat); ok {
		p, err := pathglob.Compile(folded)
		if err != nil {
			return
		}
		for _, f := range files {
			if p.Match(key(f)) && !got {
				t.Fatalf("pattern %q, files %q: the folded pattern matches key(%q), but declaredHit = false", pat, files, f)
			}
		}
	}
}
