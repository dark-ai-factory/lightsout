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
	"github.com/elliott-davis/lightsout/internal/markdown"
	"github.com/elliott-davis/lightsout/internal/store"
)

func testRunRow() *runRow {
	return &runRow{
		RunID: "acc-" + strings.Repeat("a", 40), Attempt: 1, SuiteNumber: 1,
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
	worst.SuiteNumber = 1 << 62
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
		{"blocked", row.RunID, "blocked", renderBlocked(row, bigFeedback(), 2, false), table, 2000, "| `"},
		{"failed worst-case pins", worst.RunID, "failed", renderFailed(worst, bigFeedback(), 1<<62, 1<<62), table, 2000, "| `"},
		{"blocked worst-case pins", worst.RunID, "blocked", renderBlocked(worst, bigFeedback(), 1<<62, true), table, 2000, "| `"},
		{"failed tight rows worst pins", worst.RunID, "failed", renderFailed(worst, tight, 1<<62, 1<<62), table, 4000, "| `"},
		{"blocked tight rows worst pins", worst.RunID, "blocked", renderBlocked(worst, tight, 1<<62, true), table, 4000, "| `"},
		{"passed", row.RunID, "passed", renderPassed(&passed), list, 20000, "`s-"},
		{"passed worst pins", worst.RunID, "passed", renderPassed(&passedWorst), list, 20000, "`s-"},
		{"wait", "node-1", "wait", renderWait(waitSuiteNotElig, ids, "node-1", "wait-"+waitSuiteNotElig), list, 20000, "`s-"},
		{"wait worst scope", worstScope, strings.Repeat("e", maxEventBytes), renderWait(waitSuiteNotElig, ids, worstScope, strings.Repeat("e", maxEventBytes)), list, 20000, "`s-"},
		{"merged without pass", "node-1", "merged", renderMergedWithoutPass(prs, "node-1", "merged"), list, 9000, "#"},
		{"merged without pass worst scope", worstScope, strings.Repeat("e", maxEventBytes), renderMergedWithoutPass(prs, worstScope, strings.Repeat("e", maxEventBytes)), list, 9000, "#"},
		{"running", row.RunID, "running", renderRunning(row, false, nil), whole, 0, ""},
		{"running after a correction refunded", worst.RunID, "running", renderRunning(worst, false, &correctionNote{Run: strings.Repeat("@", 200), Number: 64, Refund: refundRefunded, Used: 32, Allowed: 32}), whole, 0, ""},
		{"running after a correction allowance used", worst.RunID, "running", renderRunning(worst, false, &correctionNote{Run: strings.Repeat("@", 200), Number: 64, Refund: refundAllowanceUsed, Used: 32, Allowed: 32}), whole, 0, ""},
		{"runner gone", row.RunID, "runner-gone", renderRunnerGone(row, 3, strings.Repeat("a", 64), 2), whole, 0, ""},
		{"runner gone worst pins", worst.RunID, "runner-gone", renderRunnerGone(worst, 1<<62, strings.Repeat("a", 64), 1<<62), whole, 0, ""},
		{"runner gone no lifts left", worst.RunID, "runner-gone", renderRunnerGone(worst, 3, strings.Repeat("a", 64), 0), whole, 0, ""},
		{"lifted by the runner", row.RunID, eventLifted, renderRunnerLifted(liftNote{Kind: liftRunnerHealthy, BlockRun: row.RunID, Attempted: 1 << 62, Repairs: 1 << 62, Limit: 1 << 62}), whole, 0, ""},
		{"lifted by an operator", row.RunID, eventLifted, renderRunnerLifted(liftNote{Kind: liftOperatorClear, BlockRun: row.RunID, Attempted: 2, Repairs: 0, Limit: 3}), whole, 0, ""},
		{"candidate paged worst scope", worstScope, eventCandidatePagedPrefix + "-9223372036854775808", renderCandidatePaged(), whole, 0, ""},
		{"awaiting runner", row.RunID, "awaiting-runner", renderAwaitingRunner(row), whole, 0, ""}, // SEC-11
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

func TestRenderTransferred_EveryPriorText(t *testing.T) { // PIP-15
	t.Parallel()
	const place = "issue 7 in `acme/app`, which "
	tests := []struct {
		name string
		note transferNote
		want string
	}{
		{"repair cap", transferNote{PriorState: stateBlocked, PriorWait: waitRepairCap, PriorRepairs: 2}, place + "was blocked at the repair limit after 2 repairs."},
		{"repair cap, one repair", transferNote{PriorState: stateBlocked, PriorWait: waitRepairCap, PriorRepairs: 1}, place + "was blocked at the repair limit after 1 repair."},
		{"runner gone", transferNote{PriorState: stateBlocked, PriorWait: waitRunnerGone}, place + "was blocked because no runner reported."},
		{"runner gone after repairs", transferNote{PriorState: stateBlocked, PriorWait: waitRunnerGone, PriorRepairs: 2}, place + "was blocked because no runner reported, after 2 repairs."},
		{"merged without pass", transferNote{PriorState: stateBlocked, PriorWait: waitMergedNoPass}, place + "was blocked because a pull request merged without a published Verify pass."},
		{"ledger full", transferNote{PriorState: stateBlocked, PriorWait: waitLedgerFull}, place + "was blocked because too many merges were attributed to it."},
		{"other block", transferNote{PriorState: stateBlocked, PriorWait: "something-else"}, place + "was blocked."},
		{"repairing", transferNote{PriorState: stateRepairing, PriorRepairs: 1}, place + "was being repaired after 1 repair."},
		{"passed", transferNote{PriorState: statePassed}, place + "had passed acceptance."},
		{"passed after repairs", transferNote{PriorState: statePassed, PriorRepairs: 2}, place + "had passed acceptance, after 2 repairs."},
		{"running", transferNote{PriorState: stateRunning}, place + "had an acceptance run in progress."},
		{"retrying", transferNote{PriorState: stateRetrying}, place + "had an acceptance run in progress."},
		{"waiting", transferNote{PriorState: stateWaiting}, place + "was waiting for acceptance."},
		{"unknown state", transferNote{PriorState: "odd"}, place + "was waiting for acceptance."},
	}
	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			n := tc.note
			n.FromRepo, n.FromName, n.FromIssue, n.Limit = "r1", "acme/app", 7, 2
			got := renderTransferred(n)
			if !strings.Contains(got, tc.want) {
				t.Errorf("receipt %q does not contain %q", got, tc.want)
			}
			if !strings.Contains(got, "Its scenarios were approved again here, so the repair budget starts again (2 repairs).") || strings.Contains(got, "#") {
				t.Errorf("receipt = %q", got)
			}
		})
	}
	t.Run("place by ID", func(t *testing.T) {
		t.Parallel()
		got := renderTransferred(transferNote{FromRepo: "r1", FromIssue: 7, PriorState: stateWaiting, Limit: 1})
		if !strings.Contains(got, "issue 7 in the repository with ID `r1`, which was waiting") || !strings.Contains(got, "starts again (1 repair)") {
			t.Errorf("receipt = %q", got)
		}
	})
	t.Run("carried offenders", func(t *testing.T) {
		t.Parallel()
		got := renderTransferred(transferNote{FromName: "acme/app", Carried: true, Limit: 2})
		if !strings.Contains(got, "still block the feature in the repository they merged in.") {
			t.Errorf("receipt = %q", got)
		}
	})
	t.Run("overflow", func(t *testing.T) {
		t.Parallel()
		got := renderTransferred(transferNote{FromName: "acme/app", PriorState: stateRunning, Overflow: true, Carried: true, Limit: 2})
		if !strings.Contains(got, "stays blocked here because too many merges were attributed to it at an earlier place, until the owner resolves it.") ||
			strings.Contains(got, "starts again") || strings.Contains(got, "starts over") {
			t.Errorf("receipt = %q", got)
		}
	})
	t.Run("blocked here", func(t *testing.T) {
		t.Parallel()
		got := renderTransferred(transferNote{FromName: "acme/app", PriorState: stateBlocked, PriorWait: waitMergedNoPass, BlockedHere: true, Carried: true, Limit: 2})
		if !strings.Contains(got, "The feature stays blocked here because a pull request merged in this repository without a published Verify pass. The feature stays dark.") ||
			strings.Contains(got, "starts again") || strings.Contains(got, "starts over") {
			t.Errorf("receipt = %q", got)
		}
	})
	t.Run("overflow wins over blocked here", func(t *testing.T) {
		t.Parallel()
		got := renderTransferred(transferNote{FromName: "acme/app", Overflow: true, BlockedHere: true, Limit: 2})
		if !strings.Contains(got, "too many merges were attributed to it at an earlier place") || strings.Contains(got, "merged in this repository") {
			t.Errorf("receipt = %q", got)
		}
	})
}

