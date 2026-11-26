// Copyright 2026 The Lightsout Authors
// SPDX-License-Identifier: Apache-2.0

package halt_test

import (
	"context"
	"errors"
	"sync"
	"testing"
	"time"

	"github.com/jackc/pgx/v5"

	"github.com/elliott-davis/lightsout/internal/audit"
	"github.com/elliott-davis/lightsout/internal/authz"
	"github.com/elliott-davis/lightsout/internal/forge"
	"github.com/elliott-davis/lightsout/internal/loop"
	"github.com/elliott-davis/lightsout/internal/store"
)

func TestHalt_EndToEndThroughLoop(t *testing.T) { // SEC-6
	t.Parallel()
	r := newRig(t, memStore, func(o *rigOpts) { o.rereads = true })
	issueHint := forge.EventHint{
		Event: "issues", Action: "edited", InstallationID: hintInstall, RepositoryID: string(r.appRepo),
		Subject: forge.EventSubject{ID: "9", Number: "5"},
	}
	// A halt comment flows through events, the router and the halt service.
	r.command(r.adminA, "halt", r.mustRevision(0))
	r.wantState(true, 1)
	// A re-read is deferred while halted: nothing is read and no attempt is counted.
	r.deliverHint("issue-edit", issueHint)
	for range 3 * 4 { // three times the loop's MaxAttempts
		r.drain()
		r.clock.Advance(time.Minute)
	}
	if got := r.reread.numbers(); len(got) != 0 {
		t.Fatalf("RereadIssue ran %v while halted", got)
	}
	ls, err := r.st.Lease(t.Context(), "probe", 100, time.Minute)
	if err != nil {
		t.Fatal(err)
	}
	if len(ls) != 1 {
		t.Fatalf("%d items ready, want the one deferred re-read", len(ls))
	}
	if ls[0].Attempts != 0 {
		t.Errorf("the deferred re-read has %d attempts, want 0", ls[0].Attempts)
	}
	r.clock.Advance(2 * time.Minute) // the probe's lease lapses
	// A resume is a control verb: it runs while halted.
	r.command(r.adminB, "resume", r.mustRevision(1))
	r.wantState(false, 2)
	// The re-read now runs.
	r.clock.Advance(time.Minute)
	r.drain()
	if got := r.reread.numbers(); len(got) != 1 || got[0] != 5 {
		t.Fatalf("RereadIssue calls after the resume = %v, want [5]", got)
	}
	var sub store.Subject
	if err := r.st.Tx(t.Context(), func(ctx context.Context, tx store.Txn) error {
		var err error
		sub, err = tx.GetSubject(ctx, loop.IssueSubject("fake", r.appRepo, 5))
		return err
	}); err != nil {
		t.Fatal(err)
	}
	if sub.Dirty() || sub.Outstanding != "" {
		t.Errorf("the issue subject is not settled after the resume: %+v", sub)
	}
}

var _ loop.IssueRereader = (*rereader)(nil)

func pgRig(t *testing.T) *rig {
	t.Helper()
	base := needPG(t)
	return pgRigWith(t, base)
}

// pgRigWith is pgRig on the PostgreSQL server at base, with the rig options mod.
func pgRigWith(t *testing.T, base string, mod ...func(*rigOpts)) *rig {
	t.Helper()
	var dbURL string
	r := newRig(t, func(t *testing.T, clock func() time.Time) store.Store {
		t.Helper()
		var st store.Store
		st, dbURL = openPG(t, base, clock)
		return st
	}, mod...)
	r.pgURL = dbURL
	return r
}

// waitForLockWait polls the rig's database from a connection of its own until a backend is waiting for a lock. It is
// the positive signal that a transaction is blocked, so a test need not wait out a clock to see that nothing happened.
func (r *rig) waitForLockWait() {
	r.t.Helper()
	conn, err := pgx.Connect(r.t.Context(), r.pgURL)
	if err != nil {
		r.t.Fatalf("connect to the rig's database: %v", err)
	}
	defer func() { _ = conn.Close(context.WithoutCancel(r.t.Context())) }()
	deadline := time.Now().Add(10 * time.Second)
	for {
		var n int
		err := conn.QueryRow(r.t.Context(), "SELECT count(*) FROM pg_stat_activity WHERE wait_event_type = 'Lock' AND datname = current_database()").Scan(&n)
		if err != nil {
			r.t.Fatalf("query pg_stat_activity: %v", err)
		}
		if n > 0 {
			return
		}
		if time.Now().After(deadline) {
			r.t.Fatal("no backend ever waited for a lock")
		}
		time.Sleep(10 * time.Millisecond)
	}
}

