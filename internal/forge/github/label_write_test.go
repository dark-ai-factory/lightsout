// Copyright 2026 The Lightsout Authors
// SPDX-License-Identifier: Apache-2.0

package github_test

import (
	"errors"
	"io"
	"net/http"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"github.com/elliott-davis/lightsout/internal/forge/github"
)

const labelPrefix = "lightsout/"

// countingTransport answers 200 to everything and counts the requests that reach it.
type countingTransport struct{ n atomic.Int64 }

func (c *countingTransport) RoundTrip(*http.Request) (*http.Response, error) {
	c.n.Add(1)
	return &http.Response{StatusCode: http.StatusOK, Body: io.NopCloser(strings.NewReader("[]")), Header: http.Header{}}, nil
}

func newLabelWriter(t *testing.T, f *fixtureServer, label, read string) *github.LabelWriter {
	t.Helper()
	w, err := github.NewLabelWriter(github.LabelWriterConfig{
		BaseURL: f.srv.URL + "/", Tokens: staticToken(label), HTTPClient: f.srv.Client(), Clock: func() time.Time { return testNow },
		Reader:  f.client(func(c *github.Config) { c.Tokens = staticToken(read) }),
		Factory: factoryID, Prefix: labelPrefix,
	})
	if err != nil {
		t.Fatal(err)
	}
	return w
}

func TestLabelWriter_AddAndRemoveGoThroughTheLabelToken(t *testing.T) { // SEC-3
	t.Parallel()
	f := newFixtureServer(t)
	var auths []string
	record := func(r *http.Request) { auths = append(auths, r.Method+" "+r.Header.Get("Authorization")) }
	f.on(repoAPI+"/issues/7/labels", func(w http.ResponseWriter, r *http.Request) {
		record(r)
		_, _ = io.WriteString(w, `[{"name":"lightsout/passed"}]`)
	})
	f.on(repoAPI+"/issues/7/labels/lightsout%2Fpending", func(w http.ResponseWriter, r *http.Request) {
		record(r)
		_, _ = io.WriteString(w, `[]`)
	})
	w := newLabelWriter(t, f, "label-tok", "read-tok")
	if err := w.AddLabels(t.Context(), repoID, 7, "lightsout/passed"); err != nil {
		t.Fatal(err)
	}
	if err := w.RemoveLabel(t.Context(), repoID, 7, "lightsout/pending"); err != nil {
		t.Fatal(err)
	}
	want := []string{"POST Bearer label-tok", "DELETE Bearer label-tok"}
	if strings.Join(auths, "|") != strings.Join(want, "|") {
		t.Fatalf("requests = %v, want %v", auths, want)
	}
}

func TestLabelWriter_RemoveReadBackUsesTheReaderToken(t *testing.T) { // SEC-3
	t.Parallel()
	f := newFixtureServer(t)
	var issueAuth string
	f.status(repoAPI+"/issues/7/labels/lightsout%2Fgone", http.StatusNotFound, `{"message":"Label does not exist"}`, nil)
	f.on(repoAPI+"/issues/7", func(w http.ResponseWriter, r *http.Request) {
		issueAuth = r.Header.Get("Authorization")
		_, _ = io.WriteString(w, `{"number":7,"labels":[]}`)
	})
	w := newLabelWriter(t, f, "label-tok", "read-tok")
	if err := w.RemoveLabel(t.Context(), repoID, 7, "lightsout/gone"); err != nil {
		t.Fatal(err)
	}
	if issueAuth != "Bearer read-tok" {
		t.Fatalf("the read-back was sent with %q, want the reader's token", issueAuth)
	}
}

