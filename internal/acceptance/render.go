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

// postReceipt posts a receipt unless a comment of the factory that starts with the marker line and equals the body
// is there already (the copy of intake's postReceipts). A marked comment that differs (edited by someone else) is
// posted again. The post is an external write, so the halt rule applies.
func (s *Service) postReceipt(ctx context.Context, repo forge.RepoID, issue int, scope, event, content string) error {
	marker := markerLine(scope, event)
	body := marker + "\n" + content
	comments, err := s.d.Forge.ListComments(ctx, repo, issue)
	if err != nil {
		return fmt.Errorf("list comments: %w", err)
	}
	marked := false
	for i := range comments {
		c := &comments[i]
		if c.Author.ID != s.cfg.FactoryActorID || !strings.HasPrefix(c.Body, marker) {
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
	if gerr := s.guard(ctx); gerr != nil {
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
		if err := s.guard(ctx); err != nil {
			return err
		}
		if err := s.d.Forge.RemoveLabel(ctx, repo, issue.Number, l); err != nil && !errors.Is(err, forge.ErrNotFound) {
			return fmt.Errorf("remove label: %w", err)
		}
	}
	if !have {
		if err := s.guard(ctx); err != nil {
			return err
		}
		if err := s.d.Forge.AddLabels(ctx, repo, issue.Number, want); err != nil {
			return fmt.Errorf("add label: %w", err)
		}
	}
	return nil
}

// ---- receipt bodies: public scenario IDs, approved Then text, fixed symptom texts, the run ID, the candidate SHA, the
// artifact and switch-config digests, and the suite and intent revisions, all escaped ----

func code(s string) string { return markdown.Code(s, shaLimit) }

func pinsLines(r *runRow) string {
	var b strings.Builder
	fmt.Fprintf(&b, "- run: %s (attempt %d)\n", code(r.RunID), r.Attempt)
	fmt.Fprintf(&b, "- candidate: %s\n", code(r.Record.CandidateSHA))
	fmt.Fprintf(&b, "- artifact: %s\n", code(r.Record.ArtifactDigest))
	fmt.Fprintf(&b, "- switch config: %s\n", code(r.Record.SwitchConfigDigest))
	fmt.Fprintf(&b, "- suite revision: %s\n", code(string(r.Record.SuiteRevision)))
	fmt.Fprintf(&b, "- intent revision: %s\n", code(r.Record.IntentRevision))
	return b.String()
}

// renderRunning is the running receipt. corrects and replaced, when set, name the failed run and its suite revision
// that a correction of the private suite follows. They are public IDs; the correction's reason is never rendered.
func renderRunning(r *runRow, retry bool, corrects, replaced string) string {
	head := "Acceptance is running the approved scenarios against the merged feature with the switch on."
	if retry {
		head = "The runner of the last attempt did not report. Acceptance started another attempt."
	}
	if corrects != "" {
		head += "\n\nThis run follows a correction of the private suite after run " + code(corrects) +
			" failed on revision " + code(replaced) + "."
	}
	return head + "\n\n" + pinsLines(r)
}

func renderPassed(r *runRow) string {
	var b strings.Builder
	b.WriteString("Acceptance passed. Every approved scenario passed against the candidate with the switch on.\n\n")
	b.WriteString(pinsLines(r))
	b.WriteString("\nScenarios: ")
	ids := make([]string, 0, len(r.Results))
	for _, x := range r.Results {
		ids = append(ids, markdown.Code(x.ScenarioID, idLimit))
	}
	b.WriteString(strings.Join(ids, ", "))
	b.WriteString("\n\nThe feature stays dark until the owner enables it.\n")
	return b.String()
}

func feedbackTable(fbs []Feedback) string {
	var b strings.Builder
	b.WriteString("| Scenario | Expected | Symptom |\n| --- | --- | --- |\n")
	for _, fb := range fbs {
		expected := seeScenario
		if len(fb.Expected) > 0 {
			parts := make([]string, len(fb.Expected))
			for i, t := range fb.Expected {
				parts[i] = markdown.Escape(t, thenLimit)
			}
			expected = strings.Join(parts, "; ")
		}
		fmt.Fprintf(&b, "| %s | %s | %s |\n", markdown.Code(fb.ScenarioID, idLimit), expected, fb.Symptom)
	}
	return b.String()
}

func renderFailed(r *runRow, fbs []Feedback, repairs, limit int) string {
	var b strings.Builder
	fmt.Fprintf(&b, "Acceptance failed. A repair was requested (%d of %d). The feature stays dark.\n\n", repairs, limit)
	b.WriteString(pinsLines(r))
	b.WriteString("\n")
	b.WriteString(feedbackTable(fbs))
	return b.String()
}

func renderBlocked(r *runRow, fbs []Feedback, limit int) string {
	var b strings.Builder
	fmt.Fprintf(&b, "Acceptance failed and the repair limit (%d) is used up. The feature is blocked and the owner was paged. It stays dark.\n\n", limit)
	b.WriteString(pinsLines(r))
	if len(fbs) > 0 {
		b.WriteString("\n")
		b.WriteString(feedbackTable(fbs))
	}
	return b.String()
}

func renderRunnerGone(r *runRow, attempts int) string {
	return fmt.Sprintf("No runner reported after %d attempts. The feature is blocked and the owner was paged. It stays dark.\n\n", attempts) + pinsLines(r)
}

func renderMergedWithoutPass(prs []int) string {
	parts := make([]string, len(prs))
	for i, n := range prs {
		parts[i] = "#" + strconv.Itoa(n)
	}
	return "Acceptance is blocked: " + strings.Join(parts, ", ") +
		" merged without a published Verify pass. The owner was paged. The block stays until the owner resolves it; a new plan revision does not lift it. The feature stays dark.\n"
}

func renderWait(reason string, blocking []string) string {
	switch reason {
	case waitSuiteNotElig:
		var b strings.Builder
		b.WriteString("Acceptance is waiting: the private suite is not ready for a run.")
		if len(blocking) > 0 {
			ids := make([]string, len(blocking))
			for i, id := range blocking {
				ids[i] = markdown.Code(id, idLimit)
			}
			b.WriteString(" Scenarios without approved coverage: " + strings.Join(ids, ", ") + ".")
		}
		b.WriteString("\n")
		return b.String()
	case waitCandidate:
		return "Acceptance is waiting: no merged build with a verified artifact and the switch on is available yet.\n"
	case waitNotAttested:
		return "Acceptance is waiting: the private suite needs a coverage attestation (a test was disclosed as a public regression test).\n"
	case waitIntent:
		return "Acceptance is waiting: the approved scenarios changed or an edit awaits approval.\n"
	case waitLedgerFull:
		return "Acceptance is blocked: too many merges are attributed to this feature to track. The owner must look.\n"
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
const domainRunID = "lightsout.acceptance.run-id.v1"

// runIDOf names run number seq of a feature at a plan revision and suite head, for the merge set contains: "acc-" and
// 40 hex digits of the SHA-256 over the length-prefixed fields. It is deterministic, so a crash after the grant finds
// the same run again, and a crash followed by a new merge finds a different one, never a run whose candidate predates
// the merge (PIP-15).
func runIDOf(node, planRevision string, head holdout.Revision, seq int, contains []string) string {
	var cs strings.Builder
	for _, c := range slices.Sorted(slices.Values(contains)) {
		lp(&cs, c)
	}
	set := sha256.Sum256([]byte(cs.String()))
	var b strings.Builder
	lp(&b, domainRunID)
	lp(&b, node)
	lp(&b, planRevision)
	lp(&b, string(head))
	lp(&b, strconv.Itoa(seq))
	lp(&b, hex.EncodeToString(set[:]))
	sum := sha256.Sum256([]byte(b.String()))
	return "acc-" + hex.EncodeToString(sum[:20])
}

func assignmentOf(runID string, attempt int) string {
	return "acceptance-run:" + runID + ":" + strconv.Itoa(attempt)
}
