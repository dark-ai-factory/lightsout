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
	"log/slog"
	"net/http"
	"net/url"
	"slices"
	"strconv"
	"time"

	"github.com/elliott-davis/lightsout/internal/forge"
)

// The two documents the queue writer's transport sends. They are constants with variables for every value: a value
// is never interpolated into a document, and the transport compares the document byte for byte.
const (
	enqueueMutation = `mutation($id:ID!,$h:GitObjectID!){enqueuePullRequest(input:{pullRequestId:$id,expectedHeadOid:$h}){` +
		`mergeQueueEntry{state headCommit{oid} pullRequest{number headRefOid baseRefName repository{databaseId}}}}}`
	dequeueMutation = `mutation($id:ID!){dequeuePullRequest(input:{id:$id}){mergeQueueEntry{pullRequest{number repository{databaseId}}}}}`

	// maxMutationBody caps the request body the transport inspects.
	maxMutationBody = 64 << 10
)

// ErrQueueWriterScope is returned, before anything is sent, when a request that is not one of the two queue
// mutations reaches the queue writer's transport (SEC-2, SEC-3).
var ErrQueueWriterScope = errors.New("github: the queue writer sends only the enqueue and dequeue mutations")

// ForeignQueueError is returned by Enqueue when a read or an answer showed the pull request in the merge queue of a
// branch that is not the repository's default branch. GitHub has no expected-base input, so a retarget between the
// pre-read and the mutation can put the pull request there. It unwraps to [forge.ErrIncomplete] and never to
// [forge.ErrConflict]: a conflict means no queue entry was caused.
type ForeignQueueError struct {
	Repo forge.RepoID
	PR   int
	Base string
}

func (e *ForeignQueueError) Error() string {
	return fmt.Sprintf("github: %s#%d is queued on a branch other than the default branch", e.Repo, e.PR)
}

func (e *ForeignQueueError) Unwrap() error { return forge.ErrIncomplete }

// QueueWriterConfig configures a [QueueWriter]. Tokens must mint the merge-queue token (see [QueuePermissions]).
type QueueWriterConfig struct {
	BaseURL    string
	GraphQLURL string
	// Tokens must mint the queue token. It is used only for the two mutations.
	Tokens TokenProvider
	// Reader is the factory's read client. It does every read, including the pre-read and the read-back, so the
	// queue token is exposed to as little as possible. It is required.
	Reader     *Client
	HTTPClient *http.Client
	Clock      func() time.Time
	Logger     *slog.Logger
}

// QueueWriter is the [forge.MergeQueue] of the GitHub adapter. Reads go through the factory's read client. Enqueue
// and Dequeue are the only requests sent with the queue token, and its transport refuses anything else.
type QueueWriter struct {
	read  *Client
	write *Client
	log   *slog.Logger
}

var _ forge.MergeQueue = (*QueueWriter)(nil)

// mutationOnly is a transport that sends the enqueue and dequeue mutations and nothing else. It guards against a
// mistake in this package's code, not against a compromised process: the token is still in the process.
type mutationOnly struct {
	inner http.RoundTripper
	path  string
}

func (m mutationOnly) RoundTrip(req *http.Request) (*http.Response, error) {
	deny := func() (*http.Response, error) {
		if req.Body != nil {
			_ = req.Body.Close()
		}
		return nil, fmt.Errorf("%s %s: %w", req.Method, req.URL.Path, ErrQueueWriterScope)
	}
	if req.Method != http.MethodPost || req.URL.Path != m.path || req.Body == nil {
		return deny()
	}
	raw, err := io.ReadAll(io.LimitReader(req.Body, maxMutationBody+1))
	_ = req.Body.Close()
	if err != nil || len(raw) > maxMutationBody {
		return deny()
	}
	// What is sent is a fresh encoding of what was checked, never the bytes that were read: a parser on the far side
	// can then read nothing the check did not.
	body, ok := canonicalMutation(raw)
	if !ok {
		return deny()
	}
	out := req.Clone(req.Context())
	out.Body = io.NopCloser(bytes.NewReader(body))
	out.GetBody = func() (io.ReadCloser, error) { return io.NopCloser(bytes.NewReader(body)), nil }
	out.ContentLength = int64(len(body))
	inner := m.inner
	if inner == nil {
		inner = http.DefaultTransport
	}
	return inner.RoundTrip(out)
}

