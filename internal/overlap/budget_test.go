// Copyright 2026 The Lightsout Authors
// SPDX-License-Identifier: Apache-2.0

package overlap

import (
	"fmt"
	"math/rand/v2"
	"slices"
	"strings"
	"testing"
	"time"
)

// zwsp is a zero-width space: a name made only of it folds to nothing.
const zwsp = "\u200b"

func mustClassify(tb testing.TB, change string, cs []Change, declared []string) Footprint {
	tb.Helper()
	f, err := Classify(change, "feature-"+change, cs, nil, declared)
	if err != nil {
		tb.Fatalf("Classify: %v", err)
	}
	return f
}

// maxScopes is two footprints of [MaxFiles] files each, every file a dependency manifest in a directory of its own, so every
// file is a scope as well. The sides share half their directories.
func maxScopes(tb testing.TB) (a, b Footprint) {
	tb.Helper()
	build := func(change string, first int) Footprint {
		var cs []Change
		for i := range MaxFiles {
			cs = append(cs, Change{Path: fmt.Sprintf("d%d/go.mod", first+i)})
		}
		return mustClassify(tb, change, cs, nil)
	}
	return build("a", 0), build("b", MaxFiles/2)
}

// invalidScopes is [MaxFiles] files `dN/` plus a zero-width character, whose every key is invalid (a trailing empty segment),
// against [MaxFiles] `eN/go.mod` files and so as many scopes. No invalid key is under a scope.
func invalidScopes(tb testing.TB) (a, b Footprint) {
	tb.Helper()
	var as, bs []Change
	for i := range MaxFiles {
		as = append(as, Change{Path: fmt.Sprintf("d%d/", i) + zwsp})
		bs = append(bs, Change{Path: fmt.Sprintf("e%d/go.mod", i)})
	}
	return mustClassify(tb, "a", as, nil), mustClassify(tb, "b", bs, nil)
}

// maxDeclared is [MaxFiles] files `src/pkgN/fileN.go` against [MaxDeclared] patterns of the other side, every one opening
// with a wildcard so none can be narrowed by its literal prefix or a literal segment. Only one side declares: two sides that
// both open with a wildcard overlap by their prefixes, which settles every pattern before the matcher runs.
func maxDeclared(tb testing.TB) (a, b Footprint) {
	tb.Helper()
	var cs []Change
	for i := range MaxFiles {
		cs = append(cs, Change{Path: fmt.Sprintf("src/pkg%d/item%d.go", i, i)})
	}
	var declared []string
	for i := range MaxDeclared / 2 {
		declared = append(declared, fmt.Sprintf("**/x%d*", i), fmt.Sprintf("**/y%d?.txt", i))
	}
	return mustClassify(tb, "a", cs, nil), mustClassify(tb, "b", []Change{{Path: "other/file.go"}}, declared)
}

// adversarial is [MaxFiles] files of about 90 segments, each ending in "a", against [MaxDeclared] distinct patterns of the shape
// `**/*/` x 98 + `*a`. The last segment `*a` and the wildcard-only body let each pattern through the cheap prefilter for
// every path ending in "a", and each match costs about the pattern's runes times the path's. The patterns cannot match:
// each needs at least 99 segments and the files have 91.
func adversarial(tb testing.TB) (a, b Footprint) {
	tb.Helper()
	var cs []Change
	for i := range MaxFiles {
		cs = append(cs, Change{Path: strings.Repeat("d/", 89) + fmt.Sprintf("p%d/%da", i, i)})
	}
	var declared []string
	for i := range MaxDeclared {
		// Distinct by the bits of i, one in each of the first eight `*` blocks (`?` for a set bit).
		var pat strings.Builder
		for blk := range 98 {
			if blk < 8 && i>>blk&1 == 1 {
				pat.WriteString("**/?/")
			} else {
				pat.WriteString("**/*/")
			}
		}
		declared = append(declared, pat.String()+"*a")
	}
	return mustClassify(tb, "a", cs, nil), mustClassify(tb, "b", []Change{{Path: "other/file.go"}}, declared)
}

// longSegment is [MaxFiles] one-segment files of 254 bytes against [MaxDeclared] patterns of one segment of 207 runes:
// `*` + 200 x "a" + `xNNN?b`. The files end in "b", so the prefilter lets every one through, and a match of one pattern over
// one file is a rune product of about 50,000 steps that a count of segments would charge as 1.
func longSegment(tb testing.TB) (a, b Footprint) {
	tb.Helper()
	var cs []Change
	for i := range MaxFiles {
		cs = append(cs, Change{Path: fmt.Sprintf("%05d", i) + strings.Repeat("a", 248) + "b"})
	}
	var declared []string
	for i := range MaxDeclared {
		declared = append(declared, "*"+strings.Repeat("a", 200)+fmt.Sprintf("x%03d?b", i))
	}
	return mustClassify(tb, "a", cs, nil), mustClassify(tb, "b", []Change{{Path: "other/file.go"}}, declared)
}

