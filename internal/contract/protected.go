// Copyright 2026 The Lightsout Authors
// SPDX-License-Identifier: Apache-2.0

package contract

import (
	"fmt"
	"slices"
	"strings"

	"github.com/elliott-davis/lightsout/internal/codeowners"
	"github.com/elliott-davis/lightsout/internal/pathglob"
)

// protectedLocation is a literal place the baseline protects, with its forms (see nForms).
type protectedLocation struct {
	path  string
	leaf  bool // a protected file path itself, not a directory that only holds protected paths
	forms [nForms]string
}

// literalLocations returns the literal paths that the protected patterns name or sit below, and whether each is a
// leaf: for each pattern the leading segments before the first one with a wildcard, and every ancestor of them.
// ".github/workflows/**" gives ".github/workflows" and ".github", and "docs/CODEOWNERS" gives itself (a leaf, because
// the whole pattern is literal) and "docs". Every CODEOWNERS location is a leaf and is included with its ancestors,
// whatever the patterns say, because a change that replaces one wholesale decides who owns everything (CON-2). They
// are what a change can replace without touching a path the patterns match.
func literalLocations(protected []string) map[string]bool {
	out := map[string]bool{}
	add := func(text string) {
		var segs []string
		whole := true
		for s := range strings.SplitSeq(text, "/") {
			if s == "" || strings.ContainsAny(s, "*?") {
				whole = false
				break
			}
			segs = append(segs, s)
			if _, seen := out[strings.Join(segs, "/")]; !seen {
				out[strings.Join(segs, "/")] = false
			}
		}
		if whole && len(segs) > 0 {
			out[strings.Join(segs, "/")] = true
		}
	}
	for _, text := range protected {
		add(text)
	}
	for _, text := range codeowners.Locations() {
		add(text)
	}
	for p := range out {
		if pathglob.ValidatePath(p) != nil {
			delete(out, p)
		}
	}
	return out
}

func compileLocations(protected []string) []protectedLocation {
	set := literalLocations(protected)
	paths := make([]string, 0, len(set))
	for p := range set {
		paths = append(paths, p)
	}
	slices.Sort(paths)
	out := make([]protectedLocation, len(paths))
	for i, p := range paths {
		out[i].path, out[i].leaf = p, set[p]
		for k := range nForms {
			out[i].forms[k] = transform(k, p)
		}
	}
	return out
}

// ProtectedLocations returns the literal locations of the baseline's protected patterns and of every CODEOWNERS
// location, and every ancestor of them, sorted: ".github/workflows" and ".github" for ".github/workflows/**", and
// "CODEOWNERS" for "CODEOWNERS". A comparison lists files, never directories, so a consumer that wants to see a
// directory appear, vanish or turn into a symlink reads these entries from the trees itself. It holds only literal
// locations, so links at paths that wildcard patterns cover come from [Policy.ProtectedLinks], which the shape probe
// also runs.
func (p *Policy) ProtectedLocations() []string {
	out := make([]string, len(p.locations))
	for i, l := range p.locations {
		out[i] = l.path
	}
	return out
}

// ProtectedLeafLocations returns the [Policy.ProtectedLocations] that are protected file paths themselves (the
// CODEOWNERS locations and the baseline's literal patterns), sorted. Any change to one of them matters. The others
// are directories that only hold protected paths, and being absent or present as a directory is harmless.
func (p *Policy) ProtectedLeafLocations() []string {
	var out []string
	for _, l := range p.locations {
		if l.leaf {
			out = append(out, l.path)
		}
	}
	return out
}

// ProtectedAncestor reports whether path is, in any of the folded forms that protected patterns are matched in, one
// of [Policy.ProtectedLocations] (which include every CODEOWNERS location). It catches what the patterns cannot: ".GitHub" added as a symlink is no path under
// ".github/workflows/**", yet on a case-insensitive checkout it replaces the directory. An unrelated sibling
// (".githubx") is not one. An invalid path reports false: resolving it fails closed on its own.
func (p *Policy) ProtectedAncestor(path string) bool {
	if pathglob.ValidatePath(path) != nil {
		return false
	}
	var forms [nForms]string
	for k := range nForms {
		forms[k] = transform(k, path)
	}
	for _, l := range p.locations {
		for k := range nForms {
			if forms[k] == l.forms[k] {
				return true
			}
		}
	}
	return false
}

// ProtectedLinks returns, sorted and deduplicated, the paths at which a symlink or submodule would let a change reach
// a protected path through another path. That is the case when, in any of the folded forms, a protected pattern
// matches the path or one of its ancestors, a protected pattern can match a path below it other than through a leading
// `**` run ([pathglob.Pattern.ReachesBelow]), or it is one of [Policy.ProtectedLocations]. A path whose forms cannot be
// computed is included (fail closed). Skipping a leading `**` run is sound only for a symlink whose target resolves
// inside the tree without passing through, landing on or containing another link. A changed symlink that fails that
// test is a protected change, and an unchanged one is pinned by the baseline, so the caller must handle both. A
// submodule's content is in another repository, so the caller must handle a changed gitlink itself too. More than
// MaxResolvePaths paths, or more work than the resolve budget, is [ErrTooComplex].
func (p *Policy) ProtectedLinks(paths []string) ([]string, error) {
	if len(paths) > MaxResolvePaths {
		return nil, fmt.Errorf("protected links: %d paths, the limit is %d: %w", len(paths), MaxResolvePaths, ErrTooComplex)
	}
	b := &workBudget{limit: p.resolveBudget}
	var out []string
	for _, path := range paths {
		hit, err := p.protectedLink(path, b)
		if err != nil {
			return nil, err
		}
		if hit {
			out = append(out, path)
		}
	}
	slices.Sort(out)
	return slices.Compact(out), nil
}

// linkForms returns the forms of path, and false when it is invalid or a form is not a valid path.
func linkForms(path string) (pathForms, bool) {
	if pathglob.ValidatePath(path) != nil {
		return pathForms{}, false
	}
	f, err := newPathForms(path)
	return f, err == nil
}

func (p *Policy) protectedLink(path string, b *workBudget) (bool, error) {
	forms, ok := linkForms(path)
	if !ok {
		return true, nil // fail closed: a path that cannot be checked in every form is treated as a link location
	}
	for i := range p.protected {
		pat := &p.protected[i]
		for k := range nForms {
			if !pat.hasForm[k] {
				continue
			}
			if pat.denies(k, forms, b) || b.reachesBelow(pat.form[k], forms.s[k], forms.runes[k]) {
				return true, nil
			}
			if b.over() {
				return false, fmt.Errorf("protected links: %w", ErrTooComplex)
			}
		}
	}
	return p.ProtectedAncestor(path), nil
}
