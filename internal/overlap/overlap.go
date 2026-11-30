// Copyright 2026 The Lightsout Authors
// SPDX-License-Identifier: Apache-2.0

// Package overlap decides whether two changes touch the same ground (PIP-10, INT-18): the pure part, a library with no
// I/O. A change's footprint is the hand-written files it changes, counting both sides of a rename; the dependency
// manifests it changes, each scoped to its directory; and the non-switchable paths its plan declares. Two footprints
// overlap when they share a hand-written file, when a dependency scope of one covers a file of the other, when a
// declared path pattern of one matches a file of the other or reaches the same ground as one of the other's, or when
// either is global. Everything is compared by the folded form of each path segment, so a case or Unicode variant of a
// name is the same name. A declared pattern is matched segment by segment: pattern segment i matches path segment j when the
// segment as written matches the segment as written, or the lower-cased segment matches the NFC, rune-lower-cased one, or
// the folded segment matches the segment's key, so a wildcard that counts characters reaches the name either way, and each
// segment decides alone (`**` aligns them as in pathglob). The matching has a deterministic work budget ([MatchBudget]),
// charged for every prefilter scan and every match of every spelling; when it is spent the unresolved patterns fail closed.
//
// A generated file is a footprint of its source, never of its own, and only when independent evidence (the contract's
// paths.generated, the caller's generated function) says so. A path without that evidence is hand-written. The
// library fails closed: a change of more than [MaxFiles] files is global, and an invalid path is an error.
//
// Wiring it into the plan and the per-diff checks is a later item (WI-26a): this package only answers "do these two
// overlap, and where".
package overlap

import (
	"errors"
	"fmt"
	"path"
	"slices"
	"strings"
	"unicode"
	"unicode/utf8"

	"golang.org/x/text/unicode/norm"

	"github.com/elliott-davis/lightsout/internal/contract"
	"github.com/elliott-davis/lightsout/internal/pathglob"
)

// Limits.
const (
	// MaxFiles is the most files a footprint lists. A change with more is global: it overlaps everything.
	MaxFiles = 10000
	// MaxDeclared is the most declared path patterns of one change.
	MaxDeclared = 256
)

// ErrInvalid means an input is malformed: an invalid path or pattern, or too many patterns.
var ErrInvalid = errors.New("overlap: invalid input")

// Change is one changed file. PreviousPath is the old path of a rename: a rename touches both.
type Change struct {
	Path         string
	PreviousPath string
}

// Footprint is the ground one change covers. All lists are sorted and distinct.
type Footprint struct {
	// Change and Feature name the change and the feature it belongs to. Two footprints of the same change never
	// overlap.
	Change, Feature string
	// Files are the hand-written files, renames counted on both sides.
	Files []string
	// Generated are the files with independent generated evidence. They are left out of overlap: a generated file
	// rides with its source.
	Generated []string
	// Declared are the change's declared non-switchable path patterns.
	Declared []string
	// Scopes are the directories of the dependency manifests the change touches.
	Scopes []string
	// Global is set for a dependency manifest at the repository root and for a change of more than [MaxFiles]
	// files.
	Global bool
}

// dependencyFiles are the dependency manifests and lock files whose change can affect everything below their
// directory.
var dependencyFiles = map[string]bool{
	"go.mod": true, "go.sum": true, "go.work": true, "go.work.sum": true,
	"package.json": true, "package-lock.json": true, "npm-shrinkwrap.json": true, "yarn.lock": true, "pnpm-lock.yaml": true,
	"Cargo.toml": true, "Cargo.lock": true, "Gemfile": true, "Gemfile.lock": true, "poetry.lock": true, "Pipfile.lock": true,
	"composer.json": true, "composer.lock": true, "gradle.lockfile": true,
	"pom.xml": true, "build.gradle": true, "build.gradle.kts": true, "settings.gradle": true, "settings.gradle.kts": true,
	"pyproject.toml": true, "Pipfile": true, "setup.py": true, "setup.cfg": true, "uv.lock": true, "bun.lock": true, "bun.lockb": true,
}

