// Copyright 2026 The Lightsout Authors
// SPDX-License-Identifier: Apache-2.0

package github_test

import (
	"encoding/json"
	"errors"
	"io"
	"net/http"
	"strconv"
	"strings"
	"sync/atomic"
	"testing"

	"github.com/google/go-cmp/cmp"

	"github.com/elliott-davis/lightsout/internal/forge"
	"github.com/elliott-davis/lightsout/internal/forge/github"
)

var factoryID = github.Factory{AppID: "77", BotID: "88"}

func (f *fixtureServer) writer() *github.Client {
	f.t.Helper()
	return f.client(func(c *github.Config) { c.Factory = factoryID })
}

func commentAnswer(userID int64, issue, body string) string {
	return `{"id":501,"node_id":"IC_1","user":{"id":` + strconv.FormatInt(userID, 10) + `,"login":"lightsout[bot]","type":"Bot"},"body":"` + body + `",` +
		`"created_at":"2026-06-01T12:00:00Z","issue_url":"https://x/repos/o/r/issues/` + issue + `","performed_via_github_app":{"id":77}}`
}

// INTG-1: post a comment on the issue, authored by the factory bot.
func TestCreateComment_AuthorMustBeFactoryBotByID_SEC10(t *testing.T) {
	t.Parallel()
	f := newFixtureServer(t)
	var got struct {
		Body string `json:"body"`
	}
	f.on(repoAPI+"/issues/7/comments", func(w http.ResponseWriter, r *http.Request) {
		if r.Method != http.MethodPost {
			t.Errorf("method %s", r.Method)
		}
		_ = json.NewDecoder(r.Body).Decode(&got)
		w.WriteHeader(http.StatusCreated)
		_, _ = w.Write([]byte(commentAnswer(88, "7", got.Body)))
	})
	cm, err := f.writer().CreateComment(t.Context(), repoID, 7, "hello")
	if err != nil {
		t.Fatal(err)
	}
	want := forge.Comment{
		ID: "501", Repo: repoID, Issue: 7, Author: forge.Actor{Forge: "github", ID: "88", Login: "lightsout[bot]", Kind: forge.ActorBot},
		Body: "hello", Created: cm.Created, Edit: forge.EditOriginal, ViaApp: "77",
	}
	if diff := cmp.Diff(want, cm); diff != "" || got.Body != "hello" {
		t.Errorf("comment mismatch (-want +got):\n%s\nsent %q", diff, got.Body)
	}
	// The same login with another account ID is not the factory.
	f.on(repoAPI+"/issues/7/comments", func(w http.ResponseWriter, _ *http.Request) {
		w.WriteHeader(http.StatusCreated)
		_, _ = w.Write([]byte(commentAnswer(99, "7", "hello")))
	})
	if _, err = f.writer().CreateComment(t.Context(), repoID, 7, "hello"); !errors.Is(err, forge.ErrIncomplete) {
		t.Errorf("same login, other ID: err = %v, want ErrIncomplete", err)
	}
	// A comment on another issue is not the answer to this request.
	f.on(repoAPI+"/issues/7/comments", func(w http.ResponseWriter, _ *http.Request) {
		w.WriteHeader(http.StatusCreated)
		_, _ = w.Write([]byte(commentAnswer(88, "8", "hello")))
	})
	if _, err = f.writer().CreateComment(t.Context(), repoID, 7, "hello"); !errors.Is(err, forge.ErrIncomplete) {
		t.Errorf("answer for another issue: err = %v", err)
	}
	// An answer whose body is not the one sent is not known to be unedited.
	f.on(repoAPI+"/issues/7/comments", func(w http.ResponseWriter, _ *http.Request) {
		w.WriteHeader(http.StatusCreated)
		_, _ = w.Write([]byte(commentAnswer(88, "7", "rewritten")))
	})
	cm, err = f.writer().CreateComment(t.Context(), repoID, 7, "hello")
	if err != nil || cm.Edit != forge.EditUnknown {
		t.Errorf("answer with another body: edit = %v, err = %v", cm.Edit, err)
	}
}

// INTG-1: post a comment on the issue, authored by the factory bot.
func TestCreateComment_InvalidBodyAndMissingIssue(t *testing.T) {
	t.Parallel()
	f := newFixtureServer(t)
	c := f.writer()
	for name, body := range map[string]string{"empty": "", "too long": strings.Repeat("a", 65537)} {
		if _, err := c.CreateComment(t.Context(), repoID, 7, body); !errors.Is(err, forge.ErrInvalid) {
			t.Errorf("%s: err = %v", name, err)
		}
	}
	if n := len(f.requests()); n != 0 {
		t.Errorf("%d requests for invalid bodies", n)
	}
	if _, err := c.CreateComment(t.Context(), repoID, 7, "x"); !errors.Is(err, forge.ErrNotFound) {
		t.Errorf("missing issue: err = %v, want ErrNotFound", err)
	}
}