// deepPath is [MaxFiles] files of 255 directory segments `D<n>` plus a name, with the directory in the spelling given, against
// [MaxDeclared] patterns of the shape `**/<word>N/*`, none of which any file has. With spellings, every key has two
// spellings (`Dß<n>` and `Dss<n>`, one key), so every spelling is a candidate.
func deepPath(word, dirs string, twoSpellings bool) func(tb testing.TB) (a, b Footprint) {
	return func(tb testing.TB) (a, b Footprint) {
		tb.Helper()
		dir := func(spelling string) string {
			var sb strings.Builder
			for n := range 255 {
				fmt.Fprintf(&sb, spelling, n)
				sb.WriteByte('/')
			}
			return sb.String()
		}
		var cs []Change
		for i := range MaxFiles {
			d := dir(dirs)
			if twoSpellings && i%2 == 1 {
				d = dir(strings.ReplaceAll(dirs, "ß", "ss"))
			}
			if twoSpellings {
				cs = append(cs, Change{Path: d + fmt.Sprintf("f%d", i/2)})
			} else {
				cs = append(cs, Change{Path: d + fmt.Sprintf("f%d", i)})
			}
		}
		var declared []string
		for i := range MaxDeclared {
			declared = append(declared, fmt.Sprintf("**/%s%d/*", word, i))
		}
		return mustClassify(tb, "a", cs, nil), mustClassify(tb, "b", []Change{{Path: "other/file.go"}}, declared)
	}
}

// mixedCase is [MaxFiles] mixed-case files `Src/PkgN/FileN.go` against [MaxDeclared] patterns of the realistic shapes
// `**/zzN/**` and `**/zzN/*`, none of which matches.
func mixedCase(tb testing.TB) (a, b Footprint) {
	tb.Helper()
	var cs []Change
	for i := range MaxFiles {
		cs = append(cs, Change{Path: fmt.Sprintf("Src/Pkg%d/File%d.go", i, i)})
	}
	var declared []string
	for i := range MaxDeclared / 2 {
		declared = append(declared, fmt.Sprintf("**/zz%d/**", i), fmt.Sprintf("**/zz%d/*", i))
	}
	return mustClassify(tb, "a", cs, nil), mustClassify(tb, "b", []Change{{Path: "Lib/x.go"}}, declared)
}

// budgetCases are the footprints the budget has to bound. None of the declared patterns matches any file, so the exact answer
// is no pattern in Declared; a case that spends the budget must fail closed instead (exhausted, with the patterns it did not
// resolve in Declared).
var budgetCases = []struct {
	name  string
	build func(testing.TB) (Footprint, Footprint)
	// exact says whether the realistic case stays inside the budget. A case that is not exact spends it.
	exact bool
}{
	{"every file a scope", maxScopes, true},
	{"every key invalid, every file a scope", invalidScopes, true},
	{"wildcard-first patterns, all files", maxDeclared, true},
	{"mixed-case zz patterns", mixedCase, true},
	{"deep path, patterns with no such literal", deepPath("zz", "D%d", false), true},
	{"deep path, two spellings of each key", deepPath("yy", "Dß%d", true), true},
	{"adversarial many-segment patterns", adversarial, false},
	{"long single segment", longSegment, false},
}

// The budget bounds every step, and the bound is checked by the units charged, not by a clock (PIP-10): each case spends at
// most MatchBudget, and gives either the exact answer or the fail-closed one, never a no-overlap answer for a pattern it did
// not resolve.
func TestOverlap_MaxFilesWithinBudget(t *testing.T) { // PIP-10
	t.Parallel()
	for _, tc := range budgetCases {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			a, b := tc.build(t)
			for dir, pair := range map[string][2]Footprint{"declaring first": {a, b}, "declaring second": {b, a}} {
				c, sp := overlapMeasured(pair[0], pair[1], MatchBudget)
				t.Logf("%s: %d x %d files, %d x %d scopes, %d x %d patterns: spent %d of %d units (exhausted %v)", dir,
					len(a.Files), len(b.Files), len(a.Scopes), len(b.Scopes), len(a.Declared), len(b.Declared), sp.Units, MatchBudget, sp.Exhausted)
				checkBudgetCase(t, dir, tc.exact, slices.Concat(a.Declared, b.Declared), c, sp)
				if tc.name == "every file a scope" && !c.Any() {
					t.Errorf("%s: half-shared directories do not overlap", dir)
				}
			}
		})
	}
}

