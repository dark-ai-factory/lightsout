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

// The read half of the merge queue. The writes (Enqueue, Dequeue) are the [QueueWriter]'s, with their own token.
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

// The members of a GraphQL request envelope.
const (
	gqlQueryKey     = "query"
	gqlVariablesKey = "variables"
)

// The GraphQL error types the adapter tells apart.
const (
	gqlRateLimited = "RATE_LIMITED"
	gqlNotFound    = "NOT_FOUND"
	gqlForbidden   = "FORBIDDEN"
)

// stateQueued is the MergeQueueEntryState of an entry that is waiting and has no merge commit yet.
const stateQueued = "QUEUED"

// gqlTypeLabel returns a GraphQL error type only if it is one GitHub documents, and "other" for anything else, so
// a type an attacker chose never reaches an error text (SEC-1).
func gqlTypeLabel(t string) string {
	switch t {
	case gqlNotFound, gqlForbidden, gqlRateLimited, "UNPROCESSABLE", "INTERNAL":
		return t
	}
	return "other"
}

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

// gqlError is one error of a GraphQL answer. Only its type and path are kept: its message is GitHub's text and is
// never put in an error or a log (SEC-1).
type gqlError struct {
	Type string
	Path []any
}

// graphqlDo sends one GraphQL document and returns the raw data and the errors of the answer, and the response (its
// body already read) for its headers. The error is for a transport failure, an HTTP status (mapped as [Client.mapError]
// does) or an answer that is not a GraphQL envelope. A GraphQL error is not an error here: the caller decides.
func (c *Client) graphqlDo(ctx context.Context, query string, vars map[string]any) (json.RawMessage, []gqlError, *http.Response, error) {
	body, err := json.Marshal(map[string]any{gqlQueryKey: query, gqlVariablesKey: vars})
	if err != nil {
		return nil, nil, nil, fmt.Errorf("github: graphql: %w", err)
	}
	req, err := http.NewRequestWithContext(ctx, http.MethodPost, c.graphqlURL, bytes.NewReader(body))
	if err != nil {
		return nil, nil, nil, fmt.Errorf("github: graphql: %w", err)
	}
	req.Header.Set("Content-Type", "application/json")
	req.Header.Set("User-Agent", userAgent)
	resp, err := c.http.Do(req)
	if err != nil {
		return nil, nil, nil, fmt.Errorf("github: graphql: %w", urlErr(err))
	}
	data, err := io.ReadAll(io.LimitReader(resp.Body, 16<<20))
	_ = resp.Body.Close()
	if err != nil {
		return nil, nil, nil, fmt.Errorf("github: graphql: read answer: %w", err)
	}
	resp.Body = io.NopCloser(bytes.NewReader(data))
	if err := gh.CheckResponse(resp); err != nil {
		return nil, nil, nil, c.mapError("graphql", err)
	}
	var env struct {
		Data   json.RawMessage `json:"data"`
		Errors []struct {
			Type string `json:"type"`
			Path []any  `json:"path"`
		} `json:"errors"`
	}
	if err := json.Unmarshal(data, &env); err != nil {
		return nil, nil, nil, fmt.Errorf("github: graphql: malformed answer: %w", forge.ErrIncomplete)
	}
	errs := make([]gqlError, len(env.Errors))
	for i, e := range env.Errors {
		errs[i] = gqlError{Type: e.Type, Path: e.Path}
	}
	return env.Data, errs, resp, nil
}