// foldedDependencyFiles is dependencyFiles by the folded form of each name, so GO.MOD is go.mod, as it is on a
// case-insensitive checkout.
var foldedDependencyFiles = func() map[string]bool {
	out := make(map[string]bool, len(dependencyFiles))
	for name := range dependencyFiles {
		out[contract.SegmentKey(name)] = true
	}
	return out
}()

func isDependencyFile(base string) bool {
	folded := contract.SegmentKey(base)
	return foldedDependencyFiles[folded] || strings.HasPrefix(folded, "requirements") && strings.HasSuffix(folded, ".txt")
}

// Classify builds the footprint of a change (PIP-10). generated says whether a path has independent generated
// evidence, and may be nil (nothing is generated). declared are the plan's non-switchable path patterns. Every
// path, and the previous path of a rename, is validated.
func Classify(change, feature string, changes []Change, generated func(string) bool, declared []string) (Footprint, error) {
	fp := Footprint{Change: change, Feature: feature}
	if len(declared) > MaxDeclared {
		return Footprint{}, fmt.Errorf("%w: %d declared patterns, the limit is %d", ErrInvalid, len(declared), MaxDeclared)
	}
	for _, d := range declared {
		if _, err := pathglob.Compile(d); err != nil {
			return Footprint{}, fmt.Errorf("%w: declared pattern: %w", ErrInvalid, err)
		}
		fp.Declared = append(fp.Declared, d)
	}
	files, gens, scopes := map[string]bool{}, map[string]bool{}, map[string]bool{}
	touch := func(p string) error {
		if err := pathglob.ValidatePath(p); err != nil {
			return fmt.Errorf("%w: %w", ErrInvalid, err)
		}
		if generated != nil && generated(p) {
			gens[p] = true
			return nil
		}
		files[p] = true
		if isDependencyFile(path.Base(p)) {
			if dir := path.Dir(p); dir == "." {
				fp.Global = true
			} else {
				scopes[dir] = true
			}
		}
		return nil
	}
	for _, c := range changes {
		if err := touch(c.Path); err != nil {
			return Footprint{}, err
		}
		if c.PreviousPath != "" {
			if err := touch(c.PreviousPath); err != nil {
				return Footprint{}, err
			}
		}
	}
	if len(files)+len(gens) > MaxFiles {
		// Too many to list or compare: the change overlaps everything.
		fp.Global = true
		files, gens, scopes = map[string]bool{}, map[string]bool{}, map[string]bool{}
	}
	fp.Files, fp.Generated, fp.Scopes = sortedKeys(files), sortedKeys(gens), sortedKeys(scopes)
	slices.Sort(fp.Declared)
	fp.Declared = slices.Compact(fp.Declared)
	return fp, nil
}

func sortedKeys(m map[string]bool) []string {
	out := make([]string, 0, len(m))
	for k := range m {
		out = append(out, k)
	}
	slices.Sort(out)
	return out
}

// Conflict is where two footprints overlap. Its lists are sorted and distinct.
type Conflict struct {
	// Files are the hand-written files both changes touch, spelled as in the first footprint.
	Files []string
	// Declared are the declared patterns that matched a file of the other change, or reach the same ground as a
	// pattern of the other.
	Declared []string
	// Scopes are the dependency scopes that cover a file of the other change, or that both changes have.
	Scopes []string
	// Global is set when either footprint is global.
	Global bool
}

// Any reports whether there is any overlap.
func (c Conflict) Any() bool {
	return c.Global || len(c.Files) > 0 || len(c.Declared) > 0 || len(c.Scopes) > 0
}

// key is a path with every segment folded: two spellings that land in one place on a case-insensitive or normalizing
// checkout have one key.
func key(p string) string { return folder{}.key(p) }

// folder is key with a memo of the folded form of each segment: the files of a change repeat their directory names, so a
// footprint folds each distinct name once, not once a file.
type folder map[string]string

