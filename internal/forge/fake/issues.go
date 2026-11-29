// Copyright 2026 The Lightsout Authors
// SPDX-License-Identifier: Apache-2.0

package fake

import (
	"context"
	"fmt"
	"slices"
	"strconv"
	"strings"
	"unicode/utf8"

	"github.com/elliott-davis/lightsout/internal/forge"
)

const typeLabelPrefix = "type:"

func cloneIssue(i *forge.Issue) forge.Issue {
	c := *i
	c.Labels = slices.Clone(i.Labels)
	return c
}

// bumpContent moves the issue's ContentVersion on: it is called by every edit of the title or the body, and by nothing
// else, so an edit that is reverted still shows.
func bumpContent(i *forge.Issue) {
	n, _ := strconv.Atoi(i.ContentVersion)
	i.ContentVersion = strconv.Itoa(n + 1)
}

// SetIssueContentVersion sets the issue's ContentVersion, as a forge that gives no edit evidence would leave it empty.
func (f *Forge) SetIssueContentVersion(ctx context.Context, repo forge.RepoID, number int, v string) error {
	return f.mutate(ctx, repo, number, func(_ *repoRec, i *forge.Issue) error {
		i.ContentVersion = v
		return nil
	})
}

// SetIssueNodeID gives the issue another node ID (for a test of IDs of unusual length). Do it before anything refers to
// the issue by its node ID.
func (f *Forge) SetIssueNodeID(ctx context.Context, repo forge.RepoID, number int, node string) error {
	return f.mutate(ctx, repo, number, func(r *repoRec, i *forge.Issue) error {
		if _, taken := f.issues[node]; taken {
			return fmt.Errorf("node ID %q: already in use", node)
		}
		delete(f.issues, i.NodeID)
		i.NodeID = node
		f.issues[node] = i
		r.issues[number] = node
		return nil
	})
}

func (f *Forge) issue(r *repoRec, number int) (*forge.Issue, error) {
	node, ok := r.issues[number]
	if !ok {
		return nil, fmt.Errorf("issue %s#%d: %w", r.id, number, forge.ErrNotFound)
	}
	return f.issues[node], nil
}

// GetIssue implements [forge.IssueReader]. After a transfer the old number is ErrNotFound.
func (f *Forge) GetIssue(ctx context.Context, repo forge.RepoID, number int) (forge.Issue, error) {
	release, err := f.acquire(ctx)
	if err != nil {
		return forge.Issue{}, err
	}
	defer release()
	r, err := f.repo(repo)
	if err != nil {
		return forge.Issue{}, err
	}
	i, err := f.issue(r, number)
	if err != nil {
		return forge.Issue{}, err
	}
	c := cloneIssue(i)
	_, c.IsPullRequest = r.prs[number]
	return c, nil
}

// GetIssueByNodeID implements [forge.IssueReader]. The node ID survives a transfer.
func (f *Forge) GetIssueByNodeID(ctx context.Context, nodeID string) (forge.Issue, error) {
	release, err := f.acquire(ctx)
	if err != nil {
		return forge.Issue{}, err
	}
	defer release()
	i, ok := f.issues[nodeID]
	if !ok {
		return forge.Issue{}, fmt.Errorf("issue node %q: %w", nodeID, forge.ErrNotFound)
	}
	c := cloneIssue(i)
	if r, ok := f.repos[i.Repo]; ok {
		_, c.IsPullRequest = r.prs[i.Number]
	}
	return c, nil
}

// setType records an issue type natively or, on a repo without issue types, as a "type:<t>" label.
func (r *repoRec) setType(i *forge.Issue, t forge.IssueType) forge.TypeMechanism {
	if r.issueTypes {
		i.Type = t
		return forge.TypeNative
	}
	i.Labels = slices.DeleteFunc(i.Labels, func(l string) bool {
		if !hasPrefixFold(l, typeLabelPrefix) {
			return false
		}
		switch strings.ToLower(l[len(typeLabelPrefix):]) {
		case "feature", "task", "bug":
			return true
		}
		return false
	})
	i.Labels = append(i.Labels, typeLabelPrefix+string(t))
	return forge.TypeLabel
}

func hasPrefixFold(s, prefix string) bool {
	return len(s) >= len(prefix) && strings.EqualFold(s[:len(prefix)], prefix)
}

func (f *Forge) newIssue(r *repoRec, author forge.Actor, title, body string) *forge.Issue {
	n := r.nextNumber
	r.nextNumber++
	return f.registerIssue(r, n, author, title, body)
}

