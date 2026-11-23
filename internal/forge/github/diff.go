// Copyright 2026 The Lightsout Authors
// SPDX-License-Identifier: Apache-2.0

package github

import (
	"context"
	"fmt"
	"net/url"
	"slices"
	"strings"
	"time"

	"github.com/elliott-davis/lightsout/internal/forge"
	"github.com/elliott-davis/lightsout/internal/forge/gittree"
)

type compareFileDTO struct {
	Filename         string `json:"filename"`
	PreviousFilename string `json:"previous_filename"`
	Status           string `json:"status"`
}

type compareCommitDTO struct {
	SHA     string `json:"sha"`
	Parents []struct {
		SHA string `json:"sha"`
	} `json:"parents"`
	Commit struct {
		Author       gitSigDTO `json:"author"`
		Committer    gitSigDTO `json:"committer"`
		Message      string    `json:"message"`
		Verification struct {
			Verified bool `json:"verified"`
		} `json:"verification"`
	} `json:"commit"`
}

type gitSigDTO struct {
	Name  string    `json:"name"`
	Email string    `json:"email"`
	Date  time.Time `json:"date"`
}

type compareDTO struct {
	MergeBase struct {
		SHA string `json:"sha"`
	} `json:"merge_base_commit"`
	TotalCommits int                `json:"total_commits"`
	Commits      []compareCommitDTO `json:"commits"`
	Files        []compareFileDTO   `json:"files"`
}

// compare reads GitHub's three-dot comparison, every page of it. It is the source of the merge base, the commit
// list and rename hints. A 404 (including "no common ancestor") is ErrNotFound.
func (c *Client) compare(ctx context.Context, rp, baseSHA, headSHA string) (*compareDTO, error) {
	for _, sha := range []string{baseSHA, headSHA} {
		if !isFullSHA(sha) {
			return nil, fmt.Errorf("compare needs full commit SHAs, got %q: %w", sha, forge.ErrInvalid)
		}
	}
	path := rp + "/compare/" + url.PathEscape(baseSHA) + "..." + url.PathEscape(headSHA)
	pages, err := pageAll(ctx, c, "compare", path, nil, func(r *compareDTO) []compareDTO { return []compareDTO{*r} }, nil)
	if err != nil {
		return nil, err
	}
	out := &compareDTO{}
	for i := range pages {
		p := &pages[i]
		if i == 0 {
			out.MergeBase, out.TotalCommits = p.MergeBase, p.TotalCommits
		} else if p.MergeBase.SHA != out.MergeBase.SHA {
			return nil, fmt.Errorf("github: compare: the merge base changed between pages: %w", forge.ErrIncomplete)
		}
		out.Commits = append(out.Commits, p.Commits...)
		out.Files = append(out.Files, p.Files...)
	}
	if !isFullSHA(out.MergeBase.SHA) {
		return nil, fmt.Errorf("github: compare: no merge base in the answer: %w", forge.ErrIncomplete)
	}
	return out, nil
}

// Compare implements [forge.DiffReader]. GitHub's compare lists at most 300 files and no modes, so only its merge
// base and rename hints are used: the changed set is the difference of the merge base's tree and the head's tree,
// both complete or an error. That gives every mode (a symlink or an executable bit is never hidden), and the same
// answer below and above [forge.CompareFileLimit]. A rename is reported only when the compare hints it and the
// trees show the old path removed and the new one added; otherwise it is a removal plus an addition.
func (c *Client) Compare(ctx context.Context, repo forge.RepoID, baseSHA, headSHA string) ([]forge.ChangedFile, error) {
	rp, err := repoPath(repo)
	if err != nil {
		return nil, err
	}
	cmp, err := c.compare(ctx, rp, baseSHA, headSHA)
	if err != nil {
		return nil, err
	}
	old, err := c.fileMap(ctx, repo, cmp.MergeBase.SHA)
	if err != nil {
		return nil, err
	}
	cur, err := c.fileMap(ctx, repo, headSHA)
	if err != nil {
		return nil, err
	}
	byPath := map[string]forge.ChangedFile{}
	for p, n := range cur {
		o, existed := old[p]
		switch {
		case !existed:
			byPath[p] = forge.ChangedFile{Path: p, Status: forge.FileAdded, NewMode: n.Mode.FileMode()}
		case o.SHA != n.SHA:
			byPath[p] = forge.ChangedFile{Path: p, Status: forge.FileModified, OldMode: o.Mode.FileMode(), NewMode: n.Mode.FileMode()}
		case o.Mode != n.Mode:
			byPath[p] = forge.ChangedFile{Path: p, Status: forge.FileModeChanged, OldMode: o.Mode.FileMode(), NewMode: n.Mode.FileMode()}
		}
	}
	for p, o := range old {
		if _, still := cur[p]; !still {
			byPath[p] = forge.ChangedFile{Path: p, Status: forge.FileRemoved, OldMode: o.Mode.FileMode()}
		}
	}
	if len(cmp.Files) < forge.CompareFileLimit {
		for _, f := range cmp.Files {
			from, gone := byPath[f.PreviousFilename]
			to, added := byPath[f.Filename]
			if f.Status == "renamed" && f.PreviousFilename != "" && gone && added &&
				from.Status == forge.FileRemoved && to.Status == forge.FileAdded {
				delete(byPath, f.PreviousFilename)
				byPath[f.Filename] = forge.ChangedFile{
					Path: f.Filename, PreviousPath: f.PreviousFilename, Status: forge.FileRenamed, OldMode: from.OldMode, NewMode: to.NewMode,
				}
			}
		}
	}
	out := make([]forge.ChangedFile, 0, len(byPath))
	for _, f := range byPath {
		out = append(out, f)
	}
	slices.SortFunc(out, func(a, b forge.ChangedFile) int { return strings.Compare(a.Path, b.Path) })
	return out, nil
}

