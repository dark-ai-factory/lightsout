// Copyright 2026 The Lightsout Authors
// SPDX-License-Identifier: Apache-2.0

package loop_test

import (
	"context"
	"encoding/json"
	"fmt"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/elliott-davis/lightsout/internal/authz"
	"github.com/elliott-davis/lightsout/internal/forge"
	"github.com/elliott-davis/lightsout/internal/loop"
	"github.com/elliott-davis/lightsout/internal/store"
	"github.com/elliott-davis/lightsout/internal/store/storetest"
)

// countingReader counts GetComment calls per comment.
type countingReader struct {
	loop.Reader
	mu sync.Mutex
	n  map[string]int
}

func (c *countingReader) GetComment(ctx context.Context, repo forge.RepoID, id string) (forge.Comment, error) {
	c.mu.Lock()
	if c.n == nil {
		c.n = map[string]int{}
	}
	c.n[id]++
	c.mu.Unlock()
	return c.Reader.GetComment(ctx, repo, id)
}

func (c *countingReader) calls(id string) int {
	c.mu.Lock()
	defer c.mu.Unlock()
	return c.n[id]
}

func (r *rig) socks(n int) []forge.Actor {
	r.t.Helper()
	var out []forge.Actor
	for i := range n {
		a, err := r.fg.AddActor(r.t.Context(), fmt.Sprintf("sock%d", i), forge.ActorUser)
		if err != nil {
			r.t.Fatal(err)
		}
		out = append(out, a)
	}
	return out
}

// Editing a comment keeps its decision ID, but each edit is a new work item and is charged: a storm of edits under a
// tight limit writes a bounded number of audited denials, not one per edit. SEC-10.
func TestRouter_EditStormIsRateLimitedPerWorkItem_SEC10(t *testing.T) {
	t.Parallel()
	r := newRig(t, memOnly, func(o *rigOpts) {
		o.router.PerPrincipal = loop.Limit{Burst: 2, Every: time.Hour}
		o.cfg = loop.Config{MaxAttempts: 50}
	})
	r.seedRow()
	stale := "/lightsout approve " + storetest.Rev(9)
	c := r.comment(r.alice, stale)
	r.run("d0", c)
	// Each edit rewrites the command line itself, so each is a command the loop must charge.
	for i := range 40 {
		body := stale
		if i%2 == 1 {
			body = "/lightsout approve " + storetest.Rev(byte(10+i))
		}
		if err := r.fg.EditComment(t.Context(), r.repo, c.ID, body); err != nil {
			t.Fatal(err)
		}
		r.run(fmt.Sprintf("f%d", i), c)
	}
	if got := r.denialHead().Seq; got > 3 {
		t.Fatalf("%d audited denials for one comment and 80 edits under a burst of 2, want at most 3", got)
	}
}

// A backlog of rate-limited commands is served in order, each item deferred once to its own slot: GetComment is called
// a bounded number of times per comment, nothing dead-letters (even with MaxAttempts 1), and every subject settles.
func TestRouter_DeferredBacklogIsServedInOrderWithBoundedReads_SEC10(t *testing.T) {
	t.Parallel()
	var cr *countingReader
	r := newRig(t, memOnly, func(o *rigOpts) {
		o.router.PerRepo = loop.Limit{Burst: 3, Every: time.Second}
		o.cfg = loop.Config{Workers: 8, LeaseBatch: 8, MaxAttempts: 1}
		o.reader = func(in loop.Reader) loop.Reader { cr = &countingReader{Reader: in}; return cr }
	})
	r.seedRow()
	socks := r.socks(6)
	var comments []forge.Comment
	for i := range 60 {
		c := r.comment(socks[i%len(socks)], r.approve())
		comments = append(comments, c)
		r.deliver(fmt.Sprintf("d%d", i), c)
	}
	for range 200 { // 60 commands at 1 per second take about a minute of fake time
		r.drain()
		r.clock.Advance(time.Second)
	}
	for _, c := range comments {
		if s := r.subject(c.ID); s.Dirty() || s.Outstanding != "" {
			t.Fatalf("subject %s = %+v, want settled", c.ID, s)
		}
		if n := cr.calls(c.ID); n > 2 {
			t.Fatalf("comment %s was re-read %d times, want at most 2 (the deferral, then its turn)", c.ID, n)
		}
	}
	if dead := r.deadLetters(); len(dead) != 0 {
		t.Fatalf("dead letters %v, want none: a deferral is not a failure", dead)
	}
}

