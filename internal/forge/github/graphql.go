// Copyright 2026 The Lightsout Authors
// SPDX-License-Identifier: Apache-2.0

package github

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/url"
	"strconv"
	"strings"

	gh "github.com/google/go-github/v93/github"

	"github.com/elliott-davis/lightsout/internal/forge"
)

// GitHub's REST API has no edit timestamp for issue bodies, comments or review bodies (it has updated_at, which
// reactions and other changes can also move, and reviews have none). The GraphQL Comment interface has
// lastEditedAt, which is null exactly when the content was never edited, so edit state comes from there, in one
// batched query per 100 nodes. A node the query does not return, or a lastEditedAt it does not state, is
// EditUnknown and never Original (SEC-10).
const (
	nodesQuery = `query($ids:[ID!]!){nodes(ids:$ids){__typename id ... on Comment{lastEditedAt} ` +
		`... on PullRequest{number repository{databaseId}} ... on Issue{number repository{databaseId} timelineItems(last:1,itemTypes:[TRANSFERRED_EVENT]){nodes{... on TransferredEvent{fromRepository{databaseId}}}}}}}`
	nodeBatch = 100
)

// nodeMeta is what the nodes query returns for one object.
type nodeMeta struct {
	Typename     string          `json:"__typename"`
	ID           string          `json:"id"`
	LastEditedAt json.RawMessage `json:"lastEditedAt"`
	Number       int             `json:"number"`
	Repository   *struct {
		DatabaseID int64 `json:"databaseId"`
	} `json:"repository"`
	TimelineItems *struct {
		Nodes []struct {
			FromRepository *struct {
				DatabaseID int64 `json:"databaseId"`
			} `json:"fromRepository"`
		} `json:"nodes"`
	} `json:"timelineItems"`
}

// edit maps lastEditedAt: absent is unknown, null is original and a timestamp is edited.
func (m *nodeMeta) edit() forge.EditState {
	if m == nil || m.LastEditedAt == nil {
		return forge.EditUnknown
	}
	switch s := string(bytes.TrimSpace(m.LastEditedAt)); s {
	case jsonNull:
		return forge.EditOriginal
	case "", `""`:
		return forge.EditUnknown
	}
	return forge.EditEdited
}

// transferredFrom is the repo an issue was last transferred from. A transfer from a repository the token cannot
// see yields "0": it is set, so the issue still reads as transferred (SEC-10: a transfer needs a fresh binding).
func (m *nodeMeta) transferredFrom() forge.RepoID {
	if m == nil || m.TimelineItems == nil || len(m.TimelineItems.Nodes) == 0 {
		return ""
	}
	if from := m.TimelineItems.Nodes[0].FromRepository; from != nil && from.DatabaseID > 0 {
		return forge.RepoID(strconv.FormatInt(from.DatabaseID, 10))
	}
	return "0"
}

type graphqlResponse struct {
	Data struct {
		Nodes []*nodeMeta `json:"nodes"`
	} `json:"data"`
	Errors []struct {
		Type    string `json:"type"`
		Message string `json:"message"`
		Path    []any  `json:"path"`
	} `json:"errors"`
}