// INTG-1: set labels on an issue.
func TestAddLabels_NoneSendsNoRequest(t *testing.T) {
	t.Parallel()
	f := newFixtureServer(t)
	if err := f.writer().AddLabels(t.Context(), repoID, 7); err != nil {
		t.Fatal(err)
	}
	if n := len(f.requests()); n != 0 {
		t.Errorf("%d requests", n)
	}
}

// INTG-1: set labels on an issue.
func TestAddLabels_InvalidLabelNoRequest(t *testing.T) {
	t.Parallel()
	f := newFixtureServer(t)
	for _, l := range []string{"", "a,b", "a\nb", "a\x00b", strings.Repeat("é", 51), "\xff"} {
		if err := f.writer().AddLabels(t.Context(), repoID, 7, "ok", l); !errors.Is(err, forge.ErrInvalid) {
			t.Errorf("label %q: err = %v", l, err)
		}
	}
	if n := len(f.requests()); n != 0 {
		t.Errorf("%d requests", n)
	}
	var got struct {
		Labels []string `json:"labels"`
	}
	f.on(repoAPI+"/issues/7/labels", func(w http.ResponseWriter, r *http.Request) {
		_ = json.NewDecoder(r.Body).Decode(&got)
		_, _ = w.Write([]byte(`[{"name":"a"},{"name":"` + strings.Repeat("é", 50) + `"}]`))
	})
	if err := f.writer().AddLabels(t.Context(), repoID, 7, "a", strings.Repeat("é", 50)); err != nil {
		t.Fatal(err)
	}
	if diff := cmp.Diff([]string{"a", strings.Repeat("é", 50)}, got.Labels); diff != "" {
		t.Errorf("labels sent (-want +got):\n%s", diff)
	}
}

// INTG-1: set labels on an issue.
func TestRemoveLabel_AbsentLabelIsNilMissingIssueNotFound(t *testing.T) {
	t.Parallel()
	f := newFixtureServer(t)
	f.status(repoAPI+"/issues/7/labels/gone", http.StatusNotFound, `{"message":"Label does not exist"}`, nil)
	f.json(repoAPI+"/issues/7", `{"number":7,"node_id":"I_7"}`)
	if err := f.writer().RemoveLabel(t.Context(), repoID, 7, "gone"); err != nil {
		t.Errorf("absent label: %v", err)
	}
	f.status(repoAPI+"/issues/8/labels/gone", http.StatusNotFound, `{"message":"Not Found"}`, nil)
	if err := f.writer().RemoveLabel(t.Context(), repoID, 8, "gone"); !errors.Is(err, forge.ErrNotFound) {
		t.Errorf("missing issue: err = %v", err)
	}
	var methods atomic.Value
	f.on(repoAPI+"/issues/7/labels/present", func(w http.ResponseWriter, r *http.Request) {
		methods.Store(r.Method)
		_, _ = w.Write([]byte(`[]`))
	})
	if err := f.writer().RemoveLabel(t.Context(), repoID, 7, "present"); err != nil || methods.Load() != http.MethodDelete {
		t.Errorf("present label: %v, %v", err, methods.Load())
	}
}

// INTG-1: set labels on an issue.
func TestRemoveLabel_FallbackStillShowsLabelIsIncomplete(t *testing.T) {
	t.Parallel()
	for name, status := range map[string]int{"404": http.StatusNotFound, "301 redirect": http.StatusMovedPermanently} {
		t.Run(name, func(t *testing.T) {
			t.Parallel()
			f := newFixtureServer(t)
			f.status(repoAPI+"/issues/7/labels/present", status, `{"message":"x"}`, nil)
			f.json(repoAPI+"/issues/7", `{"number":7,"labels":[{"name":"Present"}]}`)
			if err := f.writer().RemoveLabel(t.Context(), repoID, 7, "present"); !errors.Is(err, forge.ErrIncomplete) {
				t.Errorf("err = %v, want ErrIncomplete", err)
			}
		})
	}
}

// INTG-1: set labels on an issue.
func TestRemoveLabel_HostileLabelIsPathEscaped(t *testing.T) {
	t.Parallel()
	f := newFixtureServer(t)
	f.on(repoAPI+"/issues/7/labels/a%2Fb%3Fc%23d%20e", func(w http.ResponseWriter, _ *http.Request) {
		_, _ = w.Write([]byte(`[]`))
	})
	if err := f.writer().RemoveLabel(t.Context(), repoID, 7, "a/b?c#d e"); err != nil {
		t.Fatalf("err = %v; requests %v", err, f.requests())
	}
}

// INTG-1: set labels on an issue.
func TestLabels_DotSegmentsAndEscapesRefusedNoRequest_SEC11(t *testing.T) {
	t.Parallel()
	f := newFixtureServer(t)
	c := f.writer()
	for _, l := range []string{".", "..", "../x", "x/..", "a/../b", "./x", "a%2Fb", `a\b`} {
		if err := c.RemoveLabel(t.Context(), repoID, 7, l); !errors.Is(err, forge.ErrInvalid) {
			t.Errorf("RemoveLabel(%q): err = %v", l, err)
		}
		if err := c.AddLabels(t.Context(), repoID, 7, "ok", l); !errors.Is(err, forge.ErrInvalid) {
			t.Errorf("AddLabels(%q): err = %v", l, err)
		}
	}
	if n := len(f.requests()); n != 0 {
		t.Errorf("%d requests: %v", n, f.requests())
	}
	// An ordinary label with a slash and a space is escaped and sent.
	f.on(repoAPI+"/issues/7/labels/a%2Fb%20c", func(w http.ResponseWriter, _ *http.Request) {
		_, _ = w.Write([]byte(`[]`))
	})
	if err := c.RemoveLabel(t.Context(), repoID, 7, "a/b c"); err != nil {
		t.Errorf("ordinary label: err = %v; requests %v", err, f.requests())
	}
}

