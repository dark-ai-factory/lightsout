// Copyright 2026 The Lightsout Authors
// SPDX-License-Identifier: Apache-2.0

package github_test

import (
	"bytes"
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"net/url"
	"regexp"
	"strconv"
	"strings"
	"sync"
	"testing"

	"github.com/elliott-davis/lightsout/internal/forge/github"
)

const (
	botID    = "77"
	botLogin = "lightsout[bot]"
	botPath  = "/users/lightsout%5Bbot%5D"
	apiRepo  = "https://api.github.com/repos/acme/app"
)

// simIssue is one issue or pull request of the simulated repository.
type simIssue struct {
	Number  int
	UserID  int64
	Login   string
	Kind    string // the account type, "Bot" or "User"
	Title   string
	Body    string
	Labels  []string
	Type    string // the native type's name, or ""
	Parent  string // the raw parent_issue_url
	PR      bool
	ViaApp  int64
	ViaZero bool // an app object with ID 0
	Edits   []string
	Renames []string
}

func (i *simIssue) id() int64    { return 5000 + int64(i.Number) }
func (i *simIssue) node() string { return fmt.Sprintf("I_%d", i.Number) }
func (i *simIssue) typename() string {
	if i.PR {
		return "PullRequest"
	}
	return "Issue"
}

// simType is an issue type of the simulated repository.
type simType struct {
	Name    string
	Enabled bool
}

// sim is a stateful, GitHub-shaped repository 1000 (acme/app) behind a fixtureServer: enough of the issues API and the
// GraphQL nodes and issue-types queries for the issue writes to run end to end. A test shapes a fault with hook, which
// sees every request first.
type sim struct {
	t  *testing.T
	f  *fixtureServer
	mu sync.Mutex

	issues []*simIssue
	// types is what the repository's issueTypes answers: nil is a null field (a repository without issue types).
	types *[]simType

	botAnswer  string // the answer for the bot's /users path; empty is the genuine bot
	dropLabels bool   // a create loses its labels
	dropType   bool   // a create loses its native type
	hideList   bool   // the listing answers an empty array, as a lagging index does
	mutate     func(*simIssue)
	hook       func(w http.ResponseWriter, r *http.Request) bool
}

func newSim(t *testing.T) (*sim, *github.Client) {
	t.Helper()
	f := newFixtureServer(t)
	s := &sim{t: t, f: f}
	empty := []simType{}
	s.types = &empty
	f.fallback = s.serve
	for _, p := range []string{botPath, repoAPI, repoAPI + "/issues", "/graphql"} {
		f.on(p, s.serve)
	}
	c := f.client(func(cfg *github.Config) {
		cfg.Factory = github.Factory{AppID: "9", BotID: botID, BotLogin: botLogin}
	})
	return s, c
}

// withTypes sets the repository's issue types.
func (s *sim) withTypes(ts ...simType) { s.types = &ts }

// add stores an issue and returns its number.
func (s *sim) add(i simIssue) int {
	s.mu.Lock()
	defer s.mu.Unlock()
	i.Number = len(s.issues) + 1
	if i.UserID == 0 {
		i.UserID, i.Login, i.Kind = 5, "alice", "User"
	}
	if i.Title == "" {
		i.Title = "t"
	}
	s.issues = append(s.issues, &i)
	return i.Number
}

// marker is the key marker text the adapter writes for repo 1000.
func marker(key string) string { return "\n\n<!-- lightsout:issue-key:v1:1000:" + key + " -->" }

// addBot stores an issue authored by the factory's bot, with the key marker after body.
func (s *sim) addBot(body, key string) int {
	return s.add(simIssue{UserID: 77, Login: botLogin, Kind: "Bot", Body: body + marker(key)})
}

func (s *sim) get(n int) *simIssue {
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.issues[n-1]
}

func (i *simIssue) json() map[string]any {
	labels := make([]map[string]string, len(i.Labels))
	for k, l := range i.Labels {
		labels[k] = map[string]string{"name": l}
	}
	m := map[string]any{
		"id": i.id(), "number": i.Number, "node_id": i.node(),
		"user":  map[string]any{"id": i.UserID, "login": i.Login, "type": i.Kind},
		"title": i.Title, "body": i.Body, "state": "open", "labels": labels, "type": nil,
		"created_at": "2026-01-01T00:00:00Z", "updated_at": "2026-01-02T00:00:00Z", "repository_url": apiRepo,
	}
	if i.Type != "" {
		m["type"] = map[string]string{"name": i.Type}
	}
	if i.Parent != "" {
		m["parent_issue_url"] = i.Parent
	}
	if i.PR {
		m["pull_request"] = map[string]any{}
	}
	if i.ViaZero {
		m["performed_via_github_app"] = map[string]any{"id": 0}
	}
	if i.ViaApp != 0 {
		m["performed_via_github_app"] = map[string]any{"id": i.ViaApp}
	}
	return m
}

