// Copyright 2026 The Lightsout Authors
// SPDX-License-Identifier: Apache-2.0

package github

import (
	"bytes"
	"context"
	"crypto/sha256"
	"encoding/hex"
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
// batched query per nodeBatch nodes. A node the query does not return, or a lastEditedAt it does not state, is
// EditUnknown and never Original (SEC-10).

// Names this package selects or compares in GraphQL answers.
const (
	typenameIssue   = "Issue"
	fieldRepository = "repository"
)

const (
	// editsFirst and editsLast are the first and the last user content edit of a body, and issueRenames and prRenames the
	// last rename of a title: with the text itself, they are the evidence behind a ContentVersion. The two renames differ
	// in their alias only, because one response name must have one shape across the types of an answer.
	editsSel = `editsFirst: userContentEdits(first:1){totalCount nodes{id}} editsLast: userContentEdits(last:1){nodes{id}}`
	// The nodes query selects the transfer history with an unaliased timelineItems, which only an Issue has.
	nodesQuery = `query($ids:[ID!]!){nodes(ids:$ids){__typename id ... on Comment{lastEditedAt body updatedAt ` + editsSel + `} ` +
		`... on PullRequest{number repository{databaseId} title body updatedAt lastEditedAt ` + editsSel +
		` prRenames: timelineItems(last:1,itemTypes:[RENAMED_TITLE_EVENT]){nodes{... on RenamedTitleEvent{id}}}} ` +
		`... on Issue{number repository{databaseId} title body updatedAt lastEditedAt ` + editsSel +
		` issueRenames: timelineItems(last:1,itemTypes:[RENAMED_TITLE_EVENT]){nodes{... on RenamedTitleEvent{id}}}` +
		` timelineItems(last:1,itemTypes:[TRANSFERRED_EVENT]){nodes{... on TransferredEvent{fromRepository{databaseId}}}}}}}`
	// nodeBatch is the number of nodes one query asks for. Every node carries its body. GitHub bounds a body at 65536
	// characters, which is up to 256 KiB as raw UTF-8, or 384 KiB if control characters are escaped as \u00XX in the JSON.
	// 40 such bodies come to about 15 MiB, under the 16 MiB cap; an answer over the cap is ErrIncomplete.
	nodeBatch = 40
	// graphqlMaxAnswer caps what is read of a GraphQL answer.
	graphqlMaxAnswer = 16 << 20
)

// nodeMeta is what the nodes query returns for one object.
type nodeMeta struct {
	Typename     string          `json:"__typename"`
	ID           string          `json:"id"`
	LastEditedAt json.RawMessage `json:"lastEditedAt"`
	Title        string          `json:"title"`
	Body         *string         `json:"body"`
	EditsFirst   *editsConn      `json:"editsFirst"`
	EditsLast    *editsConn      `json:"editsLast"`
	IssueRenames *renamesConn    `json:"issueRenames"`
	PRRenames    *renamesConn    `json:"prRenames"`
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

// editsConn is a connection of user content edits: the first answer states the total, the last only its node.
type editsConn struct {
	TotalCount *int      `json:"totalCount"`
	Nodes      []*idNode `json:"nodes"`
}

// idNode is a node of which only the ID is asked for.
type idNode struct {
	ID string `json:"id"`
}

// renamesConn is the last title rename of an issue or a pull request.
type renamesConn struct {
	Nodes []*idNode `json:"nodes"`
}

// contentVersion is the evidence behind forge.Issue.ContentVersion, joined to the REST answer's title and body. It is
// "gh1;<sha256 of title NUL body>;<edit count>;<first edit ID>;<last edit ID>;<lastEditedAt>;<last rename ID>". The
// text is in it because a revision that is deleted brings the count and the IDs back to earlier values; the last edit
// time and the hash tell it apart. Edits first and last, and the count, tell a revert from the original. It is empty
// (no evidence) whenever the evidence is missing or the two answers disagree, which is a read that was not atomic: the
// REST text is the text this version describes, and GraphQL must have seen exactly that text.
func (m *nodeMeta) contentVersion(restTitle, restBody string) string {
	var renames *renamesConn
	switch {
	case m == nil:
		return ""
	case m.Typename == "PullRequest":
		renames = m.PRRenames
	case m.Typename == typenameIssue:
		renames = m.IssueRenames
	}
	if renames == nil || m.Title != restTitle {
		return ""
	}
	return m.version(restTitle, restBody, renames)
}

// commentVersion is [nodeMeta.contentVersion] for a comment, which has no title and no rename.
func (m *nodeMeta) commentVersion(restBody string) string {
	if m == nil {
		return ""
	}
	return m.version("", restBody, nil)
}

func (m *nodeMeta) version(title, restBody string, renames *renamesConn) string {
	if m.EditsFirst == nil || m.EditsLast == nil || m.LastEditedAt == nil {
		return ""
	}
	count := m.EditsFirst.TotalCount
	if count == nil || *count < 0 {
		return ""
	}
	body := ""
	if m.Body != nil {
		body = *m.Body
	}
	if body != restBody {
		return ""
	}
	var first, last string
	if *count > 0 {
		var ok bool
		if first, ok = onlyID(m.EditsFirst.Nodes); !ok {
			return ""
		}
		if last, ok = onlyID(m.EditsLast.Nodes); !ok {
			return ""
		}
	} else if len(m.EditsFirst.Nodes) != 0 || len(m.EditsLast.Nodes) != 0 {
		return ""
	}
	rename := ""
	if renames != nil && len(renames.Nodes) > 0 {
		var ok bool
		if rename, ok = onlyID(renames.Nodes); !ok {
			return ""
		}
	}
	sum := sha256.Sum256([]byte(title + "\x00" + body))
	return "gh1;" + hex.EncodeToString(sum[:]) + ";" + strconv.Itoa(*count) + ";" + first + ";" + last + ";" +
		string(bytes.TrimSpace(m.LastEditedAt)) + ";" + rename
}

// onlyID returns the ID of the one node of a connection read with first:1 or last:1, and false for any other shape.
func onlyID(nodes []*idNode) (string, bool) {
	if len(nodes) != 1 || nodes[0] == nil || nodes[0].ID == "" {
		return "", false
	}
	return nodes[0].ID, true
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
		data, hdr, err := c.postGraphQL(ctx, nodesQuery, map[string]any{"ids": batch})
		if err != nil {
			return nil, err
		}
		var gr graphqlResponse
		if err := json.Unmarshal(data, &gr); err != nil {
			return nil, fmt.Errorf("github: graphql: malformed answer: %w", forge.ErrIncomplete)
		}
		if err := c.checkGraphQLErrors(&gr, hdr); err != nil {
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

// postGraphQL sends one query and returns the raw answer, which is read to the 16 MiB cap, with its headers. An answer
// over the cap, a transport failure and a non-2xx status are errors.
func (c *Client) postGraphQL(ctx context.Context, query string, vars map[string]any) ([]byte, http.Header, error) {
	body, err := json.Marshal(map[string]any{gqlQueryKey: query, gqlVariablesKey: vars})
	if err != nil {
		return nil, nil, fmt.Errorf("github: graphql: %w", err)
	}
	req, err := http.NewRequestWithContext(ctx, http.MethodPost, c.graphqlURL, bytes.NewReader(body))
	if err != nil {
		return nil, nil, fmt.Errorf("github: graphql: %w", err)
	}
	req.Header.Set("Content-Type", "application/json")
	req.Header.Set("User-Agent", userAgent)
	resp, err := c.http.Do(req)
	if err != nil {
		return nil, nil, fmt.Errorf("github: graphql: %w", urlErr(err))
	}
	data, err := io.ReadAll(io.LimitReader(resp.Body, graphqlMaxAnswer+1))
	_ = resp.Body.Close()
	if err != nil {
		return nil, nil, fmt.Errorf("github: graphql: read answer: %w", err)
	}
	if len(data) > graphqlMaxAnswer {
		return nil, nil, fmt.Errorf("github: graphql: answer over %d bytes: %w", graphqlMaxAnswer, forge.ErrIncomplete)
	}
	resp.Body = io.NopCloser(bytes.NewReader(data))
	if err := gh.CheckResponse(resp); err != nil {
		return nil, nil, c.mapError("graphql", err)
	}
	return data, resp.Header, nil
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
func (c *Client) checkGraphQLErrors(gr *graphqlResponse, hdr http.Header) error {
	for _, e := range gr.Errors {
		if e.Type == gqlRateLimited {
			return c.rateLimited("graphql", &http.Response{Header: hdr})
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
