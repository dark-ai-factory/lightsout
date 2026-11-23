// Copyright 2026 The Lightsout Authors
// SPDX-License-Identifier: Apache-2.0

package loop_test

import (
	"context"
	"errors"
	"strings"
	"testing"
	"time"

	"github.com/elliott-davis/lightsout/internal/authz"
	"github.com/elliott-davis/lightsout/internal/forge"
	"github.com/elliott-davis/lightsout/internal/loop"
	"github.com/elliott-davis/lightsout/internal/store"
	"github.com/elliott-davis/lightsout/internal/store/storetest"
)

// run delivers c to the rig and runs the loop until it settles.
func (r *rig) run(name string, c forge.Comment) {
	r.t.Helper()
	r.deliver(name, c)
	r.drain()
}

func (r *rig) wantUnchanged(what string) {
	r.t.Helper()
	if got := r.state(); got != "new" {
		r.t.Fatalf("%s: state = %q, want the row untouched", what, got)
	}
	if h := r.decisionHead(); h.Seq != 0 {
		r.t.Fatalf("%s: decision chain head %+v, want no grant", what, h)
	}
}

func TestRouter_AuthorizedCommandAppliesOnceAndConsumesTheCommentID_SEC10(t *testing.T) {
	t.Parallel()
	forEachStore(t, func(t *testing.T, mk storeMaker) {
		t.Helper()
		r := newRig(t, mk, nil)
		r.seedRow()
		c := r.comment(r.alice, r.approve()+"\n")
		r.run("d1", c)
		if got := r.state(); got != "confirmed" {
			t.Fatalf("state = %q, want confirmed", got)
		}
		row := r.row()
		if row.ApprovedRevision != r.rev || row.Version != 2 {
			t.Fatalf("row = %+v, want approved revision %s and version 2", row, r.rev)
		}
		es, err := r.st.Decisions().Read(t.Context(), 1, 10)
		if err != nil || len(es) != 1 {
			t.Fatalf("decision chain: %v %v, want exactly one grant", es, err)
		}
		if got := es[0].Attrs["decision_id"]; got != "fake:issue-comment:"+c.ID {
			t.Errorf("decision ID = %q, want the canonical comment ID, not a delivery ID", got)
		}
		if r.consumable("fake:issue-comment:" + c.ID) {
			t.Error("the comment's decision ID was not consumed")
		}
		if s := r.subject(c.ID); s.Dirty() || s.Outstanding != "" {
			t.Errorf("subject = %+v, want settled", s)
		}
	})
}

// The decision ID is the comment's, so redelivering the same comment under new delivery IDs cannot act twice.
func TestRouter_ReplayedCommentIsDeniedAndAudited_SEC10(t *testing.T) {
	t.Parallel()
	forEachStore(t, func(t *testing.T, mk storeMaker) {
		t.Helper()
		r := newRig(t, mk, nil)
		r.seedRow()
		c := r.comment(r.alice, r.approve())
		r.run("d1", c)
		if r.state() != "confirmed" {
			t.Fatal("setup: first command did not apply")
		}
		// Put the row back to a revision the replayed command still matches, so only replay protection can stop it.
		reset := r.row()
		reset.Payload = []byte(`{"state":"new"}`)
		if err := r.st.Tx(t.Context(), func(ctx context.Context, tx store.Txn) error {
			_, err := tx.Put(ctx, reset, reset.Version, r.rev)
			return err
		}); err != nil {
			t.Fatal(err)
		}
		r.run("d2-redelivery", c)
		if got := r.state(); got != "new" {
			t.Fatalf("a replayed comment acted again: state %q", got)
		}
		if h := r.decisionHead(); h.Seq != 1 {
			t.Fatalf("decision chain head %+v, want still one grant", h)
		}
		if got := r.denialReasons(); !has(got, string(authz.ReasonReplayed)) {
			t.Fatalf("denial chain %v, want the replay audited", got)
		}
	})
}

// denialCase is one way a command can be refused. setup builds the comment; reason is the denial the audit chain must
// show, or empty if the comment never reaches authorization.
type denialCase struct {
	setup  func(t *testing.T, r *rig) forge.Comment
	reason authz.Reason
}

