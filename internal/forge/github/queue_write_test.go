// Copyright 2026 The Lightsout Authors
// SPDX-License-Identifier: Apache-2.0

package github_test

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"strconv"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/google/go-cmp/cmp"

	"github.com/elliott-davis/lightsout/internal/forge"
	"github.com/elliott-davis/lightsout/internal/forge/github"
)

const (
	qwPR     = 7
	qwNode   = "PR_node7"
	qwSecret = "SECRET-MESSAGE"
)

// qwCall is one GraphQL request the fixture saw.
type qwCall struct {
	kind string // "read", "list", "enqueue" or "dequeue"
	vars map[string]any
	auth string
}

// qwReply is one scripted answer.
type qwReply struct {
	status int
	body   string
	header map[string]string
	hang   bool // wait until the client gives up
}

// qwRig serves a repository, the pre-read and the two mutations from scripts. Each kind plays its replies in order,
// and the last one repeats, so the pre-read and the read-back can differ.
type qwRig struct {
	t     *testing.T
	f     *fixtureServer
	mu    sync.Mutex
	calls []qwCall
	reads []qwReply
	muts  []qwReply
	w     *github.QueueWriter
}

func newQWRig(t *testing.T, opts ...func(*github.QueueWriterConfig)) *qwRig {
	t.Helper()
	r := &qwRig{t: t, f: newFixtureServer(t)}
	r.f.json(repoAPI, `{"id":1000,"name":"app","owner":{"login":"acme"},"default_branch":"main"}`)
	r.f.on("/graphql", r.serve)
	cfg := github.QueueWriterConfig{
		BaseURL: r.f.srv.URL + "/", Tokens: staticToken("queue-tok"), Reader: r.f.client(func(c *github.Config) { c.Tokens = staticToken("read-tok") }),
		Clock: func() time.Time { return testNow },
	}
	for _, o := range opts {
		o(&cfg)
	}
	w, err := github.NewQueueWriter(cfg)
	if err != nil {
		t.Fatal(err)
	}
	r.w = w
	return r
}

func (r *qwRig) serve(w http.ResponseWriter, req *http.Request) {
	var in struct {
		Query     string         `json:"query"`
		Variables map[string]any `json:"variables"`
	}
	if err := json.NewDecoder(req.Body).Decode(&in); err != nil {
		r.t.Error(err)
	}
	kind := "read"
	switch {
	case strings.Contains(in.Query, "enqueuePullRequest"):
		kind = "enqueue"
	case strings.Contains(in.Query, "dequeuePullRequest"):
		kind = "dequeue"
	case strings.Contains(in.Query, "mergeQueue(branch"):
		kind = "list"
	}
	r.mu.Lock()
	r.calls = append(r.calls, qwCall{kind: kind, vars: in.Variables, auth: req.Header.Get("Authorization")})
	script := &r.reads
	if kind == "enqueue" || kind == "dequeue" {
		script = &r.muts
	}
	if kind == "list" {
		r.mu.Unlock()
		_, _ = io.WriteString(w, `{"data":{"repository":{"databaseId":1000,"mergeQueue":{"entries":{"totalCount":0,"nodes":[]}}}}}`)
		return
	}
	if len(*script) == 0 {
		r.mu.Unlock()
		r.t.Errorf("an unscripted %s request", kind)
		w.WriteHeader(http.StatusInternalServerError)
		return
	}
	rep := (*script)[0]
	if len(*script) > 1 {
		*script = (*script)[1:]
	}
	r.mu.Unlock()
	if rep.hang {
		select {
		case <-req.Context().Done():
		case <-time.After(5 * time.Second):
		}
		return
	}
	w.Header().Set("Content-Type", "application/json")
	for k, v := range rep.header {
		w.Header().Set(k, v)
	}
	if rep.status != 0 {
		w.WriteHeader(rep.status)
	}
	_, _ = io.WriteString(w, rep.body)
}

func (r *qwRig) count(kind string) int {
	r.mu.Lock()
	defer r.mu.Unlock()
	n := 0
	for _, c := range r.calls {
		if c.kind == kind {
			n++
		}
	}
	return n
}

func (r *qwRig) callsOf(kind string) []qwCall {
	r.mu.Lock()
	defer r.mu.Unlock()
	var out []qwCall
	for _, c := range r.calls {
		if c.kind == kind {
			out = append(out, c)
		}
	}
	return out
}

// readReply is a pre-read answer. entry is "", "queued" or "built".
func readReply(state string, draft bool, base, head, entry string) qwReply {
	e := "null"
	switch entry {
	case "queued":
		e = `{"state":"QUEUED","headCommit":null}`
	case "built":
		e = fmt.Sprintf(`{"state":"AWAITING_CHECKS","headCommit":{"oid":%q}}`, sha1c)
	}
	return qwReply{body: fmt.Sprintf(`{"data":{"repository":{"databaseId":1000,"defaultBranchRef":{"name":"main"},"pullRequest":{"id":%q,"number":%d,"state":%q,"isDraft":%t,`+
		`"baseRefName":%q,"headRefOid":%q,"mergeQueueEntry":%s}}}}`, qwNode, qwPR, state, draft, base, head, e)}
}

func openAt(head string) qwReply { return readReply("OPEN", false, "main", head, "") }

func queuedAt() qwReply { return readReply("OPEN", false, "main", sha1a, "queued") }

// prReplyWith is a pre-read answer built from sound defaults and then changed by mod, which may set or delete keys of
// the repository and of the pull request.
func prReplyWith(mod func(repo, pr map[string]any)) qwReply {
	pr := map[string]any{"id": qwNode, "number": qwPR, "state": "OPEN", "isDraft": false, "baseRefName": "main", "headRefOid": sha1a, "mergeQueueEntry": nil}
	repo := map[string]any{"databaseId": 1000, "defaultBranchRef": map[string]any{"name": "main"}, "pullRequest": pr}
	mod(repo, pr)
	b, err := json.Marshal(map[string]any{"data": map[string]any{"repository": repo}})
	if err != nil {
		panic(err)
	}
	return qwReply{body: string(b)}
}

// malformedReads are pre-read answers that GitHub's schema allows but the factory cannot trust (SEC-1, SEC-11): each
// must be ErrIncomplete, never ErrConflict, and must send no mutation.
func malformedReads() map[string]qwReply {
	return map[string]qwReply{
		"another repository":            prReplyWith(func(r, _ map[string]any) { r["databaseId"] = 2000 }),
		"another number":                prReplyWith(func(_, p map[string]any) { p["number"] = 8 }),
		"empty node id":                 prReplyWith(func(_, p map[string]any) { p["id"] = "" }),
		"head is not a SHA":             prReplyWith(func(_, p map[string]any) { p["headRefOid"] = "main" }),
		"empty base":                    prReplyWith(func(_, p map[string]any) { p["baseRefName"] = "" }),
		"entry in a state with no head": prReplyWith(func(_, p map[string]any) { p["mergeQueueEntry"] = map[string]any{"state": "LOCKED", "headCommit": nil} }),
		"missing isDraft":               prReplyWith(func(_, p map[string]any) { delete(p, "isDraft") }),
		"missing mergeQueueEntry":       prReplyWith(func(_, p map[string]any) { delete(p, "mergeQueueEntry") }),
		"empty state":                   prReplyWith(func(_, p map[string]any) { p["state"] = "" }),
		"unknown state":                 prReplyWith(func(_, p map[string]any) { p["state"] = "WEIRD" }),
		"missing defaultBranchRef":      prReplyWith(func(r, _ map[string]any) { delete(r, "defaultBranchRef") }),
		"empty defaultBranchRef":        prReplyWith(func(r, _ map[string]any) { r["defaultBranchRef"] = map[string]any{"name": ""} }),
		"built entry with empty state": prReplyWith(func(_, p map[string]any) {
			p["mergeQueueEntry"] = map[string]any{"state": "", "headCommit": map[string]any{"oid": sha1c}}
		}),
		"built entry with unknown state": prReplyWith(func(_, p map[string]any) {
			p["mergeQueueEntry"] = map[string]any{"state": "WEIRD", "headCommit": map[string]any{"oid": sha1c}}
		}),
	}
}

// enqueueReply is a mutation answer that names the given pull request, repository, head and base.
func enqueueReply(number, db int, head, base string, built bool) qwReply {
	hc := "null"
	if built {
		hc = fmt.Sprintf(`{"oid":%q}`, sha1c)
	}
	return qwReply{body: fmt.Sprintf(`{"data":{"enqueuePullRequest":{"mergeQueueEntry":{"state":"QUEUED","headCommit":%s,`+
		`"pullRequest":{"number":%d,"headRefOid":%q,"baseRefName":%q,"repository":{"databaseId":%d}}}}}}`, hc, number, head, base, db)}
}

func dequeueReply(number, db int) qwReply {
	return qwReply{body: fmt.Sprintf(`{"data":{"dequeuePullRequest":{"mergeQueueEntry":{"pullRequest":{"number":%d,"repository":{"databaseId":%d}}}}}}`, number, db)}
}

