// Copyright 2026 The Lightsout Authors
// SPDX-License-Identifier: Apache-2.0

package main

import (
	"bytes"
	"context"
	"crypto/hmac"
	"crypto/rand"
	"crypto/rsa"
	"crypto/sha256"
	"crypto/x509"
	"encoding/hex"
	"encoding/json"
	"encoding/pem"
	"errors"
	"fmt"
	"io"
	"log/slog"
	"maps"
	"net"
	"net/http"
	"net/http/httptest"
	"net/url"
	"os"
	"path/filepath"
	"slices"
	"strconv"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/google/go-cmp/cmp"

	"github.com/elliott-davis/lightsout/internal/api"
	"github.com/elliott-davis/lightsout/internal/forge"
	"github.com/elliott-davis/lightsout/internal/forge/github"
	"github.com/elliott-davis/lightsout/internal/halt"
	"github.com/elliott-davis/lightsout/internal/install"
	"github.com/elliott-davis/lightsout/internal/store"
)

const (
	serveAppID  = "12345"
	serveSecret = "whsec-super-secret-value"
)

// fakeGitHub serves the three endpoints startup uses and records the token requests.
type fakeGitHub struct {
	srv *httptest.Server

	mu       sync.Mutex
	tokenReq []tokenBody
	// tokenStatus, when not zero, is the status of every token answer. omitGrant drops that permission from answers.
	tokenStatus int
	omitGrant   string
	appID       string
	appHits     int
	seen        []seenRequest
	// issues are the issues of repository 7 that GET /repositories/7/issues/{n} knows. Issue 5 is the control issue.
	issues map[int]fakeIssue

	// factoryPerms, factoryEvents and factorySuspended are the answer of GET /app/installations/42, the factory's
	// installation. They default to exactly what the factory needs.
	factoryPerms     map[string]string
	factoryEvents    []string
	factorySuspended string

	// auditorApp is the ID of the ruleset-auditor App the fake knows: a JWT issued by it gets auditorReports from
	// GET /app, and its installation answers installPerms. rules is the answer of the branch rules route.
	auditorApp, auditorReports string
	installPerms               map[string]string
	// emptyBypassToAll makes the ruleset route show "bypass_actors":[] to every token, the auditor's or not.
	emptyBypassToAll bool
	// commentBody, when set, is the body of every issue comment the fake serves.
	commentBody string
	// gqlSeen is every GraphQL request with the token it carried. enqueued is set once the fake accepted an
	// enqueue mutation for pull request 9.
	gqlSeen  []gqlRequest
	enqueued bool
	// queued, when set, is the merge commit of the one queue entry (pull request 9) the fake's merge queue shows.
	queued string
	rules  string
	// all is every request the fake received, whatever its route.
	all []seenRequest
	// missed are the requests no route answered.
	missed []string
	// runs are the check runs posted to repository 7, and labels the labels posted per issue.
	runs   []map[string]any
	labels map[int][]string
	// labelGate, when set, holds every POST of labels until it is closed or the request ends.
	labelGate chan struct{}
	// labelArrived, when set, is closed once when a gated label POST reaches the handler, before it blocks on labelGate.
	labelArrived chan struct{}
}

// gqlRequest is a GraphQL request the fake received.
type gqlRequest struct{ Query, Auth, ID, Head string }

// fakeIssue is one issue of the fake GitHub: a pull request has the pull_request member and the PullRequest node type.
type fakeIssue struct{ pr bool }

// seenRequest is a request to an API route that is not the token mint, with the Authorization header it carried.
type seenRequest struct{ Method, Path, Auth string }

type tokenBody struct {
	RepositoryIDs []int64           `json:"repository_ids"`
	Permissions   map[string]string `json:"permissions"`
	Installation  string            `json:"-"`
}

func newFakeGitHub(t *testing.T) *fakeGitHub {
	t.Helper()
	f := &fakeGitHub{
		appID: serveAppID, issues: map[int]fakeIssue{5: {}}, rules: `[]`, labels: map[int][]string{},
		installPerms: map[string]string{"metadata": "read", "administration": "write"},
		factoryPerms: github.FactoryNeeds().Permissions, factoryEvents: github.FactoryNeeds().Events,
	}
	mux := http.NewServeMux()
	mux.HandleFunc("GET /repositories/7/issues/{number}", func(w http.ResponseWriter, r *http.Request) {
		n, _ := strconv.Atoi(r.PathValue("number"))
		f.mu.Lock()
		is, ok := f.issues[n]
		f.mu.Unlock()
		if !ok {
			w.WriteHeader(http.StatusNotFound)
			_, _ = io.WriteString(w, `{"message":"Not Found"}`)
			return
		}
		doc := map[string]any{
			"number": n, "node_id": "I_" + strconv.Itoa(n), "user": map[string]any{"id": 1, "login": "someone", "type": "User"},
			"title": "control", "state": "open", "created_at": "2026-06-01T12:00:00Z", "updated_at": "2026-06-01T12:00:00Z",
		}
		if is.pr {
			doc["pull_request"] = map[string]any{"url": "x"}
		}
		_ = json.NewEncoder(w).Encode(doc)
	})
	mux.HandleFunc("POST /graphql", f.graphql)
	mux.HandleFunc("GET /app", func(w http.ResponseWriter, r *http.Request) {
		if !strings.HasPrefix(r.Header.Get("Authorization"), "Bearer ") {
			w.WriteHeader(http.StatusUnauthorized)
			return
		}
		f.mu.Lock()
		f.appHits++
		id := f.appID
		if f.auditorApp != "" && jwtIssuer(r.Header.Get("Authorization")) == f.auditorApp {
			id = f.auditorReports
		}
		f.mu.Unlock()
		fmt.Fprintf(w, `{"id":%s,"slug":"lightsout-factory"}`, id)
	})
	mux.HandleFunc("GET /users/{login}", func(w http.ResponseWriter, r *http.Request) {
		if r.PathValue("login") != "lightsout-factory[bot]" {
			w.WriteHeader(http.StatusNotFound)
			return
		}
		f.record(r)
		_, _ = io.WriteString(w, `{"id":88,"login":"lightsout-factory[bot]","type":"Bot"}`)
	})
	mux.HandleFunc("POST /repositories/7/check-runs", func(w http.ResponseWriter, r *http.Request) {
		f.record(r)
		var in struct {
			Name       string         `json:"name"`
			HeadSHA    string         `json:"head_sha"`
			Status     string         `json:"status"`
			Conclusion string         `json:"conclusion"`
			Output     map[string]any `json:"output"`
		}
		_ = json.NewDecoder(r.Body).Decode(&in)
		var conclusion any
		if in.Conclusion != "" {
			conclusion = in.Conclusion
		}
		f.mu.Lock()
		doc := map[string]any{
			"id": 9 + len(f.runs), "name": in.Name, "head_sha": in.HeadSHA, "status": in.Status, "conclusion": conclusion,
			"started_at": "2026-06-01T12:00:00Z", "completed_at": "2026-06-01T12:00:00Z", "app": map[string]any{"id": 12345},
			"output": in.Output,
		}
		f.runs = append(f.runs, doc)
		f.mu.Unlock()
		w.WriteHeader(http.StatusCreated)
		_ = json.NewEncoder(w).Encode(doc)
	})
	mux.HandleFunc("POST /repositories/7/issues/5/comments", func(w http.ResponseWriter, r *http.Request) {
		f.record(r) // the reader must never get here
		w.WriteHeader(http.StatusCreated)
	})
	mux.HandleFunc("POST /app/installations/{id}/access_tokens", func(w http.ResponseWriter, r *http.Request) {
		var req tokenBody
		_ = json.NewDecoder(r.Body).Decode(&req)
		req.Installation = r.PathValue("id")
		f.mu.Lock()
		f.tokenReq = append(f.tokenReq, req)
		status, omit := f.tokenStatus, f.omitGrant
		f.mu.Unlock()
		if status != 0 {
			w.WriteHeader(status)
			_, _ = io.WriteString(w, `{"message":"Bad credentials"}`)
			return
		}
		perms := map[string]string{}
		for k, v := range req.Permissions {
			if k != omit {
				perms[k] = v
			}
		}
		repos := make([]map[string]int64, len(req.RepositoryIDs))
		for i, id := range req.RepositoryIDs {
			repos[i] = map[string]int64{"id": id}
		}
		w.WriteHeader(http.StatusCreated)
		_ = json.NewEncoder(w).Encode(map[string]any{
			"token": installationToken(req.Permissions), "expires_at": time.Now().Add(time.Hour).UTC().Format(time.RFC3339),
			"permissions": perms, "repository_selection": "selected", "repositories": repos,
		})
	})
	f.verifyRoutes(mux)
	f.srv = httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		f.mu.Lock()
		f.all = append(f.all, seenRequest{r.Method, r.URL.Path, r.Header.Get("Authorization")})
		f.mu.Unlock()
		mux.ServeHTTP(w, r)
	}))
	t.Cleanup(f.srv.Close)
	return f
}