// registerIssue creates the issue record of number n. A pull request is an issue of the same number, as in
// GitHub's issues API, so labels and types work on it.
func (f *Forge) registerIssue(r *repoRec, n int, author forge.Actor, title, body string) *forge.Issue {
	now := f.clock()
	i := &forge.Issue{
		Repo: r.id, Number: n, NodeID: fmt.Sprintf("I_%d", f.next()), Author: author, Title: title, Body: body,
		State: forge.IssueOpen, Created: now, Updated: now, Edit: forge.EditOriginal, ContentVersion: "1",
	}
	f.issues[i.NodeID] = i
	r.issues[n] = i.NodeID
	return i
}

// checkIssueInput applies the bounds every adapter must: a valid key, a title of 1 to MaxIssueTitleRunes runes and a body of
// at most MaxIssueBodyBytes.
func checkIssueInput(key, title, body string) error {
	if !forge.ValidIssueKey(key) {
		return fmt.Errorf("issue key %q: %w", key, forge.ErrInvalid)
	}
	if n := utf8.RuneCountInString(title); n < 1 || n > forge.MaxIssueTitleRunes || !utf8.ValidString(title) {
		return fmt.Errorf("issue title of %d runes, want 1 to %d: %w", n, forge.MaxIssueTitleRunes, forge.ErrInvalid)
	}
	return checkBody(body)
}

// checkBody applies the bounds on a body: its size, and that it holds no issue key marker text, in any case.
func checkBody(body string) error {
	if !utf8.ValidString(body) {
		return fmt.Errorf("issue body is not valid UTF-8: %w", forge.ErrInvalid)
	}
	if strings.Contains(strings.ToLower(body), forge.IssueKeyMarkerStem) {
		return fmt.Errorf("issue body contains issue key marker text: %w", forge.ErrInvalid)
	}
	return checkBodySize(body)
}

func checkBodySize(body string) error {
	if len(body) > forge.MaxIssueBodyBytes {
		return fmt.Errorf("issue body of %d bytes, want at most %d: %w", len(body), forge.MaxIssueBodyBytes, forge.ErrTooLarge)
	}
	return nil
}

// CreateIssue implements [forge.IssueWriter], idempotent on (repo, key). A retry returns the issue as it is now, wherever it
// lives (the fake follows a transfer here, which the contract allows), and repairs nothing. An issue whose body was edited
// since is not returned: a new issue is created and the key moves to it. With Parent set the issue is linked
// also when it was found, and a link failure keeps the issue and its key, so the retry finds it and links it.
func (f *Forge) CreateIssue(ctx context.Context, in forge.NewIssue, key string) (forge.Issue, error) {
	if err := checkIssueInput(key, in.Title, in.Body); err != nil {
		return forge.Issue{}, err
	}
	release, err := f.acquire(ctx)
	if err != nil {
		return forge.Issue{}, err
	}
	defer release()
	r, err := f.repo(in.Repo)
	if err != nil {
		return forge.Issue{}, err
	}
	// An issue whose body was edited does not answer for its key: a new issue is made and takes the key over.
	if node, ok := r.keys[key]; ok && f.issues[node].Edit == forge.EditOriginal {
		i := f.issues[node]
		if in.Parent != 0 {
			// A transferred child is not in this repo, and its number here means nothing: as AddSubIssue says for a
			// child that is not in the repo, it is not found. Never a success that links nothing.
			if i.Repo != r.id {
				return forge.Issue{}, fmt.Errorf("issue for key %q has moved to another repo, so it cannot be linked in %s: %w", key, r.id, forge.ErrNotFound)
			}
			if err := f.link(r, in.Parent, i.Number); err != nil {
				return forge.Issue{}, err
			}
		}
		return cloneIssue(i), nil
	}
	i := f.newIssue(r, f.factory, in.Title, in.Body)
	i.Labels = slices.Clone(in.Labels)
	if in.Type != "" {
		r.setType(i, in.Type)
	}
	r.keys[key] = i.NodeID
	if in.Parent != 0 {
		if err := f.link(r, in.Parent, i.Number); err != nil {
			return forge.Issue{}, err
		}
	}
	return cloneIssue(i), nil
}

