// Copyright 2026 The Lightsout Authors
// SPDX-License-Identifier: Apache-2.0

package loop

import (
	"context"

	"github.com/elliott-davis/lightsout/internal/store"
)

// Handler handles the work items of one kind. A handler re-reads whatever it needs, outside any transaction, and
// returns an [Outcome]. It never sees the store's transaction: the loop owns it (NFR-5).
type Handler struct {
	// Handle does the item's reads and decides what to write. It must be idempotent: the loop may run it again for
	// the same item after a lease expires or a retry. Its context ends before the lease does, with a reserve left
	// for the loop to reschedule or dead-letter.
	Handle func(ctx context.Context, item store.WorkItem) (Outcome, error)
	// Dead, if set, runs in the same transaction as the item's DeadLetter, so a handler's bookkeeping about the
	// item (such as clearing an outstanding re-read) commits with it. reason is the dead-letter reason code and
	// cause the error that led to it, for the hook's own use: it must not be stored or logged verbatim.
	Dead func(ctx context.Context, tx store.Txn, item store.WorkItem, reason string, cause error) error
}

// Outcome is what a handler wants written. The zero value is invalid: a handler must return [Apply] or [NoOp], so
// forgetting to decide fails closed.
type Outcome struct {
	kind     outcomeKind
	apply    func(ctx context.Context, tx store.Txn) error
	fallback func(ctx context.Context, tx store.Txn) error
}

type outcomeKind int

const (
	outcomeInvalid outcomeKind = iota
	outcomeApply
	outcomeNoop
)

// Apply returns an outcome that runs fn and completes the item in ONE transaction. fn's state change, its
// [authz.Tx] Consume and its audit append commit together with the completion, fenced by the lease generation. If
// the lease is lost at completion, everything rolls back. fn must use only the transaction it is given.
func Apply(fn func(ctx context.Context, tx store.Txn) error) Outcome {
	return Outcome{kind: outcomeApply, apply: fn}
}

// NoOp returns an outcome that only completes the item.
func NoOp() Outcome { return Outcome{kind: outcomeNoop} }

// WithFallback returns o with a fallback. If the apply function fails with an error wrapping [ErrRefused], the loop
// rolls its transaction back and runs fallback and the completion in a new one. Use it to record that a request was
// handled even though its action was refused.
func (o Outcome) WithFallback(fn func(ctx context.Context, tx store.Txn) error) Outcome {
	o.fallback = fn
	return o
}

func (o Outcome) valid() bool {
	return (o.kind == outcomeApply && o.apply != nil) || o.kind == outcomeNoop
}