// canonicalMutation returns the canonical encoding of body when it is exactly one of the two mutations with exactly
// its variables, all strings: {id, h} for the enqueue (h a full lowercase SHA) and {id} for the dequeue. The body is
// scanned token by token: a duplicate key, a key that differs from an allowed one only by case, an unknown key or
// anything after the object is refused, so no two parsers can read it differently.
func canonicalMutation(body []byte) ([]byte, bool) {
	dec := json.NewDecoder(bytes.NewReader(body))
	if !expectDelim(dec, '{') {
		return nil, false
	}
	var query string
	var vars map[string]string
	seen := map[string]bool{}
	for dec.More() {
		key, ok := strictKey(dec, seen, gqlQueryKey, gqlVariablesKey)
		if !ok {
			return nil, false
		}
		switch key {
		case gqlQueryKey:
			tok, err := dec.Token()
			q, isStr := tok.(string)
			if err != nil || !isStr {
				return nil, false
			}
			query = q
		case gqlVariablesKey:
			if vars, ok = scanVariables(dec); !ok {
				return nil, false
			}
		}
	}
	if !expectDelim(dec, '}') {
		return nil, false
	}
	if _, err := dec.Token(); !errors.Is(err, io.EOF) {
		return nil, false
	}
	var wantKeys int
	switch query {
	case enqueueMutation:
		wantKeys = 2
	case dequeueMutation:
		wantKeys = 1
	default:
		return nil, false
	}
	if vars == nil || len(vars) != wantKeys || vars["id"] == "" {
		return nil, false
	}
	if wantKeys == 2 && !fullSHA.MatchString(vars["h"]) {
		return nil, false
	}
	out, err := json.Marshal(map[string]any{gqlQueryKey: query, gqlVariablesKey: vars})
	if err != nil {
		return nil, false
	}
	return out, true
}

// scanVariables reads the variables object: only the keys id and h, each once, each a string.
func scanVariables(dec *json.Decoder) (map[string]string, bool) {
	if !expectDelim(dec, '{') {
		return nil, false
	}
	vars := map[string]string{}
	seen := map[string]bool{}
	for dec.More() {
		key, ok := strictKey(dec, seen, "id", "h")
		if !ok {
			return nil, false
		}
		tok, err := dec.Token()
		v, isStr := tok.(string)
		if err != nil || !isStr {
			return nil, false
		}
		vars[key] = v
	}
	if !expectDelim(dec, '}') {
		return nil, false
	}
	return vars, true
}

func expectDelim(dec *json.Decoder, d json.Delim) bool {
	tok, err := dec.Token()
	got, ok := tok.(json.Delim)
	return err == nil && ok && got == d
}

// strictKey reads an object key and accepts it only if it is one of allowed, spelled exactly, and not seen before.
func strictKey(dec *json.Decoder, seen map[string]bool, allowed ...string) (string, bool) {
	tok, err := dec.Token()
	key, ok := tok.(string)
	if err != nil || !ok || seen[key] || !slices.Contains(allowed, key) {
		return "", false
	}
	seen[key] = true
	return key, true
}

// NewQueueWriter builds the queue writer.
func NewQueueWriter(cfg QueueWriterConfig) (*QueueWriter, error) {
	if cfg.Tokens == nil {
		return nil, errors.New("github: the queue writer needs a TokenProvider")
	}
	if cfg.Reader == nil {
		return nil, errors.New("github: the queue writer needs a Reader")
	}
	base, err := parseBase(cfg.BaseURL)
	if err != nil {
		return nil, err
	}
	gql := cfg.GraphQLURL
	if gql == "" {
		gql = graphqlURL(base)
	}
	gu, err := url.Parse(gql)
	if err != nil || gu.Path == "" {
		return nil, fmt.Errorf("github: the queue writer's GraphQL URL %q is not usable", gql)
	}
	hc := &http.Client{Transport: mutationOnly{path: gu.Path}}
	if cfg.HTTPClient != nil {
		hc.Timeout, hc.Jar = cfg.HTTPClient.Timeout, cfg.HTTPClient.Jar
		hc.Transport = mutationOnly{inner: cfg.HTTPClient.Transport, path: gu.Path}
	}
	c, err := New(Config{BaseURL: cfg.BaseURL, GraphQLURL: cfg.GraphQLURL, HTTPClient: hc, Tokens: cfg.Tokens, Clock: cfg.Clock, Logger: cfg.Logger})
	if err != nil {
		return nil, fmt.Errorf("build queue writer: %w", err)
	}
	return &QueueWriter{read: cfg.Reader, write: c, log: c.log}, nil
}

