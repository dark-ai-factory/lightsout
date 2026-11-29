// Copyright 2026 The Lightsout Authors
// SPDX-License-Identifier: Apache-2.0

package quota

import (
	"context"
	"errors"
	"fmt"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/elliott-davis/lightsout/internal/forge"
	"github.com/elliott-davis/lightsout/internal/store"
)

// fakePusher is a BranchPusher that records calls, returns a scripted error and can block.
type fakePusher struct {
	mu    sync.Mutex
	calls int
	err   error
	// gate, if set, is received from before Push returns, and entered is signalled first.
	gate    chan struct{}
	entered chan struct{}
}

func (f *fakePusher) Push(ctx context.Context, _ string, _ forge.Change) (string, error) {
	f.mu.Lock()
	f.calls++
	err := f.err
	f.mu.Unlock()
	if f.entered != nil {
		f.entered <- struct{}{}
	}
	if f.gate != nil {
		select {
		case <-f.gate:
		case <-ctx.Done():
			return "", ctx.Err()
		}
	}
	if err != nil {
		return "", err
	}
	return "deadbeef", nil
}

func (f *fakePusher) count() int {
	f.mu.Lock()
	defer f.mu.Unlock()
	return f.calls
}

func (f *fakePusher) setErr(err error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.err = err
}

func newPusher(t *testing.T, q *Quota, inner forge.BranchPusher, run CIRun) *CIPusher {
	t.Helper()
	p, err := NewCIPusher(q, inner, run, time.Second)
	if err != nil {
		t.Fatal(err)
	}
	return p
}

func push(p *CIPusher) error {
	_, err := p.Push(context.Background(), "parent", forge.Change{Message: "m"})
	return err
}

func TestNewCIPusher_Validates(t *testing.T) { // COST-3
	t.Parallel()
	r := newRig(t, memStore, Config{})
	if _, err := NewCIPusher(r.q, nil, CIRun{Repo: "111", Change: "c"}, time.Second); err == nil {
		t.Error("nil inner accepted")
	}
	if _, err := NewCIPusher(r.q, &fakePusher{}, CIRun{Repo: "111"}, time.Second); !errors.Is(err, ErrInvalid) {
		t.Errorf("empty change: %v", err)
	}
	if _, err := NewCIPusher(nil, &fakePusher{}, CIRun{Repo: "111", Change: "c"}, time.Second); err == nil {
		t.Error("nil quota accepted")
	}
}

func TestCIPusher_CapPerPRPerHour(t *testing.T) { // COST-3
	t.Parallel()
	r := newRig(t, memStore, Config{})
	inner := &fakePusher{}
	p := newPusher(t, r.q, inner, CIRun{Repo: "900", Change: "c1"})
	for range 2 {
		if err := push(p); err != nil {
			t.Fatal(err)
		}
	}
	err := push(p)
	var rl *RateLimitedError
	if !errors.Is(err, ErrRateLimited) || !errors.As(err, &rl) {
		t.Fatalf("third push = %v, want a RateLimitedError", err)
	}
	if rl.Limit != 2 || !rl.RetryAt.Equal(r.clk.Now().Add(time.Hour)) {
		t.Errorf("rate limit = %+v", rl)
	}
	if inner.count() != 2 {
		t.Errorf("inner pushed %d times, want 2: a limited push must not reach the forge", inner.count())
	}
}

func TestCIPusher_WindowSlides(t *testing.T) { // COST-3
	t.Parallel()
	r := newRig(t, memStore, Config{})
	p := newPusher(t, r.q, &fakePusher{}, CIRun{Repo: "900", Change: "c1"})
	if err := push(p); err != nil {
		t.Fatal(err)
	}
	r.clk.Advance(30 * time.Minute)
	if err := push(p); err != nil {
		t.Fatal(err)
	}
	if err := push(p); !errors.Is(err, ErrRateLimited) {
		t.Fatalf("push at 30m = %v", err)
	}
	var rl *RateLimitedError
	_ = errors.As(push(p), &rl)
	if want := r.clk.Now().Add(30 * time.Minute); !rl.RetryAt.Equal(want) {
		t.Errorf("RetryAt = %v, want %v (the first trigger leaving the window)", rl.RetryAt, want)
	}
	r.clk.Advance(30 * time.Minute)
	if err := push(p); err != nil {
		t.Fatalf("push when the first trigger left the window = %v", err)
	}
	if err := push(p); !errors.Is(err, ErrRateLimited) {
		t.Fatalf("the window is full again: %v", err)
	}
}