func (m folder) key(p string) string {
	segs := strings.Split(p, "/")
	for i, s := range segs {
		k, ok := m[s]
		if !ok {
			k = contract.SegmentKey(s)
			m[s] = k
		}
		segs[i] = k
	}
	return strings.Join(segs, "/")
}

// validKey reports whether the folded path is a valid path: folding can empty a segment, turn it into "." or "..", or
// lengthen it past the path limits, in which case the path cannot be told apart or matched reliably and fails closed.
func validKey(k string) bool {
	return pathglob.ValidatePath(k) == nil
}

func validSegment(seg string) bool { return seg != "" && seg != "." && seg != ".." }

// under reports whether the folded path is the folded directory or below it.
func under(file, dir string) bool {
	return file == dir || strings.HasPrefix(file, dir+"/")
}

// index is one footprint read once for an overlap: the folded key of each file, the valid keys sorted with every
// spelling that folds to each, the sorted keys of the files whose key is invalid, the scope keys and the literal prefix of
// each declared pattern. Overlap asks many questions of each side, and none of them rescans or refolds it.
type index struct {
	fp Footprint
	// keys are the distinct valid folded keys of the files, sorted. spellings holds every file spelling of each.
	keys      []string
	spellings map[string][]string
	// invalid are the files whose folded key is not a valid path: they cannot be told apart from any other file.
	// invalidKeys are those folded keys, sorted, so "an invalid file is under a scope" is a binary search.
	invalid     []string
	invalidKeys []string
	// fileKeys are the folded key of each file in fp.Files, in order, and fileValid whether it is valid.
	fileKeys  []string
	fileValid []bool
	// scopeKeys are the folded keys of the scopes.
	scopeKeys map[string]bool
	scopes    []scopeInfo
	decls     []declInfo
	// lowered caches lowerForm of each spelling asked for.
	lowered map[string]string
	// postings maps each folded segment to the sorted indexes in keys of the keys that contain it. It is built on first
	// use, by the side that a declared pattern is matched against.
	postings map[string][]int
}

// lowerForm is the lowerForm of a spelling, computed once per index.
func (ix *index) lowerForm(spelling string) string {
	if l, ok := ix.lowered[spelling]; ok {
		return l
	}
	l := lowerForm(spelling)
	ix.lowered[spelling] = l
	return l
}

type scopeInfo struct {
	dir   string
	key   string
	valid bool
	segs  []string
}

type declInfo struct {
	pattern string
	prefix  []string
	// m is nil when the pattern cannot be matched reliably (a literal folds to nothing, or it does not compile): it then
	// matches everything.
	m *declMatcher
}

func newIndex(fp Footprint) *index {
	ix := &index{fp: fp, spellings: make(map[string][]string, len(fp.Files)), scopeKeys: make(map[string]bool, len(fp.Scopes)), lowered: map[string]string{}}
	ix.fileKeys, ix.fileValid = make([]string, len(fp.Files)), make([]bool, len(fp.Files))
	fold := folder{}
	for i, f := range fp.Files {
		k := fold.key(f)
		ix.fileKeys[i], ix.fileValid[i] = k, validKey(k)
		if !ix.fileValid[i] {
			ix.invalid = append(ix.invalid, f)
			ix.invalidKeys = append(ix.invalidKeys, k)
			continue
		}
		if _, seen := ix.spellings[k]; !seen {
			ix.keys = append(ix.keys, k)
		}
		ix.spellings[k] = append(ix.spellings[k], f)
	}
	slices.Sort(ix.keys)
	slices.Sort(ix.invalidKeys)
	for _, d := range fp.Scopes {
		dk := key(d)
		si := scopeInfo{dir: d, key: dk, valid: validKey(dk)}
		if si.valid {
			si.segs = strings.Split(dk, "/")
		}
		ix.scopeKeys[dk] = true
		ix.scopes = append(ix.scopes, si)
	}
	for _, d := range fp.Declared {
		m, _ := newDeclMatcher(d)
		ix.decls = append(ix.decls, declInfo{pattern: d, prefix: literalPrefix(d), m: m})
	}
	return ix
}

