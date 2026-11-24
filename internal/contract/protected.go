// Copyright 2026 The Lightsout Authors
// SPDX-License-Identifier: Apache-2.0

package contract

import (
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
// directory appear, vanish or turn into a symlink reads these entries from the trees itself.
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
