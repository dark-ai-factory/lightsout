// Copyright 2026 The Lightsout Authors
// SPDX-License-Identifier: Apache-2.0

package github

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"net/url"
	"slices"
	"strconv"
	"strings"
	"unicode/utf8"

	"github.com/elliott-davis/lightsout/internal/forge"
)

// issueTypesQuery reads the issue types a repository offers. totalCount is compared with the nodes returned, because a
// repository with more than 100 types would otherwise read as one without the type asked for.
const issueTypesQuery = `query($owner:String!,$name:String!){repository(owner:$owner,name:$name){databaseId ` +
	`issueTypes(first:100){totalCount nodes{name isEnabled}}}}`

// The three types the factory sets on an idea, and the only types ClearIssueType and the label fallback touch.
var classifications = [...]string{"feature", "task", "bug"}

func isClassification(name string) bool {
	return slices.ContainsFunc(classifications[:], func(c string) bool { return strings.EqualFold(c, name) })
}

// isClassLabel reports whether a label is "type:feature", "type:task" or "type:bug", in any case.
func isClassLabel(l string) bool {
	rest, ok := strings.CutPrefix(strings.ToLower(l), typeLabelPrefix)
	return ok && isClassification(rest)
}

const typeLabelPrefix = "type:"

// validateType checks a type name that is sent as a label or as a native type name.
func validateType(t forge.IssueType) error {
	if t == "" || !validLabel(typeLabelPrefix+string(t)) {
		return fmt.Errorf("issue type of %d characters: %w", utf8.RuneCountInString(string(t)), forge.ErrInvalid)
	}
	return nil
}

func checkBody(body string) error {
	if !utf8.ValidString(body) {
		return fmt.Errorf("issue body is not valid UTF-8: %w", forge.ErrInvalid)
	}
	if len(body) > forge.MaxIssueBodyBytes {
		return fmt.Errorf("issue body of %d bytes, want at most %d: %w", len(body), forge.MaxIssueBodyBytes, forge.ErrTooLarge)
	}
	if hasMarkerText(body) {
		return fmt.Errorf("issue body contains text that looks like an issue key marker: %w", forge.ErrInvalid)
	}
	return nil
}

func validateKey(key string) error {
	if !forge.ValidIssueKey(key) {
		return fmt.Errorf("issue key of %d bytes: %w", len(key), forge.ErrInvalid)
	}
	return nil
}

// validateNew checks everything CreateIssue is given before any request is made (SEC-1).
func validateNew(in forge.NewIssue, key string) error {
	if err := validateKey(key); err != nil {
		return err
	}
	if n := utf8.RuneCountInString(in.Title); n < 1 || n > forge.MaxIssueTitleRunes || !utf8.ValidString(in.Title) {
		return fmt.Errorf("issue title of %d runes, want 1 to %d: %w", n, forge.MaxIssueTitleRunes, forge.ErrInvalid)
	}
	if err := checkBody(in.Body); err != nil {
		return err
	}
	for _, l := range in.Labels {
		if !validLabel(l) {
			return fmt.Errorf("label of %d characters: %w", utf8.RuneCountInString(l), forge.ErrInvalid)
		}
	}
	if in.Type != "" {
		if err := validateType(in.Type); err != nil {
			return err
		}
	}
	if in.Parent < 0 {
		return fmt.Errorf("parent issue %d: %w", in.Parent, forge.ErrInvalid)
	}
	return nil
}

// getIssueDTO reads one issue or pull request over REST. The answer must be the issue asked for.
func (c *Client) getIssueDTO(ctx context.Context, repo forge.RepoID, number int) (issueDTO, string, error) {
	path, err := issueNumberPath(repo, number)
	if err != nil {
		return issueDTO{}, "", err
	}
	var d issueDTO
	if _, err = c.get(ctx, "get issue", path, nil, &d); err != nil {
		return issueDTO{}, "", err
	}
	if d.Number != number || d.NodeID == "" {
		return issueDTO{}, "", fmt.Errorf("github: get issue %d: malformed answer: %w", number, forge.ErrIncomplete)
	}
	return d, path, nil
}

