// Copyright 2026 The Lightsout Authors
// SPDX-License-Identifier: Apache-2.0

package forge_test

import (
	"context"
	"errors"
	"fmt"
	"strings"
	"testing"
	"time"

	"github.com/elliott-davis/lightsout/internal/forge"
)

func TestRateLimitError(t *testing.T) { // INTG-1
	t.Parallel()
	err := fmt.Errorf("list: %w", &forge.RateLimitError{RetryAfter: 30 * time.Second})
	if !errors.Is(err, forge.ErrRateLimited) {
		t.Fatal("RateLimitError does not wrap ErrRateLimited")
	}
	var rl *forge.RateLimitError
	if !errors.As(err, &rl) || rl.RetryAfter != 30*time.Second {
		t.Fatalf("errors.As = %v, %+v", errors.As(err, &rl), rl)
	}
}

// Zero values must fail closed: nobody is a user, no edit state is original, and provenance nobody vouched for
// is incomplete (SEC-10, PIP-2).
func TestZeroValuesFailClosed(t *testing.T) { // SEC-10, PIP-2
	t.Parallel()
	var (
		actor  forge.Actor
		edit   forge.EditState
		prov   forge.Provenance
		review forge.Review
		commit forge.Commit
		rules  forge.BranchRules
	)
	if actor.Kind == forge.ActorUser || edit == forge.EditOriginal || prov == forge.ProvenanceComplete {
		t.Fatalf("zero values are not fail-closed: %v %v %v", actor.Kind, edit, prov)
	}
	if review.State == forge.ReviewApproved || review.Edit == forge.EditOriginal {
		t.Fatalf("a zero review reads as approved or original: %+v", review)
	}
	if rules.Enforcement != forge.EnforcementUnknown || rules.Enforcement.String() != "unknown" {
		t.Fatalf("zero rules claim an enforcement: %v", rules.Enforcement)
	}
	if commit.Verified || rules.Complete {
		t.Fatalf("a zero commit is verified or zero rules are complete: %+v %+v", commit, rules)
	}
}

func TestEnumStrings(t *testing.T) {
	t.Parallel()
	for got, want := range map[string]string{
		forge.EditEdited.String():             "edited",
		forge.EditUnknown.String():            "unknown",
		forge.ProvenanceIncomplete.String():   "incomplete",
		forge.FileModeChanged.String():        "mode_changed",
		forge.ActorApp.String():               "app",
		forge.CheckConclusion(99).String():    "unknown(99)",
		forge.QueueInGroup.String():           "in_group",
		forge.TypeLabel.String():              "label",
		forge.ReviewChangesRequested.String(): "changes_requested",
	} {
		if got != want {
			t.Errorf("String() = %q, want %q", got, want)
		}
	}
}

func TestIsPushRefusal(t *testing.T) { // SEC-2, COST-3
	t.Parallel()
	x := errors.New("x")
	sentinels := []error{forge.ErrConflict, forge.ErrForbidden, forge.ErrInvalid, forge.ErrTooLarge, forge.ErrSymlink, forge.ErrNotFound, forge.ErrUnsupported}
	for _, s := range sentinels {
		if !forge.IsPushRefusal(s) {
			t.Errorf("IsPushRefusal(%v) = false", s)
		}
	}
	tests := []struct {
		name string
		err  error
		want bool
	}{
		{"nested wrappers", fmt.Errorf("a: %w", fmt.Errorf("b: %w", forge.ErrConflict)), true},
		{"join", errors.Join(forge.ErrConflict, x), false},
		{"two verbs", fmt.Errorf("%w: %w", forge.ErrForbidden, x), false},
		{"join under wrapper", fmt.Errorf("w: %w", errors.Join(forge.ErrConflict, x)), false},
		{"unresolved with refusal cause", &forge.UnresolvedPushError{Cause: forge.ErrConflict}, false},
		{"canceled", fmt.Errorf("%w", context.Canceled), false},
		{"deadline", fmt.Errorf("%w", context.DeadlineExceeded), false},
		{"incomplete", fmt.Errorf("%w", forge.ErrIncomplete), false},
		{"rate limit", fmt.Errorf("w: %w", &forge.RateLimitError{}), false},
		{"unknown", x, false},
		{"nil", nil, false},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			t.Parallel()
			if got := forge.IsPushRefusal(tt.err); got != tt.want {
				t.Fatalf("IsPushRefusal(%v) = %v, want %v", tt.err, got, tt.want)
			}
		})
	}
}

func TestUnresolvedPushError(t *testing.T) { // SEC-2, COST-3
	t.Parallel()
	err := &forge.UnresolvedPushError{Commit: "abc", Cause: context.Canceled}
	if !errors.Is(err, forge.ErrIncomplete) {
		t.Fatal("does not match ErrIncomplete")
	}
	for _, s := range []error{context.Canceled, forge.ErrConflict, forge.ErrForbidden, forge.ErrInvalid, forge.ErrTooLarge, forge.ErrSymlink, forge.ErrNotFound, forge.ErrUnsupported} {
		if errors.Is(err, s) {
			t.Errorf("matches %v", s)
		}
	}
	if msg := err.Error(); !strings.Contains(msg, "abc") || !strings.Contains(msg, "context canceled") {
		t.Fatalf("Error() = %q", msg)
	}
}

func TestValidIssueKey(t *testing.T) { // INTG-1
	t.Parallel()
	tests := []struct {
		name string
		key  string
		want bool
	}{
		{"empty", "", false},
		{"lowercase", "abc", true},
		{"uppercase", "Abc", false},
		{"leading dash", "-abc", false},
		{"leading dot", ".abc", false},
		{"inner punctuation", "a.b_c-d", true},
		{"128 characters", strings.Repeat("a", 128), true},
		{"129 characters", strings.Repeat("a", 129), false},
		{"split key", "lightsout-split-" + strings.Repeat("ab", 32) + "-1", true},
		{"space", "a b", false},
		{"unicode", "é", false},
		{"newline", "a\nb", false},
		{"colon", "a:b", false},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			t.Parallel()
			if got := forge.ValidIssueKey(tt.key); got != tt.want {
				t.Fatalf("ValidIssueKey(%q) = %v, want %v", tt.key, got, tt.want)
			}
		})
	}
}
