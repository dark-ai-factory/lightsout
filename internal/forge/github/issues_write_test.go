// Copyright 2026 The Lightsout Authors
// SPDX-License-Identifier: Apache-2.0

package github_test

import (
	"encoding/json"
	"errors"
	"net/http"
	"net/http/httptest"
	"net/url"
	"slices"
	"strconv"
	"strings"
	"testing"

	"github.com/google/go-cmp/cmp"

	"github.com/elliott-davis/lightsout/internal/forge"
	"github.com/elliott-davis/lightsout/internal/forge/github"
)

const key1 = "k-1"

// exact returns the requests with this method and exactly this escaped path.
func (f *fixtureServer) exact(method, path string) []recordedReq {
	var out []recordedReq
	for _, q := range f.calls(method, path) {
		if q.Path == path {
			out = append(out, q)
		}
	}
	return out
}

func (f *fixtureServer) issuePosts() int { return len(f.exact(http.MethodPost, repoAPI+"/issues")) }

func (f *fixtureServer) patches() []recordedReq { return f.calls(http.MethodPatch, repoAPI+"/issues/") }

func bodyMap(t *testing.T, q recordedReq) map[string]any {
	t.Helper()
	var m map[string]any
	if err := json.Unmarshal([]byte(q.Body), &m); err != nil {
		t.Fatalf("request body %q: %v", q.Body, err)
	}
	return m
}

func isErr(t *testing.T, err, want error) {
	t.Helper()
	if !errors.Is(err, want) {
		t.Fatalf("error = %v, want %v", err, want)
	}
}

func newIssueIn(title string) forge.NewIssue {
	return forge.NewIssue{Repo: repoID, Title: title, Body: "body"}
}

func TestCreateIssue_KeyedMarkerAndRetryFindsIt(t *testing.T) { // INTG-1
	t.Parallel()
	s, c := newSim(t)
	got, err := c.CreateIssue(t.Context(), newIssueIn("Idea"), key1)
	if err != nil {
		t.Fatal(err)
	}
	if got.Body != "body" || got.Author.ID != botID || got.ContentVersion == "" {
		t.Fatalf("created issue = %+v, want the body without the marker, the bot as author and a content version", got)
	}
	if raw := s.get(got.Number).Body; raw != "body"+marker(key1) {
		t.Fatalf("stored body = %q, want the body and then the marker", raw)
	}
	if n := s.f.issuePosts(); n != 1 {
		t.Fatalf("POSTs = %d, want 1", n)
	}
	again, err := c.CreateIssue(t.Context(), newIssueIn("Idea retried"), key1)
	if err != nil || again.NodeID != got.NodeID {
		t.Fatalf("retry = %+v, %v, want the same issue", again, err)
	}
	if n := s.f.issuePosts(); n != 1 {
		t.Fatalf("POSTs after a retry = %d, want 1", n)
	}
	other, err := c.CreateIssue(t.Context(), newIssueIn("Another"), "k-2")
	if err != nil || other.NodeID == got.NodeID || s.f.issuePosts() != 2 {
		t.Fatalf("a different key = %+v, %v, POSTs %d, want a new issue and 2 POSTs", other, err, s.f.issuePosts())
	}
}

// The control plane's half of this contract is internal/intake/split_test.go: flakyCreate loses the reply of a create,
// and the takeover test shows the child is found, not created a second time.
func TestCreateIssue_LostReplyThenEmptyListing(t *testing.T) { // INTG-1
	t.Parallel()
	s, c := newSim(t)
	s.hideList = true // the index has not caught up
	s.hook = func(w http.ResponseWriter, r *http.Request) bool {
		if r.Method != http.MethodPost || r.URL.EscapedPath() != repoAPI+"/issues" {
			return false
		}
		s.serveReal(newDiscard(), r) // the forge creates the issue, then the reply is lost
		simFail(w, http.StatusBadGateway)
		return true
	}
	_, err := c.CreateIssue(t.Context(), newIssueIn("Idea"), key1)
	if err == nil || errors.Is(err, forge.ErrInvalid) || errors.Is(err, forge.ErrConflict) {
		t.Fatalf("CreateIssue(lost reply) error = %v, want an unresolved error", err)
	}
	if _, ok, ferr := c.FindIssueByKey(t.Context(), repoID, key1); ferr != nil || ok {
		t.Fatalf("FindIssueByKey(lagging listing) = %v, %v, want (false, nil)", ok, ferr)
	}
	s.hideList = false
	got, ok, err := c.FindIssueByKey(t.Context(), repoID, key1)
	if err != nil || !ok || got.Title != "Idea" {
		t.Fatalf("FindIssueByKey(settled) = %+v, %v, %v, want the issue", got, ok, err)
	}
	if _, err = c.CreateIssue(t.Context(), newIssueIn("Idea"), key1); err != nil {
		t.Fatal(err)
	}
	if n := s.f.issuePosts(); n != 1 {
		t.Fatalf("POSTs = %d, want exactly one in all", n)
	}
}

func TestCreateIssue_UnknownLookupNeverPosts(t *testing.T) { // INTG-1
	t.Parallel()
	page := `[` + subIssue(1, "I_1", "") + `]`
	tests := []struct {
		name  string
		setup func(s *sim)
		opts  func(*github.Config)
		in    forge.NewIssue
		want  error
	}{
		{"a listing 500", func(s *sim) { s.f.status(repoAPI+"/issues", 500, `{}`, nil) }, nil, newIssueIn("t"), errAny},
		{
			"a MaxPages overflow", func(s *sim) { s.f.linkPages(repoAPI+"/issues", page, page, page) },
			func(cfg *github.Config) { cfg.MaxPages = 2 }, newIssueIn("t"), forge.ErrIncomplete,
		},
		{"a duplicate key", func(s *sim) { s.addBot("a", key1); s.addBot("b", key1) }, nil, newIssueIn("t"), forge.ErrConflict},
		{
			"a types read of 403", func(s *sim) { s.f.status("/graphql", 403, `{"message":"no"}`, nil) }, nil,
			forge.NewIssue{Repo: repoID, Title: "t", Type: "bug"},
			forge.ErrForbidden,
		},
		{"a bot check mismatch", func(s *sim) { s.botAnswer = `{"id":78,"login":"lightsout[bot]","type":"Bot"}` }, nil, newIssueIn("t"), forge.ErrIncomplete},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			t.Parallel()
			s, _ := newSim(t)
			tt.setup(s)
			opts := []func(*github.Config){func(cfg *github.Config) { cfg.Factory = github.Factory{AppID: "9", BotID: botID, BotLogin: botLogin} }}
			if tt.opts != nil {
				opts = append(opts, tt.opts)
			}
			_, err := s.f.client(opts...).CreateIssue(t.Context(), tt.in, key1)
			if err == nil || (!errors.Is(tt.want, errAny) && !errors.Is(err, tt.want)) {
				t.Fatalf("CreateIssue error = %v, want %v", err, tt.want)
			}
			if n := s.f.issuePosts(); n != 0 {
				t.Fatalf("POSTs = %d, want none: an unknown lookup must never create", n)
			}
		})
	}
}

func TestFindIssueByKey_CreatorFilterPositiveControl(t *testing.T) { // SEC-11 INTG-1
	t.Parallel()
	for name, answer := range map[string]string{
		"another id":   `{"id":99,"login":"lightsout[bot]","type":"Bot"}`,
		"a user":       `{"id":77,"login":"lightsout[bot]","type":"User"}`,
		"another name": `{"id":77,"login":"someone[bot]","type":"Bot"}`,
	} {
		t.Run(name, func(t *testing.T) {
			t.Parallel()
			s, c := newSim(t)
			s.botAnswer = answer
			_, ok, err := c.FindIssueByKey(t.Context(), repoID, key1)
			if err == nil || ok {
				t.Fatalf("FindIssueByKey = %v, %v, want an error and never (false, nil)", ok, err)
			}
			if n := len(s.f.exact(http.MethodGet, repoAPI+"/issues")); n != 0 {
				t.Fatalf("listings = %d, want none after a failed bot check", n)
			}
		})
	}
	t.Run("unknown login", func(t *testing.T) {
		t.Parallel()
		s, c := newSim(t)
		s.f.status(botPath, 404, `{"message":"Not Found"}`, nil)
		if _, ok, err := c.FindIssueByKey(t.Context(), repoID, key1); err == nil || ok {
			t.Fatalf("FindIssueByKey = %v, %v, want an error", ok, err)
		}
		if n := len(s.f.exact(http.MethodGet, repoAPI+"/issues")); n != 0 {
			t.Fatalf("listings = %d, want none", n)
		}
	})
	t.Run("an empty listing is authoritative once the bot check passes", func(t *testing.T) {
		t.Parallel()
		s, c := newSim(t)
		s.hideList = true
		if _, ok, err := c.FindIssueByKey(t.Context(), repoID, key1); err != nil || ok {
			t.Fatalf("FindIssueByKey = %v, %v, want (false, nil)", ok, err)
		}
		lists := s.f.exact(http.MethodGet, repoAPI+"/issues")
		if len(lists) != 1 {
			t.Fatalf("listings = %d, want 1", len(lists))
		}
		q, err := url.ParseQuery(lists[0].Query)
		if err != nil {
			t.Fatal(err)
		}
		if q.Get("creator") != botLogin || q.Get("state") != "all" || q.Get("direction") != "desc" || q.Get("sort") != "created" {
			t.Fatalf("query = %v, want creator=%s, state=all, sort=created, direction=desc", q, botLogin)
		}
	})
}

