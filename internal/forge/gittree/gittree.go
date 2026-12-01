// Copyright 2026 The Lightsout Authors
// SPDX-License-Identifier: Apache-2.0

// Package gittree is a read-only [fs.FS] over the entries of one git tree.
//
// It never touches the OS file system. Blobs are regular files, symlinks and gitlinks (submodules) are reported
// but never followed, and any path with a symlink in a component is refused with [forge.ErrSymlink], so a
// symlinked policy file cannot be parsed as policy. Names are preserved exactly, case-colliding names included.
//
// Completeness is the adapter's job. [New] cannot tell that its entry list was truncated, so callers must never
// build a tree from a truncated listing: an adapter that could not enumerate every entry returns
// [forge.ErrIncomplete] and does not call New.
package gittree

import (
	"bytes"
	"errors"
	"fmt"
	"io"
	"io/fs"
	"path"
	"slices"
	"strings"
	"time"

	"github.com/elliott-davis/lightsout/internal/forge"
	"github.com/elliott-davis/lightsout/internal/pathglob"
)

// Default limits (design: file size 10 MiB, entry count 200k).
const (
	DefaultMaxFileBytes  = 10 << 20
	DefaultMaxEntries    = 200_000
	DefaultMaxPathBytes  = 64 << 20
	DefaultMaxTotalBytes = 1 << 30
)

// ErrInvalidEntry wraps every [New] validation failure other than the entry-count limit.
var ErrInvalidEntry = errors.New("gittree: invalid entry")

// EntryMode is the git mode of an entry.
type EntryMode int

// Entry modes. The zero value is invalid.
const (
	ModeInvalid    EntryMode = iota
	ModeBlob                 // regular file
	ModeExecutable           // regular file with the executable bit
	ModeSymlink              // Data is the link target
	ModeGitlink              // a submodule commit, SHA is the commit
	ModeTree                 // a directory
)

func (m EntryMode) String() string {
	names := []string{"invalid", "blob", "executable", "symlink", "gitlink", "tree"}
	if m < 0 || int(m) >= len(names) {
		return "invalid"
	}
	return names[m]
}

// FileMode is the [fs.FileMode] the tree reports for the entry mode: 0o644 for a blob, 0o755 for an executable,
// [fs.ModeSymlink], [fs.ModeIrregular] for a gitlink and [fs.ModeDir] for a directory.
func (m EntryMode) FileMode() fs.FileMode {
	switch m {
	case ModeInvalid:
		return 0
	case ModeBlob:
		return 0o644
	case ModeExecutable:
		return 0o755
	case ModeSymlink:
		return fs.ModeSymlink
	case ModeGitlink:
		return fs.ModeIrregular
	case ModeTree:
		return fs.ModeDir | 0o755
	}
	return 0
}

// Entry is one tree entry. Data is the blob bytes or the symlink target, and is not copied by [New]. For
// [NewLazy], an entry of mode blob, executable or symlink with nil Data and a SHA is loaded each time it is read
// (never cached, so a long-lived tree holds no content), and Size is its declared length. Size must be positive,
// except for the empty blob [EmptyBlobSHA].
type Entry struct {
	Path string
	Mode EntryMode
	Data []byte
	SHA  string
	Size int
}

// EmptyBlobSHA is the git object ID of the empty blob, the only lazy entry that may have size 0.
const EmptyBlobSHA = "e69de29bb2d1d6434b8b29ae775ad8c2e48c5391"

// Loader reads the content of a lazy blob or symlink entry by its SHA. It must return exactly size bytes.
type Loader func(sha string, size int) ([]byte, error)

// Limits bound a tree. A zero field means the default. MaxEntries counts every node, synthesized directories
// included, and MaxPathBytes bounds the total bytes of all node paths, so a few very deep paths cannot blow up
// memory. MaxFileBytes applies to each blob and symlink target, and MaxTotalBytes to all of them together.
type Limits struct {
	MaxFileBytes  int
	MaxEntries    int
	MaxPathBytes  int
	MaxTotalBytes int
}

