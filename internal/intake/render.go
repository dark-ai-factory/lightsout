// Copyright 2026 The Lightsout Authors
// SPDX-License-Identifier: Apache-2.0

package intake

import (
	"fmt"
	"slices"
	"strconv"
	"strings"

	"github.com/elliott-davis/lightsout/internal/markdown"
)

// Escape limits for text shown in the factory's comments. Everything that came from an issue, a comment or a draft
// is escaped (internal/markdown) and bounded: it can not mention anyone, link anywhere or close a code span.
const (
	escSummary = 30000
	escTitle   = 600
	escPath    = 1200
	escLogin   = 200
	escDetail  = 4000
)

// markerLine is the first line of every receipt. A receipt is recognized by its marker and its exact text, so a
// comment that merely quotes or imitates it is not mistaken for one.
func markerLine(marker string) string { return "<!-- lightsout:intake:" + marker + " -->" }

// newReceipt wraps content as a receipt of the issue.
func newReceipt(node string, seq int, kind, content string) receipt {
	m := receiptMarker(node, seq, kind, content)
	return receipt{Marker: m, Kind: kind, Seq: seq, Body: markerLine(m) + "\n" + content}
}

func fence(command string) string { return "```\n" + command + "\n```\n" }

func renderQuestions(questions []string) string {
	var b strings.Builder
	b.WriteString("**Lightsout needs more information to classify this idea.**\n\n")
	for i, q := range questions {
		fmt.Fprintf(&b, "%d. %s\n", i+1, markdown.Escape(q, escSummary/len(questions)))
	}
	b.WriteString("\nReply on this issue and Lightsout will look again.\n")
	return b.String()
}

func renderRelated(rs []related) string {
	if len(rs) == 0 {
		return ""
	}
	parts := make([]string, 0, len(rs))
	for _, r := range rs {
		label := r.Relation
		if r.IsPR {
			label += ", pull request"
		}
		parts = append(parts, fmt.Sprintf("#%d (%s)", r.Number, label))
	}
	return "- Related: " + strings.Join(parts, ", ") + "\n"
}

func renderPaths(paths []string) string {
	var b strings.Builder
	b.WriteString("- Affected paths:\n")
	for _, p := range sortedUnique(paths) {
		b.WriteString("  - " + markdown.Code(p, escPath) + "\n")
	}
	return b.String()
}

func renderNotes(notes []note) string { return renderNotesShowing(notes, maxReasonPaths) }

// renderNotesShowing is [renderNotes] naming at most show paths of each note, and how many more there are.
func renderNotesShowing(notes []note, show int) string {
	var b strings.Builder
	for _, n := range notes {
		switch n.Code {
		case noteProtected:
			b.WriteString("\nNote: these paths are protected, so changing them is a contract change, and activating it needs approval by a contract owner later: ")
		case noteReadOnly:
			b.WriteString("\nNote: these paths are read-only, so changing them needs approval by a path owner when the change is verified (CON-7): ")
		}
		shown := n.Paths[:min(show, len(n.Paths))]
		codes := make([]string, len(shown))
		for i, p := range shown {
			codes[i] = markdown.Code(p, escPath)
		}
		b.WriteString(strings.Join(codes, ", "))
		if hidden := max(n.Total, len(n.Paths)) - len(shown); hidden > 0 {
			fmt.Fprintf(&b, " (%d more paths not shown)", hidden)
		}
		b.WriteString("\n")
	}
	return b.String()
}

// renderIdea is the proposal comment of an idea: the summary, the type, the paths, the related issues and the
// exact command that confirms it.
func renderIdea(p *proposal, notes []note) string {
	var b strings.Builder
	b.WriteString("**Lightsout classification proposal**\n\n")
	b.WriteString(markdown.Escape(p.Summary, escSummary) + "\n\n")
	b.WriteString("- Type: " + markdown.Code(p.Type, 32) + "\n")
	b.WriteString(renderPaths(p.Paths))
	b.WriteString(renderRelated(p.Related))
	b.WriteString(renderNotes(notes))
	b.WriteString("\nTo confirm, post exactly this command as a comment of its own:\n\n")
	b.WriteString(fence("/lightsout " + VerbConfirm + " " + p.Revision))
	b.WriteString("\nEditing the issue or replying changes the input and withdraws this proposal.\n")
	return b.String()
}

