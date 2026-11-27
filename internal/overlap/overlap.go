// Copyright 2026 The Lightsout Authors
// SPDX-License-Identifier: Apache-2.0

// Package overlap decides whether two changes touch the same ground (PIP-10, INT-18): the pure part, a library with no
// I/O. A change's footprint is the hand-written files it changes, counting both sides of a rename; the dependency
// manifests it changes, each scoped to its directory; and the non-switchable paths its plan declares. Two footprints
// overlap when they share a hand-written file, when a dependency scope of one covers a file of the other, when a
// declared path pattern of one matches a file of the other or reaches the same ground as one of the other's, or when
// either is global. Everything is compared by the folded form of each path segment, so a case or Unicode variant of a
// name is the same name.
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
func key(p string) string {
	segs := strings.Split(p, "/")
	for i, s := range segs {
		segs[i] = contract.SegmentKey(s)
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

// Overlap reports where a and b overlap. A change never overlaps itself.
func Overlap(a, b Footprint) Conflict {
	var c Conflict
	if a.Change != "" && a.Change == b.Change {
		return c
	}
	c.Global = a.Global || b.Global
	scopes, declared := map[string]bool{}, map[string]bool{}
	scopesOf(a, b, scopes)
	scopesOf(b, a, scopes)
	declaredOf(a, b, declared)
	declaredOf(b, a, declared)
	for _, da := range a.Declared {
		for _, db := range b.Declared {
			if prefixesOverlap(literalPrefix(da), literalPrefix(db)) {
				declared[da], declared[db] = true, true
			}
		}
	}
	c.Files, c.Scopes, c.Declared = sharedFiles(a, b), sortedKeys(scopes), sortedKeys(declared)
	return c
}

// sharedFiles are the hand-written files both footprints touch, spelled as in a. A name that folds to nothing cannot be
// told apart from any other: it counts as shared, whichever footprint has it.
func sharedFiles(a, b Footprint) []string {
	files := map[string]bool{}
	bKeys := map[string]bool{}
	for _, f := range b.Files {
		k := key(f)
		if !validKey(k) {
			files[f] = true
		}
		bKeys[k] = true
	}
	for _, f := range a.Files {
		k := key(f)
		if bKeys[k] || !validKey(k) {
			files[f] = true
		}
	}
	return sortedKeys(files)
}

// scopesOf adds the dependency scopes of side that cover ground of other: a scope both have, a file of other below
// it, or a declared pattern of other whose literal prefix is at, under or above it.
func scopesOf(side, other Footprint, into map[string]bool) {
	for _, d := range side.Scopes {
		dk := key(d)
		if !validKey(dk) {
			into[d] = true
			continue
		}
		dirSegs := strings.Split(dk, "/")
		if slices.ContainsFunc(other.Scopes, func(o string) bool { return key(o) == dk }) ||
			slices.ContainsFunc(other.Files, func(f string) bool { return under(key(f), dk) }) ||
			slices.ContainsFunc(other.Declared, func(pat string) bool { return prefixesOverlap(dirSegs, literalPrefix(pat)) }) {
			into[d] = true
		}
	}
}

// declaredOf adds the declared patterns of side that match a file of other.
func declaredOf(side, other Footprint, into map[string]bool) {
	for _, d := range side.Declared {
		folded, ok := foldPattern(d)
		if !ok {
			into[d] = true // a literal segment folds to nothing: it could be anywhere, so fail closed
			continue
		}
		p, err := pathglob.Compile(folded)
		if err != nil {
			into[d] = true // cannot happen after Classify; fail closed for a hand-built footprint
			continue
		}
		if slices.ContainsFunc(other.Files, func(f string) bool {
			k := key(f)
			return !validKey(k) || p.Match(k)
		}) {
			into[d] = true
		}
	}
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
