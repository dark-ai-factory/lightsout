// Copyright 2026 The Lightsout Authors
// SPDX-License-Identifier: Apache-2.0

package acceptance

import (
	"context"
	"crypto/sha256"
	"encoding/binary"
	"encoding/hex"
	"errors"
	"fmt"
	"slices"
	"strconv"
	"strings"

	"github.com/elliott-davis/lightsout/internal/forge"
	"github.com/elliott-davis/lightsout/internal/holdout"
	"github.com/elliott-davis/lightsout/internal/markdown"
	"github.com/elliott-davis/lightsout/internal/specplan"
)

// labelPrefix starts the label the factory owns on a feature issue for its acceptance: exactly one of them.
const labelPrefix = "lightsout:acceptance-"

// Limits of what a receipt renders.
const (
	idLimit     = 64
	thenLimit   = 300
	shaLimit    = 80
	noSymptom   = "no symptom recorded"
	seeScenario = "see the approved scenario on the issue"
)

// Receipt size bounds (PIP-15, SEC-1).
const (
	// maxReceiptBytes bounds every receipt below GitHub's 65536-character comment limit, the same bound intake uses.
	maxReceiptBytes = 60000
	// expectedCellLimit bounds the Expected cell of one failed-scenario row.
	expectedCellLimit = 4000
	// maxEventBytes bounds the event word of a marker line.
	maxEventBytes = 200
)

// bodyBudget is what a receipt may spend on a list or table: the receipt limit less the marker line of scope and event
// (and its newline) and the text rendered around the list, so the bound holds by construction (PIP-15, SEC-1).
func bodyBudget(scope, event string, around ...string) int {
	n := maxReceiptBytes - len(markerLine(scope, event)) - 1
	for _, a := range around {
		n -= len(a)
	}
	return n
}

// joinFit joins items with sep while the result stays within limit bytes. Items left over are replaced by
// sep + "and N more".
func joinFit(items []string, sep string, limit int) string {
	total := 0
	for i, it := range items {
		if i > 0 {
			total += len(sep)
		}
		total += len(it)
	}
	if total <= limit {
		return strings.Join(items, sep)
	}
	var b strings.Builder
	kept := 0
	for _, it := range items {
		more := len(sep) + len("and ") + len(strconv.Itoa(len(items)-kept)) + len(" more")
		add := len(it)
		if kept > 0 {
			add += len(sep)
		}
		if b.Len()+add+more > limit {
			break
		}
		if kept > 0 {
			b.WriteString(sep)
		}
		b.WriteString(it)
		kept++
	}
	if kept > 0 {
		b.WriteString(sep)
	}
	fmt.Fprintf(&b, "and %d more", len(items)-kept)
	return b.String()
}

// mergedEventPrefix starts the marker event of the merged-without-pass receipt.
const mergedEventPrefix = "merged-without-pass-"

// boundedEvent is the merged-without-pass marker event of the offender list joined: the prefix and joined when that is
// short enough for a marker line, and otherwise the prefix, "h" and 16 hex digits of the SHA-256 of joined. It is
// deterministic, so a changed set still gets a new receipt.
func boundedEvent(joined string) string {
	prefix := mergedEventPrefix
	if len(prefix)+len(joined) <= maxEventBytes {
		return prefix + joined
	}
	sum := sha256.Sum256([]byte(joined))
	return prefix + "h" + hex.EncodeToString(sum[:])[:16]
}

// symptomText is the fixed text for a symptom (PIP-15). It never carries text from a run.
func symptomText(sy holdout.Symptom) string {
	switch sy {
	case holdout.SymptomMismatch:
		return "the observed behavior did not match the expected outcome"
	case holdout.SymptomError:
		return "the feature failed with an unexpected error"
	case holdout.SymptomTimeout:
		return "the scenario did not finish in time"
	case holdout.SymptomUnavailable:
		return "the candidate could not be reached"
	case holdout.SymptomNotRun:
		return "the scenario did not run"
	}
	return noSymptom
}

// feedbackFor builds the coder's feedback for the failed scenarios: the public ID, the approved scenario's expected
// outcome, the fixed symptom text and the run reference, and nothing else.
func feedbackFor(runID string, results []ScenarioResult, scenarios []specplan.Scenario) []Feedback {
	var out []Feedback
	for _, r := range results {
		if r.Passed {
			continue
		}
		fb := Feedback{ScenarioID: r.ScenarioID, Symptom: symptomText(r.Symptom), RunRef: runID}
		for _, sc := range scenarios {
			if sc.ID == r.ScenarioID {
				fb.Expected = slices.Clone(sc.Then)
			}
		}
		out = append(out, fb)
	}
	slices.SortFunc(out, func(a, b Feedback) int { return strings.Compare(a.ScenarioID, b.ScenarioID) })
	return out
}