// checkBudgetCase asserts the budget's bound: at most MatchBudget spent; no pattern reported by a realistic case; a spent
// budget reports patterns, and every pattern it did not resolve (the patterns are tried in sorted order, so every one after
// the first reported) is in Declared.
func checkBudgetCase(t *testing.T, dir string, exact bool, patterns []string, c Conflict, sp spend) {
	t.Helper()
	if sp.Units > MatchBudget {
		t.Errorf("%s: spent %d units, over the budget of %d", dir, sp.Units, MatchBudget)
	}
	switch {
	case exact && (sp.Exhausted || len(c.Declared) > 0):
		t.Errorf("%s: realistic patterns tripped the budget or matched: exhausted %v, %d Declared", dir, sp.Exhausted, len(c.Declared))
	case !exact && !sp.Exhausted:
		t.Errorf("%s: the case was meant to spend the budget and did not (%d units)", dir, sp.Units)
	case !exact && len(c.Declared) == 0:
		t.Errorf("%s: the budget ran out but no pattern was reported (it must fail closed)", dir)
	}
	if !sp.Exhausted || len(patterns) == 0 {
		return
	}
	first := slices.IndexFunc(patterns, func(p string) bool { return slices.Contains(c.Declared, p) })
	if first < 0 {
		t.Fatalf("%s: exhausted, with no pattern in Declared", dir)
	}
	for _, p := range patterns[first:] {
		if !slices.Contains(c.Declared, p) {
			t.Errorf("%s: pattern %.40q was left unresolved after the budget ran out, but is not in Declared", dir, p)
		}
	}
}

// A wall-clock canary: it exists only to catch unbudgeted work, such as the 60 s cases that a count of segments let through,
// and so its bound is generous (30 s, under -race on a loaded machine too). It does not run in parallel with other tests. The
// units above are the assertion, and BenchmarkOverlap_MaxFiles carries the timing numbers.
func TestOverlap_MaxFilesCanary(t *testing.T) { // PIP-10
	for _, tc := range budgetCases {
		a, b := tc.build(t)
		start := time.Now()
		Overlap(a, b)
		if took := time.Since(start); took > 30*time.Second {
			t.Errorf("%s: Overlap took %v: some work is not charged to the budget", tc.name, took)
		}
	}
}

// An invalid key under a scope is found by a search of the sorted invalid keys, and agrees with the brute-force reading
// "under(key(f), scope) for some invalid file f" (PIP-10).
func TestScopesOf_InvalidKeys(t *testing.T) { // PIP-10
	t.Parallel()
	for _, tc := range []struct {
		name   string
		file   string
		scope  string
		covers bool
	}{
		{"invalid key really under the scope", "e3/" + zwsp, "e3", true},
		{"invalid key deeper under the scope", "e3/x/" + zwsp, "e3", true},
		{"invalid key at the scope", "e3" + zwsp + "/" + zwsp, "e3", true},
		{"a sibling that shares the prefix", "e30/" + zwsp, "e3", false},
		{"a sibling that sorts between", "e3-x/" + zwsp, "e3", false},
		{"another directory", "d3/" + zwsp, "e3", false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			a := mustClassify(t, "a", []Change{{Path: tc.file}}, nil)
			b := mustClassify(t, "b", []Change{{Path: tc.scope + "/go.mod"}}, nil)
			if k := key(tc.file); validKey(k) {
				t.Fatalf("key(%q) = %q is valid: the case is not about an invalid key", tc.file, k)
			}
			got := map[string]bool{}
			scopesOf(newIndex(b), newIndex(a), got)
			if got[tc.scope] != tc.covers {
				t.Errorf("scopesOf = %v, want %q covered = %v", got, tc.scope, tc.covers)
			}
			if brute := under(key(tc.file), key(tc.scope)); brute != tc.covers {
				t.Errorf("the table disagrees with the reference: under = %v", brute)
			}
		})
	}
	// Against a brute-force reference, on a small random sample.
	rng := rand.New(rand.NewPCG(7, 9))
	dirs := []string{"e1", "e10", "e1-x", "e1.x", "e2", "e1/x", "d1"}
	for range 200 {
		var files []Change
		for range 1 + rng.IntN(4) {
			files = append(files, Change{Path: dirs[rng.IntN(len(dirs))] + "/" + zwsp})
		}
		var scopes []Change
		for range 1 + rng.IntN(4) {
			scopes = append(scopes, Change{Path: dirs[rng.IntN(len(dirs))] + "/go.mod"})
		}
		a, b := mustClassify(t, "a", files, nil), mustClassify(t, "b", scopes, nil)
		got := map[string]bool{}
		scopesOf(newIndex(b), newIndex(a), got)
		want := map[string]bool{}
		for _, s := range b.Scopes {
			for _, f := range a.Files {
				if under(key(f), key(s)) {
					want[s] = true
				}
			}
		}
		if !slices.Equal(sortedKeys(got), sortedKeys(want)) {
			t.Errorf("files %v, scopes %v: scopesOf = %v, brute force = %v", a.Files, b.Scopes, sortedKeys(got), sortedKeys(want))
		}
	}
}

func BenchmarkOverlap_MaxFiles(b *testing.B) {
	for _, tc := range budgetCases {
		b.Run(tc.name, func(b *testing.B) {
			x, y := tc.build(b)
			b.ResetTimer()
			var units int64
			for range b.N {
				_, sp := overlapMeasured(x, y, MatchBudget)
				units = sp.Units
			}
			b.ReportMetric(float64(units), "units/op")
		})
	}
}