func (l Limits) withDefaults() Limits {
	if l.MaxFileBytes <= 0 {
		l.MaxFileBytes = DefaultMaxFileBytes
	}
	if l.MaxEntries <= 0 {
		l.MaxEntries = DefaultMaxEntries
	}
	if l.MaxPathBytes <= 0 {
		l.MaxPathBytes = DefaultMaxPathBytes
	}
	if l.MaxTotalBytes <= 0 {
		l.MaxTotalBytes = DefaultMaxTotalBytes
	}
	return l
}

type node struct {
	name     string
	mode     EntryMode // ModeTree for directories, including synthesized ones
	data     []byte
	size     int  // len(data), or the declared size of a lazy entry
	lazy     bool // data is read through FS.load on use
	sha      string
	explicit bool
	children []string // full paths, sorted by base name
}

// FS is a read-only tree. It implements [fs.FS], [fs.ReadDirFS], [fs.ReadFileFS] and [fs.StatFS], and is safe
// for concurrent use.
type FS struct {
	nodes      map[string]*node
	load       Loader
	lim        Limits
	pathBytes  int
	totalBytes int
}

var (
	_ fs.FS         = (*FS)(nil)
	_ fs.ReadDirFS  = (*FS)(nil)
	_ fs.ReadFileFS = (*FS)(nil)
	_ fs.StatFS     = (*FS)(nil)
	_ fs.ReadLinkFS = (*FS)(nil)
)

// New builds a tree from entries. It validates every path with [fs.ValidPath] and [pathglob.ValidatePath], and
// rejects a duplicate path, a path under a blob, symlink or gitlink, and an invalid mode (each wraps
// [ErrInvalidEntry]), and so does a name with a control character (C0, DEL, C1) or a backslash, so that the tree
// fails closed. A blob or symlink target over lim.MaxFileBytes, or more than lim.MaxTotalBytes of content, is
// [forge.ErrTooLarge] too. Names may contain bidirectional or zero-width characters, and lookups match them
// exactly: consumers must escape paths on output. Too many nodes (entries plus synthesized directories) or too many total path bytes is
// [forge.ErrTooLarge]. Missing intermediate directories are synthesized. A ".git" name is allowed here, so a
// consumer such as contract.Load can detect a nested repository; the factory's own write path refuses it.
func New(entries []Entry, lim Limits) (*FS, error) {
	return NewLazy(entries, lim, nil)
}

// NewLazy is [New] for an adapter that lists a tree without its content. An entry of mode blob, executable or
// symlink with nil Data and a non-empty SHA is read through load when it is opened, never at construction, and its
// Size is checked against the limits up front: an oversized file fails the whole tree, as in [New]. A load that
// fails, or returns a different number of bytes than declared, is an error of that read (wrapping
// [forge.ErrIncomplete] when the length differs). The tree stays safe for concurrent use if load is. A nil load
// makes every entry eager.
func NewLazy(entries []Entry, lim Limits, load Loader) (*FS, error) {
	lim = lim.withDefaults()
	if len(entries) > lim.MaxEntries {
		return nil, fmt.Errorf("gittree: %d entries exceed the limit of %d: %w", len(entries), lim.MaxEntries, forge.ErrTooLarge)
	}
	t := &FS{nodes: map[string]*node{".": {name: ".", mode: ModeTree, explicit: true}}, lim: lim, load: load}
	for _, e := range entries {
		if err := t.add(e); err != nil {
			return nil, err
		}
	}

	for p := range t.nodes {
		if p == "." {
			continue
		}
		parent := t.nodes[parentOf(p)]
		parent.children = append(parent.children, p)
	}
	for _, n := range t.nodes {
		slices.SortFunc(n.children, func(a, b string) int { return strings.Compare(path.Base(a), path.Base(b)) })
	}
	return t, nil
}

func parentOf(p string) string {
	d := path.Dir(p)
	return d
}

func invalid(p, why string) error {
	return fmt.Errorf("%w: %q: %s", ErrInvalidEntry, p, why)
}

// badName reports whether a path contains a character no tracked file name should: a C0 or C1 control character,
// DEL, or a backslash.
func badName(p string) bool {
	for _, r := range p {
		if r < 0x20 || (r >= 0x7f && r <= 0x9f) || r == '\\' {
			return true
		}
	}
	return false
}