// markerLine is the first line of a receipt. scope is a run ID or a feature node ID and event a fixed word.
func markerLine(scope, event string) string {
	return "<!-- lightsout:acceptance:" + scope + ":" + event + " -->"
}

// isMarked reports whether c is a comment of the factory that starts with the marker line.
func (s *Service) isMarked(c *forge.Comment, marker string) bool {
	return c.Author.ID == s.cfg.FactoryActorID && strings.HasPrefix(c.Body, marker)
}

// receiptMarked reports whether a comment of the factory that starts with the marker line of (scope, event) is public,
// whatever its body: a receipt that was posted is never rewritten, even by a pass that later rolled back.
func (s *Service) receiptMarked(ctx context.Context, repo forge.RepoID, issue int, scope, event string) (bool, error) {
	comments, err := s.d.Forge.ListComments(ctx, repo, issue)
	if err != nil {
		return false, fmt.Errorf("list comments: %w", err)
	}
	marker := markerLine(scope, event)
	for i := range comments {
		if s.isMarked(&comments[i], marker) {
			return true, nil
		}
	}
	return false, nil
}

// postReceipt posts a receipt unless a comment of the factory that starts with the marker line and equals the body
// is there already (the copy of intake's postReceipts). A marked comment that differs (edited by someone else) is
// posted again. The post is an external write, so the halt rule applies.
func (s *Service) postReceipt(ctx context.Context, repo forge.RepoID, issue int, scope, event, content string) error {
	marker := markerLine(scope, event)
	body := marker + "\n" + content
	if len(body) > maxReceiptBytes {
		return fmt.Errorf("receipt %s is %d bytes, over %d", event, len(body), maxReceiptBytes)
	}
	comments, err := s.d.Forge.ListComments(ctx, repo, issue)
	if err != nil {
		return fmt.Errorf("list comments: %w", err)
	}
	marked := false
	for i := range comments {
		c := &comments[i]
		if !s.isMarked(c, marker) {
			continue
		}
		marked = true
		if c.Body == body && c.Edit == forge.EditOriginal {
			return nil
		}
	}
	if marked {
		s.d.Logger.WarnContext(ctx, "acceptance_receipt_mismatch")
	}
	if _, gerr := s.guard(ctx); gerr != nil {
		return gerr
	}
	if _, err = s.d.Forge.CreateComment(ctx, repo, issue, body); err != nil {
		return fmt.Errorf("post receipt: %w", err)
	}
	return nil
}

// setLabel makes the one acceptance label of the issue "lightsout:acceptance-<state>", writing only the differences.
func (s *Service) setLabel(ctx context.Context, repo forge.RepoID, issue forge.Issue, state string) error {
	want := labelPrefix + state
	have := false
	for _, l := range issue.Labels {
		if !strings.HasPrefix(l, labelPrefix) {
			continue
		}
		if l == want {
			have = true
			continue
		}
		if _, err := s.guard(ctx); err != nil {
			return err
		}
		if err := s.d.Forge.RemoveLabel(ctx, repo, issue.Number, l); err != nil && !errors.Is(err, forge.ErrNotFound) {
			return fmt.Errorf("remove label: %w", err)
		}
	}
	if !have {
		if _, err := s.guard(ctx); err != nil {
			return err
		}
		if err := s.d.Forge.AddLabels(ctx, repo, issue.Number, want); err != nil {
			return fmt.Errorf("add label: %w", err)
		}
	}
	return nil
}

// ---- receipt bodies: public scenario IDs, approved Then text, fixed symptom texts, the run ID, the candidate SHA, the
// artifact and switch-config digests, the intent revision and the suite revision number, all escaped. The suite
// revision is shown by number only, never the content address of the private bundle (SEC-11) ----

func code(s string) string { return markdown.Code(s, shaLimit) }