func TestFindIssueByKey_OnlyFactoryAuthored(t *testing.T) { // SEC-11
	t.Parallel()
	tests := []struct {
		name string
		i    simIssue
	}{
		{"a person's issue with a valid marker", simIssue{Body: "x" + marker(key1)}},
		{"a same-login author with another id", simIssue{UserID: 88, Login: botLogin, Kind: "Bot", Body: "x" + marker(key1)}},
		{"a pull request entry", simIssue{UserID: 77, Login: botLogin, Kind: "Bot", PR: true, Body: "x" + marker(key1)}},
		{"a marker that is not on the final line", simIssue{UserID: 77, Login: botLogin, Kind: "Bot", Body: "x" + marker(key1) + "\nmore"}},
		{"an uppercase key", simIssue{UserID: 77, Login: botLogin, Kind: "Bot", Body: "x" + marker("K-1")}},
		{"a marker naming another repo", simIssue{UserID: 77, Login: botLogin, Kind: "Bot", Body: "x" + strings.ReplaceAll(marker(key1), ":1000:", ":2000:")}},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			t.Parallel()
			s, c := newSim(t)
			s.add(tt.i)
			if got, ok, err := c.FindIssueByKey(t.Context(), repoID, key1); err != nil || ok {
				t.Fatalf("FindIssueByKey = %+v, %v, %v, want not found", got, ok, err)
			}
		})
	}
	t.Run("positive control", func(t *testing.T) {
		t.Parallel()
		s, c := newSim(t)
		n := s.addBot("x", key1)
		if got, ok, err := c.FindIssueByKey(t.Context(), repoID, key1); err != nil || !ok || got.Number != n {
			t.Fatalf("FindIssueByKey = %+v, %v, %v, want issue %d", got, ok, err, n)
		}
	})
}

func TestFindIssueByKey_TamperedAndRemovedFooter(t *testing.T) { // SEC-10, SEC-11
	t.Parallel()
	s, c := newSim(t)
	n := s.addBot("x", key1)
	s.edit(n, "x"+marker("new-key"))
	for _, k := range []string{key1, "new-key"} {
		if got, ok, err := c.FindIssueByKey(t.Context(), repoID, k); err != nil || ok {
			t.Fatalf("FindIssueByKey(%s) of an edited issue = %+v, %v, %v, want (false, nil)", k, got, ok, err)
		}
	}
	s.edit(n, "x")
	if _, ok, err := c.FindIssueByKey(t.Context(), repoID, "new-key"); err != nil || ok {
		t.Fatalf("FindIssueByKey(removed footer) = %v, %v, want (false, nil)", ok, err)
	}
	a := s.addBot("a", "dup")
	b := s.addBot("b", "dup")
	_, _, err := c.FindIssueByKey(t.Context(), repoID, "dup")
	isErr(t, err, forge.ErrConflict)
	if err != nil && (strings.Contains(err.Error(), "pasted") || !strings.Contains(err.Error(), strconv.Itoa(a)) || !strings.Contains(err.Error(), strconv.Itoa(b))) {
		t.Fatalf("the conflict = %v, want the issue numbers and no issue text", err)
	}
}

func TestCreateIssue_EditedIssueNeverAdopted(t *testing.T) { // SEC-10, SEC-11
	t.Parallel()
	s, c := newSim(t)
	parent := s.add(simIssue{})
	victim := s.addBot("x", key1)
	s.edit(victim, "attacker text"+marker("never-created"))
	in := newIssueIn("t")
	in.Parent = parent
	got, err := c.CreateIssue(t.Context(), in, "never-created")
	if err != nil {
		t.Fatal(err)
	}
	if got.Number == victim || got.Body != "body" {
		t.Fatalf("CreateIssue = %+v, want a new issue and not the edited issue %d", got, victim)
	}
	if n := s.f.issuePosts(); n != 1 {
		t.Fatalf("POSTs = %d, want exactly 1", n)
	}
	if p := s.get(victim).Parent; p != "" {
		t.Fatalf("the edited issue was linked under %q", p)
	}
	subs := s.f.calls(http.MethodPost, repoAPI+"/issues/1/sub_issues")
	if len(subs) != 1 || !strings.Contains(subs[0].Body, strconv.FormatInt(s.get(got.Number).id(), 10)) {
		t.Fatalf("sub_issues POSTs = %+v, want one, for the new issue only", subs)
	}
}

func TestFindIssueByKey_EditedAboveOriginalMarker(t *testing.T) { // SEC-10, SEC-11
	t.Parallel()
	s, c := newSim(t)
	n := s.addBot("x", key1)
	s.edit(n, "injected\n\nx"+marker(key1))
	if got, ok, err := c.FindIssueByKey(t.Context(), repoID, key1); err != nil || ok {
		t.Fatalf("FindIssueByKey = %+v, %v, %v, want (false, nil) for an issue edited above its own marker", got, ok, err)
	}
}

func TestFindIssueByKey_MissingEditEvidenceIsIncomplete(t *testing.T) { // SEC-10
	t.Parallel()
	mods := map[string]func(node map[string]any){
		"no lastEditedAt": func(n map[string]any) { delete(n, "lastEditedAt") },
		"no edit count":   func(n map[string]any) { delete(n, "editsFirst") },
		"no total":        func(n map[string]any) { n["editsFirst"] = map[string]any{"nodes": []any{}} },
		"original with edits": func(n map[string]any) {
			n["lastEditedAt"] = nil
			n["editsFirst"] = map[string]any{"totalCount": 1, "nodes": []any{}}
		},
	}
	for name, mod := range mods {
		t.Run(name, func(t *testing.T) {
			t.Parallel()
			s, c := newSim(t)
			s.addBot("x", key1)
			s.rewriteNodes(mod)
			_, ok, err := c.FindIssueByKey(t.Context(), repoID, key1)
			isErr(t, err, forge.ErrIncomplete)
			if ok {
				t.Fatal("found = true with no edit evidence")
			}
			_, err = c.CreateIssue(t.Context(), newIssueIn("t"), key1)
			isErr(t, err, forge.ErrIncomplete)
			if n := s.f.issuePosts(); n != 0 {
				t.Fatalf("POSTs = %d, want none", n)
			}
		})
	}
	t.Run("a node the answer lacks", func(t *testing.T) {
		t.Parallel()
		s, c := newSim(t)
		s.addBot("x", key1)
		s.hook = func(w http.ResponseWriter, r *http.Request) bool {
			if r.URL.Path != "/graphql" {
				return false
			}
			simJSON(w, 200, map[string]any{"data": map[string]any{"nodes": []any{nil}}, "errors": []any{
				map[string]any{"type": "NOT_FOUND", "path": []any{"nodes", 0}},
			}})
			return true
		}
		_, _, err := c.FindIssueByKey(t.Context(), repoID, key1)
		isErr(t, err, forge.ErrIncomplete)
	})
}