func putRow(t *testing.T, r *rig, mod func(*store.Row)) {
	t.Helper()
	row := r.row()
	mod(&row)
	if err := r.st.Tx(t.Context(), func(ctx context.Context, tx store.Txn) error {
		_, err := tx.Put(ctx, row, row.Version, r.rev)
		return err
	}); err != nil {
		t.Fatal(err)
	}
}

func denialCases() map[string]denialCase {
	return map[string]denialCase{
		"edited comment": {reason: authz.ReasonEdited, setup: func(t *testing.T, r *rig) forge.Comment {
			t.Helper()
			c := r.comment(r.alice, "draft")
			if err := r.fg.EditComment(t.Context(), r.repo, c.ID, r.approve()); err != nil {
				t.Fatal(err)
			}
			return c
		}},
		"deleted comment": {setup: func(t *testing.T, r *rig) forge.Comment {
			t.Helper()
			c := r.comment(r.alice, r.approve())
			if err := r.fg.DeleteComment(t.Context(), r.repo, c.ID); err != nil {
				t.Fatal(err)
			}
			return c
		}},
		"author lacks the role": {reason: authz.ReasonNoRole, setup: func(_ *testing.T, r *rig) forge.Comment {
			return r.comment(r.bob, r.approve())
		}},
		"stale revision": {reason: authz.ReasonStale, setup: func(_ *testing.T, r *rig) forge.Comment {
			return r.comment(r.alice, "/lightsout approve "+storetest.Rev(9))
		}},
		"revision moved before execution": {reason: authz.ReasonStale, setup: func(t *testing.T, r *rig) forge.Comment {
			t.Helper()
			c := r.comment(r.alice, r.approve())
			putRow(t, r, func(row *store.Row) { row.CurrentRevision = storetest.Rev(5) })
			return c
		}},
		"bot author": {reason: authz.ReasonNotAPerson, setup: func(t *testing.T, r *rig) forge.Comment {
			t.Helper()
			bot, err := r.fg.AddActor(t.Context(), "ci[bot]", forge.ActorBot)
			if err != nil {
				t.Fatal(err)
			}
			r.roles.ideators[bot.ID] = true
			return r.comment(bot, r.approve())
		}},
		"command on another issue": {reason: authz.ReasonMalformed, setup: func(t *testing.T, r *rig) forge.Comment {
			t.Helper()
			// A valid approval of issue 1's revision, posted on issue 2, which has no state row.
			other, err := r.fg.AddIssue(t.Context(), r.repo, r.alice, "other", "body")
			if err != nil {
				t.Fatal(err)
			}
			c, err := r.fg.AddComment(t.Context(), r.repo, other.Number, r.alice, r.approve())
			if err != nil {
				t.Fatal(err)
			}
			return c
		}},
		"issue's row lives in another repository": {reason: authz.ReasonWrongPlace, setup: func(t *testing.T, r *rig) forge.Comment {
			t.Helper()
			putRow(t, r, func(row *store.Row) { row.Repo = "r-other" })
			return r.comment(r.alice, r.approve())
		}},
	}
}

func TestRouter_DenialsNeverChangeStateOrRecordAGrant_SEC10(t *testing.T) {
	t.Parallel()
	forEachStore(t, func(t *testing.T, mk storeMaker) {
		t.Helper()
		for name, tc := range denialCases() {
			t.Run(name, func(t *testing.T) { checkDenial(t, mk, tc) })
		}
	})
}

func checkDenial(t *testing.T, mk storeMaker, tc denialCase) {
	t.Helper()
	r := newRig(t, mk, nil)
	r.seedRow()
	c := tc.setup(t, r)
	before := r.denialHead().Seq
	r.run("d1", c)
	if got := r.state(); got != "new" {
		t.Fatalf("state = %q, want untouched", got)
	}
	if h := r.decisionHead(); h.Seq != 0 {
		t.Fatalf("a denied command left a grant: %+v", h)
	}
	if !r.consumable("fake:issue-comment:" + c.ID) {
		t.Fatal("a denied command consumed its decision ID")
	}
	if tc.reason != "" {
		reasons := r.denialReasons()
		if r.denialHead().Seq != before+1 || !has(reasons, string(tc.reason)) {
			t.Fatalf("denial chain %v (seq %d -> %d), want one denial %q", reasons, before, r.denialHead().Seq, tc.reason)
		}
	}
	// A denial is final and is not retried: nothing is left to run.
	r.clock.Advance(24 * time.Hour)
	if n := r.drain(); n != 0 {
		t.Fatalf("%d items ran again after a final denial", n)
	}
	if s := r.subject(c.ID); s.Dirty() || s.Outstanding != "" {
		t.Fatalf("subject = %+v, want settled by the fallback", s)
	}
	// The item was COMPLETED by the fallback, not dead-lettered: without WithFallback a refusal dead-letters as "refused".
	if dead := r.deadLetters(); len(dead) != 0 {
		t.Fatalf("dead letters %v, want the refused command's item completed", dead)
	}
}

