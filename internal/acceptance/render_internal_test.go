// Copyright 2026 The Lightsout Authors
// SPDX-License-Identifier: Apache-2.0

package acceptance

import (
	"fmt"
	"strconv"
	"strings"
	"testing"

	"github.com/google/go-cmp/cmp"

	"github.com/elliott-davis/lightsout/internal/holdout"
)

func testRunRow() *runRow {
	return &runRow{
		RunID: "acc-" + strings.Repeat("a", 40), Attempt: 1,
		Record: recordRow{
			SuiteRevision: "rev", IntentRevision: "intent-1", CandidateSHA: strings.Repeat("d", 40),
			ArtifactDigest: "sha256:" + strings.Repeat("e", 64), SwitchConfigDigest: "sha256:" + strings.Repeat("f", 64),
		},
	}
}

func bigFeedback() []Feedback {
	fbs := make([]Feedback, 2000)
	line := strings.Repeat("t", 10*1024)
	then := make([]string, 20)
	for j := range then {
		then[j] = line
	}
	for i := range fbs {
		fbs[i] = Feedback{ScenarioID: strings.Repeat("s", 5*1024) + strconv.Itoa(i), Expected: then, Symptom: symptomText("mismatch")}
	}
	return fbs
}

func TestRender_ReceiptsFitLimit(t *testing.T) { // PIP-15, SEC-1
	t.Parallel()
	row := testRunRow()
	// Worst-case pins: every pin at its longest, made of characters markdown escapes.
	worst := testRunRow()
	for _, p := range []*string{&worst.RunID, &worst.Record.IntentRevision, &worst.Record.CandidateSHA, &worst.Record.ArtifactDigest, &worst.Record.SwitchConfigDigest} {
		*p = strings.Repeat("@", 200)
	}
	worst.Record.SuiteRevision = holdout.Revision(strings.Repeat("|", 200))
	worstScope := strings.Repeat("n", 400)
	tight := make([]Feedback, 4000)
	for i := range tight {
		tight[i] = Feedback{ScenarioID: fmt.Sprintf("s-%04d", i), Expected: []string{"x"}, Symptom: "y"}
	}
	results := make([]ScenarioResult, 20000)
	ids := make([]string, 20000)
	prs := make([]int, 9000)
	for i := range results {
		results[i] = ScenarioResult{ScenarioID: fmt.Sprintf("s-%05d", i), Passed: true}
		ids[i] = fmt.Sprintf("s-%05d", i)
	}
	for i := range prs {
		prs[i] = 100000 + i
	}
	passed, passedWorst := *row, *worst
	passed.Results, passedWorst.Results = results, results
	cases := []struct {
		name    string
		scope   string
		event   string
		content string
		kind    string
		total   int    // items rendered when nothing is dropped
		item    string // text that starts each kept item
	}{
		{"failed", row.RunID, "failed", renderFailed(row, bigFeedback(), 1, 2), table, 2000, "| `"},
		{"blocked", row.RunID, "blocked", renderBlocked(row, bigFeedback(), 2), table, 2000, "| `"},
		{"failed worst-case pins", worst.RunID, "failed", renderFailed(worst, bigFeedback(), 1<<62, 1<<62), table, 2000, "| `"},
		{"blocked worst-case pins", worst.RunID, "blocked", renderBlocked(worst, bigFeedback(), 1<<62), table, 2000, "| `"},
		{"failed tight rows worst pins", worst.RunID, "failed", renderFailed(worst, tight, 1<<62, 1<<62), table, 4000, "| `"},
		{"blocked tight rows worst pins", worst.RunID, "blocked", renderBlocked(worst, tight, 1<<62), table, 4000, "| `"},
		{"passed", row.RunID, "passed", renderPassed(&passed), list, 20000, "`s-"},
		{"passed worst pins", worst.RunID, "passed", renderPassed(&passedWorst), list, 20000, "`s-"},
		{"wait", "node-1", "wait", renderWait(waitSuiteNotElig, ids, "node-1", "wait-"+waitSuiteNotElig), list, 20000, "`s-"},
		{"wait worst scope", worstScope, strings.Repeat("e", maxEventBytes), renderWait(waitSuiteNotElig, ids, worstScope, strings.Repeat("e", maxEventBytes)), list, 20000, "`s-"},
		{"merged without pass", "node-1", "merged", renderMergedWithoutPass(prs, "node-1", "merged"), list, 9000, "#"},
		{"merged without pass worst scope", worstScope, strings.Repeat("e", maxEventBytes), renderMergedWithoutPass(prs, worstScope, strings.Repeat("e", maxEventBytes)), list, 9000, "#"},
		{"running", row.RunID, "running", renderRunning(row, false, "", ""), whole, 0, ""},
		{"runner gone", row.RunID, "runner-gone", renderRunnerGone(row, 3), whole, 0, ""},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			body := markerLine(tc.scope, tc.event) + "\n" + tc.content
			if len(body) > maxReceiptBytes {
				t.Errorf("receipt is %d bytes, over %d", len(body), maxReceiptBytes)
			}
			wantTruncation(t, tc.kind, tc.content, tc.item, tc.total)
		})
	}
}

// Truncation kinds of a receipt's list.
const (
	table = "table" // ends with the "_N more failed scenarios not shown._" trailer
	list  = "list"  // contains ", and N more"
	whole = ""      // never truncated
)