// Under a flood, a command that would wait longer than MaxDeferral is refused with the fixed rate-limited reply and
// its subject settles: nothing sits dirty forever, and once the flood stops commands apply again. SEC-10.
func TestRouter_FloodRefusesBeyondTheDeferralCapAndRecovers_SEC10(t *testing.T) {
	t.Parallel()
	r := newRig(t, memOnly, func(o *rigOpts) {
		o.router.PerRepo = loop.Limit{Burst: 1, Every: time.Minute}
		o.router.MaxDeferral = 5 * time.Minute
		o.cfg = loop.Config{MaxAttempts: 1}
	})
	r.seedRow()
	socks := r.socks(20)
	var comments []forge.Comment
	for i, a := range socks {
		c := r.comment(a, r.approve())
		comments = append(comments, c)
		r.deliver(fmt.Sprintf("s%d", i), c)
	}
	mid := r.comment(r.alice, r.approve()) // the ideator's command, posted in the middle of the flood
	r.deliver("mid", mid)
	r.drain()
	if got := strings.Count(r.logs.String(), "command_refused reply=rate-limited"); got < 14 {
		t.Fatalf("%d commands refused as rate-limited, want the ones beyond the cap (at least 14)", got)
	}
	// Whether the ideator's command was deferred or refused, it must settle once the flood has drained.
	for range 20 {
		r.clock.Advance(time.Minute)
		r.drain()
	}
	all := append(append([]forge.Comment(nil), comments...), mid)
	for _, c := range all {
		if s := r.subject(c.ID); s.Dirty() || s.Outstanding != "" {
			t.Fatalf("subject %s = %+v, want settled (refused or served), never dirty forever", c.ID, s)
		}
	}
	if n, err := r.events.Repair(t.Context()); err != nil || n != 0 {
		t.Fatalf("Repair = %d, %v, want nothing left to repair", n, err)
	}
	if dead := r.deadLetters(); len(dead) != 0 {
		t.Fatalf("dead letters %v, want none", dead)
	}
	// The flood is over: a fresh command from the ideator applies.
	r.run("late", r.comment(r.alice, r.approve()))
	if r.state() != "confirmed" {
		t.Fatalf("after the flood the ideator's command did not apply: %q", r.state())
	}
}

// A command refused for waiting too long spends no one's tokens: the author's bucket is untouched, so a later command
// of theirs is not delayed by the refused one. SEC-10.
func TestRouter_RefusedCommandDoesNotSpendThePrincipalToken_SEC10(t *testing.T) {
	t.Parallel()
	r := newRig(t, memOnly, func(o *rigOpts) {
		o.router.PerPrincipal = loop.Limit{Burst: 1, Every: 100 * time.Hour} // never refills within the test
		o.router.PerRepo = loop.Limit{Burst: 1, Every: time.Hour}
		o.router.MaxDeferral = 30 * time.Minute
	})
	r.seedRow()
	sock := r.socks(1)[0]
	r.run("s", r.comment(sock, r.approve())) // takes the repository's one token
	r.run("a", r.comment(r.alice, r.approve()))
	r.wantUnchanged("refused for waiting too long")
	r.clock.Advance(time.Hour) // the repository's bucket recovers
	r.run("b", r.comment(r.alice, r.approve()))
	if r.state() != "confirmed" {
		t.Fatalf("state = %q: the refused command spent alice's only token", r.state())
	}
}

