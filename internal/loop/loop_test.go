// Copyright 2026 The Lightsout Authors
// SPDX-License-Identifier: Apache-2.0

package loop_test

import (
	"context"
	"encoding/json"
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
	"github.com/elliott-davis/lightsout/internal/store/memstore"
	"github.com/elliott-davis/lightsout/internal/store/storetest"
)

// bare builds a loop around one handler kind "t", for tests of the loop mechanics alone.
type bare struct {
	t     *testing.T
	clock *storetest.Clock
	st    store.Store
	lp    *loop.Loop
	jit   *jitter
	sleep *sleeper
	logs  *logBuf
}

func newBare(t *testing.T, mk storeMaker, cfg loop.Config, h loop.Handler) *bare {
	t.Helper()
	b := &bare{t: t, clock: storetest.NewClock(), jit: &jitter{}, sleep: newSleeper()}
	b.st = mk(t, b.clock.Now)
	log, buf := newLogger()
	b.logs = buf
	if cfg.Owner == "" {
		cfg.Owner = "w1"
	}
	lp, err := loop.New(loop.Deps{
		Store: b.st, Now: utc(b.clock), Sleep: b.sleep.Sleep, Jitter: b.jit.Next, Logger: log,
		Handlers: map[string]loop.Handler{"t": h},
	}, cfg)
	if err != nil {
		t.Fatal(err)
	}
	b.lp = lp
	return b
}

func (b *bare) step() int {
	b.t.Helper()
	n, err := b.lp.Step(b.t.Context())
	if err != nil {
		b.t.Fatal(err)
	}
	return n
}

func memOnly(t *testing.T, clock func() time.Time) store.Store {
	t.Helper()
	st, err := memstore.New(clock)
	if err != nil {
		t.Fatal(err)
	}
	return st
}

func item(key string) store.WorkItem {
	return store.WorkItem{Key: key, Kind: "t", Payload: json.RawMessage(`{}`)}
}

// failing is a handler that always returns err, counting its runs and recording dead-letter reasons.
type failing struct {
	mu     sync.Mutex
	err    error
	runs   int
	reason string
}

func (f *failing) handler() loop.Handler {
	return loop.Handler{
		Handle: func(context.Context, store.WorkItem) (loop.Outcome, error) {
			f.mu.Lock()
			defer f.mu.Unlock()
			f.runs++
			return loop.Outcome{}, f.err
		},
		Dead: func(_ context.Context, _ store.Txn, _ store.WorkItem, reason string, _ error) error {
			f.mu.Lock()
			defer f.mu.Unlock()
			f.reason = reason
			return nil
		},
	}
}

func (f *failing) snapshot() (int, string) {
	f.mu.Lock()
	defer f.mu.Unlock()
	return f.runs, f.reason
}

func TestDispositions_RateLimitHonorsRetryAfter_NFR5(t *testing.T) {
	t.Parallel()
	f := &failing{err: fmt.Errorf("list: %w", &forge.RateLimitError{RetryAfter: 90 * time.Second})}
	b := newBare(t, memOnly, loop.Config{}, f.handler())
	enqueue(t, b.st, item("k1"))
	if n := b.step(); n != 1 {
		t.Fatalf("first step ran %d items, want 1", n)
	}
	for _, d := range []time.Duration{89 * time.Second, time.Second} {
		if n := b.step(); n != 0 {
			t.Fatalf("an item rate limited for 90s ran again early (%d)", n)
		}
		b.clock.Advance(d)
	}
	if n := b.step(); n != 1 {
		t.Fatalf("after RetryAfter the item ran %d times, want 1", n)
	}
	if runs, _ := f.snapshot(); runs != 2 {
		t.Fatalf("runs = %d, want 2", runs)
	}
}

