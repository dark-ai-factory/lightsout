// Copyright 2026 The Lightsout Authors
// SPDX-License-Identifier: Apache-2.0

package fix_test

import (
	"encoding/json"
	"errors"
	"fmt"
	"slices"
	"strings"
	"testing"

	"github.com/google/go-cmp/cmp"

	"github.com/elliott-davis/lightsout/internal/contract"
	"github.com/elliott-davis/lightsout/internal/fix"
	"github.com/elliott-davis/lightsout/internal/oracle"
)

const (
	srcPath   = "src/cart/total.go"
	testPath  = "src/cart/total_test.go"
	approvedA = "7efdcbfa3d95d4eca9354260c41e82aec077702b6e0b097f493fa68472e7f09d"
)

func approved(r fix.Record) fix.Approved {
	return fix.Approved{ID: approvedA, Repo: repoID, Issue: 12, Record: r}
}

func codesOf(t *testing.T, err error) []fix.Code {
	t.Helper()
	var re *fix.RefusalError
	if !errors.As(err, &re) {
		t.Fatalf("err = %v, want a *RefusalError", err)
	}
	var out []fix.Code
	for _, r := range re.Reasons {
		out = append(out, r.Code)
	}
	return out
}

func refusal(t *testing.T, err error, c fix.Code) fix.Refusal {
	t.Helper()
	var re *fix.RefusalError
	if !errors.As(err, &re) {
		t.Fatalf("err = %v, want a *RefusalError", err)
	}
	for _, r := range re.Reasons {
		if r.Code == c {
			return r
		}
	}
	t.Fatalf("no %s refusal in %v", c, err)
	return fix.Refusal{}
}

func TestAuthorize_AuthorizedRecordBecomesOracleAuthorization(t *testing.T) { // INT-17
	t.Parallel()
	pol := compile(t, tc{"", rootYAML})
	eff := resolve(t, pol, srcPath, testPath)
	rec := goodRecord()
	auth, err := fix.Authorize(eff, approved(rec))
	if err != nil {
		t.Fatalf("Authorize: %v", err)
	}
	want := oracle.FixAuthorization{
		ID: approvedA, Repo: repoID, Issue: 12, ContractRevision: eff.Revision,
		Oracle: rec.Oracle.Key(), OracleRevision: rev40, CaseManifest: manifestSHA,
		Deltas: []oracle.Delta{
			{Case: "c1", Boundary: "http-api", Record: "r1", Operation: "update", Field: "total", Before: json.Number("10.0"), After: json.Number("10.01")},
			{Case: "c2", Boundary: "db-write", Record: "r2", Operation: "update", Field: "tax", Before: nil, After: "x"},
		},
	}
	if diff := cmp.Diff(want, auth); diff != "" {
		t.Errorf("authorization (-want +got):\n%s", diff)
	}
	t.Run("bool scalars", func(t *testing.T) {
		t.Parallel()
		r := goodRecord()
		r.Deltas[0].Before = fix.Scalar{Kind: fix.KindBool, Text: "false"}
		r.Deltas[0].After = fix.Scalar{Kind: fix.KindBool, Text: "true"}
		a, err := fix.Authorize(eff, approved(r))
		if err != nil || a.Deltas[0].Before != false || a.Deltas[0].After != true {
			t.Errorf("Authorize = %+v, %v", a.Deltas, err)
		}
	})
}

