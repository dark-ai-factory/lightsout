// Copyright 2026 The Lightsout Authors
// SPDX-License-Identifier: Apache-2.0

package loop

import (
	"context"
	"errors"
	"log/slog"
	"time"

	"github.com/elliott-davis/lightsout/internal/store"
)

// Fence says whether the installation is halted (SEC-6). Work that acts on the forge or the store waits while it is.
// An error from either method means the answer is unknown, and the caller fails closed (it defers as if halted).
type Fence interface {
	// Halted reads the halt state inside tx, the loop's own transaction. It is the authoritative check, and an
	// implementation must make it a barrier: it keeps the state locked against a halt until tx ends, so a halt that
	// commits after the read waits for tx to finish, and a halt that committed before the read is seen by it. Once a
	// halt has committed, no transaction that read "running" through here is still open. (The PostgreSQL store does
	// this with a shared row lock; the memory store runs one transaction at a time.)
	Halted(ctx context.Context, tx store.Txn) (bool, error)
	// HaltedNow reads the halt state in its own transaction, for a cheap check before any forge read.
	HaltedNow(ctx context.Context) (bool, error)
}

// ErrHalted is the cause of a deferral made because the installation is halted (or its state could not be read).
var ErrHalted = errors.New("loop: installation halted")

// defaultFenceRecheck is how long a halted item waits before it looks again.
const defaultFenceRecheck = 30 * time.Second

// fenceDeferral maps a fence answer to the error the loop acts on: nil when the installation is running, and
// otherwise a deferral that is not counted as a failed attempt. An unreadable state defers too (fail closed), and
// is logged by error type only.
func fenceDeferral(ctx context.Context, log *slog.Logger, recheck time.Duration, halted bool, err error) error {
	if err != nil {
		log.WarnContext(ctx, "fence_unreadable", "error_type", errType(err))
		return &RetryError{After: recheck, Deferred: true, Err: ErrHalted}
	}
	if halted {
		return &RetryError{After: recheck, Deferred: true, Err: ErrHalted}
	}
	return nil
}

// fenced wraps fn so that it first reads the halt state inside the transaction, through the fence's locking read. A
// halt that committed after the caller's pre-check makes the transaction roll back with a deferral; a halt that has
// not yet committed waits for this transaction, so fn never commits after a halt did (SEC-6).
func fenced(f Fence, log *slog.Logger, recheck time.Duration, fn func(ctx context.Context, tx store.Txn) error) func(ctx context.Context, tx store.Txn) error {
	if f == nil || fn == nil {
		return fn
	}
	return func(ctx context.Context, tx store.Txn) error {
		halted, err := f.Halted(ctx, tx)
		if derr := fenceDeferral(ctx, log, recheck, halted, err); derr != nil {
			return derr
		}
		return fn(ctx, tx)
	}
}