// fileMap lists the non-directory entries of a commit's tree by path. It reads no blob content.
func (c *Client) fileMap(ctx context.Context, repo forge.RepoID, commit string) (map[string]gittree.Entry, error) {
	rp, err := repoPath(repo)
	if err != nil {
		return nil, err
	}
	treeSHA, err := c.rootTree(ctx, rp, commit)
	if err != nil {
		return nil, err
	}
	entries, err := c.listTree(ctx, rp, treeSHA)
	if err != nil {
		return nil, err
	}
	// The tree's own validation (valid names, no path under a file) applies to a diff as well.
	if _, err := gittree.New(stripSizes(entries), c.cfg.TreeLimits); err != nil {
		return nil, fmt.Errorf("github: tree of %s: %w", commit, err)
	}
	m := make(map[string]gittree.Entry, len(entries))
	for _, e := range entries {
		if e.Mode != gittree.ModeTree {
			m[e.Path] = e
		}
	}
	return m, nil
}

// stripSizes makes entries valid for the eager constructor, which needs no content to check names and structure.
func stripSizes(entries []gittree.Entry) []gittree.Entry {
	out := make([]gittree.Entry, len(entries))
	for i, e := range entries {
		e.Size = 0
		out[i] = e
	}
	return out
}

// Commits implements [forge.DiffReader]: the commits reachable from headSHA and not from baseSHA, parents before
// children. GitHub lists at most 250 commits in a comparison, and total_commits says how many there are: fewer
// returned than that is ErrIncomplete.
func (c *Client) Commits(ctx context.Context, repo forge.RepoID, baseSHA, headSHA string) ([]forge.Commit, error) {
	rp, err := repoPath(repo)
	if err != nil {
		return nil, err
	}
	cmp, err := c.compare(ctx, rp, baseSHA, headSHA)
	if err != nil {
		return nil, err
	}
	if len(cmp.Commits) != cmp.TotalCommits {
		return nil, fmt.Errorf("github: compare lists %d of %d commits: %w", len(cmp.Commits), cmp.TotalCommits, forge.ErrIncomplete)
	}
	bySHA := make(map[string]*compareCommitDTO, len(cmp.Commits))
	for i := range cmp.Commits {
		if !isFullSHA(cmp.Commits[i].SHA) {
			return nil, fmt.Errorf("github: compare: malformed commit ID: %w", forge.ErrIncomplete)
		}
		bySHA[cmp.Commits[i].SHA] = &cmp.Commits[i]
	}
	var out []forge.Commit
	state := map[string]int{} // 1 visiting, 2 done
	var visit func(sha string) error
	visit = func(sha string) error {
		d, in := bySHA[sha]
		if !in || state[sha] == 2 {
			return nil
		}
		if state[sha] == 1 {
			return fmt.Errorf("github: compare: commit graph has a cycle: %w", forge.ErrIncomplete)
		}
		state[sha] = 1
		parents := make([]string, len(d.Parents))
		for i, p := range d.Parents {
			parents[i] = p.SHA
			if err := visit(p.SHA); err != nil {
				return err
			}
		}
		state[sha] = 2
		out = append(out, forge.Commit{
			SHA: d.SHA, Parents: parents, Message: d.Commit.Message, Verified: d.Commit.Verification.Verified,
			Author:    forge.GitSignature{Name: d.Commit.Author.Name, Email: d.Commit.Author.Email, When: d.Commit.Author.Date},
			Committer: forge.GitSignature{Name: d.Commit.Committer.Name, Email: d.Commit.Committer.Email, When: d.Commit.Committer.Date},
		})
		return nil
	}
	for i := range cmp.Commits {
		if err := visit(cmp.Commits[i].SHA); err != nil {
			return nil, err
		}
	}
	return out, nil
}