func TestAuthorize_InvalidArgumentsAreNotRefusals(t *testing.T) { // SEC-1
	t.Parallel()
	pol := compile(t, tc{"", rootYAML})
	eff := resolve(t, pol, srcPath, testPath)
	badRecord := goodRecord()
	badRecord.Correction = ""
	tests := map[string]struct {
		eff *contract.Effective
		a   fix.Approved
	}{
		"nil eff":         {nil, approved(goodRecord())},
		"no revision":     {&contract.Effective{}, approved(goodRecord())},
		"empty ID":        {eff, fix.Approved{Repo: repoID, Issue: 12, Record: goodRecord()}},
		"short ID":        {eff, fix.Approved{ID: "abc", Repo: repoID, Issue: 12, Record: goodRecord()}},
		"no issue":        {eff, fix.Approved{ID: approvedA, Repo: repoID, Record: goodRecord()}},
		"no repo":         {eff, fix.Approved{ID: approvedA, Issue: 12, Record: goodRecord()}},
		"invalid record":  {eff, approved(badRecord)},
		"zero record":     {eff, approved(fix.Record{})},
		"uppercase ID":    {eff, fix.Approved{ID: strings.ToUpper(approvedA), Repo: repoID, Issue: 12, Record: goodRecord()}},
		"negative issue":  {eff, fix.Approved{ID: approvedA, Repo: repoID, Issue: -1, Record: goodRecord()}},
		"nil deltas task": {eff, func() fix.Approved { r := goodRecord(); r.Deltas = nil; return approved(r) }()},
	}
	for name, tt := range tests {
		_, err := fix.Authorize(tt.eff, tt.a)
		var re *fix.RefusalError
		if !errors.Is(err, fix.ErrInvalid) || errors.As(err, &re) {
			t.Errorf("%s: err = %v, want ErrInvalid and no refusal", name, err)
		}
	}
}