// FindIssueByKey implements [forge.IssueLocator]: the issue that CreateIssue made for the key in repo, and false if no
// create used the key, or the issue's body was edited since. A transfer is not followed: an issue that now lives in another repo is not found, as the GitHub
// adapter, which finds issues by a marker naming the repo they were created for, cannot find it.
func (f *Forge) FindIssueByKey(ctx context.Context, repo forge.RepoID, key string) (forge.Issue, bool, error) {
	if !forge.ValidIssueKey(key) {
		return forge.Issue{}, false, fmt.Errorf("issue key %q: %w", key, forge.ErrInvalid)
	}
	release, err := f.acquire(ctx)
	if err != nil {
		return forge.Issue{}, false, err
	}
	defer release()
	r, err := f.repo(repo)
	if err != nil {
		return forge.Issue{}, false, err
	}
	node, ok := r.keys[key]
	if !ok {
		return forge.Issue{}, false, nil
	}
	i := f.issues[node]
	if i.Repo != repo || i.Edit != forge.EditOriginal {
		return forge.Issue{}, false, nil
	}
	c := cloneIssue(i)
	_, c.IsPullRequest = r.prs[i.Number]
	return c, true, nil
}

// SetIssueState closes or reopens an issue, as a person would.
func (f *Forge) SetIssueState(ctx context.Context, repo forge.RepoID, number int, state forge.IssueState) error {
	if state != forge.IssueOpen && state != forge.IssueClosed {
		return fmt.Errorf("issue state %v: %w", state, forge.ErrInvalid)
	}
	return f.mutate(ctx, repo, number, func(_ *repoRec, i *forge.Issue) error {
		i.State = state
		return nil
	})
}

// EditIssueTitle changes an issue's title as its author would. The issue then reads as edited.
func (f *Forge) EditIssueTitle(ctx context.Context, repo forge.RepoID, number int, title string) error {
	return f.mutate(ctx, repo, number, func(_ *repoRec, i *forge.Issue) error {
		i.Title, i.Edit = title, forge.EditEdited
		bumpContent(i)
		return nil
	})
}

// AddIssue opens an issue authored by any actor, such as a human.
func (f *Forge) AddIssue(ctx context.Context, repo forge.RepoID, author forge.Actor, title, body string) (forge.Issue, error) {
	release, err := f.acquire(ctx)
	if err != nil {
		return forge.Issue{}, err
	}
	defer release()
	r, err := f.repo(repo)
	if err != nil {
		return forge.Issue{}, err
	}
	return cloneIssue(f.newIssue(r, author, title, body)), nil
}

// EditIssue changes an issue's body as its author would, and marks it edited.
func (f *Forge) EditIssue(ctx context.Context, repo forge.RepoID, number int, body string) error {
	release, err := f.acquire(ctx)
	if err != nil {
		return err
	}
	defer release()
	r, err := f.repo(repo)
	if err != nil {
		return err
	}
	i, err := f.issue(r, number)
	if err != nil {
		return err
	}
	i.Body, i.Edit, i.Updated = body, forge.EditEdited, f.clock()
	bumpContent(i)
	return nil
}

func (f *Forge) mutate(ctx context.Context, repo forge.RepoID, number int, fn func(*repoRec, *forge.Issue) error) error {
	release, err := f.acquire(ctx)
	if err != nil {
		return err
	}
	defer release()
	r, err := f.repo(repo)
	if err != nil {
		return err
	}
	i, err := f.issue(r, number)
	if err != nil {
		return err
	}
	if err := fn(r, i); err != nil {
		return err
	}
	i.Updated = f.clock()
	return nil
}

// UpdateIssueBody implements [forge.IssueWriter]. Only an issue the factory authored can be changed, and the issue then
// reads as edited and no longer answers for its key. A pull request is ErrInvalid.
func (f *Forge) UpdateIssueBody(ctx context.Context, repo forge.RepoID, number int, body string) error {
	if err := checkBody(body); err != nil {
		return err
	}
	return f.mutate(ctx, repo, number, func(r *repoRec, i *forge.Issue) error {
		if _, isPR := r.prs[number]; isPR {
			return fmt.Errorf("%s#%d is a pull request, whose body is not an issue body: %w", repo, number, forge.ErrInvalid)
		}
		if i.Author.ID != f.factory.ID {
			return fmt.Errorf("issue %s#%d was not authored by the factory: %w", i.Repo, i.Number, forge.ErrForbidden)
		}
		i.Body, i.Edit = body, forge.EditEdited
		bumpContent(i)
		return nil
	})
}