// underSorted reports whether a key of the sorted list is the folded directory or below it. The keys that sort between
// dir and dir+"/" (dir-x, dir.x) are not below it, so the two are looked up apart.
func underSorted(sorted []string, dir string) bool {
	if _, found := slices.BinarySearch(sorted, dir); found {
		return true
	}
	i, _ := slices.BinarySearch(sorted, dir+"/")
	return i < len(sorted) && strings.HasPrefix(sorted[i], dir+"/")
}

// hasUnder reports whether a file of the footprint, by its valid key, is the folded directory or below it.
func (ix *index) hasUnder(dir string) bool { return underSorted(ix.keys, dir) }

// segmentPostings is the inverted index of the valid keys: each folded segment to the sorted indexes of the keys that
// contain it. It reads each key once, so its cost is the footprint's size.
func (ix *index) segmentPostings() map[string][]int {
	if ix.postings != nil {
		return ix.postings
	}
	ix.postings = make(map[string][]int)
	for i, k := range ix.keys {
		for seg := range strings.SplitSeq(k, "/") {
			list := ix.postings[seg]
			if n := len(list); n == 0 || list[n-1] != i {
				ix.postings[seg] = append(list, i)
			}
		}
	}
	return ix.postings
}

// eachCandidate calls f with each valid key the pattern could match, until f returns true. A literal segment equal before
// folding is equal after, so a key the pattern matches contains each folded literal of it, and is under its folded
// literal prefix: the candidates are the keys of the literal that the fewest keys contain, within the prefix. A pattern
// with no literal segment has every key as a candidate.
func (ix *index) eachCandidate(d declInfo, f func(k string) bool) bool {
	if len(d.m.lits) == 0 {
		return slices.ContainsFunc(ix.keys, f)
	}
	posts := ix.segmentPostings()
	var best []int
	for i, lit := range d.m.lits {
		list := posts[lit]
		if len(list) == 0 {
			return false
		}
		if i == 0 || len(list) < len(best) {
			best = list
		}
	}
	if len(d.prefix) == 0 {
		for _, i := range best {
			if f(ix.keys[i]) {
				return true
			}
		}
		return false
	}
	dir := strings.Join(d.prefix, "/")
	if at, found := slices.BinarySearch(ix.keys, dir); found {
		if _, in := slices.BinarySearch(best, at); in && f(dir) {
			return true
		}
	}
	block, _ := slices.BinarySearch(ix.keys, dir+"/")
	start, _ := slices.BinarySearch(best, block)
	for _, i := range best[start:] {
		if !strings.HasPrefix(ix.keys[i], dir+"/") {
			break
		}
		if f(ix.keys[i]) {
			return true
		}
	}
	return false
}

// Overlap reports where a and b overlap. A change never overlaps itself. It reads each side once: the work is the files
// and patterns of the two footprints with a search of the sorted keys, not their product, apart from each declared
// pattern tested against the files its literals leave (every file when it has no literal segment), all of it under the
// match budget.
func Overlap(a, b Footprint) Conflict {
	c, _ := overlapMeasured(a, b, MatchBudget)
	return c
}

// spend is what an overlap cost the match budget.
type spend struct {
	// Units were charged, never more than the budget.
	Units int64
	// Exhausted is set when a charge did not fit: the patterns not yet resolved were reported unmatched-or-not, failing
	// closed.
	Exhausted bool
}

// overlapMeasured is Overlap with an explicit match budget (units) that also reports the units it spent, so a test can assert the bound without a clock.
func overlapMeasured(a, b Footprint, units int64) (Conflict, spend) {
	var c Conflict
	if a.Change != "" && a.Change == b.Change {
		return c, spend{}
	}
	c.Global = a.Global || b.Global
	ia, ib := newIndex(a), newIndex(b)
	scopes, declared := map[string]bool{}, map[string]bool{}
	scopesOf(ia, ib, scopes)
	scopesOf(ib, ia, scopes)
	// Patterns that reach the same ground by their prefixes are settled for free: the matcher skips them.
	for _, da := range ia.decls {
		for _, db := range ib.decls {
			if prefixesOverlap(da.prefix, db.prefix) {
				declared[da.pattern], declared[db.pattern] = true, true
			}
		}
	}
	bud := &budget{left: units}
	declaredOf(ia, ib, declared, bud)
	declaredOf(ib, ia, declared, bud)
	c.Files, c.Scopes, c.Declared = sharedFiles(ia, ib), sortedKeys(scopes), sortedKeys(declared)
	return c, spend{Units: bud.used, Exhausted: bud.exhausted}
}