func TestFindIssueByKey_EditedCopyDoesNotConflict(t *testing.T) { // SEC-10, SEC-11
	t.Parallel()
	s, c := newSim(t)
	orig := s.addBot("x", key1)
	copied := s.addBot("y", "other")
	s.edit(copied, "y"+marker(key1))
	got, ok, err := c.FindIssueByKey(t.Context(), repoID, key1)
	if err != nil || !ok || got.Number != orig {
		t.Fatalf("FindIssueByKey = %+v, %v, %v, want the original %d", got, ok, err, orig)
	}
	s.addBot("z", key1)
	_, _, err = c.FindIssueByKey(t.Context(), repoID, key1)
	isErr(t, err, forge.ErrConflict)
}

func TestCreateIssue_InputValidation(t *testing.T) { // SEC-1
	t.Parallel()
	big := strings.Repeat("x", forge.MaxIssueBodyBytes+1)
	tests := []struct {
		name string
		in   forge.NewIssue
		key  string
		want error
	}{
		{"a bad key", newIssueIn("t"), "Bad Key", forge.ErrInvalid},
		{"an empty key", newIssueIn("t"), "", forge.ErrInvalid},
		{"marker text in the body", forge.NewIssue{Repo: repoID, Title: "t", Body: "x <!-- LIGHTSOUT:issue-key:v1:1000:other -->"}, key1, forge.ErrInvalid},
		{"a body that is not UTF-8", forge.NewIssue{Repo: repoID, Title: "t", Body: "x\xff"}, key1, forge.ErrInvalid},
		{"a body one byte too long", forge.NewIssue{Repo: repoID, Title: "t", Body: big}, key1, forge.ErrTooLarge},
		{"a title of 257 runes", forge.NewIssue{Repo: repoID, Title: strings.Repeat("é", 257)}, key1, forge.ErrInvalid},
		{"no title", forge.NewIssue{Repo: repoID}, key1, forge.ErrInvalid},
		{"a bad label", forge.NewIssue{Repo: repoID, Title: "t", Labels: []string{"a,b"}}, key1, forge.ErrInvalid},
		{"a bad type", forge.NewIssue{Repo: repoID, Title: "t", Type: "a,b"}, key1, forge.ErrInvalid},
		{"a negative parent", forge.NewIssue{Repo: repoID, Title: "t", Parent: -1}, key1, forge.ErrInvalid},
		{"no repo", forge.NewIssue{Repo: "x", Title: "t"}, key1, forge.ErrNotFound},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			t.Parallel()
			s, c := newSim(t)
			_, err := c.CreateIssue(t.Context(), tt.in, tt.key)
			isErr(t, err, tt.want)
			if n := s.f.total(); n != 0 {
				t.Fatalf("requests = %d, want none", n)
			}
		})
	}
	// A body of exactly the bound is accepted, and the marker still fits under GitHub's own limit.
	s, c := newSim(t)
	exact := strings.Repeat("x", forge.MaxIssueBodyBytes)
	if _, err := c.CreateIssue(t.Context(), forge.NewIssue{Repo: repoID, Title: "t", Body: exact}, key1); err != nil {
		t.Fatalf("CreateIssue(maximal body) error = %v", err)
	}
	if n := len(s.get(1).Body); n > 65536 {
		t.Fatalf("stored body of %d bytes, over GitHub's limit", n)
	}
}

func TestCreateIssue_AnswerVerifiedAndRepaired(t *testing.T) { // INTG-1 SEC-10
	t.Parallel()
	t.Run("dropped labels are repaired", func(t *testing.T) {
		t.Parallel()
		s, c := newSim(t)
		s.dropLabels = true
		in := newIssueIn("t")
		in.Labels = []string{"area:x", "p1"}
		got, err := c.CreateIssue(t.Context(), in, key1)
		if err != nil {
			t.Fatal(err)
		}
		if diff := cmp.Diff([]string{"area:x", "p1"}, got.Labels); diff != "" {
			t.Fatalf("labels (-want +got):\n%s", diff)
		}
		if n := len(s.f.exact(http.MethodPost, repoAPI+"/issues/1/labels")); n != 1 {
			t.Fatalf("AddLabels calls = %d, want 1", n)
		}
	})
	t.Run("a dropped native type is repaired with a PATCH", func(t *testing.T) {
		t.Parallel()
		s, c := newSim(t)
		s.withTypes(simType{"Bug", true})
		s.dropType = true
		in := newIssueIn("t")
		in.Type = "bug"
		got, err := c.CreateIssue(t.Context(), in, key1)
		if err != nil || got.Type != "bug" {
			t.Fatalf("CreateIssue = %+v, %v, want the type repaired", got, err)
		}
		ps := s.f.patches()
		if len(ps) != 1 || ps[0].Body != `{"type":"Bug"}` {
			t.Fatalf("PATCHes = %+v, want one that sets Bug", ps)
		}
	})
	t.Run("a dropped type label is repaired and other classifications go", func(t *testing.T) {
		t.Parallel()
		s, c := newSim(t)
		s.dropLabels = true
		in := newIssueIn("t")
		in.Type = "bug"
		in.Labels = []string{"keep-me"}
		got, err := c.CreateIssue(t.Context(), in, key1)
		if err != nil || !slices.Contains(got.Labels, "type:bug") || !slices.Contains(got.Labels, "keep-me") {
			t.Fatalf("CreateIssue = %+v, %v", got, err)
		}
	})
	t.Run("a repair failure is returned", func(t *testing.T) {
		t.Parallel()
		s, c := newSim(t)
		s.dropLabels = true
		s.hook = func(w http.ResponseWriter, r *http.Request) bool {
			if r.Method == http.MethodPost && strings.HasSuffix(r.URL.EscapedPath(), "/labels") {
				simFail(w, http.StatusInternalServerError)
				return true
			}
			return false
		}
		in := newIssueIn("t")
		in.Labels = []string{"area:x"}
		if _, err := c.CreateIssue(t.Context(), in, key1); err == nil {
			t.Fatal("CreateIssue returned no error after a failed repair")
		}
	})
	for name, mutate := range map[string]func(*simIssue){
		"another author id": func(i *simIssue) { i.UserID = 99 },
		"a login mismatch":  func(i *simIssue) { i.Login = "other[bot]" },
		"a title mismatch":  func(i *simIssue) { i.Title += "!" },
		"a body mismatch":   func(i *simIssue) { i.Body += "!" },
	} {
		t.Run(name, func(t *testing.T) {
			t.Parallel()
			s, c := newSim(t)
			s.mutate = mutate
			_, err := c.CreateIssue(t.Context(), newIssueIn("t"), key1)
			isErr(t, err, forge.ErrIncomplete)
		})
	}
	t.Run("a parent is linked without moving anything", func(t *testing.T) {
		t.Parallel()
		s, c := newSim(t)
		parent := s.add(simIssue{})
		in := newIssueIn("t")
		in.Parent = parent
		got, err := c.CreateIssue(t.Context(), in, key1)
		if err != nil || got.Parent != parent {
			t.Fatalf("CreateIssue = %+v, %v, want it under %d", got, err, parent)
		}
		subs := s.f.exact(http.MethodPost, repoAPI+"/issues/1/sub_issues")
		if len(subs) != 1 {
			t.Fatalf("sub-issue POSTs = %d, want 1", len(subs))
		}
		m := bodyMap(t, subs[0])
		if m["replace_parent"] != false || m["sub_issue_id"] != float64(5002) {
			t.Fatalf("sub-issue body = %v, want replace_parent false and the child's database id", m)
		}
	})
}

func TestCreateIssue_FoundIsNotRepaired(t *testing.T) { // INTG-1
	t.Parallel()
	s, c := newSim(t)
	s.withTypes(simType{"Bug", true})
	parent := s.add(simIssue{})
	n := s.addBot("body", key1)
	s.get(n).Labels = []string{"person-label"}
	in := newIssueIn("t")
	in.Labels = []string{"area:x"}
	in.Type = "bug"
	got, err := c.CreateIssue(t.Context(), in, key1)
	if err != nil || got.Number != n || got.Type != "" || !slices.Equal(got.Labels, []string{"person-label"}) {
		t.Fatalf("CreateIssue(found) = %+v, %v, want the issue as it is", got, err)
	}
	if w := s.f.writes(); len(w) != 0 {
		t.Fatalf("writes = %+v, want none for a found issue", w)
	}
	in.Parent = 0
	read := repoAPI + "/issues/" + strconv.Itoa(n)
	before := len(s.f.exact(http.MethodGet, read))
	if _, err = c.CreateIssue(t.Context(), in, key1); err != nil {
		t.Fatal(err)
	}
	if reads := len(s.f.exact(http.MethodGet, read)) - before; reads != 1 {
		t.Fatalf("GETs of the found issue on a retry without a parent = %d, want 1", reads)
	}
	in.Parent = parent
	if _, err = c.CreateIssue(t.Context(), in, key1); err != nil {
		t.Fatal(err)
	}
	w := s.f.writes()
	if len(w) != 1 || w[0].Path != repoAPI+"/issues/1/sub_issues" {
		t.Fatalf("writes = %+v, want exactly one sub_issues POST", w)
	}
}

