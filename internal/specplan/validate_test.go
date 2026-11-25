// Copyright 2026 The Lightsout Authors
// SPDX-License-Identifier: Apache-2.0

package specplan_test

import (
	"strings"
	"testing"

	"github.com/elliott-davis/lightsout/internal/specplan"
)

const scenRev = "aaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaa"

func featurePlan() *specplan.Plan {
	return &specplan.Plan{
		Kind: specplan.KindFeature, Key: "dark-mode", Issue: 42, ScenarioRevision: scenRev, ScenarioIDs: []string{"toggle", "persist"},
		Spec: []specplan.SpecItem{
			{ID: "s1", Text: "Add the switch.", Scenarios: nil},
			{ID: "s2", Text: "A toggle in the header.\nIt flips the theme.", Scenarios: []string{"toggle"}},
			{ID: "s3", Text: "Remember the choice.", Scenarios: []string{"persist"}},
		},
		PRs: []specplan.PR{
			{ID: "switch", Title: "Add the dark-mode switch", SpecItems: []string{"s1"}, AddsSwitch: true},
			{ID: "ui", Title: "Header toggle", DependsOn: []string{"switch"}, SpecItems: []string{"s2"}},
			{ID: "store", Title: "Persist the choice", DependsOn: []string{"switch"}, SpecItems: []string{"s3"}, CrossContracts: []string{"api/openapi.yaml"}},
		},
		Complete: true,
		Estimate: specplan.Estimate{Tokens: 1000, GPUSeconds: 0, CIMinutes: 12},
	}
}

func taskPlan() *specplan.Plan {
	return &specplan.Plan{
		Kind: specplan.KindTask, Key: "issue-7", Issue: 7,
		Spec:     []specplan.SpecItem{{ID: "s1", Text: "Do it."}},
		PRs:      []specplan.PR{{ID: "a", Title: "Do it", SpecItems: []string{"s1"}}},
		Complete: true, Estimate: specplan.Estimate{Tokens: 1},
	}
}

func declared() *specplan.Declared {
	return &specplan.Declared{
		Category: "schema", Rationale: "A column must exist before the code reads it.", Paths: []string{"db/migrations/**"},
		Effects: []string{"adds a nullable column"}, Callers: []string{"svc-a"}, RolloutOrder: []string{"svc-a"},
		Recovery: specplan.Recovery{Kind: "rollback", Steps: []string{"drop the column"}},
	}
}

func wantInvalid(t *testing.T, name string, p *specplan.Plan, field string) {
	t.Helper()
	err := specplan.Validate(p)
	if err == nil {
		t.Errorf("%s: accepted", name)
		return
	}
	var e *specplan.Error
	if !asError(err, &e) || e.Field != field {
		t.Errorf("%s: err = %v, want field %q", name, err, field)
	}
}

func TestValidate_ValidPlansPass(t *testing.T) {
	t.Parallel()
	for name, p := range map[string]*specplan.Plan{"feature": featurePlan(), "task": taskPlan()} {
		if err := specplan.Validate(p); err != nil {
			t.Errorf("%s: %v", name, err)
		}
	}
	p := featurePlan()
	p.PRs[1].NonSwitchable = declared()
	if err := specplan.Validate(p); err != nil {
		t.Errorf("non-switchable: %v", err)
	}
}

func TestValidate_FirstPRAddsSwitchOff(t *testing.T) { // INT-14
	t.Parallel()
	for name, tc := range map[string]struct {
		mut   func(*specplan.Plan)
		field string
	}{
		"no pr adds the switch": {func(p *specplan.Plan) { p.PRs[0].AddsSwitch = false }, "prs.adds_switch"},
		"two prs add it":        {func(p *specplan.Plan) { p.PRs[1].AddsSwitch = true }, "prs.adds_switch"},
		"switch pr has a dependency": {func(p *specplan.Plan) {
			p.PRs[0].DependsOn = []string{"ui"}
			p.PRs[1].DependsOn = nil
		}, "prs.adds_switch"},
		"switch pr non-switchable":          {func(p *specplan.Plan) { p.PRs[0].NonSwitchable = declared() }, "prs.adds_switch"},
		"a pr does not build on the switch": {func(p *specplan.Plan) { p.PRs[2].DependsOn = nil }, "prs.depends_on"},
		"task adds a switch": {func(p *specplan.Plan) {
			*p = *taskPlan()
			p.PRs[0].AddsSwitch = true
		}, "prs.adds_switch"},
	} {
		p := featurePlan()
		tc.mut(p)
		wantInvalid(t, name, p, tc.field)
	}
	// Transitive dependence on the switch counts.
	p := featurePlan()
	p.PRs[2].DependsOn = []string{"ui"}
	if err := specplan.Validate(p); err != nil {
		t.Errorf("transitive dependence: %v", err)
	}
}