func TestAuthorize_Denials(t *testing.T) { // INT-17, INT-10, SEC-1
	t.Parallel()
	type tcase struct {
		name  string
		pol   []tc
		paths []string
		mod   func(*fix.Record)
		want  []fix.Code // sorted
	}
	tests := []tcase{
		{
			"switch required",
			[]tc{{"", rootYAML}, {"src", "fixes:\n  requireSwitch: true\n"}},
			[]string{srcPath, testPath},
			nil,
			[]fix.Code{fix.CodeSwitchRequired},
		},
		{
			"switch required in a sibling stack",
			[]tc{{"", rootYAML}, {"docs", "fixes:\n  requireSwitch: true\n"}},
			[]string{srcPath, testPath, "docs/a.md"},
			nil,
			[]fix.Code{fix.CodeSwitchRequired},
		},
		{"conflicting pins", []tc{
			{"src", rootYAML},
			{"docs", writableAll + oracleYAML(rev40b) + "fixes:\n  unflagged:\n" + classYAML("rounding", "http-api, db-write", "update", "total, tax")},
		}, []string{srcPath, testPath, "docs/a.md"}, nil, []fix.Code{fix.CodeConflict, fix.CodeOracleMismatch}},
		{
			"uncovered path",
			[]tc{{"src", writableAll + oracleYAML(rev40) + "fixes:\n  unflagged:\n" + classYAML("rounding", "http-api, db-write", "update", "total, tax")}},
			[]string{srcPath, testPath, "other/x.go"},
			nil,
			[]fix.Code{fix.CodeNoFixClass},
		},
		{
			"silent topmost contract",
			[]tc{{"", writableAll + oracleYAML(rev40)}},
			[]string{srcPath, testPath},
			nil,
			[]fix.Code{fix.CodeNoFixClass},
		},
		{"protected path", []tc{{"", rootYAML}}, []string{srcPath, testPath, ".factory.yaml"}, nil, []fix.Code{fix.CodeProtectedPath}},
		{"reproducer not in the resolved paths", []tc{{"", rootYAML}}, []string{srcPath}, nil, []fix.Code{fix.CodeReproducerPath}},
		{
			"oracle revision",
			[]tc{{"", rootYAML}},
			[]string{srcPath, testPath},
			func(r *fix.Record) { r.Oracle.WorkflowRevision = rev40b },
			[]fix.Code{fix.CodeOracleMismatch},
		},
		{
			"case manifest",
			[]tc{{"", rootYAML}},
			[]string{srcPath, testPath},
			func(r *fix.Record) { r.CaseManifest = hexOf("1") },
			[]fix.Code{fix.CodeOracleMismatch},
		},
		{
			"oracle check",
			[]tc{{"", rootYAML}},
			[]string{srcPath, testPath},
			func(r *fix.Record) { r.Oracle.CheckID = "other" },
			[]fix.Code{fix.CodeOracleMismatch},
		},
		{
			"boundary outside the class",
			[]tc{{"", rootYAML}},
			[]string{srcPath, testPath},
			func(r *fix.Record) { r.Deltas[0].Boundary = "event-bus" },
			[]fix.Code{fix.CodeOutsideClass},
		},
		{
			"operation outside the class",
			[]tc{{"", rootYAML}},
			[]string{srcPath, testPath},
			func(r *fix.Record) { r.Deltas[0].Operation = "delete" },
			[]fix.Code{fix.CodeOutsideClass},
		},
		{
			"field outside the class",
			[]tc{{"", rootYAML}},
			[]string{srcPath, testPath},
			func(r *fix.Record) { r.Deltas[0].Field = "discount" },
			[]fix.Code{fix.CodeOutsideClass},
		},
		{
			"case differs in bytes",
			[]tc{{"", rootYAML}},
			[]string{srcPath, testPath},
			func(r *fix.Record) { r.Deltas[0].Field = "Total" },
			[]fix.Code{fix.CodeOutsideClass},
		},
		{
			"the parts of one delta come from different classes",
			[]tc{{"", writableAll + oracleYAML(rev40) + "fixes:\n  unflagged:\n" +
				classYAML("a", "http-api", "update", "total") + classYAML("b", "db-write", "delete", "tax")}},
			[]string{srcPath, testPath},
			func(r *fix.Record) { r.Deltas = r.Deltas[:1]; r.Deltas[0].Field = "tax" },
			[]fix.Code{fix.CodeOutsideClass},
		},
		{
			"child level excludes what the root allows",
			[]tc{{"", rootYAML}, {"src", "fixes:\n  unflagged:\n" + classYAML("narrow", "http-api", "update", "total")}},
			[]string{srcPath, testPath},
			nil,
			[]fix.Code{fix.CodeOutsideClass},
		},
		{
			"every denial at once",
			[]tc{{"", rootYAML}, {"src", "fixes:\n  requireSwitch: true\n"}},
			[]string{srcPath, ".factory.yaml"},
			func(r *fix.Record) { r.Oracle.WorkflowRevision = rev40b; r.Deltas[0].Boundary = "event-bus" },
			[]fix.Code{fix.CodeOracleMismatch, fix.CodeOutsideClass, fix.CodeProtectedPath, fix.CodeReproducerPath, fix.CodeSwitchRequired},
		},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			t.Parallel()
			pol := compile(t, tt.pol...)
			eff := resolve(t, pol, tt.paths...)
			rec := goodRecord()
			if tt.mod != nil {
				tt.mod(&rec)
			}
			auth, err := fix.Authorize(eff, approved(rec))
			if len(tt.want) == 0 {
				t.Fatal("test bug: no expected codes")
			}
			got := codesOf(t, err)
			slices.Sort(tt.want)
			if diff := cmp.Diff(tt.want, got); diff != "" {
				t.Errorf("codes (-want +got):\n%s\nerr: %v", diff, err)
			}
			if diff := cmp.Diff(oracle.FixAuthorization{}, auth); diff != "" {
				t.Errorf("a refusal returned an authorization:\n%s", diff)
			}
			if !errors.Is(err, fix.ErrNotAuthorized) {
				t.Errorf("err = %v does not match ErrNotAuthorized", err)
			}
		})
	}
}

func TestAuthorize_CrossStackSilentStackDenied(t *testing.T) { // INT-17, CON-12
	t.Parallel()
	// Two topmost contracts: a opens a class, b is silent. A change that touches both is not authorized by a alone.
	pol := compile(t,
		tc{"a", writableAll + oracleYAML(rev40) + "fixes:\n  unflagged:\n" + classYAML("rounding", "http-api, db-write", "update", "total, tax")},
		tc{"b", writableAll + oracleYAML(rev40)},
	)
	rec := goodRecord()
	rec.Reproducer.Path = "a/x_test.go"
	eff := resolve(t, pol, "a/x.go", "a/x_test.go", "b/y.go")
	_, err := fix.Authorize(eff, approved(rec))
	r := refusal(t, err, fix.CodeNoFixClass)
	if !slices.Equal(r.Paths, []string{"b/y.go"}) || r.Total != 1 {
		t.Errorf("no-fix-class paths = %v (%d), want only b/y.go", r.Paths, r.Total)
	}
	if got := codesOf(t, err); len(got) != 1 {
		t.Errorf("codes = %v, want only no-fix-class", got)
	}
	if eff = resolve(t, pol, "a/x.go", "a/x_test.go"); eff != nil {
		if _, err := fix.Authorize(eff, approved(rec)); err != nil {
			t.Errorf("a alone: %v", err)
		}
	}
}