func TestDispositions_RateLimitIsCapped_NFR5(t *testing.T) {
	t.Parallel()
	f := &failing{err: &forge.RateLimitError{RetryAfter: 100 * time.Hour}}
	b := newBare(t, memOnly, loop.Config{MaxRetryAfter: time.Hour}, f.handler())
	enqueue(t, b.st, item("k1"))
	b.step()
	b.clock.Advance(time.Hour)
	if n := b.step(); n != 1 {
		t.Fatalf("a retry-after beyond the cap was not capped (ran %d)", n)
	}
}

func TestDispositions_IncompleteBacksOffWithJitter_NFR5(t *testing.T) {
	t.Parallel()
	// base 1s, max 3s, jitter 0.5: the delay is 3/4 of the capped exponential step.
	for attempts, want := range []time.Duration{750 * time.Millisecond, 1500 * time.Millisecond, 2250 * time.Millisecond, 2250 * time.Millisecond} {
		t.Run(fmt.Sprintf("attempt_%d", attempts), func(t *testing.T) {
			t.Parallel()
			f := &failing{err: fmt.Errorf("list comments: %w", forge.ErrIncomplete)}
			b := newBare(t, memOnly, loop.Config{BackoffBase: time.Second, BackoffMax: 3 * time.Second, MaxAttempts: 100}, f.handler())
			b.jit.set(0.5)
			enqueue(t, b.st, item("k1"))
			for range attempts {
				b.step()
				b.clock.Advance(time.Hour)
			}
			b.step() // the failure under test
			b.clock.Advance(want - time.Microsecond)
			if n := b.step(); n != 0 {
				t.Fatalf("ran %d before the %s backoff elapsed", n, want)
			}
			b.clock.Advance(time.Microsecond)
			if n := b.step(); n != 1 {
				t.Fatalf("ran %d at the %s backoff, want 1", n, want)
			}
		})
	}
}

func TestDispositions_JitterSpreadsRetries_NFR5(t *testing.T) {
	t.Parallel()
	// The delay lies in [d/2, d]: jitter 0 gives half, a draw just under 1 gives (almost) all of it.
	for _, tc := range []struct {
		jitter float64
		want   time.Duration
	}{{0, 500 * time.Millisecond}, {1, time.Second}} {
		f := &failing{err: forge.ErrIncomplete}
		b := newBare(t, memOnly, loop.Config{BackoffBase: time.Second}, f.handler())
		b.jit.set(tc.jitter)
		enqueue(t, b.st, item("k1"))
		b.step()
		b.clock.Advance(tc.want - 2*time.Microsecond)
		if n := b.step(); n != 0 {
			t.Fatalf("jitter %v: ran too early", tc.jitter)
		}
		b.clock.Advance(2 * time.Microsecond)
		if n := b.step(); n != 1 {
			t.Fatalf("jitter %v: not ready at %s", tc.jitter, tc.want)
		}
	}
}