// SetIssueType implements [forge.IssueWriter]. A repo without issue types gets a "type:<t>" label instead, and a pull
// request has no type to set.
func (f *Forge) SetIssueType(ctx context.Context, repo forge.RepoID, number int, t forge.IssueType) (forge.TypeMechanism, error) {
	mech := forge.TypeMechanismUnknown
	err := f.mutate(ctx, repo, number, func(r *repoRec, i *forge.Issue) error {
		if _, isPR := r.prs[number]; isPR {
			return fmt.Errorf("%s#%d is a pull request, which has no issue type: %w", repo, number, forge.ErrInvalid)
		}
		mech = r.setType(i, t)
		return nil
	})
	return mech, err
}

// isClassification reports whether t names one of the three types the factory sets on an idea.
func isClassification(t string) bool {
	return strings.EqualFold(t, "feature") || strings.EqualFold(t, "task") || strings.EqualFold(t, "bug")
}

// ClearIssueType implements [forge.IssueWriter]: it clears a native type named feature, task or bug and removes those
// three "type:" labels, case-insensitively, and nothing else. When nothing changes Updated does not move.
func (f *Forge) ClearIssueType(ctx context.Context, repo forge.RepoID, number int) error {
	release, err := f.acquire(ctx)
	if err != nil {
		return err
	}
	defer release()
	r, err := f.repo(repo)
	if err != nil {
		return err
	}
	i, err := f.issue(r, number)
	if err != nil {
		return err
	}
	if _, isPR := r.prs[number]; isPR {
		return fmt.Errorf("%s#%d is a pull request, which has no issue type: %w", repo, number, forge.ErrInvalid)
	}
	changed := false
	if isClassification(string(i.Type)) {
		i.Type, changed = "", true
	}
	before := len(i.Labels)
	i.Labels = slices.DeleteFunc(i.Labels, func(l string) bool {
		return hasPrefixFold(l, typeLabelPrefix) && isClassification(l[len(typeLabelPrefix):])
	})
	if changed || len(i.Labels) != before {
		i.Updated = f.clock()
	}
	return nil
}

// AddLabels implements [forge.IssueWriter]. Adding a label twice keeps one.
func (f *Forge) AddLabels(ctx context.Context, repo forge.RepoID, number int, labels ...string) error {
	return f.mutate(ctx, repo, number, func(_ *repoRec, i *forge.Issue) error {
		for _, l := range labels {
			if !slices.Contains(i.Labels, l) {
				i.Labels = append(i.Labels, l)
			}
		}
		return nil
	})
}

// RemoveLabel implements [forge.IssueWriter].
func (f *Forge) RemoveLabel(ctx context.Context, repo forge.RepoID, number int, label string) error {
	return f.mutate(ctx, repo, number, func(_ *repoRec, i *forge.Issue) error {
		i.Labels = slices.DeleteFunc(i.Labels, func(l string) bool { return l == label })
		return nil
	})
}

// link makes child a sub-issue of parent. It never moves a child: one already under parent is left as it is, and one
// under another parent is ErrConflict. The parent link is the issue's Parent field, so there is nothing else to keep in
// step.
func (f *Forge) link(r *repoRec, parent, child int) error {
	c, err := f.issue(r, child)
	if err != nil {
		return err
	}
	if _, err := f.issue(r, parent); err != nil {
		return err
	}
	if parent == child {
		return fmt.Errorf("issue %d cannot be its own parent: %w", parent, forge.ErrInvalid)
	}
	if c.Parent == parent {
		return nil
	}
	if c.Parent != 0 {
		return fmt.Errorf("issue %d is already under issue %d: %w", child, c.Parent, forge.ErrConflict)
	}
	for p, seen := parent, 0; p != 0; seen++ {
		if p == child || seen > len(r.issues) {
			return fmt.Errorf("issue %d under %d would make a cycle: %w", child, parent, forge.ErrInvalid)
		}
		pi, err := f.issue(r, p)
		if err != nil {
			return err
		}
		p = pi.Parent
	}
	c.Parent = parent
	return nil
}

// AddSubIssue implements [forge.IssueWriter]: idempotent, never moves a child, rejects self-parenting and cycles. Both
// issues must be in the same repo.
func (f *Forge) AddSubIssue(ctx context.Context, repo forge.RepoID, parent, child int) error {
	release, err := f.acquire(ctx)
	if err != nil {
		return err
	}
	defer release()
	r, err := f.repo(repo)
	if err != nil {
		return err
	}
	return f.link(r, parent, child)
}