// sharedFiles are the hand-written files both footprints touch, spelled as in a. A name that folds to nothing cannot be
// told apart from any other: it counts as shared, whichever footprint has it.
func sharedFiles(a, b *index) []string {
	files := map[string]bool{}
	for _, f := range b.invalid {
		files[f] = true
	}
	for i, f := range a.fp.Files {
		if !a.fileValid[i] {
			files[f] = true
			continue
		}
		if _, found := b.spellings[a.fileKeys[i]]; found {
			files[f] = true
		}
	}
	return sortedKeys(files)
}

// scopesOf adds the dependency scopes of side that cover ground of other: a scope both have, a file of other below
// it (an invalid one too, by its folded key), or a declared pattern of other whose literal prefix is at, under or above it.
func scopesOf(side, other *index, into map[string]bool) {
	for _, s := range side.scopes {
		if !s.valid {
			into[s.dir] = true
			continue
		}
		if other.scopeKeys[s.key] || other.hasUnder(s.key) || underSorted(other.invalidKeys, s.key) ||
			slices.ContainsFunc(other.decls, func(d declInfo) bool { return prefixesOverlap(s.segs, d.prefix) }) {
			into[s.dir] = true
		}
	}
}

// budget is the deterministic work an Overlap may spend on the declared patterns. Every step is charged before it runs
// (see [MatchBudget] for the units); when a charge does not fit, nothing further runs and the patterns still unresolved
// fail closed (an overlap is the safe answer).
type budget struct {
	left, used int64
	exhausted  bool
}

// MatchBudget is the work units one [Overlap] may spend on declared patterns. A unit is one step of the matcher or one byte
// of the prefilter. Before it runs, every probe of one pattern against one spelling of one candidate file is charged len+1
// of the text of each distinct form for the prefilter scan, and (pattern runes+1) x (text runes+1) of each distinct form for the
// matcher, the bound that pathglob documents for a match. The charge is that bound, not the per-segment matcher's own work: it
// calls pathglob.MatchSegment once per memo cell, which costs (P+np) x (T+nt) for a pattern of P runes in np segments and a
// path of T runes in nt segments, up to about 4x the charge when the segments are one rune, a constant factor per unit.
// The pattern's runes, not
// its segments, are what a match costs: a single long segment is as dear as many short ones. Measured on adversarial
// short-segment inputs a unit is about 2 to 3 ns, so a spent budget is about 0.3 s, or about 3 s under -race (more on a
// loaded machine).
// The budget bounds every step that grows with patterns x files x path length. The index reads each file once, whatever the
// patterns, and a pattern with a literal segment is tried only against the files that contain that literal, which costs
// nothing when no file does. The realistic worst cases (see overlap.md) stay inside the budget and give the exact answer; a
// pattern with no literal segment over thousands of long paths (`**/*.go`) can spend it, and the answer is then the safe one.
const MatchBudget = 100_000_000

// charge takes cost units, and reports whether the budget covered it.
func (b *budget) charge(cost int64) bool {
	if b.left < cost {
		b.left, b.exhausted = 0, true
		return false
	}
	b.left -= cost
	b.used += cost
	return true
}

// lowerForm is a spelling normalized with NFC, lower-cased rune by rune and with the trailing dots and spaces of each
// segment trimmed (NTFS drops them, so `ß.sql.` is `ß.sql`). It keeps the rune count of the name itself: a difference of
// case alone never decides a match that the length-changing full fold breaks.
func lowerForm(spelling string) string {
	segs := strings.Split(strings.Map(unicode.ToLower, norm.NFC.String(spelling)), "/")
	for i, s := range segs {
		segs[i] = strings.TrimRight(s, ". ")
	}
	return strings.Join(segs, "/")
}

