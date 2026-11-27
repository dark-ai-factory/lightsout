// Copyright 2026 The Lightsout Authors
// SPDX-License-Identifier: Apache-2.0

package github

import (
	"bytes"
	"context"
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"slices"
	"strconv"
	"time"

	gh "github.com/google/go-github/v93/github"

	"github.com/elliott-davis/lightsout/internal/forge"
)

// The read half of the merge queue (WI-12g keeps Enqueue, Dequeue, QueueEntries and their write token).
const (
	// maxQueueEntries is the page of queue entries MergeGroups reads. A queue with more entries is ErrIncomplete:
	// the factory never reasons about a queue it saw only part of (PIP-2).
	maxQueueEntries = 100

	// maxObservedMerges is the page of merged pull requests ObservedMerges reads. GitHub has no MERGED_AT order
	// (only CREATED_AT and UPDATED_AT), so the page is the most recently updated. A merge is missed only if 100 or
	// more other merged PRs into the base were updated after it before the next pass. Overflow detection is WI-18s.
	maxObservedMerges = 100

	mergeGroupsQuery = `query($o:String!,$n:String!,$b:String!){repository(owner:$o,name:$n){databaseId ` +
		`mergeQueue(branch:$b){entries(first:100){totalCount nodes{position state pullRequest{number headRefOid} ` +
		`baseCommit{oid} headCommit{oid parents(first:3){nodes{oid}}}}}}}}`
	observedMergesQuery = `query($o:String!,$n:String!,$b:String!){repository(owner:$o,name:$n){databaseId ` +
		`pullRequests(states:MERGED,baseRefName:$b,first:100,orderBy:{field:UPDATED_AT,direction:DESC}){nodes{number headRefOid ` +
		`mergedAt mergeCommit{oid} mergedBy{__typename ... on User{databaseId} ... on Bot{databaseId}}}}}}`
)

// typeUser and typeBot are the GraphQL types of an account that merged a pull request.
const (
	typeUser = "User"
	typeBot  = "Bot"
)

type oidDTO struct {
	OID string `json:"oid"`
}

type queueEntryDTO struct {
	Position    int    `json:"position"`
	State       string `json:"state"`
	PullRequest *struct {
		Number     int    `json:"number"`
		HeadRefOid string `json:"headRefOid"`
	} `json:"pullRequest"`
	BaseCommit *oidDTO `json:"baseCommit"`
	HeadCommit *struct {
		OID     string `json:"oid"`
		Parents struct {
			Nodes []oidDTO `json:"nodes"`
		} `json:"parents"`
	} `json:"headCommit"`
}

type mergeGroupsData struct {
	Repository *struct {
		DatabaseID int64 `json:"databaseId"`
		MergeQueue *struct {
			Entries *struct {
				TotalCount *int            `json:"totalCount"`
				Nodes      []queueEntryDTO `json:"nodes"`
			} `json:"entries"`
		} `json:"mergeQueue"`
	} `json:"repository"`
}

// graphqlQuery sends one query and decodes its data into out. A GraphQL error of any kind is ErrIncomplete (the
// nulls it leaves could read as an empty queue), except a rate limit.
func (c *Client) graphqlQuery(ctx context.Context, query string, vars map[string]any, out any) error {
	body, err := json.Marshal(map[string]any{"query": query, "variables": vars})
	if err != nil {
		return fmt.Errorf("github: graphql: %w", err)
	}
	req, err := http.NewRequestWithContext(ctx, http.MethodPost, c.graphqlURL, bytes.NewReader(body))
	if err != nil {
		return fmt.Errorf("github: graphql: %w", err)
	}
	req.Header.Set("Content-Type", "application/json")
	req.Header.Set("User-Agent", userAgent)
	resp, err := c.http.Do(req)
	if err != nil {
		return fmt.Errorf("github: graphql: %w", urlErr(err))
	}
	data, err := io.ReadAll(io.LimitReader(resp.Body, 16<<20))
	_ = resp.Body.Close()
	if err != nil {
		return fmt.Errorf("github: graphql: read answer: %w", err)
	}
	resp.Body = io.NopCloser(bytes.NewReader(data))
	if err := gh.CheckResponse(resp); err != nil {
		return c.mapError("graphql", err)
	}
	var env struct {
		Data   json.RawMessage `json:"data"`
		Errors []struct {
			Type    string `json:"type"`
			Message string `json:"message"`
		} `json:"errors"`
	}
	if err := json.Unmarshal(data, &env); err != nil {
		return fmt.Errorf("github: graphql: malformed answer: %w", forge.ErrIncomplete)
	}
	for _, e := range env.Errors {
		if e.Type == "RATE_LIMITED" {
			return c.rateLimited("graphql", resp)
		}
	}
	if len(env.Errors) > 0 {
		return fmt.Errorf("github: graphql: field error %q: %w", env.Errors[0].Type, forge.ErrIncomplete)
	}
	if err := json.Unmarshal(env.Data, out); err != nil {
		return fmt.Errorf("github: graphql: malformed answer: %w", forge.ErrIncomplete)
	}
	return nil
}