func TestAuthorize_ReproducerPathMustBeWritable(t *testing.T) { // INT-17, SEC-10
	t.Parallel()
	pol := compile(t, tc{"", "paths:\n  writable: ['src/**']\n  readOnly: ['src/cart/*_test.go']\n" + oracleYAML(rev40) +
		"fixes:\n  unflagged:\n" + classYAML("rounding", "http-api, db-write", "update", "total, tax")})
	eff := resolve(t, pol, srcPath, testPath)
	if eff.Paths[1].Access == contract.AccessWritable {
		t.Fatalf("test bug: %+v is writable", eff.Paths[1])
	}
	_, err := fix.Authorize(eff, approved(goodRecord()))
	if r := refusal(t, err, fix.CodeReproducerPath); !slices.Equal(r.Paths, []string{testPath}) {
		t.Errorf("reproducer-path paths = %v", r.Paths)
	}
	// A reproducer outside every writable path is refused too.
	rec := goodRecord()
	rec.Reproducer.Path = "docs/total_test.go"
	eff = resolve(t, pol, srcPath, rec.Reproducer.Path)
	if _, err := fix.Authorize(eff, approved(rec)); !slices.Contains(codesOf(t, err), fix.CodeReproducerPath) {
		t.Errorf("err = %v, want reproducer-path", err)
	}
}

func TestAuthorize_RefusalListsAreBoundedAndEscapedByTheCaller(t *testing.T) { // SEC-1
	t.Parallel()
	pol := compile(t, tc{"", rootYAML})
	paths := []string{testPath}
	for i := range 30 {
		paths = append(paths, fmt.Sprintf(".factory.yaml/p%02d", i))
	}
	paths = append(paths, ".factory.yaml")
	eff := resolve(t, pol, paths...)
	_, err := fix.Authorize(eff, approved(goodRecord()))
	r := refusal(t, err, fix.CodeProtectedPath)
	if len(r.Paths) != 20 || r.Total < 20 || !slices.IsSorted(r.Paths) {
		t.Errorf("paths = %d of %d, sorted %v, want 20 sorted", len(r.Paths), r.Total, slices.IsSorted(r.Paths))
	}
	hostile := "src/\u202e##[error]x\nevil.go"
	rec := goodRecord()
	rec.Reproducer.Path = hostile
	eff = resolve(t, pol, srcPath, hostile)
	_, err = fix.Authorize(eff, approved(rec))
	if err == nil {
		return // writable: nothing to check
	}
	if strings.ContainsAny(err.Error(), "\n\u202e#") || strings.Contains(err.Error(), "evil") {
		t.Errorf("Error() carries untrusted text: %q", err)
	}
}

func TestAuthorize_DoesNotMutateEffective(t *testing.T) { // CON-3
	t.Parallel()
	pol := compile(t, tc{"", rootYAML}, tc{"src", "fixes:\n  requireSwitch: true\n"})
	eff := resolve(t, pol, srcPath, testPath)
	want := resolve(t, pol, srcPath, testPath)
	if _, err := fix.Authorize(eff, approved(goodRecord())); err == nil {
		t.Fatal("want a refusal")
	}
	if diff := cmp.Diff(want, eff); diff != "" {
		t.Errorf("Authorize changed the effective contract (-want +got):\n%s", diff)
	}
}

