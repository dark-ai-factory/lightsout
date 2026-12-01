// Copyright 2026 The Lightsout Authors
// SPDX-License-Identifier: Apache-2.0

package union

import (
	"testing"

	"github.com/elliott-davis/lightsout/internal/candidate"
)

func rejectOf(code candidate.Code, detail string) *candidate.MatrixRejectError {
	return &candidate.MatrixRejectError{Legs: map[candidate.Leg]*candidate.RejectError{
		candidate.Legs()[0]: {Reasons: []candidate.Reason{{Code: code, Detail: detail}}},
	}}
}

func TestRejectionsOf_UnsatDetailKeepsOnlyStaticCodes(t *testing.T) { // PIP-5, SEC-11
	t.Parallel()
	got := rejectionsOf(rejectOf(candidate.CodeUnsatisfiableExtreme, "unaccepted-prerequisite,evil`name"))
	if len(got) != 1 || got[0].Detail != "unaccepted-prerequisite" {
		t.Errorf("rejections = %+v, want only the static code", got)
	}
	got = rejectionsOf(rejectOf(candidate.CodeUnsatisfiableExtreme, "conflicts-with-accepted-switch,conflicts-with-prerequisite"))
	if len(got) != 1 || got[0].Detail != "conflicts-with-accepted-switch,conflicts-with-prerequisite" {
		t.Errorf("rejections = %+v, want both static codes", got)
	}
}

func TestRejectionsOf_OtherCodeHasNoDetail(t *testing.T) { // SEC-11
	t.Parallel()
	got := rejectionsOf(rejectOf(candidate.CodeUnacceptedSwitch, "unaccepted-prerequisite"))
	if len(got) != 1 || got[0].Detail != "" {
		t.Errorf("rejections = %+v, want empty detail", got)
	}
}
