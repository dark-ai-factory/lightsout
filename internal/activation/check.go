// Copyright 2026 The Lightsout Authors
// SPDX-License-Identifier: Apache-2.0

package activation

import (
	"context"
	"fmt"
	"regexp"
	"strconv"
	"strings"

	"github.com/elliott-davis/lightsout/internal/forge"
	"github.com/elliott-davis/lightsout/internal/markdown"
)

// CheckName is the name of the check run that shows the plan.
const CheckName = "lightsout/contract-activation"

// codeLimit bounds each repository-supplied string in the check output, before escaping can lengthen it.
const codeLimit = 200

// CheckRun is the plan as a check run on its head commit, for the owners who must approve it (CON-2). The run is
// completed and neutral: the plan informs and is never gate evidence. A neutral conclusion satisfies a required
// check, so this check must never be configured as one.
//
// The summary lists each owner area with the exact command that approves it, and nothing else in it looks like
// one. Every value that came from the repository goes through [markdown.Code], so a path cannot add a line, a
// mention, a link or an approval command. If the complete summary would not fit [forge.MaxCheckOutputChars] the
// summary says so and lists no command at all: a partial list of approval commands is never published. The text
// carries the paths of each area, the validation results and the changed contract files, in that order. It drops
// whole entries that do not fit, trying the later ones, and ends with a line that counts the entries left out. When
// no entry fits, the text is one fixed line that counts the entries, so the check is still published.
func (p *Plan) CheckRun() (forge.CheckRunInput, error) {
	in := forge.CheckRunInput{
		HeadSHA: p.head, Name: CheckName, Status: forge.CheckCompleted, Conclusion: forge.ConclusionNeutral,
	}
	title, summary := "Contract activation plan", p.summary()
	if len(summary) > forge.MaxCheckOutputChars {
		title = "Contract activation plan is too large to list"
		summary = fmt.Sprintf("This plan has %d owner areas, too many to list in one check run. Split the proposal.", len(p.areas))
	}
	groups := p.textGroups()
	text, err := markdown.FitGroupsSkipping(groups, forge.MaxCheckOutputChars, "entries")
	if err != nil {
		// No group fits. The text is only detail, so a fixed line stands in for it and the
		// summary, with its approval commands, is still published.
		text = fmt.Sprintf("The plan details are too large to list: %d entries.\n", len(groups))
	}
	in.Output = forge.CheckOutput{Title: title, Summary: summary, Text: text}
	return in, nil
}

func (p *Plan) summary() string {
	var b strings.Builder
	b.WriteString("### Contract activation plan\n\n")
	fmt.Fprintf(&b, "- Digest: %s\n", code(p.digest))
	fmt.Fprintf(&b, "- Pull request: #%d\n", p.pr)
	fmt.Fprintf(&b, "- Head: %s\n", code(p.head))
	fmt.Fprintf(&b, "- Trusted base: %s\n", code(p.base))
	fmt.Fprintf(&b, "- Active generation: %s\n\n", code(strconv.Itoa(p.generation)))
	fmt.Fprintf(&b, "#### Approvals needed (%d)\n\n", len(p.areas))
	for _, a := range p.areas {
		fmt.Fprintf(&b, "- Area %s (%d paths): approve with `/lightsout %s %s`\n", code(a.Key), len(a.Paths), VerbName, a.Revision)
	}
	return b.String()
}

// textGroups are the entries of the check's text, each a block of whole lines.
func (p *Plan) textGroups() []string {
	var groups []string
	// Owners need the area path lists most, so they come first.
	for _, a := range p.areas {
		var b strings.Builder
		fmt.Fprintf(&b, "Area %s\n", code(a.Key))
		for _, path := range a.Paths {
			fmt.Fprintf(&b, "- %s\n", code(path))
		}
		b.WriteString("\n")
		groups = append(groups, b.String())
	}
	if len(p.validation) > 0 {
		var b strings.Builder
		b.WriteString("Validation:\n")
		for _, v := range p.validation {
			fmt.Fprintf(&b, "- %s\n", code(v))
		}
		b.WriteString("\n")
		groups = append(groups, b.String())
	}
	for _, c := range p.changed {
		var b strings.Builder
		fmt.Fprintf(&b, "- Contract file %s %s\n", c.status, code(c.path))
		for _, g := range c.gates {
			req := "advisory"
			if g.mandatory {
				req = "mandatory"
			}
			fmt.Fprintf(&b, "  - Gate %s %s: producer %s, workflow %s at %s, check %s (%s)\n",
				g.kind, code(g.name), code(g.ref.ProducerID), code(string(g.ref.WorkflowID)), code(g.ref.WorkflowRevision), code(g.ref.CheckID), req)
		}
		b.WriteString("\n")
		groups = append(groups, b.String())
	}
	return groups
}

var commandWord = regexp.MustCompile(`(?i)/lightsout`)

// code renders repository text as a code span. It also breaks the command word, so no repository text, escaped or
// not, can read as an approval command.
func code(s string) string {
	return commandWord.ReplaceAllString(markdown.Code(s, codeLimit), `\x2flightsout`)
}

// CheckWriter is the part of the forge that publishes check runs.
type CheckWriter interface {
	CreateCheckRun(ctx context.Context, repo forge.RepoID, in forge.CheckRunInput) (forge.CheckRun, error)
}

// PublishPlan publishes the plan as a check run on its head commit. It only writes the check: it approves
// nothing, and the run is never gate evidence.
func PublishPlan(ctx context.Context, w CheckWriter, p *Plan) (forge.CheckRun, error) {
	in, err := p.CheckRun()
	if err != nil {
		return forge.CheckRun{}, err
	}
	run, err := w.CreateCheckRun(ctx, p.repo, in)
	if err != nil {
		return forge.CheckRun{}, fmt.Errorf("publish contract activation plan: %w", err)
	}
	return run, nil
}
