// Copyright 2026 The Lightsout Authors
// SPDX-License-Identifier: Apache-2.0

package nonswitch

import (
	"errors"
	"strings"
	"testing"

	"github.com/google/go-cmp/cmp"

	"github.com/elliott-davis/lightsout/internal/contract"
	"github.com/elliott-davis/lightsout/internal/oracle"
	"github.com/elliott-davis/lightsout/internal/shape"
)

func TestDeclaration_Validate(t *testing.T) { // PIP-9
	t.Parallel()
	long := func(n int) string { return strings.Repeat("a", n) }
	many := func(n int, prefix string) []string {
		out := make([]string, n)
		for i := range out {
			out[i] = prefix + strings.Repeat("x", i/26+1) + string(rune('a'+i%26))
		}
		return out
	}
	tests := map[string]struct {
		mod   func(d *Declaration)
		field string // empty: valid
	}{
		"valid":                          {func(*Declaration) {}, ""},
		"valid without callers":          {func(d *Declaration) { d.Callers = nil }, ""},
		"valid migration":                {func(d *Declaration) { d.Migration = &Migration{ID: "orders.v2-x", Phase: PhaseExpand} }, ""},
		"valid newline in effect":        {func(d *Declaration) { d.Effects = []string{"a\n\tb"} }, ""},
		"space in change":                {func(d *Declaration) { d.Change = "change 7" }, "change"},
		"blank change":                   {func(d *Declaration) { d.Change = " " }, "change"},
		"trailing space in change":       {func(d *Declaration) { d.Change = "change-7 " }, "change"},
		"NBSP in change":                 {func(d *Declaration) { d.Change = "change\u00a07" }, "change"},
		"empty change":                   {func(d *Declaration) { d.Change = "" }, "change"},
		"long change":                    {func(d *Declaration) { d.Change = long(257) }, "change"},
		"invalid utf8 change":            {func(d *Declaration) { d.Change = "a\xffb" }, "change"},
		"control in change":              {func(d *Declaration) { d.Change = "a\nb" }, "change"},
		"zero PR":                        {func(d *Declaration) { d.PR = 0 }, "pr"},
		"unknown category":               {func(d *Declaration) { d.Category = "other" }, "category"},
		"blank rationale":                {func(d *Declaration) { d.Rationale = " \n\t" }, "rationale"},
		"long rationale":                 {func(d *Declaration) { d.Rationale = long(4097) }, "rationale"},
		"rationale at limit":             {func(d *Declaration) { d.Rationale = long(4096) }, ""},
		"NUL in rationale":               {func(d *Declaration) { d.Rationale = "a\x00b" }, "rationale"},
		"escape in rationale":            {func(d *Declaration) { d.Rationale = "a\x1b[31m" }, "rationale"},
		"no paths":                       {func(d *Declaration) { d.Paths = nil }, "paths"},
		"too many paths":                 {func(d *Declaration) { d.Paths = many(65, "p") }, "paths"},
		"invalid pattern":                {func(d *Declaration) { d.Paths = []string{"a//b"} }, "paths"},
		"duplicate path":                 {func(d *Declaration) { d.Paths = []string{"a/**", "a/**"} }, "paths"},
		"no effects":                     {func(d *Declaration) { d.Effects = nil }, "effects"},
		"too many effects":               {func(d *Declaration) { d.Effects = many(33, "e") }, "effects"},
		"blank effect":                   {func(d *Declaration) { d.Effects = []string{"  "} }, "effects"},
		"long effect":                    {func(d *Declaration) { d.Effects = []string{long(2049)} }, "effects"},
		"unknown recovery kind":          {func(d *Declaration) { d.Recovery.Kind = "pray" }, "recovery.kind"},
		"no recovery steps":              {func(d *Declaration) { d.Recovery.Steps = nil }, "recovery.steps"},
		"forward recovery":               {func(d *Declaration) { d.Recovery.Kind = RecoveryForward }, ""},
		"too many steps":                 {func(d *Declaration) { d.Recovery.Steps = many(33, "s") }, "recovery.steps"},
		"too many callers":               {func(d *Declaration) { d.Callers = many(257, "c") }, "callers"},
		"rationale with bidi override":   {func(d *Declaration) { d.Rationale = "adds a column\u202e" }, "rationale"},
		"effect with zero-width space":   {func(d *Declaration) { d.Effects = []string{"a\u200bb"} }, "effects"},
		"recovery step with C1 control":  {func(d *Declaration) { d.Recovery.Steps = []string{"drop\u0085it"} }, "recovery.steps"},
		"effect with DEL":                {func(d *Declaration) { d.Effects = []string{"a\x7fb"} }, "effects"},
		"caller with isolate":            {func(d *Declaration) { d.Callers = []string{"svc\u2066"} }, "callers"},
		"rollout with zero-width space":  {func(d *Declaration) { d.RolloutOrder = []string{"a\u200bb"} }, "rolloutOrder"},
		"change with bidi override":      {func(d *Declaration) { d.Change = "change\u202e" }, "change"},
		"duplicate caller":               {func(d *Declaration) { d.Callers = []string{"a", "a"} }, "callers"},
		"caller with space":              {func(d *Declaration) { d.Callers = []string{"a b"} }, "callers"},
		"caller with control":            {func(d *Declaration) { d.Callers = []string{"a\x01"} }, "callers"},
		"empty rollout order":            {func(d *Declaration) { d.RolloutOrder = nil }, "rolloutOrder"},
		"duplicate rollout":              {func(d *Declaration) { d.RolloutOrder = []string{"a", "a"} }, "rolloutOrder"},
		"invalid utf8 rollout":           {func(d *Declaration) { d.RolloutOrder = []string{"\xff"} }, "rolloutOrder"},
		"migration with bad ID":          {func(d *Declaration) { d.Migration = &Migration{ID: "Bad", Phase: PhaseExpand} }, "migration.id"},
		"migration with unknown phase":   {func(d *Declaration) { d.Migration = &Migration{ID: "m", Phase: "later"} }, "migration.phase"},
		"migration ID starting with dot": {func(d *Declaration) { d.Migration = &Migration{ID: ".m", Phase: PhaseExpand} }, "migration.id"},
	}
	for name, tc := range tests {
		t.Run(name, func(t *testing.T) {
			t.Parallel()
			d := newDecl()
			tc.mod(d)
			err := d.Validate()
			if tc.field == "" {
				if err != nil {
					t.Fatalf("Validate = %v, want nil", err)
				}
				return
			}
			var de *DeclarationError
			if !errors.As(err, &de) || !errors.Is(err, ErrInvalidDeclaration) {
				t.Fatalf("Validate = %v, want a DeclarationError", err)
			}
			if de.Field != tc.field {
				t.Errorf("Field = %q, want %q", de.Field, tc.field)
			}
		})
	}
	t.Run("nil", func(t *testing.T) {
		t.Parallel()
		var d *Declaration
		if !errors.Is(d.Validate(), ErrInvalidDeclaration) {
			t.Error("a nil declaration is invalid")
		}
	})
}

