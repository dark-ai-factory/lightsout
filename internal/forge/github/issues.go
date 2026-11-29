// Copyright 2026 The Lightsout Authors
// SPDX-License-Identifier: Apache-2.0

package github

import (
	"context"
	"encoding/json"
	"fmt"
	"strconv"
	"strings"
	"time"

	"github.com/elliott-davis/lightsout/internal/forge"
)

type issueDTO struct {
	ID     int64    `json:"id"`
	Number int      `json:"number"`
	NodeID string   `json:"node_id"`
	User   *userDTO `json:"user"`
	Title  string   `json:"title"`
	Body   *string  `json:"body"`
	State  string   `json:"state"`
	Labels []struct {
		Name string `json:"name"`
	} `json:"labels"`
	Type *struct {
		Name string `json:"name"`
	} `json:"type"`
	Created        time.Time `json:"created_at"`
	Updated        time.Time `json:"updated_at"`
	ParentIssueURL string    `json:"parent_issue_url"`
	// PullRequest is present when the issue is the issue view of a pull request.
	PullRequest   *json.RawMessage `json:"pull_request"`
	RepositoryURL string           `json:"repository_url"`
	ViaApp        *appDTO          `json:"performed_via_github_app"`
}

// issue maps a REST issue. Edit, TransferredFrom and ContentVersion come from the node's GraphQL answer: with none
// (nil) the edit state is unknown and there is no content version. The body is the text without the key marker the
// factory appended, whatever repo the marker names. The type is lowercase, as the factory sets it. A parent in another repository is not supported in v1 and reads as no parent.
func (d *issueDTO) issue(repo forge.RepoID, meta *nodeMeta) forge.Issue {
	i := forge.Issue{
		Repo: repo, Number: d.Number, NodeID: d.NodeID, Author: d.User.actor(), Title: d.Title,
		State: issueState(d.State), Edit: meta.edit(), Created: d.Created, Updated: d.Updated,
		TransferredFrom: meta.transferredFrom(), IsPullRequest: d.PullRequest != nil, ViaApp: d.ViaApp.id(),
	}
	raw := d.rawBody()
	i.Body = raw
	if body, _, _, ok := parseMarker(raw); ok {
		i.Body = body
	}
	i.ContentVersion = meta.contentVersion(d.Title, raw)
	if d.Type != nil {
		i.Type = forge.IssueType(strings.ToLower(d.Type.Name))
	}
	for _, l := range d.Labels {
		i.Labels = append(i.Labels, l.Name)
	}
	if prefix := d.RepositoryURL + "/issues/"; d.RepositoryURL != "" && strings.HasPrefix(d.ParentIssueURL, prefix) {
		if n, err := strconv.Atoi(strings.TrimPrefix(d.ParentIssueURL, prefix)); err == nil && n > 0 {
			i.Parent = n
		}
	}
	return i
}

// rawBody is the body as GitHub holds it, with the marker if there is one. A null body is empty.
func (d *issueDTO) rawBody() string {
	if d.Body == nil {
		return ""
	}
	return *d.Body
}

func issueState(s string) forge.IssueState {
	switch s {
	case "open":
		return forge.IssueOpen
	case stateClosed:
		return forge.IssueClosed
	}
	return forge.IssueStateUnknown
}

func issueNumberPath(repo forge.RepoID, number int) (string, error) {
	rp, err := repoPath(repo)
	if err != nil {
		return "", err
	}
	if number <= 0 {
		return "", fmt.Errorf("issue number %d: %w", number, forge.ErrNotFound)
	}
	return rp + "/issues/" + strconv.Itoa(number), nil
}

// GetIssue implements [forge.IssueReader]. An issue transferred away answers with a redirect, which is
// ErrNotFound here: the transferred issue is found by its node ID.
func (c *Client) GetIssue(ctx context.Context, repo forge.RepoID, number int) (forge.Issue, error) {
	_, _, issue, err := c.getJoined(ctx, repo, number)
	return issue, err
}