// classes maps typed errors to what the loop must do. retry means rescheduled, dead means dead-lettered with the
// reason. NFR-5.
func TestDispositions_ErrorTypes_NFR5(t *testing.T) {
	t.Parallel()
	errDown := errors.New("role source down: secret-internal-text")
	for name, tc := range map[string]struct {
		err    error
		retry  bool
		reason string
	}{
		"retry request":         {err: &loop.RetryError{After: time.Second, Err: errDown}, retry: true},
		"incomplete":            {err: forge.ErrIncomplete, retry: true},
		"store retry":           {err: fmt.Errorf("apply: %w", store.ErrRetry), retry: true},
		"cas conflict":          {err: fmt.Errorf("put: %w", store.ErrConflict), retry: true},
		"deadline":              {err: context.DeadlineExceeded, retry: true},
		"untyped error":         {err: errDown, retry: true},
		"permanent":             {err: loop.Permanent("bad-thing", errDown), reason: "bad-thing"},
		"store invalid":         {err: fmt.Errorf("put: %w", store.ErrInvalid), reason: loop.ReasonInvalid},
		"duplicate work key":    {err: store.ErrDuplicateWork, reason: loop.ReasonDuplicate},
		"refused, no fallback":  {err: fmt.Errorf("%w: refused", loop.ErrRefused), reason: loop.ReasonRefused},
		"real denial":           {err: &authz.DeniedError{Reason: authz.ReasonNoRole}, reason: loop.ReasonDenied},
		"wrapped real denial":   {err: fmt.Errorf("authorize: %w", &authz.DeniedError{Reason: authz.ReasonStale}), reason: loop.ReasonDenied},
		"role lookup failed":    {err: errors.Join(&authz.DeniedError{Reason: authz.ReasonRoleError}, fmt.Errorf("check role: %w", errDown)), retry: true},
		"role error, bare":      {err: &authz.DeniedError{Reason: authz.ReasonRoleError}, retry: true},
		"denial not audited":    {err: errors.Join(&authz.DeniedError{Reason: authz.ReasonNoRole}, fmt.Errorf("audit denial: %w", errDown)), retry: true},
		"wrapped denial + both": {err: fmt.Errorf("authorize: %w", errors.Join(&authz.DeniedError{Reason: authz.ReasonEdited}, errDown)), retry: true},
	} {
		t.Run(name, func(t *testing.T) {
			t.Parallel()
			f := &failing{err: tc.err}
			b := newBare(t, memOnly, loop.Config{BackoffBase: time.Second, BackoffMax: time.Second}, f.handler())
			b.jit.set(0.999)
			enqueue(t, b.st, item("k1"))
			b.step()
			runs, reason := f.snapshot()
			b.clock.Advance(2 * time.Second) // past any backoff
			again := b.step()
			if tc.retry {
				if reason != "" || again != 1 {
					t.Fatalf("want a retry: dead reason %q, ran again %d", reason, again)
				}
				return
			}
			if reason != tc.reason || again != 0 || runs != 1 {
				t.Fatalf("want dead letter %q: got reason %q, ran again %d, runs %d", tc.reason, reason, again, runs)
			}
			if strings.Contains(reason, "secret-internal-text") {
				t.Fatalf("dead-letter reason carries error text: %q", reason)
			}
		})
	}
}

func TestDispositions_MaxAttemptsDeadLettersWithFixedReason_NFR5(t *testing.T) {
	t.Parallel()
	f := &failing{err: fmt.Errorf("network: %w: secret-token-123", store.ErrRetry)}
	b := newBare(t, memOnly, loop.Config{MaxAttempts: 3, BackoffBase: time.Second, BackoffMax: time.Second}, f.handler())
	enqueue(t, b.st, item("k1"))
	for range 5 {
		b.step()
		b.clock.Advance(time.Hour)
	}
	runs, reason := f.snapshot()
	if runs != 3 || reason != loop.ReasonMaxAttempts {
		t.Fatalf("runs = %d, reason = %q, want 3 runs then %q", runs, reason, loop.ReasonMaxAttempts)
	}
	for line := range strings.SplitSeq(b.logs.String(), "\n") { // the debug detail line is allowed to carry it
		if !strings.Contains(line, "level=DEBUG") && strings.Contains(line, "secret-token-123") {
			t.Fatalf("log carries the error text above debug: %s", line)
		}
	}
}

func TestHandlerPanic_DeadLettersNotCrashLoop_NFR5(t *testing.T) {
	t.Parallel()
	var reason string
	b := newBare(t, memOnly, loop.Config{}, loop.Handler{
		Handle: func(context.Context, store.WorkItem) (loop.Outcome, error) { panic("poison") },
		Dead: func(_ context.Context, _ store.Txn, _ store.WorkItem, r string, _ error) error {
			reason = r
			return nil
		},
	})
	enqueue(t, b.st, item("k1"))
	b.step()
	if reason != loop.ReasonPanic {
		t.Fatalf("reason = %q, want %q", reason, loop.ReasonPanic)
	}
}

