// Copyright 2026 The Lightsout Authors
// SPDX-License-Identifier: Apache-2.0

package dogfood

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"net/url"
	"reflect"
	"regexp"
	"strconv"
	"strings"
	"unicode"
)

// Target is the one repository the tool may change.
type Target struct {
	Owner string
	Name  string
	ID    int64
}

// DogfoodTarget is dark-ai-factory/lightsout.
func DogfoodTarget() Target {
	return Target{Owner: "dark-ai-factory", Name: "lightsout", ID: 1467020095}
}

// Slug is owner/name.
func (t Target) Slug() string { return t.Owner + "/" + t.Name }

// Names the tool creates and owns.
const (
	RulesetName       = "lightsout-dogfood-merge-queue"
	ControlIssueTitle = "Lightsout halt control (dogfood)"
	// ProbePrefix is the branch namespace of probe pull requests. It is never "lightsout/": verify treats that prefix
	// as a factory branch.
	ProbePrefix = "dogfood-probe/"
	// VerifyLabelPrefix is the prefix of the labels the factory puts on pull requests.
	VerifyLabelPrefix = "lightsout:verify-"
)

// Ledger actions.
const (
	ActCreateRuleset = "create-ruleset"
	ActCreateIssue   = "create-issue"
	ActCreateRef     = "create-ref"
	ActPushProbe     = "push-probe"
	ActOpenPR        = "open-pr"
	ActEnqueue       = "enqueue-pr"
	ActDeleteLabel   = "delete-label"
)

// The two GraphQL mutations the tool may send. Any other mutation is refused.
const (
	EnqueueMutation = `mutation($pr:ID!,$oid:GitObjectID){enqueuePullRequest(input:{pullRequestId:$pr,expectedHeadOid:$oid}){` +
		`mergeQueueEntry{id state position headCommit{oid} baseCommit{oid} pullRequest{number headRefOid}}}}`
	DequeueMutation = `mutation($pr:ID!){dequeuePullRequest(input:{id:$pr}){mergeQueueEntry{id state}}}`
	queueQuery      = `query($o:String!,$n:String!){repository(owner:$o,name:$n){mergeQueue(branch:"main"){entries(first:100){nodes{id state ` +
		`headCommit{oid parents(first:5){nodes{oid}}} baseCommit{oid} pullRequest{id number headRefOid}}}}}}`
)

// ErrRefused is wrapped by every refusal of the Guard.
var ErrRefused = errors.New("dogfood: change refused by the guard")

var (
	refPattern   = regexp.MustCompile(`^refs/heads/dogfood-probe/[A-Za-z0-9._-]+(/[A-Za-z0-9._-]+)*$`)
	digitPattern = regexp.MustCompile(`^[1-9][0-9]{0,18}$`)
)

// Guard wraps the owner's GH. Reads pass. A change passes only when it is one of the listed ones, aimed at the
// target repository, and (for an undo) owned by the ledger. Every listed change is written to the ledger as
// "intended" before it is sent.
type Guard struct {
	Target Target
	GH     GH
	Ledger *Ledger
	// SnapshotLabels are the label names that existed at setup. Only a verify label that is not among them may be
	// deleted. Nil means no snapshot, so no label may be deleted.
	SnapshotLabels map[string]bool
}

type op struct {
	action string // the ledger action, or "" for a change that is not recorded (an undo, or a Git object)
	target string
	undo   string
	result func(resp []byte) (id, target string)
}

// validRef is a ref under the probe namespace with no dot-dot segment or lock suffix.
func validRef(ref string) bool {
	return refPattern.MatchString(ref) && !strings.Contains(ref, "..") && !strings.HasSuffix(ref, ".lock")
}

func refuse(format string, args ...any) error {
	return fmt.Errorf("%w: %s", ErrRefused, fmt.Sprintf(format, args...))
}