func TestCreateIssue_NativeTypeResolvedOnWrite(t *testing.T) { // INTG-1
	t.Parallel()
	tests := []struct {
		name       string
		setup      func(s *sim)
		wantType   string
		wantLabels []string
	}{
		{"an enabled type is sent by its own name", func(s *sim) { s.withTypes(simType{"Task", true}, simType{"Bug", true}) }, "Bug", nil},
		{"a disabled type is a label", func(s *sim) { s.withTypes(simType{"Bug", false}) }, "", []string{"type:bug"}},
		{"no types is a label", func(s *sim) { s.withTypes() }, "", []string{"type:bug"}},
		{"null issueTypes is a label", func(s *sim) { s.types = nil }, "", []string{"type:bug"}},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			t.Parallel()
			s, c := newSim(t)
			tt.setup(s)
			in := newIssueIn("t")
			in.Type = "bug"
			if _, err := c.CreateIssue(t.Context(), in, key1); err != nil {
				t.Fatal(err)
			}
			posts := s.f.exact(http.MethodPost, repoAPI+"/issues")
			if len(posts) != 1 {
				t.Fatalf("POSTs = %d", len(posts))
			}
			m := bodyMap(t, posts[0])
			typ, hasType := m["type"]
			if tt.wantType == "" && hasType || tt.wantType != "" && typ != tt.wantType {
				t.Fatalf("POST body = %v, want type %q", m, tt.wantType)
			}
			var labels []string
			if l, ok := m["labels"].([]any); ok {
				for _, x := range l {
					name, _ := x.(string)
					labels = append(labels, name)
				}
			}
			if diff := cmp.Diff(tt.wantLabels, labels); diff != "" {
				t.Fatalf("labels (-want +got):\n%s", diff)
			}
		})
	}
}

func TestUpdateIssueBody_KeepsFooter(t *testing.T) { // INTG-1 SEC-10
	t.Parallel()
	t.Run("the footer is kept", func(t *testing.T) {
		t.Parallel()
		s, c := newSim(t)
		n := s.addBot("old", key1)
		if err := c.UpdateIssueBody(t.Context(), repoID, n, "new body"); err != nil {
			t.Fatal(err)
		}
		if raw := s.get(n).Body; raw != "new body"+marker(key1) {
			t.Fatalf("body = %q", raw)
		}
		if got, ok, err := c.FindIssueByKey(t.Context(), repoID, key1); err != nil || ok {
			t.Fatalf("FindIssueByKey after an update = %+v, %v, %v, want (false, nil): an edited issue does not answer for its key", got, ok, err)
		}
	})
	t.Run("an issue with no footer gets none", func(t *testing.T) {
		t.Parallel()
		s, c := newSim(t)
		n := s.add(simIssue{UserID: 77, Login: botLogin, Kind: "Bot", Body: "old"})
		if err := c.UpdateIssueBody(t.Context(), repoID, n, "new body"); err != nil {
			t.Fatal(err)
		}
		if raw := s.get(n).Body; raw != "new body" {
			t.Fatalf("body = %q, want no marker restored", raw)
		}
	})
	t.Run("a footer of another repo is not kept", func(t *testing.T) {
		t.Parallel()
		s, c := newSim(t)
		n := s.add(simIssue{UserID: 77, Login: botLogin, Kind: "Bot", Body: "old" + strings.ReplaceAll(marker(key1), ":1000:", ":2000:")})
		if err := c.UpdateIssueBody(t.Context(), repoID, n, "new body"); err != nil {
			t.Fatal(err)
		}
		if raw := s.get(n).Body; raw != "new body" {
			t.Fatalf("body = %q, want the foreign marker dropped", raw)
		}
	})
	t.Run("a bot-authored pull request is invalid and unwritten", func(t *testing.T) { // INTG-1
		t.Parallel()
		s, c := newSim(t)
		n := s.add(simIssue{UserID: 77, Login: botLogin, Kind: "Bot", PR: true, Body: "pr"})
		isErr(t, c.UpdateIssueBody(t.Context(), repoID, n, "new"), forge.ErrInvalid)
		if p := s.f.patches(); len(p) != 0 || s.get(n).Body != "pr" {
			t.Fatalf("PATCHes = %+v, body %q, want no write", p, s.get(n).Body)
		}
	})
	t.Run("a person's issue is forbidden", func(t *testing.T) {
		t.Parallel()
		s, c := newSim(t)
		n := s.add(simIssue{Body: "theirs"})
		isErr(t, c.UpdateIssueBody(t.Context(), repoID, n, "mine"), forge.ErrForbidden)
		if p := s.f.patches(); len(p) != 0 || s.get(n).Body != "theirs" {
			t.Fatalf("PATCHes = %+v, body %q, want no write", p, s.get(n).Body)
		}
	})
	t.Run("an answer that differs is incomplete", func(t *testing.T) {
		t.Parallel()
		s, c := newSim(t)
		n := s.addBot("old", key1)
		s.hook = func(w http.ResponseWriter, r *http.Request) bool {
			if r.Method != http.MethodPatch {
				return false
			}
			m := s.get(n).json()
			m["body"] = "something else"
			simJSON(w, 200, m)
			return true
		}
		isErr(t, c.UpdateIssueBody(t.Context(), repoID, n, "new"), forge.ErrIncomplete)
	})
	t.Run("marker text and a long body are refused before any request", func(t *testing.T) {
		t.Parallel()
		s, c := newSim(t)
		n := s.addBot("old", key1)
		isErr(t, c.UpdateIssueBody(t.Context(), repoID, n, "x <!-- lightsout:issue-key:v1:1:k -->"), forge.ErrInvalid)
		isErr(t, c.UpdateIssueBody(t.Context(), repoID, n, strings.Repeat("x", forge.MaxIssueBodyBytes+1)), forge.ErrTooLarge)
		if s.f.total() != 0 {
			t.Fatalf("requests = %d, want none", s.f.total())
		}
	})
}

func TestSetIssueType_NativeLabelAndInaccessible(t *testing.T) { // INTG-1
	t.Parallel()
	t.Run("native is set and verified", func(t *testing.T) {
		t.Parallel()
		s, c := newSim(t)
		s.withTypes(simType{"Bug", true})
		n := s.add(simIssue{})
		mech, err := c.SetIssueType(t.Context(), repoID, n, "bug")
		if err != nil || mech != forge.TypeNative || s.get(n).Type != "Bug" {
			t.Fatalf("SetIssueType = %v, %v, type %q", mech, err, s.get(n).Type)
		}
		if p := s.f.patches(); len(p) != 1 || p[0].Body != `{"type":"Bug"}` {
			t.Fatalf("PATCHes = %+v", p)
		}
	})
	t.Run("already set writes nothing", func(t *testing.T) {
		t.Parallel()
		s, c := newSim(t)
		s.withTypes(simType{"Bug", true})
		n := s.add(simIssue{Type: "Bug"})
		if mech, err := c.SetIssueType(t.Context(), repoID, n, "BUG"); err != nil || mech != forge.TypeNative {
			t.Fatalf("SetIssueType = %v, %v", mech, err)
		}
		if w := s.f.writes(); len(w) != 0 {
			t.Fatalf("writes = %+v, want none", w)
		}
	})
	t.Run("unsupported falls back to a label and removes the other classification", func(t *testing.T) {
		t.Parallel()
		s, c := newSim(t)
		n := s.add(simIssue{Labels: []string{"TYPE:Task", "type:security"}})
		mech, err := c.SetIssueType(t.Context(), repoID, n, "bug")
		if err != nil || mech != forge.TypeLabel {
			t.Fatalf("SetIssueType = %v, %v", mech, err)
		}
		if diff := cmp.Diff([]string{"type:security", "type:bug"}, s.get(n).Labels); diff != "" {
			t.Fatalf("labels (-want +got):\n%s", diff)
		}
		dels := s.f.calls(http.MethodDelete, repoAPI)
		if len(dels) != 1 || dels[0].Path != repoAPI+"/issues/1/labels/TYPE:Task" {
			t.Fatalf("DELETEs = %+v, want only TYPE:Task by its exact name", dels)
		}
	})
	t.Run("a pull request is invalid with no other request", func(t *testing.T) {
		t.Parallel()
		s, c := newSim(t)
		n := s.add(simIssue{PR: true})
		_, err := c.SetIssueType(t.Context(), repoID, n, "bug")
		isErr(t, err, forge.ErrInvalid)
		if s.f.total() != 1 {
			t.Fatalf("requests = %v, want only the read of the issue", s.f.requests())
		}
	})
}