// QueueEntries implements [forge.MergeQueue] through the read client.
func (w *QueueWriter) QueueEntries(ctx context.Context, repo forge.RepoID) ([]forge.QueueEntry, error) {
	return w.read.QueueEntries(ctx, repo)
}

// MergeGroups implements [forge.MergeQueue] through the read client.
func (w *QueueWriter) MergeGroups(ctx context.Context, repo forge.RepoID) ([]forge.MergeGroup, error) {
	return w.read.MergeGroups(ctx, repo)
}

// ObservedMerges implements [forge.MergeQueue] through the read client.
func (w *QueueWriter) ObservedMerges(ctx context.Context, repo forge.RepoID) ([]forge.ObservedMerge, error) {
	return w.read.ObservedMerges(ctx, repo)
}

// scrubbed returns err with GitHub's message text removed: it keeps the kind of the error and nothing a forge said
// (SEC-1). An error this package built itself is kept as it is.
func scrubbed(err error) error {
	var (
		rl  *forge.RateLimitError
		api *APIError
	)
	switch {
	case err == nil:
		return nil
	case errors.As(err, &rl), errors.As(err, &api), errors.Is(err, ErrQueueWriterScope):
		return err
	case errors.Is(err, context.DeadlineExceeded):
		return fmt.Errorf("github: graphql: %w", context.DeadlineExceeded)
	case errors.Is(err, context.Canceled):
		return fmt.Errorf("github: graphql: %w", context.Canceled)
	}
	for _, kind := range []error{forge.ErrNotFound, forge.ErrForbidden, forge.ErrInvalid, forge.ErrConflict, forge.ErrIncomplete, forge.ErrTooLarge} {
		if errors.Is(err, kind) {
			return fmt.Errorf("github: graphql: %w", kind)
		}
	}
	return err
}

// typeOnly names the kind of an error without any text a forge said.
func typeOnly(err error) string {
	var (
		rl  *forge.RateLimitError
		api *APIError
	)
	switch {
	case errors.As(err, &rl):
		return "rate limited"
	case errors.As(err, &api):
		return fmt.Sprintf("status %d", api.Status)
	case errors.Is(err, context.DeadlineExceeded):
		return "deadline exceeded"
	case errors.Is(err, context.Canceled):
		return "canceled"
	case errors.Is(err, forge.ErrNotFound):
		return "not found"
	case errors.Is(err, forge.ErrForbidden):
		return "forbidden"
	case errors.Is(err, forge.ErrInvalid):
		return "invalid"
	case errors.Is(err, forge.ErrConflict):
		return "conflict"
	case errors.Is(err, forge.ErrIncomplete):
		return "incomplete"
	}
	return "error"
}

// readBackFailed returns the mutation's error with the kind of the failed read-back. A rate limit of the read-back
// stays visible to errors.As, so a caller can wait. The result is never ErrConflict.
func readBackFailed(first, rerr error) error {
	var rl *forge.RateLimitError
	if errors.As(rerr, &rl) {
		return fmt.Errorf("%w (read-back rate limited: %w)", first, rl)
	}
	return fmt.Errorf("%w (read-back failed: %s)", first, typeOnly(rerr))
}

// outcome is how a mutation ended.
type outcome int

const (
	// answered: the forge answered with data and no error.
	answered outcome = iota
	// refused: the forge refused explicitly, with a typed error or a status. Never read as success.
	refused
	// ambiguous: the forge may or may not have acted (a lost reply, a 5xx, a deadline, an answer without data).
	ambiguous
	// fatal: returned as it is (a rate limit, a request the transport refused).
	fatal
)