// A fenced transaction that read "running" keeps the halt row share-locked, so a halt waits for it to finish: once the
// halt commits, no such transaction is still open (SEC-6).
func TestHalt_FencedTransactionIsABarrier_PG(t *testing.T) { // SEC-6
	t.Parallel()
	r := pgRig(t)
	var (
		mu     sync.Mutex
		events []string
	)
	note := func(e string) {
		mu.Lock()
		defer mu.Unlock()
		events = append(events, e)
	}
	read, release := make(chan struct{}), make(chan struct{})
	var releaseOnce sync.Once
	releaseFenced := func() { releaseOnce.Do(func() { close(release) }) }
	t.Cleanup(releaseFenced) // a failed assertion must not leave the transaction open
	fencedDone := make(chan error, 1)
	go func() {
		fencedDone <- r.st.Tx(t.Context(), func(ctx context.Context, tx store.Txn) error {
			halted, err := r.gate.Halted(ctx, tx)
			if err != nil || halted {
				close(read)
				return err
			}
			close(read)
			<-release
			note("fenced-body-end") // the last thing before the commit
			return nil
		})
	}()
	select {
	case <-read:
	case <-time.After(10 * time.Second):
		t.Fatal("the fenced transaction never read the state")
	}
	// The halt command: posted, delivered and stepped on another connection.
	c := r.sayOnControl(r.adminA, "/lightsout halt "+r.mustRevision(0))
	r.deliver("barrier", c)
	stepDone := make(chan error, 1)
	go func() { // the delivery and the command are two work items: step until nothing is left
		var err error
		for n := 1; n > 0 && err == nil; {
			n, err = r.lp.Step(t.Context())
		}
		note("halt-returned")
		stepDone <- err
	}()
	r.waitForLockWait() // the halt is blocked on the fenced transaction's share lock
	select {
	case err := <-stepDone:
		t.Fatalf("the halt finished (%v) while a fenced transaction that read running was open", err)
	default:
	}
	r.wantState(false, 0)
	releaseFenced()
	if err := <-fencedDone; err != nil {
		t.Fatalf("fenced transaction: %v", err)
	}
	select {
	case err := <-stepDone:
		if err != nil {
			t.Fatalf("halt step: %v", err)
		}
	case <-time.After(10 * time.Second):
		t.Fatal("the halt never finished after the fenced transaction committed")
	}
	r.wantState(true, 1)
	mu.Lock()
	got := append([]string(nil), events...)
	mu.Unlock()
	if len(got) != 2 || got[0] != "fenced-body-end" || got[1] != "halt-returned" {
		t.Fatalf("events = %v, want the fenced transaction to finish before the halt returned", got)
	}
	// A fenced transaction that starts after the halt committed sees it.
	err := r.st.Tx(t.Context(), func(ctx context.Context, tx store.Txn) error {
		halted, herr := r.gate.Halted(ctx, tx)
		if herr == nil && !halted {
			t.Error("a fenced transaction after the halt read running")
		}
		return herr
	})
	if err != nil {
		t.Fatal(err)
	}
}

// The other order: a transaction that holds the row for update (as a transition does first) makes a fenced read wait
// for its commit.
func TestHalt_FencedReadWaitsForTransitionLock_PG(t *testing.T) { // SEC-6
	t.Parallel()
	r := pgRig(t)
	held, release := make(chan struct{}), make(chan struct{})
	var releaseOnce sync.Once
	releaseHolder := func() { releaseOnce.Do(func() { close(release) }) }
	t.Cleanup(releaseHolder)
	holder := make(chan error, 1)
	go func() {
		holder <- r.st.Tx(t.Context(), func(ctx context.Context, tx store.Txn) error {
			if _, err := tx.GetForUpdate(ctx, store.KindHalt, installID); err != nil {
				return err
			}
			close(held)
			<-release
			return nil
		})
	}()
	select {
	case <-held:
	case <-time.After(10 * time.Second):
		t.Fatal("the holder never took the row")
	}
	type result struct {
		halted bool
		err    error
	}
	got := make(chan result, 1)
	go func() {
		var res result
		res.err = r.st.Tx(t.Context(), func(ctx context.Context, tx store.Txn) error {
			var err error
			res.halted, err = r.gate.Halted(ctx, tx)
			return err
		})
		got <- res
	}()
	r.waitForLockWait() // the fenced read is blocked on the holder's lock
	select {
	case res := <-got:
		t.Fatalf("a fenced read returned (%+v) while a transition held the row", res)
	default:
	}
	releaseHolder()
	if err := <-holder; err != nil {
		t.Fatal(err)
	}
	select {
	case res := <-got:
		if res.err != nil || res.halted {
			t.Fatalf("fenced read after the holder committed = %+v, want running", res)
		}
	case <-time.After(10 * time.Second):
		t.Fatal("the fenced read never returned")
	}
}