// answerPatches makes every PATCH answer through fn.
func answerPatches(s *sim, fn func(w http.ResponseWriter)) {
	s.hook = func(w http.ResponseWriter, r *http.Request) bool {
		if r.Method != http.MethodPatch {
			return false
		}
		fn(w)
		return true
	}
}

func noLabelPosts(t *testing.T, s *sim) {
	t.Helper()
	if posts := s.f.calls(http.MethodPost, repoAPI+"/issues/1/labels"); len(posts) != 0 {
		t.Fatalf("label POSTs = %+v, want none", posts)
	}
}

func TestSetIssueType_LabelFallbackClearsNativeClassification(t *testing.T) { // INTG-1
	t.Parallel()
	typePatches := func(s *sim) []recordedReq {
		var out []recordedReq
		for _, p := range s.f.patches() {
			if strings.Contains(p.Body, `"type"`) {
				out = append(out, p)
			}
		}
		return out
	}
	t.Run("a native Feature is cleared before the label", func(t *testing.T) {
		t.Parallel()
		s, c := newSim(t)
		s.withTypes(simType{"Feature", true}, simType{"Task", false})
		n := s.add(simIssue{Type: "Feature"})
		mech, err := c.SetIssueType(t.Context(), repoID, n, "task")
		if err != nil || mech != forge.TypeLabel {
			t.Fatalf("SetIssueType = %v, %v, want the label", mech, err)
		}
		got, err := c.GetIssue(t.Context(), repoID, n)
		if err != nil || got.Type != "" || !slices.Equal(got.Labels, []string{"type:task"}) {
			t.Fatalf("issue = %+v, %v, want no native type and the one label", got, err)
		}
		if p := typePatches(s); len(p) != 1 || p[0].Body != `{"type":null}` {
			t.Fatalf("type PATCHes = %+v, want exactly one null", p)
		}
	})
	t.Run("a native Epic is left alone", func(t *testing.T) {
		t.Parallel()
		s, c := newSim(t)
		n := s.add(simIssue{Type: "Epic"})
		mech, err := c.SetIssueType(t.Context(), repoID, n, "task")
		if err != nil || mech != forge.TypeLabel {
			t.Fatalf("SetIssueType = %v, %v", mech, err)
		}
		if p := typePatches(s); len(p) != 0 || s.get(n).Type != "Epic" || !slices.Equal(s.get(n).Labels, []string{"type:task"}) {
			t.Fatalf("type PATCHes = %+v, type %q, labels %v, want the Epic kept and the label added", p, s.get(n).Type, s.get(n).Labels)
		}
	})
	t.Run("an answer that still shows a type adds no label", func(t *testing.T) {
		t.Parallel()
		s, c := newSim(t)
		n := s.add(simIssue{Type: "Feature"})
		answerPatches(s, func(w http.ResponseWriter) { simJSON(w, 200, s.get(n).json()) })
		_, err := c.SetIssueType(t.Context(), repoID, n, "task")
		isErr(t, err, forge.ErrIncomplete)
		noLabelPosts(t, s)
	})
	t.Run("a failed clear adds no label", func(t *testing.T) {
		t.Parallel()
		s, c := newSim(t)
		n := s.add(simIssue{Type: "Feature"})
		answerPatches(s, func(w http.ResponseWriter) { simFail(w, http.StatusBadGateway) })
		if _, err := c.SetIssueType(t.Context(), repoID, n, "task"); err == nil {
			t.Fatal("SetIssueType = nil, want an error")
		}
		noLabelPosts(t, s)
	})
}

// answerTypes makes the issue types query, and only it, answer ans.
func answerTypes(s *sim, ans string) {
	s.hook = func(w http.ResponseWriter, r *http.Request) bool {
		if r.URL.Path != "/graphql" || !strings.Contains(peekBody(r), "issueTypes") {
			return false
		}
		w.Header().Set("Content-Type", "application/json")
		_, _ = w.Write([]byte(ans))
		return true
	}
}

func TestResolveType_GHESWithoutIssueTypes(t *testing.T) { // INTG-1
	t.Parallel()
	const undefinedField = `{"message":"Field 'issueTypes' doesn't exist on type 'Repository'","extensions":{"code":"undefinedField","typeName":"Repository","fieldName":"issueTypes"},"path":["query","repository","issueTypes"]}`
	t.Run("a missing field is unsupported", func(t *testing.T) {
		t.Parallel()
		s, c := newSim(t)
		answerTypes(s, `{"errors":[`+undefinedField+`]}`)
		n := s.add(simIssue{})
		mech, err := c.SetIssueType(t.Context(), repoID, n, "feature")
		if err != nil || mech != forge.TypeLabel || !slices.Equal(s.get(n).Labels, []string{"type:feature"}) {
			t.Fatalf("SetIssueType = %v, %v, labels %v, want the label", mech, err, s.get(n).Labels)
		}
		in := newIssueIn("t")
		in.Type = "feature"
		if _, err = c.CreateIssue(t.Context(), in, key1); err != nil {
			t.Fatal(err)
		}
		posts := s.f.exact(http.MethodPost, repoAPI+"/issues")
		if len(posts) != 1 {
			t.Fatalf("POSTs = %d, want 1", len(posts))
		}
		m := bodyMap(t, posts[0])
		if _, has := m["type"]; has || !slices.Equal(anyStrings(m["labels"]), []string{"type:feature"}) {
			t.Fatalf("create body = %v, want the type:feature label and no type field", m)
		}
	})
	other := func(typeName, field string) string {
		return `{"message":"x","extensions":{"code":"undefinedField","typeName":"` + typeName + `","fieldName":"` + field + `"}}`
	}
	for name, ans := range map[string]string{
		"another type":                 `{"errors":[` + other("IssueType", "isEnabled") + `]}`,
		"another field":                `{"errors":[` + other("Repository", "databaseId") + `]}`,
		"mixed with an internal error": `{"errors":[` + undefinedField + `,{"type":"INTERNAL","path":["repository"]}]}`,
		"a non-null repository":        `{"data":{"repository":{"databaseId":1000,"issueTypes":null}},"errors":[` + undefinedField + `]}`,
	} {
		t.Run(name+" stays incomplete", func(t *testing.T) {
			t.Parallel()
			s, c := newSim(t)
			answerTypes(s, ans)
			n := s.add(simIssue{})
			_, err := c.SetIssueType(t.Context(), repoID, n, "feature")
			isErr(t, err, forge.ErrIncomplete)
			in := newIssueIn("t")
			in.Type = "feature"
			_, err = c.CreateIssue(t.Context(), in, key1)
			isErr(t, err, forge.ErrIncomplete)
			if w := s.f.writes(); len(w) != 0 {
				t.Fatalf("writes = %+v, want none", w)
			}
		})
	}
}

func anyStrings(v any) []string {
	var out []string
	if xs, ok := v.([]any); ok {
		for _, x := range xs {
			if str, ok := x.(string); ok {
				out = append(out, str)
			}
		}
	}
	return out
}