func TestDeclaration_RejectsPatternMatchingEverything(t *testing.T) { // PIP-9
	t.Parallel()
	for _, p := range []string{"**", "**/*", "*/**", "?*/**", "**/**", "*.sql"} {
		t.Run("rejects "+p, func(t *testing.T) {
			t.Parallel()
			d := newDecl()
			d.Paths = []string{p}
			if err := d.Validate(); !errors.Is(err, ErrInvalidDeclaration) {
				t.Errorf("Validate(%q) = %v, want invalid", p, err)
			}
		})
	}
	for _, p := range []string{"db/migrations/**", "go.mod"} {
		t.Run("accepts "+p, func(t *testing.T) {
			t.Parallel()
			d := newDecl()
			d.Paths = []string{p}
			if err := d.Validate(); err != nil {
				t.Errorf("Validate(%q) = %v", p, err)
			}
		})
	}
}

func TestDeclaration_IsolationIsShapeInput(t *testing.T) { // PIP-9, INT-18
	t.Parallel()
	d := newDecl()
	item := shape.PlanItem{Change: d.Change, PR: d.PR, Revision: "plan-1", NonSwitchable: d.Isolation()}
	if diff := cmp.Diff(d.Paths, item.NonSwitchable.Paths); diff != "" {
		t.Errorf("Paths mismatch (-want +got):\n%s", diff)
	}
	item.NonSwitchable.Paths[0] = "mutated"
	if d.Paths[0] == "mutated" {
		t.Error("Isolation shares the declaration's paths")
	}
}

