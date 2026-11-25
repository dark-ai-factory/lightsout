// Copyright 2026 The Lightsout Authors
// SPDX-License-Identifier: Apache-2.0

package fix_test

import (
	"errors"
	"strings"
	"testing"

	"github.com/google/go-cmp/cmp"

	"github.com/elliott-davis/lightsout/internal/fix"
	"github.com/elliott-davis/lightsout/internal/specplan"
)

func TestRecord_ValidateBounds(t *testing.T) { // INT-17
	t.Parallel()
	if err := func() error { r := goodRecord(); return r.Validate() }(); err != nil {
		t.Fatalf("good record: %v", err)
	}
	long := strings.Repeat("x", 4097)
	tests := []struct {
		name  string
		mod   func(*fix.Record)
		field string
	}{
		{"empty observed", func(r *fix.Record) { r.Report.Observed = "" }, "report.observed"},
		{"long expected", func(r *fix.Record) { r.Report.Expected = long }, "report.expected"},
		{"NUL in correction", func(r *fix.Record) { r.Correction = "a\x00b" }, "correction"},
		{"escape in correction", func(r *fix.Record) { r.Correction = "a\x1b[31m" }, "correction"},
		{"bad UTF-8", func(r *fix.Record) { r.Correction = "a\xffb" }, "correction"},
		{"newline and tab are fine", func(r *fix.Record) { r.Correction = "a\n\tb" }, ""},
		{"no callers", func(r *fix.Record) { r.Callers = nil }, "callers"},
		{"65 callers", func(r *fix.Record) { r.Callers = make([]fix.Caller, 65) }, "callers"},
		{"traversing caller path", func(r *fix.Record) { r.Callers[0].Path = "../x" }, "callers.path"},
		{"long caller path", func(r *fix.Record) { r.Callers[0].Path = strings.Repeat("a/", 300) + "b" }, "callers.path"},
		{"non-ASCII symbol", func(r *fix.Record) { r.Callers[0].Symbol = "Tötal" }, "callers.symbol"},
		{"empty symbol", func(r *fix.Record) { r.Callers[0].Symbol = "" }, "callers.symbol"},
		{"empty reliance is fine", func(r *fix.Record) { r.Callers[0].Reliance = "" }, ""},
		{"long reliance", func(r *fix.Record) { r.Callers[0].Reliance = strings.Repeat("x", 1025) }, "callers.reliance"},
		{"bad reproducer path", func(r *fix.Record) { r.Reproducer.Path = "/abs" }, "reproducer.path"},
		{"non-ASCII reproducer path", func(r *fix.Record) { r.Reproducer.Path = "src/cart/tötal_test.go" }, "reproducer.path"},
		{"escape in reproducer path", func(r *fix.Record) { r.Reproducer.Path = "src/cart/a\x1b[31m_test.go" }, "reproducer.path"},
		{"newline in reproducer path", func(r *fix.Record) { r.Reproducer.Path = "src/cart/a\nb_test.go" }, "reproducer.path"},
		{"bidi in reproducer path", func(r *fix.Record) { r.Reproducer.Path = "a\u202e_test.go" }, "reproducer.path"},
		{"bad reproducer name", func(r *fix.Record) { r.Reproducer.Name = "a\nb" }, "reproducer.name"},
		{"no oracle ID", func(r *fix.Record) { r.Oracle.CheckID = "" }, "oracle"},
		{"short revision", func(r *fix.Record) { r.Oracle.WorkflowRevision = "abc" }, "oracle.workflowRevision"},
		{"uppercase revision", func(r *fix.Record) { r.Oracle.WorkflowRevision = strings.ToUpper(rev40) }, "oracle.workflowRevision"},
		{"64-hex revision is fine", func(r *fix.Record) { r.Oracle.WorkflowRevision = hexOf("a") }, ""},
		{"bad manifest", func(r *fix.Record) { r.CaseManifest = "sha256:" + manifestSHA }, "case_manifest"},
		{"no deltas is a task", func(r *fix.Record) { r.Deltas = nil }, "deltas"},
		{"65 deltas", func(r *fix.Record) { r.Deltas = make([]fix.Delta, 65) }, "deltas"},
		{"empty case", func(r *fix.Record) { r.Deltas[0].Case = "" }, "deltas"},
		{"NUL in field", func(r *fix.Record) { r.Deltas[0].Field = "a\x00" }, "deltas"},
		{"long operation", func(r *fix.Record) { r.Deltas[0].Operation = strings.Repeat("o", 1025) }, "deltas"},
		{"null with text", func(r *fix.Record) { r.Deltas[0].Before = fix.Scalar{Kind: fix.KindNull, Text: "x"} }, "deltas.before"},
		{"bool maybe", func(r *fix.Record) { r.Deltas[0].After = fix.Scalar{Kind: fix.KindBool, Text: "maybe"} }, "deltas.after"},
		{"bool true", func(r *fix.Record) { r.Deltas[0].After = fix.Scalar{Kind: fix.KindBool, Text: "true"} }, ""},
		{"number 007", func(r *fix.Record) { r.Deltas[0].After = fix.Scalar{Kind: fix.KindNumber, Text: "007"} }, "deltas.after"},
		{"number 1e5", func(r *fix.Record) { r.Deltas[0].After = fix.Scalar{Kind: fix.KindNumber, Text: "1e5"} }, "deltas.after"},
		{"number -0.5", func(r *fix.Record) { r.Deltas[0].After = fix.Scalar{Kind: fix.KindNumber, Text: "-0.5"} }, ""},
		{"unknown scalar kind", func(r *fix.Record) { r.Deltas[0].After = fix.Scalar{Kind: "object"} }, "deltas.after"},
		{"long string scalar", func(r *fix.Record) {
			r.Deltas[0].After = fix.Scalar{Kind: fix.KindString, Text: strings.Repeat("x", 1025)}
		}, "deltas.after"},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			t.Parallel()
			r := goodRecord()
			tt.mod(&r)
			err := r.Validate()
			if tt.field == "" {
				if err != nil {
					t.Fatalf("Validate: %v", err)
				}
				return
			}
			var fe *fix.Error
			if !errors.Is(err, fix.ErrInvalid) || !errors.As(err, &fe) || fe.Field != tt.field {
				t.Fatalf("Validate = %v, want an invalid error on %s", err, tt.field)
			}
			if strings.Contains(err.Error(), "\x00") || strings.Contains(err.Error(), "xxxx") {
				t.Errorf("error echoes the value: %q", err)
			}
		})
	}
}