func TestClearIssueType(t *testing.T) { // INTG-1
	t.Parallel()
	t.Run("a native Bug is cleared with a JSON null", func(t *testing.T) {
		t.Parallel()
		s, c := newSim(t)
		n := s.add(simIssue{Type: "Bug"})
		if err := c.ClearIssueType(t.Context(), repoID, n); err != nil {
			t.Fatal(err)
		}
		if p := s.f.patches(); len(p) != 1 || p[0].Body != `{"type":null}` || s.get(n).Type != "" {
			t.Fatalf("PATCHes = %+v, type %q, want one explicit null", p, s.get(n).Type)
		}
	})
	t.Run("a native Epic stays while the labels go", func(t *testing.T) {
		t.Parallel()
		s, c := newSim(t)
		n := s.add(simIssue{Type: "Epic", Labels: []string{"type:BUG", "type:security"}})
		if err := c.ClearIssueType(t.Context(), repoID, n); err != nil {
			t.Fatal(err)
		}
		if p := s.f.patches(); len(p) != 0 || s.get(n).Type != "Epic" {
			t.Fatalf("PATCHes = %+v, type %q, want the Epic left alone", p, s.get(n).Type)
		}
		if diff := cmp.Diff([]string{"type:security"}, s.get(n).Labels); diff != "" {
			t.Fatalf("labels (-want +got):\n%s", diff)
		}
	})
	t.Run("in a label repo only the three labels go", func(t *testing.T) {
		t.Parallel()
		s, c := newSim(t)
		n := s.add(simIssue{Labels: []string{"type:feature", "TYPE:Task", "type:bug", "type:security", "bug"}})
		if err := c.ClearIssueType(t.Context(), repoID, n); err != nil {
			t.Fatal(err)
		}
		if diff := cmp.Diff([]string{"type:security", "bug"}, s.get(n).Labels); diff != "" {
			t.Fatalf("labels (-want +got):\n%s", diff)
		}
	})
	t.Run("nothing to clear is no write", func(t *testing.T) {
		t.Parallel()
		s, c := newSim(t)
		n := s.add(simIssue{Labels: []string{"type:security"}})
		if err := c.ClearIssueType(t.Context(), repoID, n); err != nil {
			t.Fatal(err)
		}
		if w := s.f.writes(); len(w) != 0 {
			t.Fatalf("writes = %+v, want none", w)
		}
	})
	t.Run("a pull request is invalid", func(t *testing.T) {
		t.Parallel()
		s, c := newSim(t)
		n := s.add(simIssue{PR: true, Labels: []string{"type:bug"}})
		isErr(t, c.ClearIssueType(t.Context(), repoID, n), forge.ErrInvalid)
		if w := s.f.writes(); len(w) != 0 {
			t.Fatalf("writes = %+v, want none", w)
		}
	})
}

func TestAddSubIssue_NeverMoves(t *testing.T) { // INTG-1
	t.Parallel()
	ours := apiRepo + "/issues/1"
	subPosts := func(s *sim) int { return len(s.f.calls(http.MethodPost, repoAPI+"/issues/1/sub_issues")) }
	t.Run("already linked writes nothing", func(t *testing.T) {
		t.Parallel()
		s, c := newSim(t)
		s.add(simIssue{})
		child := s.add(simIssue{Parent: ours})
		if err := c.AddSubIssue(t.Context(), repoID, 1, child); err != nil || subPosts(s) != 0 {
			t.Fatalf("AddSubIssue = %v, POSTs %d, want nil and none", err, subPosts(s))
		}
	})
	t.Run("another parent is a conflict", func(t *testing.T) {
		t.Parallel()
		s, c := newSim(t)
		s.add(simIssue{})
		s.add(simIssue{})
		child := s.add(simIssue{Parent: apiRepo + "/issues/2"})
		isErr(t, c.AddSubIssue(t.Context(), repoID, 1, child), forge.ErrConflict)
		if len(s.f.writes()) != 0 {
			t.Fatalf("writes = %+v, want none", s.f.writes())
		}
	})
	t.Run("a parent in another repo is a conflict", func(t *testing.T) {
		t.Parallel()
		s, c := newSim(t)
		s.add(simIssue{})
		child := s.add(simIssue{Parent: "https://api.github.com/repos/other/app/issues/1"})
		isErr(t, c.AddSubIssue(t.Context(), repoID, 1, child), forge.ErrConflict)
		if len(s.f.writes()) != 0 {
			t.Fatalf("writes = %+v, want none", s.f.writes())
		}
	})
	t.Run("self-parenting is invalid with no request", func(t *testing.T) {
		t.Parallel()
		s, c := newSim(t)
		s.add(simIssue{})
		isErr(t, c.AddSubIssue(t.Context(), repoID, 1, 1), forge.ErrInvalid)
		if s.f.total() != 0 {
			t.Fatalf("requests = %d, want none", s.f.total())
		}
	})
	t.Run("the body carries the child's database id and replace_parent false", func(t *testing.T) {
		t.Parallel()
		s, c := newSim(t)
		s.add(simIssue{})
		child := s.add(simIssue{})
		if err := c.AddSubIssue(t.Context(), repoID, 1, child); err != nil {
			t.Fatal(err)
		}
		posts := s.f.calls(http.MethodPost, repoAPI+"/issues/1/sub_issues")
		if len(posts) != 1 || posts[0].Body != `{"sub_issue_id":5002,"replace_parent":false}` {
			t.Fatalf("POSTs = %+v", posts)
		}
	})
	t.Run("a pull request is invalid", func(t *testing.T) {
		t.Parallel()
		s, c := newSim(t)
		s.add(simIssue{PR: true})
		child := s.add(simIssue{})
		isErr(t, c.AddSubIssue(t.Context(), repoID, 1, child), forge.ErrInvalid)
	})
	t.Run("a missing child is not found", func(t *testing.T) {
		t.Parallel()
		s, c := newSim(t)
		s.add(simIssue{})
		isErr(t, c.AddSubIssue(t.Context(), repoID, 1, 99), forge.ErrNotFound)
	})
}

func TestIssueWrites_NeedFactory(t *testing.T) { // INTG-1, SEC-10
	t.Parallel()
	type op struct {
		name string
		keys bool // needs the bot login as well
		do   func(c *github.Client) error
	}
	ctx := t.Context()
	ops := []op{
		{"CreateIssue", true, func(c *github.Client) error { _, err := c.CreateIssue(ctx, newIssueIn("t"), key1); return err }},
		{"FindIssueByKey", true, func(c *github.Client) error { _, _, err := c.FindIssueByKey(ctx, repoID, key1); return err }},
		{"UpdateIssueBody", false, func(c *github.Client) error { return c.UpdateIssueBody(ctx, repoID, 1, "b") }},
		{"SetIssueType", false, func(c *github.Client) error { _, err := c.SetIssueType(ctx, repoID, 1, "bug"); return err }},
		{"ClearIssueType", false, func(c *github.Client) error { return c.ClearIssueType(ctx, repoID, 1) }},
		{"AddSubIssue", false, func(c *github.Client) error { return c.AddSubIssue(ctx, repoID, 1, 2) }},
	}
	for _, o := range ops {
		t.Run(o.name+" without the bot ID", func(t *testing.T) {
			t.Parallel()
			s, _ := newSim(t)
			c := s.f.client(func(cfg *github.Config) { cfg.Factory = github.Factory{AppID: "9", BotLogin: botLogin} })
			if err := o.do(c); err == nil || s.f.total() != 0 {
				t.Fatalf("%s = %v with %d requests, want an error and none", o.name, err, s.f.total())
			}
		})
		if !o.keys {
			continue
		}
		t.Run(o.name+" without the bot login", func(t *testing.T) {
			t.Parallel()
			s, _ := newSim(t)
			c := s.f.client(func(cfg *github.Config) { cfg.Factory = github.Factory{AppID: "9", BotID: botID} })
			if err := o.do(c); err == nil || s.f.total() != 0 {
				t.Fatalf("%s = %v with %d requests, want an error and none", o.name, err, s.f.total())
			}
		})
	}
}

func TestSetIssueType_UnreadableTypesNeverWrite(t *testing.T) { // INTG-1
	t.Parallel()
	cases := map[string]struct {
		setup func(s *sim)
		want  error
	}{
		"403": {func(s *sim) { s.f.status("/graphql", 403, `{"message":"no"}`, nil) }, forge.ErrForbidden},
		"a field error": {func(s *sim) {
			s.f.json("/graphql", `{"data":{"repository":null},"errors":[{"type":"INTERNAL","path":["repository","issueTypes"]}]}`)
		}, forge.ErrIncomplete},
		"another repository": {func(s *sim) { s.f.json("/graphql", `{"data":{"repository":{"databaseId":2000,"issueTypes":null}}}`) }, forge.ErrIncomplete},
		"a total over the nodes": {func(s *sim) {
			s.f.json("/graphql", `{"data":{"repository":{"databaseId":1000,"issueTypes":{"totalCount":3,"nodes":[{"name":"Bug","isEnabled":true}]}}}}`)
		}, forge.ErrIncomplete},
		"a null repository": {func(s *sim) { s.f.json("/graphql", `{"data":{"repository":null}}`) }, forge.ErrNotFound},
	}
	for name, tc := range cases {
		t.Run(name, func(t *testing.T) {
			t.Parallel()
			s, c := newSim(t)
			n := s.add(simIssue{Labels: []string{"type:task"}})
			tc.setup(s)
			mech, err := c.SetIssueType(t.Context(), repoID, n, "bug")
			isErr(t, err, tc.want)
			if mech != forge.TypeMechanismUnknown {
				t.Fatalf("mechanism = %v, want unknown", mech)
			}
			if w := s.f.writes(); len(w) != 0 {
				t.Fatalf("writes = %+v, want none", w)
			}
		})
	}
}

