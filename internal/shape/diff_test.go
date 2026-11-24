// Copyright 2026 The Lightsout Authors
// SPDX-License-Identifier: Apache-2.0

package shape

import (
	"strings"
	"testing"
)

func TestChangedLines(t *testing.T) { // INT-19
	t.Parallel()
	tests := []struct {
		name string
		a, b string
		want int
	}{
		{"both empty", "", "", 0},
		{"identical", "a\nb\nc\n", "a\nb\nc\n", 0},
		{"pure add", "", "a\nb\n", 2},
		{"pure delete", "a\nb\nc\n", "", 3},
		{"add at the end", "a\nb\n", "a\nb\nc\nd\n", 2},
		{"delete in the middle", "a\nb\nc\nd\n", "a\nd\n", 2},
		{"one line replaced", "a\nb\nc\n", "a\nX\nc\n", 2},
		{"interleaved", "a\nb\nc\nd\ne\n", "a\nx\nc\ny\ne\n", 4},
		{"moved block counts as delete and add", "a\nb\nc\nd\n", "c\nd\na\nb\n", 4},
		{"completely different", "a\nb\n", "x\ny\nz\n", 5},
		{"missing trailing newline differs", "a\nb", "a\nb\n", 2},
		{"trailing newline added after a line", "a\n", "a\nb\n", 1},
		{"CRLF is distinct content", "a\r\nb\r\n", "a\nb\n", 4},
		{"one CRLF line", "a\nb\nc\n", "a\nb\r\nc\n", 2},
		{"blank lines", "\n\n", "\n", 1},
		{"repeated lines", "a\na\na\n", "a\na\n", 1},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			t.Parallel()
			got, _, ok := changedLines([]byte(tt.a), []byte(tt.b), 1_000_000)
			if !ok || got != tt.want {
				t.Errorf("changedLines = %d, ok %v; want %d", got, ok, tt.want)
			}
			// The edit distance is symmetric.
			back, _, ok := changedLines([]byte(tt.b), []byte(tt.a), 1_000_000)
			if !ok || back != tt.want {
				t.Errorf("reversed = %d, ok %v; want %d", back, ok, tt.want)
			}
		})
	}
}

func TestChangedLines_LargeFileWithSmallEditIsExact(t *testing.T) { // INT-19
	t.Parallel()
	var a, b strings.Builder
	for i := range 20000 {
		line := "line " + strings.Repeat("z", i%13) + "\n"
		a.WriteString(line)
		if i == 7000 || i == 15000 {
			b.WriteString("changed\n")
			continue
		}
		b.WriteString(line)
	}
	got, spent, ok := changedLines([]byte(a.String()), []byte(b.String()), 4_000_000)
	if !ok || got != 4 {
		t.Errorf("changedLines = %d, ok %v, want 4", got, ok)
	}
	if spent > 200_000 {
		t.Errorf("spent %d steps for a 4-line edit", spent)
	}
}

func TestChangedLines_WorkCapFallsBack(t *testing.T) { // INT-19
	t.Parallel()
	var a, b strings.Builder
	for i := range 500 {
		a.WriteString("old " + strings.Repeat("o", i) + "\n")
		b.WriteString("new " + strings.Repeat("n", i) + "\n")
	}
	if _, _, ok := changedLines([]byte(a.String()), []byte(b.String()), 100); ok {
		t.Error("a cap of 100 steps cannot decide 1000 changed lines")
	}
	if _, _, ok := changedLines([]byte(a.String()), []byte(b.String()), 0); ok {
		t.Error("no budget cannot decide anything")
	}
	if got, _, ok := changedLines([]byte(a.String()), []byte(b.String()), 10_000_000); !ok || got != 1000 {
		t.Errorf("uncapped = %d, ok %v, want 1000", got, ok)
	}
}

func TestCountLines(t *testing.T) { // INT-19
	t.Parallel()
	for in, want := range map[string]int{"": 0, "a": 1, "a\n": 1, "a\nb": 2, "a\nb\n": 2, "\n": 1, "\n\n": 2} {
		if got := countLines([]byte(in)); got != want {
			t.Errorf("countLines(%q) = %d, want %d", in, got, want)
		}
	}
}