// meta is the GraphQL node of the issue, as the nodes query selects it.
func (i *simIssue) meta() map[string]any {
	conn := func(ids []string, withCount bool) map[string]any {
		nodes := []map[string]string{}
		if len(ids) > 0 {
			nodes = append(nodes, map[string]string{"id": ids[0]})
		}
		c := map[string]any{"nodes": nodes}
		if withCount {
			c["totalCount"] = len(ids)
		}
		return c
	}
	var last []string
	if n := len(i.Edits); n > 0 {
		last = []string{i.Edits[n-1]}
	}
	var lastRename []string
	if n := len(i.Renames); n > 0 {
		lastRename = []string{i.Renames[n-1]}
	}
	m := map[string]any{
		"__typename": i.typename(), "id": i.node(), "number": i.Number, "repository": map[string]any{"databaseId": 1000},
		"title": i.Title, "body": i.Body, "lastEditedAt": nil,
		"editsFirst": conn(i.Edits, true), "editsLast": conn(last, false),
	}
	if n := len(i.Edits); n > 0 {
		m["lastEditedAt"] = fmt.Sprintf("2026-03-%02dT00:00:00Z", n)
	}
	if i.PR {
		m["prRenames"] = conn(lastRename, false)
	} else {
		m["issueRenames"] = conn(lastRename, false)
		m["timelineItems"] = map[string]any{"nodes": []any{}}
	}
	return m
}

var (
	issueRoute  = regexp.MustCompile(`^/repositories/1000/issues/(\d+)$`)
	labelsRoute = regexp.MustCompile(`^/repositories/1000/issues/(\d+)/labels$`)
	labelRoute  = regexp.MustCompile(`^/repositories/1000/issues/(\d+)/labels/(.+)$`)
	subRoute    = regexp.MustCompile(`^/repositories/1000/issues/(\d+)/sub_issues$`)
)

func simJSON(w http.ResponseWriter, code int, v any) {
	w.Header().Set("Content-Type", "application/json")
	w.WriteHeader(code)
	if err := json.NewEncoder(w).Encode(v); err != nil {
		http.Error(w, err.Error(), http.StatusInternalServerError)
	}
}

func simFail(w http.ResponseWriter, code int) { simJSON(w, code, map[string]string{"message": "nope"}) }

// serve answers one request, after the hook.
func (s *sim) serve(w http.ResponseWriter, r *http.Request) {
	if s.hook != nil && s.hook(w, r) {
		return
	}
	s.serveReal(w, r)
}

func (s *sim) issueAt(w http.ResponseWriter, m []string) *simIssue {
	n, _ := strconv.Atoi(m[1])
	s.mu.Lock()
	defer s.mu.Unlock()
	if n < 1 || n > len(s.issues) {
		simFail(w, http.StatusNotFound)
		return nil
	}
	return s.issues[n-1]
}

// serveReal is the repository's own behavior.
func (s *sim) serveReal(w http.ResponseWriter, r *http.Request) {
	path := r.URL.EscapedPath()
	switch {
	case path == botPath && r.Method == http.MethodGet:
		if s.botAnswer != "" {
			w.Header().Set("Content-Type", "application/json")
			_, _ = w.Write([]byte(s.botAnswer))
			return
		}
		simJSON(w, 200, map[string]any{"id": 77, "login": botLogin, "type": "Bot"})
	case path == repoAPI && r.Method == http.MethodGet:
		simJSON(w, 200, map[string]any{"id": 1000, "name": "app", "owner": map[string]string{"login": "acme"}, "default_branch": "main"})
	case path == repoAPI+"/issues" && r.Method == http.MethodGet:
		s.list(w, r)
	case path == repoAPI+"/issues" && r.Method == http.MethodPost:
		s.create(w, r)
	case path == "/graphql":
		s.graphql(w, r)
	default:
		s.serveIssue(w, r, path)
	}
}

func (s *sim) list(w http.ResponseWriter, r *http.Request) {
	creator := r.URL.Query().Get("creator")
	out := []map[string]any{}
	s.mu.Lock()
	defer s.mu.Unlock()
	if !s.hideList {
		for k := len(s.issues) - 1; k >= 0; k-- { // newest first
			if i := s.issues[k]; creator == "" || strings.EqualFold(i.Login, creator) {
				out = append(out, i.json())
			}
		}
	}
	simJSON(w, 200, out)
}