// getJoined is [Client.GetIssue] that also returns the REST answer and the GraphQL node it was joined to, so that a
// caller can check more of them than the [forge.Issue] shows.
func (c *Client) getJoined(ctx context.Context, repo forge.RepoID, number int) (*issueDTO, *nodeMeta, forge.Issue, error) {
	path, err := issueNumberPath(repo, number)
	if err != nil {
		return nil, nil, forge.Issue{}, err
	}
	var d issueDTO
	if _, err = c.get(ctx, "get issue", path, nil, &d); err != nil {
		return nil, nil, forge.Issue{}, err
	}
	if d.Number != number || d.NodeID == "" {
		return nil, nil, forge.Issue{}, fmt.Errorf("github: get issue %d: malformed answer: %w", number, forge.ErrIncomplete)
	}
	metas, err := c.nodeMetas(ctx, []string{d.NodeID})
	if err != nil {
		return nil, nil, forge.Issue{}, err
	}
	// The REST answer is joined to its GraphQL node, and the node must be the same object: without it there is
	// no transfer history, and a node that is missing must not read as "never transferred".
	wantType := typenameIssue
	if d.PullRequest != nil {
		wantType = "PullRequest"
	}
	m := metas[d.NodeID]
	if m == nil || m.Typename != wantType || m.Repository == nil || strconv.FormatInt(m.Repository.DatabaseID, 10) != string(repo) || m.Number != number {
		return nil, nil, forge.Issue{}, fmt.Errorf("github: get issue %d: its GraphQL node is missing or is another object: %w", number, forge.ErrIncomplete)
	}
	return &d, m, d.issue(repo, m), nil
}

// GetIssueByNodeID implements [forge.IssueReader]: the node ID survives a transfer, so the issue's current repo
// and number come from GraphQL and the issue is then read by ID. The answer must carry the same node ID.
func (c *Client) GetIssueByNodeID(ctx context.Context, nodeID string) (forge.Issue, error) {
	if nodeID == "" {
		return forge.Issue{}, fmt.Errorf("issue node ID: %w", forge.ErrNotFound)
	}
	metas, err := c.nodeMetas(ctx, []string{nodeID})
	if err != nil {
		return forge.Issue{}, err
	}
	m := metas[nodeID]
	if m == nil || m.Typename != typenameIssue || m.Repository == nil || m.Number <= 0 {
		return forge.Issue{}, fmt.Errorf("issue node %q: %w", nodeID, forge.ErrNotFound)
	}
	issue, err := c.GetIssue(ctx, forge.RepoID(strconv.FormatInt(m.Repository.DatabaseID, 10)), m.Number)
	if err != nil {
		return forge.Issue{}, err
	}
	if issue.NodeID != nodeID {
		return forge.Issue{}, fmt.Errorf("github: issue node %q: read back %q: %w", nodeID, issue.NodeID, forge.ErrIncomplete)
	}
	return issue, nil
}

// ListSubIssues implements [forge.IssueReader].
func (c *Client) ListSubIssues(ctx context.Context, repo forge.RepoID, parent int) ([]forge.Issue, error) {
	path, err := issueNumberPath(repo, parent)
	if err != nil {
		return nil, err
	}
	ds, err := listArray[issueDTO](ctx, c, "list sub-issues", path+"/sub_issues", nil)
	if err != nil {
		return nil, err
	}
	ids := make([]string, len(ds))
	for i := range ds {
		ids[i] = ds[i].NodeID
	}
	metas, err := c.nodeMetas(ctx, ids)
	if err != nil {
		return nil, err
	}
	out := make([]forge.Issue, 0, len(ds))
	for i := range ds {
		// A child in another repository must not be returned as an issue of this one: v1 has no cross-repo
		// sub-issues, so the whole list is refused rather than relabelled or trimmed.
		m := metas[ds[i].NodeID]
		if m == nil || m.Repository == nil || m.Number != ds[i].Number {
			return nil, fmt.Errorf("github: list sub-issues: repository of issue %d unknown: %w", ds[i].Number, forge.ErrIncomplete)
		}
		if strconv.FormatInt(m.Repository.DatabaseID, 10) != string(repo) {
			return nil, fmt.Errorf("github: list sub-issues: issue %d lives in another repository: %w", ds[i].Number, forge.ErrUnsupported)
		}
		issue := ds[i].issue(repo, m)
		if issue.Parent == 0 {
			issue.Parent = parent
		}
		out = append(out, issue)
	}
	return out, nil
}