// graphqlQuery sends one query and decodes its data into out. A GraphQL error of any kind is ErrIncomplete (the
// nulls it leaves could read as an empty queue), except a rate limit.
func (c *Client) graphqlQuery(ctx context.Context, query string, vars map[string]any, out any) error {
	data, errs, resp, err := c.graphqlDo(ctx, query, vars) //nolint:bodyclose // graphqlDo has read the body and replaced it
	if err != nil {
		return err
	}
	for _, e := range errs {
		if e.Type == gqlRateLimited {
			return c.rateLimited("graphql", resp)
		}
	}
	if len(errs) > 0 {
		return fmt.Errorf("github: graphql: field error %q: %w", gqlTypeLabel(errs[0].Type), forge.ErrIncomplete)
	}
	if err := json.Unmarshal(data, out); err != nil {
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

// readQueue reads the default branch's merge queue and returns its entry nodes, after the checks that the answer is
// for this repository and whole (PIP-2). A null mergeQueue is no entries.
func (c *Client) readQueue(ctx context.Context, repo forge.RepoID) ([]queueEntryDTO, error) {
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
		return nil, nil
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
	return es.Nodes, nil
}

// validEntry is a validated queue entry. Only a built one has a base and a candidate.
type validEntry struct {
	builtEntry
	built bool
}

// QueueEntries lists the default branch's merge queue, ordered by pull request number. An entry with a built merge
// commit is [forge.QueueInGroup], one still waiting is [forge.QueueQueued]. GitHub's queue shows no removed or merged
// entries, so absent means "no active entry observed". A null mergeQueue is an empty list. It refuses what
// [Client.MergeGroups] refuses.
func (c *Client) QueueEntries(ctx context.Context, repo forge.RepoID) ([]forge.QueueEntry, error) {
	nodes, err := c.readQueue(ctx, repo)
	if err != nil {
		return nil, err
	}
	entries, err := validateQueueEntries(repo, nodes)
	if err != nil {
		return nil, err
	}
	if _, err := chainedBuilt(repo, entries); err != nil {
		return nil, err
	}
	out := make([]forge.QueueEntry, 0, len(entries))
	for _, e := range entries {
		st := forge.QueueQueued
		if e.built {
			st = forge.QueueInGroup
		}
		out = append(out, forge.QueueEntry{Repo: repo, PR: e.pr, HeadSHA: e.head, State: st})
	}
	slices.SortFunc(out, func(a, b forge.QueueEntry) int { return a.PR - b.PR })
	return out, nil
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
	nodes, err := c.readQueue(ctx, repo)
	if err != nil {
		return nil, err
	}
	entries, err := validateQueueEntries(repo, nodes)
	if err != nil {
		return nil, err
	}
	built, err := chainedBuilt(repo, entries)
	if err != nil {
		return nil, err
	}
	var out []forge.MergeGroup
	for i, e := range built {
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

// chainedBuilt returns the entries with a built merge commit, ordered by position, after the chain checks that
// MergeGroups and QueueEntries share (PIP-2): no two entries share a merge commit, and an entry whose base is
// another entry's merge commit is based on the previous entry's.
func chainedBuilt(repo forge.RepoID, entries []validEntry) ([]builtEntry, error) {
	var built []builtEntry
	for _, e := range entries {
		if e.built {
			built = append(built, e.builtEntry)
		}
	}
	slices.SortFunc(built, func(a, b builtEntry) int { return a.pos - b.pos })
	seen := map[string]bool{}
	for _, e := range built {
		if seen[e.candidate] {
			return nil, incomplete("merge queue of %s: two entries share a merge commit", repo)
		}
		seen[e.candidate] = true
	}
	for i, e := range built {
		if seen[e.base] && (i == 0 || e.base != built[i-1].candidate) {
			return nil, incomplete("merge queue of %s: an entry is based on a queued candidate that is not the previous entry's", repo)
		}
	}
	return built, nil
}

// validateQueueEntries checks every entry and returns them all. An entry of the state QUEUED with no merge commit is
// unbuilt; any other state without one is ErrIncomplete.
func validateQueueEntries(repo forge.RepoID, nodes []queueEntryDTO) ([]validEntry, error) {
	prs, poss := map[int]bool{}, map[int]bool{}
	var out []validEntry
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
		if n.HeadCommit != nil && !knownEntryState(n.State) {
			return nil, incomplete("merge queue of %s: an entry is in no known state", repo)
		}
		if n.HeadCommit == nil {
			if n.State != stateQueued {
				return nil, incomplete("merge queue of %s: an entry in state %s has no merge commit", repo, entryStateLabel(n.State))
			}
			out = append(out, validEntry{builtEntry: builtEntry{pos: n.Position, pr: pr.Number, head: pr.HeadRefOid}})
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
		out = append(out, validEntry{builtEntry: builtEntry{pos: n.Position, pr: pr.Number, head: pr.HeadRefOid, base: n.BaseCommit.OID, candidate: hc.OID}, built: true})
	}
	return out, nil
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

// pullRequestQueueQuery reads one pull request with its queue entry. The pull request's node ID is what the queue
// mutations take.
const pullRequestQueueQuery = `query($o:String!,$n:String!,$num:Int!){repository(owner:$o,name:$n){databaseId defaultBranchRef{name} ` +
	`pullRequest(number:$num){id number state isDraft baseRefName headRefOid mergeQueueEntry{state headCommit{oid}}}}}`

// prQueue is a validated read of a pull request and its place in the queue.
type prQueue struct {
	nodeID        string
	state         string
	draft         bool
	base          string
	defaultBranch string
	head          string
	queued        bool
	built         bool
}

type prQueueData struct {
	Repository *struct {
		DatabaseID       int64 `json:"databaseId"`
		DefaultBranchRef *struct {
			Name string `json:"name"`
		} `json:"defaultBranchRef"`
		PullRequest *struct {
			ID          string `json:"id"`
			Number      int    `json:"number"`
			State       string `json:"state"`
			IsDraft     *bool  `json:"isDraft"`
			BaseRefName string `json:"baseRefName"`
			HeadRefOid  string `json:"headRefOid"`
			// MergeQueueEntry is raw so that a missing key (nil) is told from null: only an answer that shows the key
			// says whether the pull request is queued.
			MergeQueueEntry json.RawMessage `json:"mergeQueueEntry"`
		} `json:"pullRequest"`
	} `json:"repository"`
}

// pullRequestQueue reads a pull request's state, base, head and queue entry and the repository's default branch, all from one GraphQL
// snapshot (the REST read gives only the owner and name).
// An unknown pull request is ErrNotFound. Every field used is validated: GitHub's answer is untrusted (SEC-1).
func (c *Client) pullRequestQueue(ctx context.Context, repo forge.RepoID, number int) (prQueue, error) {
	r, err := c.GetRepo(ctx, repo)
	if err != nil {
		return prQueue{}, err
	}
	data, errs, resp, err := c.graphqlDo(ctx, pullRequestQueueQuery, map[string]any{"o": r.Owner, "n": r.Name, "num": number}) //nolint:bodyclose // graphqlDo has read the body and replaced it
	if err != nil {
		return prQueue{}, err
	}
	for _, e := range errs {
		if e.Type == gqlRateLimited {
			return prQueue{}, c.rateLimited("graphql", resp)
		}
	}
	var d prQueueData
	if len(data) > 0 {
		if uerr := json.Unmarshal(data, &d); uerr != nil {
			return prQueue{}, incomplete("pull request %s#%d: malformed answer", repo, number)
		}
	}
	if len(errs) > 0 {
		missing := len(errs) == 1 && errs[0].Type == gqlNotFound && len(errs[0].Path) == 2 &&
			errs[0].Path[0] == fieldRepository && errs[0].Path[1] == "pullRequest" &&
			d.Repository != nil && d.Repository.PullRequest == nil
		if missing && strconv.FormatInt(d.Repository.DatabaseID, 10) == string(repo) {
			return prQueue{}, fmt.Errorf("github: pull request %s#%d: %w", repo, number, forge.ErrNotFound)
		}
		return prQueue{}, fmt.Errorf("github: graphql: field error %q: %w", gqlTypeLabel(errs[0].Type), forge.ErrIncomplete)
	}
	if d.Repository == nil || strconv.FormatInt(d.Repository.DatabaseID, 10) != string(repo) {
		return prQueue{}, incomplete("pull request %s#%d: the answer is for another repository", repo, number)
	}
	p := d.Repository.PullRequest
	if p == nil {
		return prQueue{}, incomplete("pull request %s#%d: the pull request was not shown", repo, number)
	}
	if d.Repository.DefaultBranchRef == nil || d.Repository.DefaultBranchRef.Name == "" {
		return prQueue{}, incomplete("pull request %s#%d: the repository has no default branch", repo, number)
	}
	if p.Number != number || p.ID == "" || p.BaseRefName == "" || !fullSHA.MatchString(p.HeadRefOid) || p.IsDraft == nil || p.MergeQueueEntry == nil {
		return prQueue{}, incomplete("pull request %s#%d: malformed answer", repo, number)
	}
	switch p.State {
	case "OPEN", "CLOSED", "MERGED":
	default:
		return prQueue{}, incomplete("pull request %s#%d: malformed answer", repo, number)
	}
	out := prQueue{nodeID: p.ID, state: p.State, draft: *p.IsDraft, base: p.BaseRefName, defaultBranch: d.Repository.DefaultBranchRef.Name, head: p.HeadRefOid}
	if string(p.MergeQueueEntry) != jsonNull {
		var q struct {
			State      string  `json:"state"`
			HeadCommit *oidDTO `json:"headCommit"`
		}
		built, ok := false, json.Unmarshal(p.MergeQueueEntry, &q) == nil
		if ok {
			built, ok = queueEntryBuilt(q.State, q.HeadCommit)
		}
		if !ok {
			return prQueue{}, incomplete("pull request %s#%d: malformed queue entry", repo, number)
		}
		out.queued, out.built = true, built
	}
	return out, nil
}

// knownEntryState reports whether state is one of GitHub's MergeQueueEntryState values.
func knownEntryState(state string) bool {
	switch state {
	case "AWAITING_CHECKS", "LOCKED", "MERGEABLE", stateQueued, "UNMERGEABLE":
		return true
	}
	return false
}

// entryStateLabel names a state for an error text: a known state as is and anything else as "other", so the forge's
// own string never reaches an error (SEC-1).
func entryStateLabel(state string) string {
	if knownEntryState(state) {
		return state
	}
	return "other"
}

// queueEntryBuilt applies the one rule for an entry's state: a merge commit with a full SHA and a known state is a
// built entry, no merge commit with the state QUEUED is a waiting one, and anything else is not ok.
func queueEntryBuilt(state string, hc *oidDTO) (built, ok bool) {
	switch {
	case hc != nil && fullSHA.MatchString(hc.OID):
		return true, knownEntryState(state)
	case hc == nil && state == stateQueued:
		return false, true
	}
	return false, false
}
