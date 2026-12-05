// Copyright 2026 The Lightsout Authors
// SPDX-License-Identifier: Apache-2.0

package github_test

import (
	"bytes"
	"context"
	"crypto/sha1"
	"encoding/hex"
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/elliott-davis/lightsout/internal/forge/github"
)

var testNow = time.Date(2026, 6, 1, 12, 0, 0, 0, time.UTC)

const (
	repoID  = "1000"
	sha1a   = "aaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaa"
	sha1b   = "bbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbb"
	sha1c   = "cccccccccccccccccccccccccccccccccccccccc"
	repoAPI = "/repositories/" + repoID
)

type staticToken string

func (s staticToken) Token(context.Context) (string, error) { return string(s), nil }

// fixtureServer serves hand-written, GitHub-shaped fixtures by escaped request path, and records what was asked.
type fixtureServer struct {
	t        *testing.T
	srv      *httptest.Server
	mu       sync.Mutex
	handlers map[string]http.HandlerFunc
	paths    []string // escaped path of every request, in order
	auth     []string // Authorization header of every request
	missed   []string
	reqs     []recordedReq
	// fallback answers a request that no exact handler takes. It is not counted as unexpected.
	fallback http.HandlerFunc
}

// recordedReq is one request the server saw.
type recordedReq struct {
	Method, Path, Query, Body string
}

func newFixtureServer(t *testing.T) *fixtureServer {
	t.Helper()
	f := &fixtureServer{t: t, handlers: map[string]http.HandlerFunc{}}
	f.srv = httptest.NewServer(http.HandlerFunc(f.serve))
	t.Cleanup(f.srv.Close)
	return f
}

func (f *fixtureServer) serve(w http.ResponseWriter, r *http.Request) {
	body, _ := io.ReadAll(r.Body)
	r.Body = io.NopCloser(bytes.NewReader(body))
	f.mu.Lock()
	f.paths = append(f.paths, r.URL.EscapedPath())
	f.auth = append(f.auth, r.Header.Get("Authorization"))
	f.reqs = append(f.reqs, recordedReq{Method: r.Method, Path: r.URL.EscapedPath(), Query: r.URL.RawQuery, Body: strings.TrimSpace(string(body))})
	h, ok := f.handlers[r.URL.EscapedPath()]
	if !ok && f.fallback != nil {
		h, ok = f.fallback, true
	}
	if !ok {
		f.missed = append(f.missed, r.Method+" "+r.URL.RequestURI())
	}
	f.mu.Unlock()
	if !ok {
		w.Header().Set("Content-Type", "application/json")
		w.WriteHeader(http.StatusNotFound)
		_, _ = w.Write([]byte(`{"message":"Not Found","documentation_url":"https://docs.github.com/rest"}`))
		return
	}
	h(w, r)
}

// on registers a handler for an exact escaped path.
func (f *fixtureServer) on(path string, h http.HandlerFunc) {
	if id, ok := strings.CutPrefix(path, repoAPI+"/git/trees/"); ok {
		h = echoTreeID(id, h)
	}
	f.mu.Lock()
	defer f.mu.Unlock()
	f.handlers[path] = h
}

// echoTreeID fills in the tree ID that [treeJSON] leaves as a placeholder, as GitHub answers a tree under the ID asked for.
func echoTreeID(id string, h http.HandlerFunc) http.HandlerFunc {
	return func(w http.ResponseWriter, r *http.Request) {
		h(treeIDWriter{ResponseWriter: w, id: id}, r)
	}
}

type treeIDWriter struct {
	http.ResponseWriter
	id string
}

func (w treeIDWriter) Write(b []byte) (int, error) {
	out := strings.Replace(string(b), `{"sha":"x","truncated"`, `{"sha":"`+w.id+`","truncated"`, 1)
	if _, err := w.ResponseWriter.Write([]byte(out)); err != nil {
		return 0, err
	}
	return len(b), nil
}

// json serves a fixture: a file under testdata (when body ends in .json) or the literal JSON text.
func (f *fixtureServer) json(path, body string) {
	f.t.Helper()
	if strings.HasSuffix(body, ".json") {
		b, err := os.ReadFile(filepath.Join("testdata", body))
		if err != nil {
			f.t.Fatal(err)
		}
		body = string(b)
	}
	f.on(path, func(w http.ResponseWriter, _ *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		_, _ = w.Write([]byte(body))
	})
}

