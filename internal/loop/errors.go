// Copyright 2026 The Lightsout Authors
// SPDX-License-Identifier: Apache-2.0

package loop

import (
	"context"
	"errors"
	"fmt"
	"io"
	"net"
	"time"

	"github.com/elliott-davis/lightsout/internal/authz"
	"github.com/elliott-davis/lightsout/internal/forge"
	"github.com/elliott-davis/lightsout/internal/store"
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

	ReasonForgeForbidden   = "forge-forbidden"   // the forge refused the call: the App lacks a permission
	ReasonForgeNotFound    = "forge-not-found"   // the forge does not know the object, after the not-found grace
	ReasonForgeInvalid     = "forge-invalid"     // the forge rejected the input as malformed
	ReasonForgeUnsupported = "forge-unsupported" // the forge does not support the operation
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

// ForgeRefusal reports whether err is a permanent refusal by the forge and gives the dead-letter reason for it. A
// forge that answers forbidden, invalid, unsupported or not found has decided; retrying the same call cannot change
// the answer (a missing App permission is the usual cause), and retrying it as transient hid that for ten attempts
// and then dead-lettered the item as max-attempts (SEC-3). The caller also uses it to avoid publishing a "retrying"
// status for a failure that will not be retried. A 401 maps to ErrForbidden, so it is a forbidden refusal here, and
// forbidden and not-found dead letters keep their subject dirty for the repair scan ([keepsDirty]).
//
// It is deliberately conservative. It returns false when any transient marker is anywhere in the tree (incomplete,
// rate limited, a conflict, a retry, a lost lease, a cancelled or expired context) or a [RetryError] is present,
// and when a join holds a child that is neither a refusal nor a bare detail: a lookup that failed for an unknown
// reason must not be read as the forge's final word.
func ForgeRefusal(err error) (string, bool) {
	if err == nil || hasTransientMarker(err) {
		return "", false
	}
	var retry *RetryError
	if errors.As(err, &retry) {
		return "", false
	}
	if !refusalTree(err) {
		return "", false
	}
	switch {
	case errors.Is(err, forge.ErrForbidden):
		return ReasonForgeForbidden, true
	case errors.Is(err, forge.ErrUnsupported):
		return ReasonForgeUnsupported, true
	case errors.Is(err, forge.ErrInvalid):
		return ReasonForgeInvalid, true
	case errors.Is(err, forge.ErrNotFound):
		return ReasonForgeNotFound, true
	}
	return "", false
}

func hasTransientMarker(err error) bool {
	for _, m := range []error{
		forge.ErrIncomplete, forge.ErrRateLimited, forge.ErrConflict,
		store.ErrRetry, store.ErrConflict, store.ErrLeaseLost,
		context.Canceled, context.DeadlineExceeded, io.EOF, io.ErrUnexpectedEOF,
	} {
		if errors.Is(err, m) {
			return true
		}
	}
	var ne net.Error
	return errors.As(err, &ne)
}

func isForgeRefusalSentinel(err error) bool {
	return errors.Is(err, forge.ErrForbidden) || errors.Is(err, forge.ErrUnsupported) ||
		errors.Is(err, forge.ErrInvalid) || errors.Is(err, forge.ErrNotFound)
}

// refusalTree reports whether err's tree is a forge refusal: a refusal sentinel somewhere, and under every join each
// child is a refusal itself or a bare detail.
func refusalTree(err error) bool {
	switch e := err.(type) { //nolint:errorlint // the unwrap tree is walked by hand, one node at a time
	case interface{ Unwrap() []error }:
		refused := false
		for _, c := range e.Unwrap() {
			switch {
			case c == nil:
			case refusalTree(c):
				refused = true
			case isBareDetail(c):
			default:
				return false
			}
		}
		return refused
	case interface{ Unwrap() error }:
		if c := e.Unwrap(); c != nil {
			return refusalTree(c)
		}
		return false
	}
	return isForgeRefusalSentinel(err)
}

// isBareDetail reports whether err is a plain error with no wrapped cause that is not any sentinel the loop knows.
func isBareDetail(err error) bool {
	switch err.(type) { //nolint:errorlint // only the shape of this very node matters
	case interface{ Unwrap() []error }, interface{ Unwrap() error }:
		return false
	}
	return !isForgeRefusalSentinel(err) && !hasTransientMarker(err)
}