// newNode registers a node, counting it against the limits.
func (t *FS) newNode(p string, n *node) error {
	if len(t.nodes) > t.lim.MaxEntries { // the root is not counted
		return fmt.Errorf("gittree: more than %d nodes: %w", t.lim.MaxEntries, forge.ErrTooLarge)
	}
	t.pathBytes += len(p)
	if t.pathBytes > t.lim.MaxPathBytes {
		return fmt.Errorf("gittree: paths exceed %d bytes: %w", t.lim.MaxPathBytes, forge.ErrTooLarge)
	}
	t.nodes[p] = n
	return nil
}

func (t *FS) add(e Entry) error {
	if !fs.ValidPath(e.Path) || e.Path == "." {
		return invalid(e.Path, "not a valid file system path")
	}
	if err := pathglob.ValidatePath(e.Path); err != nil {
		return fmt.Errorf("%w: %w", ErrInvalidEntry, err)
	}
	if badName(e.Path) {
		return invalid(e.Path, "control character or backslash in name")
	}
	if e.Mode <= ModeInvalid || e.Mode > ModeTree {
		return invalid(e.Path, "invalid mode")
	}
	lazy := t.load != nil && e.Data == nil && e.SHA != "" && (e.Mode == ModeBlob || e.Mode == ModeExecutable || e.Mode == ModeSymlink)
	if lazy && e.Size <= 0 {
		if e.SHA != EmptyBlobSHA || e.Mode == ModeSymlink {
			// A listing that gives no size would skip every check against the loaded bytes, so only the empty
			// blob may have none.
			return invalid(e.Path, "lazy entry without a size")
		}
		lazy = false // the empty blob: its content is known
	}
	size := len(e.Data)
	if lazy {
		size = e.Size
	}
	if size > t.lim.MaxFileBytes {
		return fmt.Errorf("gittree: %q has %d bytes, over the limit of %d: %w", e.Path, size, t.lim.MaxFileBytes, forge.ErrTooLarge)
	}
	t.totalBytes += size
	if t.totalBytes > t.lim.MaxTotalBytes {
		return fmt.Errorf("gittree: content exceeds %d bytes: %w", t.lim.MaxTotalBytes, forge.ErrTooLarge)
	}
	start := 0
	for i := range len(e.Path) {
		if e.Path[i] != '/' {
			continue
		}
		dir := e.Path[:i]
		n, ok := t.nodes[dir]
		switch {
		case !ok:
			if err := t.newNode(dir, &node{name: e.Path[start:i], mode: ModeTree}); err != nil {
				return err
			}
		case n.mode != ModeTree:
			return invalid(e.Path, "path is under a "+n.mode.String()+" at "+dir)
		}
		start = i + 1
	}
	if n, ok := t.nodes[e.Path]; ok {
		switch {
		case n.explicit:
			return invalid(e.Path, "duplicate path")
		case e.Mode != ModeTree:
			return invalid(e.Path, "path is also a directory")
		}
		n.explicit = true
		n.sha = e.SHA
		return nil
	}
	return t.newNode(e.Path, &node{name: e.Path[start:], mode: e.Mode, data: e.Data, size: size, lazy: lazy, sha: e.SHA, explicit: true})
}

// resolve finds name, refusing a symlink in any directory component. When strict, a symlink or gitlink as the
// final component is refused too.
func (t *FS) resolve(op, name string, strict bool) (*node, error) {
	if !fs.ValidPath(name) {
		return nil, &fs.PathError{Op: op, Path: name, Err: fs.ErrInvalid}
	}
	n := t.nodes["."]
	if name == "." {
		return n, nil
	}
	for end := 0; end < len(name); {
		if n.mode != ModeTree {
			return nil, &fs.PathError{Op: op, Path: name, Err: fs.ErrNotExist}
		}
		if next := strings.IndexByte(name[end:], '/'); next < 0 {
			end = len(name)
		} else {
			end += next
		}
		child, ok := t.nodes[name[:end]]
		if !ok {
			return nil, &fs.PathError{Op: op, Path: name, Err: fs.ErrNotExist}
		}
		n = child
		last := end == len(name)
		if !last {
			end++ // skip the slash
		}
		switch {
		case n.mode == ModeSymlink && (!last || strict):
			return nil, &fs.PathError{Op: op, Path: name, Err: forge.ErrSymlink}
		case n.mode == ModeGitlink && (!last || strict):
			return nil, &fs.PathError{Op: op, Path: name, Err: fmt.Errorf("gitlink: %w", forge.ErrUnsupported)}
		}
	}
	return n, nil
}