type sentMutation struct {
	outcome outcome
	data    json.RawMessage
	err     error // the error to return for refused, ambiguous and fatal
}

// gqlKind maps a GraphQL error type to a forge error kind: FORBIDDEN is ErrForbidden, NOT_FOUND is ErrNotFound and
// every other type is ErrInvalid.
func gqlKind(typ string) error {
	switch typ {
	case gqlForbidden:
		return forge.ErrForbidden
	case gqlNotFound:
		return forge.ErrNotFound
	}
	return forge.ErrInvalid
}

// send posts one mutation through the queue token and sorts how it ended. It never retries.
func (w *QueueWriter) send(ctx context.Context, op, query string, vars map[string]any) sentMutation {
	data, errs, resp, err := w.write.graphqlDo(ctx, query, vars) //nolint:bodyclose // graphqlDo has read the body and replaced it
	if err != nil {
		var te *tokenError
		if errors.As(err, &te) {
			var rl *forge.RateLimitError
			k := forge.ErrIncomplete
			switch {
			case errors.As(err, &rl):
				k = rl
			case errors.Is(err, context.Canceled):
				k = context.Canceled
			case errors.Is(err, context.DeadlineExceeded):
				k = context.DeadlineExceeded
			case errors.Is(err, forge.ErrForbidden):
				k = forge.ErrForbidden
			}
			return sentMutation{outcome: fatal, err: fmt.Errorf("github: %s: the queue token is unavailable: %w", op, k)}
		}
		err = scrubbed(err)
		var (
			rl  *forge.RateLimitError
			api *APIError
		)
		switch {
		case errors.As(err, &rl), errors.Is(err, ErrQueueWriterScope):
			return sentMutation{outcome: fatal, err: fmt.Errorf("github: %s: %w", op, err)}
		case errors.Is(err, forge.ErrForbidden), errors.Is(err, forge.ErrNotFound), errors.Is(err, forge.ErrInvalid):
			return sentMutation{outcome: refused, err: fmt.Errorf("github: %s: %w", op, err)}
		case errors.Is(err, forge.ErrConflict):
			// A 409 is a refusal, but only a read can say that the pull request moved.
			return sentMutation{outcome: refused, err: fmt.Errorf("github: %s: refused: %w", op, forge.ErrInvalid)}
		case errors.As(err, &api) && api.Status >= 400 && api.Status < 500 && api.Status != http.StatusRequestTimeout:
			// A status no mapping knows is still a client error: the forge did not act on a request it refused.
			return sentMutation{outcome: refused, err: fmt.Errorf("github: %s: status %d: %w", op, api.Status, forge.ErrInvalid)}
		}
		return sentMutation{outcome: ambiguous, err: fmt.Errorf("github: %s: %w", op, err)}
	}
	for _, e := range errs {
		if e.Type == gqlRateLimited {
			return sentMutation{outcome: fatal, err: w.write.rateLimited(op, resp)}
		}
	}
	if len(errs) == 0 {
		return sentMutation{outcome: answered, data: data}
	}
	// An error at the mutation's root (or with no path) is the forge refusing it. An error below the root is a field
	// that failed after the mutation ran, so it may have acted: only a read can say.
	for _, e := range errs {
		if len(e.Path) <= 1 {
			return sentMutation{outcome: refused, err: fmt.Errorf("github: %s: graphql error %q: %w", op, gqlTypeLabel(e.Type), gqlKind(e.Type))}
		}
	}
	return sentMutation{outcome: ambiguous, err: fmt.Errorf("github: %s: graphql field error %q: %w", op, gqlTypeLabel(errs[0].Type), forge.ErrIncomplete)}
}

type enqueueAnswer struct {
	EnqueuePullRequest *struct {
		MergeQueueEntry *struct {
			State       string  `json:"state"`
			HeadCommit  *oidDTO `json:"headCommit"`
			PullRequest *struct {
				Number     int    `json:"number"`
				HeadRefOid string `json:"headRefOid"`
				BaseRef    string `json:"baseRefName"`
				Repository *struct {
					DatabaseID int64 `json:"databaseId"`
				} `json:"repository"`
			} `json:"pullRequest"`
		} `json:"mergeQueueEntry"`
	} `json:"enqueuePullRequest"`
}

