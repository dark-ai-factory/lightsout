// Copyright 2026 The Lightsout Authors
// SPDX-License-Identifier: Apache-2.0

// Package pushrule holds the rules every [forge.BranchPusher] enforces the same way (SEC-2, SEC-3): which refs a
// coder may push to, which paths a push may touch, and how a [forge.Change] applies to a tree. The fake and the
// GitHub adapter share it so that they refuse the same inputs.
//
// A push may only write regular files (SEC-3): [CheckModes] refuses any changed path that is a symlink, a gitlink or
// another mode a [forge.Change] cannot write, so a parent that smuggles one in outside the trusted base is refused.
//
// Every error this package returns wraps exactly one forge sentinel with a single %w, so that
// [forge.IsPushRefusal] holds for it. Any other cause is formatted with %v.
package pushrule

import (
	"bytes"
	"errors"
	"fmt"
	"regexp"
	"slices"
	"strings"

	"github.com/elliott-davis/lightsout/internal/forge"
	"github.com/elliott-davis/lightsout/internal/forge/gittree"
	"github.com/elliott-davis/lightsout/internal/pathglob"
)

const (
	// FactoryRefPrefix is the namespace of the refs a coder may push to.
	FactoryRefPrefix = "refs/heads/factory/"
	// MaxChangeIDLen bounds a change ID.
	MaxChangeIDLen = 100
)

var changeID = regexp.MustCompile(`^[A-Za-z0-9][A-Za-z0-9._-]*$`)

// ValidChangeID reports whether id may name a factory ref.
func ValidChangeID(id string) bool {
	return len(id) <= MaxChangeIDLen && changeID.MatchString(id) && !strings.Contains(id, "..") &&
		!strings.HasSuffix(id, ".lock") && !strings.HasSuffix(id, ".")
}

// ChangeIDFromRef returns the change ID of refs/heads/factory/<change-id>.
func ChangeIDFromRef(ref string) (string, bool) {
	id, ok := strings.CutPrefix(ref, FactoryRefPrefix)
	if !ok || !ValidChangeID(id) {
		return "", false
	}
	return id, true
}

// ignorable reports the code points HFS+ ignores when it compares names, as git's is_hfs_dotgit does.
func ignorable(r rune) bool {
	return (r >= 0x200c && r <= 0x200f) || (r >= 0x202a && r <= 0x202e) || (r >= 0x206a && r <= 0x206f) || r == 0xfeff
}

// canonSeg folds a path segment the way case-insensitive, NTFS and HFS+ file systems do: it drops HFS-ignorable
// code points, cuts an NTFS stream suffix, trims trailing dots and spaces, and lowercases.
func canonSeg(seg string) string {
	s := strings.Map(func(r rune) rune {
		if ignorable(r) {
			return -1
		}
		return r
	}, seg)
	if i := strings.IndexByte(s, ':'); i >= 0 {
		s = s[:i]
	}
	return strings.ToLower(strings.TrimRight(s, ". "))
}

// segIs reports whether seg is name on any of those file systems, or its 8.3 short form.
func segIs(seg, name, short string) bool {
	c := canonSeg(seg)
	return c == name || c == short
}

// HasDotGit reports whether any segment of p names a .git directory on some file system, mirroring git's
// is_ntfs_dotgit and is_hfs_dotgit checks.
func HasDotGit(p string) bool {
	for seg := range strings.SplitSeq(p, "/") {
		if segIs(seg, ".git", "git~1") {
			return true
		}
	}
	return false
}

// IsWorkflowPath reports whether p is .github/workflows or below it, under the same equivalences.
func IsWorkflowPath(p string) bool {
	segs := strings.Split(p, "/")
	return len(segs) >= 2 && segIs(segs[0], ".github", "github~1") && segIs(segs[1], "workflows", "workfl~1")
}

// CheckPath refuses a workflow path without policy.Workflows, and any path policy.Deny reports, with ErrForbidden.
// It must not be called with a lock held, because Deny may read the forge.
func CheckPath(p string, policy forge.PushPolicy) error {
	if IsWorkflowPath(p) && !policy.Workflows {
		return fmt.Errorf("push: path %q is under .github/workflows, which needs the workflows permission: %w", p, forge.ErrForbidden)
	}
	if policy.Deny != nil && policy.Deny(p) {
		return fmt.Errorf("push: path %q is factory-protected: %w", p, forge.ErrForbidden)
	}
	return nil
}

// CheckModes refuses, with ErrForbidden, every path that differs between base and next (see [Diff]) and is present in
// next with a mode other than a regular or executable file: a symlink, a gitlink or anything else a [forge.Change]
// cannot write. A symlink or gitlink that is untouched since base, or deleted, is allowed. The error names the path
// and the mode, never content.
func CheckModes(base, next []gittree.Entry) error {
	// Tree entries are left out, as in Diff: a path that is a directory in next has its files judged one by one.
	mode := make(map[string]gittree.EntryMode, len(next))
	for _, e := range next {
		if e.Mode != gittree.ModeTree {
			mode[e.Path] = e.Mode
		}
	}
	for _, p := range Diff(base, next) {
		if m, ok := mode[p]; ok && m != gittree.ModeBlob && m != gittree.ModeExecutable {
			return fmt.Errorf("push: path %q has mode %s, and a push writes only regular files: %w", p, m, forge.ErrForbidden)
		}
	}
	return nil
}