// graphql answers the GraphQL queries: the merge queue and merged pull requests of repository 7 (empty), and the nodes query.
func (f *fakeGitHub) graphql(w http.ResponseWriter, r *http.Request) {
	var in struct {
		Query     string `json:"query"`
		Variables struct {
			IDs []string `json:"ids"`
			ID  string   `json:"id"`
			H   string   `json:"h"`
			Num int      `json:"num"`
		} `json:"variables"`
	}
	_ = json.NewDecoder(r.Body).Decode(&in)
	f.mu.Lock()
	f.gqlSeen = append(f.gqlSeen, gqlRequest{Query: in.Query, Auth: r.Header.Get("Authorization"), ID: in.Variables.ID, Head: in.Variables.H})
	f.mu.Unlock()
	switch {
	case strings.Contains(in.Query, "enqueuePullRequest"):
		f.mu.Lock()
		f.enqueued = true
		f.mu.Unlock()
		fmt.Fprintf(w, `{"data":{"enqueuePullRequest":{"mergeQueueEntry":{"state":"QUEUED","headCommit":null,`+
			`"pullRequest":{"number":9,"headRefOid":%q,"baseRefName":"main","repository":{"databaseId":7}}}}}}`, in.Variables.H)
		return
	case strings.Contains(in.Query, "pullRequest(number:"):
		if in.Variables.Num != 9 {
			_, _ = io.WriteString(w, `{"data":{"repository":{"databaseId":7,"pullRequest":null}},"errors":[{"type":"NOT_FOUND","path":["repository","pullRequest"]}]}`)
			return
		}
		f.mu.Lock()
		entry := "null"
		if f.enqueued {
			entry = `{"state":"QUEUED","headCommit":null}`
		}
		f.mu.Unlock()
		fmt.Fprintf(w, `{"data":{"repository":{"databaseId":7,"defaultBranchRef":{"name":"main"},"pullRequest":{"id":"PR_9","number":9,"state":"OPEN","isDraft":false,`+
			`"baseRefName":"main","headRefOid":%q,"mergeQueueEntry":%s}}}}`, prHeadSHA, entry)
		return
	case strings.Contains(in.Query, "mergeQueue"):
		f.mu.Lock()
		queued := f.queued
		f.mu.Unlock()
		if queued != "" {
			// One entry for pull request 9, whose merge commit is queued, a two-parent merge of the base and the head.
			fmt.Fprintf(w, `{"data":{"repository":{"databaseId":7,"mergeQueue":{"entries":{"totalCount":1,"nodes":[{"position":1,"state":"AWAITING_CHECKS",`+
				`"pullRequest":{"number":9,"headRefOid":%q},"baseCommit":{"oid":%q},"headCommit":{"oid":%q,"parents":{"nodes":[{"oid":%q},{"oid":%q}]}}}]}}}}}`,
				prHeadSHA, prBaseSHA, queued, prBaseSHA, prHeadSHA)
			return
		}
		_, _ = io.WriteString(w, `{"data":{"repository":{"databaseId":7,"mergeQueue":null}}}`)
		return
	case strings.Contains(in.Query, "states:MERGED"):
		_, _ = io.WriteString(w, `{"data":{"repository":{"databaseId":7,"pullRequests":{"nodes":[]}}}}`)
		return
	}
	nodes := []any{}
	for _, id := range in.Variables.IDs {
		n, _ := strconv.Atoi(strings.TrimPrefix(id, "I_"))
		f.mu.Lock()
		is, ok := f.issues[n]
		f.mu.Unlock()
		if !ok {
			nodes = append(nodes, nil)
			continue
		}
		typ := "Issue"
		if is.pr {
			typ = "PullRequest"
		}
		nodes = append(nodes, map[string]any{
			"__typename": typ, "id": id, "number": n, "repository": map[string]any{"databaseId": 7},
			"lastEditedAt": nil, "timelineItems": map[string]any{"nodes": []any{}},
		})
	}
	out, err := json.Marshal(map[string]any{"data": map[string]any{"nodes": nodes}})
	if err != nil {
		w.WriteHeader(http.StatusInternalServerError)
		return
	}
	_, _ = w.Write(out)
}

func (f *fakeGitHub) graphqlSeen() []gqlRequest {
	f.mu.Lock()
	defer f.mu.Unlock()
	return slices.Clone(f.gqlSeen)
}

func (f *fakeGitHub) record(r *http.Request) {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.seen = append(f.seen, seenRequest{r.Method, r.URL.Path, r.Header.Get("Authorization")})
}

func (f *fakeGitHub) requestsSeen() []seenRequest {
	f.mu.Lock()
	defer f.mu.Unlock()
	return slices.Clone(f.seen)
}

func (f *fakeGitHub) appRequests() int {
	f.mu.Lock()
	defer f.mu.Unlock()
	return f.appHits
}

// installationToken is the token the fake hands for a permission set. It is derived from the sorted k=v pairs, so
// every distinct set gets a distinct token and a test can tell which one a request carried.
func installationToken(perms map[string]string) string {
	pairs := make([]string, 0, len(perms))
	for k, v := range perms {
		pairs = append(pairs, k+"="+v)
	}
	slices.Sort(pairs)
	return "ghs_secret_installation_token_" + strings.Join(pairs, ",")
}

func (f *fakeGitHub) tokenRequests() []tokenBody {
	f.mu.Lock()
	defer f.mu.Unlock()
	return slices.Clone(f.tokenReq)
}