// The comment is re-read in a different in-scope repository than the delivery named: the location disagrees with the
// target, so Authorize denies it as wrong-place (audited) and nothing changes. SEC-10.
func TestRouter_CommentRepoDisagreeingWithTheHintIsDeniedWrongPlace_SEC10(t *testing.T) {
	t.Parallel()
	var rd *gatedReader
	r := newRig(t, memOnly, func(o *rigOpts) { gated(&rd)(o); o.second = true })
	r.seedRow()
	row2 := store.Row{Kind: store.KindIssue, ID: r.issue2.NodeID, Repo: string(r.repo2), CurrentRevision: r.rev, SchemaVersion: 1, Payload: json.RawMessage(`{"state":"new"}`)}
	if err := r.st.Tx(t.Context(), func(ctx context.Context, tx store.Txn) error { _, err := tx.Put(ctx, row2, 0, ""); return err }); err != nil {
		t.Fatal(err)
	}
	c := r.comment(r.alice, r.approve())
	// The forge now says the comment lives on the second repository's issue 1.
	rd.set(func(g *gatedReader) {
		g.rewrite = func(c forge.Comment) forge.Comment { c.Repo = r.repo2; c.Issue = r.issue2.Number; return c }
	})
	r.run("d1", c) // the hint names the first repository
	if got := r.denialReasons(); !has(got, string(authz.ReasonWrongPlace)) {
		t.Fatalf("denial chain %v, want a wrong-place denial", got)
	}
	var state string
	_ = r.st.Tx(t.Context(), func(ctx context.Context, tx store.Txn) error {
		row, err := tx.Get(ctx, store.KindIssue, r.issue2.NodeID)
		state = string(row.Payload)
		return err
	})
	if !strings.Contains(state, "new") || r.decisionHead().Seq != 0 {
		t.Fatalf("the second repository's issue changed: %s", state)
	}
}

// A delivery allocates a re-read between the repair scan and the repair of that subject: Repair must see the changed
// version and leave it alone, not allocate a second re-read. NFR-5.
func TestEvents_RepairLeavesASubjectThatChangedSinceTheScan_NFR5(t *testing.T) {
	t.Parallel()
	r := newRig(t, memOnly, nil)
	c := r.comment(r.alice, "hello")
	if err := r.st.Tx(t.Context(), func(ctx context.Context, tx store.Txn) error {
		_, err := tx.PutSubject(ctx, store.Subject{Key: r.key(c.ID), Wanted: 1}, 0)
		return err
	}); err != nil {
		t.Fatal(err)
	}
	log, _ := newLogger()
	hook := &beforeNthTx{Store: r.st, n: 2, fn: func() {
		r.deliver("d1", c) // what a webhook does after the scan
		if n, err := r.lp.Step(t.Context()); err != nil || n != 1 {
			t.Errorf("delivery step: %d %v", n, err)
		}
	}}
	ev, err := loop.NewEvents(loop.EventsDeps{Store: hook, Scope: r.scope, Reader: r.fg, Commands: r.router, Logger: log},
		loop.EventsConfig{Forge: forgeName, InstallationID: installation})
	if err != nil {
		t.Fatal(err)
	}
	n, err := ev.Repair(t.Context())
	if err != nil || n != 0 {
		t.Fatalf("Repair = %d, %v, want 0: the delivery already allocated", n, err)
	}
	if s := r.subject(c.ID); s.Allocated != 1 || s.Wanted != 2 {
		t.Fatalf("subject %+v, want exactly the delivery's one re-read", s)
	}
	r.drain()
	if s := r.subject(c.ID); s.Dirty() || len(r.deadLetters()) != 0 {
		t.Fatalf("subject %+v dead %v, want settled with no dead letters", s, r.deadLetters())
	}
}

// beforeNthTx runs fn just before the nth transaction.
type beforeNthTx struct {
	store.Store
	n, seen int
	fn      func()
}

func (b *beforeNthTx) Tx(ctx context.Context, f func(context.Context, store.Txn) error) error {
	b.seen++
	if b.seen == b.n {
		b.fn()
	}
	return b.Store.Tx(ctx, f)
}

