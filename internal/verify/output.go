// Copyright 2026 The Lightsout Authors
// SPDX-License-Identifier: Apache-2.0

package verify

import (
	"fmt"
	"slices"
	"strings"

	"github.com/elliott-davis/lightsout/internal/forge"
	"github.com/elliott-davis/lightsout/internal/markdown"
)

// Field bounds of a rendered check. Each is well inside [forge.MaxCheckOutputChars].
const (
	titleLimit   = 200
	summaryLimit = forge.MaxCheckOutputChars / 2
	textLimit    = forge.MaxCheckOutputChars / 2
	itemLimit    = 200
)

// lightsOnRisk is the fixed line a lights-on verdict carries: what the install check could not rule out (#25).
const lightsOnRisk = "\nThe branch rules' bypass list was not shown to the factory, so a push that bypasses the merge queue " +
	"is not ruled out, and every merge needs an owner's lights-on approval of the exact head.\n"

// advisoryNote is the fixed line every check of an advisory repository carries: the verdict does not gate the merge.
const advisoryNote = "\nlightsout/verify is not a required check on this branch (advisory: verify.advisoryRepos in the install config), " +
	"so this verdict does not gate the merge.\n"

// Render is the check output of a verdict (PIP-1): the disposition and the stage by stage reasons, as the pull request
// shows them. Every string that came from the forge, a plan, a pull request or a repository is escaped, and each field
// is bounded, with a line saying how many items were left out.
func Render(v Verdict) forge.CheckOutput {
	summary := []string{
		fmt.Sprintf("**Disposition:** %s\n", markdown.Code(string(v.Disposition), 32)),
		fmt.Sprintf("**Route:** %s\n", markdown.Code(string(v.Route), 32)),
		fmt.Sprintf("**Candidate:** %s\n", markdown.Code(v.CandidateSHA, 64)),
	}
	if slices.ContainsFunc(v.Stages, func(s Stage) bool { return slices.Contains(s.Reasons, ReasonListHidden) }) {
		summary = append(summary, lightsOnRisk)
	}
	if v.Rules.Mode == RulesAdvisory {
		summary = append(summary, advisoryNote)
	}
	for _, s := range v.Stages {
		line := fmt.Sprintf("- %s: %s", markdown.Code(s.ID, 64), markdown.Escape(string(s.Disposition), 32))
		if len(s.Reasons) > 0 {
			rs := make([]string, len(s.Reasons))
			for i, r := range s.Reasons {
				rs[i] = markdown.Escape(r, itemLimit)
			}
			line += " (" + strings.Join(rs, ", ") + ")"
		}
		summary = append(summary, line+"\n")
	}
	var text []string
	for i := range v.RequiredApprovals {
		t := &v.RequiredApprovals[i]
		var paths []string
		for _, p := range t.Paths {
			paths = append(paths, markdown.Code(p, itemLimit))
		}
		text = append(text, fmt.Sprintf("- needs %s for %s revision %s\n", markdown.Code(string(t.Operation), 64),
			strings.Join(paths, ", "), markdown.Code(t.Revision, 64)))
	}
	for _, f := range v.Features {
		text = append(text, fmt.Sprintf("- feature %s\n", markdown.Code(f, itemLimit)))
	}
	return forge.CheckOutput{
		Title:   markdown.Escape("Lightsout verify: "+string(v.Disposition), titleLimit),
		Summary: fit(summary, summaryLimit, "stages"),
		Text:    fit(text, textLimit, "items"),
	}
}

// fit joins the lines within limit bytes, naming how many were left out.
func fit(lines []string, limit int, noun string) string {
	out, err := markdown.FitGroups(lines, limit, noun)
	if err != nil {
		return fmt.Sprintf("%d %s not shown.", len(lines), noun)
	}
	return out
}

// AdmissionOutput is the output of the admission check on a pull request head: a fixed title and reasons that are
// fixed words.
func AdmissionOutput(title string, reasons []string) forge.CheckOutput {
	lines := make([]string, len(reasons))
	for i, r := range reasons {
		lines[i] = "- " + markdown.Escape(r, itemLimit) + "\n"
	}
	return forge.CheckOutput{Title: markdown.Escape(title, titleLimit), Summary: fit(lines, summaryLimit, "reasons")}
}

// LeftQueueOutput is the output of an in-progress run the repository pass completes as cancelled, on a candidate that
// left every active merge group. Like the Retrying output it carries the advisory note in an advisory repository.
func LeftQueueOutput(rs *repoState) forge.CheckOutput {
	out := AdmissionOutput("Candidate left the queue", []string{ReasonCandidateLeftQueue})
	if rs.RulesMode == string(RulesAdvisory) {
		out.Summary += advisoryNote
	}
	return out
}

// RevokedOutput is the output of a failure that supersedes a pass the factory published and can no longer stand
// behind (a drift, or a halt).
func RevokedOutput(reason string) forge.CheckOutput {
	return forge.CheckOutput{
		Title:   "Lightsout verify: pass revoked",
		Summary: "The pass the factory published for this candidate no longer holds: " + markdown.Escape(reason, itemLimit) + "\n",
	}
}
