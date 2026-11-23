// Copyright 2026 The Lightsout Authors
// SPDX-License-Identifier: Apache-2.0

package server

import (
	"context"
	"errors"
	"sync"
	"time"
)

// ErrNotVerified means the audit chains have not been verified against their checkpoints yet, so the server is
// not ready (NFR-4).
var ErrNotVerified = errors.New("server: audit chains not verified")

// checkTimeout bounds one run of the readiness check, whoever asked for it.
const checkTimeout = 2 * time.Second

// Readiness answers /readyz. The endpoint is unauthenticated, so the answer is cached: the check runs at most once
// per TTL on the injected clock, whatever the request rate, and a failure is cached too. Until [Readiness.Verified]
// is called (after startup audit verification) it is never ready.
//
// The check runs on its own context with its own timeout, never on a caller's: a probe that disconnects cannot
// poison the cached answer with its cancellation, and one slow check does not hold the others, which wait only as
// long as their own context allows and share the one result. It satisfies the ingest handler's Readiness interface.
type Readiness struct {
	now   func() time.Time
	ttl   time.Duration
	check func(ctx context.Context) error

	mu       sync.Mutex
	verified bool
	at       time.Time
	have     bool
	err      error
	inflight chan struct{} // closed when the running check has stored its result
}

// NewReadiness returns a readiness that runs check at most once per ttl. check should be cheap (a store round
// trip); it is bounded by a timeout of its own.
func NewReadiness(now func() time.Time, ttl time.Duration, check func(ctx context.Context) error) (*Readiness, error) {
	if now == nil || check == nil || ttl <= 0 {
		return nil, errors.New("server: readiness needs a clock, a check and a positive TTL")
	}
	return &Readiness{now: now, ttl: ttl, check: check}, nil
}

// Verified records that startup verification passed. Call it once, before serving traffic.
func (r *Readiness) Verified() {
	r.mu.Lock()
	r.verified = true
	r.have = false
	r.mu.Unlock()
}

// Ready implements the ingest handler's Readiness. It returns the cached answer while it is fresh. Otherwise the
// first caller starts the check and every caller waits for it, or for its own ctx, whichever ends first.
func (r *Readiness) Ready(ctx context.Context) error {
	r.mu.Lock()
	if !r.verified {
		r.mu.Unlock()
		return ErrNotVerified
	}
	if r.have && r.now().Sub(r.at) < r.ttl {
		err := r.err
		r.mu.Unlock()
		return err
	}
	done := r.inflight
	if done == nil {
		done = make(chan struct{})
		r.inflight = done
		// Owned by this Readiness: it ends when the check does, which checkTimeout bounds, and it only stores the
		// result and closes done.
		go r.run(context.WithoutCancel(ctx), done)
	}
	r.mu.Unlock()
	select {
	case <-done:
		r.mu.Lock()
		defer r.mu.Unlock()
		return r.err
	case <-ctx.Done():
		return ctx.Err() // this caller's own cancellation: never cached
	}
}

func (r *Readiness) run(ctx context.Context, done chan struct{}) {
	ctx, cancel := context.WithTimeout(ctx, checkTimeout)
	defer cancel()
	err := r.check(ctx)
	r.mu.Lock()
	r.err, r.at, r.have = err, r.now(), true
	r.inflight = nil
	r.mu.Unlock()
	close(done)
}