func TestDecode_StrictAndBounded(t *testing.T) { // SEC-1, INT-17
	t.Parallel()
	r := goodRecord()
	data, err := fix.Encode(&r)
	if err != nil {
		t.Fatal(err)
	}
	got, err := fix.Decode(data)
	if err != nil {
		t.Fatalf("Decode(Encode(r)): %v", err)
	}
	if diff := cmp.Diff(&r, got); diff != "" {
		t.Errorf("round trip (-want +got):\n%s", diff)
	}
	s := string(data)
	tests := map[string]string{
		"unknown member":   strings.Replace(s, `{"report"`, `{"extra":1,"report"`, 1),
		"duplicate member": strings.Replace(s, `{"report"`, `{"correction":"x","report"`, 1),
		"trailing data":    s + " {}",
		"not an object":    `[]`,
		"missing members":  `{"report":{"observed":"a","expected":"b"}}`,
		"wrong type":       strings.Replace(s, `"callers":[`, `"callers":[1,`, 1),
		"empty":            ``,
		"too large":        `{"correction":"` + strings.Repeat("x", fix.MaxRecordBytes) + `"}`,
	}
	for name, doc := range tests {
		if _, err := fix.Decode([]byte(doc)); !errors.Is(err, fix.ErrInvalid) {
			t.Errorf("%s: err = %v, want ErrInvalid", name, err)
		}
	}
	// The oracle object uses the contract GateRef keys, so the documented format is camelCase there (INT-17).
	for _, key := range []string{"producerId", "workflowId", "workflowRevision", "checkId"} {
		if !strings.Contains(s, `"`+key+`":`) {
			t.Errorf("the encoding has no oracle key %q: %s", key, s)
		}
	}
	snake := strings.NewReplacer(`"producerId"`, `"producer_id"`, `"workflowId"`, `"workflow_id"`,
		`"workflowRevision"`, `"workflow_revision"`, `"checkId"`, `"check_id"`).Replace(s)
	if _, err := fix.Decode([]byte(snake)); !errors.Is(err, fix.ErrInvalid) {
		t.Errorf("snake_case oracle keys: err = %v, want ErrInvalid (unknown member)", err)
	}
	// A value in a rejected document is never echoed.
	if _, err := fix.Decode([]byte(`{"secret-member-name":1}`)); err == nil || strings.Contains(err.Error(), "secret-member-name") {
		t.Errorf("error = %v, want no echo of the member", err)
	}
}