// A subject behind more than a batch of ones whose repair keeps failing is still reached: the scan's cursor rotates
// through the whole set, so it is repaired within a bounded number of passes. NFR-5.
func TestEvents_RepairReachesASubjectBehindAFullBatchOfFailingOnes_NFR5(t *testing.T) {
	t.Parallel()
	forEachStore(t, func(t *testing.T, mk storeMaker) {
		t.Helper()
		r := newRig(t, mk, nil)
		log, _ := newLogger()
		ev, err := loop.NewEvents(loop.EventsDeps{Store: r.st, Scope: r.scope, Reader: r.fg, Commands: r.router, Logger: log},
			loop.EventsConfig{Forge: forgeName, InstallationID: installation, RepairBatch: 2})
		if err != nil {
			t.Fatal(err)
		}
		for _, id := range []string{"a", "b", "c", "d", "e"} {
			if err = r.st.Tx(t.Context(), func(ctx context.Context, tx store.Txn) error {
				if _, perr := tx.PutSubject(ctx, store.Subject{Key: r.key(id), Wanted: 1}, 0); perr != nil {
					return perr
				}
				if id < "d" { // a, b and c can never be repaired: their next re-read key is already taken
					return tx.Enqueue(ctx, store.WorkItem{Key: "reread/fake/" + string(r.repo) + "/comment/" + id + "/1", Kind: "unrelated"})
				}
				return nil
			}); err != nil {
				t.Fatal(err)
			}
		}
		for range 3 { // a bounded number of passes
			if _, err = ev.Repair(t.Context()); err != nil {
				t.Fatal(err)
			}
		}
		for _, id := range []string{"d", "e"} {
			if s := r.subject(id); s.Outstanding == "" {
				t.Fatalf("subject %s was never repaired behind the failing ones: %+v", id, s)
			}
		}
	})
}

// handleReread checks the subject's own repository against scope for every subject type, not only comments. SEC-10.
func TestEvents_RereadOfANonCommentSubjectOutOfScopeIsRefused_SEC10(t *testing.T) {
	t.Parallel()
	r := newRig(t, memOnly, nil)
	key := store.SubjectKey{Forge: forgeName, Repo: "r-gone", Type: "issue", ID: "9"}
	work := "reread/fake/r-gone/issue/9/1"
	payload, err := json.Marshal(map[string]any{"v": 1, "subject": key})
	if err != nil {
		t.Fatal(err)
	}
	if err = r.st.Tx(t.Context(), func(ctx context.Context, tx store.Txn) error {
		if _, perr := tx.PutSubject(ctx, store.Subject{Key: key, Wanted: 1, Allocated: 1, Outstanding: work}, 0); perr != nil {
			return perr
		}
		return tx.Enqueue(ctx, store.WorkItem{Key: work, Kind: loop.KindReread, Payload: payload})
	}); err != nil {
		t.Fatal(err)
	}
	r.drain()
	if got := r.deadLetters()[work]; got != loop.ReasonOutOfScope {
		t.Fatalf("dead letters %v, want %s dead-lettered as out-of-scope", r.deadLetters(), work)
	}
}

// The loop keeps its own copy of what it was built with: changing the maps the caller passed afterwards changes nothing.
func TestLoop_DepsAreCopiedAtNew_NFR5(t *testing.T) {
	t.Parallel()
	clock := storetest.NewClock()
	log, _ := newLogger()
	ran := 0
	handlers := map[string]loop.Handler{"t": {Handle: func(context.Context, store.WorkItem) (loop.Outcome, error) {
		ran++
		return loop.NoOp(), nil
	}}}
	st := memOnly(t, clock.Now)
	lp, err := loop.New(loop.Deps{Store: st, Now: utc(clock), Sleep: newSleeper().Sleep, Jitter: func() float64 { return 0 }, Logger: log, Handlers: handlers},
		loop.Config{Owner: "w"})
	if err != nil {
		t.Fatal(err)
	}
	delete(handlers, "t") // after New
	enqueue(t, st, item("k1"))
	if n, err := lp.Step(t.Context()); err != nil || n != 1 || ran != 1 {
		t.Fatalf("step ran %d (%v), handler ran %d times, want the copied handler to run", n, err, ran)
	}
}