// serveRig is a set of valid options and the secrets behind them.
type serveRig struct {
	t      *testing.T
	gh     *fakeGitHub
	opts   serveOptions
	pem    string
	logs   *syncBuffer
	stderr *syncBuffer
	// deliveries counts the webhook deliveries of this rig, for their IDs.
	deliveries atomic.Int64
	// now, when set, is the clock of the serve environment instead of the wall clock.
	now func() time.Time
}

type syncBuffer struct {
	mu sync.Mutex
	b  bytes.Buffer
}

func (s *syncBuffer) Write(p []byte) (int, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.b.Write(p)
}

func (s *syncBuffer) String() string {
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.b.String()
}

func newServeRig(t *testing.T) *serveRig {
	t.Helper()
	dir := t.TempDir()
	key, err := rsa.GenerateKey(rand.Reader, 2048)
	if err != nil {
		t.Fatal(err)
	}
	pemText := string(pem.EncodeToMemory(&pem.Block{Type: "RSA PRIVATE KEY", Bytes: x509.MarshalPKCS1PrivateKey(key)}))
	write := func(name, content string) string {
		p := filepath.Join(dir, name)
		if werr := os.WriteFile(p, []byte(content), 0o600); werr != nil {
			t.Fatal(werr)
		}
		return p
	}
	fixture, err := os.ReadFile(validInstallPath)
	if err != nil {
		t.Fatal(err)
	}
	// The fake GitHub is on 127.0.0.1, which the install config must declare as a forge host.
	doc := strings.Replace(string(fixture), `installation: { id: "inst-1", forge: github }`, `installation: { id: "42", forge: github, forgeHosts: ["127.0.0.1:443"] }`, 1)
	if doc == string(fixture) {
		t.Fatal("the install fixture has no installation ID to replace")
	}
	// The control issue (SEC-6) is issue 5 of repository 7, which the fake GitHub serves.
	withHalt := strings.Replace(doc, "contractDefaults:", `halt: { controlIssue: { repo: "7", number: 5 } }`+"\ncontractDefaults:", 1)
	if withHalt == doc {
		t.Fatal("the install fixture has no contractDefaults to put the halt section before")
	}
	doc = withHalt
	ckpt := filepath.Join(dir, "checkpoints")
	if err := os.Mkdir(ckpt, 0o700); err != nil {
		t.Fatal(err)
	}
	r := &serveRig{t: t, gh: newFakeGitHub(t), pem: pemText, logs: &syncBuffer{}, stderr: &syncBuffer{}}
	r.opts = serveOptions{
		listen: "127.0.0.1:0", installFile: write("install.yaml", doc), installRevision: installRev, store: storeMemory,
		checkpointDir: ckpt, apiURL: r.gh.srv.URL + "/", appID: serveAppID, privateKeyFile: write("key.pem", pemText),
		webhookSecretFiles: stringList{write("secret", serveSecret+"\n")}, repositories: stringList{"7", "8"},
	}
	return r
}

func (r *serveRig) env(ln net.Listener) serveEnv {
	now := time.Now
	if r.now != nil {
		now = r.now
	}
	return serveEnv{
		Now: now, Sleep: sleepCtx, Stderr: r.stderr, Listener: ln,
		Logger: slog.New(slog.NewJSONHandler(r.logs, &slog.HandlerOptions{Level: slog.LevelDebug})),
	}
}

func listen(t *testing.T) net.Listener {
	t.Helper()
	ln, err := (&net.ListenConfig{}).Listen(t.Context(), "tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = ln.Close() })
	return ln
}

func signWith(secret, body string) string {
	m := hmac.New(sha256.New, []byte(secret))
	m.Write([]byte(body))
	return "sha256=" + hex.EncodeToString(m.Sum(nil))
}

// post sends a webhook signed with the rig's first secret, under its own delivery ID.
func post(t *testing.T, base, event, delivery, body string) int {
	t.Helper()
	return postSigned(t, base, event, delivery, body, signWith(serveSecret, body))
}

// postSigned sends a webhook with the given X-Hub-Signature-256 value, or none when signature is empty.
func postSigned(t *testing.T, base, event, delivery, body, signature string) int {
	t.Helper()
	req, err := http.NewRequestWithContext(t.Context(), http.MethodPost, base+"/v1/webhooks/github", strings.NewReader(body))
	if err != nil {
		t.Fatal(err)
	}
	req.Header.Set("Content-Type", "application/json")
	req.Header.Set("X-Github-Event", event)
	req.Header.Set("X-Github-Delivery", delivery)
	if signature != "" {
		req.Header.Set("X-Hub-Signature-256", signature)
	}
	resp, err := http.DefaultClient.Do(req)
	if err != nil {
		t.Fatal(err)
	}
	defer resp.Body.Close()
	_, _ = io.Copy(io.Discard, resp.Body)
	return resp.StatusCode
}

func get(t *testing.T, target string) int {
	t.Helper()
	req, err := http.NewRequestWithContext(t.Context(), http.MethodGet, target, http.NoBody)
	if err != nil {
		t.Fatal(err)
	}
	resp, err := http.DefaultClient.Do(req)
	if err != nil {
		t.Fatal(err)
	}
	defer resp.Body.Close()
	return resp.StatusCode
}

// running is a started server.
type running struct {
	app    *serveApp
	base   string
	cancel context.CancelFunc
	done   chan error
	// exited receives Run's result at once, for waitReady. done is the one the tests and the cleanup wait on.
	exited chan error
}

func (r *serveRig) start(ln net.Listener) *running {
	r.t.Helper()
	ctx, cancel := context.WithCancel(r.t.Context())
	app, err := buildServe(ctx, r.opts, r.env(ln))
	if err != nil {
		cancel()
		r.t.Fatalf("buildServe: %v", err)
	}
	run := &running{app: app, base: "http://" + ln.Addr().String(), cancel: cancel, done: make(chan error, 1), exited: make(chan error, 1)}
	go func() {
		err := app.srv.Run(ctx)
		run.exited <- err
		run.done <- err
	}()
	r.t.Cleanup(func() {
		cancel()
		if err := <-run.done; err != nil {
			r.t.Errorf("Run = %v", err)
		}
		_ = app.close()
	})
	r.waitReady(run)
	return run
}

// waitReady polls /readyz until it answers 200. Each probe has its own deadline, the whole wait is bounded by a
// context, and a Run that returns first fails the test with its error at once.
func (r *serveRig) waitReady(run *running) {
	r.t.Helper()
	ctx, cancel := context.WithTimeout(r.t.Context(), 10*time.Second)
	defer cancel()
	client := &http.Client{Timeout: time.Second}
	for {
		select {
		case err := <-run.exited:
			r.t.Fatalf("the server stopped before it was ready: %v", err)
		case <-ctx.Done():
			r.t.Fatal("the server never became ready")
		default:
		}
		pctx, pcancel := context.WithTimeout(ctx, time.Second)
		req, err := http.NewRequestWithContext(pctx, http.MethodGet, run.base+"/readyz", http.NoBody)
		if err != nil {
			pcancel()
			r.t.Fatal(err)
		}
		resp, err := client.Do(req)
		if err == nil {
			_ = resp.Body.Close()
		}
		pcancel()
		if err == nil && resp.StatusCode == http.StatusOK {
			return
		}
		select {
		case rerr := <-run.exited:
			r.t.Fatalf("the server stopped before it was ready: %v", rerr)
		case <-ctx.Done():
			r.t.Fatal("the server never became ready")
		case <-time.After(10 * time.Millisecond):
		}
	}
}

func TestServe_StartsServesAndStops(t *testing.T) {
	t.Parallel()
	r := newServeRig(t)
	run := r.start(listen(t))
	if got := get(t, run.base+"/healthz"); got != http.StatusOK {
		t.Errorf("/healthz = %d", got)
	}
	if got := get(t, run.base+"/readyz"); got != http.StatusOK {
		t.Errorf("/readyz = %d", got)
	}
	if got := post(t, run.base, "ping", "00000000-0000-0000-0000-000000000001", `{"zen":"hi"}`); got != http.StatusOK {
		t.Errorf("signed ping = %d", got)
	}
	run.cancel()
	if err := <-run.done; err != nil {
		t.Errorf("Run after cancel = %v, want nil", err)
	}
	run.done <- nil // the cleanup waits on the channel too
	if !strings.Contains(r.logs.String(), "memory_store_development_only") {
		t.Error("the memory store did not warn")
	}
	if run.app.writer == nil {
		t.Error("no writer was built")
	}
}

func TestServe_WriteTokenRequestPermissionsExact_SEC3(t *testing.T) {
	t.Parallel()
	r := newServeRig(t)
	app, err := buildServe(t.Context(), r.opts, r.env(listen(t)))
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = app.close() })
	reqs := r.gh.tokenRequests()
	if len(reqs) != 3 {
		t.Fatalf("%d token requests, want a read, a write and a label one", len(reqs))
	}
	var sawWrite, sawRead, sawLabel bool
	for _, q := range reqs {
		if diff := cmp.Diff([]int64{7, 8}, q.RepositoryIDs); diff != "" {
			t.Errorf("repositories (-want +got):\n%s", diff)
		}
		switch {
		case cmp.Equal(q.Permissions, github.WritePermissions()):
			sawWrite = true
			for _, never := range []string{"workflows", "contents", "pull_requests"} {
				if _, ok := q.Permissions[never]; ok {
					t.Errorf("the write token asks for %s", never)
				}
			}
		case cmp.Equal(q.Permissions, github.ReadPermissions()):
			sawRead = true
		case cmp.Equal(q.Permissions, github.LabelPermissions()):
			sawLabel = true
		default:
			t.Errorf("unexpected token request %v", q.Permissions)
		}
	}
	if !sawRead || !sawWrite || !sawLabel {
		t.Errorf("read %v, write %v, label %v", sawRead, sawWrite, sawLabel)
	}
}