// Do sends a REST call. A GET is passed through.
func (g *Guard) Do(ctx context.Context, method, path string, body []byte) ([]byte, error) {
	if method == http.MethodGet || method == http.MethodHead {
		return g.GH.Do(ctx, method, path, body)
	}
	o, err := g.classify(method, path, body)
	if err != nil {
		return nil, err
	}
	return g.run(o, func() ([]byte, error) { return g.GH.Do(ctx, method, path, body) })
}

// GraphQL sends a query, or one of the two listed mutations on a pull request the ledger owns.
func (g *Guard) GraphQL(ctx context.Context, query string, vars map[string]any) ([]byte, error) {
	var o op
	switch {
	case query == EnqueueMutation || query == DequeueMutation:
		node, _ := vars["pr"].(string)
		if node == "" || !g.Ledger.OwnsTarget(ActOpenPR, node) {
			return nil, refuse("the pull request %q is not a probe pull request in the ledger", node)
		}
		if query == EnqueueMutation && !g.Ledger.OwnsTarget(ActEnqueue, node) {
			o = op{action: ActEnqueue, target: node, undo: "dequeuePullRequest", result: func([]byte) (string, string) { return g.prNumber(node), "" }}
		}
	case strings.Contains(strings.ToLower(query), "mutation"):
		return nil, refuse("a GraphQL mutation other than enqueuePullRequest and dequeuePullRequest")
	}
	return g.run(o, func() ([]byte, error) {
		resp, err := g.GH.GraphQL(ctx, query, vars)
		if err == nil && graphQLFailed(resp) {
			err = errors.New("graphql answered errors")
		}
		return resp, err
	})
}

func (g *Guard) prNumber(node string) string {
	for _, e := range g.Ledger.Entries() {
		if e.Action == ActOpenPR && e.Target == node {
			return e.ID
		}
	}
	return ""
}

// graphQLFailed reports whether a GraphQL body carries a non-empty "errors" list.
func graphQLFailed(body []byte) bool {
	var r struct {
		Errors []json.RawMessage `json:"errors"`
	}
	return json.Unmarshal(body, &r) == nil && len(r.Errors) > 0
}

// run records the change as intended, sends it, and records how it ended.
func (g *Guard) run(o op, send func() ([]byte, error)) ([]byte, error) {
	if o.action == "" {
		return send()
	}
	seq, err := g.Ledger.Begin(o.action, o.target, o.undo)
	if err != nil {
		return nil, fmt.Errorf("record the intended change: %w", err)
	}
	resp, serr := send()
	if serr != nil {
		if ferr := g.Ledger.Finish(seq, StatusFailed, "", ""); ferr != nil {
			serr = errors.Join(serr, ferr)
		}
		return resp, serr
	}
	var id, target string
	if o.result != nil {
		id, target = o.result(resp)
	}
	if ferr := g.Ledger.Finish(seq, StatusDone, id, target); ferr != nil {
		return resp, fmt.Errorf("record the change: %w", ferr)
	}
	return resp, nil
}