// patchIssue changes an issue and returns the answer, which must be the same issue.
func (c *Client) patchIssue(ctx context.Context, op, path string, body any, want *issueDTO) (issueDTO, error) {
	var d issueDTO
	if err := c.send(ctx, op, http.MethodPatch, path, body, &d); err != nil {
		return issueDTO{}, err
	}
	if d.Number != want.Number || d.NodeID != want.NodeID {
		return issueDTO{}, fmt.Errorf("github: %s: the answer is another issue: %w", op, forge.ErrIncomplete)
	}
	return d, nil
}

func (d *issueDTO) authoredBy(botID string) bool {
	return d.User != nil && strconv.FormatInt(d.User.ID, 10) == botID
}

func (d *issueDTO) labelNames() []string {
	names := make([]string, len(d.Labels))
	for i, l := range d.Labels {
		names[i] = l.Name
	}
	return names
}

// botCheck is the positive control of the key lookup: the creator filter is by login, and an unknown login makes
// GitHub list nothing, which would read as "no issue has the key". So the login is first shown to be the bot account
// with the configured numeric ID. It runs once per lookup and its answer is not cached.
func (c *Client) botCheck(ctx context.Context) error {
	login := c.cfg.Factory.BotLogin
	path, err := esc("users", login)
	if err != nil {
		return fmt.Errorf("bot login: %w", forge.ErrInvalid)
	}
	var u userDTO
	if _, err = c.get(ctx, "check bot account", path, nil, &u); err != nil {
		if isNotFound(err) {
			return fmt.Errorf("github: check bot account: the configured bot login is unknown: %w", forge.ErrIncomplete)
		}
		return err
	}
	if strconv.FormatInt(u.ID, 10) != c.cfg.Factory.BotID || u.Type != typeBot || !asciiFold(u.Login, login) {
		return fmt.Errorf("github: check bot account: the configured bot login is not the factory's bot: %w", forge.ErrIncomplete)
	}
	return nil
}

// findByKey lists the issues the bot created in repo, newest first, and returns the one that carries the key. A
// listing that cannot be read to its end, including one cut off at MaxPages, is an error and never "absent". Newest
// first so that a deletion during the scan cannot make it skip a recent create (#28): offset pages shift toward the
// front, and the issues that matter most are on the first page.
func (c *Client) findByKey(ctx context.Context, repo forge.RepoID, key string) (*issueDTO, error) {
	rp, err := repoPath(repo)
	if err != nil {
		return nil, err
	}
	if berr := c.botCheck(ctx); berr != nil {
		return nil, berr
	}
	// Only a create or delete on the first or last page fails the re-read: a label, comment or close on a listed issue
	// is not a change in which issues are listed (INTG-1).
	ds, err := listArraySame(ctx, c, "find issue by key", rp+"/issues", url.Values{
		"creator": {c.cfg.Factory.BotLogin}, "state": {stateAll}, "sort": {"created"}, "direction": {"desc"},
	}, sameIssueIdentities)
	if err != nil {
		return nil, err
	}
	var found []*issueDTO
	for i := range ds {
		d := &ds[i]
		if d.PullRequest != nil || !d.authoredBy(c.cfg.Factory.BotID) {
			continue
		}
		if _, r, k, ok := parseMarker(d.rawBody()); ok && r == repo && k == key {
			found = append(found, d)
		}
	}
	// A create between the pages can list one issue twice (it shifts the offsets), and the two page reads of the
	// first and last page agree anyway: one node is one issue, so it counts once.
	seen := make(map[string]bool, len(found))
	found = slices.DeleteFunc(found, func(d *issueDTO) bool {
		dup := seen[d.NodeID]
		seen[d.NodeID] = true
		return dup
	})
	found, err = c.unedited(ctx, found)
	if err != nil {
		return nil, err
	}
	switch len(found) {
	case 0:
		return nil, nil //nolint:nilnil // no match is a normal answer, reported as "absent" by the callers
	case 1:
		return found[0], nil
	}
	numbers := make([]string, len(found))
	for i, d := range found {
		numbers[i] = strconv.Itoa(d.Number)
	}
	return nil, fmt.Errorf("github: find issue by key: issues %s carry the same key: %w", strings.Join(numbers, ", "), forge.ErrConflict)
}

