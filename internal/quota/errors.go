// Copyright 2026 The Lightsout Authors
// SPDX-License-Identifier: Apache-2.0

package quota

import (
	"errors"
	"fmt"
	"time"

	"github.com/elliott-davis/lightsout/internal/forge"
)

// Errors of the package. Callers branch on them with errors.Is.
var (
	// ErrQueued means the request is over its team's quota and waits in the FIFO queue. The error is a *QueuedError.
	ErrQueued = errors.New("quota: queued")
	// ErrRateLimited means the change used up its CI runs for the hour. The error is a *RateLimitedError.
	ErrRateLimited = errors.New("quota: rate limited")
	// ErrLeaseLost means the grant is no longer the live holder: it expired, or it was released.
	ErrLeaseLost = errors.New("quota: lease lost")
	// ErrInUse means the request ID already holds a slot, so a second session for it must not start.
	ErrInUse = errors.New("quota: request already holds a slot")
	// ErrHeldElsewhere means the request ID holds a slot on another team. It is an [ErrInUse].
	ErrHeldElsewhere = fmt.Errorf("%w, on another team", ErrInUse)
	// ErrNotRunning means the scheduler is not running, or is shutting down.
	ErrNotRunning = errors.New("quota: scheduler not running")
	// ErrCorrupt means a ledger row failed its strict decode or invariants. Only that row is affected.
	ErrCorrupt = errors.New("quota: corrupt ledger row")
	// ErrInvalid means an argument is out of bounds. Nothing was read or written.
	ErrInvalid = errors.New("quota: invalid input")
)

// QueuedError is the outcome of a request that waits for a slot. The waiter is committed: asking again with the
// same key keeps its place until it is not seen for the queue TTL.
type QueuedError struct {
	Team     Team
	Resource Resource
	// Position is the 1-based place in the queue of the resource. It is 0 when Full.
	Position int
	// Limit is the team's limit for the resource.
	Limit int
	// Full means the queue is at its bound and the request was not enqueued.
	Full       bool
	RetryAfter time.Duration
}

func (e *QueuedError) Error() string {
	if e.Full {
		return fmt.Sprintf("quota: %s queue of team %q is full (limit %d)", e.Resource, string(e.Team), e.Limit)
	}
	return fmt.Sprintf("quota: %s queued for team %q at position %d (limit %d)", e.Resource, string(e.Team), e.Position, e.Limit)
}

// Unwrap returns [ErrQueued].
func (e *QueuedError) Unwrap() error { return ErrQueued }

// RateLimitedError is the outcome of a CI trigger over the per-change hourly limit.
type RateLimitedError struct {
	Repo   forge.RepoID
	Change string
	Limit  int
	// RetryAt is when the oldest counted trigger leaves the window.
	RetryAt time.Time
}

func (e *RateLimitedError) Error() string {
	return fmt.Sprintf("quota: change %q in repo %q is over %d CI runs per hour, retry at %s",
		e.Change, string(e.Repo), e.Limit, e.RetryAt.UTC().Format(time.RFC3339))
}

// Unwrap returns [ErrRateLimited].
func (e *RateLimitedError) Unwrap() error { return ErrRateLimited }