// A 404 on the sub_issues route is "unsupported" only if both issues still read as before (split from
// TestAddSubIssue_RefusalsAreReadBack for its size).
func TestAddSubIssue_404ReadsTheParentAgain(t *testing.T) { // INTG-1
	t.Parallel()
	t.Run("a 404 and then a deleted parent is not found, not unsupported", func(t *testing.T) {
		t.Parallel()
		s, c := newSim(t)
		s.add(simIssue{})
		s.add(simIssue{})
		deleted := false
		s.hook = func(w http.ResponseWriter, r *http.Request) bool {
			switch {
			case r.Method == http.MethodPost && strings.HasSuffix(r.URL.EscapedPath(), "/sub_issues"):
				deleted = true
				simFail(w, http.StatusNotFound)
				return true
			case deleted && r.Method == http.MethodGet && r.URL.EscapedPath() == repoAPI+"/issues/1":
				simFail(w, http.StatusNotFound)
				return true
			}
			return false
		}
		err := c.AddSubIssue(t.Context(), repoID, 1, 2)
		isErr(t, err, forge.ErrNotFound)
		if errors.Is(err, forge.ErrUnsupported) {
			t.Fatalf("AddSubIssue = %v, a deleted parent is not a missing route", err)
		}
	})
	t.Run("a 404 and then another parent node is incomplete", func(t *testing.T) {
		t.Parallel()
		s, c := newSim(t)
		s.add(simIssue{})
		s.add(simIssue{})
		swapped := false
		s.hook = func(w http.ResponseWriter, r *http.Request) bool {
			switch {
			case r.Method == http.MethodPost && strings.HasSuffix(r.URL.EscapedPath(), "/sub_issues"):
				swapped = true
				simFail(w, http.StatusNotFound)
				return true
			case swapped && r.Method == http.MethodGet && r.URL.EscapedPath() == repoAPI+"/issues/1":
				rec := httptest.NewRecorder()
				s.serveReal(rec, r)
				var m map[string]any
				if err := json.Unmarshal(rec.Body.Bytes(), &m); err != nil {
					t.Error(err)
				}
				m["node_id"] = "I_other"
				simJSON(w, 200, m)
				return true
			}
			return false
		}
		err := c.AddSubIssue(t.Context(), repoID, 1, 2)
		isErr(t, err, forge.ErrIncomplete)
		if errors.Is(err, forge.ErrUnsupported) {
			t.Fatalf("AddSubIssue = %v, another parent is not a missing route", err)
		}
	})
}

func TestAddSubIssue_RefusalsAreReadBack(t *testing.T) { // INTG-1
	t.Parallel()
	ours := apiRepo + "/issues/1"
	refuse := func(s *sim, code int, before func(child *simIssue)) {
		s.hook = func(w http.ResponseWriter, r *http.Request) bool {
			if r.Method != http.MethodPost || !strings.HasSuffix(r.URL.EscapedPath(), "/sub_issues") {
				return false
			}
			if before != nil {
				before(s.get(2))
			}
			simFail(w, code)
			return true
		}
	}
	t.Run("a 422 is read back", func(t *testing.T) {
		t.Parallel()
		cases := map[string]struct {
			before func(*simIssue)
			want   error
		}{
			"under our parent":  {func(c *simIssue) { c.Parent = ours }, nil},
			"under another one": {func(c *simIssue) { c.Parent = apiRepo + "/issues/3" }, forge.ErrConflict},
			"under no parent":   {nil, forge.ErrInvalid},
		}
		for name, tc := range cases {
			t.Run(name, func(t *testing.T) {
				t.Parallel()
				s, c := newSim(t)
				s.add(simIssue{})
				s.add(simIssue{})
				s.add(simIssue{})
				refuse(s, http.StatusUnprocessableEntity, tc.before)
				err := c.AddSubIssue(t.Context(), repoID, 1, 2)
				if tc.want == nil && err != nil || tc.want != nil && !errors.Is(err, tc.want) {
					t.Fatalf("AddSubIssue = %v, want %v", err, tc.want)
				}
			})
		}
	})
	t.Run("a 404 on the route is unsupported", func(t *testing.T) {
		t.Parallel()
		s, c := newSim(t)
		s.add(simIssue{})
		s.add(simIssue{})
		refuse(s, http.StatusNotFound, nil)
		isErr(t, c.AddSubIssue(t.Context(), repoID, 1, 2), forge.ErrUnsupported)
	})
	t.Run("a 404 and then our parent is a success", func(t *testing.T) {
		t.Parallel()
		s, c := newSim(t)
		s.add(simIssue{})
		s.add(simIssue{})
		refuse(s, http.StatusNotFound, func(c *simIssue) { c.Parent = ours })
		if err := c.AddSubIssue(t.Context(), repoID, 1, 2); err != nil {
			t.Fatal(err)
		}
	})
	t.Run("a 403 is forbidden", func(t *testing.T) {
		t.Parallel()
		s, c := newSim(t)
		s.add(simIssue{})
		s.add(simIssue{})
		refuse(s, http.StatusForbidden, nil)
		isErr(t, c.AddSubIssue(t.Context(), repoID, 1, 2), forge.ErrForbidden)
	})
	t.Run("a 201 that does not link is incomplete", func(t *testing.T) {
		t.Parallel()
		s, c := newSim(t)
		s.add(simIssue{})
		s.add(simIssue{})
		s.hook = func(w http.ResponseWriter, r *http.Request) bool {
			if r.Method != http.MethodPost || !strings.HasSuffix(r.URL.EscapedPath(), "/sub_issues") {
				return false
			}
			simJSON(w, 201, s.get(1).json())
			return true
		}
		isErr(t, c.AddSubIssue(t.Context(), repoID, 1, 2), forge.ErrIncomplete)
	})
}

// editAfterListing lets the first nodes query (the listing's edit check) pass and edits issue n before the next one, as a
// person would between the listing and the verified read.
func (s *sim) editAfterListing(n int, body string) {
	graphqls := 0
	s.hook = func(_ http.ResponseWriter, r *http.Request) bool {
		if r.URL.Path != "/graphql" || strings.Contains(peekBody(r), "issueTypes") {
			return false
		}
		graphqls++
		if graphqls == 2 {
			s.edit(n, body)
		}
		return false
	}
}

func TestKeyLookup_EditBetweenListingAndReadIsRefused(t *testing.T) { // SEC-10, SEC-11
	t.Parallel()
	edits := map[string]string{
		"attacker text":              "attacker text",
		"an edit that keeps the key": "x" + marker(key1),
	}
	for name, body := range edits {
		t.Run("find: "+name, func(t *testing.T) {
			t.Parallel()
			s, c := newSim(t)
			n := s.addBot("x", key1)
			s.editAfterListing(n, body)
			got, ok, err := c.FindIssueByKey(t.Context(), repoID, key1)
			isErr(t, err, forge.ErrIncomplete)
			if ok || got.Body != "" {
				t.Fatalf("FindIssueByKey = %+v, %v, want nothing", got, ok)
			}
		})
		t.Run("create: "+name, func(t *testing.T) {
			t.Parallel()
			s, c := newSim(t)
			parent := s.add(simIssue{Body: "epic"})
			n := s.addBot("x", key1)
			s.editAfterListing(n, body)
			in := newIssueIn("t")
			in.Parent = parent
			got, err := c.CreateIssue(t.Context(), in, key1)
			isErr(t, err, forge.ErrIncomplete)
			if got.Body != "" || strings.Contains(err.Error(), "attacker") {
				t.Fatalf("CreateIssue leaked issue text: %+v, %v", got, err)
			}
			if p := s.f.issuePosts(); p != 0 {
				t.Fatalf("issue POSTs = %d, want none", p)
			}
			if subs := s.f.calls(http.MethodPost, repoAPI+"/issues/"); len(subs) != 0 {
				t.Fatalf("POSTs under issues = %+v, want none", subs)
			}
			if p := s.get(n).Parent; p != "" {
				t.Fatalf("the edited issue was linked under %q", p)
			}
		})
	}
}

