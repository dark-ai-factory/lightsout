// Copyright 2026 The Lightsout Authors
// SPDX-License-Identifier: Apache-2.0

package github

import (
	"context"
	"fmt"
	"strconv"
	"time"

	"github.com/elliott-davis/lightsout/internal/forge"
)

type prDTO struct {
	Number int      `json:"number"`
	State  string   `json:"state"`
	Merged bool     `json:"merged"`
	Draft  bool     `json:"draft"`
	User   *userDTO `json:"user"`
	Head   prRef    `json:"head"`
	Base   prRef    `json:"base"`
}

type prRef struct {
	Ref  string `json:"ref"`
	SHA  string `json:"sha"`
	Repo *struct {
		ID int64 `json:"id"`
	} `json:"repo"`
}

// GetPullRequest implements [forge.PRReader]. HeadRepo is empty when the head repository was deleted,
// which no consumer can mistake for the base repository (SEC-3).
func (c *Client) GetPullRequest(ctx context.Context, repo forge.RepoID, number int) (forge.PullRequest, error) {
	rp, err := repoPath(repo)
	if err != nil {
		return forge.PullRequest{}, err
	}
	if number <= 0 {
		return forge.PullRequest{}, fmt.Errorf("pull request %d: %w", number, forge.ErrNotFound)
	}
	var d prDTO
	if _, err := c.get(ctx, "get pull request", rp+"/pulls/"+strconv.Itoa(number), nil, &d); err != nil {
		return forge.PullRequest{}, err
	}
	if d.Number != number || d.Base.Repo == nil || strconv.FormatInt(d.Base.Repo.ID, 10) != string(repo) || !isFullSHA(d.Head.SHA) || !isFullSHA(d.Base.SHA) {
		return forge.PullRequest{}, fmt.Errorf("github: get pull request %d: malformed answer: %w", number, forge.ErrIncomplete)
	}
	pr := forge.PullRequest{
		Repo: repo, Number: number, Author: d.User.actor(), HeadRef: d.Head.Ref, HeadSHA: d.Head.SHA,
		BaseRef: d.Base.Ref, BaseSHA: d.Base.SHA, Draft: d.Draft,
	}
	if d.Head.Repo != nil {
		pr.HeadRepo = forge.RepoID(strconv.FormatInt(d.Head.Repo.ID, 10))
	}
	switch {
	case d.Merged:
		pr.State = forge.PRMerged
	case d.State == "open":
		pr.State = forge.PROpen
	case d.State == stateClosed:
		pr.State = forge.PRClosed
	}
	return pr, nil
}

type reviewDTO struct {
	ID        int64     `json:"id"`
	NodeID    string    `json:"node_id"`
	User      *userDTO  `json:"user"`
	Body      string    `json:"body"`
	State     string    `json:"state"`
	CommitID  string    `json:"commit_id"`
	Submitted time.Time `json:"submitted_at"`
	ViaApp    *appDTO   `json:"performed_via_github_app"`
}

func (d *reviewDTO) review(repo forge.RepoID, pr int, meta *nodeMeta) forge.Review {
	r := forge.Review{
		ID: strconv.FormatInt(d.ID, 10), Repo: repo, PR: pr, Author: d.User.actor(), CommitSHA: d.CommitID,
		Submitted: d.Submitted, Edit: meta.edit(), Body: d.Body, ViaApp: d.ViaApp.id(),
	}
	switch d.State {
	case "APPROVED":
		r.State = forge.ReviewApproved
	case "CHANGES_REQUESTED":
		r.State = forge.ReviewChangesRequested
	case "COMMENTED":
		r.State = forge.ReviewCommented
	case "DISMISSED":
		r.State = forge.ReviewDismissed
	}
	return r
}

// ListReviews implements [forge.PRReader]. A review in a state this adapter does not know (such as PENDING)
// is listed as ReviewStateUnknown, never as a verdict.
func (c *Client) ListReviews(ctx context.Context, repo forge.RepoID, pr int) ([]forge.Review, error) {
	rp, err := repoPath(repo)
	if err != nil {
		return nil, err
	}
	if pr <= 0 {
		return nil, fmt.Errorf("pull request %d: %w", pr, forge.ErrNotFound)
	}
	ds, err := listArray[reviewDTO](ctx, c, "list reviews", rp+"/pulls/"+strconv.Itoa(pr)+"/reviews", nil)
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
	out := make([]forge.Review, 0, len(ds))
	for i := range ds {
		out = append(out, ds[i].review(repo, pr, metas[ds[i].NodeID]))
	}
	return out, nil
}

// GetReview implements [forge.PRReader], re-reading the review with its current edit and dismissal state.
func (c *Client) GetReview(ctx context.Context, repo forge.RepoID, pr int, id string) (forge.Review, error) {
	rp, err := repoPath(repo)
	if err != nil {
		return forge.Review{}, err
	}
	if pr <= 0 || !numeric.MatchString(id) {
		return forge.Review{}, fmt.Errorf("review %q of pull request %d: %w", id, pr, forge.ErrNotFound)
	}
	var d reviewDTO
	if _, err = c.get(ctx, "get review", rp+"/pulls/"+strconv.Itoa(pr)+"/reviews/"+id, nil, &d); err != nil {
		return forge.Review{}, err
	}
	if strconv.FormatInt(d.ID, 10) != id {
		return forge.Review{}, fmt.Errorf("github: get review %s: malformed answer: %w", id, forge.ErrIncomplete)
	}
	metas, err := c.nodeMetas(ctx, []string{d.NodeID})
	if err != nil {
		return forge.Review{}, err
	}
	return d.review(repo, pr, metas[d.NodeID]), nil
}
