// Copyright 2026 The Lightsout Authors
// SPDX-License-Identifier: Apache-2.0

package pgstore

import (
	"context"
	"fmt"
	"sync"
	"time"

	"github.com/elliott-davis/lightsout/internal/holdout"
	"github.com/elliott-davis/lightsout/internal/store"
)

// defaultLockTimeout is the lock wait of a Config whose LockTimeout is zero.
const defaultLockTimeout = 5 * time.Second

// suiteGates is the in-process write gate of each suite. A holdout Update takes its suite's gate before it takes a
// holdout-pool connection, so writers queued on one suite wait here, holding no connection, and cannot fill the pool
// and block every other suite (INT-6). The suite row lock still serializes across processes.
type suiteGates struct {
	mu sync.Mutex
	m  map[holdout.SuiteID]*suiteGate
	// after starts a timeout timer: the channel that fires at expiry and a stop function. Nil means a real
	// [time.Timer]; tests inject a timer they fire by hand.
	after func(time.Duration) (<-chan time.Time, func() bool)
}

// suiteGate is one suite's gate: a channel of capacity one, held while a writer owns it, and the number of
// goroutines that hold or wait for it. The entry is removed when the count drops to zero.
type suiteGate struct {
	ch   chan struct{}
	refs int
}

// acquire waits for the suite's gate for at most wait (no limit when wait is negative) and returns its release. A
// timeout is [store.ErrRetry]; a cancelled or expired ctx returns the context's error.
func (g *suiteGates) acquire(ctx context.Context, suite holdout.SuiteID, wait time.Duration) (func(), error) {
	g.mu.Lock()
	if g.m == nil {
		g.m = map[holdout.SuiteID]*suiteGate{}
	}
	e := g.m[suite]
	if e == nil {
		e = &suiteGate{ch: make(chan struct{}, 1)}
		g.m[suite] = e
	}
	e.refs++
	g.mu.Unlock()

	drop := func() {
		g.mu.Lock()
		defer g.mu.Unlock()
		e.refs--
		if e.refs == 0 {
			delete(g.m, suite)
		}
	}
	var expired <-chan time.Time
	if wait >= 0 {
		after := g.after
		if after == nil {
			after = func(d time.Duration) (<-chan time.Time, func() bool) {
				t := time.NewTimer(d)
				return t.C, t.Stop
			}
		}
		c, stop := after(wait)
		defer stop()
		expired = c
	}
	select {
	case e.ch <- struct{}{}:
		return func() {
			<-e.ch
			drop()
		}, nil
	case <-ctx.Done():
		drop()
		return nil, ctx.Err()
	case <-expired:
		drop()
		return nil, fmt.Errorf("holdout suite busy: %w", store.ErrRetry)
	}
}
