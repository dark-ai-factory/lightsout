// Copyright 2026 The Lightsout Authors
// SPDX-License-Identifier: Apache-2.0

package quota

import (
	"context"
	"errors"
	"log/slog"
	"sync"
	"time"

	"golang.org/x/sync/errgroup"
)

// errLeaseExpiring is the cause of a lease context that was tripped because the lease neared its end unrenewed.
var errLeaseExpiring = errors.New("session lease is about to lapse")

// keeper holds one session's lease from the grant until the owner releases the slot (COST-2). It renews the lease on
// its own context, so renewal goes on through the launch and while a stop is retried. It also enforces the lease: when
// the lease is lost, or when it reaches Expires - SessionLease/3 unrenewed, the keeper trips. Tripping cancels the
// lease context, which cancels a launch in flight and the owner's event pump, whether or not a Renew is still running.
// That margin is the skew the ledger tolerates between factories sharing a store.
//
// Two goroutines, both owned by the keeper's errgroup and ended by stop: the renewer calls Renew every SessionLease/3 (SessionLease/12 after a failure),
// and the watchdog sleeps until the margin and trips if the grant was not renewed past it.
type keeper struct {
	q      *Quota
	sleep  func(ctx context.Context, d time.Duration) error
	log    *slog.Logger
	margin time.Duration

	// bind returns a context derived from parent that is also done once the keeper tripped, and leaseErr says why (nil
	// until then). Launches and pumps hang off it.
	bind        func(parent context.Context) (context.Context, context.CancelFunc)
	leaseErr    func() error
	cancelLease context.CancelCauseFunc
	// cancelR ends the keeper's goroutines on a lost lease, stopAll on stop.
	cancelR context.CancelFunc
	stopAll context.CancelFunc
	g       errgroup.Group

	mu      sync.Mutex
	grant   Grant
	tripped bool
	lastErr error              // the last renew error, for the log
	attempt context.CancelFunc // cancels the Renew in flight
}

// newKeeper starts renewing grant. The keeper does not end with ctx, since the caller of Start may be gone while the
// session lives on; the owner, or Start on an error path, calls stop.
func (s *Scheduler) newKeeper(ctx context.Context, grant Grant) *keeper {
	base, stopAll := context.WithCancel(context.WithoutCancel(ctx))
	run, cancelR := context.WithCancel(base)
	lease, cancelLease := context.WithCancelCause(context.WithoutCancel(ctx))
	k := &keeper{
		q: s.d.Quota, sleep: s.d.Sleep, log: s.d.Logger, margin: s.d.Quota.SessionLease() / 3,
		cancelLease: cancelLease, cancelR: cancelR, stopAll: stopAll, grant: grant,
		leaseErr: func() error {
			if lease.Err() == nil {
				return nil
			}
			return context.Cause(lease)
		},
		bind: func(parent context.Context) (context.Context, context.CancelFunc) {
			child, cancel := context.WithCancelCause(parent)
			unhook := context.AfterFunc(lease, func() { cancel(context.Cause(lease)) })
			return child, func() { unhook(); cancel(context.Canceled) }
		},
	}
	k.g.Go(func() error { k.renewer(run); return nil })
	k.g.Go(func() error { k.watchdog(run); return nil })
	return k
}

// Grant returns the lease as last renewed.
func (k *keeper) Grant() Grant {
	k.mu.Lock()
	defer k.mu.Unlock()
	return k.grant
}

// stop ends renewal and waits for the keeper's goroutines. It is safe to call more than once. It leaves the lease
// context as it was.
func (k *keeper) stop() {
	k.stopAll()
	_ = k.g.Wait()
}

func (k *keeper) isTripped() bool {
	k.mu.Lock()
	defer k.mu.Unlock()
	return k.tripped
}