func TestServe_LabelTokenRequestPermissionsExact_SEC3(t *testing.T) {
	t.Parallel()
	r := newServeRig(t)
	app, err := buildServe(t.Context(), r.opts, r.env(listen(t)))
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = app.close() })
	var labels []tokenBody
	for _, q := range r.gh.tokenRequests() {
		if q.Permissions["pull_requests"] == "write" {
			labels = append(labels, q)
		}
	}
	if len(labels) != 1 {
		t.Fatalf("%d token requests ask for pull_requests:write, want exactly the label token", len(labels))
	}
	if diff := cmp.Diff(github.LabelPermissions(), labels[0].Permissions); diff != "" {
		t.Errorf("the label token's permissions (-want +got):\n%s", diff)
	}
	for _, never := range []string{"workflows", "contents", "checks", "merge_queues", "administration"} {
		if _, ok := labels[0].Permissions[never]; ok {
			t.Errorf("the label token asks for %s", never)
		}
	}
	if diff := cmp.Diff([]int64{7, 8}, labels[0].RepositoryIDs); diff != "" {
		t.Errorf("the label token's repositories (-want +got):\n%s", diff)
	}
}

func TestServe_RefusesInstallationMissingGrantOrEvent_SEC3(t *testing.T) {
	t.Parallel()
	for _, tc := range []struct {
		name   string
		mutate func(*fakeGitHub)
		want   string
	}{
		{"no merge_queues", func(f *fakeGitHub) { delete(f.factoryPerms, "merge_queues") }, "merge_queues"},
		{"pull_requests read", func(f *fakeGitHub) { f.factoryPerms["pull_requests"] = "read" }, "pull_requests"},
		{"no merge_group", func(f *fakeGitHub) { f.factoryEvents = without(f.factoryEvents, "merge_group") }, "merge_group"},
		{"no check_run", func(f *fakeGitHub) { f.factoryEvents = without(f.factoryEvents, "check_run") }, "check_run"},
		{"contents write", func(f *fakeGitHub) { f.factoryPerms["contents"] = "write" }, "contents"},
		{"workflows write", func(f *fakeGitHub) { f.factoryPerms["workflows"] = "write" }, "workflows"},
		{"suspended", func(f *fakeGitHub) { f.factorySuspended = "2026-12-05T10:00:00Z" }, "installation-suspended"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			r := newServeRig(t)
			r.gh.factoryPerms = maps.Clone(github.FactoryNeeds().Permissions)
			r.gh.factoryEvents = slices.Clone(github.FactoryNeeds().Events)
			tc.mutate(r.gh)
			app, err := buildServe(t.Context(), r.opts, r.env(listen(t)))
			if err == nil {
				_ = app.close()
				t.Fatal("buildServe started with an installation that does not grant what the factory needs")
			}
			if !strings.Contains(err.Error(), tc.want) {
				t.Errorf("error = %v, want it to name %q", err, tc.want)
			}
			if n := len(r.gh.tokenRequests()); n != 0 {
				t.Errorf("%d token requests were made before the installation was refused", n)
			}
		})
	}
}

// without returns events less the one named.
func without(events []string, name string) []string {
	return slices.DeleteFunc(slices.Clone(events), func(e string) bool { return e == name })
}

// forge is the forge verify sees, built from the app's clients.
func (a *serveApp) forge() verifyForge {
	return verifyForge{Client: a.reader, writer: a.writer, labels: a.labels, queue: a.queue}
}

func TestServe_QueueTokenMintedOnFirstEnqueue_SEC3(t *testing.T) {
	t.Parallel()
	r := newServeRig(t)
	app, err := buildServe(t.Context(), r.opts, r.env(listen(t)))
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = app.close() })
	if n := len(r.gh.tokenRequests()); n != 3 {
		t.Fatalf("%d token requests at start, want the read, write and label ones only", n)
	}
	if _, err = app.forge().Enqueue(t.Context(), "7", 9, prHeadSHA); err != nil {
		t.Fatalf("Enqueue: %v", err)
	}
	reqs := r.gh.tokenRequests()
	if len(reqs) != 4 {
		t.Fatalf("%d token requests after the first Enqueue, want exactly one more", len(reqs))
	}
	if diff := cmp.Diff(github.QueuePermissions(), reqs[3].Permissions); diff != "" {
		t.Errorf("the queue token's permissions (-want +got):\n%s", diff)
	}
	if diff := cmp.Diff([]int64{7, 8}, reqs[3].RepositoryIDs); diff != "" {
		t.Errorf("the queue token's repositories (-want +got):\n%s", diff)
	}
	if _, err = app.forge().Enqueue(t.Context(), "7", 9, prHeadSHA); err != nil {
		t.Fatalf("second Enqueue: %v", err)
	}
	if n := len(r.gh.tokenRequests()); n != 4 {
		t.Errorf("%d token requests after the second Enqueue, want the queue token reused", n)
	}
}

