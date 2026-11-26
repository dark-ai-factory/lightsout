// Copyright 2026 The Lightsout Authors
// SPDX-License-Identifier: Apache-2.0

package halt

import (
	"strings"
	"testing"
)

func TestUnreachableRevision_NeverEqualsClaimedOrAState(t *testing.T) { // SEC-6
	t.Parallel()
	epoch := strings.Repeat("ab", 32)
	states := map[string]bool{}
	for g := range uint64(8) {
		r, err := Revision("inst-a", epoch, g)
		if err != nil {
			t.Fatal(err)
		}
		states[r] = true
	}
	for _, claimed := range append([]string{"", "x", strings.Repeat("0", 64)}, keys(states)...) {
		got := unreachableRevision("inst-a", claimed)
		if got == claimed {
			t.Errorf("unreachableRevision returned the claimed %q", claimed)
		}
		if states[got] {
			t.Errorf("unreachableRevision returned the revision of a state")
		}
		if !isHex64(got) {
			t.Errorf("unreachableRevision = %q, want 64 lowercase hex", got)
		}
		if again := unreachableRevision("inst-a", claimed); again != got {
			t.Errorf("unreachableRevision is not deterministic")
		}
	}
	if unreachableRevision("inst-a", "x") == unreachableRevision("inst-b", "x") {
		t.Error("unreachableRevision ignores the install ID")
	}
}

func keys(m map[string]bool) []string {
	var out []string
	for k := range m {
		out = append(out, k)
	}
	return out
}