// gqlErrReply is a 200 answer with a typed GraphQL error whose message is planted text.
func gqlErrReply(typ string) qwReply {
	return qwReply{body: fmt.Sprintf(`{"data":null,"errors":[{"type":%q,"message":%q,"path":["enqueuePullRequest"]}]}`, typ, qwSecret)}
}

func statusReply(code int) qwReply {
	return qwReply{status: code, body: fmt.Sprintf(`{"message":%q}`, qwSecret)}
}

func noText(t *testing.T, err error) {
	t.Helper()
	if err != nil && strings.Contains(err.Error(), qwSecret) {
		t.Errorf("the error carries the forge's message: %v", err)
	}
}

func TestEnqueue_StaleHeadBeforeCallSendsNothing_INTG1(t *testing.T) {
	t.Parallel()
	r := newQWRig(t)
	r.reads = []qwReply{openAt(sha1b)}
	_, err := r.w.Enqueue(t.Context(), repoID, qwPR, sha1a)
	if !errors.Is(err, forge.ErrConflict) {
		t.Fatalf("err = %v, want ErrConflict", err)
	}
	if n := r.count("enqueue"); n != 0 {
		t.Fatalf("%d mutations for a stale head, want 0", n)
	}
}

func TestEnqueue_HeadMovedDuringCallIsConflict_INTG1(t *testing.T) {
	t.Parallel()
	for name, mut := range map[string]qwReply{"GitHub refuses the stale head": gqlErrReply("UNPROCESSABLE"), "lost reply": statusReply(http.StatusBadGateway)} {
		t.Run(name, func(t *testing.T) {
			t.Parallel()
			r := newQWRig(t)
			r.reads = []qwReply{openAt(sha1a), openAt(sha1b)}
			r.muts = []qwReply{mut}
			_, err := r.w.Enqueue(t.Context(), repoID, qwPR, sha1a)
			if !errors.Is(err, forge.ErrConflict) {
				t.Fatalf("err = %v, want ErrConflict", err)
			}
			noText(t, err)
			if n := r.count("enqueue"); n != 1 {
				t.Fatalf("%d mutations, want 1", n)
			}
			// INTG-1 ("a stale enqueue changes nothing", #37): no cleanup or other mutation follows. That GitHub itself
			// refuses a stale expectedHeadOid is confirmed by the WI-12c/WI-40 fixtures, not by this fake.
			if n := r.count("dequeue"); n != 0 {
				t.Fatalf("%d dequeues, want 0", n)
			}
		})
	}
}

func TestEnqueue_RetargetRefused_INTG1(t *testing.T) {
	t.Parallel()
	t.Run("base changed at the pre-read", func(t *testing.T) {
		t.Parallel()
		r := newQWRig(t)
		r.reads = []qwReply{readReply("OPEN", false, "release", sha1a, "")}
		_, err := r.w.Enqueue(t.Context(), repoID, qwPR, sha1a)
		if !errors.Is(err, forge.ErrConflict) {
			t.Fatalf("err = %v, want ErrConflict", err)
		}
		if n := r.count("enqueue"); n != 0 {
			t.Fatalf("%d mutations, want 0", n)
		}
	})
	t.Run("the answer names another base", func(t *testing.T) {
		t.Parallel()
		r := newQWRig(t)
		r.reads = []qwReply{openAt(sha1a)}
		r.muts = []qwReply{enqueueReply(qwPR, 1000, sha1a, "release", false)}
		_, err := r.w.Enqueue(t.Context(), repoID, qwPR, sha1a)
		if !errors.Is(err, forge.ErrIncomplete) || errors.Is(err, forge.ErrConflict) {
			t.Fatalf("err = %v, want ErrIncomplete and not ErrConflict", err)
		}
	})
	t.Run("a typed error and a read-back that shows a retarget", func(t *testing.T) {
		t.Parallel()
		r := newQWRig(t)
		r.reads = []qwReply{openAt(sha1a), readReply("OPEN", false, "release", sha1a, "")}
		r.muts = []qwReply{gqlErrReply("UNPROCESSABLE")}
		_, err := r.w.Enqueue(t.Context(), repoID, qwPR, sha1a)
		if !errors.Is(err, forge.ErrConflict) {
			t.Fatalf("err = %v, want ErrConflict", err)
		}
		noText(t, err)
	})
}

func TestEnqueue_MutationAlwaysCarriesExpectedHead_INTG1(t *testing.T) {
	t.Parallel()
	for _, built := range []bool{false, true} {
		t.Run(fmt.Sprintf("built=%t", built), func(t *testing.T) {
			t.Parallel()
			r := newQWRig(t)
			r.reads = []qwReply{openAt(sha1a)}
			r.muts = []qwReply{enqueueReply(qwPR, 1000, sha1a, "main", built)}
			got, err := r.w.Enqueue(t.Context(), repoID, qwPR, sha1a)
			if err != nil {
				t.Fatal(err)
			}
			want := forge.QueueEntry{Repo: repoID, PR: qwPR, HeadSHA: sha1a, State: forge.QueueQueued}
			if built {
				want.State = forge.QueueInGroup
			}
			if diff := cmp.Diff(want, got); diff != "" {
				t.Errorf("entry (-want +got):\n%s", diff)
			}
			muts := r.callsOf("enqueue")
			if len(muts) != 1 {
				t.Fatalf("%d mutations, want 1", len(muts))
			}
			if diff := cmp.Diff(map[string]any{"id": qwNode, "h": sha1a}, muts[0].vars); diff != "" {
				t.Errorf("variables (-want +got):\n%s", diff)
			}
		})
	}
	if !strings.Contains(github.EnqueueMutation, "expectedHeadOid:$h") {
		t.Error("the enqueue document does not send expectedHeadOid")
	}
}

func TestEnqueue_RefusesClosedDraftMergedUnknownMalformed_INTG1(t *testing.T) {
	t.Parallel()
	notFound := qwReply{body: fmt.Sprintf(`{"data":{"repository":{"databaseId":1000,"pullRequest":null}},"errors":[{"type":"NOT_FOUND","path":["repository","pullRequest"],"message":%q}]}`, qwSecret)}
	notFoundElsewhere := qwReply{body: `{"data":{"repository":null},"errors":[{"type":"NOT_FOUND","path":["repository"]}]}`}
	tests := []struct {
		name     string
		read     qwReply
		pr       int
		head     string
		want     error
		requests bool // whether any request is expected
	}{
		{"closed", readReply("CLOSED", false, "main", sha1a, ""), qwPR, sha1a, forge.ErrConflict, true},
		{"merged", readReply("MERGED", false, "main", sha1a, ""), qwPR, sha1a, forge.ErrConflict, true},
		{"draft", readReply("OPEN", true, "main", sha1a, ""), qwPR, sha1a, forge.ErrConflict, true},
		{"unknown", notFound, qwPR, sha1a, forge.ErrNotFound, true},
		{"not found at another path is incomplete", notFoundElsewhere, qwPR, sha1a, forge.ErrIncomplete, true},
		{"pr zero", qwReply{}, 0, sha1a, forge.ErrInvalid, false},
		{"pr negative", qwReply{}, -3, sha1a, forge.ErrInvalid, false},
		{"empty head", qwReply{}, qwPR, "", forge.ErrInvalid, false},
		{"short head", qwReply{}, qwPR, "abc", forge.ErrInvalid, false},
		{"uppercase head", qwReply{}, qwPR, strings.ToUpper(sha1a), forge.ErrInvalid, false},
		{"ref name as head", qwReply{}, qwPR, "main", forge.ErrInvalid, false},
	}
	for name, read := range malformedReads() { // INTG-1, SEC-11
		tests = append(tests, struct {
			name     string
			read     qwReply
			pr       int
			head     string
			want     error
			requests bool
		}{"malformed pre-read: " + name, read, qwPR, sha1a, forge.ErrIncomplete, true})
	}
	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			r := newQWRig(t)
			r.reads = []qwReply{tc.read}
			_, err := r.w.Enqueue(t.Context(), repoID, tc.pr, tc.head)
			if !errors.Is(err, tc.want) {
				t.Fatalf("err = %v, want %v", err, tc.want)
			}
			if !errors.Is(tc.want, forge.ErrConflict) && errors.Is(err, forge.ErrConflict) {
				t.Fatalf("err = %v, must not be ErrConflict", err)
			}
			noText(t, err)
			if n := r.count("enqueue"); n != 0 {
				t.Errorf("%d mutations, want 0", n)
			}
			if n := len(r.f.requests()); !tc.requests && n != 0 {
				t.Errorf("%d requests for a malformed call, want 0", n)
			}
		})
	}
}

func TestEnqueue_AlreadyQueuedReturnsEntryWithoutWrite_INTG1(t *testing.T) {
	t.Parallel()
	for entry, st := range map[string]forge.QueueState{"queued": forge.QueueQueued, "built": forge.QueueInGroup} {
		t.Run(entry, func(t *testing.T) {
			t.Parallel()
			r := newQWRig(t)
			r.reads = []qwReply{readReply("OPEN", false, "main", sha1a, entry)}
			got, err := r.w.Enqueue(t.Context(), repoID, qwPR, sha1a)
			if err != nil {
				t.Fatal(err)
			}
			if want := (forge.QueueEntry{Repo: repoID, PR: qwPR, HeadSHA: sha1a, State: st}); got != want {
				t.Errorf("entry = %+v, want %+v", got, want)
			}
			if n := r.count("enqueue"); n != 0 {
				t.Errorf("%d mutations for a queued pull request, want 0", n)
			}
		})
	}
}