func TestServe_QueueGrantMissingFailsEnqueueNotStart_SEC3(t *testing.T) {
	t.Parallel()
	r := newServeRig(t)
	r.gh.omitGrant = "merge_queues"
	app, err := buildServe(t.Context(), r.opts, r.env(listen(t)))
	if err != nil {
		t.Fatalf("buildServe with the queue grant missing: %v", err)
	}
	t.Cleanup(func() { _ = app.close() })
	if _, err = app.forge().Enqueue(t.Context(), "7", 9, prHeadSHA); err == nil {
		t.Fatal("Enqueue succeeded without the merge_queues grant")
	}
	if errors.Is(err, forge.ErrConflict) {
		t.Fatalf("a missing grant is ErrConflict, which callers read as nothing to enqueue: %v", err)
	}
	for _, q := range r.gh.graphqlSeen() {
		if strings.Contains(q.Query, "enqueuePullRequest") {
			t.Errorf("a mutation was sent without a queue token: %+v", q)
		}
	}
}

func TestServe_VerifyEnqueueUsesQueueWriter_INTG1(t *testing.T) {
	t.Parallel()
	r := newServeRig(t)
	app, err := buildServe(t.Context(), r.opts, r.env(listen(t)))
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = app.close() })
	vf := app.forge()
	entries, err := vf.QueueEntries(t.Context(), "7")
	if err != nil {
		t.Fatalf("QueueEntries: %v", err)
	}
	if len(entries) != 0 {
		t.Errorf("QueueEntries = %v, want none", entries)
	}
	if n := len(r.gh.tokenRequests()); n != 3 {
		t.Errorf("QueueEntries minted a token: %d requests, want the 3 of the start", n)
	}
	entry, err := vf.Enqueue(t.Context(), "7", 9, prHeadSHA)
	if err != nil {
		t.Fatalf("Enqueue: %v", err)
	}
	if want := (forge.QueueEntry{Repo: "7", PR: 9, HeadSHA: prHeadSHA, State: forge.QueueQueued}); entry != want {
		t.Errorf("entry = %+v, want %+v", entry, want)
	}
	queueTok := "Bearer " + installationToken(github.QueuePermissions())
	readTok := "Bearer " + installationToken(github.ReadPermissions())
	var mutations int
	for _, q := range r.gh.graphqlSeen() {
		if strings.Contains(q.Query, "enqueuePullRequest") {
			mutations++
			if q.Auth != queueTok || q.ID != "PR_9" || q.Head != prHeadSHA {
				t.Errorf("mutation = %+v, want the queue token %q on PR_9 at %s", q, queueTok, prHeadSHA)
			}
			continue
		}
		if q.Auth != readTok {
			t.Errorf("a read carried %q, want the read token", q.Auth)
		}
	}
	if mutations != 1 {
		t.Errorf("%d enqueue mutations, want 1", mutations)
	}
}

// countingListener counts Accept calls, to prove that nothing ever served on it.
type countingListener struct {
	net.Listener
	accepts atomic.Int32
}

func (l *countingListener) Accept() (net.Conn, error) {
	l.accepts.Add(1)
	return l.Listener.Accept()
}

func TestServe_RefusesToStartWhenTokenMintFails(t *testing.T) {
	t.Parallel()
	tests := map[string]struct {
		mutate func(*fakeGitHub)
		check  func(*testing.T, error)
	}{
		"401 on the token endpoint": {
			func(f *fakeGitHub) { f.tokenStatus = http.StatusUnauthorized },
			func(t *testing.T, err error) {
				t.Helper()
				if !errors.Is(err, forge.ErrForbidden) {
					t.Errorf("err = %v, want it to wrap forge.ErrForbidden", err)
				}
			},
		},
		"a missing grant": {
			func(f *fakeGitHub) { f.omitGrant = "checks" },
			func(t *testing.T, err error) {
				t.Helper()
				if !strings.Contains(err.Error(), "checks") {
					t.Errorf("err = %v, want it to name the missing checks grant", err)
				}
			},
		},
	}
	for name, tc := range tests {
		t.Run(name, func(t *testing.T) {
			t.Parallel()
			r := newServeRig(t)
			tc.mutate(r.gh)
			cl := &countingListener{Listener: listen(t)}
			app, err := buildServe(t.Context(), r.opts, r.env(cl))
			if err == nil {
				_ = app.close()
				t.Fatal("buildServe succeeded")
			}
			if app != nil {
				t.Error("an app was returned with the error")
			}
			tc.check(t, err)
			// Nothing was accepted on the listener: buildServe never starts the server.
			if n := cl.accepts.Load(); n != 0 {
				t.Errorf("%d Accept calls, want 0", n)
			}
		})
	}
}

func TestServe_ReaderAndWriterTokensArePinned_SEC3(t *testing.T) {
	t.Parallel()
	r := newServeRig(t)
	app, err := buildServe(t.Context(), r.opts, r.env(listen(t)))
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = app.close() })
	writeTok := "Bearer " + installationToken(github.WritePermissions())
	readTok := "Bearer " + installationToken(github.ReadPermissions())
	if writeTok == readTok {
		t.Fatal("the read and write sets give the same token: this test cannot tell them apart")
	}
	sha := strings.Repeat("a", 40)
	before := len(r.gh.requestsSeen())

	if _, err = app.writer.CreateCheckRun(t.Context(), "7", forge.CheckRunInput{HeadSHA: sha, Name: "lightsout/x", Status: forge.CheckQueued}); err != nil {
		t.Fatalf("writer.CreateCheckRun: %v", err)
	}
	if _, err = app.reader.ResolveBot(t.Context(), "lightsout-factory"); err != nil {
		t.Fatalf("reader.ResolveBot: %v", err)
	}
	got := r.gh.requestsSeen()[before:]
	want := []seenRequest{
		{http.MethodPost, "/repositories/7/check-runs", writeTok},
		{http.MethodGet, "/users/lightsout-factory[bot]", readTok},
	}
	if diff := cmp.Diff(want, got); diff != "" {
		t.Errorf("requests (-want +got):\n%s", diff)
	}

	// The reader cannot write, whatever token it holds: its write methods fail before any request.
	before = len(r.gh.requestsSeen())
	if _, err = app.reader.CreateComment(t.Context(), "7", 5, "hello"); err == nil {
		t.Error("the reader posted a comment")
	}
	if _, err = app.reader.CreateCheckRun(t.Context(), "7", forge.CheckRunInput{HeadSHA: sha, Name: "x", Status: forge.CheckQueued}); err == nil {
		t.Error("the reader created a check run")
	}
	if n := len(r.gh.requestsSeen()) - before; n != 0 {
		t.Errorf("the reader's refused writes sent %d requests", n)
	}
}