type commentDTO struct {
	ID       int64     `json:"id"`
	NodeID   string    `json:"node_id"`
	User     *userDTO  `json:"user"`
	Body     string    `json:"body"`
	Created  time.Time `json:"created_at"`
	IssueURL string    `json:"issue_url"`
	ViaApp   *appDTO   `json:"performed_via_github_app"`
}

// appDTO is the GitHub App a comment or review was made through, when it was.
type appDTO struct {
	ID int64 `json:"id"`
}

// invalidAppID marks an object that is present but names no valid app: whatever made the comment, it was not a
// person typing, so the object must still count as "via an app" (SEC-10, #27) and never fail open.
const invalidAppID = "invalid-app"

func (a *appDTO) id() string {
	switch {
	case a == nil:
		return ""
	case a.ID <= 0:
		return invalidAppID
	}
	return strconv.FormatInt(a.ID, 10)
}

func (d *commentDTO) comment(repo forge.RepoID, issue int, meta *nodeMeta) forge.Comment {
	return forge.Comment{
		ID: strconv.FormatInt(d.ID, 10), Repo: repo, Issue: issue, Author: d.User.actor(), Body: d.Body,
		Created: d.Created, Edit: meta.edit(), ViaApp: d.ViaApp.id(), ContentVersion: meta.commentVersion(d.Body),
	}
}

// ListComments implements [forge.IssueReader]: every comment, or an error. A deleted comment is absent.
func (c *Client) ListComments(ctx context.Context, repo forge.RepoID, issue int) ([]forge.Comment, error) {
	path, err := issueNumberPath(repo, issue)
	if err != nil {
		return nil, err
	}
	ds, err := listArray[commentDTO](ctx, c, "list comments", path+"/comments", nil)
	if err != nil {
		return nil, err
	}
	ids := make([]string, len(ds))
	for i := range ds {
		ids[i] = ds[i].NodeID
	}
	metas, err := c.nodeMetas(ctx, ids)
	if err != nil {
		return nil, err
	}
	out := make([]forge.Comment, 0, len(ds))
	for i := range ds {
		out = append(out, ds[i].comment(repo, issue, metas[ds[i].NodeID]))
	}
	return out, nil
}

// GetComment implements [forge.IssueReader], re-reading the comment and its edit state. A deleted comment, or one
// of another repository, is ErrNotFound.
func (c *Client) GetComment(ctx context.Context, repo forge.RepoID, id string) (forge.Comment, error) {
	rp, err := repoPath(repo)
	if err != nil {
		return forge.Comment{}, err
	}
	if !numeric.MatchString(id) {
		return forge.Comment{}, fmt.Errorf("comment %q: %w", id, forge.ErrNotFound)
	}
	var d commentDTO
	if _, err = c.get(ctx, "get comment", rp+"/issues/comments/"+id, nil, &d); err != nil {
		return forge.Comment{}, err
	}
	number, ok := trailingNumber(d.IssueURL)
	if !ok || strconv.FormatInt(d.ID, 10) != id {
		return forge.Comment{}, fmt.Errorf("github: get comment %s: malformed answer: %w", id, forge.ErrIncomplete)
	}
	metas, err := c.nodeMetas(ctx, []string{d.NodeID})
	if err != nil {
		return forge.Comment{}, err
	}
	return d.comment(repo, number, metas[d.NodeID]), nil
}

// trailingNumber parses the last path segment of an API URL as a positive number.
func trailingNumber(u string) (int, bool) {
	i := strings.LastIndexByte(u, '/')
	if i < 0 {
		return 0, false
	}
	n, err := strconv.Atoi(u[i+1:])
	return n, err == nil && n > 0
}
