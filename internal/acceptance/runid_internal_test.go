// Copyright 2026 The Lightsout Authors
// SPDX-License-Identifier: Apache-2.0

package acceptance

import (
	"regexp"
	"strings"
	"testing"
)

func TestRunIDOf_PublicInputsOnly(t *testing.T) { // SEC-11, PIP-15
	t.Parallel()
	contains := []string{strings.Repeat("a", 40), strings.Repeat("b", 40)}
	base := runIDOf("node-1", "plan-r1", 2, 3, contains)
	if !regexp.MustCompile(`^acc-[0-9a-f]{40}$`).MatchString(base) {
		t.Fatalf("run ID %q has the wrong shape", base)
	}
	if again := runIDOf("node-1", "plan-r1", 2, 3, contains); again != base {
		t.Errorf("run ID is not deterministic: %q then %q", base, again)
	}
	for name, got := range map[string]string{
		"node":          runIDOf("node-2", "plan-r1", 2, 3, contains),
		"plan revision": runIDOf("node-1", "plan-r2", 2, 3, contains),
		"suite number":  runIDOf("node-1", "plan-r1", 3, 3, contains),
		"seq":           runIDOf("node-1", "plan-r1", 2, 4, contains),
		"contains":      runIDOf("node-1", "plan-r1", 2, 3, []string{contains[0]}),
	} {
		if got == base {
			t.Errorf("run ID does not change with the %s", name)
		}
	}
	if swapped := runIDOf("node-1", "plan-r1", 2, 3, []string{contains[1], contains[0]}); swapped != base {
		t.Errorf("run ID depends on the order of the merge set: %q vs %q", swapped, base)
	}
}
