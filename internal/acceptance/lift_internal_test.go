// Copyright 2026 The Lightsout Authors
// SPDX-License-Identifier: Apache-2.0

package acceptance

import (
	"context"
	"errors"
	"fmt"
	"regexp"
	"testing"

	"github.com/elliott-davis/lightsout/internal/holdout"
	"github.com/elliott-davis/lightsout/internal/intake"
)

var hex64 = regexp.MustCompile(`^[0-9a-f]{64}$`)

func TestBlockRevision(t *testing.T) { // PIP-15, SEC-10
	t.Parallel()
	b := runnerBlock{RunID: "acc-1", Attempt: 3}
	base := blockRevision("node", "r1", 7, b)
	if !hex64.MatchString(base) || base != blockRevision("node", "r1", 7, b) {
		t.Fatalf("revision %q is not 64 lowercase hex digits, or not deterministic", base)
	}
	for name, other := range map[string]string{
		"node":    blockRevision("node2", "r1", 7, b),
		"repo":    blockRevision("node", "r2", 7, b),
		"issue":   blockRevision("node", "r1", 8, b),
		"run":     blockRevision("node", "r1", 7, runnerBlock{RunID: "acc-2", Attempt: 3}),
		"attempt": blockRevision("node", "r1", 7, runnerBlock{RunID: "acc-1", Attempt: 2}),
		// Length prefixes keep field boundaries apart.
		"shifted": blockRevision("nod", "er1", 7, b),
	} {
		if other == base {
			t.Errorf("a different %s gives the same revision", name)
		}
	}
	if d := differentBlockRevision("node", base); d == base || !hex64.MatchString(d) {
		t.Errorf("differentBlockRevision = %q", d)
	}
	if d := differentBlockRevision("node", ""); d == differentBlockRevision("node2", "") {
		t.Error("differentBlockRevision ignores the node")
	}
}

func TestLiveConfirms(t *testing.T) { // INT-9, SEC-10
	t.Parallel()
	view := intake.PlanView{Intent: &intake.ApprovedIntent{Revision: "intent-2"}}
	for name, tc := range map[string]struct {
		live holdout.IntentState
		view intake.PlanView
		want bool
	}{
		"confirmed":              {holdout.IntentState{Approved: "intent-2"}, view, true},
		"pending":                {holdout.IntentState{Approved: "intent-2", Pending: true}, view, false},
		"another approval":       {holdout.IntentState{Approved: "intent-1"}, view, false},
		"the view has no intent": {holdout.IntentState{Approved: ""}, intake.PlanView{}, false},
	} {
		if got := liveConfirms(tc.live, tc.view); got != tc.want {
			t.Errorf("%s: liveConfirms = %v, want %v", name, got, tc.want)
		}
	}
}

func TestStatusErrClass(t *testing.T) { // INT-9
	t.Parallel()
	for _, tc := range []struct {
		name string
		err  error
		want string
	}{
		{"denied", fmt.Errorf("holdout status: %w", holdout.ErrDenied), "denied"},
		{"intent unavailable", fmt.Errorf("holdout status: %w", holdout.ErrIntentUnavailable), "intent-unavailable"},
		{"canceled", context.Canceled, "canceled"},
		{"deadline", context.DeadlineExceeded, "canceled"},
		{"other", errors.New("x"), "other"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			if got := statusErrClass(tc.err); got != tc.want {
				t.Errorf("statusErrClass = %q, want %q", got, tc.want)
			}
		})
	}
}