func TestEnqueue_LostReplyResolvedByReadBack_INTG1(t *testing.T) {
	t.Parallel()
	tests := []struct {
		name string
		mut  qwReply
		cfg  func(*github.QueueWriterConfig)
	}{
		{"502", statusReply(http.StatusBadGateway), nil},
		{"timeout", qwReply{hang: true}, func(c *github.QueueWriterConfig) { c.HTTPClient = &http.Client{Timeout: 150 * time.Millisecond} }},
		{"null entry", qwReply{body: `{"data":{"enqueuePullRequest":{"mergeQueueEntry":null}}}`}, nil},
		{"null data", qwReply{body: `{"data":null}`}, nil},
	}
	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			var opts []func(*github.QueueWriterConfig)
			if tc.cfg != nil {
				opts = append(opts, tc.cfg)
			}
			t.Run("queued", func(t *testing.T) {
				r := newQWRig(t, opts...)
				r.reads = []qwReply{openAt(sha1a), queuedAt()}
				r.muts = []qwReply{tc.mut}
				got, err := r.w.Enqueue(t.Context(), repoID, qwPR, sha1a)
				if err != nil {
					t.Fatal(err)
				}
				if want := (forge.QueueEntry{Repo: repoID, PR: qwPR, HeadSHA: sha1a, State: forge.QueueQueued}); got != want {
					t.Errorf("entry = %+v, want %+v", got, want)
				}
				if n := r.count("enqueue"); n != 1 {
					t.Errorf("%d mutations, want exactly 1", n)
				}
			})
			t.Run("not queued stays an error", func(t *testing.T) {
				r := newQWRig(t, opts...)
				r.reads = []qwReply{openAt(sha1a)}
				r.muts = []qwReply{tc.mut}
				_, err := r.w.Enqueue(t.Context(), repoID, qwPR, sha1a)
				if err == nil || errors.Is(err, forge.ErrConflict) {
					t.Fatalf("err = %v, want a non-conflict error", err)
				}
				noText(t, err)
				if n := r.count("enqueue"); n != 1 {
					t.Errorf("%d mutations, want exactly 1", n)
				}
			})
		})
	}
}

func TestEnqueue_QueueListGapStillQueued_INTG1(t *testing.T) {
	t.Parallel()
	r := newQWRig(t)
	r.reads = []qwReply{openAt(sha1a), queuedAt()}
	r.muts = []qwReply{statusReply(http.StatusBadGateway)}
	got, err := r.w.Enqueue(t.Context(), repoID, qwPR, sha1a)
	if err != nil || got.State != forge.QueueQueued {
		t.Fatalf("Enqueue = %+v, %v, want queued", got, err)
	}
	// The queue's list shows nothing yet, as GitHub's can lag: the pull request's own entry decides.
	list, err := r.w.QueueEntries(t.Context(), repoID)
	if err != nil || len(list) != 0 {
		t.Fatalf("QueueEntries = %+v, %v, want an empty list", list, err)
	}
	if n := r.count("list"); n != 1 {
		t.Errorf("the queue list was read %d times, want only by QueueEntries", n)
	}
}

func TestEnqueue_ForeignAnswerOrRefusalNeverSucceeds_INTG1(t *testing.T) {
	t.Parallel()
	t.Run("a foreign answer is incomplete even if the pull request is queued", foreignAnswerIsIncomplete)
	t.Run("a refusal keeps its kind even if the pull request is queued", refusalKeepsItsKind)
	t.Run("a failed read-back is never a conflict", failedReadBackIsNotConflict)
}

func foreignAnswerIsIncomplete(t *testing.T) {
	t.Parallel()
	{
		answers := map[string]qwReply{
			"number":          enqueueReply(8, 1000, sha1a, "main", false),
			"database":        enqueueReply(qwPR, 2000, sha1a, "main", false),
			"head":            enqueueReply(qwPR, 1000, sha1b, "main", false),
			"base":            enqueueReply(qwPR, 1000, sha1a, "release", false),
			"no pull request": {body: `{"data":{"enqueuePullRequest":{"mergeQueueEntry":{"state":"QUEUED","headCommit":null,"pullRequest":null}}}}`},
		}
		for name, ans := range answers {
			t.Run(name, func(t *testing.T) {
				t.Parallel()
				r := newQWRig(t)
				r.reads = []qwReply{openAt(sha1a), queuedAt()}
				r.muts = []qwReply{ans}
				_, err := r.w.Enqueue(t.Context(), repoID, qwPR, sha1a)
				if !errors.Is(err, forge.ErrIncomplete) || errors.Is(err, forge.ErrConflict) {
					t.Fatalf("err = %v, want ErrIncomplete and not ErrConflict", err)
				}
				if n := r.count("read"); n != 1 {
					t.Errorf("%d pre-reads, want 1 and no read-back", n)
				}
			})
		}
	}
}

func refusalKeepsItsKind(t *testing.T) {
	t.Parallel()
	{
		tests := []struct {
			name string
			mut  qwReply
			want error
		}{
			{"FORBIDDEN", gqlErrReply("FORBIDDEN"), forge.ErrForbidden},
			{"NOT_FOUND", gqlErrReply("NOT_FOUND"), forge.ErrNotFound},
			{"another type", gqlErrReply("UNPROCESSABLE"), forge.ErrInvalid},
			{"HTTP 403", statusReply(http.StatusForbidden), forge.ErrForbidden},
			{"HTTP 404", statusReply(http.StatusNotFound), forge.ErrNotFound},
			{"HTTP 422", statusReply(http.StatusUnprocessableEntity), forge.ErrInvalid},
			{"HTTP 409", statusReply(http.StatusConflict), forge.ErrInvalid},
		}
		for _, tc := range tests {
			t.Run(tc.name, func(t *testing.T) {
				t.Parallel()
				r := newQWRig(t)
				r.reads = []qwReply{openAt(sha1a), queuedAt()}
				r.muts = []qwReply{tc.mut}
				_, err := r.w.Enqueue(t.Context(), repoID, qwPR, sha1a)
				if !errors.Is(err, tc.want) || errors.Is(err, forge.ErrConflict) {
					t.Fatalf("err = %v, want %v and not ErrConflict", err, tc.want)
				}
				noText(t, err)
				if n := r.count("enqueue"); n != 1 {
					t.Errorf("%d mutations, want 1", n)
				}
			})
		}
	}
}

func failedReadBackIsNotConflict(t *testing.T) {
	t.Parallel()
	for name, mut := range map[string]qwReply{"typed error": gqlErrReply("UNPROCESSABLE"), "502": statusReply(http.StatusBadGateway)} {
		t.Run(name, func(t *testing.T) {
			t.Parallel()
			r := newQWRig(t)
			r.reads = []qwReply{openAt(sha1a), statusReply(http.StatusInternalServerError)}
			r.muts = []qwReply{mut}
			_, err := r.w.Enqueue(t.Context(), repoID, qwPR, sha1a)
			if err == nil || errors.Is(err, forge.ErrConflict) {
				t.Fatalf("err = %v, want a non-conflict error", err)
			}
			if !strings.Contains(err.Error(), "read-back failed") {
				t.Errorf("err = %v, want it to say the read-back failed", err)
			}
			noText(t, err)
		})
	}
}

// rotatingToken hands out queue-1, then a fresh token after the first is invalidated.
type rotatingToken struct {
	mu sync.Mutex
	n  int
}

func (r *rotatingToken) Token(context.Context) (string, error) {
	r.mu.Lock()
	defer r.mu.Unlock()
	if r.n == 0 {
		r.n = 1
	}
	return fmt.Sprintf("queue-%d", r.n), nil
}

func (r *rotatingToken) Invalidate(tok string) {
	r.mu.Lock()
	defer r.mu.Unlock()
	if tok == fmt.Sprintf("queue-%d", r.n) {
		r.n++
	}
}

func TestEnqueue_401ReplaySendsOneMoreMutation_INTG1(t *testing.T) {
	t.Parallel()
	r := newQWRig(t, func(c *github.QueueWriterConfig) { c.Tokens = &rotatingToken{} })
	r.reads = []qwReply{openAt(sha1a)}
	r.muts = []qwReply{statusReply(http.StatusUnauthorized), enqueueReply(qwPR, 1000, sha1a, "main", false)}
	got, err := r.w.Enqueue(t.Context(), repoID, qwPR, sha1a)
	if err != nil || got.State != forge.QueueQueued {
		t.Fatalf("Enqueue = %+v, %v", got, err)
	}
	muts := r.callsOf("enqueue")
	if len(muts) != 2 {
		t.Fatalf("%d mutation POSTs, want the first and one replay", len(muts))
	}
	if muts[0].auth != "Bearer queue-1" || muts[1].auth != "Bearer queue-2" {
		t.Errorf("tokens = %q, %q, want the stale then a fresh one", muts[0].auth, muts[1].auth)
	}
	if diff := cmp.Diff(muts[0].vars, muts[1].vars); diff != "" {
		t.Errorf("the replay changed the variables:\n%s", diff)
	}
}