// INTG-1: set labels on an issue.
func TestAddLabels_AnswerMustListEveryLabel(t *testing.T) {
	t.Parallel()
	tests := []struct {
		name, answer string
		wantErr      bool
	}{
		{"label left out", `[{"name":"a"}]`, true},
		{"all present in another case", `[{"name":"A"},{"name":"B"},{"name":"other"}]`, false},
		{"not an array", `{"message":"x"}`, true},
		{"empty body", ``, true},
	}
	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			f := newFixtureServer(t)
			f.on(repoAPI+"/issues/7/labels", func(w http.ResponseWriter, _ *http.Request) {
				_, _ = w.Write([]byte(tc.answer))
			})
			err := f.writer().AddLabels(t.Context(), repoID, 7, "a", "b")
			if tc.wantErr != errors.Is(err, forge.ErrIncomplete) || (!tc.wantErr && err != nil) {
				t.Errorf("err = %v, wantErr %v", err, tc.wantErr)
			}
		})
	}
}

func TestWrites_NoFactoryIdentityFailBeforeRequest(t *testing.T) {
	t.Parallel()
	for name, fac := range map[string]github.Factory{
		"empty": {}, "no bot": {AppID: "77"}, "no app": {BotID: "88"}, "non numeric": {AppID: "app", BotID: "88"}, "login bot": {AppID: "77", BotID: "bot[bot]"},
	} {
		t.Run(name, func(t *testing.T) {
			t.Parallel()
			f := newFixtureServer(t)
			c := f.client(func(c *github.Config) { c.Factory = fac })
			ctx := t.Context()
			_, e1 := c.CreateComment(ctx, repoID, 7, "x")
			e2 := c.AddLabels(ctx, repoID, 7, "x")
			e3 := c.RemoveLabel(ctx, repoID, 7, "x")
			_, e4 := c.CreateCheckRun(ctx, repoID, forge.CheckRunInput{HeadSHA: sha1a, Name: "x", Status: forge.CheckQueued})
			_, e5 := c.UpdateCheckRun(ctx, repoID, "5", forge.CheckQueued, forge.ConclusionNone, nil)
			for i, err := range []error{e1, e2, e3, e4, e5} {
				if err == nil {
					t.Errorf("write %d succeeded without a factory identity", i)
				}
			}
			if n := len(f.requests()); n != 0 {
				t.Errorf("%d requests", n)
			}
		})
	}
}

func TestResolveBot_TypeAndLoginChecked(t *testing.T) {
	t.Parallel()
	f := newFixtureServer(t)
	f.on("/users/lightsout%5Bbot%5D", func(w http.ResponseWriter, _ *http.Request) {
		_, _ = io.WriteString(w, `{"id":88,"login":"Lightsout[bot]","type":"Bot"}`)
	})
	a, err := f.client().ResolveBot(t.Context(), "lightsout")
	if err != nil || a.ID != "88" || a.Kind != forge.ActorBot || a.Forge != "github" {
		t.Fatalf("ResolveBot = %+v, %v", a, err)
	}
	for name, body := range map[string]string{
		"user type":   `{"id":88,"login":"lightsout[bot]","type":"User"}`,
		"other login": `{"id":88,"login":"someone-else[bot]","type":"Bot"}`,
		"no id":       `{"id":0,"login":"lightsout[bot]","type":"Bot"}`,
	} {
		f.json("/users/lightsout%5Bbot%5D", body)
		if _, err := f.client().ResolveBot(t.Context(), "lightsout"); err == nil {
			t.Errorf("%s: accepted", name)
		}
	}
	// Folding is ASCII only: the Kelvin sign is not a "k".
	f.json("/users/kite%5Bbot%5D", `{"id":88,"login":"\u212aite[bot]","type":"Bot"}`)
	if _, err := f.client().ResolveBot(t.Context(), "kite"); err == nil {
		t.Error("a login with a non-ASCII fold was accepted")
	}
	if _, err := f.client().ResolveBot(t.Context(), ""); !errors.Is(err, forge.ErrInvalid) {
		t.Errorf("empty slug: %v", err)
	}
	// A slug cannot add a path segment.
	f.on("/users/a%2Fb%5Bbot%5D", func(w http.ResponseWriter, _ *http.Request) {
		_, _ = io.WriteString(w, `{"id":1,"login":"other[bot]","type":"Bot"}`)
	})
	if _, err := f.client().ResolveBot(t.Context(), "a/b"); err == nil {
		t.Error("a mismatched login for an escaped slug was accepted")
	}
}
