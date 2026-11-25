// Copyright 2026 The Lightsout Authors
// SPDX-License-Identifier: Apache-2.0

package specplan

import (
	"fmt"
	"slices"
	"strings"

	"github.com/elliott-davis/lightsout/internal/forge"
	"github.com/elliott-davis/lightsout/internal/markdown"
)

// SpecDir is the directory the factory commits specs under: ".lightsout/specs/<key>/". Agent pull requests may not
// edit it (WI-18).
const SpecDir = ".lightsout/specs"

// Escape limits of the rendered spec.
const (
	escShort = 400
)

// SpecMeta is what the rendered spec records besides the plan.
type SpecMeta struct {
	Repo  string
	Issue int
	// PlanRevision is the revision of the plan being rendered, ScenarioRevision the approved scenario revision.
	PlanRevision     string
	ScenarioRevision string
	// Scenarios are the approved scenarios of a feature, in the approved order. A task or fix has none.
	Scenarios []Scenario
}

// SpecFiles renders the files the factory commits for a plan: SpecDir/<key>/spec.md for people and
// SpecDir/<key>/plan.json for the machine. The plan must be valid and agree with the metadata. Every string that
// came from the plan or the scenarios is escaped.
func SpecFiles(m SpecMeta, p *Plan) ([]forge.FileWrite, error) {
	if err := Validate(p); err != nil {
		return nil, err
	}
	if m.Issue != p.Issue || m.PlanRevision == "" || m.Repo == "" {
		return nil, bad("meta", "does not match the plan")
	}
	if p.Kind == KindFeature {
		if err := ValidateScenarios(m.Scenarios); err != nil {
			return nil, err
		}
		if m.ScenarioRevision != p.ScenarioRevision || !sameIDs(m.Scenarios, p.ScenarioIDs) {
			return nil, bad("meta.scenarios", "do not match the plan's approved scenarios")
		}
	} else if len(m.Scenarios) != 0 || m.ScenarioRevision != "" {
		return nil, bad("meta.scenarios", "only a feature has scenarios")
	}
	js, err := EncodePlan(p)
	if err != nil {
		return nil, err
	}
	dir := SpecDir + "/" + p.Key + "/"
	return []forge.FileWrite{
		{Path: dir + "spec.md", Data: []byte(renderSpec(m, p))},
		{Path: dir + "plan.json", Data: append(js, '\n')},
	}, nil
}

func sameIDs(sc []Scenario, ids []string) bool {
	a := make([]string, len(sc))
	for i, s := range sc {
		a[i] = s.ID
	}
	b := slices.Clone(ids)
	slices.Sort(a)
	slices.Sort(b)
	return slices.Equal(a, b)
}

func codes(ids []string) string {
	if len(ids) == 0 {
		return "-"
	}
	out := make([]string, len(ids))
	for i, id := range ids {
		out[i] = markdown.Code(id, escShort)
	}
	return strings.Join(out, ", ")
}

func renderSpec(m SpecMeta, p *Plan) string {
	var b strings.Builder
	b.WriteString("# Lightsout spec\n\n")
	fmt.Fprintf(&b, "- Issue: %s #%d\n", markdown.Code(m.Repo, escShort), m.Issue)
	fmt.Fprintf(&b, "- Key: %s\n", markdown.Code(p.Key, escShort))
	fmt.Fprintf(&b, "- Kind: %s\n", markdown.Code(string(p.Kind), 32))
	fmt.Fprintf(&b, "- Plan revision: %s\n", markdown.Code(m.PlanRevision, 64))
	if p.Kind == KindFeature {
		fmt.Fprintf(&b, "- Approved scenario revision: %s\n", markdown.Code(p.ScenarioRevision, 64))
	}
	fmt.Fprintf(&b, "- Complete: %t\n", p.Complete)
	fmt.Fprintf(&b, "- Estimate: %d tokens, %d GPU seconds, %d CI minutes\n", p.Estimate.Tokens, p.Estimate.GPUSeconds, p.Estimate.CIMinutes)
	if p.Kind == KindFeature {
		renderScenarios(&b, m.Scenarios)
	}
	renderSpecItems(&b, p.Spec)
	renderPRTable(&b, p.PRs)
	return b.String()
}

func renderScenarios(b *strings.Builder, scenarios []Scenario) {
	b.WriteString("\n## Scenarios\n")
	for i := range scenarios {
		s := &scenarios[i]
		fmt.Fprintf(b, "\n### %s: %s\n\n", markdown.Code(s.ID, escShort), markdown.EscapeWhole(s.Title))
		for _, part := range []struct {
			word  string
			lines []string
		}{{"Given", s.Given}, {"When", s.When}, {"Then", s.Then}} {
			for j, l := range part.lines {
				word := part.word
				if j > 0 {
					word = "And"
				}
				fmt.Fprintf(b, "- **%s** %s\n", word, markdown.EscapeWhole(l))
			}
		}
	}
}

func renderSpecItems(b *strings.Builder, items []SpecItem) {
	b.WriteString("\n## Spec items\n")
	for i := range items {
		it := &items[i]
		fmt.Fprintf(b, "\n### %s\n\n", markdown.Code(it.ID, escShort))
		for _, l := range strings.Split(it.Text, "\n") {
			if l == "" {
				b.WriteString(">\n")
				continue
			}
			b.WriteString("> " + markdown.EscapeWhole(l) + "\n")
		}
		if len(it.Scenarios) > 0 {
			fmt.Fprintf(b, "\nScenarios: %s\n", codes(it.Scenarios))
		}
	}
}

func renderPRTable(b *strings.Builder, prs []PR) {
	b.WriteString("\n## Pull requests\n\n")
	b.WriteString("| ID | Title | Depends on | Spec items | Non-switchable | Cross contracts |\n| --- | --- | --- | --- | --- | --- |\n")
	for i := range prs {
		r := &prs[i]
		ns := "no"
		if r.NonSwitchable != nil {
			ns = "yes (" + markdown.Escape(r.NonSwitchable.Category, 32) + ")"
		}
		cc := "-"
		if len(r.CrossContracts) > 0 {
			parts := make([]string, len(r.CrossContracts))
			for j, c := range r.CrossContracts {
				parts[j] = markdown.CodeWhole(c)
			}
			cc = strings.Join(parts, ", ")
		}
		title := markdown.EscapeWhole(r.Title)
		if r.AddsSwitch {
			title += " (adds the switch, default off)"
		}
		fmt.Fprintf(b, "| %s | %s | %s | %s | %s | %s |\n", markdown.Code(r.ID, escShort), title, codes(r.DependsOn), codes(r.SpecItems), ns, cc)
	}
}