// sameIssueIdentities compares two reads of a page by (ID, NodeID, Number), in order.
func sameIssueIdentities(a, b []issueDTO) bool {
	return slices.EqualFunc(a, b, func(x, y issueDTO) bool {
		return x.ID == y.ID && x.NodeID == y.NodeID && x.Number == y.Number
	})
}

// unedited keeps the candidates whose body was never edited: lastEditedAt is null and the edit count is 0. A body edited
// after creation, by anyone, does not answer for its key, so a person or a stale writer cannot redirect a key to text of
// their choosing (SEC-10, SEC-11). Evidence that is missing, unknown or contradictory for a candidate is ErrIncomplete,
// never "edited" and never "original".
func (c *Client) unedited(ctx context.Context, found []*issueDTO) ([]*issueDTO, error) {
	if len(found) == 0 {
		return nil, nil
	}
	ids := make([]string, len(found))
	for i, d := range found {
		ids[i] = d.NodeID
	}
	metas, err := c.nodeMetas(ctx, ids)
	if err != nil {
		return nil, err
	}
	var keep []*issueDTO
	for _, d := range found {
		m := metas[d.NodeID]
		if m == nil || m.Number != d.Number {
			return nil, fmt.Errorf("github: find issue by key: no edit state for issue %d: %w", d.Number, forge.ErrIncomplete)
		}
		original, err := originalBody(m, d.Number)
		if err != nil {
			return nil, fmt.Errorf("github: find issue by key: %w", err)
		}
		if original {
			keep = append(keep, d)
		}
	}
	return keep, nil
}

// originalBody is the edit predicate shared by the listing and the verified read. It reports true when the body was
// never edited, false when it was (lastEditedAt set), and ErrIncomplete when the evidence is missing, unknown or
// contradicts itself (lastEditedAt null with a positive edit count).
func originalBody(m *nodeMeta, number int) (bool, error) {
	switch m.edit() {
	case forge.EditUnknown:
		return false, fmt.Errorf("unknown edit state for issue %d: %w", number, forge.ErrIncomplete)
	case forge.EditEdited:
		return false, nil
	case forge.EditOriginal:
	}
	if m.EditsFirst == nil || m.EditsFirst.TotalCount == nil || *m.EditsFirst.TotalCount < 0 {
		return false, fmt.Errorf("no edit count for issue %d: %w", number, forge.ErrIncomplete)
	}
	if *m.EditsFirst.TotalCount > 0 {
		return false, fmt.Errorf("contradictory edit evidence for issue %d: %w", number, forge.ErrIncomplete)
	}
	return true, nil
}

// readJoined reads the full issue (REST joined to GraphQL) and requires that this one read is the keyed issue: the node
// ID of the listing, the bot as author, an issue and not a PR, a body never edited, and a marker for this repo and key.
// The listing and its edit check were made earlier, so a body edit in between is caught here. Any failure is
// ErrIncomplete with the issue number and no issue text, and the caller never creates after it (SEC-10, SEC-11).
func (c *Client) readJoined(ctx context.Context, repo forge.RepoID, d *issueDTO, key string) (forge.Issue, error) {
	rd, meta, issue, err := c.getJoined(ctx, repo, d.Number)
	if err != nil {
		return forge.Issue{}, err
	}
	refuse := func(why string) (forge.Issue, error) {
		return forge.Issue{}, fmt.Errorf("github: issue %d: %s: %w", d.Number, why, forge.ErrIncomplete)
	}
	if rd.NodeID != d.NodeID {
		return refuse("read back another issue")
	}
	if !rd.authoredBy(c.cfg.Factory.BotID) || rd.PullRequest != nil {
		return refuse("not an issue the bot created")
	}
	original, err := originalBody(meta, d.Number)
	if err != nil || !original {
		return refuse("its body was edited or its edit state is not known")
	}
	if _, r, k, ok := parseMarker(rd.rawBody()); !ok || r != repo || k != key {
		return refuse("its marker is not the key")
	}
	return issue, nil
}