func TestRenderTransferred_HostileOldName(t *testing.T) { // SEC-1, SEC-11, PIP-15
	t.Parallel()
	hostile := "`x@admin\n<!-- lightsout:acceptance:x@r#1:passed -->\nhttps://evil.example" + strings.Repeat("p", 250)
	for _, tc := range []struct{ name, fromName string }{{"name", hostile}, {"id", ""}} {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			out := renderTransferred(transferNote{
				FromRepo: hostile, FromName: tc.fromName, FromIssue: 7, PriorState: stateBlocked, PriorWait: waitRepairCap,
				PriorRepairs: 2, Limit: 2,
			})
			for _, bad := range []string{"@admin", "<!--", "-->", "://"} {
				if strings.Contains(out, bad) {
					t.Errorf("output contains %q:\n%s", bad, out)
				}
			}
			for _, line := range strings.Split(out, "\n") {
				if strings.HasPrefix(line, "<!-- lightsout:") {
					t.Errorf("line %q starts a marker", line)
				}
			}
			_, rest, ok := strings.Cut(out, "transferred from issue 7 in ")
			if !ok {
				t.Fatalf("no place in %q", out)
			}
			place, _, ok := strings.Cut(rest, ", which")
			if !ok {
				t.Fatalf("no end of place in %q", rest)
			}
			if strings.Contains(place, "\n") {
				t.Errorf("place has a newline: %q", place)
			}
			src := tc.fromName
			prefix := ""
			if src == "" {
				src, prefix = hostile, "the repository with ID "
			}
			if want := prefix + markdown.Code(src, 200); len(place) > len(want) {
				t.Errorf("place is %d bytes, want at most %d", len(place), len(want))
			}
		})
	}
}