type dequeueAnswer struct {
	DequeuePullRequest *struct {
		MergeQueueEntry *struct {
			PullRequest *struct {
				Number     int `json:"number"`
				Repository *struct {
					DatabaseID int64 `json:"databaseId"`
				} `json:"repository"`
			} `json:"pullRequest"`
		} `json:"mergeQueueEntry"`
	} `json:"dequeuePullRequest"`
}

// conflict says why a pull request cannot be enqueued at head, or "" when it can. Every reason is a state a read
// positively showed.
func (q prQueue) conflict(head string) string {
	switch {
	case q.state != "OPEN":
		return "the pull request is not open"
	case q.draft:
		return "the pull request is a draft"
	case q.base != q.defaultBranch:
		return "the pull request does not target the queue's branch"
	case q.head != head:
		return "the head moved"
	}
	return ""
}

func (q prQueue) entry(repo forge.RepoID, pr int) forge.QueueEntry {
	st := forge.QueueQueued
	if q.built {
		st = forge.QueueInGroup
	}
	return forge.QueueEntry{Repo: repo, PR: pr, HeadSHA: q.head, State: st}
}

// mapReadErr makes an error of a read safe to return: a request-level conflict (a 409) is ErrIncomplete, because
// ErrConflict comes only from [prQueue.conflict] over a validated read.
func mapReadErr(err error) error {
	err = scrubbed(err)
	if errors.Is(err, forge.ErrConflict) {
		return fmt.Errorf("github: the read answered %s: %w", typeOnly(err), forge.ErrIncomplete)
	}
	return err
}

// readPR is a read of the pull request's queue state for the write path, with errors made safe by [mapReadErr].
func (w *QueueWriter) readPR(ctx context.Context, repo forge.RepoID, pr int) (prQueue, error) {
	q, err := w.read.pullRequestQueue(ctx, repo, pr)
	if err != nil {
		return prQueue{}, mapReadErr(err)
	}
	return q, nil
}

// foreign is the error for a pull request shown in the queue of a branch that is not the default one.
func (q prQueue) foreign(repo forge.RepoID, pr int) error {
	return &ForeignQueueError{Repo: repo, PR: pr, Base: q.base}
}

// inForeignQueue reports whether a read shows the pull request queued on a branch other than the default one.
func (q prQueue) inForeignQueue() bool { return q.queued && q.base != q.defaultBranch }