func TestLabelWriter_RefusesEverythingElseWithoutARequest(t *testing.T) { // SEC-3
	t.Parallel()
	const base = "http://api.example/"
	const labels = "/repositories/1000/issues/7/labels"
	for _, tc := range []struct {
		name, method, path, body string
		allowed                  bool
	}{
		{"add", http.MethodPost, labels, `{"labels":["lightsout/passed"]}`, true},
		{"remove", http.MethodDelete, labels + "/lightsout%2Fpassed", "", true},
		{"get issue", http.MethodGet, "/repositories/1000/issues/7", "", false},
		{"post comment", http.MethodPost, "/repositories/1000/issues/7/comments", `{"body":"x"}`, false},
		{"patch issue", http.MethodPatch, "/repositories/1000/issues/7", `{"state":"closed"}`, false},
		{"get labels", http.MethodGet, labels, "", false},
		{"put labels", http.MethodPut, labels, `{"labels":["lightsout/passed"]}`, false},
		{"post labels elsewhere", http.MethodPost, "/repositories/1000/labels", `{"labels":["lightsout/passed"]}`, false},
		{"post labels of a pull", http.MethodPost, "/repositories/1000/pulls/7/labels", `{"labels":["lightsout/passed"]}`, false},
		{"post labels with a suffix", http.MethodPost, labels + "/x", `{"labels":["lightsout/passed"]}`, false},
		{"unprefixed label in body", http.MethodPost, labels, `{"labels":["bug"]}`, false},
		{"one unprefixed of two", http.MethodPost, labels, `{"labels":["lightsout/a","bug"]}`, false},
		{"unprefixed label in path", http.MethodDelete, labels + "/bug", "", false},
		{"escaped prefix is unescaped before it is checked", http.MethodDelete, labels + "/%6Cightsout%2Fa", "", true},
		{"unknown body key", http.MethodPost, labels, `{"labels":["lightsout/a"],"x":1}`, false},
		{"duplicate key", http.MethodPost, labels, `{"labels":["lightsout/a"],"labels":["bug"]}`, false},
		{"case-variant key", http.MethodPost, labels, `{"Labels":["lightsout/a"]}`, false},
		{"empty labels", http.MethodPost, labels, `{"labels":[]}`, false},
		{"eleven labels", http.MethodPost, labels, `{"labels":["lightsout/1","lightsout/2","lightsout/3","lightsout/4","lightsout/5","lightsout/6","lightsout/7","lightsout/8","lightsout/9","lightsout/10","lightsout/11"]}`, false},
		{"trailing data", http.MethodPost, labels, `{"labels":["lightsout/a"]} {}`, false},
		{"non-string label", http.MethodPost, labels, `{"labels":[1]}`, false},
		{"delete with a body", http.MethodDelete, labels + "/lightsout%2Fa", `{}`, false},
		{"query string", http.MethodPost, labels + "?x=1", `{"labels":["lightsout/a"]}`, false},
		{"traversal in the removal segment", http.MethodDelete, labels + "/lightsout%2F..%2F..%2Fpulls%2F7", "", false},
		{"comma in the removal segment", http.MethodDelete, labels + "/lightsout%2Fa%2C", "", false},
		{"percent after unescaping", http.MethodDelete, labels + "/lightsout%2F%250A", "", false},
		{"traversal label in body", http.MethodPost, labels, `{"labels":["lightsout/../x"]}`, false},
		{"control character in body", http.MethodPost, labels, `{"labels":["lightsout/a\u0007"]}`, false},
		{"pull review approval", http.MethodPost, "/repositories/1000/pulls/7/reviews", `{"event":"APPROVE"}`, false},
		{"pull base change", http.MethodPatch, "/repositories/1000/pulls/7", `{"base":"x"}`, false},
		{"pull merge", http.MethodPut, "/repositories/1000/pulls/7/merge", "", false},
		{"pull review delete", http.MethodDelete, "/repositories/1000/pulls/7/reviews/1", "", false},
		{"non-numeric issue", http.MethodPost, "/repositories/1000/issues/x/labels", `{"labels":["lightsout/a"]}`, false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			inner := &countingTransport{}
			rt := github.LabelsOnlyTransport(inner, "/", labelPrefix)
			var body io.Reader
			if tc.body != "" {
				body = strings.NewReader(tc.body)
			}
			req, err := http.NewRequestWithContext(t.Context(), tc.method, base+strings.TrimPrefix(tc.path, "/"), body)
			if err != nil {
				t.Fatal(err)
			}
			resp, err := rt.RoundTrip(req)
			if resp != nil {
				_ = resp.Body.Close()
			}
			if tc.allowed {
				if err != nil || inner.n.Load() != 1 {
					t.Fatalf("RoundTrip = %v, requests %d, want it allowed", err, inner.n.Load())
				}
				return
			}
			if !errors.Is(err, github.ErrLabelWriterScope) || inner.n.Load() != 0 {
				t.Fatalf("RoundTrip = %v, requests %d, want the scope error and no request", err, inner.n.Load())
			}
		})
	}
}

func TestLabelWriter_PrefixlessLabelRefusedThroughTheClient(t *testing.T) { // SEC-3
	t.Parallel()
	f := newFixtureServer(t)
	w := newLabelWriter(t, f, "label-tok", "read-tok")
	if err := w.AddLabels(t.Context(), repoID, 7, "bug"); !errors.Is(err, github.ErrLabelWriterScope) {
		t.Fatalf("AddLabels = %v, want the scope error", err)
	}
	if err := w.RemoveLabel(t.Context(), repoID, 7, "bug"); !errors.Is(err, github.ErrLabelWriterScope) {
		t.Fatalf("RemoveLabel = %v, want the scope error", err)
	}
	if n := f.total(); n != 0 {
		t.Fatalf("%d requests reached the server", n)
	}
}

func TestNewLabelWriter_RequiresItsInputs(t *testing.T) { // SEC-3
	t.Parallel()
	f := newFixtureServer(t)
	good := github.LabelWriterConfig{
		BaseURL: f.srv.URL + "/", Tokens: staticToken("t"), Reader: f.client(), Clock: func() time.Time { return testNow },
		Factory: factoryID, Prefix: labelPrefix,
	}
	for name, mod := range map[string]func(*github.LabelWriterConfig){
		"no tokens": func(c *github.LabelWriterConfig) { c.Tokens = nil },
		"no reader": func(c *github.LabelWriterConfig) { c.Reader = nil },
		"no prefix": func(c *github.LabelWriterConfig) { c.Prefix = "" },
		"no bot id": func(c *github.LabelWriterConfig) { c.Factory.BotID = "" },
	} {
		cfg := good
		mod(&cfg)
		if _, err := github.NewLabelWriter(cfg); err == nil {
			t.Errorf("%s: accepted", name)
		}
	}
	if _, err := github.NewLabelWriter(good); err != nil {
		t.Fatal(err)
	}
}