// subsets returns every non-empty subset of 1..n, as ascending index lists, ordered by size and then
// lexicographically by indexes.
func subsets(n int) [][]int {
	var out [][]int
	for mask := 1; mask < 1<<n; mask++ {
		var s []int
		for i := range n {
			if mask&(1<<i) != 0 {
				s = append(s, i+1)
			}
		}
		out = append(out, s)
	}
	slices.SortFunc(out, func(a, b []int) int {
		if len(a) != len(b) {
			return len(a) - len(b)
		}
		return slices.Compare(a, b)
	})
	return out
}

// renderSplit is the proposal comment of a split: the children and, for every non-empty subset, the command that
// keeps exactly those children.
func renderSplit(p *proposal, notes []note) string {
	var b strings.Builder
	b.WriteString("**Lightsout split proposal**\n\n")
	b.WriteString(markdown.Escape(p.Summary, escSummary/2) + "\n\n")
	if len(p.Paths) > 0 {
		b.WriteString(renderPaths(p.Paths))
	}
	b.WriteString(renderRelated(p.Related))
	fmt.Fprintf(&b, "This idea is proposed as %d separate issues:\n\n", len(p.Children))
	for i, c := range p.Children {
		// The summary is shown as it is published on the child (see sendChild), so the ideator confirms what is created.
		fmt.Fprintf(&b, "%d. %s: %s\n", i+1, markdown.Escape(c.Title, escTitle), markdown.Escape(c.Summary, escSummary))
		b.WriteString("   - Affected paths:\n")
		for _, path := range sortedUnique(c.Paths) {
			b.WriteString("     - " + markdown.Code(path, escPath) + "\n")
		}
	}
	b.WriteString(renderNotes(notes))
	b.WriteString("\nChoose which children to create by posting exactly one of these commands as a comment of its own. " +
		"Nothing is created until you do.\n\n<details>\n<summary>Choices</summary>\n\n")
	for _, s := range subsets(len(p.Children)) {
		titles := make([]string, len(s))
		for i, idx := range s {
			titles[i] = strconv.Itoa(idx) + ". " + markdown.Escape(p.Children[idx-1].Title, escTitle)
		}
		b.WriteString("Keep: " + strings.Join(titles, "; ") + "\n\n")
		b.WriteString(fence("/lightsout " + VerbDecide + " " + p.Revision + " " + ChoiceDigest(p.Revision, s)))
		b.WriteString("\n")
	}
	b.WriteString("</details>\n\nEditing the issue or replying changes the input and withdraws this proposal.\n")
	return b.String()
}

// refusalBudget is the room for the text of a refusal in a comment: the receipt adds its marker line to it.
const refusalBudget = maxCommentBytes - 128

// renderRefusal says, with the fixed text of each code, why the idea can not be built as it stands. It always fits a
// comment: when the full text is too long, fewer of the listed paths are shown (and how many more there are), and
// every code with its unblock text stays.
func renderRefusal(reasons []reason, notes []note) string {
	for show := maxReasonPaths; show > 0; show /= 2 {
		if out := renderRefusalShowing(reasons, notes, show); len(out) <= refusalBudget {
			return out
		}
	}
	return renderRefusalShowing(reasons, notes, 0)
}

func renderRefusalShowing(reasons []reason, notes []note, show int) string {
	var b strings.Builder
	b.WriteString("**Lightsout can not take this idea as it stands.**\n\n")
	for _, r := range reasons {
		fmt.Fprintf(&b, "- %s: %s\n", markdown.Code(r.Code, 64), unblockText(r.Code))
		if r.Code == codeInfeasible && r.Detail != "" {
			b.WriteString("  - " + markdown.Escape(r.Detail, escDetail) + "\n")
			continue
		}
		shown := r.Paths[:min(show, len(r.Paths))]
		for _, p := range shown {
			b.WriteString("  - " + markdown.Code(p, escPath) + "\n")
		}
		if len(shown) < len(r.Paths) {
			fmt.Fprintf(&b, "  - %d more paths not shown\n", max(r.Total, len(r.Paths))-len(shown))
		}
		b.WriteString("  - " + markdown.Escape(r.Detail, escDetail) + "\n")
	}
	b.WriteString(renderNotesShowing(notes, show))
	b.WriteString("\nReply on this issue once that is sorted out and Lightsout will look again.\n")
	return b.String()
}