// Enqueue implements [forge.MergeQueue]. It reads the pull request first (the pre-read) and refuses a closed or
// draft one, one that does not target the default branch and one whose head is not expectedHeadSHA, with no
// mutation. The mutation carries expectedHeadOid, so GitHub itself refuses a head that moved after the pre-read: a
// compare-and-swap. A pull request already queued at that head returns its entry with no mutation.
//
// Only an ambiguous outcome (a transport error, a 5xx, a deadline, an answer without an entry, a field error below
// the mutation's root) is read back, and an explicit refusal is never turned into success. The result is
// ErrConflict only when a read positively showed that the pull request closed, became a draft, was retargeted or
// moved its head, and then no queue entry was caused. An ambiguous read-back that shows the pull request merged is
// ErrIncomplete: the enqueue may have merged it. GitHub's answer is checked against the request, and an answer
// about another pull request, repository, head or an entry in no known state is ErrIncomplete.
//
// Residual race: GitHub has no expected-base input, so a retarget between the pre-read and the mutation is not
// refused by GitHub. A read that shows the pull request queued on another branch, and an answer that names another
// base, are a [ForeignQueueError] (ErrIncomplete, never ErrConflict). When the mutation's own answer names the
// foreign base the factory queued it there, so Enqueue sends one best-effort dequeue with the queue token and
// returns the error whatever its outcome. A pre-existing foreign entry, a refusal and an ambiguous read-back get no
// dequeue: nothing shows the factory queued the pull request there.
func (w *QueueWriter) Enqueue(ctx context.Context, repo forge.RepoID, pr int, expectedHeadSHA string) (forge.QueueEntry, error) {
	if pr <= 0 || !fullSHA.MatchString(expectedHeadSHA) {
		return forge.QueueEntry{}, fmt.Errorf("github: enqueue %s#%d: malformed request: %w", repo, pr, forge.ErrInvalid)
	}
	q, err := w.readPR(ctx, repo, pr)
	if err != nil {
		return forge.QueueEntry{}, fmt.Errorf("github: enqueue %s#%d: pre-read: %w", repo, pr, err)
	}
	if q.inForeignQueue() {
		return forge.QueueEntry{}, q.foreign(repo, pr)
	}
	if why := q.conflict(expectedHeadSHA); why != "" {
		return forge.QueueEntry{}, fmt.Errorf("github: enqueue %s#%d: %s: %w", repo, pr, why, forge.ErrConflict)
	}
	if q.queued {
		return q.entry(repo, pr), nil
	}
	res := w.send(ctx, "enqueue", enqueueMutation, map[string]any{"id": q.nodeID, "h": expectedHeadSHA})
	switch res.outcome {
	case fatal:
		return forge.QueueEntry{}, res.err
	case ambiguous:
		// Read back below.
	case refused:
		return forge.QueueEntry{}, w.classifyEnqueue(ctx, repo, pr, expectedHeadSHA, res.err)
	case answered:
		var a enqueueAnswer
		if json.Unmarshal(res.data, &a) != nil {
			res.err = fmt.Errorf("github: enqueue %s#%d: malformed answer: %w", repo, pr, forge.ErrIncomplete)
			break
		}
		if a.EnqueuePullRequest == nil || a.EnqueuePullRequest.MergeQueueEntry == nil {
			res.err = fmt.Errorf("github: enqueue %s#%d: the answer showed no queue entry: %w", repo, pr, forge.ErrIncomplete)
			break
		}
		e := a.EnqueuePullRequest.MergeQueueEntry
		p := e.PullRequest
		if p == nil || p.Repository == nil || p.Number != pr || strconv.FormatInt(p.Repository.DatabaseID, 10) != string(repo) ||
			p.HeadRefOid != expectedHeadSHA || p.BaseRef == "" {
			return forge.QueueEntry{}, incomplete("enqueue %s#%d: the answer is for another pull request, head or base", repo, pr)
		}
		if p.BaseRef != q.defaultBranch {
			// The answer is for this pull request and says it was queued on another branch: undo it, once.
			w.cleanupForeign(ctx, repo, pr, q.nodeID)
			return forge.QueueEntry{}, &ForeignQueueError{Repo: repo, PR: pr, Base: p.BaseRef}
		}
		built, ok := queueEntryBuilt(e.State, e.HeadCommit)
		if !ok {
			return forge.QueueEntry{}, incomplete("enqueue %s#%d: the answer's queue entry is in no known state", repo, pr)
		}
		st := forge.QueueQueued
		if built {
			st = forge.QueueInGroup
		}
		return forge.QueueEntry{Repo: repo, PR: pr, HeadSHA: expectedHeadSHA, State: st}, nil
	}
	// Ambiguous: the forge may have queued the pull request.
	back, rerr := w.readPR(ctx, repo, pr)
	if rerr != nil {
		return forge.QueueEntry{}, readBackFailed(res.err, rerr)
	}
	if back.inForeignQueue() {
		return forge.QueueEntry{}, back.foreign(repo, pr)
	}
	if back.state == "MERGED" {
		// The enqueue itself may have merged it, so this is no conflict.
		return forge.QueueEntry{}, incomplete("enqueue %s#%d: the read-back shows the pull request merged; the enqueue may have caused it", repo, pr)
	}
	if why := back.conflict(expectedHeadSHA); why != "" {
		return forge.QueueEntry{}, fmt.Errorf("github: enqueue %s#%d: %s: %w", repo, pr, why, forge.ErrConflict)
	}
	if back.queued {
		return back.entry(repo, pr), nil
	}
	return forge.QueueEntry{}, res.err
}

// cleanupForeign sends one best-effort dequeue for a pull request the factory just queued on a foreign branch. Its
// outcome is noted and otherwise ignored.
func (w *QueueWriter) cleanupForeign(ctx context.Context, repo forge.RepoID, pr int, nodeID string) {
	res := w.send(ctx, "dequeue", dequeueMutation, map[string]any{"id": nodeID})
	if res.outcome != answered {
		w.log.WarnContext(ctx, "queue_cleanup_dequeue_failed", "repo", string(repo), "pr", pr)
	}
}