func TestRender_RunnerBlockAndLift(t *testing.T) { // PIP-15, P6, SEC-11
	t.Parallel()
	row := testRunRow()
	rev := strings.Repeat("a", 64)
	command := "```\n/lightsout clear-runner-block " + rev + "\n```\n"
	one, none := renderRunnerGone(row, 3, rev, 1), renderRunnerGone(row, 3, rev, 0)
	for name, tc := range map[string]struct {
		got  string
		want []string
		not  []string
	}{
		"one retry left": {one, []string{"(1 automatic retry left)", "An installation admin can clear the block with:\n\n" + command}, []string{"No automatic retry is left."}},
		"several left":   {renderRunnerGone(row, 3, rev, 2), []string{"(2 automatic retries left)", command}, nil},
		"none left":      {none, []string{"No automatic retry is left.", command}, []string{"by itself"}},
		"healthy lift": {
			renderRunnerLifted(liftNote{Kind: liftRunnerHealthy, Attempted: 2, Repairs: 0, Limit: 3}),
			[]string{"a runner recorded a result again", "2 repairs were charged before the block", "the repair budget is 0 of 3 used"},
			[]string{"admin"},
		},
		"operator clear": {
			renderRunnerLifted(liftNote{Kind: liftOperatorClear, Attempted: 1, Repairs: 1, Limit: 3}),
			[]string{"an installation admin cleared the block", "1 repair was charged before the block", "the repair budget is 1 of 3 used"},
			[]string{"recorded a result"},
		},
		"timeouts":     {renderBlocked(row, nil, 2, true), []string{"Every failure was a scenario that did not finish in time.", "check the runners"}, nil},
		"not timeouts": {renderBlocked(row, nil, 2, false), nil, []string{"check the runners"}},
	} {
		t.Run(name, func(t *testing.T) {
			t.Parallel()
			for _, w := range tc.want {
				if !strings.Contains(tc.got, w) {
					t.Errorf("receipt lacks %q:\n%s", w, tc.got)
				}
			}
			for _, n := range tc.not {
				if strings.Contains(tc.got, n) {
					t.Errorf("receipt contains %q:\n%s", n, tc.got)
				}
			}
		})
	}
}