func TestCIPusher_CountedPerRepoAndChange(t *testing.T) { // COST-3
	t.Parallel()
	r := newRig(t, memStore, Config{})
	for _, run := range []CIRun{{"900", "c1"}, {"900", "c2"}, {"901", "c1"}} {
		p := newPusher(t, r.q, &fakePusher{}, run)
		for range 2 {
			if err := push(p); err != nil {
				t.Fatalf("%v: %v", run, err)
			}
		}
		if err := push(p); !errors.Is(err, ErrRateLimited) {
			t.Fatalf("%v: third push = %v", run, err)
		}
	}
}

func TestCIPusher_TeamCIRunsQueue(t *testing.T) { // COST-2
	t.Parallel()
	r := newRig(t, memStore, Config{})
	inner1, inner2 := &fakePusher{}, &fakePusher{}
	p1 := newPusher(t, r.q, inner1, CIRun{Repo: "111", Change: "c1"})
	p2 := newPusher(t, r.q, inner2, CIRun{Repo: "112", Change: "c2"})
	if err := push(p1); err != nil {
		t.Fatal(err)
	}
	// The team runs one CI run at a time: c2 waits, and nothing is pushed or counted for it.
	wantQueued(t, push(p2), 1)
	if inner2.count() != 0 {
		t.Error("a queued push reached the forge")
	}
	err := r.st.Tx(t.Context(), func(ctx context.Context, tx store.Txn) error {
		_, err := tx.Get(ctx, store.KindCIRate, ciRowID(CIRun{Repo: "112", Change: "c2"}))
		return err
	})
	if !errors.Is(err, store.ErrNotFound) {
		t.Errorf("a queued change has a ci-rate row: %v", err)
	}
	// The slot of c1 frees when its lease ends, and c2 gets it.
	r.clk.Advance(6*time.Hour + time.Second)
	if err := push(p2); err != nil {
		t.Fatalf("c2 after the lease: %v", err)
	}
	// c2 now holds the slot, so c1 queues.
	wantQueued(t, push(p1), 1)
	if err := r.q.WithdrawCIRun(t.Context(), CIRun{Repo: "111", Change: "c1"}); err != nil {
		t.Fatal(err)
	}
	if n := len(r.team().Queue); n != 0 {
		t.Errorf("queue = %d after withdraw", n)
	}
}

func TestCIPusher_ChangePushingAgainSharesItsSlot(t *testing.T) { // COST-2
	t.Parallel()
	r := newRig(t, memStore, Config{})
	p := newPusher(t, r.q, &fakePusher{}, CIRun{Repo: "111", Change: "c1"})
	for range 2 {
		if err := push(p); err != nil {
			t.Fatal(err)
		}
	}
	led := r.team()
	if len(led.Holders) != 1 {
		t.Fatalf("holders = %+v, want one shared slot", led.Holders)
	}
	if c := r.ci(CIRun{Repo: "111", Change: "c1"}); c.Live != 2 || len(c.Triggers) != 2 {
		t.Errorf("ci row = %+v", c)
	}
}

