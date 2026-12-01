// Copyright 2026 The Lightsout Authors
// SPDX-License-Identifier: Apache-2.0

package shape

import (
	"context"
	"errors"
	"fmt"
	"io/fs"
	"path"
	"slices"
	"sort"
	"strings"
	"unicode"
	"unicode/utf8"

	"github.com/elliott-davis/lightsout/internal/contract"
	"github.com/elliott-davis/lightsout/internal/forge"
)

// foldedPath is p with every segment replaced by its [contract.SegmentKey], so case and Unicode variants of a name
// compare equal. The root is "".
func foldedPath(p string) string {
	if p == "" || p == "." {
		return ""
	}
	segs := strings.Split(p, "/")
	for i, s := range segs {
		segs[i] = contract.SegmentKey(s)
	}
	return strings.Join(segs, "/")
}

// maxLinkTarget is the longest symlink target the probe reads (PATH_MAX). A longer one is a protected change without
// being read. That cap bounds the cost of the walk, which is not linear: each step hashes the whole folded key so far.
const maxLinkTarget = 4096

// linkSet is every symlink and gitlink path of both trees, on raw paths (deduplicated, since a retargeted link is in
// both trees) and on folded keys, with a sorted key list for the "is something below this path" question.
type linkSet struct {
	raw    map[string]bool
	count  map[string]int // distinct raw paths per folded key
	keys   map[string]bool
	sorted []string
}

func newLinkSet(links []string) linkSet {
	ls := linkSet{
		raw:   make(map[string]bool, len(links)),
		count: make(map[string]int, len(links)),
		keys:  make(map[string]bool, len(links)),
	}
	for _, p := range links {
		if ls.raw[p] {
			continue
		}
		ls.raw[p] = true
		k := foldedPath(p)
		ls.count[k]++
		if !ls.keys[k] {
			ls.keys[k] = true
			ls.sorted = append(ls.sorted, k)
		}
	}
	sort.Strings(ls.sorted)
	return ls
}

// belowOtherThan reports whether a link other than selfRaw lies strictly below dir ("" is the root). A key is
// skipped as the link itself only when selfRaw is a link and no other raw path folds to the same key, so a gitlink
// "TOOLS" does not hide behind the symlink "tools".
func (ls linkSet) belowOtherThan(dir, selfRaw string) bool {
	prefix := dir + "/"
	if dir == "" {
		prefix = ""
	}
	selfKey := foldedPath(selfRaw)
	i, _ := slices.BinarySearch(ls.sorted, prefix)
	for ; i < len(ls.sorted) && strings.HasPrefix(ls.sorted[i], prefix); i++ {
		if k := ls.sorted[i]; k != selfKey || !ls.raw[selfRaw] || ls.count[k] != 1 {
			return true
		}
	}
	return false
}

// targetEscapes reports whether the symlink at p, whose target is target, does not plainly point inside the tree
// (CON-6, SEC-1). The leading-"**" exemption of [contract.Policy.ProtectedLinks] is sound only for a symlink that
// resolves inside the tree without passing through, landing on or containing another link, so a changed symlink that
// fails that test is a protected change. The target is walked one component at a time from the link's parent and
// never cleaned: "a/b/../foo" with a/b a link leaves through the link, not to a/foo.
//
// A target is also an escape when it is empty, absolute, not valid UTF-8, or holds a backslash, a colon (a drive
// letter or an NTFS stream) or a control character; when a segment of it, or of the link's own directory, folds to
// nothing (".. ", an invisible name); when a ".." follows a normal segment (only a leading run of ".." that pops the
// link's own parent directories is allowed, so an accepted link cannot be repointed later by inserting a link on its
// path, which is itself a checked change); when a ".." climbs above the root; when a prefix of the walk is a link of
// either tree, which includes the link's own directory and each of its prefixes and so covers a "." or a leading ".."
// run that leaves the walk on a link; or when another link lies strictly below the final path. A new or changed
// symlink under any directory that is, or folds onto, a link at either revision is therefore a protected change. Any
// colon is rejected, even in a name that is valid on POSIX, because the tree may be checked out on Windows. Each step
// hashes the whole folded key so far, so the walk is not linear; its cost is bounded by [maxLinkTarget] plus the
// link's path length and by the read budget.
func targetEscapes(p, target string, ls linkSet) bool {
	if target == "" || target[0] == '/' || !utf8.ValidString(target) {
		return true
	}
	for _, r := range target {
		if r == '\\' || r == ':' || unicode.IsControl(r) {
			return true
		}
	}
	var (
		buf  []byte // the folded key of the walk so far
		offs []int  // len(buf) before each pushed segment
	)
	push := func(key string) {
		offs = append(offs, len(buf))
		if len(buf) > 0 {
			buf = append(buf, '/')
		}
		buf = append(buf, key...)
	}
	if dir := path.Dir(p); dir != "." {
		for _, s := range strings.Split(dir, "/") {
			key := contract.SegmentKey(s)
			if key == "" {
				return true
			}
			push(key)
			if ls.keys[string(buf)] {
				return true
			}
		}
	}
	pushed := false // a normal segment of the target has been pushed
	for _, seg := range strings.Split(target, "/") {
		switch seg {
		case "", ".":
			continue
		case "..":
			if pushed || len(offs) == 0 {
				return true
			}
			buf = buf[:offs[len(offs)-1]]
			offs = offs[:len(offs)-1]
			continue
		}
		key := contract.SegmentKey(seg)
		if key == "" {
			return true
		}
		push(key)
		pushed = true
		if ls.keys[string(buf)] {
			return true
		}
	}
	return ls.belowOtherThan(string(buf), p)
}

// escapingSymlinks returns the changed paths that are symlinks in the candidate tree whose target is not plainly in
// the tree. It reads only changed symlinks, charging each read to the budget; tooComplex is set when it runs out.
func (c *collector) escapingSymlinks(ctx context.Context, paths, links []string) (out []string, tooComplex bool, err error) {
	t, err := c.tree(ctx, c.candidate)
	if err != nil {
		return nil, false, err
	}
	listed := make(map[string]bool, len(links))
	for _, l := range links {
		listed[l] = true
	}
	ls := newLinkSet(links)
	for _, p := range paths {
		if !listed[p] {
			continue
		}
		if err = ctx.Err(); err != nil {
			return nil, false, fmt.Errorf("probe changed symlinks: %w", err)
		}
		info, err := fs.Lstat(t, p)
		// A path that is absent is a link the candidate removed. One whose ancestor is now a link or a gitlink is no
		// longer a link in the candidate, and that new ancestor is itself a changed path and gets probed.
		if errors.Is(err, fs.ErrNotExist) || errors.Is(err, forge.ErrSymlink) || errors.Is(err, forge.ErrUnsupported) {
			continue
		}
		if err != nil {
			return nil, false, fmt.Errorf("probe changed symlink %q: %w", p, err)
		}
		if info.Mode()&fs.ModeSymlink == 0 {
			continue
		}
		if info.Size() > maxLinkTarget {
			out = append(out, p)
			continue
		}
		if !c.canRead(info.Size()) {
			return out, true, nil
		}
		target, err := fs.ReadLink(t, p)
		if err != nil {
			return nil, false, fmt.Errorf("read symlink %q: %w", p, err)
		}
		if len(target) > maxLinkTarget || targetEscapes(p, target, ls) {
			out = append(out, p)
		}
	}
	return out, false, nil
}