func (s *sim) create(w http.ResponseWriter, r *http.Request) {
	var in struct {
		Title  string   `json:"title"`
		Body   string   `json:"body"`
		Labels []string `json:"labels"`
		Type   string   `json:"type"`
	}
	if err := json.NewDecoder(r.Body).Decode(&in); err != nil {
		simFail(w, http.StatusBadRequest)
		return
	}
	i := simIssue{UserID: 77, Login: botLogin, Kind: "Bot", Title: in.Title, Body: in.Body, Labels: in.Labels, Type: s.canonType(in.Type)}
	if s.dropLabels {
		i.Labels = nil
	}
	if s.dropType {
		i.Type = ""
	}
	n := s.add(i)
	if s.mutate != nil {
		s.mutate(s.get(n))
	}
	simJSON(w, 201, s.get(n).json())
}

// canonType gives the enabled type's own spelling, as GitHub does for a name that matches ignoring case.
func (s *sim) canonType(name string) string {
	if s.types == nil {
		return ""
	}
	for _, t := range *s.types {
		if t.Enabled && strings.EqualFold(t.Name, name) {
			return t.Name
		}
	}
	return ""
}

func (s *sim) serveIssue(w http.ResponseWriter, r *http.Request, path string) {
	switch {
	case issueRoute.MatchString(path):
		s.serveOne(w, r, issueRoute.FindStringSubmatch(path))
	case labelsRoute.MatchString(path) && r.Method == http.MethodPost:
		s.addLabels(w, r, labelsRoute.FindStringSubmatch(path))
	case labelRoute.MatchString(path) && r.Method == http.MethodDelete:
		s.removeLabel(w, labelRoute.FindStringSubmatch(path))
	case subRoute.MatchString(path) && r.Method == http.MethodGet:
		s.listSubs(w, subRoute.FindStringSubmatch(path))
	case subRoute.MatchString(path) && r.Method == http.MethodPost:
		s.subIssue(w, r, subRoute.FindStringSubmatch(path))
	default:
		s.f.mu.Lock()
		s.f.missed = append(s.f.missed, r.Method+" "+r.URL.RequestURI())
		s.f.mu.Unlock()
		simFail(w, http.StatusNotFound)
	}
}

func (s *sim) serveOne(w http.ResponseWriter, r *http.Request, m []string) {
	i := s.issueAt(w, m)
	if i == nil {
		return
	}
	switch r.Method {
	case http.MethodGet:
		s.mu.Lock()
		defer s.mu.Unlock()
		simJSON(w, 200, i.json())
	case http.MethodPatch:
		s.patch(w, r, i)
	}
}

func (s *sim) addLabels(w http.ResponseWriter, r *http.Request, m []string) {
	i := s.issueAt(w, m)
	if i == nil {
		return
	}
	var in struct {
		Labels []string `json:"labels"`
	}
	_ = json.NewDecoder(r.Body).Decode(&in)
	s.mu.Lock()
	defer s.mu.Unlock()
	for _, l := range in.Labels {
		if !containsExact(i.Labels, l) {
			i.Labels = append(i.Labels, l)
		}
	}
	out := make([]map[string]string, len(i.Labels))
	for k, l := range i.Labels {
		out[k] = map[string]string{"name": l}
	}
	simJSON(w, 200, out)
}

func (s *sim) removeLabel(w http.ResponseWriter, m []string) {
	i := s.issueAt(w, m)
	if i == nil {
		return
	}
	name, _ := url.PathUnescape(m[2])
	s.mu.Lock()
	defer s.mu.Unlock()
	for k, l := range i.Labels {
		if l == name {
			i.Labels = append(i.Labels[:k:k], i.Labels[k+1:]...)
			simJSON(w, 200, []any{})
			return
		}
	}
	simFail(w, http.StatusNotFound)
}

func (s *sim) listSubs(w http.ResponseWriter, m []string) {
	parent := s.issueAt(w, m)
	if parent == nil {
		return
	}
	out := []map[string]any{}
	s.mu.Lock()
	defer s.mu.Unlock()
	for _, c := range s.issues {
		if c.Parent == fmt.Sprintf("%s/issues/%d", apiRepo, parent.Number) {
			out = append(out, c.json())
		}
	}
	simJSON(w, 200, out)
}

func containsExact(ss []string, s string) bool {
	for _, x := range ss {
		if x == s {
			return true
		}
	}
	return false
}