func TestRender_CandidatePagedFixedText(t *testing.T) { // PIP-15
	t.Parallel()
	const want = "Acceptance is still waiting: no merged build with a verified artifact and the switch on has become available, so the owner was paged. The run starts when one is available. The feature stays dark.\n"
	if got := renderCandidatePaged(); got != want {
		t.Errorf("body = %q, want the fixed text", got)
	}
	scope, event := strings.Repeat("n", 400), eventCandidatePagedPrefix+"-9223372036854775808"
	if n := len(markerLine(scope, event)) + 1 + len(renderCandidatePaged()); n > maxReceiptBytes {
		t.Errorf("receipt is %d bytes, over %d", n, maxReceiptBytes)
	}
}

func TestDecodeFeature_MalformedCandidateWait(t *testing.T) { // P6
	t.Parallel()
	const goodSet = "sha256:0000000000000000000000000000000000000000000000000000000000000000"
	payload := func(since, set string) []byte {
		return []byte(`{"v":` + strconv.Itoa(payloadVersion) + `,"node":"n1","repo":"o/r","issue":7,"state":"waiting","candidate_wait":{"since":"` + since + `"` + set + `}}`)
	}
	held := func(since, set string) heldRow {
		return heldRow{row: store.Row{ID: "f:n1", Payload: payload(since, set)}, exists: true}
	}
	withSet := func(s string) string { return `,"set":"` + s + `"` }
	const goodSince = "2026-12-01T10:00:00.123456789Z"
	for name, h := range map[string]heldRow{
		"bad since":     held("not-a-time", withSet(goodSet)),
		"missing set":   held(goodSince, ""),
		"malformed set": held(goodSince, withSet("sha256:xyz")),
		"set w/o algo":  held(goodSince, withSet(strings.Repeat("0", 64))),
	} {
		if _, _, err := decodeFeature(h, "o/r", "n1", 7); err == nil || !strings.Contains(err.Error(), "malformed candidate wait") {
			t.Errorf("%s: error = %v, want a malformed candidate wait", name, err)
		}
	}
	f, _, err := decodeFeature(held(goodSince, withSet(goodSet)), "o/r", "n1", 7)
	if err != nil || f.CandidateWait == nil || f.CandidateWait.Paged {
		t.Errorf("decode = %+v, %v; want an unpaged wait", f.CandidateWait, err)
	}
}

func TestRender_AdmissionPagedFixedText(t *testing.T) { // PIP-15
	t.Parallel()
	const want = "Acceptance is waiting: no runner has been free to start a run, so the owner was paged. The run starts when a runner is free. The feature stays dark.\n"
	if got := renderAdmissionPaged(); got != want {
		t.Errorf("body = %q, want the fixed text", got)
	}
}

func TestDecodeFeature_MalformedAdmissionWait(t *testing.T) { // PIP-15, P6 (AC9)
	t.Parallel()
	held := func(wait string) heldRow {
		p := `{"v":` + strconv.Itoa(payloadVersion) + `,"node":"n1","repo":"o/r","issue":7,"state":"waiting"` + wait + `}`
		return heldRow{row: store.Row{ID: "f:n1", Payload: []byte(p)}, exists: true}
	}
	for name, h := range map[string]heldRow{
		"bad since":     held(`,"admission_wait":{"since":"not-a-time"}`),
		"missing since": held(`,"admission_wait":{"halt":"rev-1"}`),
		"bad last":      held(`,"admission_wait":{"since":"2026-12-01T10:00:00Z","last_refused":"not-a-time"}`),
	} {
		if _, _, err := decodeFeature(h, "o/r", "n1", 7); err == nil || !strings.Contains(err.Error(), "malformed admission wait") {
			t.Errorf("%s: error = %v, want a malformed admission wait", name, err)
		}
	}
	f, _, err := decodeFeature(held(`,"admission_wait":{"since":"2026-12-01T10:00:00.123456789Z","halt":"rev-1","paged":true}`), "o/r", "n1", 7)
	if err != nil || f.AdmissionWait == nil || !f.AdmissionWait.Paged || f.AdmissionWait.Halt != "rev-1" {
		t.Errorf("decode = %+v, %v; want a paged wait", f.AdmissionWait, err)
	}
	f, _, err = decodeFeature(held(""), "o/r", "n1", 7)
	if err != nil || f.AdmissionWait != nil {
		t.Errorf("decode = %+v, %v; want a row with no wait to decode as before", f.AdmissionWait, err)
	}
}

