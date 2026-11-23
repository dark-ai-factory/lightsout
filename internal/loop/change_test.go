// Copyright 2026 The Lightsout Authors
// SPDX-License-Identifier: Apache-2.0

package loop_test

import (
	"context"
	"fmt"
	"slices"
	"strconv"
	"sync"
	"testing"
	"time"

	"github.com/google/go-cmp/cmp"

	"github.com/elliott-davis/lightsout/internal/audit"
	"github.com/elliott-davis/lightsout/internal/authz"
	"github.com/elliott-davis/lightsout/internal/forge"
	"github.com/elliott-davis/lightsout/internal/loop"
	"github.com/elliott-davis/lightsout/internal/store"
	"github.com/elliott-davis/lightsout/internal/store/storetest"
)

// changeHandler is a fake loop.ChangeHandler.
type changeHandler struct {
	mu    sync.Mutex
	calls []loop.ChangeCommand
	err   error                                         // returned by HandleChangeCommand
	fn    func(ctx context.Context, tx store.Txn) error // returned to the loop
	boom  bool                                          // panic in HandleChangeCommand
}

func (h *changeHandler) HandleChangeCommand(_ context.Context, cmd loop.ChangeCommand) (func(context.Context, store.Txn) error, error) {
	h.mu.Lock()
	h.calls = append(h.calls, cmd)
	h.mu.Unlock()
	if h.boom {
		panic("change handler")
	}
	if h.err != nil {
		return nil, h.err
	}
	return func(ctx context.Context, tx store.Txn) error {
		h.mu.Lock()
		fn := h.fn
		h.mu.Unlock()
		if fn == nil {
			return nil
		}
		return fn(ctx, tx)
	}, nil
}

func (h *changeHandler) setFn(fn func(context.Context, store.Txn) error) {
	h.mu.Lock()
	h.fn = fn
	h.mu.Unlock()
}

func (h *changeHandler) called() []loop.ChangeCommand {
	h.mu.Lock()
	defer h.mu.Unlock()
	return slices.Clone(h.calls)
}

func withChange(h loop.ChangeHandler, mod ...func(*rigOpts)) func(*rigOpts) {
	return func(o *rigOpts) {
		o.changes = []loop.ChangeVerb{{Name: "activate", Operation: authz.OpActivateContract, Handler: h}}
		for _, m := range mod {
			m(o)
		}
	}
}

// pullRequest opens a pull request in the rig's repository and returns its issue view.
func (r *rig) pullRequest() forge.Issue {
	r.t.Helper()
	ctx := r.t.Context()
	base, err := r.fg.ResolveRef(ctx, r.repo, "refs/heads/main")
	if err != nil {
		r.t.Fatal(err)
	}
	if err = r.fg.SetRef(ctx, r.repo, "refs/heads/feature", base); err != nil {
		r.t.Fatal(err)
	}
	pr, err := r.fg.AddPullRequest(ctx, r.repo, r.alice, r.repo, "feature", "main")
	if err != nil {
		r.t.Fatal(err)
	}
	is, err := r.fg.GetIssue(ctx, r.repo, pr.Number)
	if err != nil || !is.IsPullRequest {
		r.t.Fatalf("issue view of the pull request: %+v, %v", is, err)
	}
	return is
}

func (r *rig) commentOn(number int, author forge.Actor, body string) forge.Comment {
	r.t.Helper()
	c, err := r.fg.AddComment(r.t.Context(), r.repo, number, author, body)
	if err != nil {
		r.t.Fatal(err)
	}
	return c
}

// deliverPR enqueues the delivery of a comment on a pull request.
func (r *rig) deliverPR(name string, c forge.Comment, pr forge.Issue) {
	r.t.Helper()
	r.deliverHint(name, forge.EventHint{
		Event: "issue_comment", Action: "created", InstallationID: installation, RepositoryID: string(r.repo),
		Subject: forge.EventSubject{ID: c.ID, Number: strconv.Itoa(pr.Number)},
	})
}

func (r *rig) activate() string { return "/lightsout activate " + r.rev }