func TestAuthorize_ReDerivedEveryTime(t *testing.T) { // SEC-10, NFR-5
	t.Parallel()
	// The same record is authorized under one policy and refused under the next: nothing is cached.
	open := compile(t, tc{"", rootYAML})
	closed := compile(t, tc{"", rootYAML}, tc{"src", "fixes:\n  requireSwitch: true\n"})
	a := approved(goodRecord())
	if _, err := fix.Authorize(resolve(t, open, srcPath, testPath), a); err != nil {
		t.Fatalf("open: %v", err)
	}
	_, err := fix.Authorize(resolve(t, closed, srcPath, testPath), a)
	if !slices.Contains(codesOf(t, err), fix.CodeSwitchRequired) {
		t.Errorf("closed policy: err = %v, want switch-required", err)
	}
}

func TestAuthorizeMatched_NamesTheAdmittingClassAtEveryLevel(t *testing.T) { // INT-17
	t.Parallel()
	child := "fixes:\n  unflagged:\n" + classYAML("total-only", "http-api", "update", "total") +
		classYAML("tax-only", "db-write", "update", "tax")
	pol := compile(t, tc{"", rootYAML}, tc{"src", child})
	eff := resolve(t, pol, srcPath, testPath)
	got, err := fix.AuthorizeMatched(eff, approved(goodRecord()))
	if err != nil {
		t.Fatalf("AuthorizeMatched: %v", err)
	}
	want := []fix.ClassMatch{
		{Source: ".factory.yaml", Class: "rounding"},
		{Source: "src/.factory.yaml", Class: "tax-only"},
		{Source: "src/.factory.yaml", Class: "total-only"},
	}
	if diff := cmp.Diff(want, got.Matches); diff != "" {
		t.Errorf("matches (-want +got):\n%s", diff)
	}
	plain, err := fix.Authorize(eff, approved(goodRecord()))
	if err != nil || cmp.Diff(got.Oracle, plain) != "" {
		t.Errorf("Authorize = %+v, %v, want the oracle part of AuthorizeMatched", plain, err)
	}
}

func TestAuthorize_EmptyClassListsAreNoFixClass(t *testing.T) { // INT-17, SEC-11
	t.Parallel()
	tests := []struct {
		name string
		pol  []tc
	}{
		{"an owner with an empty list", []tc{{"", writableAll + oracleYAML(rev40) + "fixes:\n  unflagged: []\n"}}},
		{"a child with an empty list under classes", []tc{{"", rootYAML}, {"src", "fixes:\n  unflagged: []\n"}}},
		{"a silent owner", []tc{{"", writableAll + oracleYAML(rev40)}}},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			t.Parallel()
			eff := resolve(t, compile(t, tt.pol...), srcPath, testPath)
			_, err := fix.Authorize(eff, approved(goodRecord()))
			if codes := codesOf(t, err); !slices.Contains(codes, fix.CodeNoFixClass) || slices.Contains(codes, fix.CodeOutsideClass) {
				t.Errorf("codes = %v, want no-fix-class and no outside-class", codes)
			}
			for i := range eff.Stacks {
				if fix.StackOpen(&eff.Stacks[i]) {
					t.Errorf("StackOpen(stack %d) = true", i)
				}
			}
		})
	}
}