func TestCIPusher_DefinitiveFailureRefunds(t *testing.T) { // COST-3
	t.Parallel()
	for _, perr := range []error{forge.ErrConflict, forge.ErrForbidden, forge.ErrInvalid, forge.ErrTooLarge, forge.ErrSymlink, forge.ErrNotFound, forge.ErrUnsupported} {
		t.Run(perr.Error(), func(t *testing.T) {
			t.Parallel()
			r := newRig(t, memStore, Config{})
			run := CIRun{Repo: "111", Change: "c1"}
			inner := &fakePusher{err: fmt.Errorf("push: %w", perr)}
			p := newPusher(t, r.q, inner, run)
			for range 5 {
				if err := push(p); !errors.Is(err, perr) {
					t.Fatalf("push = %v, want %v", err, perr)
				}
			}
			// Five refused pushes counted for nothing: the change can still push twice, and holds one slot.
			inner.setErr(nil)
			for range 2 {
				if err := push(p); err != nil {
					t.Fatalf("push after refunds = %v", err)
				}
			}
			if c := r.ci(run); c.Live != 2 || len(c.Triggers) != 2 {
				t.Errorf("ci row = %+v", c)
			}
		})
	}
}

func TestCIPusher_RefundFailureIsRefundFailedError(t *testing.T) { // COST-3
	t.Parallel()
	r := newRig(t, memStore, Config{})
	inner := &fakePusher{err: forge.ErrForbidden}
	p := newPusher(t, r.q, inner, CIRun{Repo: "111", Change: "c1"})
	// Charge works, then the store fails for the refund.
	boom := errors.New("store down")
	cs := &countingStore{Store: r.st}
	q := quotaOver(t, cs, r.clk, r.src, &sleepLog{}, Config{})
	p.q = q
	inner.entered = make(chan struct{}, 1)
	inner.gate = make(chan struct{})
	done := make(chan error, 1)
	go func() { done <- push(p) }()
	<-inner.entered
	cs.err = boom
	close(inner.gate)
	err := <-done
	var re *RefundFailedError
	if !errors.As(err, &re) || !errors.Is(re.Refund, boom) || !errors.Is(err, forge.ErrForbidden) || !forge.IsPushRefusal(err) {
		t.Fatalf("push = %v, want a RefundFailedError that is still a refusal", err)
	}
	if errors.Is(err, boom) {
		t.Errorf("the refund failure must not unwrap from the push error: %v", err)
	}
}

func TestCIPusher_AmbiguousFailureKeepsCharge(t *testing.T) { // COST-3
	t.Parallel()
	r := newRig(t, memStore, Config{})
	run := CIRun{Repo: "900", Change: "c1"}
	inner := &fakePusher{err: errors.New("connection reset")}
	p := newPusher(t, r.q, inner, run)
	for range 2 {
		if err := push(p); err == nil {
			t.Fatal("push succeeded")
		}
	}
	if err := push(p); !errors.Is(err, ErrRateLimited) {
		t.Fatalf("third push = %v, want the ambiguous failures to count", err)
	}
	if c := r.ci(run); len(c.Triggers) != 2 || c.Live != 2 {
		t.Errorf("ci row = %+v", c)
	}
}

func TestCIPusher_ConcurrentPushConflictKeepsWinnerSlot(t *testing.T) { // COST-2, COST-3
	t.Parallel()
	r := newRig(t, memStore, Config{})
	run := CIRun{Repo: "111", Change: "c1"}
	slow := &fakePusher{gate: make(chan struct{}), entered: make(chan struct{}, 1)}
	p1 := newPusher(t, r.q, slow, run)
	done := make(chan error, 1)
	go func() { done <- push(p1) }()
	<-slow.entered
	// A second push of the same change loses the compare-and-swap on the forge, and is refunded.
	lose := &fakePusher{err: forge.ErrConflict}
	p2 := newPusher(t, r.q, lose, run)
	if err := push(p2); !errors.Is(err, forge.ErrConflict) {
		t.Fatalf("losing push = %v", err)
	}
	close(slow.gate)
	if err := <-done; err != nil {
		t.Fatal(err)
	}
	// The winner's trigger and slot survive the loser's refund.
	c := r.ci(run)
	if c.Live != 1 || len(c.Triggers) != 1 {
		t.Fatalf("ci row = %+v, want the winner's one trigger", c)
	}
	led := r.team()
	if len(led.Holders) != 1 || led.Holders[0].G != c.G {
		t.Fatalf("team row = %+v", led)
	}
}