// changeDirectRead lets the listing and its nodes check pass and changes the direct REST read of issue n, the one
// readJoined makes, by fn.
func (s *sim) changeDirectRead(n int, fn func(m map[string]any)) {
	path := repoAPI + "/issues/" + strconv.Itoa(n)
	s.hook = func(w http.ResponseWriter, r *http.Request) bool {
		if r.Method != http.MethodGet || r.URL.EscapedPath() != path {
			return false
		}
		rec := httptest.NewRecorder()
		s.serveReal(rec, r)
		var m map[string]any
		if err := json.Unmarshal(rec.Body.Bytes(), &m); err != nil {
			s.t.Error(err)
		}
		fn(m)
		simJSON(w, 200, m)
		return true
	}
}

func TestReadJoined_IdentityChangeIsRefused(t *testing.T) { // SEC-10, SEC-11
	t.Parallel()
	const secret = "secret issue text"
	cases := map[string]func(m map[string]any){
		"another node":   func(m map[string]any) { m["node_id"] = "I_other" },
		"another author": func(m map[string]any) { m["user"] = map[string]any{"id": 5, "login": "alice", "type": "User"} },
		"a pull request": func(m map[string]any) { m["pull_request"] = map[string]any{} },
	}
	for name, fn := range cases {
		t.Run("find: "+name, func(t *testing.T) {
			t.Parallel()
			s, c := newSim(t)
			n := s.addBot(secret, key1)
			s.changeDirectRead(n, fn)
			got, ok, err := c.FindIssueByKey(t.Context(), repoID, key1)
			isErr(t, err, forge.ErrIncomplete)
			if ok || !cmp.Equal(got, forge.Issue{}) || strings.Contains(err.Error(), secret) {
				t.Fatalf("FindIssueByKey = %+v, %v, %v, want nothing and no issue text", got, ok, err)
			}
		})
		t.Run("create: "+name, func(t *testing.T) {
			t.Parallel()
			s, c := newSim(t)
			parent := s.add(simIssue{Body: "epic"})
			n := s.addBot(secret, key1)
			s.changeDirectRead(n, fn)
			in := newIssueIn("t")
			in.Parent = parent
			got, err := c.CreateIssue(t.Context(), in, key1)
			isErr(t, err, forge.ErrIncomplete)
			if !cmp.Equal(got, forge.Issue{}) || strings.Contains(err.Error(), secret) {
				t.Fatalf("CreateIssue leaked issue text: %+v, %v", got, err)
			}
			if p := s.f.issuePosts(); p != 0 {
				t.Fatalf("issue POSTs = %d, want none", p)
			}
			if subs := s.f.calls(http.MethodPost, repoAPI+"/issues/"); len(subs) != 0 {
				t.Fatalf("POSTs under issues = %+v, want none", subs)
			}
		})
	}
}

// pagedListing serves the issue listing 100 to a page, newest first, with Link headers. onRead is called with the
// number of the read of page 1 before that read is served.
func (s *sim) pagedListing(onRead func(page1Reads int)) {
	page1 := 0
	s.hook = func(w http.ResponseWriter, r *http.Request) bool {
		if r.Method != http.MethodGet || r.URL.EscapedPath() != repoAPI+"/issues" {
			return false
		}
		page := 1
		if p := r.URL.Query().Get("page"); p != "" {
			page, _ = strconv.Atoi(p)
		}
		if page == 1 {
			page1++
			onRead(page1)
		}
		rec := httptest.NewRecorder()
		s.serveReal(rec, r)
		var all []json.RawMessage
		if err := json.Unmarshal(rec.Body.Bytes(), &all); err != nil {
			s.t.Error(err)
		}
		lo, hi := min((page-1)*100, len(all)), min(page*100, len(all))
		if hi < len(all) {
			next := *r.URL
			q := next.Query()
			q.Set("page", strconv.Itoa(page+1))
			next.RawQuery = q.Encode()
			w.Header().Set("Link", "<https://api.github.com"+next.RequestURI()+">; rel=\"next\"")
		}
		simJSON(w, 200, all[lo:hi])
		return true
	}
}

func TestFindIssueByKey_ListedTwiceIsOneIssue(t *testing.T) { // INTG-1
	t.Parallel()
	s, c := newSim(t)
	for i := range 101 {
		s.addBot("x", "k-"+strconv.Itoa(i+1))
	}
	s.pagedListing(func(int) {})
	paged := s.hook
	// Issue 2 ends page 1 and, as after a create between the page reads, begins page 2 again.
	s.hook = func(w http.ResponseWriter, r *http.Request) bool {
		if r.Method != http.MethodGet || r.URL.EscapedPath() != repoAPI+"/issues" || r.URL.Query().Get("page") != "2" {
			return paged(w, r)
		}
		rec := httptest.NewRecorder()
		paged(rec, r)
		var rest []any
		if err := json.Unmarshal(rec.Body.Bytes(), &rest); err != nil {
			t.Error(err)
		}
		s.mu.Lock()
		dup := s.issues[1].json()
		s.mu.Unlock()
		simJSON(w, 200, append([]any{dup}, rest...))
		return true
	}
	got, ok, err := c.FindIssueByKey(t.Context(), repoID, "k-2")
	if err != nil || !ok || got.Number != 2 {
		t.Fatalf("FindIssueByKey = %+v, %v, %v, want issue 2 once", got, ok, err)
	}
}

func TestFindIssueByKey_OnlyIdentityChangeFailsTheScan(t *testing.T) { // INTG-1
	t.Parallel()
	fill := func(s *sim) {
		for i := range 101 {
			s.addBot("x", "k-"+strconv.Itoa(i+1))
		}
	}
	t.Run("a label and an update on the newest issue", func(t *testing.T) {
		t.Parallel()
		s, c := newSim(t)
		fill(s)
		s.pagedListing(func(read int) {
			if read == 2 {
				s.mu.Lock()
				s.issues[100].Labels = append(s.issues[100].Labels, "late")
				s.issues[100].Title = "renamed"
				s.mu.Unlock()
			}
		})
		got, ok, err := c.FindIssueByKey(t.Context(), repoID, "k-1")
		if err != nil || !ok || got.Number != 1 {
			t.Fatalf("FindIssueByKey = %+v, %v, %v, want issue 1", got, ok, err)
		}
	})
	t.Run("a new bot issue is still refused, with no POST", func(t *testing.T) {
		t.Parallel()
		s, c := newSim(t)
		fill(s)
		s.pagedListing(func(read int) {
			if read == 2 {
				s.addBot("y", "other")
			}
		})
		_, ok, err := c.FindIssueByKey(t.Context(), repoID, "k-1")
		isErr(t, err, forge.ErrIncomplete)
		if ok {
			t.Fatal("found = true after the listing changed")
		}
		s2, c2 := newSim(t)
		fill(s2)
		s2.pagedListing(func(read int) {
			if read == 2 {
				s2.addBot("y", "other")
			}
		})
		_, err = c2.CreateIssue(t.Context(), newIssueIn("t"), "absent-key")
		isErr(t, err, forge.ErrIncomplete)
		if n := s2.f.issuePosts(); n != 0 {
			t.Fatalf("POSTs = %d, want none", n)
		}
	})
}

func TestIssueBody_InvalidUTF8(t *testing.T) { // SEC-1
	t.Parallel()
	s, c := newSim(t)
	n := s.addBot("x", key1)
	before := s.f.total()
	_, err := c.CreateIssue(t.Context(), forge.NewIssue{Repo: repoID, Title: "t", Body: "x\xff"}, key1)
	isErr(t, err, forge.ErrInvalid)
	isErr(t, c.UpdateIssueBody(t.Context(), repoID, n, "x\xff"), forge.ErrInvalid)
	if got := s.f.total(); got != before {
		t.Fatalf("requests = %d, want none", got-before)
	}
}