func TestEnqueue_RateLimited_INTG1(t *testing.T) {
	t.Parallel()
	limited := qwReply{header: map[string]string{"Retry-After": "30"}, body: fmt.Sprintf(`{"data":null,"errors":[{"type":"RATE_LIMITED","message":%q}]}`, qwSecret)}
	t.Run("on the mutation", func(t *testing.T) {
		t.Parallel()
		r := newQWRig(t)
		r.reads = []qwReply{openAt(sha1a)}
		r.muts = []qwReply{limited}
		_, err := r.w.Enqueue(t.Context(), repoID, qwPR, sha1a)
		var rl *forge.RateLimitError
		if !errors.As(err, &rl) || rl.RetryAfter != 30*time.Second {
			t.Fatalf("err = %v, want a rate limit of 30s", err)
		}
		noText(t, err)
		if n := r.count("read"); n != 1 {
			t.Errorf("%d reads, want no read-back after a rate limit", n)
		}
	})
	t.Run("on the pre-read", func(t *testing.T) {
		t.Parallel()
		r := newQWRig(t)
		r.reads = []qwReply{limited}
		_, err := r.w.Enqueue(t.Context(), repoID, qwPR, sha1a)
		if !errors.Is(err, forge.ErrRateLimited) {
			t.Fatalf("err = %v, want a rate limit", err)
		}
		if n := r.count("enqueue"); n != 0 {
			t.Errorf("%d mutations, want 0", n)
		}
	})
}

func TestDequeue_RemovesQueuedAndRefusesUnqueued_INTG1(t *testing.T) {
	t.Parallel()
	t.Run("a queued pull request", func(t *testing.T) {
		t.Parallel()
		r := newQWRig(t)
		r.reads = []qwReply{queuedAt()}
		r.muts = []qwReply{dequeueReply(qwPR, 1000)}
		if err := r.w.Dequeue(t.Context(), repoID, qwPR); err != nil {
			t.Fatal(err)
		}
		muts := r.callsOf("dequeue")
		if len(muts) != 1 || cmp.Diff(map[string]any{"id": qwNode}, muts[0].vars) != "" || muts[0].auth != "Bearer queue-tok" {
			t.Fatalf("mutations = %+v, want one with the node ID and the queue token", muts)
		}
	})
	t.Run("not queued", func(t *testing.T) {
		t.Parallel()
		r := newQWRig(t)
		r.reads = []qwReply{openAt(sha1a)}
		if err := r.w.Dequeue(t.Context(), repoID, qwPR); !errors.Is(err, forge.ErrInvalid) {
			t.Fatalf("err = %v, want ErrInvalid", err)
		}
		if n := r.count("dequeue"); n != 0 {
			t.Errorf("%d mutations, want 0", n)
		}
	})
	t.Run("unknown and malformed", func(t *testing.T) {
		t.Parallel()
		r := newQWRig(t)
		r.reads = []qwReply{{body: `{"data":{"repository":{"databaseId":1000,"pullRequest":null}},"errors":[{"type":"NOT_FOUND","path":["repository","pullRequest"]}]}`}}
		if err := r.w.Dequeue(t.Context(), repoID, qwPR); !errors.Is(err, forge.ErrNotFound) {
			t.Fatalf("err = %v, want ErrNotFound", err)
		}
		before := len(r.f.requests())
		if err := r.w.Dequeue(t.Context(), repoID, 0); !errors.Is(err, forge.ErrInvalid) {
			t.Fatalf("err = %v, want ErrInvalid", err)
		}
		if len(r.f.requests()) != before {
			t.Error("a malformed dequeue sent a request")
		}
	})
	t.Run("a mismatched answer", func(t *testing.T) {
		t.Parallel()
		r := newQWRig(t)
		r.reads = []qwReply{queuedAt()}
		for _, ans := range []qwReply{dequeueReply(8, 1000), dequeueReply(qwPR, 2000)} {
			r.muts = []qwReply{ans}
			if err := r.w.Dequeue(t.Context(), repoID, qwPR); !errors.Is(err, forge.ErrIncomplete) {
				t.Fatalf("err = %v, want ErrIncomplete", err)
			}
		}
		if n := r.count("read"); n != 2 {
			t.Errorf("%d reads, want no read-back for a mismatch", n)
		}
	})
	t.Run("an ambiguous outcome is read back and never retried", func(t *testing.T) {
		t.Parallel()
		r := newQWRig(t)
		r.reads = []qwReply{queuedAt(), openAt(sha1a)}
		r.muts = []qwReply{statusReply(http.StatusBadGateway)}
		if err := r.w.Dequeue(t.Context(), repoID, qwPR); err != nil {
			t.Fatalf("err = %v, want success once the read shows it is out of the queue", err)
		}
		r = newQWRig(t)
		r.reads = []qwReply{queuedAt()}
		r.muts = []qwReply{statusReply(http.StatusBadGateway)}
		err := r.w.Dequeue(t.Context(), repoID, qwPR)
		var api *github.APIError
		if !errors.As(err, &api) {
			t.Fatalf("err = %v, want the original 502", err)
		}
		noText(t, err)
		if n := r.count("dequeue"); n != 1 {
			t.Errorf("%d mutations, want exactly 1", n)
		}
	})
	t.Run("a typed error keeps its kind", func(t *testing.T) {
		t.Parallel()
		r := newQWRig(t)
		r.reads = []qwReply{queuedAt()}
		r.muts = []qwReply{gqlErrReply("FORBIDDEN")}
		err := r.w.Dequeue(t.Context(), repoID, qwPR)
		if !errors.Is(err, forge.ErrForbidden) {
			t.Fatalf("err = %v, want ErrForbidden", err)
		}
		noText(t, err)
	})
}

func TestQueueWriter_TransportRefusesAnythingButTheTwoMutations_SEC2(t *testing.T) {
	t.Parallel()
	var hits atomic.Int32
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		hits.Add(1)
		_, _ = io.WriteString(w, `{}`)
	}))
	t.Cleanup(srv.Close)
	const path = "/graphql"
	rt := github.MutationOnlyTransport(http.DefaultTransport, path)
	body := func(query string, vars map[string]any) string {
		b, err := json.Marshal(map[string]any{"query": query, "variables": vars})
		if err != nil {
			t.Fatal(err)
		}
		return string(b)
	}
	do := func(method, p, payload string) error {
		req, err := http.NewRequestWithContext(t.Context(), method, srv.URL+p, strings.NewReader(payload))
		if err != nil {
			t.Fatal(err)
		}
		resp, err := rt.RoundTrip(req)
		if resp != nil {
			_ = resp.Body.Close()
		}
		return err
	}
	good := map[string]any{"id": qwNode, "h": sha1a}
	enc := func(v string) string {
		b, err := json.Marshal(v)
		if err != nil {
			t.Fatal(err)
		}
		return string(b)
	}
	evil := enc(`mutation($id:ID!){mergePullRequest(input:{pullRequestId:$id}){clientMutationId}}`)
	dupQuery := `{"query":` + evil + `,"query":` + enc(github.DequeueMutation) + `,"variables":{"id":"` + qwNode + `"}}`
	caseQuery := `{"Query":` + evil + `,"query":` + enc(github.DequeueMutation) + `,"variables":{"id":"` + qwNode + `"}}`
	dupID := `{"query":` + enc(github.DequeueMutation) + `,"variables":{"id":"other","id":"` + qwNode + `"}}`
	refused := map[string]struct {
		method, path, body string
	}{
		"a GET":                   {http.MethodGet, path, ""},
		"a REST POST":             {http.MethodPost, "/repos/acme/app/pulls/7/merge", `{"sha":"x"}`},
		"another path":            {http.MethodPost, "/other", body(github.EnqueueMutation, good)},
		"mergePullRequest":        {http.MethodPost, path, body(`mutation($id:ID!){mergePullRequest(input:{pullRequestId:$id}){clientMutationId}}`, map[string]any{"id": qwNode})},
		"an extra jump variable":  {http.MethodPost, path, body(github.EnqueueMutation, map[string]any{"id": qwNode, "h": sha1a, "jump": true})},
		"a non-SHA h":             {http.MethodPost, path, body(github.EnqueueMutation, map[string]any{"id": qwNode, "h": "main"})},
		"an uppercase h":          {http.MethodPost, path, body(github.EnqueueMutation, map[string]any{"id": qwNode, "h": strings.ToUpper(sha1a)})},
		"an empty id":             {http.MethodPost, path, body(github.EnqueueMutation, map[string]any{"id": "", "h": sha1a})},
		"a number for id":         {http.MethodPost, path, body(github.EnqueueMutation, map[string]any{"id": 5, "h": sha1a})},
		"no h on enqueue":         {http.MethodPost, path, body(github.EnqueueMutation, map[string]any{"id": qwNode})},
		"h on dequeue":            {http.MethodPost, path, body(github.DequeueMutation, good)},
		"the document edited":     {http.MethodPost, path, body(github.EnqueueMutation+" ", good)},
		"an unknown member":       {http.MethodPost, path, `{"query":"x","variables":{},"operationName":"y"}`},
		"not JSON":                {http.MethodPost, path, `mutation`},
		"an oversized body":       {http.MethodPost, path, body(github.EnqueueMutation, map[string]any{"id": strings.Repeat("x", 70<<10), "h": sha1a})},
		"a duplicate query key":   {http.MethodPost, path, dupQuery},
		"a case-variant key":      {http.MethodPost, path, caseQuery},
		"a duplicate id":          {http.MethodPost, path, dupID},
		"a case-variant variable": {http.MethodPost, path, `{"query":` + enc(github.DequeueMutation) + `,"variables":{"ID":"x","id":"` + qwNode + `"}}`},
		"trailing data":           {http.MethodPost, path, body(github.DequeueMutation, map[string]any{"id": qwNode}) + ` {}`},
	}
	for name, tc := range refused {
		if err := do(tc.method, tc.path, tc.body); !errors.Is(err, github.ErrQueueWriterScope) {
			t.Errorf("%s: err = %v, want ErrQueueWriterScope", name, err)
		}
	}
	if n := hits.Load(); n != 0 {
		t.Fatalf("the server saw %d requests, want 0", n)
	}
	// The two real mutations pass.
	if err := do(http.MethodPost, path, body(github.EnqueueMutation, good)); err != nil {
		t.Errorf("the enqueue mutation: %v", err)
	}
	if err := do(http.MethodPost, path, body(github.DequeueMutation, map[string]any{"id": qwNode})); err != nil {
		t.Errorf("the dequeue mutation: %v", err)
	}
	if n := hits.Load(); n != 2 {
		t.Errorf("the server saw %d requests, want the 2 mutations", n)
	}
}