func pinsLines(r *runRow) string {
	var b strings.Builder
	fmt.Fprintf(&b, "- run: %s (attempt %d)\n", code(r.RunID), r.Attempt)
	fmt.Fprintf(&b, "- candidate: %s\n", code(r.Record.CandidateSHA))
	fmt.Fprintf(&b, "- artifact: %s\n", code(r.Record.ArtifactDigest))
	fmt.Fprintf(&b, "- switch config: %s\n", code(r.Record.SwitchConfigDigest))
	fmt.Fprintf(&b, "- suite revision: %s\n", code(strconv.Itoa(r.SuiteNumber)))
	fmt.Fprintf(&b, "- intent revision: %s\n", code(r.Record.IntentRevision))
	return b.String()
}

// How a correction of the private suite treated the repair round of the run it corrects (INT-9, PIP-15).
const (
	refundRefunded      = "refunded"
	refundAllowanceUsed = "allowance-used"
	refundNotCharged    = "not-charged"
)

// correctionNote names the failed run a correction of the private suite follows, and what happened to its repair
// round. Run and Number are public: the run ID and the suite revision number. The correction's reason is never
// rendered.
type correctionNote struct {
	Run           string
	Number        int
	Refund        string
	Used, Allowed int
}

// renderRunning is the running receipt. c, when set, says the run follows a correction of the private suite.
func renderRunning(r *runRow, retry bool, c *correctionNote) string {
	head := "Acceptance is running the approved scenarios against the merged feature with the switch on."
	if retry {
		head = "The runner of the last attempt did not report. Acceptance started another attempt."
	}
	if c != nil {
		head += "\n\nThis run follows a correction of the private suite after run " + code(c.Run) +
			" failed on suite revision " + code(strconv.Itoa(c.Number)) + "."
		switch c.Refund {
		case refundRefunded:
			head += fmt.Sprintf(" The repair round charged to that run was refunded (%d of %d refunds for this approval).", c.Used, c.Allowed)
		case refundAllowanceUsed:
			head += fmt.Sprintf(" The repair round charged to that run still counts: this approval's %d refunds are used.", c.Allowed)
		}
	}
	return head + "\n\n" + pinsLines(r)
}

func renderPassed(r *runRow) string {
	prefix := "Acceptance passed. Every approved scenario passed against the candidate with the switch on.\n\n" +
		pinsLines(r) + "\nScenarios: "
	const suffix = "\n\nThe feature stays dark until the owner enables it.\n"
	ids := make([]string, 0, len(r.Results))
	for _, x := range r.Results {
		ids = append(ids, markdown.Code(x.ScenarioID, idLimit))
	}
	return prefix + joinFit(ids, ", ", bodyBudget(r.RunID, "passed", prefix, suffix)) + suffix
}

// feedbackTable renders the failed scenarios as a table of at most budget bytes, header and trailer included.
func feedbackTable(fbs []Feedback, budget int) string {
	header := "| Scenario | Expected | Symptom |\n| --- | --- | --- |\n"
	rows := make([]string, 0, len(fbs))
	for _, fb := range fbs {
		expected := seeScenario
		if len(fb.Expected) > 0 {
			parts := make([]string, len(fb.Expected))
			for i, t := range fb.Expected {
				parts[i] = markdown.Escape(t, thenLimit)
			}
			expected = joinFit(parts, "; ", expectedCellLimit)
		}
		rows = append(rows, fmt.Sprintf("| %s | %s | %s |\n", markdown.Code(fb.ScenarioID, idLimit), expected, fb.Symptom))
	}
	fit, err := markdown.FitGroups(rows, budget-len(header), "failed scenarios")
	if err != nil {
		// Bounded rows make this unreachable; a receipt is never an error.
		return header + fmt.Sprintf("_%d failed scenarios not shown._\n", len(rows))
	}
	return header + fit
}

func renderFailed(r *runRow, fbs []Feedback, repairs, limit int) string {
	prefix := fmt.Sprintf("Acceptance failed. A repair was requested (%d of %d). The feature stays dark.\n\n", repairs, limit) +
		pinsLines(r) + "\n"
	return prefix + feedbackTable(fbs, bodyBudget(r.RunID, "failed", prefix))
}

// allTimeoutsSentence is added to the blocked receipt when every failure that counted toward the cap was a scenario
// that did not finish in time (PIP-15, P6). It is fixed text.
const allTimeoutsSentence = "Every failure was a scenario that did not finish in time. If the test platform stalled, check the runners before the feature is approved again.\n\n"