// FindIssueByKey implements [forge.IssueLocator]. Only issues the bot account created count, by numeric ID, and only
// those whose marker was minted for this repo. See [forge.IssueLocator] for what absence means.
func (c *Client) FindIssueByKey(ctx context.Context, repo forge.RepoID, key string) (forge.Issue, bool, error) {
	if err := c.requireFactory(); err != nil {
		return forge.Issue{}, false, err
	}
	if err := c.requireIssueKeys(); err != nil {
		return forge.Issue{}, false, err
	}
	if err := validateKey(key); err != nil {
		return forge.Issue{}, false, err
	}
	d, err := c.findByKey(ctx, repo, key)
	if err != nil || d == nil {
		return forge.Issue{}, false, err
	}
	issue, err := c.readJoined(ctx, repo, d, key)
	if err != nil {
		return forge.Issue{}, false, err
	}
	return issue, true, nil
}

// typeAnswer is the answer to [issueTypesQuery].
type typeAnswer struct {
	Data struct {
		Repository *struct {
			DatabaseID int64 `json:"databaseId"`
			IssueTypes *struct {
				TotalCount *int `json:"totalCount"`
				Nodes      []*struct {
					Name      string `json:"name"`
					IsEnabled bool   `json:"isEnabled"`
				} `json:"nodes"`
			} `json:"issueTypes"`
		} `json:"repository"`
	} `json:"data"`
	Errors []struct {
		Type       string `json:"type"`
		Path       []any  `json:"path"`
		Extensions struct {
			Code      string `json:"code"`
			TypeName  string `json:"typeName"`
			FieldName string `json:"fieldName"`
		} `json:"extensions"`
	} `json:"errors"`
}

// noIssueTypesField reports whether the answer says only that Repository has no issueTypes field, which is how a server
// older than issue types (GHES) answers. Every other error shape is not that.
func (a *typeAnswer) noIssueTypesField() bool {
	if a.Data.Repository != nil || len(a.Errors) == 0 {
		return false
	}
	for _, e := range a.Errors {
		x := e.Extensions
		if x.Code != "undefinedField" || x.TypeName != "Repository" || x.FieldName != "issueTypes" {
			return false
		}
	}
	return true
}

// resolveType finds out whether repo offers an enabled native issue type named t, and its exact name. A repository
// that does not offer issue types, or not that one, is "unsupported". A read that fails, or whose answer is not
// complete, is an error and never "unsupported": a transient failure must not turn a native type into a label.
func (c *Client) resolveType(ctx context.Context, repo forge.RepoID, t forge.IssueType) (name string, supported bool, err error) {
	r, err := c.GetRepo(ctx, repo)
	if err != nil {
		return "", false, err
	}
	data, hdr, err := c.postGraphQL(ctx, issueTypesQuery, map[string]any{"owner": r.Owner, "name": r.Name})
	if err != nil {
		return "", false, err
	}
	var ans typeAnswer
	if err = json.Unmarshal(data, &ans); err != nil {
		return "", false, fmt.Errorf("github: issue types: malformed answer: %w", forge.ErrIncomplete)
	}
	for _, e := range ans.Errors {
		if e.Type == gqlRateLimited {
			return "", false, c.rateLimited("issue types", &http.Response{Header: hdr})
		}
	}
	if ans.noIssueTypesField() {
		return "", false, nil
	}
	if len(ans.Errors) > 0 {
		e := ans.Errors[0]
		if ans.Data.Repository == nil && len(ans.Errors) == 1 && e.Type == gqlNotFound && len(e.Path) == 1 && e.Path[0] == fieldRepository {
			return "", false, fmt.Errorf("github: issue types: repository %s: %w", repo, forge.ErrNotFound)
		}
		return "", false, fmt.Errorf("github: issue types: field error %q (%s): %w", gqlTypeLabel(e.Type), pathLabel(e.Path), forge.ErrIncomplete)
	}
	repoAns := ans.Data.Repository
	switch {
	case repoAns == nil:
		return "", false, fmt.Errorf("github: issue types: repository %s: %w", repo, forge.ErrNotFound)
	case strconv.FormatInt(repoAns.DatabaseID, 10) != string(repo):
		return "", false, fmt.Errorf("github: issue types: the answer is for another repository: %w", forge.ErrIncomplete)
	case repoAns.IssueTypes == nil:
		return "", false, nil
	case repoAns.IssueTypes.TotalCount == nil || *repoAns.IssueTypes.TotalCount < 0:
		return "", false, fmt.Errorf("github: issue types: no total count: %w", forge.ErrIncomplete)
	case *repoAns.IssueTypes.TotalCount == 0:
		return "", false, nil
	case *repoAns.IssueTypes.TotalCount > len(repoAns.IssueTypes.Nodes):
		return "", false, fmt.Errorf("github: issue types: %d types, %d returned: %w", *repoAns.IssueTypes.TotalCount, len(repoAns.IssueTypes.Nodes), forge.ErrIncomplete)
	}
	for _, n := range repoAns.IssueTypes.Nodes {
		if n != nil && n.IsEnabled && strings.EqualFold(n.Name, string(t)) {
			return n.Name, true, nil
		}
	}
	return "", false, nil
}