func TestQueueWriter_TokensAreSeparated_SEC3(t *testing.T) {
	t.Parallel()
	r := newQWRig(t)
	r.reads = []qwReply{openAt(sha1a)}
	r.muts = []qwReply{enqueueReply(qwPR, 1000, sha1a, "main", false)}
	if _, err := r.w.Enqueue(t.Context(), repoID, qwPR, sha1a); err != nil {
		t.Fatal(err)
	}
	if _, err := r.w.QueueEntries(t.Context(), repoID); err != nil {
		t.Fatal(err)
	}
	if _, err := r.w.MergeGroups(t.Context(), repoID); err != nil {
		t.Fatal(err)
	}
	var queueTok int
	for _, c := range r.callsOf("enqueue") {
		if c.auth != "Bearer queue-tok" {
			t.Errorf("the mutation carried %q", c.auth)
		}
	}
	for _, a := range r.f.auth {
		switch a {
		case "Bearer queue-tok":
			queueTok++
		case "Bearer read-tok":
		default:
			t.Errorf("a request carried %q", a)
		}
	}
	if queueTok != 1 {
		t.Errorf("the queue token went on %d requests, want only the mutation", queueTok)
	}
	if _, err := github.NewQueueWriter(github.QueueWriterConfig{BaseURL: r.f.srv.URL + "/", Reader: r.f.client()}); err == nil {
		t.Error("a queue writer with no token source was built")
	}
	if _, err := github.NewQueueWriter(github.QueueWriterConfig{BaseURL: r.f.srv.URL + "/", Tokens: staticToken("x")}); err == nil {
		t.Error("a queue writer with no reader was built")
	}
}

func foreignErr(t *testing.T, err error) {
	t.Helper()
	var fe *github.ForeignQueueError
	if !errors.As(err, &fe) {
		t.Fatalf("err = %v, want a ForeignQueueError", err)
	}
	if !errors.Is(err, forge.ErrIncomplete) || errors.Is(err, forge.ErrConflict) {
		t.Fatalf("err = %v, want ErrIncomplete and never ErrConflict", err)
	}
	if fe.Repo != repoID || fe.PR != qwPR {
		t.Errorf("ForeignQueueError = %+v, want %s#%d", fe, repoID, qwPR)
	}
}

func TestEnqueue_ForeignQueue_INTG1(t *testing.T) {
	t.Parallel()
	onRelease := readReply("OPEN", false, "release", sha1a, "queued")
	t.Run("an ambiguous outcome and a read-back queued on another base sends no dequeue", func(t *testing.T) {
		t.Parallel()
		r := newQWRig(t)
		r.reads = []qwReply{openAt(sha1a), onRelease}
		r.muts = []qwReply{statusReply(http.StatusBadGateway)}
		_, err := r.w.Enqueue(t.Context(), repoID, qwPR, sha1a)
		foreignErr(t, err)
		if n := r.count("dequeue"); n != 0 {
			t.Errorf("%d dequeues, want 0", n)
		}
	})
	t.Run("an answer naming another base sends exactly one dequeue", func(t *testing.T) {
		t.Parallel()
		r := newQWRig(t)
		r.reads = []qwReply{openAt(sha1a)}
		r.muts = []qwReply{enqueueReply(qwPR, 1000, sha1a, "release", false), dequeueReply(qwPR, 1000)}
		_, err := r.w.Enqueue(t.Context(), repoID, qwPR, sha1a)
		foreignErr(t, err)
		deq := r.callsOf("dequeue")
		if len(deq) != 1 || deq[0].auth != "Bearer queue-tok" || cmp.Diff(map[string]any{"id": qwNode}, deq[0].vars) != "" {
			t.Errorf("dequeues = %+v, want one with the node ID and the queue token", deq)
		}
		if n := r.count("enqueue"); n != 1 {
			t.Errorf("%d enqueues, want 1", n)
		}
	})
	t.Run("a failing cleanup dequeue is still a ForeignQueueError", func(t *testing.T) {
		t.Parallel()
		r := newQWRig(t)
		r.reads = []qwReply{openAt(sha1a)}
		r.muts = []qwReply{enqueueReply(qwPR, 1000, sha1a, "release", false), statusReply(http.StatusBadGateway)}
		_, err := r.w.Enqueue(t.Context(), repoID, qwPR, sha1a)
		foreignErr(t, err)
		noText(t, err)
		if n := r.count("dequeue"); n != 1 {
			t.Errorf("%d dequeues, want exactly 1 and no retry", n)
		}
	})
	t.Run("a pre-read showing it queued on another base sends no mutation", func(t *testing.T) {
		t.Parallel()
		r := newQWRig(t)
		r.reads = []qwReply{onRelease}
		_, err := r.w.Enqueue(t.Context(), repoID, qwPR, sha1a)
		foreignErr(t, err)
		if n := r.count("enqueue") + r.count("dequeue"); n != 0 {
			t.Errorf("%d mutations, want 0", n)
		}
	})
	t.Run("a refusal and a read-back queued on another base sends no dequeue", func(t *testing.T) {
		t.Parallel()
		r := newQWRig(t)
		r.reads = []qwReply{openAt(sha1a), onRelease}
		r.muts = []qwReply{gqlErrReply("UNPROCESSABLE")}
		_, err := r.w.Enqueue(t.Context(), repoID, qwPR, sha1a)
		foreignErr(t, err)
		if n := r.count("dequeue"); n != 0 {
			t.Errorf("%d dequeues, want 0", n)
		}
	})
}

func TestEnqueue_AnswerEntryStateIsValidated_INTG1(t *testing.T) {
	t.Parallel()
	answer := func(state, hc string) qwReply {
		return qwReply{body: fmt.Sprintf(`{"data":{"enqueuePullRequest":{"mergeQueueEntry":{"state":%q,"headCommit":%s,`+
			`"pullRequest":{"number":%d,"headRefOid":%q,"baseRefName":"main","repository":{"databaseId":1000}}}}}}`, state, hc, qwPR, sha1a)}
	}
	for _, state := range []string{"UNMERGEABLE", "AWAITING_CHECKS", "", "LOCKED"} {
		t.Run(state+" with no merge commit", func(t *testing.T) {
			t.Parallel()
			r := newQWRig(t)
			r.reads = []qwReply{openAt(sha1a)}
			r.muts = []qwReply{answer(state, "null")}
			_, err := r.w.Enqueue(t.Context(), repoID, qwPR, sha1a)
			if !errors.Is(err, forge.ErrIncomplete) || errors.Is(err, forge.ErrConflict) {
				t.Fatalf("err = %v, want ErrIncomplete", err)
			}
		})
	}
	t.Run("a malformed merge commit", func(t *testing.T) {
		t.Parallel()
		r := newQWRig(t)
		r.reads = []qwReply{openAt(sha1a)}
		r.muts = []qwReply{answer("AWAITING_CHECKS", `{"oid":"nope"}`)}
		if _, err := r.w.Enqueue(t.Context(), repoID, qwPR, sha1a); !errors.Is(err, forge.ErrIncomplete) {
			t.Fatalf("err = %v, want ErrIncomplete", err)
		}
	})
	t.Run("an unknown state with a merge commit", func(t *testing.T) {
		t.Parallel()
		r := newQWRig(t)
		r.reads = []qwReply{openAt(sha1a)}
		r.muts = []qwReply{answer("WEIRD", fmt.Sprintf(`{"oid":%q}`, sha1c))}
		if _, err := r.w.Enqueue(t.Context(), repoID, qwPR, sha1a); !errors.Is(err, forge.ErrIncomplete) || errors.Is(err, forge.ErrConflict) {
			t.Fatalf("err = %v, want ErrIncomplete", err)
		}
	})
	t.Run("QUEUED with no merge commit is queued", func(t *testing.T) {
		t.Parallel()
		r := newQWRig(t)
		r.reads = []qwReply{openAt(sha1a)}
		r.muts = []qwReply{answer("QUEUED", "null")}
		got, err := r.w.Enqueue(t.Context(), repoID, qwPR, sha1a)
		if err != nil || got.State != forge.QueueQueued {
			t.Fatalf("Enqueue = %+v, %v, want queued", got, err)
		}
	})
}