func renderBlocked(r *runRow, fbs []Feedback, limit int, allTimeouts bool) string {
	head := fmt.Sprintf("Acceptance failed and the repair limit (%d) is used up. The feature is blocked and the owner was paged. It stays dark.\n\n", limit)
	if allTimeouts {
		head += allTimeoutsSentence
	}
	prefix := head + pinsLines(r)
	if len(fbs) == 0 {
		return prefix
	}
	prefix += "\n"
	return prefix + feedbackTable(fbs, bodyBudget(r.RunID, "blocked", prefix))
}

// renderRunnerGone is the receipt of a runner-unavailable block. rev is the block revision an installation admin names
// to clear it, and liftsLeft is how many automatic retries remain (PIP-15, P6).
func renderRunnerGone(r *runRow, attempts int, rev string, liftsLeft int) string {
	b := fmt.Sprintf("No runner reported after %d attempts. The feature is blocked and the owner was paged. It stays dark.\n\n", attempts) + pinsLines(r) + "\n"
	if liftsLeft > 0 {
		b += fmt.Sprintf("Acceptance starts a new run by itself once another acceptance run in this installation records a result (%d automatic %s left); if none does, an installation admin must clear the block.", liftsLeft, plural(liftsLeft, "retry", "retries"))
	} else {
		b += "No automatic retry is left."
	}
	return b + "\n\nAn installation admin can clear the block with:\n\n" + fenceCommand("/lightsout "+VerbClearRunnerBlock+" "+rev)
}

func plural(n int, one, many string) string {
	if n == 1 {
		return one
	}
	return many
}

// fenceCommand renders a command in a code fence, as intake does.
func fenceCommand(command string) string { return "```\n" + command + "\n```\n" }

// renderRunnerLifted is the receipt of a lifted runner-unavailable block, from the frozen note alone: fixed texts by
// kind and counts. It never renders a login or any other row text, so a retry renders the same bytes (PIP-15, P6).
func renderRunnerLifted(n liftNote) string {
	why := "a runner recorded a result again"
	if n.Kind == liftOperatorClear {
		why = "an installation admin cleared the block"
	}
	was := "were"
	if n.Attempted == 1 {
		was = "was"
	}
	return fmt.Sprintf("The runner block is lifted: %s. Acceptance starts a new run. %s %s charged before the block; the repair budget is %d of %d used. The feature stays dark.\n",
		why, repairsText(n.Attempted), was, n.Repairs, n.Limit)
}

// renderAwaitingRunner is the receipt for a dead run whose retry has waited too long for a runner. It takes no input
// beyond the pins and never carries error text.
func renderAwaitingRunner(r *runRow) string {
	return "Acceptance is waiting: no runner has been free to retry this run, so the owner was paged. The retry starts when a runner is free. The feature stays dark.\n\n" + pinsLines(r)
}

// renderCandidatePaged is the receipt for a candidate wait that has lasted CandidateWait. The text is fixed, so a retry
// renders the same bytes.
func renderCandidatePaged() string {
	return "Acceptance is still waiting: no merged build with a verified artifact and the switch on has become available, so the owner was paged. The run starts when one is available. The feature stays dark.\n"
}

// renderAdmissionPaged is the receipt for a run that has waited AdmissionWait to start because no runner was free. The
// text is fixed, so a retry renders the same bytes.
func renderAdmissionPaged() string {
	return "Acceptance is waiting: no runner has been free to start a run, so the owner was paged. The run starts when a runner is free. The feature stays dark.\n"
}

// renderMergedWithoutPass is the receipt for the marker line of scope and event.
func renderMergedWithoutPass(prs []int, scope, event string) string {
	parts := make([]string, len(prs))
	for i, n := range prs {
		parts[i] = "#" + strconv.Itoa(n)
	}
	const prefix = "Acceptance is blocked: "
	const suffix = " merged without a published Verify pass. The owner was paged. The block stays until the owner resolves it; a new plan revision does not lift it. The feature stays dark.\n"
	return prefix + joinFit(parts, ", ", bodyBudget(scope, event, prefix, suffix)) + suffix
}

// repairsText reads "1 repair" and "N repairs".
func repairsText(n int) string {
	if n == 1 {
		return "1 repair"
	}
	return strconv.Itoa(n) + " repairs"
}