// EditUnknown is a failure to establish integrity, which fails closed.
func TestRouter_EditUnknownDenies_SEC10(t *testing.T) {
	t.Parallel()
	var rd *gatedReader
	r := newRig(t, memOnly, gated(&rd))
	r.seedRow()
	rd.set(func(g *gatedReader) {
		g.rewrite = func(c forge.Comment) forge.Comment { c.Edit = forge.EditUnknown; return c }
	})
	r.run("d1", r.comment(r.alice, r.approve()))
	r.wantUnchanged("EditUnknown")
	if got := r.denialReasons(); !has(got, string(authz.ReasonMalformed)) {
		t.Fatalf("denial chain %v, want a malformed (unverified integrity) denial", got)
	}
}

// A comment the forge places in another repository or on another issue than the hint says does not act.
func TestRouter_CommentInAnotherRepoOrIssueDoesNotAct_SEC10(t *testing.T) {
	t.Parallel()
	for name, rewrite := range map[string]func(forge.Comment) forge.Comment{
		"another repository": func(c forge.Comment) forge.Comment { c.Repo = "r-other"; return c },
		"another issue":      func(c forge.Comment) forge.Comment { c.Issue = 99; return c },
		"another ID":         func(c forge.Comment) forge.Comment { c.ID = "c-other"; return c },
	} {
		t.Run(name, func(t *testing.T) {
			t.Parallel()
			var rd *gatedReader
			r := newRig(t, memOnly, gated(&rd))
			r.seedRow()
			rd.set(func(g *gatedReader) { g.rewrite = rewrite })
			r.run("d1", r.comment(r.alice, r.approve()))
			r.wantUnchanged(name)
		})
	}
}

// Between Authorize and the write the revision moves: the write conflicts, the whole transaction (grant and consumed
// decision included) rolls back, and the retry denies the now-stale decision. CON-8, SEC-10.
func TestRouter_RevisionMovedAfterAuthorizeRollsBackTheGrant_SEC10(t *testing.T) {
	t.Parallel()
	forEachStore(t, func(t *testing.T, mk storeMaker) {
		t.Helper()
		r := newRig(t, mk, func(o *rigOpts) { o.cfg = loop.Config{BackoffBase: time.Second, BackoffMax: time.Second} })
		r.seedRow()
		moved := false
		r.wrapAuthz = func(inner loop.Authorizer) loop.Authorizer {
			return authorizeFunc(func(ctx context.Context, tx authz.Tx, d authz.Decision, tg authz.Target) (authz.Grant, error) {
				g, err := inner.Authorize(ctx, tx, d, tg)
				if err != nil || moved {
					return g, err
				}
				moved = true
				// Someone else moves the proposal inside the same transaction, after the grant.
				stx, ok := tx.(store.Txn)
				if !ok {
					return g, errors.New("authz.Tx is not a store.Txn")
				}
				row, gerr := stx.Get(ctx, store.KindIssue, r.issue.NodeID)
				if gerr != nil {
					return g, gerr
				}
				row.CurrentRevision = storetest.Rev(7)
				_, perr := stx.Put(ctx, row, row.Version, r.rev)
				return g, perr
			})
		}
		c := r.comment(r.alice, r.approve())
		r.deliver("d1", c)
		r.drain() // delivery, then the re-read whose write conflicts
		r.wantUnchanged("conflict")
		if !r.consumable("fake:issue-comment:" + c.ID) {
			t.Fatal("the rolled-back grant's decision ID was consumed")
		}
		// The conflict is a retry, not a verdict: after the backoff the item runs again, now against the row as it
		// is, and (the move having rolled back too) applies once.
		r.clock.Advance(time.Hour)
		r.drain()
		if got := r.state(); got != "confirmed" {
			t.Fatalf("retry: state = %q, want confirmed", got)
		}
		if h := r.decisionHead(); h.Seq != 1 {
			t.Fatalf("decision chain head %+v, want exactly one grant after the retry", h)
		}
	})
}

