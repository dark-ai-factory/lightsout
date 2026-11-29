// Copyright 2026 The Lightsout Authors
// SPDX-License-Identifier: Apache-2.0

package github

import (
	"context"
	"crypto/sha1" //nolint:gosec // git object IDs are SHA-1; this verifies a blob against its ID, it is not a security hash
	"encoding/base64"
	"encoding/hex"
	"errors"
	"fmt"
	"io/fs"
	"net/url"
	"regexp"
	"strconv"
	"strings"
	"time"

	"github.com/elliott-davis/lightsout/internal/forge"
	"github.com/elliott-davis/lightsout/internal/forge/gittree"
)

var fullSHA = regexp.MustCompile(`^([0-9a-f]{40}|[0-9a-f]{64})$`)

func isFullSHA(s string) bool { return fullSHA.MatchString(s) }

// blobTimeout bounds one lazy blob read made after Tree returned.
const blobTimeout = 30 * time.Second

type refDTO struct {
	SHA string `json:"sha"`
}

// ResolveRef implements [forge.TreeReader]: a ref to a full commit SHA, once. "refs/heads/x" is sent as "heads/x",
// the form the commits route documents, so a branch is never confused with a tag of the same name. Slashes inside
// a ref stay slashes and every segment is escaped.
// TODO(WI-12c): record a ref with a slash in it to confirm that GitHub's commits route accepts it unencoded.
func (c *Client) ResolveRef(ctx context.Context, repo forge.RepoID, ref string) (string, error) {
	rp, err := repoPath(repo)
	if err != nil {
		return "", err
	}
	ref = strings.TrimPrefix(ref, "refs/")
	rpath, err := refPath(ref)
	if err != nil {
		return "", err
	}
	var d refDTO
	if _, err := c.get(ctx, "resolve ref", rp+"/commits/"+rpath, url.Values{"per_page": {"1"}}, &d); err != nil {
		return "", err
	}
	if !isFullSHA(d.SHA) {
		return "", fmt.Errorf("github: resolve ref: malformed commit ID: %w", forge.ErrIncomplete)
	}
	return d.SHA, nil
}

type gitCommitDTO struct {
	SHA  string `json:"sha"`
	Tree struct {
		SHA string `json:"sha"`
	} `json:"tree"`
}

type gitTreeDTO struct {
	SHA       string `json:"sha"`
	Truncated *bool  `json:"truncated"`
	// Tree is nil when the key is missing or null: GitHub always sends the listing, so its absence is an
	// incomplete answer, while an explicit empty array is the empty tree (SEC-1).
	Tree *[]treeEntryDTO `json:"tree"`
}

type treeEntryDTO struct {
	Path string `json:"path"`
	Mode string `json:"mode"`
	Type string `json:"type"`
	SHA  string `json:"sha"`
	Size *int   `json:"size"`
}

// complete checks that the answer is the tree asked for and carries both the listing and the truncation flag.
func (t *gitTreeDTO) complete(want string) error {
	if t.SHA != want {
		return fmt.Errorf("github: get tree %s: answered tree %q: %w", want, t.SHA, forge.ErrIncomplete)
	}
	if t.Tree == nil || t.Truncated == nil {
		return fmt.Errorf("github: get tree %s: answer lacks its listing or truncation flag: %w", want, forge.ErrIncomplete)
	}
	return nil
}

// rootTree finds the tree SHA of a commit.
func (c *Client) rootTree(ctx context.Context, rp, commit string) (string, error) {
	var d gitCommitDTO
	if _, err := c.get(ctx, "get commit", rp+"/git/commits/"+url.PathEscape(commit), nil, &d); err != nil {
		return "", err
	}
	if d.SHA != commit || !isFullSHA(d.Tree.SHA) {
		return "", fmt.Errorf("github: get commit %s: malformed answer: %w", commit, forge.ErrIncomplete)
	}
	return d.Tree.SHA, nil
}

// entryMode maps a git mode and object type to the tree's entry modes. Anything else is an error: an unknown mode
// must not be guessed to be a regular file.
func entryMode(mode, typ string) (gittree.EntryMode, bool) {
	switch {
	case typ == typeBlob && mode == "100644":
		return gittree.ModeBlob, true
	case typ == typeBlob && mode == "100755":
		return gittree.ModeExecutable, true
	case typ == typeBlob && mode == "120000":
		return gittree.ModeSymlink, true
	case typ == typeCommit && mode == "160000":
		return gittree.ModeGitlink, true
	case typ == typeTree && (mode == "040000" || mode == "40000"):
		return gittree.ModeTree, true
	}
	return gittree.ModeInvalid, false
}

