// Copyright 2026 The Lightsout Authors
// SPDX-License-Identifier: Apache-2.0

package holdout_test

import (
	"errors"
	"testing"
	"time"

	"github.com/elliott-davis/lightsout/internal/holdout"
)

// runWith returns a state with one run holding the given attempts.
func runWith(attempts ...holdout.AttemptState) *holdout.State {
	return &holdout.State{Runs: map[string]*holdout.RunState{"run-1": {Attempts: attempts}}}
}

func TestCheckAppendOnly_Release(t *testing.T) { // PIP-15, SEC-6
	t.Parallel()
	at := time.Date(2026, 11, 30, 12, 0, 0, 0, time.UTC)
	opened := holdout.AttemptState{Number: 1, Assignment: "a", Opened: true, Session: "s", ReportBy: at.Add(time.Hour)}
	released := opened
	released.Released, released.ReleasedAt = holdout.ReleaseFenced, at
	cases := []struct {
		name          string
		before, after *holdout.State
		conflict      bool
	}{
		{"open to released", runWith(opened), runWith(released), false},
		{"released stays", runWith(released), runWith(released), false},
		{"release cleared", runWith(released), runWith(opened), true},
		{"cause changed", runWith(released), runWith(func() holdout.AttemptState { a := released; a.Released = holdout.ReleaseUnavailable; return a }()), true},
		{"time changed", runWith(released), runWith(func() holdout.AttemptState { a := released; a.ReleasedAt = at.Add(time.Second); return a }()), true},
		{"released and abandoned in one write", runWith(opened), runWith(func() holdout.AttemptState { a := released; a.Abandoned = true; return a }()), true},
		{"released and recorded in one write", runWith(opened), runWith(func() holdout.AttemptState {
			a := released
			a.Outcome = &holdout.Outcome{Passed: true}
			return a
		}()), true},
		{"born released", &holdout.State{}, runWith(released), true},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			err := holdout.CheckAppendOnly(tc.before, tc.after)
			if tc.conflict != errors.Is(err, holdout.ErrConflict) {
				t.Errorf("CheckAppendOnly = %v, want conflict=%v", err, tc.conflict)
			}
		})
	}
}