func incomplete(format string, args ...any) error {
	return fmt.Errorf("github: "+format+": %w", append(args, forge.ErrIncomplete)...)
}

// builtEntry is a validated queue entry that has a built merge commit.
type builtEntry struct {
	pos       int
	pr        int
	head      string
	base      string
	candidate string
}

// MergeGroups reads the merge queue's groups (PIP-2). Entries whose merge commit is built are chained: an entry
// whose baseCommit is the previous entry's headCommit continues its group, anything else starts a new one. Every
// group is a chain of two-parent merges (parents are [base, member head]). Anything unexpected is ErrIncomplete and
// nothing is skipped. A null mergeQueue is no groups. A non-null queue with a null entries connection, an entry with a
// position of zero or less, a repository with no default branch, and an entry whose base is another entry's merge
// commit but not the previous one's (a fork off an earlier queued candidate, or a misordered chain) are ErrIncomplete.
//
// The baseCommit chaining and the parent order of headCommit are unconfirmed against live GitHub (WI-40). A wrong
// assumption fails closed: the validation below returns ErrIncomplete rather than a guessed group.
func (c *Client) MergeGroups(ctx context.Context, repo forge.RepoID) ([]forge.MergeGroup, error) {
	r, err := c.GetRepo(ctx, repo)
	if err != nil {
		return nil, err
	}
	if r.DefaultBranch == "" {
		return nil, incomplete("merge queue of %s: the repository has no default branch", repo)
	}
	var d mergeGroupsData
	if qerr := c.graphqlQuery(ctx, mergeGroupsQuery, map[string]any{"o": r.Owner, "n": r.Name, "b": r.DefaultBranch}, &d); qerr != nil {
		return nil, qerr
	}
	if d.Repository == nil || strconv.FormatInt(d.Repository.DatabaseID, 10) != string(repo) {
		return nil, incomplete("merge queue of %s: the answer is for another repository", repo)
	}
	if d.Repository.MergeQueue == nil {
		return []forge.MergeGroup{}, nil
	}
	if d.Repository.MergeQueue.Entries == nil {
		return nil, incomplete("merge queue of %s: the entries were not shown", repo)
	}
	es := d.Repository.MergeQueue.Entries
	// The count must be shown and must equal what was read: a count missing or lower than the nodes is an answer the
	// factory cannot tell is whole (PIP-2).
	if es.TotalCount == nil {
		return nil, incomplete("merge queue of %s: the entry count was not shown", repo)
	}
	if *es.TotalCount != len(es.Nodes) || *es.TotalCount > maxQueueEntries {
		return nil, incomplete("merge queue of %s has %d entries, read %d (cap %d)", repo, *es.TotalCount, len(es.Nodes), maxQueueEntries)
	}
	built, err := validateQueueEntries(repo, es.Nodes)
	if err != nil {
		return nil, err
	}
	slices.SortFunc(built, func(a, b builtEntry) int { return a.pos - b.pos })
	seen := map[string]bool{}
	for _, e := range built {
		if seen[e.candidate] {
			return nil, incomplete("merge queue of %s: two entries share a merge commit", repo)
		}
		seen[e.candidate] = true
	}
	var out []forge.MergeGroup
	for i, e := range built {
		if seen[e.base] && (i == 0 || e.base != built[i-1].candidate) {
			return nil, incomplete("merge queue of %s: an entry is based on a queued candidate that is not the previous entry's", repo)
		}
		if i == 0 || e.base != built[i-1].candidate {
			out = append(out, forge.MergeGroup{Repo: repo, BaseSHA: e.base, State: forge.GroupActive})
		}
		g := &out[len(out)-1]
		g.Members = append(g.Members, forge.QueueMember{PR: e.pr, HeadSHA: e.head, CandidateSHA: e.candidate})
		g.CandidateSHA = e.candidate
	}
	if out == nil {
		out = []forge.MergeGroup{}
	}
	return out, nil
}