func TestQuota_RefundIdempotentAndSameInstantSafe(t *testing.T) { // COST-3
	t.Parallel()
	r := newRig(t, memStore, Config{})
	ctx := t.Context()
	run := CIRun{Repo: "111", Change: "c1"}
	// Both charges happen at the same instant.
	g1, err := r.q.ChargeCIRun(ctx, run)
	if err != nil {
		t.Fatal(err)
	}
	g2, err := r.q.ChargeCIRun(ctx, run)
	if err != nil {
		t.Fatal(err)
	}
	if g1.TriggerID == g2.TriggerID || g1.Gen != g2.Gen || !g1.New || g2.New {
		t.Fatalf("grants = %+v, %+v", g1, g2)
	}
	for range 3 {
		if err := r.q.RefundCIRun(ctx, g1); err != nil {
			t.Fatal(err)
		}
	}
	c := r.ci(run)
	if len(c.Triggers) != 1 || c.Triggers[0].ID != g2.TriggerID || c.Live != 1 || c.Team == "" {
		t.Fatalf("after refunding g1 three times: %+v", c)
	}
	if len(r.team().Holders) != 1 {
		t.Fatal("the slot was released while a charge still holds it")
	}
	for range 2 {
		if err := r.q.RefundCIRun(ctx, g2); err != nil {
			t.Fatal(err)
		}
	}
	c = r.ci(run)
	if len(c.Triggers) != 0 || c.Live != 0 || c.Team != "" || c.G != 0 {
		t.Fatalf("after refunding both: %+v", c)
	}
	if len(r.team().Holders) != 0 {
		t.Fatal("the slot was not released after the last refund")
	}
	// Refunding a grant whose change never wrote a row is a no-op.
	if err := r.q.RefundCIRun(ctx, Grant{Team: teamA, Resource: ResourceCIRun, Key: ciRowID(CIRun{Repo: "111", Change: "never"})[3:], Gen: 1, TriggerID: 1}); err != nil {
		t.Fatal(err)
	}
}

func TestQuota_CIRepoRemapKeepsLiveSlotOnOriginalTeam(t *testing.T) { // COST-2
	t.Parallel()
	r := newRig(t, memStore, Config{})
	ctx := t.Context()
	run := CIRun{Repo: "111", Change: "c1"}
	g1, err := r.q.ChargeCIRun(ctx, run)
	if err != nil || g1.Team != teamA {
		t.Fatalf("first charge = %+v, %v", g1, err)
	}
	// The install file drops repo 111 from team 42: it is now charged to its own repo team.
	r.src.set(loadInstallWithout(t))
	if got := ChargeFor(r.src.cfg.Quotas(), "111").Team; got == teamA {
		t.Fatal("the remap did not apply")
	}
	g2, err := r.q.ChargeCIRun(ctx, run)
	if err != nil || g2.Team != teamA || g2.Gen != g1.Gen || g2.New {
		t.Fatalf("second charge = %+v, %v; want the live slot on the original team", g2, err)
	}
	if err := r.q.RefundCIRun(ctx, g2); err != nil {
		t.Fatal(err)
	}
	if err := r.q.RefundCIRun(ctx, g1); err != nil {
		t.Fatal(err)
	}
	if len(r.team().Holders) != 0 {
		t.Error("the slot on the original team was not released")
	}
}

