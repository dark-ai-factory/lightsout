// Copyright 2026 The Lightsout Authors
// SPDX-License-Identifier: Apache-2.0

package forge

import (
	"context"
	"errors"
	"fmt"
	"time"
)

// Sentinel errors. Adapters wrap them with context, and callers match them with [errors.Is].
var (
	// ErrNotFound means the object does not exist, or is not visible to the caller.
	ErrNotFound = errors.New("forge: not found")
	// ErrForbidden means the caller is not allowed to do this. Pusher scoping denials are ErrForbidden (SEC-2, SEC-3).
	ErrForbidden = errors.New("forge: forbidden")
	// ErrConflict means a compare-and-swap lost: a stale parent or head SHA.
	ErrConflict = errors.New("forge: conflict")
	// ErrTooLarge means a size or entry-count limit was exceeded.
	ErrTooLarge = errors.New("forge: too large")
	// ErrIncomplete means the forge could not return a complete answer. Consumers block.
	ErrIncomplete = errors.New("forge: incomplete result")
	// ErrSymlink means a path has a symlink in one of its components.
	ErrSymlink = errors.New("forge: symlink in path")
	// ErrInvalid means the input is malformed: an empty change, a duplicate path, a delete of a missing file.
	ErrInvalid = errors.New("forge: invalid input")
	// ErrUnsupported means the forge or the object does not support the operation, such as opening a gitlink.
	ErrUnsupported = errors.New("forge: unsupported")
	// ErrRateLimited is wrapped by [RateLimitError].
	ErrRateLimited = errors.New("forge: rate limited")
)

// RateLimitError says the forge asked the caller to back off.
type RateLimitError struct {
	RetryAfter time.Duration
}

func (e *RateLimitError) Error() string {
	return fmt.Sprintf("forge: rate limited, retry after %s", e.RetryAfter)
}

// Unwrap lets errors.Is(err, ErrRateLimited) match.
func (e *RateLimitError) Unwrap() error { return ErrRateLimited }

// UnresolvedPushError says a push may or may not have moved its ref: the caller resolves where the ref is by reading
// it. It matches [ErrIncomplete] only, never Cause, so it is never a refusal ([IsPushRefusal]).
type UnresolvedPushError struct {
	// Commit is the commit the push tried to move the ref to.
	Commit string
	// Cause says why the outcome is unknown. It is for the message and is not matched by errors.Is.
	Cause error
}

func (e *UnresolvedPushError) Error() string {
	cause := "unknown"
	if e.Cause != nil {
		cause = e.Cause.Error()
	}
	return fmt.Sprintf("forge: push of commit %s unresolved: %s", e.Commit, cause)
}

// Unwrap matches [ErrIncomplete] only.
func (e *UnresolvedPushError) Unwrap() error { return ErrIncomplete }

// IsPushRefusal reports whether err is a definitive refusal of a push: this invocation caused no ref transition. It
// walks a single chain of wrapped errors and is true only when the chain ends in one of the definitive sentinels.
// A joined error (one that wraps several), a context error, a rate limit and anything that matches [ErrIncomplete]
// are never refusals, because the push may have reached the forge.
func IsPushRefusal(err error) bool {
	for ; err != nil; err = errors.Unwrap(err) {
		switch err { //nolint:errorlint // each node is compared on its own: errors.Is would see through a join or a wrapped sentinel
		case context.Canceled, context.DeadlineExceeded, ErrIncomplete:
			return false
		case ErrConflict, ErrForbidden, ErrInvalid, ErrTooLarge, ErrSymlink, ErrNotFound, ErrUnsupported:
			return true
		}
		if _, ok := err.(*RateLimitError); ok { //nolint:errorlint // this node only: a deeper match must not decide
			return false
		}
		if _, ok := err.(interface{ Unwrap() []error }); ok {
			return false
		}
	}
	return false
}