// removeClassLabels removes each of labels that is type:feature, type:task or type:bug in any case, except
// "type:<keep>". It removes by the label's exact current name.
func (c *Client) removeClassLabels(ctx context.Context, repo forge.RepoID, number int, labels []string, keep string) error {
	for _, l := range labels {
		if !isClassLabel(l) || (keep != "" && strings.EqualFold(l, typeLabelPrefix+keep)) {
			continue
		}
		if err := c.RemoveLabel(ctx, repo, number, l); err != nil {
			return err
		}
	}
	return nil
}

// typeBody is the body of a PATCH that sets or clears the native type. Type is never omitted: nil is an explicit null.
type typeBody struct {
	Type *string `json:"type"`
}

type createBody struct {
	Title  string   `json:"title"`
	Body   string   `json:"body"`
	Labels []string `json:"labels,omitempty"`
	Type   string   `json:"type,omitempty"`
}

// CreateIssue implements [forge.IssueWriter]. The key is looked up first (see [Client.FindIssueByKey]), and an error
// of the lookup is returned with no issue created: an unknown is never taken for "absent". An issue that exists is
// returned as it is, linked to Parent if asked. A new issue carries the key as a marker at the end of its body.
func (c *Client) CreateIssue(ctx context.Context, in forge.NewIssue, key string) (forge.Issue, error) {
	if err := c.requireFactory(); err != nil {
		return forge.Issue{}, err
	}
	if err := c.requireIssueKeys(); err != nil {
		return forge.Issue{}, err
	}
	if err := validateNew(in, key); err != nil {
		return forge.Issue{}, err
	}
	rp, err := repoPath(in.Repo)
	if err != nil {
		return forge.Issue{}, err
	}
	found, err := c.findByKey(ctx, in.Repo, key)
	if err != nil {
		return forge.Issue{}, err
	}
	if found != nil {
		iss, verr := c.readJoined(ctx, in.Repo, found, key)
		if verr != nil {
			return forge.Issue{}, verr
		}
		if in.Parent == 0 {
			return iss, nil
		}
		if lerr := c.AddSubIssue(ctx, in.Repo, in.Parent, found.Number); lerr != nil {
			return forge.Issue{}, lerr
		}
		return c.readJoined(ctx, in.Repo, found, key)
	}
	d, err := c.createNew(ctx, in, rp, key)
	if err != nil {
		return forge.Issue{}, err
	}
	if in.Parent != 0 {
		if lerr := c.AddSubIssue(ctx, in.Repo, in.Parent, d.Number); lerr != nil {
			return forge.Issue{}, lerr
		}
	}
	return c.readJoined(ctx, in.Repo, d, key)
}

// createNew sends the create, checks the answer and repairs what GitHub dropped. The type is resolved before the POST, so a
// failure to read the repo's types sends nothing.
func (c *Client) createNew(ctx context.Context, in forge.NewIssue, rp, key string) (*issueDTO, error) {
	var typeName string
	supported := false
	if in.Type != "" {
		var err error
		if typeName, supported, err = c.resolveType(ctx, in.Repo, in.Type); err != nil {
			return nil, err
		}
	}
	wantBody := in.Body + footer(in.Repo, key)
	req := createBody{Title: in.Title, Body: wantBody, Labels: slices.Clone(in.Labels)}
	switch {
	case supported:
		req.Type = typeName
	case in.Type != "" && !slices.ContainsFunc(req.Labels, func(l string) bool { return strings.EqualFold(l, typeLabelPrefix+string(in.Type)) }):
		req.Labels = append(req.Labels, typeLabelPrefix+string(in.Type))
	}
	var d issueDTO
	if err := c.send(ctx, "create issue", http.MethodPost, rp+"/issues", req, &d); err != nil {
		return nil, err
	}
	if err := c.verifyCreated(&d, in.Title, wantBody); err != nil {
		return nil, err
	}
	if err := c.repairCreated(ctx, in, rp, &d, typeName, supported); err != nil {
		return nil, err
	}
	return &d, nil
}