func TestQuota_FutureTriggerFromSkewedClockCounts(t *testing.T) { // COST-3
	t.Parallel()
	r := newRig(t, memStore, Config{})
	ctx := t.Context()
	run := CIRun{Repo: "900", Change: "c1"}
	// Another instance's clock ran 2 hours ahead and recorded two triggers.
	r.clk.Advance(2 * time.Hour)
	for range 2 {
		if _, err := r.q.ChargeCIRun(ctx, run); err != nil {
			t.Fatal(err)
		}
	}
	r.clk.Advance(-2 * time.Hour)
	if _, err := r.q.ChargeCIRun(ctx, run); !errors.Is(err, ErrRateLimited) {
		t.Fatalf("charge with a clock behind the triggers = %v, want rate limited", err)
	}
}

func TestCIRate_SurvivesRestart(t *testing.T) { // COST-3
	t.Parallel()
	testSurvivesRestart(t, memStore)
}

func TestCIRate_SurvivesRestart_PG(t *testing.T) { // COST-3
	t.Parallel()
	base := needPG(t)
	testSurvivesRestart(t, pgMaker(base))
}

func testSurvivesRestart(t *testing.T, mk storeMaker) {
	t.Helper()
	r := newRig(t, mk, Config{})
	run := CIRun{Repo: "900", Change: "c1"}
	for range 2 {
		if _, err := r.q.ChargeCIRun(t.Context(), run); err != nil {
			t.Fatal(err)
		}
	}
	// A new Quota over the same store is a restarted factory.
	restarted := r.sibling()
	if _, err := restarted.ChargeCIRun(t.Context(), run); !errors.Is(err, ErrRateLimited) {
		t.Fatalf("charge after a restart = %v, want rate limited", err)
	}
}

func TestCIRate_ConcurrentChargesNeverExceedCap(t *testing.T) { // COST-3
	t.Parallel()
	testConcurrentCap(t, memStore)
}

func TestCIRate_ConcurrentChargesNeverExceedCap_PG(t *testing.T) { // COST-3
	t.Parallel()
	base := needPG(t)
	testConcurrentCap(t, pgMaker(base))
}

func testConcurrentCap(t *testing.T, mk storeMaker) {
	t.Helper()
	r := newRig(t, mk, Config{MaxConflictRetries: 200})
	r.src.set(loadInstall(t, 1, 1, 5))
	realSleep := func(ctx context.Context, d time.Duration) error {
		select {
		case <-time.After(d / 10):
			return nil
		case <-ctx.Done():
			return ctx.Err()
		}
	}
	var qs []*Quota
	for range 4 {
		q, err := New(Deps{Store: r.st, Install: r.src, Now: r.clk.Now, Sleep: realSleep, Jitter: func() float64 { return 0.5 }, Logger: nopLogger()}, Config{MaxConflictRetries: 200})
		if err != nil {
			t.Fatal(err)
		}
		qs = append(qs, q)
	}
	run := CIRun{Repo: "900", Change: "c1"}
	var ok, limited atomic.Int64
	start := make(chan struct{})
	var wg sync.WaitGroup
	errs := make(chan error, 16)
	for i := range 16 {
		wg.Go(func() {
			<-start
			_, err := qs[i%4].ChargeCIRun(t.Context(), run)
			switch {
			case err == nil:
				ok.Add(1)
			case errors.Is(err, ErrRateLimited):
				limited.Add(1)
			default:
				errs <- err
			}
		})
	}
	close(start)
	wg.Wait()
	close(errs)
	for err := range errs {
		t.Error(err)
	}
	if ok.Load() != 5 || limited.Load() != 11 {
		t.Errorf("charged %d, limited %d; want 5 and 11", ok.Load(), limited.Load())
	}
	if c := r.ci(run); len(c.Triggers) != 5 || c.Live != 5 {
		t.Errorf("ci row = %+v", c)
	}
}

