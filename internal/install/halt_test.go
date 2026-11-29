// Copyright 2026 The Lightsout Authors
// SPDX-License-Identifier: Apache-2.0

package install_test

import (
	"strconv"
	"strings"
	"testing"

	"github.com/google/go-cmp/cmp"

	"github.com/elliott-davis/lightsout/internal/install"
)

func TestParse_HaltControlIssue(t *testing.T) { // SEC-6
	t.Parallel()
	withHalt := func(t *testing.T, block string) string {
		t.Helper()
		return replaceOnce(t, validYAML(t), "contractDefaults:", block+"\ncontractDefaults:")
	}
	t.Run("valid", func(t *testing.T) {
		t.Parallel()
		cfg := mustParse(t, withHalt(t, `halt: { controlIssue: { repo: "7", number: 5 } }`))
		got, ok := cfg.ControlIssue()
		if !ok {
			t.Fatal("ControlIssue ok = false, want true")
		}
		if diff := cmp.Diff(install.ControlIssue{Repo: "7", Number: 5}, got); diff != "" {
			t.Fatalf("ControlIssue (-want +got):\n%s", diff)
		}
	})
	t.Run("no halt block", func(t *testing.T) {
		t.Parallel()
		if _, ok := mustParse(t, validYAML(t)).ControlIssue(); ok {
			t.Fatal("ControlIssue ok = true with no halt block")
		}
	})
	for name, c := range map[string]struct {
		block string
		code  install.Code
		field string
	}{
		"halt without controlIssue": {`halt: {}`, install.CodeSchema, "/halt"},
		"empty repo":                {`halt: { controlIssue: { repo: "", number: 5 } }`, install.CodeSchema, "/halt/controlIssue/repo"},
		"non-printable repo":        {`halt: { controlIssue: { repo: "7\u0001", number: 5 } }`, install.CodeSchema, "/halt/controlIssue/repo"},
		"slug on github":            {`halt: { controlIssue: { repo: "org/repo", number: 5 } }`, install.CodeInvalid, "/halt/controlIssue/repo"},
		"non-numeric repo":          {`halt: { controlIssue: { repo: "abc", number: 5 } }`, install.CodeInvalid, "/halt/controlIssue/repo"},
		"zero number":               {`halt: { controlIssue: { repo: "7", number: 0 } }`, install.CodeSchema, "/halt/controlIssue/number"},
		"number over MaxInt32":      {`halt: { controlIssue: { repo: "7", number: 2147483648 } }`, install.CodeSchema, "/halt/controlIssue/number"},
	} {
		t.Run(name, func(t *testing.T) {
			t.Parallel()
			wantProblem(t, withHalt(t, c.block), c.code, c.field)
		})
	}
}

func TestParse_VerifyAdvisoryRepos(t *testing.T) { // RUN-1, SEC-2
	t.Parallel()
	withVerify := func(t *testing.T, block string) string {
		t.Helper()
		return replaceOnce(t, validYAML(t), "contractDefaults:", block+"\ncontractDefaults:")
	}
	t.Run("valid", func(t *testing.T) {
		t.Parallel()
		cfg := mustParse(t, withVerify(t, `verify: { advisoryRepos: ["7", "1467020095"] }`))
		got := cfg.AdvisoryRepos()
		if diff := cmp.Diff([]string{"7", "1467020095"}, got); diff != "" {
			t.Fatalf("AdvisoryRepos (-want +got):\n%s", diff)
		}
		got[0] = "mutated"
		if cfg.AdvisoryRepos()[0] != "7" {
			t.Fatal("AdvisoryRepos returned shared storage")
		}
	})
	t.Run("absent means empty", func(t *testing.T) {
		t.Parallel()
		if got := mustParse(t, validYAML(t)).AdvisoryRepos(); len(got) != 0 {
			t.Fatalf("AdvisoryRepos = %v, want empty", got)
		}
	})
	many := make([]string, 257)
	for i := range many {
		many[i] = `"` + strconv.Itoa(i+1) + `"`
	}
	for name, c := range map[string]struct {
		block string
		code  install.Code
		field string
	}{
		"duplicates":    {`verify: { advisoryRepos: ["7", "7"] }`, install.CodeSchema, "/verify/advisoryRepos"},
		"non-numeric":   {`verify: { advisoryRepos: ["org/repo"] }`, install.CodeSchema, "/verify/advisoryRepos/0"},
		"zero":          {`verify: { advisoryRepos: ["0"] }`, install.CodeSchema, "/verify/advisoryRepos/0"},
		"unknown field": {`verify: { advisoryRepos: ["7"], extra: 1 }`, install.CodeUnknownField, "/verify/extra"},
		"257 items":     {`verify: { advisoryRepos: [` + strings.Join(many, ",") + `] }`, install.CodeSchema, "/verify/advisoryRepos"},
	} {
		t.Run(name, func(t *testing.T) {
			t.Parallel()
			wantProblem(t, withVerify(t, c.block), c.code, c.field)
		})
	}
}
