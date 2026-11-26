// Copyright 2026 The Lightsout Authors
// SPDX-License-Identifier: Apache-2.0

package loop

import (
	"errors"
	"fmt"
	"time"

	"github.com/elliott-davis/lightsout/internal/authz"
)

// Dead-letter reason codes. They are short, fixed and never contain error text, because they are stored and shown
// to operators and error text may derive from untrusted input (SEC-1).
const (
	ReasonMaxAttempts = "max-attempts"  // transient failures used every attempt
	ReasonDenied      = "denied"        // a real authorization denial
	ReasonRefused     = "refused"       // a command was refused and the handler had no fallback
	ReasonInvalid     = "invalid"       // the work item or an object it names is malformed
	ReasonOutOfScope  = "out-of-scope"  // the work names a repository the install does not serve
	ReasonNoOutcome   = "no-outcome"    // a handler returned neither an Apply nor a no-op
	ReasonPanic       = "panic"         // a handler panicked
	ReasonPermanent   = "permanent"     // a permanent failure with no more specific code
	ReasonNoSubject   = "no-subject"    // a re-read names a subject with no scheduling state
	ReasonWrongForge  = "wrong-forge"   // the work item is for a forge this install does not serve
	ReasonDuplicate   = "duplicate-key" // a work key that must be fresh was taken
)

// ErrRefused marks an Apply failure that is final for this work item but not a failure of the loop: a command
// that was denied, replayed or stale. The loop rolls the transaction back and, if the [Outcome] has a Fallback,
// runs that and completes the item. Without one it dead-letters the item with [ReasonRefused].
var ErrRefused = errors.New("loop: refused")

// RetryError asks the loop to reschedule the item. A zero or negative After means the loop's own backoff with jitter.
type RetryError struct {
	After time.Duration
	// Deferred marks a deferral (a rate-limit turn, a halt): the item is waiting, not failing, so the loop writes it
	// with [store.Txn.Defer], does not count it toward MaxAttempts and never dead-letters on it.
	Deferred bool
	Err      error
}

func (r *RetryError) Error() string {
	if r.Err == nil {
		return "loop: retry"
	}
	return fmt.Sprintf("loop: retry: %v", r.Err)
}

// Unwrap returns the cause.
func (r *RetryError) Unwrap() error { return r.Err }

// PermanentError says retrying cannot help. The loop dead-letters the item with Code, which must be a short fixed
// reason code and never error text.
type PermanentError struct {
	Code string
	Err  error
}

func (p *PermanentError) Error() string {
	if p.Err == nil {
		return "loop: permanent: " + p.Code
	}
	return fmt.Sprintf("loop: permanent: %s: %v", p.Code, p.Err)
}

// Unwrap returns the cause.
func (p *PermanentError) Unwrap() error { return p.Err }

// Permanent returns a [PermanentError] with the given code.
func Permanent(code string, err error) error { return &PermanentError{Code: code, Err: err} }

// TransientDenial reports whether a denial must be retried rather than treated as final. A denial is final only
// when it is a real one: a [authz.DeniedError] whose whole error tree is the denial itself. A denial wrapping or
// joined with another error means the check could not run (a role lookup failed, [authz.ReasonRoleError]) or the
// denial could not be audited, so nothing final was decided and the item must run again.
func TransientDenial(err error) bool {
	var de *authz.DeniedError
	if !errors.As(err, &de) {
		return false
	}
	if de.Reason == authz.ReasonRoleError {
		return true
	}
	for _, leaf := range leaves(err) {
		if !errors.Is(leaf, authz.ErrDenied) {
			return true
		}
	}
	return false
}

// leaves flattens err's wrap and join tree to its leaf errors. A [authz.DeniedError] is one leaf-equivalent: its
// own unwrap target (ErrDenied) is the denial.
func leaves(err error) []error {
	if err == nil {
		return nil
	}
	if _, ok := err.(*authz.DeniedError); ok { //nolint:errorlint // this very node is the denial, not something wrapping one
		return []error{err}
	}
	var out []error
	switch e := err.(type) { //nolint:errorlint // the unwrap tree is walked by hand, one node at a time
	case interface{ Unwrap() []error }:
		for _, c := range e.Unwrap() {
			out = append(out, leaves(c)...)
		}
		return out
	case interface{ Unwrap() error }:
		if c := e.Unwrap(); c != nil {
			return leaves(c)
		}
	}
	return []error{err}
}