// status serves an error answer with the given headers.
func (f *fixtureServer) status(path string, code int, body string, headers map[string]string) {
	f.on(path, func(w http.ResponseWriter, _ *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		for k, v := range headers {
			w.Header().Set(k, v)
		}
		w.WriteHeader(code)
		_, _ = w.Write([]byte(body))
	})
}

// graphql serves the nodes query with the given nodes JSON array, in request order.
func (f *fixtureServer) graphql(nodes string) {
	f.json("/graphql", `{"data":{"nodes":`+nodes+`}}`)
}

func (f *fixtureServer) client(opts ...func(*github.Config)) *github.Client {
	f.t.Helper()
	// Each fixture gets its own server's transport. On the shared http.DefaultTransport, a parallel test's
	// srv.Close closes idle connections under a POST that just picked one up, and a POST is not retried.
	cfg := github.Config{
		BaseURL: f.srv.URL + "/", Tokens: staticToken("tok"), Clock: func() time.Time { return testNow },
		HTTPClient: f.srv.Client(),
	}
	for _, o := range opts {
		o(&cfg)
	}
	c, err := github.New(cfg)
	if err != nil {
		f.t.Fatal(err)
	}
	return c
}

func (f *fixtureServer) requests() []string {
	f.mu.Lock()
	defer f.mu.Unlock()
	return append([]string(nil), f.paths...)
}

// calls returns the requests with the method (any when empty) whose path has the prefix, in order.
func (f *fixtureServer) calls(method, pathPrefix string) []recordedReq {
	f.mu.Lock()
	defer f.mu.Unlock()
	var out []recordedReq
	for _, q := range f.reqs {
		if (method == "" || q.Method == method) && strings.HasPrefix(q.Path, pathPrefix) {
			out = append(out, q)
		}
	}
	return out
}

// total is the number of requests the server has seen.
func (f *fixtureServer) total() int {
	f.mu.Lock()
	defer f.mu.Unlock()
	return len(f.reqs)
}

// writes returns the requests that are not GETs, and not the read-only GraphQL queries.
func (f *fixtureServer) writes() []recordedReq {
	f.mu.Lock()
	defer f.mu.Unlock()
	var out []recordedReq
	for _, q := range f.reqs {
		if q.Method != http.MethodGet && q.Path != "/graphql" {
			out = append(out, q)
		}
	}
	return out
}

func (f *fixtureServer) unexpected() []string {
	f.mu.Lock()
	defer f.mu.Unlock()
	return append([]string(nil), f.missed...)
}

// linkPages serves a list in pages of the given bodies, with Link headers pointing at the next page.
func (f *fixtureServer) linkPages(path string, pages ...string) {
	f.on(path, func(w http.ResponseWriter, r *http.Request) {
		page := 1
		if p := r.URL.Query().Get("page"); p != "" {
			_, _ = fmt.Sscan(p, &page)
		}
		if page < 1 || page > len(pages) {
			w.WriteHeader(http.StatusNotFound)
			return
		}
		if page < len(pages) {
			w.Header().Set("Link", fmt.Sprintf(`<http://example.invalid%s?page=%d>; rel="next"`, path, page+1))
		}
		w.Header().Set("Content-Type", "application/json")
		_, _ = w.Write([]byte(pages[page-1]))
	})
}

// gitBlobSHA is the git object ID of a blob.
func gitBlobSHA(data string) string {
	h := sha1.New()
	fmt.Fprintf(h, "blob %d\x00%s", len(data), data)
	return hex.EncodeToString(h.Sum(nil))
}

func mustJSON(t *testing.T, v any) string {
	t.Helper()
	b, err := json.Marshal(v)
	if err != nil {
		t.Fatal(err)
	}
	return string(b)
}

// graphqlEcho answers the nodes query for whatever IDs it is asked, as comments that were never edited.
func (f *fixtureServer) graphqlEcho() {
	f.on("/graphql", func(w http.ResponseWriter, r *http.Request) {
		var q struct {
			Variables struct {
				IDs []string `json:"ids"`
			} `json:"variables"`
		}
		if err := json.NewDecoder(r.Body).Decode(&q); err != nil {
			f.t.Error(err)
		}
		nodes := make([]string, len(q.Variables.IDs))
		for i, id := range q.Variables.IDs {
			nodes[i] = `{"__typename":"IssueComment","id":"` + id + `","lastEditedAt":null}`
		}
		_, _ = w.Write([]byte(`{"data":{"nodes":[` + strings.Join(nodes, ",") + `]}}`))
	})
}
