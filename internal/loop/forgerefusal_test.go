// Copyright 2026 The Lightsout Authors
// SPDX-License-Identifier: Apache-2.0

package loop_test

import (
	"context"
	"errors"
	"fmt"
	"io"
	"net"
	"testing"

	"github.com/elliott-davis/lightsout/internal/forge"
	"github.com/elliott-davis/lightsout/internal/loop"
	"github.com/elliott-davis/lightsout/internal/store"
)

// detailError is a bare detail: a plain error with no wrapped cause, like a response body summary.
type detailError struct{}

func (detailError) Error() string { return "detail" }

// otherError stands in for an adapter's APIError: a plain struct error that is no sentinel.
type otherError struct{ code int }

func (e otherError) Error() string { return fmt.Sprintf("status %d", e.code) }

func TestForgeRefusal_Classification(t *testing.T) { // PIP-2, SEC-3
	t.Parallel()
	tests := []struct {
		name   string
		err    error
		reason string
		ok     bool
	}{
		{"nil", nil, "", false},
		{"not found with detail", fmt.Errorf("github: op: %w: %w", forge.ErrNotFound, detailError{}), loop.ReasonForgeNotFound, true},
		{"forbidden wrapped", fmt.Errorf("re-read: %w", fmt.Errorf("label: %w", forge.ErrForbidden)), loop.ReasonForgeForbidden, true},
		{"invalid", fmt.Errorf("x: %w", forge.ErrInvalid), loop.ReasonForgeInvalid, true},
		{"unsupported", fmt.Errorf("x: %w", forge.ErrUnsupported), loop.ReasonForgeUnsupported, true},
		{"forbidden outranks not found", errors.Join(forge.ErrNotFound, forge.ErrForbidden), loop.ReasonForgeForbidden, true},
		{"refusal plus bare detail", errors.Join(forge.ErrForbidden, detailError{}), loop.ReasonForgeForbidden, true},
		{
			"refusal joined with an unknown lookup failure",
			errors.Join(fmt.Errorf("x: %w", forge.ErrInvalid), fmt.Errorf("look up commit: %w", otherError{500})),
			"", false,
		},
		{"forbidden plus incomplete", errors.Join(forge.ErrForbidden, forge.ErrIncomplete), "", false},
		{"conflict", fmt.Errorf("x: %w", forge.ErrConflict), "", false},
		{"rate limit error", &forge.RateLimitError{}, "", false},
		{"retry error around forbidden", &loop.RetryError{Err: forge.ErrForbidden}, "", false},
		{"store retry", errors.Join(forge.ErrForbidden, store.ErrRetry), "", false},
		{"lease lost", errors.Join(forge.ErrForbidden, store.ErrLeaseLost), "", false},
		{"canceled", fmt.Errorf("x: %w: %w", forge.ErrForbidden, context.Canceled), "", false},
		{"deadline", fmt.Errorf("x: %w: %w", forge.ErrForbidden, context.DeadlineExceeded), "", false},
		{"forbidden joined with an io error", errors.Join(forge.ErrForbidden, io.ErrUnexpectedEOF), "", false}, // SEC-3
		{"forbidden joined with a network error", errors.Join(forge.ErrForbidden, &net.OpError{Op: "read", Err: errors.New("reset")}), "", false},
		{"plain error", errors.New("boom"), "", false},
		{"detail alone", detailError{}, "", false},
	}
	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			reason, ok := loop.ForgeRefusal(tc.err)
			if reason != tc.reason || ok != tc.ok {
				t.Fatalf("ForgeRefusal = %q, %v, want %q, %v", reason, ok, tc.reason, tc.ok)
			}
		})
	}
}