// renderTransferred is the first receipt at the place a transfer moved the feature to (owner decision, #263). It is
// fixed text keyed on the frozen note: the prior row's state and wait reason, a place and counts. It informs the
// approvals that follow at the new place (plan, pull requests, holdout suite) and the owner; it comes after the
// scenario approval that moved the feature. It reads nothing but the note, so a retry renders the same bytes. It never
// renders any other row text.
func renderTransferred(n transferNote) string {
	place := "issue " + strconv.Itoa(n.FromIssue) + " in the repository with ID " + markdown.Code(n.FromRepo, 200)
	if n.FromName != "" {
		place = "issue " + strconv.Itoa(n.FromIssue) + " in " + markdown.Code(n.FromName, 200)
	}
	used := true
	var prior string
	switch n.PriorState {
	case stateBlocked:
		switch n.PriorWait {
		case waitRepairCap:
			prior, used = "was blocked at the repair limit after "+repairsText(n.PriorRepairs), false
		case waitRunnerGone:
			prior = "was blocked because no runner reported"
		case waitMergedNoPass:
			prior = "was blocked because a pull request merged without a published Verify pass"
		case waitLedgerFull:
			prior = "was blocked because too many merges were attributed to it"
		default:
			prior = "was blocked"
		}
	case stateRepairing:
		prior, used = "was being repaired after "+repairsText(n.PriorRepairs), false
	case statePassed:
		prior = "had passed acceptance"
	case stateRunning, stateRetrying:
		prior = "had an acceptance run in progress"
	default:
		prior = "was waiting for acceptance"
	}
	if used && n.PriorRepairs > 0 {
		prior += ", after " + repairsText(n.PriorRepairs)
	}
	from := "This feature was transferred from " + place + ", which " + prior + "."
	if n.Overflow {
		// The merge list did not fit, so it is no longer complete and the feature blocks here; nothing starts again.
		return from + "\n\nThe feature stays blocked here because too many merges were attributed to it at an earlier place, until the owner resolves it. The feature stays dark.\n"
	}
	if n.BlockedHere {
		// A carried offender merged in this repository: the feature blocks here in the same pass, so nothing starts over.
		return from + "\n\nThe feature stays blocked here because a pull request merged in this repository without a published Verify pass. The feature stays dark.\n"
	}
	body := "Acceptance starts over at this place. " + from + "\n\n" +
		"Its scenarios were approved again here, so the repair budget starts again (" + repairsText(n.Limit) + ")."
	if n.Carried {
		body += " Pull requests that merged without a published Verify pass at an earlier place still block the feature in the repository they merged in."
	}
	return body + " The feature stays dark.\n"
}

// capContext is where a suite-capped receipt is posted, which decides what it can honestly say about the feature.
type capContext int

const (
	// capWait: the feature waits because the suite is stuck at its limit.
	capWait capContext = iota
	// capRepairing: the feature is repairing and its pinned head is at the limit, so only a suite correction is closed.
	capRepairing
	// capBlocked: the feature failed after the repair cap and its pinned head is at the limit.
	capBlocked
)

// String names the context in receipt events and dedupe keys, so a feature that posted one context's text at a
// limit still posts another's at that limit.
func (c capContext) String() string {
	switch c {
	case capRepairing:
		return "repairing"
	case capBlocked:
		return "blocked"
	case capWait:
		return "wait"
	}
	return "wait"
}

// renderSuiteCapped is the receipt of a suite that holds its revision limit. It is fixed text, counts and the public
// scenario IDs in blocking (shown for the wait only). rev is the revision an installation admin names to raise the
// limit, or "" at [holdout.MaxRevisions], where no raise exists and a suite correction needs the feature filed again.
// A repairing feature can still pass on the pinned suite through a code repair, so only the wait speaks of waiting
// (PIP-15, INT-9, P6). scope and event size the ID list so the receipt stays within budget.
func renderSuiteCapped(c capContext, limit int, rev string, blocking []string, scope, event string) string {
	var head string
	switch c {
	case capRepairing:
		head = fmt.Sprintf("Acceptance is repairing: the private suite holds its limit of %d revisions, so a suite correction can't be proposed.", limit)
		if rev != "" {
			head += " A code repair can still pass on the current suite."
		}
	case capBlocked:
		head = fmt.Sprintf("Acceptance is blocked: the private suite holds its limit of %d revisions, so a suite correction can't be proposed.", limit)
	case capWait:
		head = fmt.Sprintf("Acceptance is waiting: the private suite holds its limit of %d revisions, so no new revision, a correction after a failed run included, can be proposed.", limit)
	}
	const tail = " The feature stays dark."
	var end string // what follows the head and the ID list
	if rev == "" {
		end = " This is the most revisions a suite may hold, so a suite correction needs the feature filed again as a new issue."
		if c == capRepairing {
			end += " A code repair can still pass on the current suite."
		}
		end += tail + "\n"
	} else {
		end = tail + fmt.Sprintf("\n\nAn installation admin can raise the limit by %d with:\n\n", holdout.RevisionRaiseStep) +
			fenceCommand("/lightsout "+VerbRaiseSuiteCap+" "+rev)
	}
	if c == capWait && len(blocking) > 0 {
		const lead = " Scenarios without approved coverage: "
		const suffix = "."
		ids := make([]string, len(blocking))
		for i, id := range blocking {
			ids[i] = markdown.Code(id, idLimit)
		}
		head += lead + joinFit(ids, ", ", bodyBudget(scope, event, head, lead, suffix, end)) + suffix
	}
	return head + end
}

