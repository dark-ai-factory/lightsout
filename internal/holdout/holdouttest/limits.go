// Copyright 2026 The Lightsout Authors
// SPDX-License-Identifier: Apache-2.0

package holdouttest

import (
	"context"
	"sync"
	"sync/atomic"

	"github.com/elliott-davis/lightsout/internal/holdout"
)

// Limits is a hand-written [holdout.RevisionLimits] for tests: a per-suite limit (default
// [holdout.BaseRevisionLimit]), an injectable error, a call counter and an optional hook that runs inside every call.
// It is safe for concurrent use.
type Limits struct {
	// OnCall, if set before the first call, runs at the start of every Limit call, before the value is read, so a
	// test can raise the limit between a suite's snapshot and the read of its limit.
	OnCall func(holdout.SuiteID)

	mu    sync.Mutex
	m     map[holdout.SuiteID]int
	err   error
	calls atomic.Int64
}

// Limit implements [holdout.RevisionLimits].
func (l *Limits) Limit(_ context.Context, suite holdout.SuiteID) (int, error) {
	l.calls.Add(1)
	if l.OnCall != nil {
		l.OnCall(suite)
	}
	l.mu.Lock()
	defer l.mu.Unlock()
	if l.err != nil {
		return 0, l.err
	}
	if n, ok := l.m[suite]; ok {
		return n, nil
	}
	return holdout.BaseRevisionLimit, nil
}

// Set makes Limit report n for suite. It does not validate n, so a test can feed the store an absurd value.
func (l *Limits) Set(suite holdout.SuiteID, n int) {
	l.mu.Lock()
	defer l.mu.Unlock()
	if l.m == nil {
		l.m = map[holdout.SuiteID]int{}
	}
	l.m[suite] = n
}

// SetErr makes every Limit call fail with err, or succeed again when err is nil.
func (l *Limits) SetErr(err error) {
	l.mu.Lock()
	defer l.mu.Unlock()
	l.err = err
}

// Calls returns how many times Limit was called.
func (l *Limits) Calls() int { return int(l.calls.Load()) }

// FixedLimits returns a [holdout.RevisionLimits] that reports n for every suite.
func FixedLimits(n int) holdout.RevisionLimits { return fixedLimits(n) }

type fixedLimits int

func (f fixedLimits) Limit(context.Context, holdout.SuiteID) (int, error) { return int(f), nil }