func (s *sim) patch(w http.ResponseWriter, r *http.Request, i *simIssue) {
	var in map[string]json.RawMessage
	if err := json.NewDecoder(r.Body).Decode(&in); err != nil {
		simFail(w, http.StatusBadRequest)
		return
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	if raw, ok := in["body"]; ok {
		var b string
		_ = json.Unmarshal(raw, &b)
		if b != i.Body {
			i.Body = b
			i.Edits = append(i.Edits, fmt.Sprintf("E%d_%d", i.Number, len(i.Edits)+1))
		}
	}
	if raw, ok := in["title"]; ok {
		var t string
		_ = json.Unmarshal(raw, &t)
		if t != i.Title {
			i.Title = t
			i.Renames = append(i.Renames, fmt.Sprintf("R%d_%d", i.Number, len(i.Renames)+1))
		}
	}
	if raw, ok := in["type"]; ok {
		var t *string
		_ = json.Unmarshal(raw, &t)
		switch {
		case t == nil:
			i.Type = ""
		case s.canonType(*t) == "":
			simFail(w, http.StatusUnprocessableEntity)
			return
		default:
			i.Type = s.canonType(*t)
		}
	}
	simJSON(w, 200, i.json())
}

func (s *sim) subIssue(w http.ResponseWriter, r *http.Request, m []string) {
	parent := s.issueAt(w, m)
	if parent == nil {
		return
	}
	var in struct {
		SubIssueID    int64 `json:"sub_issue_id"`
		ReplaceParent bool  `json:"replace_parent"`
	}
	_ = json.NewDecoder(r.Body).Decode(&in)
	s.mu.Lock()
	defer s.mu.Unlock()
	for _, c := range s.issues {
		if c.id() == in.SubIssueID {
			if c.Parent != "" && !in.ReplaceParent {
				simFail(w, http.StatusUnprocessableEntity)
				return
			}
			c.Parent = fmt.Sprintf("%s/issues/%d", apiRepo, parent.Number)
			simJSON(w, 201, parent.json())
			return
		}
	}
	simFail(w, http.StatusUnprocessableEntity)
}

func (s *sim) graphql(w http.ResponseWriter, r *http.Request) {
	var q struct {
		Query     string `json:"query"`
		Variables struct {
			IDs []string `json:"ids"`
		} `json:"variables"`
	}
	if err := json.NewDecoder(r.Body).Decode(&q); err != nil {
		simFail(w, http.StatusBadRequest)
		return
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	if strings.Contains(q.Query, "issueTypes") {
		repo := map[string]any{"databaseId": 1000, "issueTypes": nil}
		if s.types != nil {
			nodes := make([]map[string]any, len(*s.types))
			for k, t := range *s.types {
				nodes[k] = map[string]any{"name": t.Name, "isEnabled": t.Enabled}
			}
			repo["issueTypes"] = map[string]any{"totalCount": len(nodes), "nodes": nodes}
		}
		simJSON(w, 200, map[string]any{"data": map[string]any{"repository": repo}})
		return
	}
	nodes := make([]any, len(q.Variables.IDs))
	for k, id := range q.Variables.IDs {
		for _, i := range s.issues {
			if i.node() == id {
				nodes[k] = i.meta()
			}
		}
	}
	simJSON(w, 200, map[string]any{"data": map[string]any{"nodes": nodes}})
}

// edit changes the body as a person would, recording the revision.
func (s *sim) edit(n int, body string) {
	s.mu.Lock()
	defer s.mu.Unlock()
	i := s.issues[n-1]
	i.Body = body
	i.Edits = append(i.Edits, fmt.Sprintf("E%d_%d", n, len(i.Edits)+1))
}

// rename changes the title as a person would, recording the rename event.
func (s *sim) rename(n int, title string) {
	s.mu.Lock()
	defer s.mu.Unlock()
	i := s.issues[n-1]
	i.Title = title
	i.Renames = append(i.Renames, fmt.Sprintf("R%d_%d", n, len(i.Renames)+1))
}

// peekBody reads the request body and puts it back.
func peekBody(r *http.Request) string {
	b, _ := io.ReadAll(r.Body)
	r.Body = io.NopCloser(bytes.NewReader(b))
	return string(b)
}

// rewriteNodes makes the nodes query answer what the repository answers, changed by fn for every node.
func (s *sim) rewriteNodes(fn func(node map[string]any)) {
	s.hook = func(w http.ResponseWriter, r *http.Request) bool {
		if r.URL.Path != "/graphql" || strings.Contains(peekBody(r), "issueTypes") {
			return false
		}
		rec := httptest.NewRecorder()
		s.serveReal(rec, r)
		var ans struct {
			Data struct {
				Nodes []map[string]any `json:"nodes"`
			} `json:"data"`
		}
		if err := json.Unmarshal(rec.Body.Bytes(), &ans); err != nil {
			s.t.Error(err)
		}
		for _, n := range ans.Data.Nodes {
			if n != nil {
				fn(n)
			}
		}
		simJSON(w, 200, ans)
		return true
	}
}

// newDiscard is a response writer whose answer nobody reads.
func newDiscard() http.ResponseWriter { return httptest.NewRecorder() }