// verifyCreated checks the answer to a create against what was sent: the issue must be the bot's own, with the title and
// the body that were sent.
func (c *Client) verifyCreated(d *issueDTO, title, body string) error {
	f := c.cfg.Factory
	switch {
	case d.ID <= 0 || d.Number <= 0 || d.NodeID == "" || d.PullRequest != nil:
		return fmt.Errorf("github: create issue: malformed answer: %w", forge.ErrIncomplete)
	case !d.authoredBy(f.BotID) || !asciiFold(d.User.Login, f.BotLogin):
		return fmt.Errorf("github: create issue: the issue was not authored by the factory bot: %w", forge.ErrIncomplete)
	case d.Title != title || d.rawBody() != body:
		return fmt.Errorf("github: create issue: the answer's title or body is not what was sent: %w", forge.ErrIncomplete)
	}
	return nil
}

// repairCreated makes the issue it just created what was asked for when GitHub dropped a label or the type from the
// create. It touches only that issue, never one that was found.
func (c *Client) repairCreated(ctx context.Context, in forge.NewIssue, rp string, d *issueDTO, typeName string, supported bool) error {
	labels := d.labelNames()
	has := func(l string) bool {
		return slices.ContainsFunc(labels, func(x string) bool { return strings.EqualFold(x, l) })
	}
	if supported && (d.Type == nil || !strings.EqualFold(d.Type.Name, typeName)) {
		name := typeName
		got, err := c.patchIssue(ctx, "set issue type", rp+"/issues/"+strconv.Itoa(d.Number), typeBody{Type: &name}, d)
		if err != nil {
			return err
		}
		if got.Type == nil || !strings.EqualFold(got.Type.Name, typeName) {
			return fmt.Errorf("github: set issue type: the answer does not show the type: %w", forge.ErrIncomplete)
		}
	}
	want := slices.Clone(in.Labels)
	if in.Type != "" && !supported {
		want = append(want, typeLabelPrefix+string(in.Type))
	}
	var missing []string
	for _, l := range want {
		if !has(l) && !slices.ContainsFunc(missing, func(x string) bool { return strings.EqualFold(x, l) }) {
			missing = append(missing, l)
		}
	}
	if err := c.AddLabels(ctx, in.Repo, d.Number, missing...); err != nil {
		return err
	}
	if in.Type != "" && !supported {
		return c.removeClassLabels(ctx, in.Repo, d.Number, append(labels, missing...), string(in.Type))
	}
	return nil
}

// UpdateIssueBody implements [forge.IssueWriter]. Only an issue the bot account created is changed. The key marker an
// issue of this repo carries is kept after the new body; an issue without one gets none. GitHub has no compare-and-swap
// for a body, so an edit made between the read and the write is overwritten: the control plane that calls this owns the
// issue's text.
func (c *Client) UpdateIssueBody(ctx context.Context, repo forge.RepoID, number int, body string) error {
	if err := c.requireFactory(); err != nil {
		return err
	}
	if err := checkBody(body); err != nil {
		return err
	}
	d, path, err := c.getIssueDTO(ctx, repo, number)
	if err != nil {
		return err
	}
	if d.PullRequest != nil {
		return fmt.Errorf("%s#%d is a pull request, whose body is not an issue body: %w", repo, number, forge.ErrInvalid)
	}
	if !d.authoredBy(c.cfg.Factory.BotID) {
		return fmt.Errorf("github: update issue body: issue %d was not authored by the factory: %w", number, forge.ErrForbidden)
	}
	raw := body
	if _, r, k, ok := parseMarker(d.rawBody()); ok && r == repo {
		raw = body + footer(repo, k)
	}
	got, err := c.patchIssue(ctx, "update issue body", path, struct {
		Body string `json:"body"`
	}{raw}, &d)
	if err != nil {
		return err
	}
	if got.rawBody() != raw {
		return fmt.Errorf("github: update issue body: the answer does not show the new body: %w", forge.ErrIncomplete)
	}
	return nil
}