func TestDequeue_MalformedPreReadIsIncomplete_SEC11(t *testing.T) {
	t.Parallel()
	for name, read := range malformedReads() {
		t.Run(name, func(t *testing.T) {
			t.Parallel()
			r := newQWRig(t)
			r.reads = []qwReply{read}
			err := r.w.Dequeue(t.Context(), repoID, qwPR)
			if !errors.Is(err, forge.ErrIncomplete) || errors.Is(err, forge.ErrConflict) {
				t.Fatalf("err = %v, want ErrIncomplete and not ErrConflict", err)
			}
			if n := r.count("dequeue"); n != 0 {
				t.Errorf("%d mutations, want 0", n)
			}
		})
	}
	t.Run("a read-back that omits mergeQueueEntry is not success", func(t *testing.T) {
		t.Parallel()
		r := newQWRig(t)
		r.reads = []qwReply{queuedAt(), prReplyWith(func(_, p map[string]any) { delete(p, "mergeQueueEntry") })}
		r.muts = []qwReply{statusReply(http.StatusBadGateway)}
		if err := r.w.Dequeue(t.Context(), repoID, qwPR); err == nil {
			t.Fatal("Dequeue succeeded on a read-back that did not show the queue entry")
		}
	})
}

func TestQueueWriter_FieldErrorBelowTheRootIsReadBack_INTG1(t *testing.T) {
	t.Parallel()
	nested := func(root string) qwReply {
		return qwReply{body: fmt.Sprintf(`{"data":{%q:null},"errors":[{"type":"INTERNAL","message":%q,"path":[%q,"mergeQueueEntry","headCommit"]}]}`, root, qwSecret, root)}
	}
	t.Run("enqueue that the read-back shows queued is success", func(t *testing.T) {
		t.Parallel()
		r := newQWRig(t)
		r.reads = []qwReply{openAt(sha1a), queuedAt()}
		r.muts = []qwReply{nested("enqueuePullRequest")}
		got, err := r.w.Enqueue(t.Context(), repoID, qwPR, sha1a)
		if err != nil || got.State != forge.QueueQueued {
			t.Fatalf("Enqueue = %+v, %v, want queued", got, err)
		}
	})
	t.Run("enqueue that the read-back shows not queued is an error", func(t *testing.T) {
		t.Parallel()
		r := newQWRig(t)
		r.reads = []qwReply{openAt(sha1a)}
		r.muts = []qwReply{nested("enqueuePullRequest")}
		_, err := r.w.Enqueue(t.Context(), repoID, qwPR, sha1a)
		if err == nil || errors.Is(err, forge.ErrConflict) {
			t.Fatalf("err = %v, want a non-conflict error", err)
		}
		noText(t, err)
	})
	t.Run("dequeue that the read-back shows not queued is nil", func(t *testing.T) {
		t.Parallel()
		r := newQWRig(t)
		r.reads = []qwReply{queuedAt(), openAt(sha1a)}
		r.muts = []qwReply{nested("dequeuePullRequest")}
		if err := r.w.Dequeue(t.Context(), repoID, qwPR); err != nil {
			t.Fatal(err)
		}
	})
	t.Run("an error at the root or with no path stays a refusal even if queued", func(t *testing.T) {
		t.Parallel()
		for name, mut := range map[string]qwReply{
			"NOT_FOUND at the root": gqlErrReply("NOT_FOUND"),
			"FORBIDDEN at the root": gqlErrReply("FORBIDDEN"),
			"no path":               {body: `{"data":null,"errors":[{"type":"FORBIDDEN","message":"x"}]}`},
		} {
			t.Run(name, func(t *testing.T) {
				t.Parallel()
				r := newQWRig(t)
				r.reads = []qwReply{openAt(sha1a), queuedAt()}
				r.muts = []qwReply{mut}
				if got, err := r.w.Enqueue(t.Context(), repoID, qwPR, sha1a); err == nil {
					t.Fatalf("Enqueue = %+v, want a refusal", got)
				}
			})
		}
	})
}

func TestEnqueue_Unmapped4xxIsRefusedNot408_INTG1(t *testing.T) {
	t.Parallel()
	for _, code := range []int{http.StatusMethodNotAllowed, http.StatusUnsupportedMediaType, http.StatusGone} {
		t.Run(strconv.Itoa(code), func(t *testing.T) {
			t.Parallel()
			r := newQWRig(t)
			r.reads = []qwReply{openAt(sha1a), queuedAt()}
			r.muts = []qwReply{statusReply(code)}
			got, err := r.w.Enqueue(t.Context(), repoID, qwPR, sha1a)
			if err == nil || !errors.Is(err, forge.ErrInvalid) || errors.Is(err, forge.ErrConflict) {
				t.Fatalf("Enqueue = %+v, %v, want ErrInvalid", got, err)
			}
			noText(t, err)
		})
	}
	t.Run("408 is read back", func(t *testing.T) {
		t.Parallel()
		r := newQWRig(t)
		r.reads = []qwReply{openAt(sha1a), queuedAt()}
		r.muts = []qwReply{statusReply(http.StatusRequestTimeout)}
		got, err := r.w.Enqueue(t.Context(), repoID, qwPR, sha1a)
		if err != nil || got.State != forge.QueueQueued {
			t.Fatalf("Enqueue = %+v, %v, want queued", got, err)
		}
	})
}

func TestQueueWriter_ReadConflictIsNeverErrConflict_INTG1(t *testing.T) {
	t.Parallel()
	t.Run("the GraphQL pre-read answers 409", func(t *testing.T) {
		t.Parallel()
		r := newQWRig(t)
		r.reads = []qwReply{statusReply(http.StatusConflict)}
		_, err := r.w.Enqueue(t.Context(), repoID, qwPR, sha1a)
		if !errors.Is(err, forge.ErrIncomplete) || errors.Is(err, forge.ErrConflict) {
			t.Fatalf("err = %v, want ErrIncomplete and not ErrConflict", err)
		}
		if n := r.count("enqueue"); n != 0 {
			t.Errorf("%d mutations, want 0", n)
		}
	})
	t.Run("GetRepo answers 409", func(t *testing.T) {
		t.Parallel()
		r := newQWRig(t)
		r.f.status(repoAPI, http.StatusConflict, `{"message":"x"}`, nil)
		_, err := r.w.Enqueue(t.Context(), repoID, qwPR, sha1a)
		if err == nil || errors.Is(err, forge.ErrConflict) {
			t.Fatalf("err = %v, want a non-conflict error", err)
		}
		if n := r.count("enqueue"); n != 0 {
			t.Errorf("%d mutations, want 0", n)
		}
	})
	t.Run("the Dequeue pre-read answers 409", func(t *testing.T) {
		t.Parallel()
		r := newQWRig(t)
		r.reads = []qwReply{statusReply(http.StatusConflict)}
		if err := r.w.Dequeue(t.Context(), repoID, qwPR); err == nil || errors.Is(err, forge.ErrConflict) {
			t.Fatalf("err = %v, want a non-conflict error", err)
		}
	})
	t.Run("the read-back answers 409", func(t *testing.T) {
		t.Parallel()
		r := newQWRig(t)
		r.reads = []qwReply{openAt(sha1a), statusReply(http.StatusConflict)}
		r.muts = []qwReply{statusReply(http.StatusBadGateway)}
		_, err := r.w.Enqueue(t.Context(), repoID, qwPR, sha1a)
		if err == nil || errors.Is(err, forge.ErrConflict) {
			t.Fatalf("err = %v, want a non-conflict error", err)
		}
	})
}

func TestDequeue_RefusedIsReadBackNeverSuccess_INTG1(t *testing.T) {
	t.Parallel()
	t.Run("known and not queued is ErrInvalid", func(t *testing.T) {
		t.Parallel()
		r := newQWRig(t)
		r.reads = []qwReply{queuedAt(), openAt(sha1a)}
		r.muts = []qwReply{gqlErrReply("NOT_FOUND")}
		err := r.w.Dequeue(t.Context(), repoID, qwPR)
		if !errors.Is(err, forge.ErrInvalid) {
			t.Fatalf("err = %v, want ErrInvalid", err)
		}
		noText(t, err)
	})
	t.Run("unknown is ErrNotFound", func(t *testing.T) {
		t.Parallel()
		r := newQWRig(t)
		gone := qwReply{body: `{"data":{"repository":{"databaseId":1000,"pullRequest":null}},"errors":[{"type":"NOT_FOUND","path":["repository","pullRequest"]}]}`}
		r.reads = []qwReply{queuedAt(), gone}
		r.muts = []qwReply{gqlErrReply("NOT_FOUND")}
		if err := r.w.Dequeue(t.Context(), repoID, qwPR); !errors.Is(err, forge.ErrNotFound) {
			t.Fatalf("err = %v, want ErrNotFound", err)
		}
	})
	t.Run("still queued returns the refusal", func(t *testing.T) {
		t.Parallel()
		r := newQWRig(t)
		r.reads = []qwReply{queuedAt()}
		r.muts = []qwReply{gqlErrReply("FORBIDDEN")}
		if err := r.w.Dequeue(t.Context(), repoID, qwPR); !errors.Is(err, forge.ErrForbidden) {
			t.Fatalf("err = %v, want ErrForbidden", err)
		}
		if n := r.count("dequeue"); n != 1 {
			t.Errorf("%d mutations, want 1", n)
		}
	})
}