func TestOutcome_ZeroValueFailsClosed_NFR5(t *testing.T) {
	t.Parallel()
	var reason string
	b := newBare(t, memOnly, loop.Config{}, loop.Handler{
		Handle: func(context.Context, store.WorkItem) (loop.Outcome, error) { return loop.Outcome{}, nil },
		Dead: func(_ context.Context, _ store.Txn, _ store.WorkItem, r string, _ error) error {
			reason = r
			return nil
		},
	})
	enqueue(t, b.st, item("k1"))
	b.step()
	if reason != loop.ReasonNoOutcome {
		t.Fatalf("a handler that decided nothing: reason = %q, want %q", reason, loop.ReasonNoOutcome)
	}
}

func TestApply_ChangeAndCompletionAreOneTransaction_NFR5(t *testing.T) {
	t.Parallel()
	forEachStore(t, func(t *testing.T, mk storeMaker) {
		t.Helper()
		var fail bool
		b := newBare(t, mk, loop.Config{BackoffBase: time.Second, BackoffMax: time.Second}, loop.Handler{
			Handle: func(context.Context, store.WorkItem) (loop.Outcome, error) {
				return loop.Apply(func(ctx context.Context, tx store.Txn) error {
					if _, err := tx.Put(ctx, storetest.NewRow("i1"), 0, ""); err != nil {
						return err
					}
					if fail {
						return fmt.Errorf("after the write: %w", store.ErrRetry)
					}
					return nil
				}), nil
			},
		})
		get := func() error {
			return b.st.Tx(t.Context(), func(ctx context.Context, tx store.Txn) error {
				_, err := tx.Get(ctx, store.KindIssue, "i1")
				return err
			})
		}
		fail = true
		enqueue(t, b.st, item("k1"))
		b.step()
		if err := get(); !errors.Is(err, store.ErrNotFound) {
			t.Fatalf("a failed apply left its write behind: %v", err)
		}
		fail = false
		b.clock.Advance(time.Hour)
		if n := b.step(); n != 1 {
			t.Fatalf("retry ran %d", n)
		}
		if err := get(); err != nil {
			t.Fatalf("successful apply: %v", err)
		}
		b.clock.Advance(time.Hour)
		if n := b.step(); n != 0 {
			t.Fatalf("a completed item ran again (%d)", n)
		}
	})
}

// A holder whose lease lapses between its write and its completion is fenced out: the write rolls back, and the
// item's takeover produces exactly one effect. NFR-5, SEC-10.
func TestFencing_LapsedLeaseRollsBackAndTakeoverHasOneEffect_NFR5(t *testing.T) {
	t.Parallel()
	forEachStore(t, func(t *testing.T, mk storeMaker) {
		t.Helper()
		var b *bare
		var mu sync.Mutex
		runs := 0
		b = newBare(t, mk, loop.Config{LeaseTTL: time.Minute}, loop.Handler{
			Handle: func(context.Context, store.WorkItem) (loop.Outcome, error) {
				mu.Lock()
				runs++
				first := runs == 1
				mu.Unlock()
				return loop.Apply(func(ctx context.Context, tx store.Txn) error {
					// Count the effect through the store, so a rollback undoes it.
					row, err := tx.Get(ctx, store.KindIssue, "i1")
					switch {
					case errors.Is(err, store.ErrNotFound):
						_, err = tx.Put(ctx, storetest.NewRow("i1"), 0, "")
					case err == nil:
						row.Payload = json.RawMessage(`{"state":"twice"}`)
						_, err = tx.Put(ctx, row, row.Version, "")
					}
					if err != nil {
						return err
					}
					if first {
						b.clock.Advance(2 * time.Minute) // the lease lapses before Complete
					}
					return nil
				}), nil
			},
		})
		enqueue(t, b.st, item("k1"))
		b.step()
		err := b.st.Tx(t.Context(), func(ctx context.Context, tx store.Txn) error {
			_, err := tx.Get(ctx, store.KindIssue, "i1")
			return err
		})
		if !errors.Is(err, store.ErrNotFound) {
			t.Fatalf("the fenced holder's write survived: %v", err)
		}
		if n := b.step(); n != 1 { // the takeover
			t.Fatalf("takeover ran %d", n)
		}
		var row store.Row
		if err = b.st.Tx(t.Context(), func(ctx context.Context, tx store.Txn) error {
			var gerr error
			row, gerr = tx.Get(ctx, store.KindIssue, "i1")
			return gerr
		}); err != nil || row.Version != 1 {
			t.Fatalf("after the takeover: row %+v err %v, want exactly one write (version 1)", row, err)
		}
		if n := b.step(); n != 0 {
			t.Fatalf("a completed item ran again (%d)", n)
		}
	})
}