// A change command on a pull request reaches its handler with a decision built from the re-read comment and a
// change subject. CON-2, NFR-5.
func TestRouter_ChangeCommandReachesHandlerWithDecision_CON2(t *testing.T) {
	t.Parallel()
	forEachStore(t, func(t *testing.T, mk storeMaker) {
		t.Helper()
		h := &changeHandler{}
		r := newRig(t, mk, withChange(h))
		pr := r.pullRequest()
		c := r.commentOn(pr.Number, r.alice, r.activate())
		r.deliverPR("d1", c, pr)
		r.drain()
		calls := h.called()
		if len(calls) != 1 {
			t.Fatalf("handler called %d times, want 1", len(calls))
		}
		got := calls[0]
		if !got.PR.IsPullRequest || got.PR.NodeID != pr.NodeID || got.Comment.ID != c.ID {
			t.Errorf("PR %+v, comment %q", got.PR, got.Comment.ID)
		}
		if diff := cmp.Diff(loop.Command{Verb: "activate", Revision: r.rev}, got.Command); diff != "" {
			t.Errorf("command (-want +got):\n%s", diff)
		}
		d := got.Decision
		wantLoc := authz.Location{
			Scope:   authz.Scope{Kind: authz.ScopeRepo, ID: string(r.repo)},
			Subject: audit.Subject{Kind: audit.SubjectChange, Repo: string(r.repo), ID: pr.NodeID},
		}
		if diff := cmp.Diff(wantLoc, d.Location); diff != "" {
			t.Errorf("location (-want +got):\n%s", diff)
		}
		if d.ID != "fake:issue-comment:"+c.ID || d.Channel != authz.ChannelIssueComment || !d.Authenticated ||
			d.Operation != authz.OpActivateContract || d.Revision != r.rev || d.Principal.ID != r.alice.ID ||
			d.Principal.Kind != authz.PrincipalUser || d.Integrity != authz.IntegrityOriginal {
			t.Errorf("decision = %+v", d)
		}
		if n := r.denialHead().Seq; n != 0 {
			t.Errorf("denial chain has %d entries, want none", n)
		}
	})
}

// A change verb on a plain issue names no change: no handler call, nothing audited. CON-2.
func TestRouter_ChangeCommandOnPlainIssueIsIgnored_CON2(t *testing.T) {
	t.Parallel()
	forEachStore(t, func(t *testing.T, mk storeMaker) {
		t.Helper()
		h := &changeHandler{}
		r := newRig(t, mk, withChange(h))
		r.run("d1", r.comment(r.alice, r.activate()))
		if n := len(h.called()); n != 0 {
			t.Fatalf("handler called %d times for a plain issue", n)
		}
		if r.denialHead().Seq != 0 || r.decisionHead().Seq != 0 || len(r.deadLetters()) != 0 {
			t.Fatalf("something was audited or dead-lettered: denials %v, dead %v", r.denialHead(), r.deadLetters())
		}
	})
}

// A real denial from the handler's transaction function is a refusal: the fallback records the re-read as done and
// nothing is retried. NFR-5.
func TestRouter_ChangeRealDenialBecomesRefused_NFR5(t *testing.T) {
	t.Parallel()
	forEachStore(t, func(t *testing.T, mk storeMaker) {
		t.Helper()
		h := &changeHandler{fn: func(context.Context, store.Txn) error {
			return fmt.Errorf("authorize: %w", &authz.DeniedError{Reason: authz.ReasonNoRole})
		}}
		r := newRig(t, mk, withChange(h))
		pr := r.pullRequest()
		c := r.commentOn(pr.Number, r.alice, r.activate())
		r.deliverPR("d1", c, pr)
		r.drain()
		if s := r.subject(c.ID); s.Dirty() || s.Outstanding != "" {
			t.Fatalf("subject = %+v, want settled by the fallback", s)
		}
		if dl := r.deadLetters(); len(dl) != 0 {
			t.Fatalf("dead letters %v, want none: a refusal is not a failure", dl)
		}
		r.clock.Advance(time.Hour)
		if n := r.drain(); n != 0 {
			t.Fatalf("a refused command ran again (%d)", n)
		}
		if n := len(h.called()); n != 1 {
			t.Fatalf("handler called %d times, want 1", n)
		}
	})
}