// SetIssueType implements [forge.IssueWriter]. See [Client.resolveType] for when a repo has the type natively.
func (c *Client) SetIssueType(ctx context.Context, repo forge.RepoID, number int, t forge.IssueType) (forge.TypeMechanism, error) {
	if err := c.requireFactory(); err != nil {
		return forge.TypeMechanismUnknown, err
	}
	if err := validateType(t); err != nil {
		return forge.TypeMechanismUnknown, err
	}
	d, path, err := c.getIssueDTO(ctx, repo, number)
	if err != nil {
		return forge.TypeMechanismUnknown, err
	}
	if d.PullRequest != nil {
		return forge.TypeMechanismUnknown, fmt.Errorf("%s#%d is a pull request, which has no issue type: %w", repo, number, forge.ErrInvalid)
	}
	name, supported, err := c.resolveType(ctx, repo, t)
	if err != nil {
		return forge.TypeMechanismUnknown, err
	}
	if supported {
		if d.Type != nil && strings.EqualFold(d.Type.Name, name) {
			return forge.TypeNative, nil
		}
		got, perr := c.patchIssue(ctx, "set issue type", path, typeBody{Type: &name}, &d)
		if perr != nil {
			return forge.TypeMechanismUnknown, perr
		}
		if got.Type == nil || !strings.EqualFold(got.Type.Name, name) {
			return forge.TypeMechanismUnknown, fmt.Errorf("github: set issue type: the answer does not show the type: %w", forge.ErrIncomplete)
		}
		return forge.TypeNative, nil
	}
	label := typeLabelPrefix + string(t)
	if d.Type != nil && isClassification(d.Type.Name) {
		// A native feature, task or bug would outlive the label and disagree with it; clear it first, and add no label
		// when that fails.
		got, perr := c.patchIssue(ctx, "clear issue type", path, typeBody{}, &d)
		if perr != nil {
			return forge.TypeMechanismUnknown, perr
		}
		if got.Type != nil {
			return forge.TypeMechanismUnknown, fmt.Errorf("github: clear issue type: the answer still shows a type: %w", forge.ErrIncomplete)
		}
	}
	labels := d.labelNames()
	if !slices.ContainsFunc(labels, func(l string) bool { return strings.EqualFold(l, label) }) {
		if aerr := c.AddLabels(ctx, repo, number, label); aerr != nil {
			return forge.TypeMechanismUnknown, aerr
		}
		labels = append(labels, label)
	}
	if rerr := c.removeClassLabels(ctx, repo, number, labels, string(t)); rerr != nil {
		return forge.TypeMechanismUnknown, rerr
	}
	return forge.TypeLabel, nil
}

// ClearIssueType implements [forge.IssueWriter]. It touches the native type only when it is one the factory sets, and the
// three classification labels only. It writes nothing when there is nothing to clear.
func (c *Client) ClearIssueType(ctx context.Context, repo forge.RepoID, number int) error {
	if err := c.requireFactory(); err != nil {
		return err
	}
	d, path, err := c.getIssueDTO(ctx, repo, number)
	if err != nil {
		return err
	}
	if d.PullRequest != nil {
		return fmt.Errorf("%s#%d is a pull request, which has no issue type: %w", repo, number, forge.ErrInvalid)
	}
	if d.Type != nil && isClassification(d.Type.Name) {
		got, err := c.patchIssue(ctx, "clear issue type", path, typeBody{}, &d)
		if err != nil {
			return err
		}
		if got.Type != nil {
			return fmt.Errorf("github: clear issue type: the answer still shows a type: %w", forge.ErrIncomplete)
		}
	}
	return c.removeClassLabels(ctx, repo, number, d.labelNames(), "")
}

type parentState int

const (
	noParent parentState = iota
	sameParent
	otherParent
)

