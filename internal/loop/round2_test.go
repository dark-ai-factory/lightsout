// Copyright 2026 The Lightsout Authors
// SPDX-License-Identifier: Apache-2.0

package loop_test

import (
	"context"
	"errors"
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

// barrier releases n callers once all n have arrived, or fails the test if they never do.
type barrier struct {
	t  *testing.T
	wg sync.WaitGroup
}

func newBarrier(t *testing.T, n int) *barrier {
	t.Helper()
	b := &barrier{t: t}
	b.wg.Add(n)
	return b
}

func (b *barrier) wait() {
	b.wg.Done()
	done := make(chan struct{})
	go func() { b.wg.Wait(); close(done) }()
	select {
	case <-done:
	case <-b.t.Context().Done():
	}
}

// Two deliveries for one fresh subject run on two connections at once. The loser must lose on the subject's
// compare-and-swap (a retry), never on the work item's unique key, which would dead-letter it as a "duplicate".
// On memstore the two are serialized and this passes trivially; on PostgreSQL they really overlap. NFR-5.
func TestEvents_ConcurrentDeliveriesForOneSubjectConverge_NFR5(t *testing.T) {
	t.Parallel()
	forEachStore(t, func(t *testing.T, mk storeMaker) {
		t.Helper()
		var mu sync.Mutex
		var cur *barrier
		r := newRig(t, mk, func(o *rigOpts) {
			o.cfg = loop.Config{Workers: 2, LeaseBatch: 2, MaxAttempts: 50, BackoffBase: time.Second, BackoffMax: time.Second}
			o.handlers = func(h map[string]loop.Handler) {
				ev := h[loop.KindForgeEvent]
				orig := ev.Handle
				ev.Handle = func(ctx context.Context, it store.WorkItem) (loop.Outcome, error) {
					mu.Lock()
					b := cur
					mu.Unlock()
					if b != nil {
						b.wait() // both deliveries are leased and about to open their transactions
					}
					return orig(ctx, it)
				}
				h[loop.KindForgeEvent] = ev
			}
		})
		for i := range 12 {
			c := r.comment(r.alice, fmt.Sprintf("note %d", i))
			r.deliver(fmt.Sprintf("a%d", i), c)
			r.deliver(fmt.Sprintf("b%d", i), c)
			mu.Lock()
			cur = newBarrier(t, 2)
			mu.Unlock()
			if n, err := r.lp.Step(t.Context()); err != nil || n != 2 {
				t.Fatalf("round %d: step ran %d (%v)", i, n, err)
			}
			mu.Lock()
			cur = nil
			mu.Unlock()
			for range 5 { // retries after a lost compare-and-swap
				r.clock.Advance(time.Minute)
				r.drain()
			}
			s := r.subject(c.ID)
			if s.Wanted != 2 || s.Done != 2 || s.Outstanding != "" {
				t.Fatalf("round %d: subject %+v, want both deliveries counted and settled", i, s)
			}
		}
		if dead := r.deadLetters(); len(dead) != 0 {
			t.Fatalf("dead letters %v, want none: a CAS race is a retry", dead)
		}
	})
}

// The repair scan races a delivery for the same dirty subject. Neither may dead-letter the other or abort the pass.
func TestEvents_RepairRacingADeliveryConverges_NFR5(t *testing.T) {
	t.Parallel()
	forEachStore(t, func(t *testing.T, mk storeMaker) {
		t.Helper()
		var mu sync.Mutex
		var cur *barrier
		r := newRig(t, mk, func(o *rigOpts) {
			o.cfg = loop.Config{MaxAttempts: 50, BackoffBase: time.Second, BackoffMax: time.Second}
			o.handlers = func(h map[string]loop.Handler) {
				ev := h[loop.KindForgeEvent]
				orig := ev.Handle
				ev.Handle = func(ctx context.Context, it store.WorkItem) (loop.Outcome, error) {
					mu.Lock()
					b := cur
					mu.Unlock()
					if b != nil {
						b.wait()
					}
					return orig(ctx, it)
				}
				h[loop.KindForgeEvent] = ev
			}
		})
		for i := range 12 {
			c := r.comment(r.alice, fmt.Sprintf("note %d", i))
			// A dirty subject with nothing outstanding: what a dead-lettered re-read leaves behind.
			if err := r.st.Tx(t.Context(), func(ctx context.Context, tx store.Txn) error {
				_, err := tx.PutSubject(ctx, store.Subject{Key: r.key(c.ID), Wanted: 1}, 0)
				return err
			}); err != nil {
				t.Fatal(err)
			}
			r.deliver(fmt.Sprintf("a%d", i), c)
			mu.Lock()
			cur = newBarrier(t, 2)
			mu.Unlock()
			var wg sync.WaitGroup
			var repairErr error
			wg.Go(func() {
				cur.wg.Done() // the delivery's handler waits for the repair pass to be about to start
				_, repairErr = r.events.Repair(t.Context())
			})
			if _, err := r.lp.Step(t.Context()); err != nil {
				t.Fatal(err)
			}
			wg.Wait()
			if repairErr != nil {
				t.Fatalf("round %d: Repair = %v, want no error", i, repairErr)
			}
			mu.Lock()
			cur = nil
			mu.Unlock()
			for range 5 {
				r.clock.Advance(time.Minute)
				r.drain()
			}
			if s := r.subject(c.ID); s.Wanted != 2 || s.Done != 2 || s.Outstanding != "" {
				t.Fatalf("round %d: subject %+v, want converged", i, s)
			}
		}
		if dead := r.deadLetters(); len(dead) != 0 {
			t.Fatalf("dead letters %v, want none", dead)
		}
	})
}

// A delivery coalesced into a re-read that then fails permanently is still owed a re-read: only what the failing run's
// snapshot covered is settled, and the successor runs. NFR-5.
func TestEvents_PermanentFailureKeepsACoalescedDelivery_NFR5(t *testing.T) {
	t.Parallel()
	for name, fail := range map[string]func(forge.Comment) forge.Comment{
		"out of scope": func(c forge.Comment) forge.Comment { c.Repo = "r-out"; return c },
		"panic":        func(forge.Comment) forge.Comment { panic("poison comment") },
	} {
		t.Run(name, func(t *testing.T) {
			t.Parallel()
			forEachStore(t, func(t *testing.T, mk storeMaker) {
				t.Helper()
				var rd *gatedReader
				r := newRig(t, mk, gated(&rd))
				c := r.comment(r.alice, "hello")
				r.deliver("d1", c)
				r.drainOne() // the delivery: wanted 1, re-read /1 outstanding
				gate, entered := make(chan struct{}), make(chan struct{}, 1)
				rd.set(func(g *gatedReader) { g.gate, g.entered, g.rewrite = gate, entered, fail })
				done := make(chan struct{})
				go func() { defer close(done); r.drainOne() }() // re-read /1 snapshots wanted=1 and blocks
				<-entered
				rd.set(func(g *gatedReader) { g.rewrite = nil }) // /1 already holds the failing read; later reads are fine
				r.deliver("d2", c)
				if n, err := r.lp.Step(t.Context()); err != nil || n != 1 {
					t.Fatalf("second delivery: %d %v", n, err)
				}
				close(gate)
				<-done
				dead := r.deadLetters()
				key1 := "reread/fake/" + string(r.repo) + "/comment/" + c.ID + "/1"
				if _, ok := dead[key1]; !ok || len(dead) != 1 {
					t.Fatalf("dead letters %v, want only %s", dead, key1)
				}
				s := r.subject(c.ID)
				if s.Done != 1 || s.Wanted != 2 || s.Allocated != 2 || s.Outstanding == "" {
					t.Fatalf("after the permanent failure: %+v, want done 1 and a successor outstanding for the coalesced delivery", s)
				}
				r.drain()
				if s = r.subject(c.ID); s.Done != 2 || s.Outstanding != "" {
					t.Fatalf("after the successor: %+v, want settled", s)
				}
			})
		})
	}
}

// panicCase is a handler with one panicking callback, and the dead-letter reason that must result ("" if the Dead
// hook itself panics, so nothing can record it).
type panicCase struct {
	h          loop.Handler
	wantReason string
}

func writeRow(ctx context.Context, tx store.Txn) error {
	_, err := tx.Put(ctx, storetest.NewRow("i1"), 0, "")
	return err
}

func panicCases() map[string]panicCase {
	return map[string]panicCase{
		"apply": {wantReason: loop.ReasonPanic, h: loop.Handler{Handle: func(context.Context, store.WorkItem) (loop.Outcome, error) {
			return loop.Apply(func(ctx context.Context, tx store.Txn) error {
				if err := writeRow(ctx, tx); err != nil {
					return err
				}
				panic("apply")
			}), nil
		}}},
		"fallback": {wantReason: loop.ReasonPanic, h: loop.Handler{Handle: func(context.Context, store.WorkItem) (loop.Outcome, error) {
			return loop.Apply(func(context.Context, store.Txn) error { return loop.ErrRefused }).
				WithFallback(func(ctx context.Context, tx store.Txn) error {
					if err := writeRow(ctx, tx); err != nil {
						return err
					}
					panic("fallback")
				}), nil
		}}},
		"dead hook": {h: loop.Handler{
			Handle: func(context.Context, store.WorkItem) (loop.Outcome, error) {
				return loop.Outcome{}, loop.Permanent("bad", nil)
			},
			Dead: func(context.Context, store.Txn, store.WorkItem, string, error) error { panic("dead hook") },
		}},
	}
}

// A panic in any handler-supplied callback becomes a dead letter and rolls its transaction back, instead of crashing
// the process (an errgroup does not recover). NFR-5.
func TestLoop_PanicsInCallbacksAreContained_NFR5(t *testing.T) {
	t.Parallel()
	forEachStore(t, func(t *testing.T, mk storeMaker) {
		t.Helper()
		for name, tc := range panicCases() {
			t.Run(name, func(t *testing.T) { checkPanicContained(t, mk, name, tc) })
		}
	})
}

func checkPanicContained(t *testing.T, mk storeMaker, name string, tc panicCase) {
	t.Helper()
	var reasons []string
	h := tc.h
	if name != "dead hook" {
		h.Dead = func(_ context.Context, _ store.Txn, _ store.WorkItem, reason string, _ error) error {
			reasons = append(reasons, reason)
			return nil
		}
	}
	b := newBare(t, mk, loop.Config{}, h)
	enqueue(t, b.st, item("k1"))
	if n := b.step(); n != 1 {
		t.Fatalf("ran %d", n)
	}
	if tc.wantReason != "" && (len(reasons) != 1 || reasons[0] != tc.wantReason) {
		t.Fatalf("dead reasons %v, want [%s]", reasons, tc.wantReason)
	}
	err := b.st.Tx(t.Context(), func(ctx context.Context, tx store.Txn) error {
		_, gerr := tx.Get(ctx, store.KindIssue, "i1")
		return gerr
	})
	if !errors.Is(err, store.ErrNotFound) {
		t.Fatalf("a panicking callback's write survived: %v", err)
	}
	b.clock.Advance(time.Hour)
	if n := b.step(); n != 0 {
		t.Fatalf("the poison item ran again (%d)", n)
	}
}

// Panics in a verb's callbacks (Apply, TargetChoice, Paths) are contained too, and the command's grant, consumed
// decision and state change roll back. SEC-10.
func TestRouter_PanicInVerbCallbacksIsContained_SEC10(t *testing.T) {
	t.Parallel()
	choice := strings.Repeat("ab", 32)
	for name, tc := range map[string]struct {
		verb loop.Verb
		body func(r *rig) string
	}{
		"Apply": {
			verb: loop.Verb{
				Name: "approve", Operation: authz.OpConfirmClassification,
				Apply: func(context.Context, store.Row, authz.Grant) (store.Row, error) { panic("verb apply") },
			},
			body: func(r *rig) string { return r.approve() },
		},
		"TargetChoice": {
			verb: loop.Verb{
				Name: "split", Operation: authz.OpDecideSplit, Choice: true,
				TargetChoice: func(store.Row) string { panic("target choice") },
				Apply:        func(_ context.Context, row store.Row, _ authz.Grant) (store.Row, error) { return row, nil },
			},
			body: func(r *rig) string { return "/lightsout split " + r.rev + " " + choice },
		},
		"Paths": {
			verb: loop.Verb{
				Name: "approve", Operation: authz.OpConfirmClassification,
				Paths: func(store.Row) []string { panic("paths") },
				Apply: func(_ context.Context, row store.Row, _ authz.Grant) (store.Row, error) { return row, nil },
			},
			body: func(r *rig) string { return r.approve() },
		},
	} {
		t.Run(name, func(t *testing.T) {
			t.Parallel()
			forEachStore(t, func(t *testing.T, mk storeMaker) {
				t.Helper()
				r := newRig(t, mk, func(o *rigOpts) { o.verbs = []loop.Verb{tc.verb} })
				r.seedRow()
				c := r.comment(r.alice, tc.body(r))
				r.run("d1", c)
				r.wantUnchanged("panicking verb")
				if !r.consumable("fake:issue-comment:" + c.ID) {
					t.Fatal("a panicking command's decision stayed consumed")
				}
				key := "reread/fake/" + string(r.repo) + "/comment/" + c.ID + "/1"
				if got := r.deadLetters()[key]; got != loop.ReasonPanic {
					t.Fatalf("dead letters %v, want %s dead-lettered as panic", r.deadLetters(), key)
				}
			})
		})
	}
}

// A rate-limited command is deferred, not dropped: the item reschedules, the subject stays dirty, and the command
// is applied once a token is available. NFR-5, SEC-10.
func TestRouter_RateLimitedCommandIsDeferredNotDropped_SEC10(t *testing.T) {
	t.Parallel()
	forEachStore(t, func(t *testing.T, mk storeMaker) {
		t.Helper()
		r := newRig(t, mk, func(o *rigOpts) {
			o.router.PerRepo = loop.Limit{Burst: 3, Every: time.Minute}
			o.cfg = loop.Config{MaxAttempts: 50}
		})
		r.seedRow()
		var socks []forge.Actor
		for i := range 3 {
			a, err := r.fg.AddActor(t.Context(), fmt.Sprintf("sock%d", i), forge.ActorUser)
			if err != nil {
				t.Fatal(err)
			}
			socks = append(socks, a)
		}
		for i, a := range socks { // sock accounts drain the repository's bucket with commands that are denied
			r.run(fmt.Sprintf("s%d", i), r.comment(a, r.approve()))
		}
		c := r.comment(r.alice, r.approve())
		r.run("d1", c)
		r.wantUnchanged("rate limited")
		if s := r.subject(c.ID); !s.Dirty() || s.Outstanding == "" {
			t.Fatalf("subject %+v, want the command still owed (dirty, outstanding)", s)
		}
		if n := r.drain(); n != 0 {
			t.Fatalf("a deferred command ran again before its token (%d)", n)
		}
		r.clock.Advance(2 * time.Minute)
		r.drain()
		if got := r.state(); got != "confirmed" {
			t.Fatalf("after the bucket refilled the ideator's command did not apply: %q", got)
		}
		if dead := r.deadLetters(); len(dead) != 0 {
			t.Fatalf("dead letters %v, want none", dead)
		}
	})
}

// Retries of one command (here after a role-lookup failure) do not spend another token: the decision ID is charged
// once. SEC-10.
func TestRouter_RetriesOfOneCommandAreChargedOnce_SEC10(t *testing.T) {
	t.Parallel()
	r := newRig(t, memOnly, func(o *rigOpts) {
		o.router.PerPrincipal = loop.Limit{Burst: 1, Every: time.Hour}
		o.cfg = loop.Config{BackoffBase: time.Second, BackoffMax: time.Second, MaxAttempts: 50}
	})
	r.seedRow()
	r.roles.setErr(errors.New("role backend unavailable"))
	r.run("d1", r.comment(r.alice, r.approve()))
	for range 3 {
		r.clock.Advance(2 * time.Second) // a retry, but nowhere near enough for the bucket to refill
		r.drain()
	}
	if got := r.roles.lookups(); got < 3 {
		t.Fatalf("%d role lookups: the command's own retries were rate limited", got)
	}
	r.roles.setErr(nil)
	r.clock.Advance(2 * time.Second)
	r.drain()
	if got := r.state(); got != "confirmed" {
		t.Fatalf("state = %q, want the command applied after its retries", got)
	}
}

// Role revoked between delivery and execution: the re-check at execution denies. SEC-10.
func TestRouter_RoleRevokedBetweenDeliveryAndExecutionIsDenied_SEC10(t *testing.T) {
	t.Parallel()
	r := newRig(t, memOnly, nil)
	r.seedRow()
	c := r.comment(r.alice, r.approve())
	r.deliver("d1", c)
	r.drainOne() // delivered, not yet executed
	delete(r.roles.ideators, r.alice.ID)
	r.drain()
	r.wantUnchanged("revoked role")
	if got := r.denialReasons(); !has(got, string(authz.ReasonNoRole)) {
		t.Fatalf("denial chain %v, want a no-role denial", got)
	}
}

// A choice verb goes through the real Authorize: the choice in the comment must equal the one the handler is about
// to execute. SEC-10.
func TestRouter_ChoiceMismatchIsDeniedByAuthorize_SEC10(t *testing.T) {
	t.Parallel()
	good, other := strings.Repeat("ab", 32), strings.Repeat("cd", 32)
	verb := loop.Verb{
		Name: "split", Operation: authz.OpDecideSplit, Choice: true,
		TargetChoice: func(store.Row) string { return good },
		Apply: func(_ context.Context, row store.Row, _ authz.Grant) (store.Row, error) {
			row.Payload = []byte(`{"state":"confirmed"}`)
			return row, nil
		},
	}
	r := newRig(t, memOnly, func(o *rigOpts) { o.verbs = []loop.Verb{verb} })
	r.seedRow()
	r.run("d1", r.comment(r.alice, "/lightsout split "+r.rev+" "+other))
	r.wantUnchanged("wrong choice")
	if got := r.denialReasons(); !has(got, string(authz.ReasonWrongChoice)) {
		t.Fatalf("denial chain %v, want wrong-choice", got)
	}
	r.run("d2", r.comment(r.alice, "/lightsout split "+r.rev+" "+good))
	if r.state() != "confirmed" {
		t.Fatalf("the matching choice did not apply: %q", r.state())
	}
}

// Scope never widens from a hint: an installation_repositories delivery names a new repository, which the install
// config does not serve, and a later delivery for that repository is still refused. SEC-10.
func TestEvents_HintDoesNotWidenScope_SEC10(t *testing.T) {
	t.Parallel()
	r := newRig(t, memOnly, nil)
	r.deliverHint("d1", forge.EventHint{
		Event: "installation_repositories", Action: "added", InstallationID: installation,
		Subject: forge.EventSubject{ID: installation, AddedRepositoryIDs: []string{"r-new"}},
	})
	r.drain()
	r.deliverHint("d2", forge.EventHint{
		Event: "issues", InstallationID: installation, RepositoryID: "r-new", Subject: forge.EventSubject{ID: "9", Number: "1"},
	})
	r.drain()
	if got := r.deadLetters()["delivery/fake/sha256-d2"]; got != loop.ReasonOutOfScope {
		t.Fatalf("dead letters %v, want the later delivery for r-new refused as out-of-scope", r.deadLetters())
	}
	if len(r.deadLetters()) != 1 {
		t.Fatalf("dead letters %v, want only d2", r.deadLetters())
	}
}

// Malformed, foreign and repository-less work is dead-lettered with fixed reason codes. SEC-1.
func TestEvents_DeadLetterReasonCodes_SEC1(t *testing.T) {
	t.Parallel()
	r := newRig(t, memOnly, nil)
	base := `"delivery_id":"d","hint":{"event":"issues","installation_id":"inst-1","repository_id":"` + string(r.repo) + `","subject":{"id":"5"}}`
	for key, tc := range map[string]struct{ payload, reason string }{
		"delivery/fake/sha256-v2":      {`{"v":2,"forge":"fake",` + base + `}`, loop.ReasonInvalid},
		"delivery/fake/sha256-foreign": {`{"v":1,"forge":"other",` + base + `}`, loop.ReasonWrongForge},
		"delivery/fake/sha256-extra":   {`{"v":1,"forge":"fake","extra":1,` + base + `}`, loop.ReasonInvalid},
		"delivery/fake/sha256-event": {`{"v":1,"forge":"fake","delivery_id":"d","hint":{"event":"made-up","installation_id":"inst-1","repository_id":"` +
			string(r.repo) + `","subject":{"id":"5"}}}`, loop.ReasonInvalid},
		"delivery/fake/sha256-norepo": {`{"v":1,"forge":"fake","delivery_id":"d","hint":{"event":"issue_comment","installation_id":"inst-1","subject":{"id":"5"}}}`, loop.ReasonInvalid},
		"delivery/fake/sha256-scope":  {`{"v":1,"forge":"fake","delivery_id":"d","hint":{"event":"issues","installation_id":"inst-1","repository_id":"nope","subject":{"id":"5"}}}`, loop.ReasonOutOfScope},
	} {
		enqueue(t, r.st, store.WorkItem{Key: key, Kind: "forge-event", Payload: []byte(tc.payload)})
	}
	r.drain()
	want := map[string]string{
		"delivery/fake/sha256-v2": loop.ReasonInvalid, "delivery/fake/sha256-foreign": loop.ReasonWrongForge,
		"delivery/fake/sha256-extra": loop.ReasonInvalid, "delivery/fake/sha256-event": loop.ReasonInvalid,
		"delivery/fake/sha256-norepo": loop.ReasonInvalid, "delivery/fake/sha256-scope": loop.ReasonOutOfScope,
	}
	got := r.deadLetters()
	for k, v := range want {
		if got[k] != v {
			t.Errorf("%s: dead-letter reason %q, want %q", k, got[k], v)
		}
	}
}

// A subject whose outstanding re-read is dead can't wedge: Repair allocates a fresh one. NFR-5.
func TestEvents_RepairReplacesADeadOutstandingReread_NFR5(t *testing.T) {
	t.Parallel()
	forEachStore(t, func(t *testing.T, mk storeMaker) {
		t.Helper()
		r := newRig(t, mk, nil)
		c := r.comment(r.alice, "hello")
		stale := "reread/fake/manual/1"
		if err := r.st.Tx(t.Context(), func(ctx context.Context, tx store.Txn) error {
			if _, err := tx.PutSubject(ctx, store.Subject{Key: r.key(c.ID), Wanted: 1, Allocated: 1, Outstanding: stale}, 0); err != nil {
				return err
			}
			return tx.Enqueue(ctx, store.WorkItem{Key: stale, Kind: "unrelated"})
		}); err != nil {
			t.Fatal(err)
		}
		ls, err := r.st.Lease(t.Context(), "operator", 5, time.Minute) // an operator parks it
		if err != nil || len(ls) != 1 {
			t.Fatalf("lease: %v %v", ls, err)
		}
		if err = r.st.Tx(t.Context(), func(ctx context.Context, tx store.Txn) error { return tx.DeadLetter(ctx, ls[0], "manual") }); err != nil {
			t.Fatal(err)
		}
		if n, err := r.events.Repair(t.Context()); err != nil || n != 1 {
			t.Fatalf("Repair = %d, %v, want the wedged subject repaired", n, err)
		}
		if s := r.subject(c.ID); s.Outstanding == stale || s.Allocated != 2 {
			t.Fatalf("subject %+v, want a fresh outstanding re-read", s)
		}
		r.drain()
		if s := r.subject(c.ID); s.Dirty() {
			t.Fatalf("subject %+v, want settled", s)
		}
	})
}

// failNthTx fails the nth transaction (1-based) with an error that is neither a conflict nor a retry.
type failNthTx struct {
	store.Store
	mu   sync.Mutex
	n    int
	seen int
}

func (f *failNthTx) Tx(ctx context.Context, fn func(context.Context, store.Txn) error) error {
	f.mu.Lock()
	f.seen++
	fail := f.seen == f.n
	f.mu.Unlock()
	if fail {
		return errors.New("injected store failure")
	}
	return f.Store.Tx(ctx, fn)
}

// One subject's repair failure is skipped; the pass goes on and the others are repaired. NFR-5.
func TestEvents_RepairSkipsAFailingSubjectAndContinues_NFR5(t *testing.T) {
	t.Parallel()
	r := newRig(t, memOnly, nil)
	for _, id := range []string{"a", "b", "c"} {
		if err := r.st.Tx(t.Context(), func(ctx context.Context, tx store.Txn) error {
			_, err := tx.PutSubject(ctx, store.Subject{Key: r.key(id), Wanted: 1}, 0)
			return err
		}); err != nil {
			t.Fatal(err)
		}
	}
	log, _ := newLogger()
	ev, err := loop.NewEvents(loop.EventsDeps{Store: &failNthTx{Store: r.st, n: 2}, Scope: r.scope, Reader: r.fg, Commands: r.router, Logger: log},
		loop.EventsConfig{Forge: forgeName, InstallationID: installation})
	if err != nil {
		t.Fatal(err)
	}
	n, err := ev.Repair(t.Context()) // Tx 1 is the scan; Tx 2 (subject "a") fails
	if err != nil || n != 2 {
		t.Fatalf("Repair = %d, %v, want 2 repaired and no error", n, err)
	}
	if s := r.subject("a"); s.Outstanding != "" {
		t.Fatalf("the failed subject was repaired: %+v", s)
	}
	if s := r.subject("c"); s.Outstanding == "" {
		t.Fatalf("subject c was not repaired after a's failure: %+v", s)
	}
}