// A transient denial (the role lookup failed) is retried, not refused. NFR-5.
func TestRouter_ChangeTransientDenialIsRetried_NFR5(t *testing.T) {
	t.Parallel()
	forEachStore(t, func(t *testing.T, mk storeMaker) {
		t.Helper()
		h := &changeHandler{fn: func(context.Context, store.Txn) error {
			return fmt.Errorf("authorize: %w", &authz.DeniedError{Reason: authz.ReasonRoleError})
		}}
		r := newRig(t, mk, withChange(h, func(o *rigOpts) {
			o.cfg = loop.Config{BackoffBase: time.Second, BackoffMax: time.Second, MaxAttempts: 50}
		}))
		pr := r.pullRequest()
		c := r.commentOn(pr.Number, r.alice, r.activate())
		r.deliverPR("d1", c, pr)
		r.drain()
		if s := r.subject(c.ID); !s.Dirty() || s.Outstanding == "" {
			t.Fatalf("subject = %+v, want the re-read outstanding for a retry", s)
		}
		h.setFn(nil) // the backend recovers
		r.clock.Advance(time.Hour)
		r.drain()
		if s := r.subject(c.ID); s.Dirty() {
			t.Fatalf("subject = %+v, want settled after the retry", s)
		}
		if n := len(h.called()); n != 2 {
			t.Fatalf("handler called %d times, want 2 (one per attempt)", n)
		}
	})
}

// A handler that wraps ErrRefused means no action, and the subject settles. CON-2.
func TestRouter_ChangeHandlerRefusalMeansNoAction_CON2(t *testing.T) {
	t.Parallel()
	forEachStore(t, func(t *testing.T, mk storeMaker) {
		t.Helper()
		h := &changeHandler{err: fmt.Errorf("no such change: %w", loop.ErrRefused)}
		r := newRig(t, mk, withChange(h))
		pr := r.pullRequest()
		c := r.commentOn(pr.Number, r.alice, r.activate())
		r.deliverPR("d1", c, pr)
		r.drain()
		if s := r.subject(c.ID); s.Dirty() {
			t.Fatalf("subject = %+v, want settled", s)
		}
		if dl := r.deadLetters(); len(dl) != 0 {
			t.Fatalf("dead letters %v, want none", dl)
		}
	})
}

// Change commands are rate limited like every other command, before the handler. NFR-5.
func TestRouter_ChangeCommandIsRateLimited_NFR5(t *testing.T) {
	t.Parallel()
	forEachStore(t, func(t *testing.T, mk storeMaker) {
		t.Helper()
		h := &changeHandler{}
		r := newRig(t, mk, withChange(h, func(o *rigOpts) {
			o.router.PerPrincipal = loop.Limit{Burst: 1, Every: time.Hour}
			o.router.MaxDeferral = time.Minute
		}))
		pr := r.pullRequest()
		for i := range 3 {
			c := r.commentOn(pr.Number, r.alice, r.activate())
			r.deliverPR("d"+strconv.Itoa(i), c, pr)
			r.drain()
		}
		if n := len(h.called()); n != 1 {
			t.Fatalf("handler called %d times, want 1: the limit applies to change commands", n)
		}
	})
}

func TestNewRouter_ChangeVerbNamesShareOneNamespace_CON2(t *testing.T) {
	t.Parallel()
	clock := utc(storetest.NewClock())
	log, _ := newLogger()
	apply := func(_ context.Context, row store.Row, _ authz.Grant) (store.Row, error) { return row, nil }
	base := loop.RouterDeps{Authz: authorizeFunc(nil), Reader: &gatedReader{}, Now: clock, Logger: log}
	h := &changeHandler{}
	for name, d := range map[string]loop.RouterDeps{
		"with an issue verb": {
			Verbs:       []loop.Verb{{Name: "activate", Operation: authz.OpHalt, Apply: apply}},
			ChangeVerbs: []loop.ChangeVerb{{Name: "activate", Operation: authz.OpActivateContract, Handler: h}},
		},
		"twice":      {ChangeVerbs: []loop.ChangeVerb{{Name: "a", Operation: authz.OpActivateContract, Handler: h}, {Name: "a", Operation: authz.OpActivateContract, Handler: h}}},
		"no handler": {ChangeVerbs: []loop.ChangeVerb{{Name: "a", Operation: authz.OpActivateContract}}},
		"bad name":   {ChangeVerbs: []loop.ChangeVerb{{Name: "A", Operation: authz.OpActivateContract, Handler: h}}},
	} {
		t.Run(name, func(t *testing.T) {
			t.Parallel()
			d.Authz, d.Reader, d.Now, d.Logger = base.Authz, base.Reader, base.Now, base.Logger
			if _, err := loop.NewRouter(d, loop.RouterConfig{Forge: forgeName}); err == nil {
				t.Fatal("NewRouter accepted it")
			}
		})
	}
}

