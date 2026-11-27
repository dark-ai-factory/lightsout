// Copyright 2026 The Lightsout Authors
// SPDX-License-Identifier: Apache-2.0

package fix_test

import (
	"flag"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/google/go-cmp/cmp"

	"github.com/elliott-davis/lightsout/internal/contract"
	"github.com/elliott-davis/lightsout/internal/fix"
)

var update = flag.Bool("update", false, "rewrite the golden files")

func golden(t *testing.T, name, got string) {
	t.Helper()
	path := filepath.Join("testdata", name)
	if *update {
		if err := os.WriteFile(path, []byte(got), 0o600); err != nil {
			t.Fatal(err)
		}
	}
	want, err := os.ReadFile(path)
	if err != nil {
		t.Fatal(err)
	}
	if diff := cmp.Diff(string(want), got); diff != "" {
		t.Errorf("%s differs (-want +got); regenerate with -update:\n%s", name, diff)
	}
}

const (
	rev40       = "a4ac7e7ccc7544f12d78ba75fd84289a903511f3"
	rev40b      = "b4ac7e7ccc7544f12d78ba75fd84289a903511f3"
	manifestSHA = "5f1c0e3a9b7d2c4e6a8b0d1f3e5a7c9b1d3f5e7a9c0b2d4f6e8a1c3e5b7d9f02"
	head        = "apiVersion: factory/v1alpha1\nkind: Contract\n"
	repoID      = "acme/app"
)

// tc is a contract at a directory.
type tc struct{ dir, yaml string }

func oracleYAML(rev string) string {
	return "gates:\n  darkMergeOracle:\n    producerId: github-app:1\n    workflowId: 7\n    workflowRevision: " + rev +
		"\n    checkId: o\n    observables: [responses, reads, writes, events, queued-jobs]\n" +
		"    caseManifest: {path: oracle/cases.yaml, sha256: " + manifestSHA + "}\n"
}

func classYAML(name, boundaries, operations, fields string) string {
	return "    - name: " + name + "\n      boundaries: [" + boundaries + "]\n      operations: [" + operations + "]\n      fields: [" + fields + "]\n"
}

const writableAll = "paths:\n  writable: ['**']\n"

// rootYAML is a topmost contract with the oracle and one class: rounding fixes of the response total.
var rootYAML = writableAll + oracleYAML(rev40) +
	"fixes:\n  unflagged:\n" + classYAML("rounding", "http-api, db-write", "update", "total, tax")

func compile(t *testing.T, contracts ...tc) *contract.Policy {
	t.Helper()
	p, err := contract.NewParser()
	if err != nil {
		t.Fatal(err)
	}
	var cs []*contract.Contract
	for _, c := range contracts {
		parsed, perr := p.Parse(c.dir, []byte(head+c.yaml))
		if perr != nil {
			t.Fatalf("parse %q: %v", c.dir, perr)
		}
		cs = append(cs, parsed)
	}
	set, err := contract.NewSet(rev40, cs...)
	if err != nil {
		t.Fatal(err)
	}
	gate := contract.Gate{Name: "secret-scan", GateRef: contract.GateRef{
		ProducerID: "github-app:1", WorkflowID: "900", WorkflowRevision: rev40, CheckID: "secret-scan",
	}, Mandatory: true}
	pol, err := contract.Compile(set, contract.Baseline{
		Verify: []contract.Gate{gate}, Reviewers: []string{"pr-reviewer", "security-reviewer"},
		SecurityReviewer: "security-reviewer", PRReviewer: "pr-reviewer", KnownAgents: []string{"payments-specialist"},
	}, contract.Defaults{SwitchStaleDays: 45, SwitchAbandonedDays: 90, ReviewBudgetLines: 400, TrainCadenceMinutes: 1440})
	if err != nil {
		t.Fatalf("Compile: %v", err)
	}
	return pol
}

func resolve(t *testing.T, pol *contract.Policy, paths ...string) *contract.Effective {
	t.Helper()
	eff, err := pol.Resolve(paths)
	if err != nil {
		t.Fatal(err)
	}
	return eff
}

func goodRecord() fix.Record {
	return fix.Record{
		Report:     fix.Report{Observed: "the total is rounded down", Expected: "the total is rounded half up"},
		Callers:    []fix.Caller{{Path: "src/cart/total.go", Symbol: "Total", Reliance: "the checkout page shows it"}},
		Correction: "Round half up in Total.",
		Reproducer: fix.Reproducer{Path: "src/cart/total_test.go", Name: "TestTotalRoundsHalfUp"},
		Oracle: contract.GateRef{
			ProducerID: "github-app:1", WorkflowID: "7", WorkflowRevision: rev40, CheckID: "o",
		},
		CaseManifest: manifestSHA,
		Deltas: []fix.Delta{
			{
				Case: "c1", Boundary: "http-api", Record: "r1", Operation: "update", Field: "total",
				Before: fix.Scalar{Kind: fix.KindNumber, Text: "10.0"}, After: fix.Scalar{Kind: fix.KindNumber, Text: "10.01"},
			},
			{
				Case: "c2", Boundary: "db-write", Record: "r2", Operation: "update", Field: "tax",
				Before: fix.Scalar{Kind: fix.KindNull}, After: fix.Scalar{Kind: fix.KindString, Text: "x"},
			},
		},
	}
}

func hexOf(c string) string { return strings.Repeat(c, 64) }