// listTree lists every entry under a tree SHA. It asks for the recursive listing and, when GitHub says it was
// truncated (more than 100,000 entries or 7 MB), walks the subtrees one level at a time instead. A level that is
// itself truncated, a walk over the request bound, or more entries than the tree limit is an error: a partial tree
// is never returned (SEC-1).
func (c *Client) listTree(ctx context.Context, rp, treeSHA string) ([]gittree.Entry, error) {
	maxEntries := c.cfg.TreeLimits.MaxEntries
	if maxEntries <= 0 {
		maxEntries = gittree.DefaultMaxEntries
	}
	var t gitTreeDTO
	treePath := rp + "/git/trees/" + url.PathEscape(treeSHA)
	if _, err := c.get(ctx, "get tree", treePath, url.Values{"recursive": {"1"}}, &t); err != nil {
		return nil, err
	}
	if err := t.complete(treeSHA); err != nil {
		return nil, err
	}
	if !*t.Truncated {
		out, err := c.entries(&t, "", false, maxEntries, nil)
		if err != nil {
			return nil, err
		}
		return out, noDuplicatePaths(out)
	}
	out, err := c.walkTree(ctx, rp, treeSHA, maxEntries)
	if err != nil {
		return nil, err
	}
	return out, noDuplicatePaths(out)
}

// noDuplicatePaths refuses a listing that names one full path twice: which entry wins is then undefined (SEC-1).
func noDuplicatePaths(es []gittree.Entry) error {
	seen := make(map[string]struct{}, len(es))
	for _, e := range es {
		if _, dup := seen[e.Path]; dup {
			return fmt.Errorf("github: tree lists %q twice: %w", e.Path, forge.ErrIncomplete)
		}
		seen[e.Path] = struct{}{}
	}
	return nil
}

func (c *Client) walkTree(ctx context.Context, rp, root string, maxEntries int) ([]gittree.Entry, error) {
	type pending struct{ prefix, sha string }
	queue := []pending{{"", root}}
	var out []gittree.Entry
	for requests := 0; len(queue) > 0; requests++ {
		if requests >= c.cfg.MaxTreeRequests {
			return nil, fmt.Errorf("github: tree walk needs more than %d requests: %w", c.cfg.MaxTreeRequests, forge.ErrIncomplete)
		}
		next := queue[0]
		queue = queue[1:]
		var t gitTreeDTO
		if _, err := c.get(ctx, "get tree", rp+"/git/trees/"+url.PathEscape(next.sha), nil, &t); err != nil {
			return nil, err
		}
		if err := t.complete(next.sha); err != nil {
			return nil, err
		}
		if *t.Truncated {
			return nil, fmt.Errorf("github: tree %s is truncated at one level: %w", next.sha, forge.ErrIncomplete)
		}
		var err error
		out, err = c.entries(&t, next.prefix, true, maxEntries, out)
		if err != nil {
			return nil, err
		}
		for i := len(out) - len(*t.Tree); i < len(out); i++ {
			if out[i].Mode == gittree.ModeTree {
				queue = append(queue, pending{out[i].Path, out[i].SHA})
			}
		}
	}
	return out, nil
}

// entries appends a listing's entries under prefix to out. In a non-recursive (nested) level a name that could change
// the path (empty, ".", ".." or one with a slash) is refused. Full paths of a recursive listing are validated by
// [gittree.NewLazy].
func (c *Client) entries(t *gitTreeDTO, prefix string, nested bool, maxEntries int, out []gittree.Entry) ([]gittree.Entry, error) {
	for i := range *t.Tree {
		e := &(*t.Tree)[i]
		mode, ok := entryMode(e.Mode, e.Type)
		if !ok || !isFullSHA(e.SHA) {
			return nil, fmt.Errorf("github: tree entry %q has mode %q, type %q: %w", e.Path, e.Mode, e.Type, gittree.ErrInvalidEntry)
		}
		name := e.Path
		if nested {
			if e.Path == "" || e.Path == "." || e.Path == ".." || strings.Contains(e.Path, "/") {
				return nil, fmt.Errorf("github: tree entry name %q: %w", e.Path, gittree.ErrInvalidEntry)
			}
			name = e.Path
			if prefix != "" {
				name = prefix + "/" + e.Path
			}
		}
		if len(out) >= maxEntries {
			return nil, fmt.Errorf("github: tree has more than %d entries: %w", maxEntries, forge.ErrTooLarge)
		}
		ent := gittree.Entry{Path: name, Mode: mode, SHA: e.SHA}
		if mode == gittree.ModeBlob || mode == gittree.ModeExecutable || mode == gittree.ModeSymlink {
			// The size is what every later check of the loaded bytes compares with, so a listing without
			// one (or with 0 for a blob that is not the empty blob) cannot be used.
			if e.Size == nil || *e.Size < 0 || *e.Size == 0 && e.SHA != gittree.EmptyBlobSHA {
				return nil, fmt.Errorf("github: tree entry %q has no usable size: %w", e.Path, forge.ErrIncomplete)
			}
			ent.Size = *e.Size
		}
		out = append(out, ent)
	}
	return out, nil
}