func (t *FS) tooLarge(op, name string, n *node) error {
	if n.size > t.lim.MaxFileBytes && (n.mode == ModeBlob || n.mode == ModeExecutable) {
		return &fs.PathError{Op: op, Path: name, Err: fmt.Errorf("%d bytes exceed the limit of %d: %w", n.size, t.lim.MaxFileBytes, forge.ErrTooLarge)}
	}
	return nil
}

// content returns the node's bytes, loading a lazy node. A loaded length that differs from the declared size is
// forge.ErrIncomplete, so a truncated blob never reads as the file.
func (t *FS) content(op, name string, n *node) ([]byte, error) {
	if !n.lazy {
		return n.data, nil
	}
	data, err := t.load(n.sha, n.size)
	if err != nil {
		return nil, &fs.PathError{Op: op, Path: name, Err: err}
	}
	if len(data) != n.size {
		return nil, &fs.PathError{Op: op, Path: name, Err: fmt.Errorf("loaded %d bytes, declared %d: %w", len(data), n.size, forge.ErrIncomplete)}
	}
	return data, nil
}

// Open implements [fs.FS]. A symlink in any component is [forge.ErrSymlink], and a gitlink cannot be opened.
func (t *FS) Open(name string) (fs.File, error) {
	n, err := t.resolve("open", name, true)
	if err != nil {
		return nil, err
	}
	if n.mode == ModeTree {
		return &dir{t: t, n: n, path: name}, nil
	}
	if tl := t.tooLarge("open", name, n); tl != nil {
		return nil, tl
	}
	data, err := t.content("open", name, n)
	if err != nil {
		return nil, err
	}
	return &file{Reader: bytes.NewReader(data), info: infoOf(n)}, nil
}

// ReadFile implements [fs.ReadFileFS]. The returned slice is a copy.
func (t *FS) ReadFile(name string) ([]byte, error) {
	n, err := t.resolve("readfile", name, true)
	if err != nil {
		return nil, err
	}
	if n.mode == ModeTree {
		return nil, &fs.PathError{Op: "readfile", Path: name, Err: errors.New("is a directory")}
	}
	if tl := t.tooLarge("readfile", name, n); tl != nil {
		return nil, tl
	}
	data, err := t.content("readfile", name, n)
	if err != nil {
		return nil, err
	}
	return bytes.Clone(data), nil
}

// Stat implements [fs.StatFS]. It behaves like [FS.Lstat]: a final symlink or gitlink is reported, not followed,
// and a symlink in a directory component is [forge.ErrSymlink].
func (t *FS) Stat(name string) (fs.FileInfo, error) {
	n, err := t.resolve("stat", name, false)
	if err != nil {
		return nil, err
	}
	return infoOf(n), nil
}

// Lstat implements [fs.ReadLinkFS]. It is the same as Stat.
func (t *FS) Lstat(name string) (fs.FileInfo, error) {
	n, err := t.resolve("lstat", name, false)
	if err != nil {
		return nil, err
	}
	return infoOf(n), nil
}

// ReadDir implements [fs.ReadDirFS], in sorted order.
func (t *FS) ReadDir(name string) ([]fs.DirEntry, error) {
	n, err := t.resolve("readdir", name, true)
	if err != nil {
		return nil, err
	}
	if n.mode != ModeTree {
		return nil, &fs.PathError{Op: "readdir", Path: name, Err: errors.New("not a directory")}
	}
	return t.entries(n, 0, len(n.children)), nil
}

// entries builds the directory entries of n.children[from:to] only.
func (t *FS) entries(n *node, from, to int) []fs.DirEntry {
	out := make([]fs.DirEntry, 0, to-from)
	for _, c := range n.children[from:to] {
		out = append(out, fs.FileInfoToDirEntry(infoOf(t.nodes[c])))
	}
	return out
}

