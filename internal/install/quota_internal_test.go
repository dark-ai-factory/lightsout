// Copyright 2026 The Lightsout Authors
// SPDX-License-Identifier: Apache-2.0

package install

import (
	"strings"
	"testing"
)

func TestPrintableASCII(t *testing.T) { // COST-2
	t.Parallel()
	for _, tc := range []struct {
		name string
		in   string
		want bool
	}{
		{"digits", "123456789", true},
		{"slug", "acme/widgets", true},
		{"empty", "", false},
		{"space", "a b", false},
		{"tab", "a\tb", false},
		{"non-ASCII", "café", false},
		{"control", "a\x01", false},
		{"delete", "a\x7f", false},
		{"at the limit", strings.Repeat("a", 256), true},
		{"over the limit", strings.Repeat("a", 257), false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			if got := printableASCII(tc.in, 256); got != tc.want {
				t.Errorf("printableASCII(%q) = %v, want %v", tc.in, got, tc.want)
			}
		})
	}
}