// blockingBackend is a denial-chain backend whose appends block while armed.
type blockingBackend struct {
	audit.Backend
	mu      sync.Mutex
	entered chan struct{}
	release chan struct{}
}

// arm makes the next append block until release is closed, and signals entered when it does.
func (b *blockingBackend) arm() (entered <-chan struct{}, release func()) {
	b.mu.Lock()
	defer b.mu.Unlock()
	e, rel := make(chan struct{}, 8), make(chan struct{})
	b.entered, b.release = e, rel
	var once sync.Once
	return e, func() { once.Do(func() { close(rel) }) }
}

func (b *blockingBackend) AppendNext(ctx context.Context, seal audit.SealFunc) (audit.Entry, error) {
	b.mu.Lock()
	e, rel := b.entered, b.release
	b.mu.Unlock()
	if e != nil {
		e <- struct{}{}
		select {
		case <-rel:
		case <-ctx.Done():
			return audit.Entry{}, ctx.Err()
		}
	}
	return b.Backend.AppendNext(ctx, seal)
}

// A command that will be denied must not hold the halt row's lock while its denial is written: the denial append
// is synchronous, and every fenced transaction waits for that lock (SEC-6, SEC-11).
func TestHalt_DeniedCommandDoesNotLockHaltRow_PG(t *testing.T) { // SEC-6 SEC-11
	t.Parallel()
	base := needPG(t)
	bb := &blockingBackend{}
	r := pgRigWith(t, base, func(o *rigOpts) {
		o.denialWrap = func(inner audit.Backend) audit.Backend {
			bb.Backend = inner
			return bb
		}
	})
	r0 := r.mustRevision(0)
	cases := []struct {
		name   string
		author forge.Actor
		onCtl  bool
		reason authz.Reason
	}{
		{"non-admin on the control issue", r.nobody, true, authz.ReasonNoRole},
		{"admin off the control issue", r.adminA, false, authz.ReasonWrongPlace},
	}
	for _, tt := range cases {
		before := len(r.denials())
		entered, release := bb.arm()
		t.Cleanup(release) // a failed assertion must not leave the append blocked
		var c forge.Comment
		if tt.onCtl {
			c = r.sayOnControl(tt.author, "/lightsout halt "+r0)
		} else {
			c = r.say(tt.author, r.appRepo, r.app.Number, "/lightsout halt "+r0)
		}
		r.deliver("blocked-"+c.ID, c)
		stepDone := make(chan struct{})
		go func() {
			defer close(stepDone)
			for n := 1; n > 0; {
				var err error
				if n, err = r.lp.Step(t.Context()); err != nil {
					t.Errorf("step: %v", err)
					return
				}
			}
		}()
		select {
		case <-entered:
		case <-time.After(10 * time.Second):
			t.Fatalf("%s: the denial was never appended", tt.name)
		}
		// The auditor is blocked now, and has not been released: a fenced transaction must still complete.
		fenced := make(chan error, 1)
		go func() {
			fenced <- r.st.Tx(t.Context(), func(ctx context.Context, tx store.Txn) error {
				halted, err := r.gate.Halted(ctx, tx)
				if err == nil && halted {
					err = errors.New("the installation reads halted")
				}
				return err
			})
		}()
		select {
		case err := <-fenced:
			if err != nil {
				t.Fatalf("%s: fenced transaction: %v", tt.name, err)
			}
		case <-time.After(10 * time.Second):
			t.Fatalf("%s: a fenced transaction waited on a command that is only being denied", tt.name)
		}
		release()
		select {
		case <-stepDone:
		case <-time.After(10 * time.Second):
			t.Fatalf("%s: the loop never finished after the auditor was released", tt.name)
		}
		r.wantDenial(before, c, tt.reason)
		r.wantState(false, 0)
	}
	if n := len(r.grants()); n != 0 {
		t.Fatalf("%d grants for denied commands", n)
	}
}