// parentOf says whether the child is under parent, from the child's own parent_issue_url, which is compared as text
// to this repo's URL for the parent. Any other parent, in this repo or another, is otherParent.
func (d *issueDTO) parentOf(parent *issueDTO) parentState {
	switch {
	case d.ParentIssueURL == "":
		return noParent
	case d.RepositoryURL != "" && d.RepositoryURL == parent.RepositoryURL &&
		d.ParentIssueURL == d.RepositoryURL+"/issues/"+strconv.Itoa(parent.Number):
		return sameParent
	}
	return otherParent
}

// AddSubIssue implements [forge.IssueWriter]. It never moves a child (replace_parent is false, and a child under another
// parent is refused before any write). GitHub's answers to a refused or unsupported write do not say why, so after one
// the child is read again, and the message text is never consulted.
func (c *Client) AddSubIssue(ctx context.Context, repo forge.RepoID, parent, child int) error {
	if err := c.requireFactory(); err != nil {
		return err
	}
	if parent == child {
		return fmt.Errorf("issue %d cannot be its own parent: %w", parent, forge.ErrInvalid)
	}
	cd, cpath, err := c.getIssueDTO(ctx, repo, child)
	if err != nil {
		return err
	}
	pd, ppath, err := c.getIssueDTO(ctx, repo, parent)
	if err != nil {
		return err
	}
	if cd.PullRequest != nil || pd.PullRequest != nil {
		return fmt.Errorf("a pull request cannot be a sub-issue or a parent: %w", forge.ErrInvalid)
	}
	switch cd.parentOf(&pd) {
	case sameParent:
		return nil
	case otherParent:
		return fmt.Errorf("issue %d is already under another parent: %w", child, forge.ErrConflict)
	case noParent:
		// the write below links it
	}
	if cd.ID <= 0 {
		return fmt.Errorf("github: add sub-issue: the child has no ID: %w", forge.ErrIncomplete)
	}
	err = c.send(ctx, "add sub-issue", http.MethodPost, ppath+"/sub_issues", struct {
		SubIssueID    int64 `json:"sub_issue_id"`
		ReplaceParent bool  `json:"replace_parent"`
	}{cd.ID, false}, nil)
	switch {
	case err == nil:
		got, rerr := c.reread(ctx, cpath, &cd)
		if rerr != nil {
			return rerr
		}
		if got.parentOf(&pd) != sameParent {
			return fmt.Errorf("github: add sub-issue: the child is not under the parent after the write: %w", forge.ErrIncomplete)
		}
		return nil
	case errors.Is(err, forge.ErrInvalid), errors.Is(err, forge.ErrConflict):
		got, rerr := c.reread(ctx, cpath, &cd)
		if rerr != nil {
			return rerr
		}
		switch got.parentOf(&pd) {
		case sameParent:
			return nil
		case otherParent:
			return fmt.Errorf("issue %d is under another parent: %w", child, forge.ErrConflict)
		case noParent:
			// the refusal was not about the parent: it is the answer
		}
		return err
	case isNotFound(err):
		// A 404 is the route (a forge without sub-issues) only if both issues still read as they did. The parent may
		// have been deleted or transferred since it was read, so it is read again, and a parent that is gone or is
		// another node is not a missing route.
		if _, perr := c.reread(ctx, ppath, &pd); perr != nil {
			return perr
		}
		got, rerr := c.reread(ctx, cpath, &cd)
		if rerr != nil {
			return rerr
		}
		if got.parentOf(&pd) == sameParent {
			return nil
		}
		return fmt.Errorf("github: add sub-issue: the forge has no sub-issues here: %w", forge.ErrUnsupported)
	}
	return err
}

// reread reads the child again by its path.
func (c *Client) reread(ctx context.Context, path string, was *issueDTO) (*issueDTO, error) {
	var d issueDTO
	if _, err := c.get(ctx, "get issue", path, nil, &d); err != nil {
		return nil, err
	}
	if d.Number != was.Number || d.NodeID != was.NodeID {
		return nil, fmt.Errorf("github: get issue %d: malformed answer: %w", was.Number, forge.ErrIncomplete)
	}
	return &d, nil
}