// wantTruncation asserts the receipt says exactly how many of the total items it dropped.
func wantTruncation(t *testing.T, kind, content, item string, total int) {
	t.Helper()
	switch kind {
	case table:
		var dropped int
		cut := strings.LastIndex(content, "\n_")
		if cut < 0 {
			t.Fatalf("no trailer in the receipt")
		}
		if _, err := fmt.Sscanf(content[cut+1:], "_%d more failed scenarios not shown._\n", &dropped); err != nil || !strings.HasSuffix(content, " more failed scenarios not shown._\n") {
			t.Fatalf("trailer = %q (%v)", content[cut+1:], err)
		}
		if kept := strings.Count(content[:cut], "\n"+item); dropped == 0 || kept+dropped != total {
			t.Errorf("kept %d, dropped %d, want a positive drop and %d in all", kept, dropped, total)
		}
	case list:
		i := strings.LastIndex(content, ", and ")
		if i < 0 {
			t.Fatalf("no \", and N more\" in the receipt")
		}
		var dropped int
		if _, err := fmt.Sscanf(content[i:], ", and %d more", &dropped); err != nil {
			t.Fatalf("tail = %.40q (%v)", content[i:], err)
		}
		if kept := strings.Count(content[:i], item); dropped == 0 || kept+dropped != total {
			t.Errorf("kept %d, dropped %d, want a positive drop and %d in all", kept, dropped, total)
		}
	default:
		if strings.Contains(content, "more") {
			t.Errorf("a receipt that fits says it was cut")
		}
	}
}

func TestRender_FeedbackTableFitsWholeRows(t *testing.T) { // PIP-15, SEC-1
	t.Parallel()
	const total = 4000
	fbs := make([]Feedback, total)
	for i := range fbs {
		fbs[i] = Feedback{ScenarioID: fmt.Sprintf("s-%04d", i), Expected: []string{"x"}, Symptom: "y"}
	}
	header := "| Scenario | Expected | Symptom |\n| --- | --- | --- |\n"
	const budget = 58000
	table := feedbackTable(fbs, budget)
	if !strings.HasPrefix(table, header) {
		t.Fatalf("table does not start with the header: %.80q", table)
	}
	if n := len(table); n > budget {
		t.Errorf("table with its header is %d bytes, over %d", n, budget)
	}
	cut := strings.LastIndex(table, "\n\n_")
	if cut < 0 {
		t.Fatalf("no trailer in a table of %d bytes", len(table))
	}
	var dropped int
	trailer := table[cut+2:]
	if _, err := fmt.Sscanf(trailer, "_%d more failed scenarios not shown._\n", &dropped); err != nil || !strings.HasSuffix(trailer, " more failed scenarios not shown._\n") {
		t.Fatalf("trailer = %q (%v)", trailer, err)
	}
	if dropped == 0 {
		t.Fatalf("nothing was dropped from %d rows", total)
	}
	kept := 0
	for line := range strings.SplitSeq(strings.TrimSuffix(table[len(header):cut], "\n"), "\n") {
		if !strings.HasPrefix(line, "| `s-") || !strings.HasSuffix(line, " |") {
			t.Fatalf("not a whole row: %q", line)
		}
		kept++
	}
	if kept+dropped != total {
		t.Errorf("kept %d plus dropped %d, want %d", kept, dropped, total)
	}
}

func TestRender_SmallReceiptsUnchanged(t *testing.T) { // PIP-15
	t.Parallel()
	row := testRunRow()
	fbs := []Feedback{{ScenarioID: "toggle", Expected: []string{"a", "b"}, Symptom: "x"}, {ScenarioID: "persist", Symptom: "y"}}
	want := "Acceptance failed. A repair was requested (1 of 2). The feature stays dark.\n\n" + pinsLines(row) + "\n" +
		"| Scenario | Expected | Symptom |\n| --- | --- | --- |\n" +
		"| `toggle` | a; b | x |\n" +
		"| `persist` | see the approved scenario on the issue | y |\n"
	if diff := cmp.Diff(want, renderFailed(row, fbs, 1, 2)); diff != "" {
		t.Errorf("renderFailed mismatch (-want +got):\n%s", diff)
	}
	if got, want := joinFit([]string{"a", "b", "c"}, ", ", 100), "a, b, c"; got != want {
		t.Errorf("joinFit = %q, want %q", got, want)
	}
	if got, want := joinFit([]string{"aaaaaaaa", "bbbbbbbb", "cccccccc"}, ", ", 20), "aaaaaaaa, and 2 more"; got != want {
		t.Errorf("joinFit = %q, want %q", got, want)
	}
}

func TestBoundedEvent(t *testing.T) { // PIP-15, SEC-1
	t.Parallel()
	join := func(n, base int) string {
		parts := make([]string, n)
		for i := range parts {
			parts[i] = strconv.Itoa(base + i)
		}
		return strings.Join(parts, "-")
	}
	const prefix = mergedEventPrefix
	a := boundedEvent(join(5000, 100000))
	if len(a) > maxEventBytes {
		t.Errorf("event is %d bytes", len(a))
	}
	if a != boundedEvent(join(5000, 100000)) {
		t.Error("event is not stable")
	}
	if a == boundedEvent(join(5000, 200000)) {
		t.Error("a different set gives the same event")
	}
	if got := boundedEvent("1-2"); got != prefix+"1-2" {
		t.Errorf("short event = %q", got)
	}
}