func TestDeclaration_DigestOrderAndDomains(t *testing.T) { // PIP-9
	t.Parallel()
	base := newDecl()
	want := base.Digest()
	if !strings.HasPrefix(want, "sha256:") || len(want) != len("sha256:")+64 {
		t.Fatalf("Digest = %q", want)
	}
	same := newDecl()
	same.Paths = []string{"go.mod", "db/migrations/**"}
	same.Effects = []string{"writes keep working", "orders gains a nullable column"}
	same.Callers = []string{"svc-b", "svc-a"}
	if same.Digest() != want {
		t.Error("the order of paths, effects and callers must not matter")
	}
	for name, mod := range map[string]func(d *Declaration){
		"rollout order": func(d *Declaration) { d.RolloutOrder = []string{"svc-a", "svc-b"} },
		"steps order":   func(d *Declaration) { d.Recovery.Steps = []string{"redeploy svc-a", "drop the column"} },
		"migration":     func(d *Declaration) { d.Migration = &Migration{ID: "m", Phase: PhaseExpand} },
		"phase": func(d *Declaration) {
			d.Migration = &Migration{ID: "m", Phase: PhaseContract}
		},
		"category":  func(d *Declaration) { d.Category = CategoryData },
		"rationale": func(d *Declaration) { d.Rationale += "!" },
		"pr":        func(d *Declaration) { d.PR++ },
		"change":    func(d *Declaration) { d.Change += "x" },
		"kind":      func(d *Declaration) { d.Recovery.Kind = RecoveryForward },
	} {
		d := newDecl()
		mod(d)
		if d.Digest() == want {
			t.Errorf("%s: digest unchanged", name)
		}
	}
	// A nil migration encodes as null, and a migration is never the same as none.
	m := newDecl()
	m.Migration = &Migration{}
	if m.Digest() == want {
		t.Error("an empty migration equals no migration")
	}
	// Every domain gives another digest of the same payload.
	hex := strings.TrimPrefix(want, "sha256:")
	for _, dom := range []string{impactDomain, recoveryDomain, recordDomain, observedDomain} {
		if hexSum(canonical(dom, base.json())) == hex {
			t.Errorf("domain %q gives the declaration digest", dom)
		}
	}
	if hexSum(canonical(declarationDomain, base.json())) != hex {
		t.Error("Digest is not the declaration domain over the payload")
	}
}

func approvalFor(t *testing.T, d *Declaration, cov Coverage) string {
	t.Helper()
	h, err := History{}.Observe(d)
	if err != nil {
		t.Fatal(err)
	}
	a, err := d.Approval(h, cov)
	if err != nil {
		t.Fatal(err)
	}
	return a.ImpactRevision + "/" + a.RecoveryRevision
}

func TestApproval_EveryEditChangesRevision(t *testing.T) { // PIP-9
	t.Parallel()
	cov := Coverage{}
	want := approvalFor(t, newDecl(), cov)
	tests := map[string]func(d *Declaration){
		"category":   func(d *Declaration) { d.Category = CategoryAPI },
		"rationale":  func(d *Declaration) { d.Rationale = "another reason" },
		"effect":     func(d *Declaration) { d.Effects = append(d.Effects, "new effect") },
		"path":       func(d *Declaration) { d.Paths = append(d.Paths, "docs/**") },
		"migration":  func(d *Declaration) { d.Migration = &Migration{ID: "m", Phase: PhaseExpand} },
		"step":       func(d *Declaration) { d.Recovery.Steps = []string{"just pray"} },
		"kind":       func(d *Declaration) { d.Recovery.Kind = RecoveryForward },
		"step order": func(d *Declaration) { d.Recovery.Steps = []string{"redeploy svc-a", "drop the column"} },
	}
	for name, mod := range tests {
		d := newDecl()
		mod(d)
		if got := approvalFor(t, d, cov); got == want {
			t.Errorf("%s: revisions unchanged", name)
		}
	}
	t.Run("approval carries callers and rollout", func(t *testing.T) {
		t.Parallel()
		d := newDecl()
		h, err := History{}.Observe(d)
		if err != nil {
			t.Fatal(err)
		}
		a, err := d.Approval(h, cov)
		if err != nil {
			t.Fatal(err)
		}
		if a.Generation != 1 || len(a.Callers) != 2 || a.RolloutOrder[0] != "svc-b" {
			t.Errorf("approval = %+v", a)
		}
	})
	t.Run("refuses", func(t *testing.T) {
		t.Parallel()
		d := newDecl()
		h, err := History{}.Observe(d)
		if err != nil {
			t.Fatal(err)
		}
		if _, err := d.Approval(History{Generation: h.Generation, Digest: "sha256:other"}, cov); err == nil {
			t.Error("a history of another declaration")
		}
		if _, err := d.Approval(History{Generation: 0, Digest: h.Digest}, cov); err == nil {
			t.Error("generation 0")
		}
		bad := newDecl()
		bad.Paths = nil
		if _, err := bad.Approval(h, cov); err == nil {
			t.Error("an invalid declaration")
		}
	})
}