func TestValidate_DependencyGraphCycleRejected(t *testing.T) { // INT-14
	t.Parallel()
	p := featurePlan()
	p.PRs[1].DependsOn = []string{"switch", "store"}
	p.PRs[2].DependsOn = []string{"switch", "ui"}
	wantInvalid(t, "cycle", p, "prs.depends_on")
	for name, deps := range map[string][]string{"self": {"switch", "ui"}, "unknown": {"switch", "nope"}, "duplicate": {"switch", "switch"}} {
		p := featurePlan()
		p.PRs[1].DependsOn = deps
		wantInvalid(t, name, p, "prs.depends_on")
	}
}

func TestValidate_EveryPRCitesSpecItems(t *testing.T) { // INT-14
	t.Parallel()
	p := featurePlan()
	p.PRs[1].SpecItems = nil
	wantInvalid(t, "no spec items", p, "prs.spec_items")
	p = featurePlan()
	p.PRs[1].SpecItems = []string{"nope"}
	wantInvalid(t, "unknown spec item", p, "prs.spec_items")
	p = featurePlan()
	p.PRs[1].SpecItems = []string{"s2", "s2"}
	wantInvalid(t, "repeated spec item", p, "prs.spec_items")
}

func TestValidate_CompletePlanCoversScenarios(t *testing.T) { // INT-5
	t.Parallel()
	p := featurePlan()
	p.Spec[2].Scenarios = nil
	wantInvalid(t, "scenario not covered", p, "spec.scenarios")
	p.Complete = false
	if err := specplan.Validate(p); err != nil {
		t.Errorf("an incomplete plan need not cover every scenario: %v", err)
	}
	p = featurePlan()
	p.Spec = append(p.Spec, specplan.SpecItem{ID: "s4", Text: "Uncited."})
	wantInvalid(t, "spec item without a pr", p, "spec")
	p.Complete = false
	if err := specplan.Validate(p); err != nil {
		t.Errorf("an incomplete plan may have uncited items: %v", err)
	}
	p = featurePlan()
	p.Spec[1].Scenarios = []string{"made-up"}
	wantInvalid(t, "unknown scenario", p, "spec.scenarios")
}

func TestValidate_UnflaggedKeyIsIssueID(t *testing.T) { // INT-5
	t.Parallel()
	for _, k := range []specplan.Kind{specplan.KindTask, specplan.KindFix} {
		p := taskPlan()
		p.Kind = k
		if err := specplan.Validate(p); err != nil {
			t.Errorf("%s: %v", k, err)
		}
		p.Key = "dark-mode"
		wantInvalid(t, string(k)+" with a switch key", p, "key")
	}
	p := taskPlan()
	p.ScenarioIDs = []string{"x"}
	wantInvalid(t, "task with scenarios", p, "scenarios")
	p = taskPlan()
	p.ScenarioRevision = scenRev
	wantInvalid(t, "task with a scenario revision", p, "scenarios")
	p = taskPlan()
	p.Spec[0].Scenarios = []string{"x"}
	wantInvalid(t, "task item with scenarios", p, "spec.scenarios")
	p = featurePlan()
	p.Key = "issue-42"
	wantInvalid(t, "feature keyed by issue", p, "switch")
	p = featurePlan()
	p.ScenarioRevision = "ABC"
	wantInvalid(t, "bad scenario revision", p, "scenario_revision")
	p = featurePlan()
	p.ScenarioIDs = nil
	wantInvalid(t, "no scenario ids", p, "scenario_ids")
	p = featurePlan()
	p.Kind = "epic"
	wantInvalid(t, "unknown kind", p, "kind")
}

