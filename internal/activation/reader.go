// Copyright 2026 The Lightsout Authors
// SPDX-License-Identifier: Apache-2.0

package activation

import (
	"context"
	"errors"
	"fmt"
	"io/fs"
	"sync"

	"github.com/elliott-davis/lightsout/internal/forge"
)

// reader is the forge as one Prepare, Approve or Observe call reads it. It remembers every tree and file it has
// returned, keyed by repository and commit (and path), so one call never builds the same tree or reads the same
// blob twice. A commit SHA names immutable content, so the memo cannot go stale within a call. It lives for one
// call and is never shared between calls: every call reads the forge afresh (SEC-10).
type reader struct {
	Forge

	mu    sync.Mutex
	trees map[treeKey]treeResult
	files map[fileKey]fileResult
}

type treeKey struct {
	repo forge.RepoID
	sha  string
}

type fileKey struct {
	repo      forge.RepoID
	sha, path string
}

type treeResult struct {
	tree fs.FS
	err  error
}

type fileResult struct {
	data []byte
	err  error
}

func newReader(f Forge) *reader {
	return &reader{Forge: f, trees: map[treeKey]treeResult{}, files: map[fileKey]fileResult{}}
}

// Tree returns the memoized tree. Only an answer that a retry could change (an incomplete result, a rate limit, a
// cancelled context) is not remembered.
func (r *reader) Tree(ctx context.Context, repo forge.RepoID, sha string) (fs.FS, error) {
	k := treeKey{repo, sha}
	r.mu.Lock()
	res, ok := r.trees[k]
	r.mu.Unlock()
	if ok {
		return res.tree, res.err
	}
	tree, err := r.Forge.Tree(ctx, repo, sha)
	if err == nil || !transient(err) {
		r.mu.Lock()
		r.trees[k] = treeResult{tree, err}
		r.mu.Unlock()
	}
	return tree, err
}

// ReadFile returns the memoized file, on the same terms as [reader.Tree]. The caller gets a copy. It reads through
// the memoized tree and never calls the forge's own ReadFile, which on the GitHub adapter rebuilds the whole commit
// tree per call. Errors map as the adapter maps them: a missing file is [forge.ErrNotFound], and a symlink on the
// path or an unreadable entry keeps its own error.
func (r *reader) ReadFile(ctx context.Context, repo forge.RepoID, sha, path string) ([]byte, error) {
	k := fileKey{repo, sha, path}
	r.mu.Lock()
	res, ok := r.files[k]
	r.mu.Unlock()
	if ok {
		return append([]byte(nil), res.data...), res.err
	}
	data, err := r.readThroughTree(ctx, repo, sha, path)
	if err == nil || !transient(err) {
		r.mu.Lock()
		r.files[k] = fileResult{append([]byte(nil), data...), err}
		r.mu.Unlock()
	}
	return data, err
}

func (r *reader) readThroughTree(ctx context.Context, repo forge.RepoID, sha, path string) ([]byte, error) {
	t, err := r.Tree(ctx, repo, sha)
	if err != nil {
		return nil, err
	}
	data, err := fs.ReadFile(t, path)
	if err != nil {
		if errors.Is(err, fs.ErrNotExist) {
			return nil, fmt.Errorf("read file %q at %s: %w", path, sha, forge.ErrNotFound)
		}
		return nil, fmt.Errorf("read file %q at %s: %w", path, sha, err)
	}
	return data, nil
}
