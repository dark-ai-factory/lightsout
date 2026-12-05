// Copyright 2026 The Lightsout Authors
// SPDX-License-Identifier: Apache-2.0

package loop

import (
	"context"
	"errors"
	"log/slog"
	"time"

	"github.com/elliott-davis/lightsout/internal/authz"
	"github.com/elliott-davis/lightsout/internal/forge"
	"github.com/elliott-davis/lightsout/internal/store"
	"github.com/elliott-davis/lightsout/internal/yamlsafe"
)

type dispositionKind int

const (
	dispDrop dispositionKind = iota
	dispRetry
	dispDead
)

// disposition is what to do with a failed item.
type disposition struct {
	deferred bool // a deferral (rate limit, halt): written with Defer, never counted toward MaxAttempts
	kind     dispositionKind
	after    time.Duration // for a retry; zero means the loop's backoff
	reason   string        // for a dead letter
}

// classify maps an error to a disposition. It looks at error types and sentinels only, never at text.
func (l *Loop) classify(err error) disposition {
	var (
		retry  *RetryError
		perm   *PermanentError
		rate   *forge.RateLimitError
		denied *authz.DeniedError
	)
	switch {
	case errors.Is(err, store.ErrLeaseLost):
		return disposition{kind: dispDrop} // another holder owns the item
	case errors.As(err, &retry):
		return disposition{kind: dispRetry, after: retry.After, deferred: retry.Deferred}
	case errors.As(err, &rate):
		return disposition{kind: dispRetry, after: min(max(rate.RetryAfter, 0), l.cfg.MaxRetryAfter)}
	case errors.As(err, &perm):
		return disposition{kind: dispDead, reason: perm.Code}
	case errors.As(err, &denied):
		if TransientDenial(err) {
			return disposition{kind: dispRetry}
		}
		return disposition{kind: dispDead, reason: ReasonDenied}
	case errors.Is(err, ErrRefused):
		return disposition{kind: dispDead, reason: ReasonRefused}
	case errors.Is(err, store.ErrDuplicateWork):
		return disposition{kind: dispDead, reason: ReasonDuplicate}
	case errors.Is(err, store.ErrInvalid):
		return disposition{kind: dispDead, reason: ReasonInvalid}
	}
	if reason, ok := ForgeRefusal(err); ok {
		if reason != ReasonForgeNotFound {
			return disposition{kind: dispDead, reason: reason}
		}
		// A not-found may be replication lag, so it is retried on the ordinary schedule; dispose names the reason
		// when the attempts run out.
	}
	// ErrIncomplete, ErrRetry, ErrConflict (a CAS race), a deadline, and any error this loop has no type for are
	// transient: back off with jitter, and let MaxAttempts stop a failure that never clears. A forge refusal
	// (forbidden, invalid, unsupported) is permanent; a not-found is retried like any transient error.
	return disposition{kind: dispRetry}
}

// backoff is the delay before attempt number attempts+1: exponential from BackoffBase, capped at BackoffMax, with
// jitter drawing the result from the upper half so retries of many items spread out.
func (l *Loop) backoff(attempts int) time.Duration {
	d := l.cfg.BackoffBase
	for range attempts {
		if d >= l.cfg.BackoffMax/2 {
			d = l.cfg.BackoffMax
			break
		}
		d *= 2
	}
	d = min(d, l.cfg.BackoffMax)
	j := min(max(l.d.Jitter(), 0), 0.999999)
	return d/2 + time.Duration(j*float64(d/2))
}

var errHookPanicked = errors.New("loop: dead-letter hook panicked")

// deadLetter parks the item and runs the handler's Dead hook in the same transaction.
func (l *Loop) deadLetter(ctx context.Context, ls store.Lease, reason string, cause error, hook bool) error {
	return l.d.Store.Tx(ctx, func(ctx context.Context, tx store.Txn) error {
		if err := tx.DeadLetter(ctx, ls, reason); err != nil {
			return err
		}
		if h, ok := l.d.Handlers[ls.Kind]; hook && ok && h.Dead != nil {
			if err := l.guard(ctx, "dead", func() error { return h.Dead(ctx, tx, ls.WorkItem, reason, cause) }); err != nil {
				var perr *PermanentError
				if errors.As(err, &perr) && perr.Code == ReasonPanic {
					return errHookPanicked
				}
				return err
			}
		}
		return nil
	})
}

// dispose writes a failed item's disposition in its own fenced transaction. A retry that is a deferral (a rate-limit
// wait, a halt) is written with [store.Txn.Defer], so a long wait cannot use up the item's attempts and dead-letter
// the first real transient error that follows it.
func (l *Loop) dispose(ctx context.Context, log *slog.Logger, ls store.Lease, cause error) {
	d := l.classify(cause)
	if d.kind == dispRetry && !d.deferred && ls.Attempts+1 >= l.cfg.MaxAttempts {
		d = disposition{kind: dispDead, reason: ReasonMaxAttempts}
		if reason, ok := ForgeRefusal(cause); ok && reason == ReasonForgeNotFound {
			d.reason = ReasonForgeNotFound // a not-found that outlasted every attempt is named for what it was
		}
	}
	if log.Enabled(ctx, slog.LevelDebug) {
		if d.kind == dispDead {
			log.DebugContext(ctx, "work_failure_detail", "reason", d.reason, "error", yamlsafe.Escape(cause.Error(), 2048))
		} else {
			log.DebugContext(ctx, "work_failure_detail", "error", yamlsafe.Escape(cause.Error(), 2048))
		}
	}
	tctx, cancel, ok := l.txContext(ctx, ls)
	if !ok {
		log.WarnContext(ctx, "lease_expired_before_disposition")
		return
	}
	defer cancel()
	var err error
	switch d.kind {
	case dispDrop:
		log.InfoContext(ctx, "lease_lost")
		return
	case dispRetry:
		delay := d.after
		if delay <= 0 {
			delay = l.backoff(ls.Attempts)
		}
		err = l.d.Store.Tx(tctx, func(ctx context.Context, tx store.Txn) error {
			if d.deferred {
				return tx.Defer(ctx, ls, l.d.Now().Add(delay)) // waiting its turn, not failing: no attempt counted
			}
			return tx.Reschedule(ctx, ls, l.d.Now().Add(delay))
		})
		if err == nil {
			log.InfoContext(ctx, "work_rescheduled", "delay", delay, "cause_type", errType(cause))
		}
	case dispDead:
		err = l.deadLetter(tctx, ls, d.reason, cause, true)
		if err != nil && errors.Is(err, errHookPanicked) {
			// The hook's own bookkeeping is lost, but a poison item must still stop: park it without the hook.
			d.reason = ReasonPanic
			err = l.deadLetter(tctx, ls, d.reason, cause, false)
		}
		if err == nil {
			log.WarnContext(ctx, "work_dead_lettered", "reason", d.reason, "cause_type", errType(cause))
		}
	}
	switch {
	case err == nil:
	case errors.Is(err, store.ErrLeaseLost):
		log.InfoContext(ctx, "lease_lost")
	default:
		// The lease will expire and the item will run again.
		log.ErrorContext(ctx, "disposition_failed", "error", err)
	}
}