func TestHandlerContext_EndsBeforeLeaseExpires_NFR5(t *testing.T) {
	t.Parallel()
	var left time.Duration
	b := newBare(t, memOnly, loop.Config{LeaseTTL: time.Minute, Reserve: 10 * time.Second}, loop.Handler{
		Handle: func(ctx context.Context, _ store.WorkItem) (loop.Outcome, error) {
			dl, ok := ctx.Deadline()
			if !ok {
				return loop.Outcome{}, errors.New("no deadline")
			}
			left = time.Until(dl)
			return loop.NoOp(), nil
		},
	})
	enqueue(t, b.st, item("k1"))
	b.step()
	if left < 49*time.Second || left > 50*time.Second {
		t.Fatalf("handler deadline in %s, want about 50s (lease 60s minus a 10s reserve)", left)
	}
}

// recordingStore records the size of each lease request.
type recordingStore struct {
	store.Store
	mu   sync.Mutex
	asks []int
}

func (r *recordingStore) Lease(ctx context.Context, owner string, n int, ttl time.Duration) ([]store.Lease, error) {
	r.mu.Lock()
	r.asks = append(r.asks, n)
	r.mu.Unlock()
	return r.Store.Lease(ctx, owner, n, ttl)
}

func (r *recordingStore) sizes() []int {
	r.mu.Lock()
	defer r.mu.Unlock()
	return append([]int(nil), r.asks...)
}

// Run leases only what can start now, shuts down on cancel and drains in-flight work first. NFR-5.
func TestRun_LeasesOnlyIdleWorkersAndDrainsOnCancel_NFR5(t *testing.T) {
	t.Parallel()
	clock := storetest.NewClock()
	rs := &recordingStore{Store: memOnly(t, clock.Now)}
	for i := range 6 {
		enqueue(t, rs, item(fmt.Sprintf("k%d", i)))
	}
	started := make(chan string, 6)
	release := make(chan struct{})
	log, _ := newLogger()
	sl := newSleeper()
	lp, err := loop.New(loop.Deps{
		Store: rs, Now: utc(clock), Sleep: sl.Sleep, Jitter: func() float64 { return 0 }, Logger: log,
		Handlers: map[string]loop.Handler{"t": {Handle: func(_ context.Context, it store.WorkItem) (loop.Outcome, error) {
			started <- it.Key
			<-release
			return loop.NoOp(), nil
		}}},
	}, loop.Config{Owner: "w", Workers: 2, LeaseBatch: 5})
	if err != nil {
		t.Fatal(err)
	}
	ctx, cancel := context.WithCancel(t.Context())
	runErr := make(chan error, 1)
	go func() { runErr <- lp.Run(ctx) }()
	inflight := []string{<-started, <-started} // both workers are busy
	for _, n := range rs.sizes() {
		if n > 2 {
			t.Fatalf("leased %d items for 2 workers; sizes %v", n, rs.sizes())
		}
	}
	cancel()
	select {
	case rerr := <-runErr:
		t.Fatalf("Run returned %v while two items were in flight", rerr)
	default:
	}
	close(release) // let the in-flight items finish
	if rerr := <-runErr; rerr != nil {
		t.Fatalf("Run = %v, want nil on a clean stop", rerr)
	}
	// Drained means written: past every lease, the two in-flight items are completed in the store and the rest are
	// still pending.
	clock.Advance(time.Hour)
	ls, err := rs.Store.Lease(t.Context(), "after", 10, time.Minute)
	if err != nil {
		t.Fatal(err)
	}
	for _, l := range ls {
		if l.Key == inflight[0] || l.Key == inflight[1] {
			t.Fatalf("in-flight item %s was not completed before Run returned", l.Key)
		}
	}
	if len(ls) != 4 {
		t.Fatalf("%d items left pending, want the 4 that never started", len(ls))
	}
}