// recordingRT records the bodies it was asked to send and answers with an empty JSON object.
type recordingRT struct {
	mu     sync.Mutex
	bodies [][]byte
	lens   []int64
}

func (r *recordingRT) RoundTrip(req *http.Request) (*http.Response, error) {
	b, err := io.ReadAll(req.Body)
	if err != nil {
		return nil, err
	}
	r.mu.Lock()
	r.bodies = append(r.bodies, b)
	r.lens = append(r.lens, req.ContentLength)
	r.mu.Unlock()
	return &http.Response{StatusCode: http.StatusOK, Body: io.NopCloser(strings.NewReader(`{}`)), Header: http.Header{}, Request: req}, nil
}

func TestQueueWriter_TransportForwardsOnlyTheCanonicalEncoding_SEC2(t *testing.T) {
	t.Parallel()
	const path = "/graphql"
	enc := func(v string) string {
		b, err := json.Marshal(v)
		if err != nil {
			t.Fatal(err)
		}
		return string(b)
	}
	canonical := func(query string, vars map[string]any) []byte {
		b, err := json.Marshal(map[string]any{"query": query, "variables": vars})
		if err != nil {
			t.Fatal(err)
		}
		return b
	}
	// The same values, in another order and with spaces: the transport must send its own encoding, not these bytes.
	enqueueIn := ` { "variables" : { "h" : "` + sha1a + `", "id" : "` + qwNode + `" }, "query" : ` + enc(github.EnqueueMutation) + ` } `
	dequeueIn := "{\n\"variables\":{\"id\":\"" + qwNode + "\"},\"query\":" + enc(github.DequeueMutation) + "\n}"
	tests := []struct {
		name string
		in   string
		want []byte
	}{
		{"enqueue", enqueueIn, canonical(github.EnqueueMutation, map[string]any{"id": qwNode, "h": sha1a})},
		{"dequeue", dequeueIn, canonical(github.DequeueMutation, map[string]any{"id": qwNode})},
	}
	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			inner := &recordingRT{}
			rt := github.MutationOnlyTransport(inner, path)
			req, err := http.NewRequestWithContext(t.Context(), http.MethodPost, "http://forge.invalid"+path, strings.NewReader(tc.in))
			if err != nil {
				t.Fatal(err)
			}
			resp, err := rt.RoundTrip(req)
			if err != nil {
				t.Fatal(err)
			}
			_ = resp.Body.Close()
			if len(inner.bodies) != 1 {
				t.Fatalf("the inner transport saw %d requests, want 1", len(inner.bodies))
			}
			if string(inner.bodies[0]) == tc.in {
				t.Error("the original bytes were forwarded")
			}
			if diff := cmp.Diff(string(tc.want), string(inner.bodies[0])); diff != "" {
				t.Errorf("forwarded body (-want +got):\n%s", diff)
			}
			if inner.lens[0] != int64(len(tc.want)) {
				t.Errorf("Content-Length = %d, want %d", inner.lens[0], len(tc.want))
			}
		})
	}
	// The ambiguous bodies never reach the inner transport.
	for name, in := range map[string]string{
		"query twice, evil first": `{"query":` + enc(`mutation($id:ID!){mergePullRequest(input:{pullRequestId:$id}){clientMutationId}}`) + `,"query":` + enc(github.DequeueMutation) + `,"variables":{"id":"` + qwNode + `"}}`,
		"Query beside query":      `{"Query":"evil","query":` + enc(github.DequeueMutation) + `,"variables":{"id":"` + qwNode + `"}}`,
		"id twice":                `{"query":` + enc(github.DequeueMutation) + `,"variables":{"id":"other","id":"` + qwNode + `"}}`,
	} {
		inner := &recordingRT{}
		req, err := http.NewRequestWithContext(t.Context(), http.MethodPost, "http://forge.invalid"+path, strings.NewReader(in))
		if err != nil {
			t.Fatal(err)
		}
		if _, err := github.MutationOnlyTransport(inner, path).RoundTrip(req); !errors.Is(err, github.ErrQueueWriterScope) { //nolint:bodyclose // the request is refused: there is no response
			t.Errorf("%s: err = %v, want ErrQueueWriterScope", name, err)
		}
		if len(inner.bodies) != 0 {
			t.Errorf("%s: %d requests reached the inner transport", name, len(inner.bodies))
		}
	}
}

func TestEnqueue_AmbiguousReadBackMergedIsIncomplete_INTG1(t *testing.T) {
	t.Parallel()
	for name, mut := range map[string]qwReply{"502": statusReply(http.StatusBadGateway), "null data": {body: `{"data":null}`}} {
		t.Run(name, func(t *testing.T) {
			t.Parallel()
			r := newQWRig(t)
			r.reads = []qwReply{openAt(sha1a), readReply("MERGED", false, "main", sha1a, "")}
			r.muts = []qwReply{mut}
			_, err := r.w.Enqueue(t.Context(), repoID, qwPR, sha1a)
			if !errors.Is(err, forge.ErrIncomplete) || errors.Is(err, forge.ErrConflict) {
				t.Fatalf("err = %v, want ErrIncomplete and not ErrConflict", err)
			}
			noText(t, err)
			if n := r.count("enqueue"); n != 1 {
				t.Errorf("%d mutations, want exactly 1", n)
			}
		})
	}
}

type failingToken struct{ err error }

func (f failingToken) Token(context.Context) (string, error) { return "", f.err }

func TestQueueWriter_TokenMintFailureIsNotConflictOrReadBack_SEC3(t *testing.T) {
	t.Parallel()
	mint := fmt.Errorf("mint: %s", qwSecret)
	opt := func(c *github.QueueWriterConfig) { c.Tokens = failingToken{err: mint} }
	for name, reads := range map[string][]qwReply{
		"read-back would show it queued": {openAt(sha1a), queuedAt()},
		"read-back would show a move":    {openAt(sha1a), openAt(sha1b)},
	} {
		t.Run("enqueue "+name, func(t *testing.T) {
			t.Parallel()
			r := newQWRig(t, opt)
			r.reads = reads
			got, err := r.w.Enqueue(t.Context(), repoID, qwPR, sha1a)
			if err == nil || errors.Is(err, forge.ErrConflict) {
				t.Fatalf("Enqueue = %+v, %v, want a non-conflict error", got, err)
			}
			noText(t, err)
			if n := r.count("read"); n != 1 {
				t.Errorf("%d reads, want 1 (no read-back)", n)
			}
			if n := r.count("enqueue"); n != 0 {
				t.Errorf("%d mutations, want 0", n)
			}
		})
	}
	t.Run("dequeue", func(t *testing.T) {
		t.Parallel()
		r := newQWRig(t, opt)
		r.reads = []qwReply{queuedAt(), openAt(sha1a)}
		err := r.w.Dequeue(t.Context(), repoID, qwPR)
		if err == nil || errors.Is(err, forge.ErrConflict) {
			t.Fatalf("err = %v, want a non-conflict error", err)
		}
		noText(t, err)
		if n := r.count("read"); n != 1 {
			t.Errorf("%d reads, want 1 (no read-back)", n)
		}
	})
	t.Run("a rate limit and a forbidden keep their kind", func(t *testing.T) {
		t.Parallel()
		r := newQWRig(t, func(c *github.QueueWriterConfig) {
			c.Tokens = failingToken{err: &forge.RateLimitError{RetryAfter: 7 * time.Second}}
		})
		r.reads = []qwReply{openAt(sha1a)}
		_, err := r.w.Enqueue(t.Context(), repoID, qwPR, sha1a)
		var rl *forge.RateLimitError
		if !errors.As(err, &rl) || rl.RetryAfter != 7*time.Second {
			t.Fatalf("err = %v, want the rate limit", err)
		}
		r2 := newQWRig(t, func(c *github.QueueWriterConfig) {
			c.Tokens = failingToken{err: fmt.Errorf("x: %w", forge.ErrForbidden)}
		})
		r2.reads = []qwReply{openAt(sha1a)}
		if _, err := r2.w.Enqueue(t.Context(), repoID, qwPR, sha1a); !errors.Is(err, forge.ErrForbidden) {
			t.Fatalf("err = %v, want ErrForbidden", err)
		}
	})
}