func TestRecord_CloneIsDeep(t *testing.T) { // INT-17
	t.Parallel()
	r := goodRecord()
	c := r.Clone()
	c.Callers[0].Path = "other"
	c.Deltas[0].Field = "other"
	if r.Callers[0].Path == "other" || r.Deltas[0].Field == "other" {
		t.Error("Clone shares slices with the original")
	}
}

func TestRevision_BindsEveryField(t *testing.T) { // INT-17
	t.Parallel()
	r := goodRecord()
	base := fix.Revision("github", "I_node", 1, "cls1", "scen1", &r)
	if len(base) != 64 {
		t.Fatalf("revision %q is not 64 hex", base)
	}
	if again := fix.Revision("github", "I_node", 1, "cls1", "scen1", &r); again != base {
		t.Error("revision is not deterministic")
	}
	others := map[string]string{
		"forge":          fix.Revision("gitlab", "I_node", 1, "cls1", "scen1", &r),
		"node":           fix.Revision("github", "I_other", 1, "cls1", "scen1", &r),
		"seq":            fix.Revision("github", "I_node", 2, "cls1", "scen1", &r),
		"classification": fix.Revision("github", "I_node", 1, "cls2", "scen1", &r),
		"scenario":       fix.Revision("github", "I_node", 1, "cls1", "scen2", &r),
	}
	mods := map[string]func(*fix.Record){
		"observed":     func(r *fix.Record) { r.Report.Observed += "." },
		"expected":     func(r *fix.Record) { r.Report.Expected += "." },
		"caller":       func(r *fix.Record) { r.Callers[0].Reliance += "." },
		"correction":   func(r *fix.Record) { r.Correction += "." },
		"reproducer":   func(r *fix.Record) { r.Reproducer.Name += "2" },
		"oracle":       func(r *fix.Record) { r.Oracle.WorkflowRevision = rev40b },
		"manifest":     func(r *fix.Record) { r.CaseManifest = hexOf("1") },
		"delta":        func(r *fix.Record) { r.Deltas[0].After.Text = "11" },
		"delta kind":   func(r *fix.Record) { r.Deltas[1].Before = fix.Scalar{Kind: fix.KindString} },
		"delta count":  func(r *fix.Record) { r.Deltas = r.Deltas[:1] },
		"delta order":  func(r *fix.Record) { r.Deltas[0], r.Deltas[1] = r.Deltas[1], r.Deltas[0] },
		"caller split": func(r *fix.Record) { r.Callers[0].Path, r.Callers[0].Symbol = r.Callers[0].Path+"T", "otal" },
	}
	for name, mod := range mods {
		c := r.Clone()
		mod(&c)
		others[name] = fix.Revision("github", "I_node", 1, "cls1", "scen1", &c)
	}
	seen := map[string]string{base: "base"}
	for name, rev := range others {
		if prev, dup := seen[rev]; dup {
			t.Errorf("%s has the same revision as %s", name, prev)
		}
		seen[rev] = name
	}
	golden(t, "digests.golden", "record seq1 "+base+"\nrecord seq2 "+others["seq"]+"\n")
}

func TestRecordValidate_AgreesWithRenderFixSpec(t *testing.T) { // INT-17, SEC-1
	t.Parallel()
	paths := []string{
		"src/cart/total_test.go", "a_test.go", "a/#b_test.go", "a/```_test.go", "a b/c_test.go", "src/cart/tötal_test.go",
		"src/cart/a\x1b[31m_test.go", "src/cart/a\nb_test.go", "a\u202e_test.go", "../x", "/abs", "", strings.Repeat("a/", 300) + "b",
		"a/" + strings.Repeat("b", 600),
	}
	sc := specplan.Scenario{ID: "x", Title: "T", Given: []string{"g"}, When: []string{"w"}, Then: []string{"t"}}
	for _, p := range paths {
		r := goodRecord()
		r.Reproducer.Path = p
		if r.Validate() != nil {
			continue
		}
		if _, err := specplan.RenderFixSpec(1, hexOf("a"), sc, p, r.Reproducer.Name); err != nil {
			t.Errorf("Validate accepts reproducer path %q but RenderFixSpec rejects it: %v", p, err)
		}
	}
}