func TestServe_WriterKnowsTheBotLogin(t *testing.T) { // INTG-1, SEC-11
	t.Parallel()
	r := newServeRig(t)
	app, err := buildServe(t.Context(), r.opts, r.env(listen(t)))
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = app.close() })
	writeTok := "Bearer " + installationToken(github.WritePermissions())
	before := len(r.gh.requestsSeen())
	// The fixture has no issues listing, so the lookup may fail, but never for want of the bot login.
	_, _, err = app.writer.FindIssueByKey(t.Context(), "7", "k1")
	if err != nil && strings.Contains(err.Error(), "issue keys need Factory.BotLogin") {
		t.Fatalf("FindIssueByKey = %v, want the writer to carry the bot login", err)
	}
	want := seenRequest{http.MethodGet, "/users/lightsout-factory[bot]", writeTok}
	if !slices.Contains(r.gh.requestsSeen()[before:], want) {
		t.Errorf("requests = %v, want %v among them", r.gh.requestsSeen()[before:], want)
	}
}

func TestServe_BadCheckpointDirFailsBeforeGitHub(t *testing.T) {
	t.Parallel()
	r := newServeRig(t)
	r.opts.checkpointDir = filepath.Join(t.TempDir(), "missing")
	if _, err := buildServe(t.Context(), r.opts, r.env(listen(t))); err == nil {
		t.Fatal("a missing checkpoint directory was accepted")
	}
	if n := len(r.gh.tokenRequests()); n != 0 {
		t.Errorf("%d token requests before the checkpoint directory was checked", n)
	}
	if n := r.gh.appRequests(); n != 0 {
		t.Errorf("GET /app was called %d times before the checkpoint directory was checked", n)
	}
}

func TestServe_PostgresURLErrorNeverHasSecret_SEC1(t *testing.T) {
	t.Parallel()
	const dsn = "host=localhost port=abc password = SECRETONE sslpassword=SECRETTWO"
	env := serveEnv{Now: time.Now, Logger: slog.New(slog.DiscardHandler)}
	_, err := openStore(t.Context(), storePostgres, dsn, env)
	if err == nil {
		t.Fatal("a malformed URL was accepted")
	}
	if strings.Contains(err.Error(), "SECRETONE") || strings.Contains(err.Error(), "SECRETTWO") {
		t.Errorf("the error carries a secret: %v", err)
	}
}

func TestServe_AppIDMismatchRefused(t *testing.T) {
	t.Parallel()
	r := newServeRig(t)
	r.gh.appID = "999"
	if _, err := buildServe(t.Context(), r.opts, r.env(listen(t))); err == nil {
		t.Fatal("buildServe accepted another App")
	}
	if n := len(r.gh.tokenRequests()); n != 0 {
		t.Errorf("%d token requests were made for the wrong App", n)
	}
}

func TestServe_NonNumericInstallationIDRefused(t *testing.T) {
	t.Parallel()
	for _, id := range []string{"inst-1", "042", "-5", "0"} {
		r := newServeRig(t)
		data, err := os.ReadFile(r.opts.installFile)
		if err != nil {
			t.Fatal(err)
		}
		if err = os.WriteFile(r.opts.installFile, []byte(strings.Replace(string(data), `id: "42"`, `id: "`+id+`"`, 1)), 0o600); err != nil {
			t.Fatal(err)
		}
		if _, err = buildServe(t.Context(), r.opts, r.env(listen(t))); err == nil {
			t.Errorf("installation ID %q accepted", id)
		}
		if n := len(r.gh.tokenRequests()); n != 0 {
			t.Errorf("installation ID %q: %d token requests", id, n)
		}
	}
}

func TestServe_UnscopedRepositoryWebhookRejected_SEC10(t *testing.T) {
	t.Parallel()
	r := newServeRig(t)
	run := r.start(listen(t))
	body := func(repo int) string {
		return fmt.Sprintf(`{"action":"created","installation":{"id":42},"repository":{"id":%d},"issue":{"id":1001,"number":5},"comment":{"id":77}}`, repo)
	}
	outside := body(999)
	if got := post(t, run.base, "issue_comment", "00000000-0000-0000-0000-0000000000a1", outside); got != http.StatusForbidden {
		t.Errorf("a repository outside --repository = %d, want 403", got)
	}
	// Another installation is out of scope as well.
	other := strings.Replace(body(7), `"id":42`, `"id":43`, 1)
	if got := post(t, run.base, "issue_comment", "00000000-0000-0000-0000-0000000000a2", other); got != http.StatusForbidden {
		t.Errorf("another installation = %d, want 403", got)
	}
	// Stop the loop first so the check below cannot race it. Then prove durably that neither delivery was recorded:
	// recording each one again, under the receipt ID ingest derives from the body digest, must be new.
	run.cancel()
	if err := <-run.done; err != nil {
		t.Fatalf("Run after cancel = %v", err)
	}
	run.done <- nil // the cleanup waits on the channel too
	for name, b := range map[string]string{"repository 999": outside, "installation 43": other} {
		digest := store.Digest(sha256.Sum256([]byte(b)))
		receiptID := "sha256-" + hex.EncodeToString(digest[:])
		var isNew bool
		err := run.app.st.Tx(t.Context(), func(ctx context.Context, tx store.Txn) error {
			var rerr error
			isNew, rerr = tx.RecordDelivery(ctx, githubForgeName, receiptID, digest, store.WorkItem{Key: "probe/" + receiptID, Kind: "probe"})
			return rerr
		})
		if err != nil {
			t.Fatalf("%s: %v", name, err)
		}
		if !isNew {
			t.Errorf("%s: the delivery was already recorded although it was refused", name)
		}
	}
}