func validateQueueEntries(repo forge.RepoID, nodes []queueEntryDTO) ([]builtEntry, error) {
	prs, poss := map[int]bool{}, map[int]bool{}
	var built []builtEntry
	for i := range nodes {
		n := &nodes[i]
		if n.PullRequest == nil {
			return nil, incomplete("merge queue of %s: entry without a pull request", repo)
		}
		pr := n.PullRequest
		if n.Position <= 0 {
			return nil, incomplete("merge queue of %s: an entry has position %d", repo, n.Position)
		}
		if pr.Number <= 0 || !fullSHA.MatchString(pr.HeadRefOid) {
			return nil, incomplete("merge queue of %s: malformed entry", repo)
		}
		if prs[pr.Number] || poss[n.Position] {
			return nil, incomplete("merge queue of %s: duplicate entry", repo)
		}
		prs[pr.Number], poss[n.Position] = true, true
		if n.HeadCommit == nil {
			if n.State != "QUEUED" {
				return nil, incomplete("merge queue of %s: a %q entry has no merge commit", repo, n.State)
			}
			continue // not yet in a group
		}
		hc := n.HeadCommit
		if n.BaseCommit == nil || !fullSHA.MatchString(n.BaseCommit.OID) || !fullSHA.MatchString(hc.OID) {
			return nil, incomplete("merge queue of %s: malformed merge commit", repo)
		}
		ps := hc.Parents.Nodes
		if len(ps) != 2 {
			return nil, incomplete("merge queue of %s: a merge commit has %d parents, want 2", repo, len(ps))
		}
		if ps[0].OID != n.BaseCommit.OID || ps[1].OID != pr.HeadRefOid {
			return nil, incomplete("merge queue of %s: a merge commit's parents are not its base and head", repo)
		}
		built = append(built, builtEntry{pos: n.Position, pr: pr.Number, head: pr.HeadRefOid, base: n.BaseCommit.OID, candidate: hc.OID})
	}
	return built, nil
}

type observedMergesData struct {
	Repository *struct {
		DatabaseID   int64 `json:"databaseId"`
		PullRequests *struct {
			Nodes []struct {
				Number      int        `json:"number"`
				HeadRefOid  string     `json:"headRefOid"`
				MergedAt    *time.Time `json:"mergedAt"`
				MergeCommit *oidDTO    `json:"mergeCommit"`
				MergedBy    *struct {
					Typename   string `json:"__typename"`
					DatabaseID int64  `json:"databaseId"`
				} `json:"mergedBy"`
			} `json:"nodes"`
		} `json:"pullRequests"`
	} `json:"repository"`
}

// ObservedMerges reads the most recent merged pull requests into the default branch (up to [maxObservedMerges],
// by UPDATED_AT). A merge without a merge commit, a malformed SHA or a missing merge time is ErrIncomplete, and so is an
// answer whose nodes are null or missing; an explicit empty list is an empty result.
func (c *Client) ObservedMerges(ctx context.Context, repo forge.RepoID) ([]forge.ObservedMerge, error) {
	r, err := c.GetRepo(ctx, repo)
	if err != nil {
		return nil, err
	}
	if r.DefaultBranch == "" {
		return nil, incomplete("merged pull requests of %s: the repository has no default branch", repo)
	}
	var d observedMergesData
	if qerr := c.graphqlQuery(ctx, observedMergesQuery, map[string]any{"o": r.Owner, "n": r.Name, "b": r.DefaultBranch}, &d); qerr != nil {
		return nil, qerr
	}
	if d.Repository == nil || strconv.FormatInt(d.Repository.DatabaseID, 10) != string(repo) || d.Repository.PullRequests == nil {
		return nil, incomplete("merged pull requests of %s: the answer is for another repository", repo)
	}
	if d.Repository.PullRequests.Nodes == nil {
		return nil, incomplete("merged pull requests of %s: the merges were not shown", repo)
	}
	nodes := d.Repository.PullRequests.Nodes
	if len(nodes) > maxObservedMerges {
		return nil, incomplete("merged pull requests of %s: %d answered, cap %d", repo, len(nodes), maxObservedMerges)
	}
	out := make([]forge.ObservedMerge, 0, len(nodes))
	for _, n := range nodes {
		if n.Number <= 0 || n.MergeCommit == nil || n.MergedAt == nil || !fullSHA.MatchString(n.MergeCommit.OID) || !fullSHA.MatchString(n.HeadRefOid) {
			return nil, incomplete("merged pull requests of %s: a merge is missing its commit, head or time", repo)
		}
		m := forge.ObservedMerge{Repo: repo, PR: n.Number, HeadSHA: n.HeadRefOid, MergedCommit: n.MergeCommit.OID, At: *n.MergedAt}
		if b := n.MergedBy; b != nil {
			m.MergedBy = forge.Actor{Forge: "github", Kind: forge.ActorUnknown}
			switch b.Typename {
			case typeUser, typeBot:
				// An account with no database ID stays unknown, as userDTO.actor does.
				if b.DatabaseID > 0 {
					m.MergedBy.ID = strconv.FormatInt(b.DatabaseID, 10)
					m.MergedBy.Kind = forge.ActorUser
					if b.Typename == typeBot {
						m.MergedBy.Kind = forge.ActorBot
					}
				}
			}
		}
		out = append(out, m)
	}
	return out, nil
}