func TestRun_TasksRunOnTheInjectedSleeper_NFR5(t *testing.T) {
	t.Parallel()
	clock := storetest.NewClock()
	log, _ := newLogger()
	sl := newSleeper()
	ran := make(chan int, 10)
	var mu sync.Mutex
	n := 0
	lp, err := loop.New(loop.Deps{
		Store: memOnly(t, clock.Now), Now: utc(clock), Sleep: sl.Sleep, Jitter: func() float64 { return 0 }, Logger: log,
		Tasks: []loop.Task{{Name: "tick", Every: 30 * time.Second, Run: func(context.Context) error {
			mu.Lock()
			n++
			c := n
			mu.Unlock()
			ran <- c
			if c == 2 {
				return errors.New("task failure is logged and the task continues")
			}
			return nil
		}}},
	}, loop.Config{Owner: "w"})
	if err != nil {
		t.Fatal(err)
	}
	ctx, cancel := context.WithCancel(t.Context())
	runErr := make(chan error, 1)
	go func() { runErr <- lp.Run(ctx) }()
	for want := 1; want <= 3; want++ {
		for got := 0; got != want; {
			select {
			case got = <-ran:
			case <-sl.asked: // a sleeper is waiting (the dispatcher or the task): wake them all once
				select {
				case sl.wake <- struct{}{}:
				default:
				}
			}
		}
	}
	cancel()
	if err := <-runErr; err != nil {
		t.Fatal(err)
	}
	sl.mu.Lock()
	defer sl.mu.Unlock()
	found := false
	for _, d := range sl.calls {
		found = found || d == 30*time.Second
	}
	if !found {
		t.Fatalf("the task never slept 30s on the injected sleeper: %v", sl.calls)
	}
}

func TestNew_RejectsBadWiring_NFR5(t *testing.T) {
	t.Parallel()
	clock := storetest.NewClock()
	log, _ := newLogger()
	ok := loop.Deps{Store: memOnly(t, clock.Now), Now: clock.Now, Sleep: newSleeper().Sleep, Jitter: func() float64 { return 0 }, Logger: log}
	if _, err := loop.New(ok, loop.Config{Owner: "w"}); err != nil {
		t.Fatal(err)
	}
	for name, mod := range map[string]func(*loop.Deps){
		"no store":  func(d *loop.Deps) { d.Store = nil },
		"no clock":  func(d *loop.Deps) { d.Now = nil },
		"no sleep":  func(d *loop.Deps) { d.Sleep = nil },
		"no jitter": func(d *loop.Deps) { d.Jitter = nil },
		"no logger": func(d *loop.Deps) { d.Logger = nil },
	} {
		d := ok
		mod(&d)
		if _, err := loop.New(d, loop.Config{Owner: "w"}); err == nil {
			t.Errorf("%s: want an error", name)
		}
	}
	for name, cfg := range map[string]loop.Config{
		"no owner":        {},
		"negative":        {Owner: "w", Workers: -1},
		"reserve too big": {Owner: "w", LeaseTTL: time.Second, Reserve: time.Second},
	} {
		if _, err := loop.New(ok, cfg); err == nil {
			t.Errorf("%s: want an error", name)
		}
	}
}