func TestQuota_StaleRefundDoesNotFreeRegrantedSlot(t *testing.T) { // COST-2, COST-3
	t.Parallel()
	r := newRig(t, memStore, Config{CIRunLease: 30 * time.Minute})
	ctx := t.Context()
	run := CIRun{Repo: "111", Change: "c1"}
	g1, err := r.q.ChargeCIRun(ctx, run)
	if err != nil {
		t.Fatal(err)
	}
	// The lease ends, and the same change is granted the slot again, with a new generation.
	r.clk.Advance(31 * time.Minute)
	g2, err := r.q.ChargeCIRun(ctx, run)
	if err != nil {
		t.Fatal(err)
	}
	if g2.Gen == g1.Gen {
		t.Fatalf("the regrant kept generation %d", g1.Gen)
	}
	if err = r.q.RefundCIRun(ctx, g1); err != nil {
		t.Fatal(err)
	}
	led := r.team()
	if len(led.Holders) != 1 || led.Holders[0].G != g2.Gen || led.Holders[0].K != g2.Key {
		t.Fatalf("the stale refund freed the regranted slot: %+v", led.Holders)
	}
	_, err = r.q.ChargeCIRun(ctx, CIRun{Repo: "111", Change: "c2"})
	wantQueued(t, err, 1)
}

func TestCIPusher_ContextErrorKeepsCharge(t *testing.T) { // COST-3
	t.Parallel()
	for name, perr := range map[string]error{
		"canceled":                      context.Canceled,
		"deadline":                      context.DeadlineExceeded,
		"deadline joined with notfound": errors.Join(context.DeadlineExceeded, forge.ErrNotFound),
		"conflict wrapping canceled":    fmt.Errorf("%w: %w", forge.ErrConflict, context.Canceled),
	} {
		t.Run(name, func(t *testing.T) {
			t.Parallel()
			r := newRig(t, memStore, Config{})
			run := CIRun{Repo: "111", Change: "c1"}
			p := newPusher(t, r.q, &fakePusher{err: perr}, run)
			if err := push(p); !errors.Is(err, perr) {
				t.Fatalf("push = %v, want %v", err, perr)
			}
			if c := r.ci(run); len(c.Triggers) != 1 || c.Live != 1 {
				t.Errorf("ci row = %+v, want the trigger counted and the slot held", c)
			}
			if r.team().Holders == nil || len(r.team().Holders) != 1 {
				t.Errorf("holders = %+v, want the CI-run slot held", r.team().Holders)
			}
		})
	}
}

// TestCIPusher_OnlyASingleChainRefunds checks that a refusal refunds only when it is one chain to one sentinel, and
// that every other error keeps the charge and the slot (COST-3).
func TestCIPusher_OnlyASingleChainRefunds(t *testing.T) { // COST-3
	t.Parallel()
	x := errors.New("x")
	tests := []struct {
		name   string
		err    error
		refund bool
	}{
		{"singly wrapped refusal", fmt.Errorf("push: %w", forge.ErrConflict), true},
		{"joined", errors.Join(forge.ErrConflict, x), false},
		{"two verbs", fmt.Errorf("%w: %w", forge.ErrForbidden, x), false},
		{"join under a wrapper", fmt.Errorf("push: %w", errors.Join(forge.ErrConflict, x)), false},
		{"unresolved", &forge.UnresolvedPushError{Commit: "c", Cause: forge.ErrConflict}, false},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			t.Parallel()
			r := newRig(t, memStore, Config{})
			run := CIRun{Repo: "111", Change: "c1"}
			inner := &fakePusher{err: tt.err}
			p := newPusher(t, r.q, inner, run)
			if err := push(p); !errors.Is(err, tt.err) {
				t.Fatalf("push = %v, want %v", err, tt.err)
			}
			if inner.count() != 1 {
				t.Fatalf("triggers = %d, want 1", inner.count())
			}
			c, holders := r.ci(run), len(r.team().Holders)
			if tt.refund && (len(c.Triggers) != 0 || c.Live != 0 || holders != 0) {
				t.Errorf("a refusal kept the charge: ci row = %+v, holders = %d", c, holders)
			}
			if !tt.refund && (len(c.Triggers) != 1 || c.Live != 1 || holders != 1) {
				t.Errorf("the charge was refunded: ci row = %+v, holders = %d", c, holders)
			}
		})
	}
}
