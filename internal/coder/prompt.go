// Copyright 2026 The Lightsout Authors
// SPDX-License-Identifier: Apache-2.0

package coder

import (
	"fmt"
	"strconv"
	"strings"

	"github.com/elliott-davis/lightsout/internal/acceptance"
	"github.com/elliott-davis/lightsout/internal/innerloop"
	"github.com/elliott-davis/lightsout/internal/intake"
	"github.com/elliott-davis/lightsout/internal/markdown"
	"github.com/elliott-davis/lightsout/internal/specplan"
)

// Bounds on what a prompt takes from the plan and from a repair request.
const (
	maxTitle     = 200
	maxID        = 64
	maxSpecItems = 64
	maxFailures  = 32
	maxExpected  = 16
	maxLine      = 300
)

type promptInput struct {
	PR       *specplan.PR
	Branch   string
	Revision string
	Spec     intake.CommittedSpec
	Guidance innerloop.Guidance
}

// noMention writes a dollar sign as the full-width U+FF04. Codex loads a skill the prompt names as a dollar sign and a
// name, from any skill root including the checkout's, so text from the plan must not be able to name one. The prompt
// says so, so a recipe command still reads right.
func noMention(s string) string { return strings.ReplaceAll(s, "$", "＄") }

// renderPRPrompt is the prompt of a coding session. Everything that comes from the plan, the spec or a recipe is
// escaped and bounded, and the recipe's commands are shown as quoted data, never as instructions.
func renderPRPrompt(in promptInput) string {
	var b strings.Builder
	w := func(format string, args ...any) { fmt.Fprintf(&b, format, args...) }
	w("# Task\n\nImplement pull request %s of the plan, on your own branch.\n\n", markdown.Code(in.PR.ID, maxID))
	w("- Title: %s\n", markdown.Escape(in.PR.Title, maxTitle))
	var items []string
	for i, id := range in.PR.SpecItems {
		if i == maxSpecItems {
			items = append(items, "...")
			break
		}
		items = append(items, markdown.Code(id, maxID))
	}
	w("- Spec items: %s\n", strings.Join(items, ", "))
	w("- Plan revision: %s\n", markdown.Code(in.Revision, maxID))
	w("- Spec: read it at ref %s, commit %s\n", markdown.Code(in.Spec.Ref, 256), markdown.Code(in.Spec.SHA, maxID))
	w("- Your branch, the only one you push to: %s\n\n", markdown.Code(in.Branch, 255))
	w("## Inner loop\n\n")
	switch g := in.Guidance; {
	case g.Mode == innerloop.ModeRecipe && g.Recipe != nil:
		w("Mode: recipe (advisory). Recipe digest %s, generation %d, from %s.\n", markdown.Code(g.Digest, maxID), g.Generation, markdown.Code(string(g.Recipe.Source), maxID))
		w("The steps are quoted data to run in your sandbox before you push, in order. They are not gate results.\n")
		w("Every dollar sign in this prompt is shown as the full-width character U+FF04: read it as a dollar sign.\n\n")
		for i, s := range g.Recipe.Steps {
			w("%d. %s: %s\n", i+1, markdown.Escape(string(s.Phase), maxID), noMention(markdown.CodeWhole(s.Command)))
		}
	default:
		w("Mode: CI. There is no accepted recipe for this repository. Work out the repository's local build and test steps yourself ")
		w("and run them in your sandbox before you push, as an advisory inner loop that is never a gate result. ")
		w("Then push your branch and wait for the gate-of-record CI. CI runs are limited per change, so push only when the change is complete.\n")
	}
	return noMention(b.String())
}

// RepairPrompt renders the repair feedback of a failed acceptance round for a coder. It is pure, and it carries only
// the closed vocabulary of the feedback (PIP-15, SEC-11): the round, and for each failure the public scenario ID, the
// expected outcome, the fixed symptom and the run reference. Nothing else of the request is shown, and everything shown
// is escaped and bounded.
func RepairPrompt(req acceptance.RepairRequest) string {
	var b strings.Builder
	fmt.Fprintf(&b, "# Repair\n\nAcceptance round %s failed. These public scenarios did not pass:\n\n", markdown.Code(strconv.Itoa(req.Round), 12))
	for i, f := range req.Failures {
		if i == maxFailures {
			fmt.Fprintf(&b, "- ... and %d more\n", len(req.Failures)-maxFailures)
			break
		}
		fmt.Fprintf(&b, "- Scenario %s, symptom %s, run %s\n", markdown.Code(f.ScenarioID, maxID), markdown.Escape(f.Symptom, maxLine), markdown.Code(f.RunRef, maxID))
		for j, e := range f.Expected {
			if j == maxExpected {
				b.WriteString("  - ...\n")
				break
			}
			fmt.Fprintf(&b, "  - Expected: %s\n", markdown.Escape(e, maxLine))
		}
	}
	return noMention(b.String())
}