// nodeMetas reads the nodes by ID. The result holds an entry for each node the answer returned. A missing node
// (deleted or invisible) has no entry.
func (c *Client) nodeMetas(ctx context.Context, ids []string) (map[string]*nodeMeta, error) {
	out := make(map[string]*nodeMeta, len(ids))
	for start := 0; start < len(ids); start += nodeBatch {
		batch := ids[start:min(start+nodeBatch, len(ids))]
		body, err := json.Marshal(map[string]any{gqlQueryKey: nodesQuery, gqlVariablesKey: map[string]any{"ids": batch}})
		if err != nil {
			return nil, fmt.Errorf("github: graphql: %w", err)
		}
		req, err := http.NewRequestWithContext(ctx, http.MethodPost, c.graphqlURL, bytes.NewReader(body))
		if err != nil {
			return nil, fmt.Errorf("github: graphql: %w", err)
		}
		req.Header.Set("Content-Type", "application/json")
		req.Header.Set("User-Agent", userAgent)
		resp, err := c.http.Do(req)
		if err != nil {
			return nil, fmt.Errorf("github: graphql: %w", urlErr(err))
		}
		data, err := io.ReadAll(io.LimitReader(resp.Body, 16<<20))
		_ = resp.Body.Close()
		if err != nil {
			return nil, fmt.Errorf("github: graphql: read answer: %w", err)
		}
		resp.Body = io.NopCloser(bytes.NewReader(data))
		if err := gh.CheckResponse(resp); err != nil {
			return nil, c.mapError("graphql", err)
		}
		var gr graphqlResponse
		if err := json.Unmarshal(data, &gr); err != nil {
			return nil, fmt.Errorf("github: graphql: malformed answer: %w", forge.ErrIncomplete)
		}
		if err := c.checkGraphQLErrors(&gr, resp); err != nil {
			return nil, err
		}
		if len(gr.Data.Nodes) != len(batch) {
			return nil, fmt.Errorf("github: graphql: %d nodes for %d IDs: %w", len(gr.Data.Nodes), len(batch), forge.ErrIncomplete)
		}
		asked := make(map[string]bool, len(batch))
		for _, id := range batch {
			asked[id] = true
		}
		for _, n := range gr.Data.Nodes {
			if n != nil && asked[n.ID] { // a node is trusted only under the ID that was asked for
				out[n.ID] = n
			}
		}
	}
	return out, nil
}

// urlErr drops the request URL from a transport error, which could carry a path an attacker chose.
func urlErr(err error) error {
	if ue, ok := errors.AsType[*url.Error](err); ok {
		return ue.Err
	}
	return err
}

// checkGraphQLErrors turns the errors of an answer into a failure. A rate limit is a RateLimitError. A field error
// leaves its field null, which would read as "never edited" and "never transferred", so it fails the whole batch.
// The only error tolerated is NOT_FOUND for a whole node: its path is exactly ["nodes", i] with i in range and the
// answer holds null at nodes[i], a deleted or invisible object.
func (c *Client) checkGraphQLErrors(gr *graphqlResponse, resp *http.Response) error {
	for _, e := range gr.Errors {
		if e.Type == gqlRateLimited {
			return c.rateLimited("graphql", resp)
		}
	}
	for _, e := range gr.Errors {
		if e.Type != gqlNotFound || !wholeNodeMissing(e.Path, gr.Data.Nodes) {
			return fmt.Errorf("github: graphql: field error %q (%s): %w", gqlTypeLabel(e.Type), pathLabel(e.Path), forge.ErrIncomplete)
		}
	}
	return nil
}

func wholeNodeMissing(path []any, nodes []*nodeMeta) bool {
	if len(path) != 2 || path[0] != "nodes" {
		return false
	}
	idx, ok := path[1].(float64)
	i := int(idx)
	return ok && float64(i) == idx && i >= 0 && i < len(nodes) && nodes[i] == nil
}

// pathLabel renders an error path without forge text: numbers as numbers, the field names this package queries as
// themselves and every other element as "?" (SEC-1).
func pathLabel(p []any) string {
	const maxElems = 8
	parts := make([]string, 0, min(len(p), maxElems))
	for i, v := range p {
		if i == maxElems {
			parts = append(parts, "...")
			break
		}
		switch x := v.(type) {
		case float64:
			if x >= 0 && x < 1e6 && x == float64(int(x)) {
				parts = append(parts, strconv.Itoa(int(x)))
				continue
			}
			parts = append(parts, "?")
		case string:
			if knownPathField(x) {
				parts = append(parts, x)
			} else {
				parts = append(parts, "?")
			}
		default:
			parts = append(parts, "?")
		}
	}
	return strings.Join(parts, ".")
}

// knownPathField reports whether name is a field this package's queries select at the top of an answer.
func knownPathField(name string) bool {
	return name == "nodes"
}