// ListSubIssues implements [forge.IssueReader], by number.
func (f *Forge) ListSubIssues(ctx context.Context, repo forge.RepoID, parent int) ([]forge.Issue, error) {
	release, err := f.acquire(ctx)
	if err != nil {
		return nil, err
	}
	defer release()
	r, err := f.repo(repo)
	if err != nil {
		return nil, err
	}
	if _, err := f.issue(r, parent); err != nil {
		return nil, err
	}
	var out []forge.Issue
	for _, node := range r.issues {
		if i := f.issues[node]; i.Parent == parent {
			out = append(out, cloneIssue(i))
		}
	}
	slices.SortFunc(out, func(a, b forge.Issue) int { return a.Number - b.Number })
	return out, nil
}

// TransferIssue moves an issue to another repo (the same repo, or a pull request, is ErrInvalid). It gets a new number there, keeps its node ID and records
// TransferredFrom. Its comments move with it, and its sub-issue links, in both directions, are removed.
func (f *Forge) TransferIssue(ctx context.Context, repo forge.RepoID, number int, to forge.RepoID) (forge.Issue, error) {
	release, err := f.acquire(ctx)
	if err != nil {
		return forge.Issue{}, err
	}
	defer release()
	from, err := f.repo(repo)
	if err != nil {
		return forge.Issue{}, err
	}
	dst, err := f.repo(to)
	if err != nil {
		return forge.Issue{}, err
	}
	if from == dst {
		return forge.Issue{}, fmt.Errorf("issue %d is already in %s: %w", number, repo, forge.ErrInvalid)
	}
	if _, isPR := from.prs[number]; isPR {
		return forge.Issue{}, fmt.Errorf("%s#%d is a pull request, which cannot be transferred: %w", repo, number, forge.ErrInvalid)
	}
	i, err := f.issue(from, number)
	if err != nil {
		return forge.Issue{}, err
	}
	for _, node := range from.issues {
		if c := f.issues[node]; c.Parent == number {
			c.Parent = 0
		}
	}
	delete(from.issues, number)
	n := dst.nextNumber
	dst.nextNumber++
	dst.issues[n] = i.NodeID
	for id, c := range from.comments {
		if c.Issue == number {
			c.Repo, c.Issue = dst.id, n
			dst.comments[id] = c
			delete(from.comments, id)
		}
	}
	i.TransferredFrom, i.Repo, i.Number, i.Parent = from.id, dst.id, n, 0
	i.Updated = f.clock()
	return cloneIssue(i), nil
}

func (f *Forge) addComment(r *repoRec, issue int, author forge.Actor, body string) (forge.Comment, error) {
	if err := f.parentExists(r, issue); err != nil {
		return forge.Comment{}, err
	}
	c := &forge.Comment{
		ID: fmt.Sprintf("c%d", f.next()), Repo: r.id, Issue: issue, Author: author, Body: body,
		Created: f.clock(), Edit: forge.EditOriginal, ContentVersion: "1",
	}
	r.comments[c.ID] = c
	return *c, nil
}

// parentExists checks that number is an issue or a pull request of r.
func (f *Forge) parentExists(r *repoRec, number int) error {
	if _, ok := r.issues[number]; ok {
		return nil
	}
	if _, ok := r.prs[number]; ok {
		return nil
	}
	return fmt.Errorf("issue or pull request %s#%d: %w", r.id, number, forge.ErrNotFound)
}

// CreateComment implements [forge.IssueWriter]. The author is the factory identity.
func (f *Forge) CreateComment(ctx context.Context, repo forge.RepoID, issue int, body string) (forge.Comment, error) {
	release, err := f.acquire(ctx)
	if err != nil {
		return forge.Comment{}, err
	}
	defer release()
	r, err := f.repo(repo)
	if err != nil {
		return forge.Comment{}, err
	}
	return f.addComment(r, issue, f.factory, body)
}

// AddComment adds a comment authored by any actor.
func (f *Forge) AddComment(ctx context.Context, repo forge.RepoID, issue int, author forge.Actor, body string) (forge.Comment, error) {
	release, err := f.acquire(ctx)
	if err != nil {
		return forge.Comment{}, err
	}
	defer release()
	r, err := f.repo(repo)
	if err != nil {
		return forge.Comment{}, err
	}
	return f.addComment(r, issue, author, body)
}