type authorizeFunc func(ctx context.Context, tx authz.Tx, d authz.Decision, t authz.Target) (authz.Grant, error)

func (f authorizeFunc) Authorize(ctx context.Context, tx authz.Tx, d authz.Decision, t authz.Target) (authz.Grant, error) {
	return f(ctx, tx, d, t)
}

// Fencing, end to end: the lease lapses after the grant's audit append and before Complete. The grant, the consumed
// decision and the state change all roll back, and the takeover produces exactly one effect. NFR-5, SEC-10.
func TestRouter_LeaseLapsesAfterGrantRollsEverythingBack_SEC10(t *testing.T) {
	t.Parallel()
	forEachStore(t, func(t *testing.T, mk storeMaker) {
		t.Helper()
		r := newRig(t, mk, func(o *rigOpts) { o.cfg = loop.Config{LeaseTTL: time.Minute} })
		r.seedRow()
		c := r.comment(r.alice, r.approve())
		r.deliver("d1", c)
		r.drainOne() // the delivery; the re-read is queued
		lapsed := false
		r.onApply = func() { // runs in the verb's Apply: after Authorize's Consume and grant append
			if !lapsed {
				lapsed = true
				r.clock.Advance(2 * time.Minute)
			}
		}
		if n, err := r.lp.Step(t.Context()); err != nil || n != 1 {
			t.Fatalf("re-read ran %d (%v)", n, err)
		}
		r.wantUnchanged("fenced holder")
		if !r.consumable("fake:issue-comment:" + c.ID) {
			t.Fatal("the fenced holder's Consume survived its rollback")
		}
		if got := r.row().Version; got != 1 {
			t.Fatalf("row version %d, want 1: the fenced write survived", got)
		}
		r.drain() // the takeover
		if got := r.state(); got != "confirmed" {
			t.Fatalf("takeover: state = %q", got)
		}
		es, err := r.st.Decisions().Read(t.Context(), 1, 10)
		if err != nil || len(es) != 1 {
			t.Fatalf("decision chain %v %v, want exactly one grant", es, err)
		}
		if got := r.row().Version; got != 2 {
			t.Fatalf("row version %d, want exactly one write", got)
		}
		if s := r.subject(c.ID); s.Dirty() || s.Outstanding != "" {
			t.Fatalf("subject = %+v, want settled", s)
		}
	})
}

func TestRouter_RateLimitedPrincipalIsRefusedBeforeAuthorize_SEC10(t *testing.T) {
	t.Parallel()
	r := newRig(t, memOnly, func(o *rigOpts) {
		o.router.PerPrincipal = loop.Limit{Burst: 1, Every: time.Hour}
	})
	r.seedRow()
	first := r.comment(r.alice, "/lightsout approve "+storetest.Rev(9)) // stale: denied, but it spends the one token
	second := r.comment(r.alice, r.approve())
	r.run("d1", first)
	lookups, denials := r.roles.lookups(), r.denialHead().Seq
	r.run("d2", second)
	if r.roles.lookups() != lookups || r.denialHead().Seq != denials {
		t.Fatalf("a rate-limited principal reached authorization: role lookups %d -> %d, denials %d -> %d",
			lookups, r.roles.lookups(), denials, r.denialHead().Seq)
	}
	r.wantUnchanged("rate limited principal")
	if !strings.Contains(r.logs.String(), "reply=rate-limited") {
		t.Fatalf("no rate-limited reply code in the log:\n%s", r.logs)
	}
	// The bucket refills on the injected clock.
	r.clock.Advance(time.Hour)
	third := r.comment(r.alice, r.approve())
	r.run("d3", third)
	if r.state() != "confirmed" {
		t.Fatalf("after the refill the command did not apply: %q", r.state())
	}
}

func TestRouter_RateLimitedRepositoryIsRefusedBeforeAuthorize_SEC10(t *testing.T) {
	t.Parallel()
	r := newRig(t, memOnly, func(o *rigOpts) {
		o.router.PerRepo = loop.Limit{Burst: 1, Every: time.Hour}
	})
	r.seedRow()
	r.run("d1", r.comment(r.bob, r.approve())) // bob has no role: denied, spends the repository's token
	lookups := r.roles.lookups()
	r.run("d2", r.comment(r.alice, r.approve()))
	if r.roles.lookups() != lookups {
		t.Fatal("a rate-limited repository reached authorization")
	}
	r.wantUnchanged("rate limited repository")
}