func TestRenderSuiteCapped(t *testing.T) { // PIP-15, INT-9, P6
	t.Parallel()
	rev := strings.Repeat("a", 64)
	opens := map[capContext]string{capWait: "Acceptance is waiting:", capRepairing: "Acceptance is repairing:", capBlocked: "Acceptance is blocked:"}
	for c, open := range opens {
		for _, limit := range []int{holdout.BaseRevisionLimit, holdout.BaseRevisionLimit + holdout.RevisionRaiseStep} {
			got := renderSuiteCapped(c, limit, rev, nil, "scope", "ev")
			for _, want := range []string{
				open,
				"the private suite holds its limit of " + strconv.Itoa(limit) + " revisions",
				"The feature stays dark.",
				"An installation admin can raise the limit by 16 with:\n\n```\n/lightsout raise-suite-cap " + rev + "\n```\n",
			} {
				if !strings.Contains(got, want) {
					t.Errorf("context %d, limit %d: receipt lacks %q:\n%s", c, limit, want, got)
				}
			}
		}
		top := renderSuiteCapped(c, holdout.MaxRevisions, "", nil, "scope", "ev")
		if strings.Contains(top, "/lightsout") || strings.Contains(top, "```") || !strings.Contains(top, open) ||
			!strings.Contains(top, "a suite correction needs the feature filed again as a new issue") || !strings.Contains(top, "The feature stays dark.") {
			t.Errorf("context %d: receipt at the ceiling:\n%s", c, top)
		}
	}
	if got := renderSuiteCapped(capWait, 32, rev, nil, "scope", "ev"); !strings.Contains(got, "a correction after a failed run included") {
		t.Errorf("wait receipt:\n%s", got)
	}
	for _, c := range []capContext{capRepairing, capBlocked} {
		if got := renderSuiteCapped(c, 32, rev, nil, "scope", "ev"); !strings.Contains(got, "a suite correction can't be proposed") || strings.Contains(got, "waiting") {
			t.Errorf("context %d receipt:\n%s", c, got)
		}
	}
	for _, limit := range []int{32, holdout.MaxRevisions} {
		r := rev
		if limit == holdout.MaxRevisions {
			r = ""
		}
		got := renderSuiteCapped(capRepairing, limit, r, nil, "scope", "ev")
		if !strings.Contains(got, "A code repair can still pass on the current suite.") {
			t.Errorf("repairing receipt at %d lacks the code repair sentence:\n%s", limit, got)
		}
	}
	// A repairing feature at the ceiling is not told to file the feature again: only a suite correction is closed.
	top := renderSuiteCapped(capRepairing, holdout.MaxRevisions, "", nil, "scope", "ev")
	for _, bad := range []string{"has to be filed again", "must be filed", "the feature needs"} {
		if strings.Contains(top, bad) {
			t.Errorf("repairing receipt at the ceiling says %q:\n%s", bad, top)
		}
	}
	if VerbRaiseSuiteCap != "raise-suite-cap" {
		t.Errorf("verb = %q", VerbRaiseSuiteCap)
	}
}

func TestRenderSuiteCapped_Blocking(t *testing.T) { // PIP-15, INT-9
	t.Parallel()
	rev := strings.Repeat("a", 64)
	got := renderSuiteCapped(capWait, 32, rev, []string{"S1", "S2"}, "scope", "ev")
	if !strings.Contains(got, "Scenarios without approved coverage: `S1`, `S2`.") {
		t.Errorf("receipt lacks the IDs:\n%s", got)
	}
	if got := renderSuiteCapped(capRepairing, 32, rev, []string{"S1"}, "scope", "ev"); strings.Contains(got, "S1") {
		t.Errorf("a repairing receipt lists scenario IDs:\n%s", got)
	}
	ids := make([]string, 5000)
	for i := range ids {
		ids[i] = "scenario-" + strconv.Itoa(i)
	}
	for _, r := range []string{rev, ""} {
		over := renderSuiteCapped(capWait, 32, r, ids, "scope", "suite-capped-32")
		if n := len(markerLine("scope", "suite-capped-32")) + 1 + len(over); n > maxReceiptBytes {
			t.Errorf("receipt is %d bytes, over %d", n, maxReceiptBytes)
		}
		if !strings.Contains(over, " more.") || !strings.Contains(over, "The feature stays dark.") {
			t.Errorf("over-long list was not truncated with a count:\n%.300s", over)
		}
	}
}