func TestValidate_NonSwitchableParsedStrictly(t *testing.T) { // PIP-9
	t.Parallel()
	for name, mut := range map[string]func(*specplan.Declared){
		"unknown category": func(d *specplan.Declared) { d.Category = "vibes" },
		"no paths":         func(d *specplan.Declared) { d.Paths = nil },
		"broad path":       func(d *specplan.Declared) { d.Paths = []string{"**"} },
		"no effects":       func(d *specplan.Declared) { d.Effects = nil },
		"no recovery":      func(d *specplan.Declared) { d.Recovery = specplan.Recovery{} },
		"blank rationale":  func(d *specplan.Declared) { d.Rationale = "  " },
		"bad migration":    func(d *specplan.Declared) { d.Migration = &specplan.Migration{ID: "X", Phase: "expand"} },
	} {
		p := featurePlan()
		d := declared()
		mut(d)
		p.PRs[1].NonSwitchable = d
		wantInvalid(t, name, p, "prs.non_switchable")
	}
}

func TestValidate_EstimateRequired(t *testing.T) { // COST-1
	t.Parallel()
	for name, e := range map[string]specplan.Estimate{
		"all zero": {}, "negative": {Tokens: -1, CIMinutes: 1}, "over the bound": {Tokens: 1e15 + 1}, "gpu negative": {Tokens: 1, GPUSeconds: -5},
	} {
		p := featurePlan()
		p.Estimate = e
		wantInvalid(t, name, p, "estimate")
	}
	p := featurePlan()
	p.Estimate = specplan.Estimate{GPUSeconds: 1e15}
	if err := specplan.Validate(p); err != nil {
		t.Errorf("the bound itself: %v", err)
	}
}

func TestValidate_BoundsAndText(t *testing.T) { // SEC-1
	t.Parallel()
	long := strings.Repeat("a", 4097)
	secret := "SECRET-VALUE-\x07"
	for name, mut := range map[string]func(*specplan.Plan){
		"spec text control char": func(p *specplan.Plan) { p.Spec[0].Text = secret },
		"spec text long":         func(p *specplan.Plan) { p.Spec[0].Text = long },
		"spec text bidi":         func(p *specplan.Plan) { p.Spec[0].Text = "a\xe2\x80\xaeb" },
		"pr title newline":       func(p *specplan.Plan) { p.PRs[0].Title = "a\nb" },
		"pr title empty":         func(p *specplan.Plan) { p.PRs[0].Title = "" },
		"pr id upper":            func(p *specplan.Plan) { p.PRs[0].ID = "A" },
		"justification long":     func(p *specplan.Plan) { p.PRs[0].BudgetJustification = strings.Repeat("x", 2049) },
		"bad cross contract":     func(p *specplan.Plan) { p.PRs[2].CrossContracts = []string{"../x"} },
		"too many contracts": func(p *specplan.Plan) {
			for i := range 33 {
				p.PRs[2].CrossContracts = append(p.PRs[2].CrossContracts, "c"+strings.Repeat("a", i))
			}
		},
		"duplicate spec id": func(p *specplan.Plan) { p.Spec[1].ID = "s1" },
		"duplicate pr id":   func(p *specplan.Plan) { p.PRs[1].ID = "switch" },
	} {
		p := featurePlan()
		mut(p)
		err := specplan.Validate(p)
		if err == nil {
			t.Errorf("%s: accepted", name)
			continue
		}
		if !isInvalid(err) || strings.Contains(err.Error(), "SECRET") {
			t.Errorf("%s: err = %v", name, err)
		}
	}
	p := featurePlan()
	p.PRs = nil
	wantInvalid(t, "no prs", p, "prs")
	p = featurePlan()
	for i := range 65 {
		p.PRs = append(p.PRs, specplan.PR{ID: "p" + strings.Repeat("0", 0) + string(rune('a'+i%26)) + string(rune('a'+i/26)), Title: "t", SpecItems: []string{"s1"}})
	}
	wantInvalid(t, "too many prs", p, "prs")
}