// trip cancels the lease context once, with cause. It logs quota_lease_expiring for an expiry.
func (k *keeper) trip(ctx context.Context, cause, last error) {
	if errors.Is(cause, errLeaseExpiring) {
		attrs := []any{"resource", string(k.Grant().Resource)}
		if last != nil {
			attrs = append(attrs, "error", last.Error())
		}
		k.log.ErrorContext(ctx, "quota_lease_expiring", attrs...)
	}
	k.cancelLease(cause)
}

// expire trips the keeper for an unrenewed lease. If abandon, it also cancels the Renew in flight.
func (k *keeper) expire(ctx context.Context, abandon bool) {
	k.mu.Lock()
	first := !k.tripped
	k.tripped = true
	last := k.lastErr
	if abandon && k.attempt != nil {
		k.attempt()
	}
	k.mu.Unlock()
	if first {
		k.trip(ctx, errLeaseExpiring, last)
	}
}

// lost trips the keeper for a lease that is gone: its slot may be another's now. Renewal ends.
func (k *keeper) lost(ctx context.Context) {
	k.mu.Lock()
	k.tripped = true
	k.mu.Unlock()
	k.log.ErrorContext(ctx, "quota_lease_lost", "resource", string(k.Grant().Resource))
	k.cancelLease(ErrLeaseLost)
	k.cancelR()
}

// renewer renews the lease every SessionLease/3 after a success. After a failed attempt, including one the watchdog
// abandoned, it retries every SessionLease/12, so several attempts fit before the margin, and it keeps retrying after
// the keeper tripped until the lease lapses: a store that recovers keeps the slot while a stop is still being retried.
// Each attempt is cancelled by the watchdog at the margin, so a Renew that hangs cannot hold the keeper past the lease.
// The renewer never trips before it has tried: it trips after a failed attempt that ends at or past the margin, and the
// watchdog trips at the margin on its own.
func (k *keeper) renewer(ctx context.Context) {
	wait := k.q.SessionLease() / 3
	for {
		if err := k.sleep(ctx, wait); err != nil {
			return
		}
		k.mu.Lock()
		g, now := k.grant, k.q.now()
		if !now.Before(g.Expires) {
			// The lease lapsed by the ledger's own clock: the slot may be another's, and a renewal would be refused.
			k.mu.Unlock()
			k.lost(ctx)
			return
		}
		actx, cancel := context.WithCancel(ctx)
		k.attempt = cancel
		k.mu.Unlock()
		ng, err := k.q.Renew(actx, g)
		k.mu.Lock()
		k.attempt = nil
		k.mu.Unlock()
		cancel()
		switch {
		case err == nil:
			k.mu.Lock()
			k.grant, k.lastErr = ng, nil
			k.mu.Unlock()
			wait = k.q.SessionLease() / 3
		case ctx.Err() != nil:
			return
		case errors.Is(err, ErrLeaseLost):
			k.lost(ctx)
			return
		default:
			k.mu.Lock()
			k.lastErr = err
			k.mu.Unlock()
			k.log.ErrorContext(ctx, "quota_renew_failed", "resource", string(g.Resource), "error", err.Error())
			wait = k.q.SessionLease() / 12
			cur := k.Grant()
			now := k.q.now()
			switch {
			case !now.Before(cur.Expires):
				k.lost(ctx)
				return
			case !now.Before(cur.Expires.Add(-k.margin)):
				k.expire(ctx, false)
			}
		}
	}
}

// watchdog trips the keeper at Expires - margin unless the grant was renewed past that point, whether or not a Renew is
// still in flight. After the trip it abandons a Renew still running at Expires, then ends: the lease has lapsed.
func (k *keeper) watchdog(ctx context.Context) {
	for {
		g, tripped := k.Grant(), k.isTripped()
		target := g.Expires.Add(-k.margin)
		if tripped {
			target = g.Expires
		}
		if d := target.Sub(k.q.now()); d > 0 {
			if err := k.sleep(ctx, d); err != nil {
				return
			}
			continue
		}
		if !tripped {
			k.expire(ctx, true)
			continue
		}
		k.mu.Lock()
		if k.attempt != nil {
			k.attempt()
		}
		k.mu.Unlock()
		return
	}
}