// ReadLink returns the target of the symlink at name. No component, including the last, is followed.
func (t *FS) ReadLink(name string) (string, error) {
	n, err := t.resolve("readlink", name, false)
	if err != nil {
		return "", err
	}
	if n.mode != ModeSymlink {
		return "", &fs.PathError{Op: "readlink", Path: name, Err: errors.New("not a symlink")}
	}
	if n.size > t.lim.MaxFileBytes {
		return "", &fs.PathError{Op: "readlink", Path: name, Err: fmt.Errorf("link target of %d bytes: %w", n.size, forge.ErrTooLarge)}
	}
	data, err := t.content("readlink", name, n)
	if err != nil {
		return "", err
	}
	return string(data), nil
}

// Links returns the paths of every symlink and gitlink (submodule) entry, sorted. It never reads content.
func (t *FS) Links() []string {
	var out []string
	for p, n := range t.nodes {
		if n.mode == ModeSymlink || n.mode == ModeGitlink {
			out = append(out, p)
		}
	}
	slices.Sort(out)
	return out
}

// GitlinkCommit returns the submodule commit SHA recorded at name. It is read-only and never reads content. The name
// is validated and resolved as [FS.Lstat] does, so an invalid name is an error wrapping [fs.ErrInvalid] and a path
// below a symlink or gitlink is the error Lstat gives for it. Anything that is not a gitlink (a file, a directory or
// a symlink) is an error wrapping [fs.ErrInvalid], and a missing path one wrapping [fs.ErrNotExist]. A recorded SHA
// that is not a full lowercase hex SHA is an error wrapping [forge.ErrIncomplete], so a caller never compares an
// empty or partial commit.
func (t *FS) GitlinkCommit(name string) (string, error) {
	n, err := t.resolve("gitlinkcommit", name, false)
	if err != nil {
		return "", err
	}
	if n.mode != ModeGitlink {
		return "", &fs.PathError{Op: "gitlinkcommit", Path: name, Err: fmt.Errorf("not a gitlink: %w", fs.ErrInvalid)}
	}
	if !fullHexSHA(n.sha) {
		return "", &fs.PathError{Op: "gitlinkcommit", Path: name, Err: fmt.Errorf("the recorded commit is not a full SHA: %w", forge.ErrIncomplete)}
	}
	return n.sha, nil
}

// fullHexSHA reports whether s is a 40- or 64-character lowercase hex string.
func fullHexSHA(s string) bool {
	if len(s) != 40 && len(s) != 64 {
		return false
	}
	for i := range len(s) {
		if c := s[i]; (c < '0' || c > '9') && (c < 'a' || c > 'f') {
			return false
		}
	}
	return true
}

type info struct{ n *node }

func infoOf(n *node) fs.FileInfo { return info{n} }

func (i info) Name() string { return i.n.name }
func (i info) Size() int64 {
	if i.n.mode == ModeTree {
		return 0
	}
	return int64(i.n.size)
}
func (i info) Mode() fs.FileMode  { return i.n.mode.FileMode() }
func (i info) ModTime() time.Time { return time.Time{} }
func (i info) IsDir() bool        { return i.n.mode == ModeTree }
func (i info) Sys() any           { return nil }

type file struct {
	*bytes.Reader
	info fs.FileInfo
}

func (f *file) Stat() (fs.FileInfo, error) { return f.info, nil }
func (f *file) Close() error               { return nil }

type dir struct {
	t    *FS
	n    *node
	path string
	off  int
}

func (d *dir) Stat() (fs.FileInfo, error) { return infoOf(d.n), nil }
func (d *dir) Close() error               { return nil }
func (d *dir) Read([]byte) (int, error) {
	return 0, &fs.PathError{Op: "read", Path: d.path, Err: errors.New("is a directory")}
}

func (d *dir) ReadDir(n int) ([]fs.DirEntry, error) {
	left := len(d.n.children) - d.off
	if n <= 0 {
		out := d.t.entries(d.n, d.off, d.off+left)
		d.off += left
		return out, nil
	}
	if left == 0 {
		return nil, io.EOF
	}
	n = min(n, left)
	out := d.t.entries(d.n, d.off, d.off+n)
	d.off += n
	return out, nil
}