// renderWait is the receipt for the marker line of scope and event.
func renderWait(reason string, blocking []string, scope, event string) string {
	switch reason {
	case waitSuiteNotElig:
		const prefix = "Acceptance is waiting: the private suite is not ready for a run."
		if len(blocking) == 0 {
			return prefix + "\n"
		}
		const lead = " Scenarios without approved coverage: "
		const suffix = ".\n"
		ids := make([]string, len(blocking))
		for i, id := range blocking {
			ids[i] = markdown.Code(id, idLimit)
		}
		return prefix + lead + joinFit(ids, ", ", bodyBudget(scope, event, prefix, lead, suffix)) + suffix
	case waitCandidate:
		return "Acceptance is waiting: no merged build with a verified artifact and the switch on is available yet.\n"
	case waitNotAttested:
		return "Acceptance is waiting: the private suite needs a coverage attestation (a test was disclosed as a public regression test).\n"
	case waitIntent:
		return "Acceptance is waiting: the approved scenarios changed or an edit awaits approval.\n"
	case waitLedgerFull:
		return "Acceptance is blocked: too many merges are attributed to this feature to track. The owner must look.\n"
	case waitSuiteCapped:
		return "Acceptance is waiting: the private suite holds its revision limit.\n" // the capped receipt has its own text, renderSuiteCapped
	}
	return "Acceptance is waiting.\n"
}

// lp writes s with an 8-byte big-endian length prefix, so two different field lists never share an encoding.
func lp(b *strings.Builder, s string) {
	var n [8]byte
	binary.BigEndian.PutUint64(n[:], uint64(len(s)))
	b.Write(n[:])
	b.WriteString(s)
}

// domainRunID separates run IDs from every other hash in the install.
const domainRunID = "lightsout.acceptance.run-id.v2"

// mergeSetHex is the hex sha256 of the sorted, length-prefixed merge SHAs.
func mergeSetHex(contains []string) string {
	var cs strings.Builder
	for _, c := range slices.Sorted(slices.Values(contains)) {
		lp(&cs, c)
	}
	set := sha256.Sum256([]byte(cs.String()))
	return hex.EncodeToString(set[:])
}

// mergeSetDigest names a merge set as "sha256:" and 64 lowercase hex digits.
func mergeSetDigest(contains []string) string { return "sha256:" + mergeSetHex(contains) }

// runIDOf names run number seq of a feature at a plan revision and suite revision number, for the merge set contains:
// "acc-" and 40 hex digits of the SHA-256 over the length-prefixed fields. It is deterministic, so a crash after the
// grant finds the same run again, and a crash followed by a new merge finds a different one, never a run whose
// candidate predates the merge (PIP-15). Every input is public, so the ID is no oracle for the private suite (SEC-11).
// A suite correction is a new suite number and so a new ID: a crash after a grant followed by a correction never
// adopts the run on the old revision.
func runIDOf(node, planRevision string, suiteNumber, seq int, contains []string) string {
	var b strings.Builder
	lp(&b, domainRunID)
	lp(&b, node)
	lp(&b, planRevision)
	lp(&b, strconv.Itoa(suiteNumber))
	lp(&b, strconv.Itoa(seq))
	lp(&b, mergeSetHex(contains))
	sum := sha256.Sum256([]byte(b.String()))
	return "acc-" + hex.EncodeToString(sum[:20])
}

func assignmentOf(runID string, attempt int) string {
	return "acceptance-run:" + runID + ":" + strconv.Itoa(attempt)
}