// declaredOf adds the declared patterns of side that match a file of other, skipping those already in into. Each pattern
// is matched against each candidate file spelling segment by segment (see [declMatcher]). A file whose key is not valid
// is matched by every pattern. Every scan and match is charged to the budget; once it is spent each pattern still
// unresolved, including the one in progress, is added unmatched.
func declaredOf(side, other *index, into map[string]bool, bud *budget) {
	for _, d := range side.decls {
		if into[d.pattern] {
			continue
		}
		if bud.exhausted || declaredHit(d, other, bud) {
			into[d.pattern] = true
		}
	}
}

// declaredHit reports whether the pattern may match a file of other: it does when a spelling of a candidate file matches,
// when the pattern cannot be told apart from some file (a literal that folds to nothing, a file whose key is invalid), or
// when the budget ran out in the middle of it (fail closed).
func declaredHit(d declInfo, other *index, bud *budget) bool {
	if d.m == nil || len(other.invalid) > 0 {
		return true // fail closed: a literal folds to nothing, a file cannot be told apart, or a hand-built footprint
	}
	hit := other.eachCandidate(d, func(k string) bool {
		for _, spelling := range other.spellings[k] {
			if d.m.probe(spelling, other.lowerForm(spelling), k, bud) {
				return true
			}
		}
		return false
	})
	return hit || bud.exhausted
}

// patForm is one spelling of a declared pattern, cut into segments: `**` runs collapsed as pathglob does.
type patForm struct {
	text string
	segs []string
	// runes is the pattern's rune count over its segments (pathglob's Pattern.Runes).
	runes int
	// prefix and suffix are the literal text a wildcard last segment starts and ends with.
	prefix, suffix string
}

func newPatForm(segs []string) patForm {
	f := patForm{text: strings.Join(segs, "/"), segs: segs}
	for _, s := range segs {
		f.runes += utf8.RuneCountInString(s)
	}
	last := segs[len(segs)-1]
	if w := strings.IndexAny(last, "*?"); w >= 0 {
		f.prefix, f.suffix = last[:w], last[strings.LastIndexAny(last, "*?")+1:]
	}
	return f
}

// declMatcher matches one declared pattern against a path segment by segment (PIP-10). Pattern segment i matches path
// segment j when any of three matches for that segment alone: the segment as written against the segment as written, the
// lower-cased segment against the NFC, rune-lower-cased one, or the folded segment ([foldPattern]) against the segment's
// key. Folding never changes the segment count (a segment that folds to nothing is an invalid key, which every pattern
// matches), so the `**` alignment is one memoized DP over the segments, with the three forms as alternatives of each cell.
// So a case difference in one segment and a length-changing fold in another (`docs/?.sql` against `DOCS/ß.sql.`) both
// count.
type declMatcher struct {
	// orig, low and fold are the three spellings of the pattern: as written, lower-cased, and folded.
	orig, low, fold patForm
	// lits are the folded literal (wildcard-free) segments, for the inverted index.
	lits []string
	// literal says whether segment i is a literal; the position is the same in all three spellings. litIdx lists them.
	literal []bool
	litIdx  []int
	// fixed is set when the pattern has no `**`: it matches only paths of its own segment count.
	fixed bool
}