// A panic in the change handler is contained and dead-lettered as a panic. NFR-5.
func TestRouter_ChangeHandlerPanicIsContained_NFR5(t *testing.T) {
	t.Parallel()
	for name, h := range map[string]*changeHandler{
		"HandleChangeCommand": {boom: true},
		"returned function":   {fn: func(context.Context, store.Txn) error { panic("change tx") }},
	} {
		t.Run(name, func(t *testing.T) {
			t.Parallel()
			forEachStore(t, func(t *testing.T, mk storeMaker) {
				t.Helper()
				r := newRig(t, mk, withChange(h))
				pr := r.pullRequest()
				c := r.commentOn(pr.Number, r.alice, r.activate())
				r.deliverPR("d1", c, pr)
				r.drain()
				key := "reread/fake/" + string(r.repo) + "/comment/" + c.ID + "/1"
				if got := r.deadLetters()[key]; got != loop.ReasonPanic {
					t.Fatalf("dead letters %v, want %s dead-lettered as panic", r.deadLetters(), key)
				}
			})
		})
	}
}

// A comment posted through an app is not its author's word: the principal is an app, authz denies it as not a
// person, and it is audited once on the denial chain. The same comment without ViaApp is applied. SEC-10 (#27)
func TestRouter_CommentViaAppIsDeniedAndAudited_SEC10(t *testing.T) {
	t.Parallel()
	forEachStore(t, func(t *testing.T, mk storeMaker) {
		t.Helper()
		r := newRig(t, mk, nil)
		r.seedRow()
		c := r.comment(r.alice, r.approve())
		if err := r.fg.SetCommentViaApp(t.Context(), r.repo, c.ID, "4242"); err != nil {
			t.Fatal(err)
		}
		r.run("d1", c)
		r.wantUnchanged("comment via an app")
		if reasons := r.denialReasons(); len(reasons) != 1 || reasons[0] != string(authz.ReasonNotAPerson) {
			t.Fatalf("denial chain %v, want exactly one %q", reasons, authz.ReasonNotAPerson)
		}
		if !r.consumable("fake:issue-comment:" + c.ID) {
			t.Fatal("a denied command consumed the decision")
		}

		c2 := r.comment(r.alice, r.approve())
		r.run("d2", c2)
		if got := r.state(); got != "confirmed" {
			t.Fatalf("the same comment without ViaApp: state = %q, want confirmed", got)
		}
	})
}

// CommentDecision and Grammar are the exported halves of the router, for a caller that re-reads a comment itself.
func TestGrammarAndCommentDecision_SEC10(t *testing.T) {
	t.Parallel()
	if _, err := loop.NewGrammar(map[string]bool{"Bad": false}); err == nil {
		t.Fatal("NewGrammar accepted an invalid name")
	}
	g, err := loop.NewGrammar(map[string]bool{"activate": false})
	if err != nil {
		t.Fatal(err)
	}
	rev := fmt.Sprintf("%040x", 1)
	cmd, code := g.Parse("/lightsout activate " + rev)
	if code != "" || cmd != (loop.Command{Verb: "activate", Revision: rev}) {
		t.Fatalf("Parse = %+v, %q", cmd, code)
	}
	if _, code = g.Parse("/lightsout approve " + rev); code != loop.ReplyUnknownVerb {
		t.Fatalf("an unregistered verb: %q", code)
	}
	c := forge.Comment{ID: "9", Author: forge.Actor{Forge: "fake", ID: "1", Kind: forge.ActorBot}, Edit: forge.EditEdited, ViaApp: "7"}
	d := loop.CommentDecision("fake", c, authz.Location{}, authz.OpActivateContract, cmd)
	if d.ID != "fake:issue-comment:9" || !d.Authenticated || d.Principal.Kind != authz.PrincipalApp || d.Integrity != authz.IntegrityEdited {
		t.Fatalf("decision = %+v", d)
	}
	c.ViaApp = ""
	if d = loop.CommentDecision("fake", c, authz.Location{}, authz.OpActivateContract, cmd); d.Principal.Kind != authz.PrincipalBot {
		t.Fatalf("a bot's own comment: kind %q", d.Principal.Kind)
	}
}
