// Copyright 2026 The Lightsout Authors
// SPDX-License-Identifier: Apache-2.0

package loop

import (
	"math"
	"sync"
	"time"
)

// Limit is a token bucket: Burst tokens, refilled one per Every.
type Limit struct {
	Burst int
	Every time.Duration
}

// limiter is an in-memory token-bucket limiter over an injected clock. Every denial is a durable audit write of
// up to about 15 KB, so decisions are limited before they reach authorization (authz.md, "Notes for WI-10").
//
// Its memory is bounded: when it holds max buckets it first drops the ones that have refilled completely (they
// are indistinguishable from new ones), and if it is still full it refuses new keys. Failing closed under a flood
// of distinct principals is the point.
type limiter struct {
	now   func() time.Time
	burst float64
	every time.Duration
	max   int

	mu sync.Mutex
	m  map[string]bucket
}

type bucket struct {
	tokens float64
	at     time.Time
}

func newLimiter(now func() time.Time, l Limit, maxBuckets int) *limiter {
	return &limiter{now: now, burst: float64(l.Burst), every: l.Every, max: maxBuckets, m: map[string]bucket{}}
}

// projected is how long until key's next token, if everyone before it is served first: zero if there is one now,
// otherwise the time to refill what is missing, counting any debt other reservations already took. ok is false if
// the limiter is full of busy keys and cannot track a new one.
func (l *limiter) projected(key string) (time.Duration, bool) {
	l.mu.Lock()
	defer l.mu.Unlock()
	now := l.now()
	b, ok := l.m[key]
	if !ok {
		if len(l.m) >= l.max {
			l.sweep(now)
			if len(l.m) >= l.max {
				return 0, false
			}
		}
		return 0, true
	}
	if t := l.refilled(b, now); t < 1 {
		return time.Duration(math.Ceil((1 - t) * float64(l.every))), true
	}
	return 0, true
}

// take reserves one token for key, which may leave it in debt: the next caller then waits behind this one.
func (l *limiter) take(key string) {
	l.mu.Lock()
	defer l.mu.Unlock()
	now := l.now()
	b, ok := l.m[key]
	if !ok {
		b = bucket{tokens: l.burst, at: now}
	}
	b.tokens = l.refilled(b, now) - 1
	b.at = now
	l.m[key] = b
}

func (l *limiter) refilled(b bucket, now time.Time) float64 {
	if d := now.Sub(b.at); d > 0 {
		return min(l.burst, b.tokens+float64(d)/float64(l.every))
	}
	return b.tokens
}

func (l *limiter) sweep(now time.Time) {
	for k, b := range l.m {
		if l.refilled(b, now) >= l.burst {
			delete(l.m, k)
		}
	}
}