func (f *Forge) comment(r *repoRec, id string) (*forge.Comment, error) {
	c, ok := r.comments[id]
	if !ok {
		return nil, fmt.Errorf("comment %q: %w", id, forge.ErrNotFound)
	}
	return c, nil
}

// EditComment changes a comment's body and marks it edited.
func (f *Forge) EditComment(ctx context.Context, repo forge.RepoID, id, body string) error {
	release, err := f.acquire(ctx)
	if err != nil {
		return err
	}
	defer release()
	r, err := f.repo(repo)
	if err != nil {
		return err
	}
	c, err := f.comment(r, id)
	if err != nil {
		return err
	}
	c.Body, c.Edit = body, forge.EditEdited
	n, _ := strconv.Atoi(c.ContentVersion)
	c.ContentVersion = strconv.Itoa(n + 1) // every edit moves it on, a revert included
	return nil
}

// DeleteComment removes a comment. Reads then return ErrNotFound, as on GitHub.
func (f *Forge) DeleteComment(ctx context.Context, repo forge.RepoID, id string) error {
	release, err := f.acquire(ctx)
	if err != nil {
		return err
	}
	defer release()
	r, err := f.repo(repo)
	if err != nil {
		return err
	}
	if _, err := f.comment(r, id); err != nil {
		return err
	}
	delete(r.comments, id)
	return nil
}

// ListComments implements [forge.IssueReader], in creation order. A missing issue or pull request is ErrNotFound.
func (f *Forge) ListComments(ctx context.Context, repo forge.RepoID, issue int) ([]forge.Comment, error) {
	release, err := f.acquire(ctx)
	if err != nil {
		return nil, err
	}
	defer release()
	err = f.incomplete("ListComments")
	if err != nil {
		return nil, err
	}
	r, err := f.repo(repo)
	if err != nil {
		return nil, err
	}
	if err := f.parentExists(r, issue); err != nil {
		return nil, err
	}
	var out []forge.Comment
	for _, c := range r.comments {
		if c.Issue == issue {
			out = append(out, *c)
		}
	}
	slices.SortFunc(out, func(a, b forge.Comment) int { return idOrder(a.ID, b.ID) })
	return out, nil
}

// GetComment implements [forge.IssueReader]. It always returns the current state.
func (f *Forge) GetComment(ctx context.Context, repo forge.RepoID, id string) (forge.Comment, error) {
	release, err := f.acquire(ctx)
	if err != nil {
		return forge.Comment{}, err
	}
	defer release()
	r, err := f.repo(repo)
	if err != nil {
		return forge.Comment{}, err
	}
	c, err := f.comment(r, id)
	if err != nil {
		return forge.Comment{}, err
	}
	return *c, nil
}

// idOrder orders IDs of the form <letter><number> by their number.
func idOrder(a, b string) int {
	x, _ := strconv.Atoi(a[1:])
	y, _ := strconv.Atoi(b[1:])
	return x - y
}

// SetCommentViaApp records that a comment was made through the GitHub App with the given stable ID, as GitHub
// reports in performed_via_github_app. Reads then return it in [forge.Comment].ViaApp.
func (f *Forge) SetCommentViaApp(ctx context.Context, repo forge.RepoID, id, appID string) error {
	release, err := f.acquire(ctx)
	if err != nil {
		return err
	}
	defer release()
	r, err := f.repo(repo)
	if err != nil {
		return err
	}
	c, err := f.comment(r, id)
	if err != nil {
		return err
	}
	c.ViaApp = appID
	return nil
}

// SetIssueViaApp records that an issue was created through the GitHub App with the given stable ID, as GitHub reports in
// performed_via_github_app. Reads then return it in [forge.Issue].ViaApp.
func (f *Forge) SetIssueViaApp(ctx context.Context, repo forge.RepoID, number int, appID string) error {
	return f.mutate(ctx, repo, number, func(_ *repoRec, i *forge.Issue) error {
		i.ViaApp = appID
		return nil
	})
}

// SetCommentContentVersion sets the comment's ContentVersion, as a forge that gives no edit evidence would leave it
// empty.
func (f *Forge) SetCommentContentVersion(ctx context.Context, repo forge.RepoID, id, v string) error {
	release, err := f.acquire(ctx)
	if err != nil {
		return err
	}
	defer release()
	r, err := f.repo(repo)
	if err != nil {
		return err
	}
	c, err := f.comment(r, id)
	if err != nil {
		return err
	}
	c.ContentVersion = v
	return nil
}