// classify says which listed change a REST call is, or refuses it.
func (g *Guard) classify(method, path string, body []byte) (op, error) {
	p := strings.TrimPrefix(path, "/")
	if strings.ContainsAny(p, "?# \t\n") || strings.Contains(p, "..") {
		return op{}, refuse("%s %s: the path has a query, a fragment, a space or '..'", method, path)
	}
	rel, err := g.relative(method, p)
	if err != nil {
		return op{}, err
	}
	if strings.Contains(rel, "%") && !strings.HasPrefix(rel, "labels/") {
		return op{}, refuse("%s %s: percent-encoding outside a label name", method, path)
	}
	var b map[string]any
	if len(body) > 0 {
		if err = json.Unmarshal(body, &b); err != nil {
			return op{}, refuse("%s %s: the body is not a JSON object", method, path)
		}
	}
	str := func(k string) string { s, _ := b[k].(string); return s }
	closeOnly := func() bool {
		if str("state") != "closed" {
			return false
		}
		for k := range b {
			if k != "state" && k != "state_reason" {
				return false
			}
		}
		return true
	}
	seg := strings.Split(rel, "/")
	switch {
	case method == http.MethodPost && rel == "rulesets":
		if str("name") != RulesetName {
			return op{}, refuse("a ruleset named %q: only %q may be created", str("name"), RulesetName)
		}
		// The name alone is not enough: a body with a bypass actor or enforcement "disabled" would weaken main.
		if !sameJSON(body, RulesetBody) {
			return op{}, refuse("the ruleset body is not the one the tool creates (bypass actors, enforcement and rules must match exactly)")
		}
		return op{
			action: ActCreateRuleset, target: RulesetName, undo: "DELETE the ruleset by its ID",
			result: func(r []byte) (string, string) { return jsonNumber(r, "id"), "" },
		}, nil
	case method == http.MethodDelete && len(seg) == 2 && seg[0] == "rulesets":
		return g.owned(ActCreateRuleset, seg[1], method, path)
	case method == http.MethodPost && rel == "issues":
		if str("title") != ControlIssueTitle {
			return op{}, refuse("an issue titled %q: only the control issue may be created", str("title"))
		}
		return op{
			action: ActCreateIssue, target: ControlIssueTitle, undo: "close the control issue",
			result: func(r []byte) (string, string) { return jsonNumber(r, "number"), "" },
		}, nil
	case method == http.MethodPatch && len(seg) == 2 && seg[0] == "issues":
		if !closeOnly() {
			return op{}, refuse("%s %s: an issue may only be closed", method, path)
		}
		return g.owned(ActCreateIssue, seg[1], method, path)
	case method == http.MethodPost && (rel == "git/blobs" || rel == "git/trees" || rel == "git/commits"):
		return op{}, nil // unreachable objects until a probe ref points at them
	case method == http.MethodPost && rel == "git/refs":
		ref := str("ref")
		if !validRef(ref) {
			return op{}, refuse("the ref %q is not under refs/heads/%s", ref, ProbePrefix)
		}
		return op{
			action: ActCreateRef, target: ref, undo: "delete the probe branch",
			result: func([]byte) (string, string) { return ref, "" },
		}, nil
	case len(seg) > 3 && seg[0] == "git" && seg[1] == "refs" && seg[2] == "heads":
		ref := "refs/" + strings.Join(seg[2:], "/")
		if !validRef(ref) {
			return op{}, refuse("the ref %q is not under refs/heads/%s", ref, ProbePrefix)
		}
		switch method {
		case http.MethodPatch:
			if !g.Ledger.Owns(ActCreateRef, ref) {
				return op{}, refuse("the ref %q was not created by this tool", ref)
			}
			return op{action: ActPushProbe, target: ref}, nil
		case http.MethodDelete:
			// An intended or failed create-ref may have reached GitHub before the ledger heard of it; undo resolves it by name.
			if !g.Ledger.Owns(ActCreateRef, ref) && !g.Ledger.OwnsUnfinishedTarget(ActCreateRef, ref) {
				return op{}, refuse("the ref %q was not created by this tool", ref)
			}
			return op{}, nil
		}
	case method == http.MethodPost && rel == "pulls":
		head := str("head")
		if !strings.HasPrefix(head, ProbePrefix) || strings.Contains(head, ":") || str("base") != "main" {
			return op{}, refuse("a pull request from %q into %q: only a %s branch into main may be opened", head, str("base"), ProbePrefix)
		}
		return op{
			action: ActOpenPR, target: head, undo: "close the pull request",
			result: func(r []byte) (string, string) { return jsonNumber(r, "number"), jsonString(r, "node_id") },
		}, nil
	case method == http.MethodPatch && len(seg) == 2 && seg[0] == "pulls":
		if !closeOnly() {
			return op{}, refuse("%s %s: a pull request may only be closed", method, path)
		}
		return g.owned(ActOpenPR, seg[1], method, path)
	case method == http.MethodDelete && len(seg) == 2 && seg[0] == "labels":
		name, uerr := url.PathUnescape(seg[1])
		if uerr != nil || !strings.HasPrefix(name, VerifyLabelPrefix) {
			return op{}, refuse("the label %q is not a %s label", seg[1], VerifyLabelPrefix)
		}
		// An escaped slash, backslash or dot-dot would turn the label name into a different API path; a control
		// character could split the request.
		if strings.ContainsAny(name, `/\`) || strings.Contains(name, "..") || strings.ContainsFunc(name, unicode.IsControl) {
			return op{}, refuse("the label %q has a path separator, a dot-dot or a control character", seg[1])
		}
		if g.SnapshotLabels == nil || g.SnapshotLabels[name] {
			return op{}, refuse("the label %q is in the setup snapshot, or there is no snapshot", name)
		}
		return op{action: ActDeleteLabel, target: name, undo: "none: the factory creates the label again when needed"}, nil
	}
	return op{}, refuse("%s %s is not one of the changes the tool may make", method, path)
}

// relative is the path below the target repository, or a refusal for another repository or a path outside one.
func (g *Guard) relative(method, p string) (string, error) {
	switch {
	case strings.HasPrefix(p, "repos/"):
		base := "repos/" + g.Target.Owner + "/" + g.Target.Name + "/"
		if !strings.HasPrefix(p, base) {
			return "", refuse("%s %s: not repository %s", method, p, g.Target.Slug())
		}
		return strings.TrimPrefix(p, base), nil
	case strings.HasPrefix(p, "repositories/"):
		id, rest, _ := strings.Cut(strings.TrimPrefix(p, "repositories/"), "/")
		if id != strconv.FormatInt(g.Target.ID, 10) {
			return "", refuse("%s %s: not repository ID %d", method, p, g.Target.ID)
		}
		return rest, nil
	}
	return "", refuse("%s %s: not a repository path", method, p)
}

// owned allows an undo of something the ledger created.
func (g *Guard) owned(action, id, method, path string) (op, error) {
	if !digitPattern.MatchString(id) || !g.Ledger.Owns(action, id) {
		return op{}, refuse("%s %s: the ledger has no %s of %q", method, path, action, id)
	}
	return op{}, nil
}

// sameJSON reports whether body and the output of want decode to deeply equal values.
func sameJSON(body []byte, want func() ([]byte, error)) bool {
	w, err := want()
	if err != nil {
		return false
	}
	var a, b any
	if json.Unmarshal(body, &a) != nil || json.Unmarshal(w, &b) != nil {
		return false
	}
	return reflect.DeepEqual(a, b)
}

func jsonNumber(b []byte, key string) string {
	var m map[string]json.RawMessage
	if json.Unmarshal(b, &m) != nil {
		return ""
	}
	var n json.Number
	if json.Unmarshal(m[key], &n) != nil {
		return ""
	}
	return n.String()
}

func jsonString(b []byte, key string) string {
	var m map[string]any
	if json.Unmarshal(b, &m) != nil {
		return ""
	}
	s, _ := m[key].(string)
	return s
}

// UndoEntry reverses one entry and marks it undone. A done entry is undone by its recorded ID. An intended or failed
// entry may or may not have reached GitHub, so it is looked up by name first: found, it is undone; not there, it is
// marked undone with no change. A failed lookup is an error. An entry with no undo is left as it is.
func (g *Guard) UndoEntry(ctx context.Context, seq int) error {
	e, ok := g.Ledger.Entry(seq)
	if !ok {
		return fmt.Errorf("ledger has no entry %d", seq)
	}
	repo := "repos/" + g.Target.Owner + "/" + g.Target.Name + "/"
	if e.Status == StatusIntended || e.Status == StatusFailed {
		switch e.Action {
		case ActCreateRuleset, ActCreateRef, ActOpenPR, ActCreateIssue:
		default:
			return nil
		}
		found, err := g.resolve(ctx, repo, e)
		if err != nil {
			return fmt.Errorf("resolve %s entry %d (%s, %s): %w", e.Action, e.Seq, e.Target, e.Status, err)
		}
		if !found {
			return g.Ledger.Finish(seq, StatusUndone, "", "")
		}
		if e.Action == ActCreateRef {
			if _, err = g.Do(ctx, http.MethodDelete, repo+"git/"+e.Target, nil); err != nil && !alreadyGone(err) {
				return fmt.Errorf("undo %s %s: %w", e.Action, e.Target, err)
			}
			return g.Ledger.Finish(seq, StatusUndone, "", "")
		}
		e, _ = g.Ledger.Entry(seq) // resolve promoted it to done with the ID it found
	}
	if e.Status != StatusDone {
		return nil
	}
	var err error
	switch e.Action {
	case ActCreateRuleset:
		_, err = g.Do(ctx, http.MethodDelete, repo+"rulesets/"+e.ID, nil)
	case ActCreateIssue:
		_, err = g.Do(ctx, http.MethodPatch, repo+"issues/"+e.ID, []byte(`{"state":"closed","state_reason":"not_planned"}`))
	case ActOpenPR:
		_, err = g.Do(ctx, http.MethodPatch, repo+"pulls/"+e.ID, []byte(`{"state":"closed"}`))
	case ActCreateRef:
		_, err = g.Do(ctx, http.MethodDelete, repo+"git/"+e.ID, nil)
	case ActEnqueue:
		_, err = g.GraphQL(ctx, DequeueMutation, map[string]any{"pr": e.Target})
		if err != nil && !g.stillQueued(ctx, e.Target) {
			err = nil // the pull request is not in the queue: merged or ejected, so there is nothing to dequeue
		}
	default:
		return nil
	}
	if err != nil && !alreadyGone(err) {
		return fmt.Errorf("undo %s %s: %w", e.Action, e.Target, err)
	}
	return g.Ledger.Finish(seq, StatusUndone, "", "")
}

// resolve looks up what an intended or failed entry may have created. When it exists, a ruleset, pull request or issue
// entry is promoted to done with the ID found, so the ordinary undo (which the guard allows only for owned IDs)
// applies; a ref is reported found and deleted by the caller. A lookup that fails is an error.
func (g *Guard) resolve(ctx context.Context, repo string, e Entry) (bool, error) {
	switch e.Action {
	case ActCreateRuleset:
		data, err := g.GH.Do(ctx, http.MethodGet, repo+"rulesets?per_page=100", nil)
		if err != nil {
			return false, err
		}
		var list []struct {
			ID   json.Number `json:"id"`
			Name string      `json:"name"`
		}
		if err = json.Unmarshal(data, &list); err != nil {
			return false, fmt.Errorf("parse rulesets: %w", err)
		}
		for _, r := range list {
			if r.Name == RulesetName {
				return true, g.Ledger.Finish(e.Seq, StatusDone, r.ID.String(), "")
			}
		}
	case ActCreateRef:
		if !validRef(e.Target) {
			return false, refuse("the ref %q is not under refs/heads/%s", e.Target, ProbePrefix)
		}
		if _, err := g.GH.Do(ctx, http.MethodGet, repo+"git/ref/"+strings.TrimPrefix(e.Target, "refs/"), nil); err != nil {
			if alreadyGone(err) {
				return false, nil
			}
			return false, err
		}
		return true, nil
	case ActOpenPR:
		data, err := g.GH.Do(ctx, http.MethodGet, repo+"pulls?state=open&head="+g.Target.Owner+":"+e.Target, nil)
		if err != nil {
			return false, err
		}
		var list []struct {
			Number json.Number `json:"number"`
			NodeID string      `json:"node_id"`
		}
		if err = json.Unmarshal(data, &list); err != nil {
			return false, fmt.Errorf("parse pull requests: %w", err)
		}
		if len(list) > 0 {
			return true, g.Ledger.Finish(e.Seq, StatusDone, list[0].Number.String(), list[0].NodeID)
		}
	case ActCreateIssue:
		udata, err := g.GH.Do(ctx, http.MethodGet, "user", nil)
		if err != nil {
			return false, err
		}
		login := jsonString(udata, "login")
		if login == "" {
			return false, errors.New("the owner's login is unknown")
		}
		data, err := g.GH.Do(ctx, http.MethodGet, repo+"issues?state=open&creator="+url.QueryEscape(login)+"&per_page=100", nil)
		if err != nil {
			return false, err
		}
		var list []struct {
			Number      json.Number     `json:"number"`
			Title       string          `json:"title"`
			PullRequest json.RawMessage `json:"pull_request"`
		}
		if err = json.Unmarshal(data, &list); err != nil {
			return false, fmt.Errorf("parse issues: %w", err)
		}
		for _, is := range list {
			if is.Title == ControlIssueTitle && len(is.PullRequest) == 0 {
				return true, g.Ledger.Finish(e.Seq, StatusDone, is.Number.String(), "")
			}
		}
	}
	return false, nil
}

func alreadyGone(err error) bool {
	m := err.Error()
	return strings.Contains(m, "Not Found") || strings.Contains(m, "HTTP 404") || strings.Contains(m, "Reference does not exist")
}

// stillQueued reports whether the queue lists the pull request. An unreadable queue counts as queued.
func (g *Guard) stillQueued(ctx context.Context, node string) bool {
	resp, err := g.GH.GraphQL(ctx, queueQuery, map[string]any{"o": g.Target.Owner, "n": g.Target.Name})
	if err != nil || graphQLFailed(resp) {
		return true
	}
	var r struct {
		Data struct {
			Repository struct {
				MergeQueue *struct {
					Entries struct {
						Nodes []struct {
							PullRequest struct {
								ID string `json:"id"`
							} `json:"pullRequest"`
						} `json:"nodes"`
					} `json:"entries"`
				} `json:"mergeQueue"`
			} `json:"repository"`
		} `json:"data"`
	}
	if json.Unmarshal(resp, &r) != nil {
		return true
	}
	if r.Data.Repository.MergeQueue == nil {
		return false
	}
	for _, n := range r.Data.Repository.MergeQueue.Entries.Nodes {
		if n.PullRequest.ID == node {
			return true
		}
	}
	return false
}

// UndoAll reverses the ledger in descending sequence order, then deletes the verify labels the factory created since
// setup. It keeps going after an error and returns all of them.
func (g *Guard) UndoAll(ctx context.Context) error {
	var errs []error
	es := g.Ledger.Entries()
	for i := len(es) - 1; i >= 0; i-- {
		if err := g.UndoEntry(ctx, es[i].Seq); err != nil {
			errs = append(errs, err)
		}
	}
	if err := g.CleanLabels(ctx); err != nil {
		errs = append(errs, err)
	}
	return errors.Join(errs...)
}

// CleanLabels deletes the verify labels that are not in the setup snapshot. With no snapshot it does nothing.
func (g *Guard) CleanLabels(ctx context.Context) error {
	if g.SnapshotLabels == nil {
		return nil
	}
	resp, err := g.GH.Do(ctx, http.MethodGet, "repos/"+g.Target.Slug()+"/labels?per_page=100", nil)
	if err != nil {
		return fmt.Errorf("list labels: %w", err)
	}
	var labels []struct {
		Name string `json:"name"`
	}
	if err = json.Unmarshal(resp, &labels); err != nil {
		return fmt.Errorf("parse labels: %w", err)
	}
	if len(labels) >= labelPageSize {
		return fmt.Errorf("the repository has %d or more labels, more than one page: no label was deleted", labelPageSize)
	}
	var errs []error
	for _, l := range labels {
		if !strings.HasPrefix(l.Name, VerifyLabelPrefix) || g.SnapshotLabels[l.Name] {
			continue
		}
		if _, derr := g.Do(ctx, http.MethodDelete, "repos/"+g.Target.Slug()+"/labels/"+url.PathEscape(l.Name), nil); derr != nil {
			errs = append(errs, derr)
		}
	}
	return errors.Join(errs...)
}
