// Copyright 2026 The Lightsout Authors
// SPDX-License-Identifier: Apache-2.0

// Package markdown makes untrusted text safe to publish in GitHub Markdown (a check run's output, a comment) and
// fits generated Markdown into a size limit without cutting a unit in half.
package markdown

import (
	"errors"
	"fmt"
	"strings"

	"github.com/elliott-davis/lightsout/internal/yamlsafe"
)

// Escape makes untrusted text safe for one line of Markdown, a GitHub check and a CI log. It escapes everything
// yamlsafe.Escape does (control and format characters, invalid UTF-8, backslash, '#'), then escapes what GitHub
// renders specially in text that is already printable: mentions, HTML, links, code spans, tables, the "::" of a
// workflow command, and the autolinks "://" and "www.". Backslashes are already doubled, so an escaped form cannot
// be forged by input that contains it.
func Escape(s string, limit int) string { return Safe(yamlsafe.Escape(s, limit)) }

// EscapeWhole is Escape with no cut: text that is approved or acted on must be shown in full, so the limit is
// the most the escaping can ever produce (10 bytes per input byte) and the text is never truncated. Callers bound
// the size of the whole rendering instead.
func EscapeWhole(s string) string { return Escape(s, 10*len(s)+len("…")) }

// Code is [Escape] inside a code span. Escape replaces backticks, so the span cannot be closed early. An empty
// string renders as "`(empty)`".
func Code(s string, limit int) string {
	e := Escape(s, limit)
	if e == "" {
		e = "(empty)"
	}
	return "`" + e + "`"
}

// CodeWhole is [Code] built on [EscapeWhole]: it never cuts.
func CodeWhole(s string) string {
	e := EscapeWhole(s)
	if e == "" {
		e = "(empty)"
	}
	return "`" + e + "`"
}

// Safe escapes what GitHub renders specially in text that is already printable. [Escape] applies it after
// yamlsafe; call Safe alone only on text that is already free of control characters.
func Safe(s string) string {
	s = strings.NewReplacer(
		"@", `\x40`, "<", `\x3c`, ">", `\x3e`, "&", `\x26`, "`", `\x60`, "[", `\x5b`, "]", `\x5d`,
		"(", `\x28`, ")", `\x29`, "|", `\x7c`, "*", `\x2a`, "~", `\x7e`, "!", `\x21`, "::", `\x3a\x3a`,
		"://", `:\/\/`,
	).Replace(s)
	return BreakWWW(s)
}

// BreakWWW turns every "www." (ASCII, any case) into `www\.`, so GitHub does not autolink it. It compares bytes of s
// itself: lower-casing first would change the byte offsets of text such as "İ" or "Ⱥ", and so the slices taken.
func BreakWWW(s string) string {
	var b strings.Builder
	for i := 0; i < len(s); {
		if i+4 <= len(s) && asciiFoldEqual(s[i:i+4], "www.") {
			b.WriteString(s[i : i+3])
			b.WriteString(`\.`)
			i += 4
			continue
		}
		b.WriteByte(s[i])
		i++
	}
	return b.String()
}

// asciiFoldEqual compares two strings of ASCII letters and punctuation, ignoring ASCII case. want is lower case.
func asciiFoldEqual(s, want string) bool {
	for i := range len(want) {
		c := s[i]
		if c >= 'A' && c <= 'Z' {
			c += 'a' - 'A'
		}
		if c != want[i] {
			return false
		}
	}
	return true
}

// FitGroups joins groups, each a block of whole lines ending in "\n", into at most limit bytes. If everything fits
// it is returned as is. Otherwise it keeps the longest prefix of whole groups that leaves room for a trailer
// naming the N dropped groups ("N more <noun> not shown."), so a group is never cut in half. It is an error if not
// even one group fits with the trailer.
//
// It measures UTF-8 bytes. A byte count is at least the UTF-16 unit count, which is at least the rune count, so a
// result that fits in bytes fits whatever unit GitHub counts its limit in.
func FitGroups(groups []string, limit int, noun string) (string, error) {
	total := 0
	for _, g := range groups {
		total += len(g)
	}
	if total <= limit {
		return strings.Join(groups, ""), nil
	}
	best := -1
	used := 0
	for k := 1; k <= len(groups); k++ {
		used += len(groups[k-1])
		if used+len(trailer(len(groups)-k, noun)) > limit {
			break
		}
		best = k
	}
	if best < 0 {
		return "", errors.New("markdown: no group fits the limit with the trailer")
	}
	return strings.Join(groups[:best], "") + trailer(len(groups)-best, noun), nil
}

// FitGroupsSkipping is like [FitGroups], but a group that does not fit is skipped and the later groups are still
// tried, so one oversized group early in the list cannot hide the rest. The kept groups stay in their order and the
// trailer counts every omitted group. It is an error if not even one group fits with the trailer.
func FitGroupsSkipping(groups []string, limit int, noun string) (string, error) {
	total := 0
	for _, g := range groups {
		total += len(g)
	}
	if total <= limit {
		return strings.Join(groups, ""), nil
	}
	// The trailer is never longer than the one that counts every group, so reserving that much is safe.
	reserve := len(trailer(len(groups), noun))
	var b strings.Builder
	kept := 0
	for _, g := range groups {
		if b.Len()+len(g)+reserve <= limit {
			b.WriteString(g)
			kept++
		}
	}
	if kept == 0 {
		return "", errors.New("markdown: no group fits the limit with the trailer")
	}
	return b.String() + trailer(len(groups)-kept, noun), nil
}

func trailer(n int, noun string) string {
	return fmt.Sprintf("\n\n_%d more %s not shown._\n", n, noun)
}

// FitLines is [FitGroups] with every line of s as a group of its own. A final line without a newline gets one.
func FitLines(s string, limit int, noun string) (string, error) {
	var groups []string
	for line := range strings.SplitSeq(strings.TrimSuffix(s, "\n"), "\n") {
		groups = append(groups, line+"\n")
	}
	if s == "" {
		groups = nil
	}
	return FitGroups(groups, limit, noun)
}
