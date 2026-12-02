// Copyright 2026 The Lightsout Authors
// SPDX-License-Identifier: Apache-2.0

package holdout_test

import (
	"errors"
	"testing"
	"time"

	"github.com/elliott-davis/lightsout/internal/holdout"
)

func TestCheckAppendOnly_PassOnlyOnLastAttempt(t *testing.T) { // PIP-15, INT-9, SEC-11
	t.Parallel()
	at := time.Date(2026, 11, 30, 12, 0, 0, 0, time.UTC)
	att := func(n int) holdout.AttemptState {
		return holdout.AttemptState{Number: n, Assignment: "a", Opened: true, Session: "s", ReportBy: at.Add(time.Hour)}
	}
	with := func(a holdout.AttemptState, o *holdout.Outcome) holdout.AttemptState {
		a.Outcome = o
		return a
	}
	pass := &holdout.Outcome{Passed: true}
	fail := &holdout.Outcome{Passed: false, FailedScenarios: []string{"SC-1"}}
	cases := []struct {
		name          string
		before, after *holdout.State
		conflict      bool
	}{
		{"pass on the last attempt", runWith(att(1)), runWith(with(att(1), pass)), false},
		{"pass on an earlier attempt", runWith(att(1), att(2)), runWith(with(att(1), pass), att(2)), true},
		{"failure on an earlier attempt", runWith(att(1), att(2)), runWith(with(att(1), fail), att(2)), false},
		{"pass naming failed scenarios", runWith(att(1)), runWith(with(att(1), &holdout.Outcome{Passed: true, FailedScenarios: []string{"SC-1"}})), true},
		{"pass on attempt 1 with attempt 2 appended", runWith(att(1)), runWith(with(att(1), pass), func() holdout.AttemptState {
			a := att(2)
			a.Opened, a.Session, a.ReportBy = false, "", time.Time{}
			return a
		}()), true},
		{"existing pass stays valid after an append", runWith(with(att(1), pass)), runWith(with(att(1), pass), func() holdout.AttemptState {
			a := att(2)
			a.Opened, a.Session, a.ReportBy = false, "", time.Time{}
			return a
		}()), false},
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