func TestQueueWriter_TokenMintContextErrorKeepsItsKind_SEC3(t *testing.T) {
	t.Parallel()
	for name, cause := range map[string]error{
		"canceled":         context.Canceled,
		"wrapped deadline": fmt.Errorf("x: %w", context.DeadlineExceeded),
	} {
		want := context.Canceled
		if errors.Is(cause, context.DeadlineExceeded) {
			want = context.DeadlineExceeded
		}
		t.Run("a mint "+name+" keeps its context kind", func(t *testing.T) {
			t.Parallel()
			copt := func(c *github.QueueWriterConfig) { c.Tokens = failingToken{err: cause} }
			r := newQWRig(t, copt)
			r.reads = []qwReply{openAt(sha1a)}
			_, err := r.w.Enqueue(t.Context(), repoID, qwPR, sha1a)
			if !errors.Is(err, want) || errors.Is(err, forge.ErrConflict) {
				t.Fatalf("Enqueue err = %v, want %v and not ErrConflict", err, want)
			}
			noText(t, err)
			if n, m := r.count("enqueue"), r.count("read"); n != 0 || m != 1 {
				t.Errorf("%d mutations and %d reads, want 0 and 1", n, m)
			}
			r2 := newQWRig(t, copt)
			r2.reads = []qwReply{queuedAt()}
			err = r2.w.Dequeue(t.Context(), repoID, qwPR)
			if !errors.Is(err, want) || errors.Is(err, forge.ErrConflict) {
				t.Fatalf("Dequeue err = %v, want %v and not ErrConflict", err, want)
			}
			noText(t, err)
			if n, m := r2.count("dequeue"), r2.count("read"); n != 0 || m != 1 {
				t.Errorf("%d mutations and %d reads, want 0 and 1", n, m)
			}
		})
	}
}

func TestReadBackRateLimited_KeepsRateLimit_INTG1(t *testing.T) {
	t.Parallel()
	limited := qwReply{header: map[string]string{"Retry-After": "30"}, body: fmt.Sprintf(`{"data":null,"errors":[{"type":"RATE_LIMITED","message":%q}]}`, qwSecret)}
	check := func(t *testing.T, err error) {
		t.Helper()
		var rl *forge.RateLimitError
		if !errors.As(err, &rl) || rl.RetryAfter != 30*time.Second {
			t.Fatalf("err = %v, want a rate limit of 30s", err)
		}
		if errors.Is(err, forge.ErrConflict) {
			t.Errorf("err = %v, must not be ErrConflict", err)
		}
		noText(t, err)
	}
	t.Run("enqueue", func(t *testing.T) {
		t.Parallel()
		r := newQWRig(t)
		r.reads = []qwReply{openAt(sha1a), limited}
		r.muts = []qwReply{statusReply(http.StatusBadGateway)}
		_, err := r.w.Enqueue(t.Context(), repoID, qwPR, sha1a)
		check(t, err)
	})
	t.Run("enqueue after a refusal", func(t *testing.T) {
		t.Parallel()
		r := newQWRig(t)
		r.reads = []qwReply{openAt(sha1a), limited}
		r.muts = []qwReply{gqlErrReply("UNPROCESSABLE")}
		_, err := r.w.Enqueue(t.Context(), repoID, qwPR, sha1a)
		check(t, err)
	})
	t.Run("dequeue", func(t *testing.T) {
		t.Parallel()
		r := newQWRig(t)
		r.reads = []qwReply{queuedAt(), limited}
		r.muts = []qwReply{statusReply(http.StatusBadGateway)}
		check(t, r.w.Dequeue(t.Context(), repoID, qwPR))
	})
	t.Run("dequeue after a refusal", func(t *testing.T) {
		t.Parallel()
		r := newQWRig(t)
		r.reads = []qwReply{queuedAt(), limited}
		r.muts = []qwReply{gqlErrReply("UNPROCESSABLE")}
		check(t, r.w.Dequeue(t.Context(), repoID, qwPR))
	})
}

func TestGraphQLErrorType_NeverVerbatim_SEC1(t *testing.T) {
	t.Parallel()
	planted := "PLANTED-" + strings.Repeat("x", 300)
	t.Run("mutation refusal", func(t *testing.T) {
		t.Parallel()
		r := newQWRig(t)
		r.reads = []qwReply{openAt(sha1a), openAt(sha1a)}
		r.muts = []qwReply{{body: fmt.Sprintf(`{"data":null,"errors":[{"type":%q,"path":["enqueuePullRequest"]}]}`, planted)}}
		_, err := r.w.Enqueue(t.Context(), repoID, qwPR, sha1a)
		if !errors.Is(err, forge.ErrInvalid) || strings.Contains(err.Error(), "PLANTED") {
			t.Fatalf("err = %v, want ErrInvalid with no planted type", err)
		}
	})
	t.Run("mutation field error", func(t *testing.T) {
		t.Parallel()
		r := newQWRig(t)
		r.reads = []qwReply{openAt(sha1a), openAt(sha1a)}
		r.muts = []qwReply{{body: fmt.Sprintf(`{"data":null,"errors":[{"type":%q,"path":["enqueuePullRequest","mergeQueueEntry"]}]}`, planted)}}
		_, err := r.w.Enqueue(t.Context(), repoID, qwPR, sha1a)
		if !errors.Is(err, forge.ErrIncomplete) || strings.Contains(err.Error(), "PLANTED") {
			t.Fatalf("err = %v, want ErrIncomplete with no planted type", err)
		}
	})
	t.Run("pre-read", func(t *testing.T) {
		t.Parallel()
		r := newQWRig(t)
		r.reads = []qwReply{{body: fmt.Sprintf(`{"data":null,"errors":[{"type":%q,"path":["repository"]}]}`, planted)}}
		_, err := r.w.Enqueue(t.Context(), repoID, qwPR, sha1a)
		if !errors.Is(err, forge.ErrIncomplete) || strings.Contains(err.Error(), "PLANTED") {
			t.Fatalf("err = %v, want ErrIncomplete with no planted type", err)
		}
		if n := r.count("enqueue"); n != 0 {
			t.Errorf("%d mutations, want 0", n)
		}
	})
}

func TestForgeTextNeverReachesQueueOrGraphQLErrors_SEC1(t *testing.T) {
	t.Parallel()
	planted := "PLANTED-" + strings.Repeat("x", 300)
	t.Run("an unbuilt entry in a planted state", func(t *testing.T) {
		t.Parallel()
		for name, call := range map[string]func(*queueRig) error{
			"MergeGroups":  func(q *queueRig) error { _, err := q.f.client().MergeGroups(t.Context(), repoID); return err },
			"QueueEntries": func(q *queueRig) error { _, err := q.f.client().QueueEntries(t.Context(), repoID); return err },
		} {
			q := queueFixture(t, 1000, 1, qEntry(1, planted, 7, qHead1, "", ""))
			err := call(q)
			if !errors.Is(err, forge.ErrIncomplete) || strings.Contains(err.Error(), "PLANTED") {
				t.Errorf("%s err = %v, want ErrIncomplete with no planted state", name, err)
			}
		}
	})
	t.Run("a planted error path", func(t *testing.T) {
		t.Parallel()
		f := newFixtureServer(t)
		f.json(repoAPI+"/issues/7", issue7)
		f.json("/graphql", fmt.Sprintf(`{"data":{"nodes":[null]},"errors":[{"type":"INTERNAL","message":"x","path":["nodes",0,%q]}]}`, planted))
		_, err := f.client().GetIssue(t.Context(), repoID, 7)
		if !errors.Is(err, forge.ErrIncomplete) || strings.Contains(err.Error(), "PLANTED") {
			t.Fatalf("err = %v, want ErrIncomplete with no planted path", err)
		}
	})
}

func TestDequeue_ForeignQueueIsIncompleteWithNoMutation_SEC2(t *testing.T) {
	t.Parallel()
	r := newQWRig(t)
	r.reads = []qwReply{readReply("OPEN", false, "release", sha1a, "queued")}
	err := r.w.Dequeue(t.Context(), repoID, qwPR)
	var fq *github.ForeignQueueError
	if !errors.As(err, &fq) || !errors.Is(err, forge.ErrIncomplete) || errors.Is(err, forge.ErrConflict) {
		t.Fatalf("err = %v, want a ForeignQueueError (ErrIncomplete)", err)
	}
	if n := r.count("dequeue"); n != 0 {
		t.Errorf("%d dequeue mutations, want 0", n)
	}
}

func TestEnqueue_DefaultBranchComesFromTheGraphQLSnapshot_INTG1(t *testing.T) {
	t.Parallel()
	r := newQWRig(t) // REST GetRepo says default_branch "main"
	trunk := prReplyWith(func(repo, pr map[string]any) {
		repo["defaultBranchRef"] = map[string]any{"name": "trunk"}
		pr["baseRefName"] = "trunk"
	})
	r.reads = []qwReply{trunk}
	r.muts = []qwReply{enqueueReply(qwPR, 1000, sha1a, "trunk", false)}
	got, err := r.w.Enqueue(t.Context(), repoID, qwPR, sha1a)
	if err != nil || got.State != forge.QueueQueued {
		t.Fatalf("Enqueue = %+v, %v", got, err)
	}
	if n := r.count("dequeue"); n != 0 {
		t.Errorf("%d dequeue mutations, want 0", n)
	}
}