// newDeclMatcher prepares a declared pattern. It is not ok when the pattern does not compile or a literal segment folds to
// nothing, ".", or "..": it could then be anywhere, and the caller fails closed.
func newDeclMatcher(pattern string) (*declMatcher, bool) {
	if _, err := pathglob.Compile(pattern); err != nil {
		return nil, false
	}
	folded, ok := foldPattern(pattern)
	if !ok {
		return nil, false
	}
	var segs []string
	for s := range strings.SplitSeq(pattern, "/") {
		if s == "**" && len(segs) > 0 && segs[len(segs)-1] == "**" {
			continue
		}
		segs = append(segs, s)
	}
	low, fold := make([]string, len(segs)), make([]string, 0, len(segs))
	for i, s := range segs {
		low[i] = strings.ToLower(s)
	}
	for s := range strings.SplitSeq(folded, "/") {
		if s == "**" && len(fold) > 0 && fold[len(fold)-1] == "**" {
			continue
		}
		fold = append(fold, s)
	}
	m := &declMatcher{orig: newPatForm(segs), low: newPatForm(low), fold: newPatForm(fold), fixed: !slices.Contains(segs, "**")}
	for i, s := range segs {
		lit := !strings.ContainsAny(s, "*?")
		m.literal = append(m.literal, lit)
		if lit {
			m.lits = append(m.lits, fold[i])
			m.litIdx = append(m.litIdx, i)
		}
	}
	return m, true
}

// formRef is one pattern spelling tried against one text.
type formRef struct {
	pat  *patForm
	text string
}

// formsOf are the distinct (pattern, text) pairs to try for a spelling, its lower form and its key.
func (m *declMatcher) formsOf(spelling, low, k string) []formRef {
	forms := make([]formRef, 0, 3)
	forms = append(forms, formRef{&m.orig, spelling})
	if m.low.text != m.orig.text || low != spelling {
		forms = append(forms, formRef{&m.low, low})
	}
	if (m.fold.text != m.orig.text || k != spelling) && (m.fold.text != m.low.text || k != low) {
		forms = append(forms, formRef{&m.fold, k})
	}
	return forms
}

// probe reports whether the pattern matches the spelling of the file whose key is k (low is the spelling's lowerForm), or
// whether the budget ran out (fail closed). It charges len+1 of each form's text for the prefilter before it runs, and
// (pattern runes+1) x (text runes+1) of each form for the matcher before that runs, the bound pathglob documents. The
// matcher's own work can be up to about 4x that charge per unit (see [MatchBudget]).
func (m *declMatcher) probe(spelling, low, k string, bud *budget) bool {
	forms := m.formsOf(spelling, low, k)
	scan := int64(1)
	for _, f := range forms {
		scan += int64(len(f.text))
	}
	if !bud.charge(scan) {
		return true
	}
	if !m.may(spelling, low, k) {
		return false
	}
	var steps int64
	for _, f := range forms {
		steps += int64(f.pat.runes+1) * int64(utf8.RuneCountInString(f.text)+1)
	}
	if !bud.charge(steps) {
		return true
	}
	return m.match(forms)
}

// match runs the per-segment DP over the forms. The texts are cut apart here, only for a path that passed the prefilter.
func (m *declMatcher) match(forms []formRef) bool {
	texts := make([][]string, len(forms))
	for i, f := range forms {
		texts[i] = strings.Split(f.text, "/")
		if len(texts[i]) != len(texts[0]) {
			return true // cannot happen: folding keeps the segment count. Fail closed
		}
	}
	np, nt := len(m.orig.segs), len(texts[0])
	memo := make([]int8, (np+1)*(nt+1))
	var rec func(i, j int) bool
	rec = func(i, j int) bool {
		if i == np {
			return j == nt
		}
		cell := i*(nt+1) + j
		if memo[cell] != 0 {
			return memo[cell] == 1
		}
		var r bool
		if m.orig.segs[i] == "**" {
			r = rec(i+1, j) || (j < nt && rec(i, j+1))
		} else {
			r = j < nt && m.segMatch(forms, texts, i, j) && rec(i+1, j+1)
		}
		memo[cell] = 2
		if r {
			memo[cell] = 1
		}
		return r
	}
	return rec(0, 0)
}

// segMatch reports whether pattern segment i matches path segment j by any of the forms.
func (m *declMatcher) segMatch(forms []formRef, texts [][]string, i, j int) bool {
	for n, f := range forms {
		ps := f.pat.segs[i]
		if m.literal[i] {
			if ps == texts[n][j] {
				return true
			}
		} else if pathglob.MatchSegment(ps, texts[n][j]) {
			return true
		}
	}
	return false
}