func gapCoverage(path string, missing ...contract.Observable) Coverage {
	return CoverageOf(&oracle.Decision{
		Reasons: []oracle.Reason{oracle.ReasonOracleIncomplete},
		Gaps:    []oracle.Gap{{Path: path, Missing: missing}},
	})
}

func TestApproval_CoverageGapChangesRevision(t *testing.T) { // PIP-9
	t.Parallel()
	d := newDecl()
	full := approvalFor(t, d, CoverageOf(&oracle.Decision{}))
	queued := approvalFor(t, d, gapCoverage("x", contract.ObservableQueuedJobs))
	reads := approvalFor(t, d, gapCoverage("x", contract.ObservableReads))
	if full == queued || full == reads || queued == reads {
		t.Errorf("revisions: full %s, queued %s, reads %s", full, queued, reads)
	}
	if again := approvalFor(t, d, gapCoverage("x", contract.ObservableQueuedJobs)); again != queued {
		t.Error("an identical gap must give the same revision")
	}
	if other := approvalFor(t, d, gapCoverage("y", contract.ObservableQueuedJobs)); other == queued {
		t.Error("the path of the gap is part of the revision")
	}
	t.Run("coverage order does not matter", func(t *testing.T) {
		t.Parallel()
		a := CoverageOf(&oracle.Decision{
			Reasons: []oracle.Reason{oracle.ReasonOracleMissing, oracle.ReasonOracleIncomplete},
			Gaps: []oracle.Gap{
				{Path: "b", Missing: []contract.Observable{contract.ObservableWrites, contract.ObservableReads}},
				{Path: "a", Missing: []contract.Observable{contract.ObservableEvents}},
			},
		})
		b := Coverage{
			Reasons: []oracle.Reason{oracle.ReasonOracleIncomplete, oracle.ReasonOracleMissing},
			Gaps: []oracle.Gap{
				{Path: "a", Missing: []contract.Observable{contract.ObservableEvents}},
				{Path: "b", Missing: []contract.Observable{contract.ObservableReads, contract.ObservableWrites}},
			},
		}
		if d.ImpactRevision(a) != d.ImpactRevision(b) {
			t.Error("revision depends on the order of the coverage")
		}
	})
}

func TestCoverageOf(t *testing.T) { // PIP-9
	t.Parallel()
	c := CoverageOf(nil)
	if c.Reasons == nil || c.Gaps == nil {
		t.Error("CoverageOf(nil) returns nil slices")
	}
	src := &oracle.Decision{
		Reasons: []oracle.Reason{oracle.ReasonProtectedPath, oracle.ReasonOracleMissing},
		Gaps:    []oracle.Gap{{Path: "a", Missing: []contract.Observable{contract.ObservableWrites, contract.ObservableReads}}},
	}
	c = CoverageOf(src)
	if diff := cmp.Diff([]oracle.Reason{oracle.ReasonOracleMissing}, c.Reasons); diff != "" {
		t.Errorf("Reasons (-want +got):\n%s", diff)
	}
	c.Gaps[0].Missing[0] = "mutated"
	if src.Gaps[0].Missing[0] != contract.ObservableWrites {
		t.Error("CoverageOf shares the oracle decision's slices")
	}
}

func TestImpactRevision_PurposeDomainSeparated(t *testing.T) { // PIP-9
	t.Parallel()
	d := newDecl()
	cov := gapCoverage("x", contract.ObservableReads)
	got := strings.TrimPrefix(d.ImpactRevision(cov), "sha256:")
	p := d.impact(cov)
	if hexSum(canonical(impactDomain, p)) != got {
		t.Fatal("ImpactRevision is not the impact domain over the payload")
	}
	if hexSum(canonical("lightsout/lights-on-impact/v1\n", p)) == got {
		t.Error("another domain gives the same value")
	}
	if hexSum(canonical(recoveryDomain, p)) == got {
		t.Error("the recovery domain gives the same value")
	}
	noPurpose := struct {
		Category  string         `json:"category"`
		Rationale string         `json:"rationale"`
		Effects   []string       `json:"effects"`
		Paths     []string       `json:"paths"`
		Migration *jsonMigration `json:"migration"`
		Coverage  jsonCoverage   `json:"coverage"`
	}{p.Category, p.Rationale, p.Effects, p.Paths, p.Migration, p.Coverage}
	if hexSum(canonical(impactDomain, noPurpose)) == got {
		t.Error("the same fields without the purpose tag give the same value")
	}
	if p.Purpose != "pip-9" {
		t.Errorf("purpose = %q", p.Purpose)
	}
}