func TestStackOpen(t *testing.T) { // INT-17, SEC-11
	t.Parallel()
	cl := []contract.FixClass{{Name: "a"}}
	pinA := []contract.OracleObligation{{Sources: []string{"a"}}}
	pinB := []contract.OracleObligation{{Sources: []string{"b"}}}
	tests := []struct {
		name string
		sp   *contract.StackPolicy
		want bool
	}{
		{"nil", nil, false},
		{"uncovered", &contract.StackPolicy{}, false},
		{"no levels", &contract.StackPolicy{Stack: []string{"a"}}, false},
		{"a level of the topmost contract", &contract.StackPolicy{Stack: []string{"a"}, FixLevels: []contract.FixLevel{{Source: "a", Classes: cl}}, Oracles: pinA}, true},
		{"the first level is not the topmost", &contract.StackPolicy{Stack: []string{"a", "b"}, FixLevels: []contract.FixLevel{{Source: "b", Classes: cl}}, Oracles: pinB}, false},
		{"an empty level", &contract.StackPolicy{Stack: []string{"a", "b"}, FixLevels: []contract.FixLevel{{Source: "a", Classes: cl}, {Source: "b"}}, Oracles: pinA}, false},
		{"two levels", &contract.StackPolicy{Stack: []string{"a", "b"}, FixLevels: []contract.FixLevel{{Source: "a", Classes: cl}, {Source: "b", Classes: cl}}, Oracles: pinA}, true},
		{"the topmost contract pins no oracle", &contract.StackPolicy{Stack: []string{"a"}, FixLevels: []contract.FixLevel{{Source: "a", Classes: cl}}}, false},
		{"only a child pins an oracle", &contract.StackPolicy{Stack: []string{"a", "b"}, FixLevels: []contract.FixLevel{{Source: "a", Classes: cl}, {Source: "b", Classes: cl}}, Oracles: pinB}, false},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			t.Parallel()
			if got := fix.StackOpen(tt.sp); got != tt.want {
				t.Errorf("StackOpen = %v, want %v", got, tt.want)
			}
		})
	}
}

func oracle2YAML() string {
	return "gates:\n  darkMergeOracle:\n    producerId: github-app:1\n    workflowId: 7\n    workflowRevision: " + rev40 +
		"\n    checkId: o2\n    observables: [responses, reads, writes, events, queued-jobs]\n" +
		"    caseManifest: {path: oracle/cases.yaml, sha256: " + manifestSHA + "}\n"
}

func TestAuthorize_ChildOracleCannotReuseRootClasses(t *testing.T) { // CON-12, INT-17, SEC-11
	t.Parallel()
	o2Record := func() fix.Record {
		rec := goodRecord()
		rec.Oracle.CheckID = "o2"
		return rec
	}
	narrow := "fixes:\n  unflagged:\n" + classYAML("total-only", "http-api", "update", "total")
	tests := []struct {
		name      string
		contracts []tc
		rec       fix.Record
		paths     []string
		want      []fix.Code
	}{
		{"a child oracle reuses the root's classes", []tc{{"", rootYAML}, {"src", oracle2YAML()}}, o2Record(), []string{srcPath, testPath}, []fix.Code{fix.CodeOracleMismatch}},
		{"the same child, a record on the root oracle", []tc{{"", rootYAML}, {"src", oracle2YAML()}}, goodRecord(), []string{srcPath, testPath}, nil},
		{"a child oracle and a narrowed class", []tc{{"", rootYAML}, {"src", oracle2YAML() + narrow}}, o2Record(), []string{srcPath, testPath}, []fix.Code{fix.CodeOracleMismatch}},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			t.Parallel()
			eff := resolve(t, compile(t, tt.contracts...), tt.paths...)
			rec := tt.rec
			if len(tt.want) == 0 && len(rec.Deltas) > 0 && rec.Oracle.CheckID == "o" {
				rec.Deltas = rec.Deltas[:1] // a narrowed class admits the total only; harmless for the unnarrowed case
			}
			_, err := fix.Authorize(eff, approved(rec))
			if len(tt.want) == 0 {
				if err != nil {
					t.Fatalf("Authorize: %v", err)
				}
				return
			}
			codes := codesOf(t, err)
			if !slices.Contains(codes, tt.want[0]) {
				t.Fatalf("codes = %v, want %v", codes, tt.want)
			}
			r := refusal(t, err, fix.CodeOracleMismatch)
			if !slices.Contains(r.Sources, ".factory.yaml") {
				t.Errorf("sources = %v, want the topmost contract", r.Sources)
			}
		})
	}
}