// classifyEnqueue reads the pull request back after an explicit refusal, only to tell a conflict from the mapped
// kind. A refusal is never success, even if the read shows the pull request queued.
func (w *QueueWriter) classifyEnqueue(ctx context.Context, repo forge.RepoID, pr int, head string, refusal error) error {
	back, rerr := w.readPR(ctx, repo, pr)
	if rerr != nil {
		return readBackFailed(refusal, rerr)
	}
	if back.inForeignQueue() {
		return back.foreign(repo, pr)
	}
	if why := back.conflict(head); why != "" {
		return fmt.Errorf("github: enqueue %s#%d: %s: %w", repo, pr, why, forge.ErrConflict)
	}
	return refusal
}

// Dequeue implements [forge.MergeQueue]. It reads the pull request first: an unknown one is ErrNotFound, one queued
// on a branch other than the default one is a [ForeignQueueError] (ErrIncomplete, this adapter does not serve that
// queue) and one that is not queued is ErrInvalid, all with no mutation. It never retries: an ambiguous outcome is read back once, and a pull
// request that is no longer queued is success. A refusal is never success: it is read back once only to say that the
// pull request was not queued (ErrInvalid) or is unknown (ErrNotFound), and otherwise it is returned as it is.
//
// No caller wires Dequeue. Whether a halt dequeues pull requests from GitHub's merge queue is the owner's open
// decision #145 (WI-18u).
func (w *QueueWriter) Dequeue(ctx context.Context, repo forge.RepoID, pr int) error {
	if pr <= 0 {
		return fmt.Errorf("github: dequeue %s#%d: malformed request: %w", repo, pr, forge.ErrInvalid)
	}
	q, err := w.readPR(ctx, repo, pr)
	if err != nil {
		return fmt.Errorf("github: dequeue %s#%d: pre-read: %w", repo, pr, err)
	}
	if q.inForeignQueue() {
		return q.foreign(repo, pr)
	}
	if !q.queued {
		return fmt.Errorf("github: dequeue %s#%d: the pull request is not in the queue: %w", repo, pr, forge.ErrInvalid)
	}
	res := w.send(ctx, "dequeue", dequeueMutation, map[string]any{"id": q.nodeID})
	switch res.outcome {
	case fatal:
		return res.err
	case refused:
		back, rerr := w.readPR(ctx, repo, pr)
		switch {
		case errors.Is(rerr, forge.ErrNotFound):
			return fmt.Errorf("github: dequeue %s#%d: refused and the pull request is unknown: %w", repo, pr, forge.ErrNotFound)
		case rerr == nil && !back.queued:
			return fmt.Errorf("github: dequeue %s#%d: refused and the pull request is not in the queue: %w", repo, pr, forge.ErrInvalid)
		}
		if rerr != nil {
			return readBackFailed(res.err, rerr)
		}
		return res.err
	case ambiguous:
		// Read back below.
	case answered:
		var a dequeueAnswer
		if json.Unmarshal(res.data, &a) != nil {
			res.err = fmt.Errorf("github: dequeue %s#%d: malformed answer: %w", repo, pr, forge.ErrIncomplete)
			break
		}
		if a.DequeuePullRequest == nil || a.DequeuePullRequest.MergeQueueEntry == nil {
			res.err = fmt.Errorf("github: dequeue %s#%d: the answer showed no queue entry: %w", repo, pr, forge.ErrIncomplete)
			break
		}
		p := a.DequeuePullRequest.MergeQueueEntry.PullRequest
		if p == nil || p.Repository == nil || p.Number != pr || strconv.FormatInt(p.Repository.DatabaseID, 10) != string(repo) {
			return incomplete("dequeue %s#%d: the answer is for another pull request", repo, pr)
		}
		return nil
	}
	back, rerr := w.readPR(ctx, repo, pr)
	if rerr != nil {
		return readBackFailed(res.err, rerr)
	}
	if !back.queued {
		return nil
	}
	return res.err
}