// A denial's reason is never echoed: not in the log, not in a reply code. A transient denial, by contrast, is
// retried and a final one is not.
func TestRouter_DenialReasonIsNeverEchoed_SEC10(t *testing.T) {
	t.Parallel()
	r := newRig(t, memOnly, nil)
	r.seedRow()
	secret := "PRIVATE-COMMENT-TEXT"
	r.run("d1", r.comment(r.bob, r.approve())) // no-role denial
	r.run("d2", r.comment(r.alice, "/lightsout approve "+storetest.Rev(8)))
	r.run("d3", r.comment(r.alice, "/lightsout approve "+secret)) // bad arguments: no action
	r.run("d4", r.comment(r.alice, secret+" and more text"))
	logs := r.logs.String()
	for _, banned := range []string{"no-role", "stale", "edited", "denied", secret, "authz: denied"} {
		if strings.Contains(logs, banned) {
			t.Errorf("log contains %q:\n%s", banned, logs)
		}
	}
	if n := strings.Count(logs, "reply=refused"); n != 2 {
		t.Errorf("%d refused replies in the log, want 2 (one fixed code for every authorization failure):\n%s", n, logs)
	}
}

func TestRouter_TransientDenialIsRetriedButRealDenialIsFinal_SEC10(t *testing.T) {
	t.Parallel()
	forEachStore(t, func(t *testing.T, mk storeMaker) {
		t.Helper()
		r := newRig(t, mk, func(o *rigOpts) {
			o.cfg = loop.Config{BackoffBase: time.Second, BackoffMax: time.Second, MaxAttempts: 50}
		})
		r.seedRow()
		c := r.comment(r.alice, r.approve())
		r.roles.setErr(errors.New("role backend unavailable"))
		r.deliver("d1", c)
		r.drain()
		r.wantUnchanged("transient denial")
		if s := r.subject(c.ID); !s.Dirty() || s.Outstanding == "" {
			t.Fatalf("subject = %+v, want the re-read still outstanding for a retry", s)
		}
		if !r.consumable("fake:issue-comment:" + c.ID) {
			t.Fatal("a transient role failure consumed the decision")
		}
		r.roles.setErr(nil) // the backend recovers
		r.clock.Advance(time.Hour)
		r.drain()
		if r.state() != "confirmed" {
			t.Fatalf("the retry after a transient denial did not apply: %q", r.state())
		}

		// A real denial is final.
		r2 := newRig(t, mk, nil)
		r2.seedRow()
		r2.run("d1", r2.comment(r2.bob, r2.approve()))
		r2.clock.Advance(time.Hour)
		if n := r2.drain(); n != 0 {
			t.Fatalf("a real denial ran again (%d)", n)
		}
	})
}

func TestRouter_RejectsBadVerbRegistrations_SEC10(t *testing.T) {
	t.Parallel()
	clock := storetest.NewClock()
	log, _ := newLogger()
	apply := func(_ context.Context, row store.Row, _ authz.Grant) (store.Row, error) { return row, nil }
	base := loop.RouterDeps{Authz: authorizeFunc(nil), Reader: &gatedReader{}, Now: utc(clock), Logger: log}
	for name, verbs := range map[string][]loop.Verb{
		"upper case":       {{Name: "Approve", Operation: authz.OpHalt, Apply: apply}},
		"empty name":       {{Operation: authz.OpHalt, Apply: apply}},
		"no apply":         {{Name: "x", Operation: authz.OpHalt}},
		"no operation":     {{Name: "x", Apply: apply}},
		"choice no target": {{Name: "x", Operation: authz.OpHalt, Apply: apply, Choice: true}},
		"duplicate":        {{Name: "x", Operation: authz.OpHalt, Apply: apply}, {Name: "x", Operation: authz.OpResume, Apply: apply}},
	} {
		d := base
		d.Verbs = verbs
		if _, err := loop.NewRouter(d, loop.RouterConfig{Forge: forgeName}); err == nil {
			t.Errorf("%s: want an error", name)
		}
	}
}