func TestAuthorize_CrossStackOraclesDiffer(t *testing.T) { // CON-12, INT-17, SEC-11
	t.Parallel()
	classes := "fixes:\n  unflagged:\n" + classYAML("rounding", "http-api, db-write", "update", "total, tax")
	pol := compile(t,
		tc{"a", writableAll + oracleYAML(rev40) + classes},
		tc{"b", writableAll + oracle2YAML() + classes},
	)
	eff := resolve(t, pol, "a/x.go", "b/y.go", "a/x_test.go")
	if len(eff.Stacks) < 2 {
		t.Fatalf("%d stacks, want 2", len(eff.Stacks))
	}
	for _, check := range []string{"o", "o2"} {
		rec := goodRecord()
		rec.Oracle.CheckID = check
		rec.Reproducer.Path = "a/x_test.go"
		_, err := fix.Authorize(eff, approved(rec))
		if codes := codesOf(t, err); !slices.Contains(codes, fix.CodeOracleMismatch) {
			t.Errorf("oracle %s: codes = %v, want oracle-mismatch", check, codes)
		}
	}
}

func TestAuthorize_TopmostContractPinsNoOracle(t *testing.T) { // CON-12, INT-17, SEC-11
	t.Parallel()
	classes := "fixes:\n  unflagged:\n" + classYAML("rounding", "http-api, db-write", "update", "total, tax")
	// The root opens classes without an oracle; the child pins one, which does not open anything.
	pol := compile(t, tc{"", writableAll + classes}, tc{"src", oracleYAML(rev40)})
	eff := resolve(t, pol, srcPath, testPath)
	_, err := fix.Authorize(eff, approved(goodRecord()))
	if codes := codesOf(t, err); !slices.Contains(codes, fix.CodeNoFixClass) {
		t.Errorf("codes = %v, want no-fix-class", codes)
	}
}

func TestAuthorize_FirstLevelMustBeTheTopmostContract(t *testing.T) { // INT-17, SEC-11
	t.Parallel()
	// A hand-built stack in which a child declares classes under a silent topmost contract. The compiler never
	// produces it; Authorize must still refuse, whatever the classes admit.
	eff := resolve(t, compile(t, tc{"", rootYAML}, tc{"src", "paths:\n  writable: ['**']\n"}), srcPath, testPath)
	for i := range eff.Stacks {
		sp := &eff.Stacks[i]
		if len(sp.Stack) < 2 || len(sp.FixLevels) != 1 {
			t.Fatalf("stack %v has %d levels, want a two-contract stack with one level", sp.Stack, len(sp.FixLevels))
		}
		sp.FixLevels[0].Source = sp.Stack[1]
	}
	_, err := fix.Authorize(eff, approved(goodRecord()))
	if codes := codesOf(t, err); !slices.Contains(codes, fix.CodeNoFixClass) {
		t.Errorf("codes = %v, want no-fix-class", codes)
	}
}

func TestAuthorize_StackIndexOutOfRangeFailsClosed(t *testing.T) { // INT-17, SEC-11
	t.Parallel()
	for _, idx := range []int{-1, 1, 99} {
		eff := resolve(t, compile(t, tc{"", rootYAML}), srcPath, testPath)
		eff.Paths[0].StackIndex = idx
		_, err := fix.Authorize(eff, approved(goodRecord()))
		r := refusal(t, err, fix.CodeNoFixClass)
		if !slices.Contains(r.Paths, eff.Paths[0].Path) {
			t.Errorf("stack index %d: the refusal lists %v, want %s", idx, r.Paths, eff.Paths[0].Path)
		}
	}
}

func TestAuthorize_RefusalSourcesAreBounded(t *testing.T) { // SEC-1, INT-17
	t.Parallel()
	eff := resolve(t, compile(t, tc{"", rootYAML}), srcPath, testPath)
	var srcs []string
	for i := range 100 {
		srcs = append(srcs, fmt.Sprintf("d%03d/.factory.yaml", i))
	}
	eff.Conflicts = []contract.Conflict{{Stage: "verify", Sources: srcs}}
	_, err := fix.Authorize(eff, approved(goodRecord()))
	r := refusal(t, err, fix.CodeConflict)
	if len(r.Sources) != 20 || r.SourcesTotal != 100 {
		t.Errorf("sources = %d of %d, want 20 of 100", len(r.Sources), r.SourcesTotal)
	}
}
