// Copyright 2026 The Lightsout Authors
// SPDX-License-Identifier: Apache-2.0

package markdown_test

import (
	"strconv"
	"strings"
	"testing"
	"unicode/utf8"

	"github.com/elliott-davis/lightsout/internal/markdown"
)

var hostile = []string{
	"@user", "@org/team", "<img src=x>", "[a](https://e)", "`x`", "::error::", "#12", "www.e", "a|b", "a\nb", "a\u202eb",
}

func TestEscape_HostileStringsLoseTheirMeaning(t *testing.T) {
	t.Parallel()
	bad := []string{"@", "<", ">", "](", "`", "::", "#", "www.", "|", "\n", "\u202e", "://"}
	for _, in := range hostile {
		got := markdown.Escape(in, 200)
		for _, b := range bad {
			if strings.Contains(got, b) {
				t.Errorf("Escape(%q) = %q still contains %q", in, got, b)
			}
		}
	}
}

func TestCode_CannotBeClosedEarly(t *testing.T) {
	t.Parallel()
	for _, in := range append([]string{"a`b", "``", "`\n`", ""}, hostile...) {
		got := markdown.Code(in, 200)
		if !strings.HasPrefix(got, "`") || !strings.HasSuffix(got, "`") || strings.Count(got, "`") != 2 {
			t.Errorf("Code(%q) = %q is not exactly one code span", in, got)
		}
	}
	if got := markdown.Code("", 10); got != "`(empty)`" {
		t.Errorf("Code(\"\") = %q", got)
	}
}

func TestFitGroups_FitsUnchanged(t *testing.T) {
	t.Parallel()
	got, err := markdown.FitGroups([]string{"a\n", "b\n"}, 4, "rows")
	if err != nil || got != "a\nb\n" {
		t.Fatalf("got %q, %v", got, err)
	}
}

func TestFitGroups_NeverCutsInsideAGroupMultibyteAtLimit(t *testing.T) {
	t.Parallel()
	groups := []string{"€€€\n", "𝄞𝄞\n", "€€€\n", "𝄞𝄞\n", "z\n"}
	total := 0
	for _, g := range groups {
		total += len(g)
	}
	// Exact limit: everything fits. One under: groups are dropped, never split.
	got, err := markdown.FitGroups(groups, total, "rows")
	if err != nil || got != strings.Join(groups, "") {
		t.Fatalf("exact limit: got %q, %v", got, err)
	}
	for limit := 1; limit <= total; limit++ {
		got, err := markdown.FitGroups(groups, limit, "rows")
		if err != nil {
			continue
		}
		if len(got) > limit || !utf8.ValidString(got) {
			t.Fatalf("limit %d: got %d bytes, valid=%v", limit, len(got), utf8.ValidString(got))
		}
		if limit < total {
			body, trailer, ok := strings.Cut(got, "\n\n_")
			if !ok {
				t.Fatalf("limit %d: no trailer in %q", limit, got)
			}
			kept := 0
			for _, g := range groups {
				if !strings.HasPrefix(body[kept:], g) {
					break
				}
				kept += len(g)
			}
			if kept != len(body) {
				t.Fatalf("limit %d: body %q is not whole groups", limit, body)
			}
			dropped := len(groups) - strings.Count(body, "\n")
			if want := "_" + strconv.Itoa(dropped) + " more rows not shown._\n"; "_"+trailer != want {
				t.Fatalf("limit %d: trailer %q, want %q", limit, "_"+trailer, want)
			}
		}
	}
}

func TestFitGroups_NoGroupFitsIsAnError(t *testing.T) {
	t.Parallel()
	if _, err := markdown.FitGroups([]string{strings.Repeat("x", 100) + "\n"}, 50, "rows"); err == nil {
		t.Fatal("want an error")
	}
}

func TestFitLines_DropsWholeLines(t *testing.T) {
	t.Parallel()
	l := strings.Repeat("a", 20)
	got, err := markdown.FitLines(l+"\n"+l+"\n"+l+"\n", 55, "lines")
	if err != nil {
		t.Fatal(err)
	}
	if want := l + "\n\n\n_2 more lines not shown._\n"; got != want {
		t.Fatalf("got %q, want %q", got, want)
	}
}

func TestFitGroupsSkipping_SkipsOnlyTheGroupsThatDoNotFit(t *testing.T) {
	t.Parallel()
	small := "- a\n"
	huge := strings.Repeat("x", 500) + "\n"
	got, err := markdown.FitGroupsSkipping([]string{huge, small, huge, "- b\n"}, 200, "entries")
	if err != nil {
		t.Fatal(err)
	}
	if want := "- a\n- b\n\n\n_2 more entries not shown._\n"; got != want {
		t.Errorf("got %q, want %q", got, want)
	}
	if len(got) > 200 {
		t.Errorf("%d bytes", len(got))
	}
	// Everything fitting is returned unchanged, and nothing fitting is an error.
	if got, err = markdown.FitGroupsSkipping([]string{small, "- b\n"}, 200, "entries"); err != nil || got != "- a\n- b\n" {
		t.Errorf("fits: %q, %v", got, err)
	}
	if _, err = markdown.FitGroupsSkipping([]string{huge, huge}, 200, "entries"); err == nil {
		t.Error("no group fits, but there was no error")
	}
}

func TestCodeWhole_NeverCuts(t *testing.T) {
	t.Parallel()
	got := markdown.CodeWhole(strings.Repeat("#", 2000) + "TAIL")
	if !strings.Contains(got, "TAIL") || strings.Contains(got, "…") {
		t.Errorf("cut: %q", got[len(got)-20:])
	}
	if got := markdown.CodeWhole(""); got != "`(empty)`" {
		t.Errorf("empty: %q", got)
	}
}