func TestServe_WebhookSignatureKeysAndDenials_SEC1(t *testing.T) {
	t.Parallel()
	const secretB, secretC = "whsec-second-secret-value", "whsec-third-unknown-secret"
	r := newServeRig(t)
	pathB := filepath.Join(t.TempDir(), "secret-b")
	if err := os.WriteFile(pathB, []byte(secretB+"\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	r.opts.webhookSecretFiles = append(r.opts.webhookSecretFiles, pathB)
	run := r.start(listen(t))
	const body = `{"zen":"hi"}`
	tests := []struct {
		name, delivery, sig string
		want                int
	}{
		{"signed with the first key", "00000000-0000-0000-0000-0000000000b1", signWith(serveSecret, body), http.StatusOK},
		{"signed with the second key", "00000000-0000-0000-0000-0000000000b2", signWith(secretB, body), http.StatusOK},
		{"signed with an unlisted key", "00000000-0000-0000-0000-0000000000b3", signWith(secretC, body), http.StatusUnauthorized},
		{"no signature header", "00000000-0000-0000-0000-0000000000b4", "", http.StatusUnauthorized},
	}
	for _, tc := range tests {
		if got := postSigned(t, run.base, "ping", tc.delivery, body, tc.sig); got != tc.want {
			t.Errorf("%s = %d, want %d", tc.name, got, tc.want)
		}
	}
}

func TestServe_APIHostMustBeAForgeHost(t *testing.T) {
	t.Parallel()
	r := newServeRig(t)
	data, err := os.ReadFile(r.opts.installFile)
	if err != nil {
		t.Fatal(err)
	}
	undeclared := strings.Replace(string(data), `, forgeHosts: ["127.0.0.1:443"]`, "", 1)
	if undeclared == string(data) {
		t.Fatal("the rig's install config has no forgeHosts entry to remove")
	}
	if err = os.WriteFile(r.opts.installFile, []byte(undeclared), 0o600); err != nil {
		t.Fatal(err)
	}
	app, err := buildServe(t.Context(), r.opts, r.env(listen(t)))
	if err == nil {
		_ = app.close()
		t.Fatal("buildServe accepted an API host the install config does not declare")
	}
	if !strings.Contains(err.Error(), "forgeHosts") {
		t.Errorf("err = %v, want it to name installation.forgeHosts", err)
	}
	r.gh.mu.Lock()
	hits := r.gh.appHits
	r.gh.mu.Unlock()
	if hits != 0 || len(r.gh.tokenRequests()) != 0 {
		t.Errorf("%d GET /app and %d token requests were made to an undeclared host", hits, len(r.gh.tokenRequests()))
	}
}

func TestServe_DefaultAPIURLIsAForgeHost(t *testing.T) {
	t.Parallel()
	r := newServeRig(t)
	data, err := os.ReadFile(r.opts.installFile)
	if err != nil {
		t.Fatal(err)
	}
	cfg, err := install.Parse(data)
	if err != nil {
		t.Fatal(err)
	}
	u, err := url.Parse(defaultAPIURL)
	if err != nil {
		t.Fatal(err)
	}
	if !cfg.IsForgeHost(u.Host) {
		t.Errorf("the default API URL %s is not accepted as a forge host", defaultAPIURL)
	}
}

func TestServe_MissingOrBadFlagsAreUsageErrors(t *testing.T) {
	t.Parallel()
	r := newServeRig(t)
	full := []string{
		"--install", r.opts.installFile, "--install-revision", installRev, "--store", "memory", "--checkpoint-dir", r.opts.checkpointDir,
		"--github-api-url", r.opts.apiURL, "--github-app-id", serveAppID, "--github-private-key-file", r.opts.privateKeyFile,
		"--github-webhook-secret-file", r.opts.webhookSecretFiles[0], "--repository", "7",
	}
	without := func(flag string) []string {
		out := slices.Clone(full)
		for i, a := range out {
			if a == flag {
				return slices.Delete(out, i, i+2)
			}
		}
		t.Fatalf("no %s in the base flags", flag)
		return nil
	}
	with := func(extra ...string) []string { return append(slices.Clone(full), extra...) }
	set := func(flag, value string) []string {
		out := slices.Clone(full)
		out[slices.Index(out, flag)+1] = value
		return out
	}
	tests := map[string][]string{
		"no install":             without("--install"),
		"no install revision":    without("--install-revision"),
		"short install revision": set("--install-revision", "abc"),
		"no checkpoint dir":      without("--checkpoint-dir"),
		"no app id":              without("--github-app-id"),
		"non numeric app id":     set("--github-app-id", "my-app"),
		"no private key":         without("--github-private-key-file"),
		"no webhook secret":      without("--github-webhook-secret-file"),
		"no repository":          without("--repository"),
		"repository by name":     set("--repository", "owner/name"),
		"unknown store":          set("--store", "sqlite"),
		"postgres without url":   set("--store", "postgres"),
		"url file with memory":   with("--postgres-url-file", "x"),
		"api url without slash":  set("--github-api-url", "https://api.github.com"),
		"api url not a URL":      set("--github-api-url", "ftp://x/"),
		"five webhook secrets":   with(repeatFlag("--github-webhook-secret-file", r.opts.webhookSecretFiles[0], 4)...),
		"graphql other host":     with("--github-graphql-url", "https://elsewhere.example.com/graphql"),
		"graphql other scheme":   with("--github-graphql-url", strings.Replace(r.opts.apiURL, "http://", "https://", 1)+"graphql"),
		"unknown flag":           with("--nope"),
		"positional argument":    with("extra"),
	}
	for name, args := range tests {
		t.Run(name, func(t *testing.T) {
			t.Parallel()
			var stderr bytes.Buffer
			err := runServe(t.Context(), args, io.Discard, &stderr)
			if !errors.Is(err, errUsage) {
				t.Fatalf("runServe = %v, want a usage error", err)
			}
			if !strings.Contains(stderr.String(), "usage: factory serve") {
				t.Errorf("no usage on stderr: %q", stderr.String())
			}
		})
	}
	if n := len(r.gh.tokenRequests()); n != 0 {
		t.Errorf("a usage error reached GitHub (%d token requests)", n)
	}
}

func repeatFlag(flag, value string, n int) []string {
	var out []string
	for range n {
		out = append(out, flag, value)
	}
	return out
}

func TestServe_WebhookSecretCountAndGraphQLOriginLimits(t *testing.T) {
	t.Parallel()
	r := newServeRig(t)
	secret := r.opts.webhookSecretFiles[0]
	ok := func(o serveOptions) bool { return o.problem() == "" }
	for n, want := range map[int]bool{api.MaxSecrets: true, api.MaxSecrets + 1: false} {
		o := r.opts
		o.webhookSecretFiles = nil
		for range n {
			o.webhookSecretFiles = append(o.webhookSecretFiles, secret)
		}
		if got := ok(o); got != want {
			t.Errorf("%d secret files: accepted = %v, want %v (%s)", n, got, want, o.problem())
		}
	}
	o := r.opts
	o.webhookSecretFiles = append(slices.Clone(o.webhookSecretFiles), secret, secret, secret, secret)
	if msg := o.problem(); !strings.Contains(msg, strconv.Itoa(api.MaxSecrets)) {
		t.Errorf("problem = %q, want it to name the limit", msg)
	}
	// The GraphQL override keeps the API origin, port included.
	for url, want := range map[string]bool{
		r.opts.apiURL + "api/graphql":                                              true,
		r.opts.apiURL + "graphql":                                                  true,
		"http://elsewhere.example.com/graphql":                                     false,
		strings.Replace(r.opts.apiURL, "http://", "https://", 1):                   false,
		strings.Replace(r.opts.apiURL, "127.0.0.1:", "127.0.0.1:1", 1) + "graphql": false,
	} {
		o := r.opts
		o.graphqlURL = url
		if got := ok(o); got != want {
			t.Errorf("graphql %q: accepted = %v, want %v (%s)", url, got, want, o.problem())
		}
	}
}

func TestServe_BadSecretFilesAreErrors(t *testing.T) {
	t.Parallel()
	r := newServeRig(t)
	empty := filepath.Join(t.TempDir(), "empty")
	if err := os.WriteFile(empty, []byte("\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	huge := filepath.Join(t.TempDir(), "huge")
	if err := os.WriteFile(huge, bytes.Repeat([]byte("a"), maxSecretFile+1), 0o600); err != nil {
		t.Fatal(err)
	}
	for name, mutate := range map[string]func(*serveOptions){
		"empty webhook secret":   func(o *serveOptions) { o.webhookSecretFiles = stringList{empty} },
		"oversized secret":       func(o *serveOptions) { o.webhookSecretFiles = stringList{huge} },
		"missing secret file":    func(o *serveOptions) { o.webhookSecretFiles = stringList{"/nonexistent/secret"} },
		"not a private key":      func(o *serveOptions) { o.privateKeyFile = o.webhookSecretFiles[0] },
		"checkpoint dir missing": func(o *serveOptions) { o.checkpointDir = "/nonexistent/dir" },
	} {
		o := r.opts
		mutate(&o)
		if _, err := buildServe(t.Context(), o, r.env(listen(t))); err == nil {
			t.Errorf("%s: accepted", name)
		}
	}
}

func TestServe_SecretsNeverInLogsOrErrors_SEC1(t *testing.T) {
	t.Parallel()
	r := newServeRig(t)
	// A postgres URL that cannot connect: its error must not carry the URL or its password.
	const pgPassword = "pg-password-secret"
	pgURL := "postgres://factory:" + pgPassword + "@127.0.0.1:1/lightsout?sslmode=disable"
	pgFile := filepath.Join(t.TempDir(), "pg-url")
	if err := os.WriteFile(pgFile, []byte(pgURL+"\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	bad := r.opts
	bad.store, bad.postgresURLFile = storePostgres, pgFile
	ctx, cancel := context.WithTimeout(t.Context(), 20*time.Second)
	defer cancel()
	_, pgErr := buildServe(ctx, bad, r.env(listen(t)))
	if pgErr == nil {
		t.Fatal("an unreachable postgres was accepted")
	}
	// A failing token endpoint, and a running server.
	failing := newServeRig(t)
	failing.gh.tokenStatus = http.StatusUnauthorized
	_, tokErr := buildServe(t.Context(), failing.opts, failing.env(listen(t)))
	run := r.start(listen(t))
	post(t, run.base, "ping", "00000000-0000-0000-0000-000000000002", `{}`)
	post(t, run.base, "issues", "00000000-0000-0000-0000-000000000003", `{"action":"opened","installation":{"id":42},"repository":{"id":999},"issue":{"id":1,"number":1}}`)
	run.cancel()

	secrets := []string{serveSecret, "PRIVATE KEY", pgURL, pgPassword, "ghs_secret_installation_token"}
	for _, text := range []struct{ name, s string }{
		{"logs", r.logs.String()},
		{"stderr", r.stderr.String()},
		{"postgres error", pgErr.Error()},
		{"token error", fmt.Sprint(tokErr)},
		{"failing logs", failing.logs.String()},
	} {
		for _, s := range secrets {
			if strings.Contains(text.s, s) {
				t.Errorf("%s contain a secret %q", text.name, s[:min(len(s), 12)])
			}
		}
	}
	// The PEM body itself, not just its header.
	body := strings.Join(strings.Split(strings.TrimSpace(r.pem), "\n")[1:3], "")
	if strings.Contains(r.logs.String(), body) || strings.Contains(r.stderr.String(), body) {
		t.Error("the private key leaked")
	}
	if r.logs.String() == "" {
		t.Error("nothing was logged: the checks above prove nothing")
	}
}

func TestServe_MemoryStoreRefusesReusedCheckpointDir_NFR4(t *testing.T) {
	t.Parallel()
	r := newServeRig(t)
	run := r.start(listen(t))
	const body = `{"zen":"hi"}`
	if got := postSigned(t, run.base, "ping", "00000000-0000-0000-0000-0000000000c1", body, signWith("whsec-unlisted", body)); got != http.StatusUnauthorized {
		t.Fatalf("badly signed webhook = %d, want 401", got)
	}
	run.cancel()
	if err := <-run.done; err != nil {
		t.Fatalf("Run after cancel = %v", err)
	}
	run.done <- nil // the cleanup waits on the channel too
	tokensBefore, appBefore := len(r.gh.tokenRequests()), r.gh.appRequests()

	_, err := buildServe(t.Context(), r.opts, r.env(listen(t)))
	if err == nil || !strings.Contains(err.Error(), "memory store needs an empty --checkpoint-dir") {
		t.Fatalf("second start with the same directory: err = %v, want the empty --checkpoint-dir error", err)
	}
	if n := len(r.gh.tokenRequests()) - tokensBefore; n != 0 {
		t.Errorf("%d token requests after the refusal", n)
	}
	if n := r.gh.appRequests() - appBefore; n != 0 {
		t.Errorf("%d GET /app calls after the refusal", n)
	}
	if strings.Contains(r.logs.String(), "checkpoints start empty") {
		t.Error("the memory-store warning still claims the checkpoints start empty")
	}
}

// editInstall rewrites the rig's install config file.
func (r *serveRig) editInstall(edit func(doc string) string) {
	r.t.Helper()
	data, err := os.ReadFile(r.opts.installFile)
	if err != nil {
		r.t.Fatal(err)
	}
	doc := edit(string(data))
	if doc == string(data) {
		r.t.Fatal("the edit changed nothing")
	}
	if err = os.WriteFile(r.opts.installFile, []byte(doc), 0o600); err != nil {
		r.t.Fatal(err)
	}
}

func TestServe_RefusesToStartWithoutAUsableControlIssue_SEC6(t *testing.T) {
	t.Parallel()
	tests := []struct {
		name  string
		setup func(r *serveRig)
		want  string
	}{
		{"no control issue", func(r *serveRig) {
			r.editInstall(func(doc string) string {
				return strings.Replace(doc, `halt: { controlIssue: { repo: "7", number: 5 } }`+"\n", "", 1)
			})
		}, "halt.controlIssue"},
		{"control repo out of scope", func(r *serveRig) {
			r.editInstall(func(doc string) string { return strings.Replace(doc, `repo: "7"`, `repo: "9"`, 1) })
		}, "--repository"},
		{"control issue not found", func(r *serveRig) {
			r.gh.mu.Lock()
			delete(r.gh.issues, 5)
			r.gh.mu.Unlock()
		}, "does not exist"},
		{"control issue is a pull request", func(r *serveRig) {
			r.gh.mu.Lock()
			r.gh.issues[5] = fakeIssue{pr: true}
			r.gh.mu.Unlock()
		}, "pull request"},
	}
	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			r := newServeRig(t)
			tc.setup(r)
			app, err := buildServe(t.Context(), r.opts, r.env(listen(t)))
			if err == nil {
				_ = app.close()
				t.Fatal("buildServe succeeded")
			}
			if !strings.Contains(err.Error(), "SEC-6") || !strings.Contains(err.Error(), tc.want) {
				t.Errorf("error %q does not name SEC-6 and %q", err, tc.want)
			}
		})
	}
}

func TestServe_CreatesRunningHaltState_SEC6(t *testing.T) {
	t.Parallel()
	r := newServeRig(t)
	app, err := buildServe(t.Context(), r.opts, r.env(listen(t)))
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = app.close() })
	if err = app.st.Tx(t.Context(), func(ctx context.Context, tx store.Txn) error {
		s, _, lerr := halt.Load(ctx, tx, "42")
		if lerr != nil {
			return lerr
		}
		if s.Halted || s.Generation != 0 {
			return fmt.Errorf("state = %+v, want running at generation 0", s)
		}
		return nil
	}); err != nil {
		t.Fatalf("the halt state after startup: %v", err)
	}
}