// may is a cheap necessary condition for the pattern to match a path by some spelling, so that the matcher is run on few
// paths. It is checked against the union of the three forms, segment by segment, so it never rejects what the per-segment
// match accepts: a pattern with no ** segment matches only paths of its own segment count; the last segment of the path
// must match the last of the pattern's by some form (equal if literal, else start and end with its literal text); and the
// pattern's literal segments each name one segment of the path, in order, by some form.
func (m *declMatcher) may(spelling, low, k string) bool {
	n := strings.Count(spelling, "/") + 1
	if strings.Count(low, "/")+1 != n || strings.Count(k, "/")+1 != n {
		return true // cannot happen: fail open to the matcher, which fails closed
	}
	if m.fixed && n != len(m.orig.segs) {
		return false
	}
	last := len(m.orig.segs) - 1
	if m.orig.segs[last] != "**" {
		ls, ll, lk := spelling[strings.LastIndexByte(spelling, '/')+1:], low[strings.LastIndexByte(low, '/')+1:], k[strings.LastIndexByte(k, '/')+1:]
		var ok bool
		if m.literal[last] {
			ok = ls == m.orig.segs[last] || ll == m.low.segs[last] || lk == m.fold.segs[last]
		} else {
			ok = wildEnds(ls, &m.orig) || wildEnds(ll, &m.low) || wildEnds(lk, &m.fold)
		}
		if !ok {
			return false
		}
	}
	return m.hasLiteralsInOrder(spelling, low, k)
}

// wildEnds reports whether the last segment seg starts and ends with the literal text of the form's last pattern segment.
func wildEnds(seg string, f *patForm) bool {
	return len(seg) >= len(f.prefix)+len(f.suffix) && strings.HasPrefix(seg, f.prefix) && strings.HasSuffix(seg, f.suffix)
}

// hasLiteralsInOrder reports whether the path has a segment matching each literal segment of the pattern, in order and
// each at a later segment than the one before: every literal segment of a matching pattern is matched by exactly one
// segment of the path. A segment matches a literal when it is equal in any of the forms.
func (m *declMatcher) hasLiteralsInOrder(spelling, low, k string) bool {
	li := 0
	for li < len(m.litIdx) {
		a, restA, more := strings.Cut(spelling, "/")
		b, restB, _ := strings.Cut(low, "/")
		c, restC, _ := strings.Cut(k, "/")
		if n := m.litIdx[li]; a == m.orig.segs[n] || b == m.low.segs[n] || c == m.fold.segs[n] {
			li++
		}
		if !more {
			break
		}
		spelling, low, k = restA, restB, restC
	}
	return li == len(m.litIdx)
}

// foldPattern folds every literal segment of a pattern like a file's, so a pattern spelled as a name is compared as that
// name is. A wildcard segment is kept, in lower case. It is not ok when a literal segment folds to nothing, ".", or "..".
func foldPattern(pattern string) (string, bool) {
	segs := strings.Split(pattern, "/")
	for i, s := range segs {
		if strings.ContainsAny(s, "*?") {
			segs[i] = strings.ToLower(s)
			continue
		}
		k := contract.SegmentKey(s)
		if !validSegment(k) {
			return "", false
		}
		segs[i] = k
	}
	return strings.Join(segs, "/"), true
}

// literalPrefix is the folded segments of the pattern before its first wildcard segment. A literal segment that folds
// to nothing ends the prefix before it, so the pattern reaches as far as it could.
func literalPrefix(pattern string) []string {
	var out []string
	for _, s := range strings.Split(pattern, "/") {
		if strings.ContainsAny(s, "*?") {
			break
		}
		k := contract.SegmentKey(s)
		if !validSegment(k) {
			return nil
		}
		out = append(out, k)
	}
	return out
}

// prefixesOverlap reports whether one prefix is a segment prefix of the other: the patterns can reach the same path.
func prefixesOverlap(a, b []string) bool {
	n := min(len(a), len(b))
	return slices.Equal(a[:n], b[:n])
}