// Tree implements [forge.TreeReader]: a lazy, read-only tree at a full commit SHA. Listing is complete or an
// error. File content is fetched by blob ID only when a file is opened, and checked against that ID. A name that
// is not a valid path, or a mode that is unknown, makes Tree fail (SEC-1).
func (c *Client) Tree(ctx context.Context, repo forge.RepoID, sha string) (fs.FS, error) {
	tree, err := c.tree(ctx, repo, sha)
	if err != nil {
		return nil, err
	}
	return tree, nil
}

func (c *Client) tree(ctx context.Context, repo forge.RepoID, sha string) (*gittree.FS, error) {
	rp, err := repoPath(repo)
	if err != nil {
		return nil, err
	}
	if !isFullSHA(sha) {
		return nil, fmt.Errorf("tree needs a full commit SHA, got %q: %w", sha, forge.ErrInvalid)
	}
	treeSHA, err := c.rootTree(ctx, rp, sha)
	if err != nil {
		return nil, err
	}
	entries, err := c.listTree(ctx, rp, treeSHA)
	if err != nil {
		return nil, err
	}
	// The loader outlives the request, so it keeps the context's values but not its cancelation, and bounds
	// each read itself.
	base := context.WithoutCancel(ctx)
	load := func(blobSHA string, size int) ([]byte, error) {
		bctx, cancel := context.WithTimeout(base, blobTimeout)
		defer cancel()
		return c.readBlob(bctx, rp, blobSHA, size)
	}
	t, err := gittree.NewLazy(entries, c.cfg.TreeLimits, load)
	if err != nil {
		return nil, fmt.Errorf("github: build tree of %s: %w", sha, err)
	}
	return t, nil
}

type blobDTO struct {
	SHA      string `json:"sha"`
	Content  string `json:"content"`
	Encoding string `json:"encoding"`
	Size     int    `json:"size"`
}

// readBlob fetches one blob and verifies it against its git object ID, so a tampered or truncated answer cannot
// be read as the file. The ID check covers SHA-1 repositories, which is all GitHub hosts.
func (c *Client) readBlob(ctx context.Context, rp, sha string, size int) ([]byte, error) {
	var b blobDTO
	if _, err := c.get(ctx, "get blob", rp+"/git/blobs/"+url.PathEscape(sha), nil, &b); err != nil {
		return nil, err
	}
	if b.Encoding != "base64" || b.SHA != sha {
		return nil, fmt.Errorf("github: get blob %s: unexpected encoding or ID: %w", sha, forge.ErrIncomplete)
	}
	data, err := base64.StdEncoding.DecodeString(strings.ReplaceAll(b.Content, "\n", ""))
	if err != nil {
		return nil, fmt.Errorf("github: get blob %s: bad content: %w", sha, forge.ErrIncomplete)
	}
	if len(data) != size || b.Size != size {
		return nil, fmt.Errorf("github: get blob %s: %d bytes, declared %d: %w", sha, len(data), size, forge.ErrIncomplete)
	}
	if len(sha) == 40 {
		h := sha1.New() //nolint:gosec // see the import
		_, _ = h.Write([]byte("blob " + strconv.Itoa(len(data)) + "\x00"))
		_, _ = h.Write(data)
		if hex.EncodeToString(h.Sum(nil)) != sha {
			return nil, fmt.Errorf("github: get blob %s: content does not match its ID: %w", sha, forge.ErrIncomplete)
		}
	}
	return data, nil
}

// ReadFile implements [forge.TreeReader]. It goes through the tree, so a symlink in any component is
// [forge.ErrSymlink] and a gitlink cannot be read, exactly as for [Client.Tree].
func (c *Client) ReadFile(ctx context.Context, repo forge.RepoID, sha, path string) ([]byte, error) {
	t, err := c.tree(ctx, repo, sha)
	if err != nil {
		return nil, err
	}
	data, err := t.ReadFile(path)
	if err != nil {
		var pe *fs.PathError
		if errors.As(err, &pe) && errors.Is(pe.Err, fs.ErrNotExist) {
			return nil, fmt.Errorf("github: read file %q at %s: %w", path, sha, forge.ErrNotFound)
		}
		return nil, fmt.Errorf("github: read file %q at %s: %w", path, sha, err)
	}
	return data, nil
}
