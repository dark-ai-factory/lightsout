// Copyright 2026 The Lightsout Authors
// SPDX-License-Identifier: Apache-2.0

package union

import (
	"errors"
	"strings"
	"testing"
	"unicode/utf8"

	"github.com/elliott-davis/lightsout/internal/contract"
)

// TestChecksOf_ClipsToRowLimit // PIP-5, REC-1
func TestChecksOf_ClipsToRowLimit(t *testing.T) {
	t.Parallel()
	long := strings.Repeat("a", maxCheckText+50)
	out := checksOf([]contract.GateRef{{CheckID: long}})
	if len(out) == 0 {
		t.Fatal("checksOf returned nothing")
	}
	for _, c := range out {
		if len(c) > maxCheckText {
			t.Fatalf("check ID is %d bytes, want <= %d", len(c), maxCheckText)
		}
	}
	row := &scheduleRow{Stop: &lineStop{Reason: reasonRecoveryRowDamaged, FailingChecks: out}}
	if err := row.checkRecoveryFields("r"); err != nil {
		t.Fatalf("row with clipped checks is corrupt: %v", err)
	}
}

// TestStopRow_OverlongFailingCheckIsCorrupt // PIP-5, SEC-11
func TestStopRow_OverlongFailingCheckIsCorrupt(t *testing.T) {
	t.Parallel()
	row := &scheduleRow{Stop: &lineStop{Reason: reasonRecoveryRowDamaged, FailingChecks: []string{strings.Repeat("a", maxCheckText+1)}}}
	err := row.checkRecoveryFields("r")
	if err == nil {
		t.Fatal("row with an overlong failing check was accepted")
	}
	if !errors.Is(err, ErrCorrupt) {
		t.Fatalf("err = %v, want it to wrap ErrCorrupt", err)
	}
}

// TestClipText_MultibyteCutsOnRuneBoundary // PIP-5
func TestClipText_MultibyteCutsOnRuneBoundary(t *testing.T) {
	t.Parallel()
	got := clipText(strings.Repeat("é", maxCheckText), maxCheckText)
	if len(got) > maxCheckText || !utf8.ValidString(got) {
		t.Fatalf("clipText = %d bytes, valid=%v; want <= %d and valid UTF-8", len(got), utf8.ValidString(got), maxCheckText)
	}
}

// TestReceiptRejections_MultiCodeDetail // PIP-5, SEC-11
func TestReceiptRejections_MultiCodeDetail(t *testing.T) {
	t.Parallel()
	w := &receipt{}
	w.rejections(&trainRow{Rejections: []rejection{{Leg: "all-on", Code: "unsatisfiable-extreme", Detail: "conflicts-with-accepted-switch,conflicts-with-prerequisite,unaccepted-prerequisite"}}})
	want := "- all-on: unsatisfiable-extreme (conflicts-with-accepted-switch, conflicts-with-prerequisite, unaccepted-prerequisite)"
	if got := w.b.String(); !strings.Contains(got, want) {
		t.Fatalf("receipt = %q, want it to contain %q", got, want)
	}
}