// TreeError flattens an error from [gittree.New] or [gittree.NewLazy] into one sentinel chain: ErrTooLarge,
// ErrSymlink or else ErrInvalid.
func TreeError(err error) error {
	switch {
	case errors.Is(err, forge.ErrTooLarge):
		return fmt.Errorf("%s: %w", err.Error(), forge.ErrTooLarge)
	case errors.Is(err, forge.ErrSymlink):
		return fmt.Errorf("%s: %w", err.Error(), forge.ErrSymlink)
	default:
		return fmt.Errorf("%s: %w", err.Error(), forge.ErrInvalid)
	}
}

func invalidf(format string, args ...any) error {
	return fmt.Errorf("push: "+format+": %w", append(args, forge.ErrInvalid)...)
}

// Apply applies change to base and returns the sorted result. Written entries carry their bytes and no SHA,
// untouched entries are kept as given. The result never holds a [gittree.ModeTree] entry: directories are implied by
// the paths of the files below them, so a directory whose last file is deleted is gone and its path may be written
// as a file in the same change. There is no final [gittree.New] check: each caller does that.
func Apply(base []gittree.Entry, change forge.Change) ([]gittree.Entry, error) {
	if len(change.Writes) == 0 && len(change.Deletes) == 0 {
		return nil, invalidf("empty change")
	}
	byPath := make(map[string]gittree.Entry, len(base))
	dirs := map[string]int{} // directory path to the number of files below it
	for _, e := range base {
		if e.Mode == gittree.ModeTree {
			continue
		}
		byPath[e.Path] = e
		adjustDirs(dirs, e.Path, 1)
	}
	touched := map[string]bool{}
	for _, d := range change.Deletes {
		if touched[d] {
			return nil, invalidf("path %q appears twice", d)
		}
		touched[d] = true
		if _, ok := byPath[d]; !ok {
			return nil, invalidf("delete %q: no such file", d)
		}
		delete(byPath, d)
		adjustDirs(dirs, d, -1)
	}
	for _, w := range change.Writes {
		if touched[w.Path] {
			return nil, invalidf("path %q appears twice", w.Path)
		}
		touched[w.Path] = true
		if err := pathglob.ValidatePath(w.Path); err != nil {
			return nil, invalidf("%s", err.Error())
		}
		if HasDotGit(w.Path) {
			return nil, fmt.Errorf("push: path %q has a .git segment: %w", w.Path, forge.ErrForbidden)
		}
		if err := checkParents(byPath, dirs, w.Path); err != nil {
			return nil, err
		}
		mode := gittree.ModeBlob
		if w.Executable {
			mode = gittree.ModeExecutable
		}
		byPath[w.Path] = gittree.Entry{Path: w.Path, Mode: mode, Data: slices.Clone(w.Data), Size: len(w.Data)}
		adjustDirs(dirs, w.Path, 1)
	}
	out := make([]gittree.Entry, 0, len(byPath))
	for _, e := range byPath {
		out = append(out, e)
	}
	slices.SortFunc(out, func(a, b gittree.Entry) int { return strings.Compare(a.Path, b.Path) })
	return out, nil
}

// adjustDirs adds delta to the file count of every directory above file p.
func adjustDirs(dirs map[string]int, p string, delta int) {
	for i := range len(p) {
		if p[i] == '/' {
			dirs[p[:i]] += delta
		}
	}
}

// checkParents refuses a write below a symlink (ErrSymlink) or any other non-directory (ErrInvalid), and a write
// over a directory that still holds files (ErrInvalid).
func checkParents(byPath map[string]gittree.Entry, dirs map[string]int, p string) error {
	for i := range len(p) {
		if p[i] != '/' {
			continue
		}
		switch e, ok := byPath[p[:i]]; {
		case !ok:
		case e.Mode == gittree.ModeSymlink:
			return fmt.Errorf("push: write %q below symlink %q: %w", p, e.Path, forge.ErrSymlink)
		default:
			return invalidf("write %q below a %s at %q", p, e.Mode, e.Path)
		}
	}
	if dirs[p] > 0 {
		return invalidf("write %q over a directory", p)
	}
	return nil
}

// Diff lists, sorted, every path of the non-tree entries whose presence, mode or content differs between a and b.
// Content is the SHA when both entries have one, else the bytes. A rename is both its paths.
func Diff(a, b []gittree.Entry) []string {
	files := func(es []gittree.Entry) map[string]gittree.Entry {
		m := make(map[string]gittree.Entry, len(es))
		for _, e := range es {
			if e.Mode != gittree.ModeTree {
				m[e.Path] = e
			}
		}
		return m
	}
	old, cur := files(a), files(b)
	var out []string
	for p, n := range cur {
		if o, ok := old[p]; !ok || !sameEntry(o, n) {
			out = append(out, p)
		}
	}
	for p := range old {
		if _, ok := cur[p]; !ok {
			out = append(out, p)
		}
	}
	slices.Sort(out)
	return out
}

func sameEntry(a, b gittree.Entry) bool {
	if a.Mode != b.Mode {
		return false
	}
	if a.Mode == gittree.ModeGitlink || (a.SHA != "" && b.SHA != "") {
		return a.SHA == b.SHA
	}
	if a.SHA != "" || b.SHA != "" {
		return false
	}
	return bytes.Equal(a.Data, b.Data)
}
