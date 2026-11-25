// Copyright 2026 The Lightsout Authors
// SPDX-License-Identifier: Apache-2.0

package intake_test

import (
	"encoding/json"

	"github.com/elliott-davis/lightsout/internal/contract"
	"github.com/elliott-davis/lightsout/internal/fix"
	"github.com/elliott-davis/lightsout/internal/forge"
	"github.com/elliott-davis/lightsout/internal/intake"
	"github.com/elliott-davis/lightsout/internal/specplan"
)

const (
	fixOracleRev      = "a4ac7e7ccc7544f12d78ba75fd84289a903511f3"
	fixManifestSHA    = "5f1c0e3a9b7d2c4e6a8b0d1f3e5a7c9b1d3f5e7a9c0b2d4f6e8a1c3e5b7d9f02"
	fixReproducerPath = "svc/src/a_test.go"
)

// fixOracleYAML pins the oracle of the rig's contracts.
const fixOracleYAML = "gates:\n  darkMergeOracle:\n    producerId: github-app:1\n    workflowId: 7\n    workflowRevision: " + fixOracleRev +
	"\n    checkId: o\n    observables: [responses, reads, writes, events, queued-jobs]\n" +
	"    caseManifest: {path: oracle/cases.yaml, sha256: " + fixManifestSHA + "}\n"

func goodFixRecord() fix.Record {
	return fix.Record{
		Report:       fix.Report{Observed: "the total is rounded down", Expected: "the total is rounded half up"},
		Callers:      []fix.Caller{{Path: "svc/src/cart.go", Symbol: "Total", Reliance: "the checkout page shows it"}},
		Correction:   "Round half up in Total.",
		Reproducer:   fix.Reproducer{Path: fixReproducerPath, Name: "TestTotalRoundsHalfUp"},
		Oracle:       contract.GateRef{ProducerID: "github-app:1", WorkflowID: "7", WorkflowRevision: fixOracleRev, CheckID: "o"},
		CaseManifest: fixManifestSHA,
		Deltas: []fix.Delta{{
			Case: "c1", Boundary: "http-api", Record: "r1", Operation: "update", Field: "total",
			Before: fix.Scalar{Kind: fix.KindNumber, Text: "10.0"}, After: fix.Scalar{Kind: fix.KindNumber, Text: "10.01"},
		}},
	}
}

func goodFixScenario() specplan.Scenario {
	return specplan.Scenario{
		ID: "rounds-half-up", Title: "The total rounds half up",
		Given: []string{"a cart whose total is 10.005"}, When: []string{"the shopper opens the cart"}, Then: []string{"the total shows 10.01"},
	}
}

// fixDraft answers the latest fix request of the issue with an authorized record and its scenario.
func (r *rig) fixDraft(i forge.Issue) intake.FixDraft {
	r.t.Helper()
	req, ok := r.sw.last(i.NodeID)
	if !ok || req.Kind != intake.ScenarioKindFix {
		r.t.Fatalf("no fix request: %+v", req)
	}
	rec, sc := goodFixRecord(), goodFixScenario()
	return intake.FixDraft{
		Key: req.Key, Repo: i.Repo, Number: i.Number, NodeID: i.NodeID, Scenario: &sc, Record: &rec,
	}
}

// ambiguousDraft answers the latest fix request with a question.
func (r *rig) ambiguousDraft(i forge.Issue, question string) intake.FixDraft {
	d := r.fixDraft(i)
	d.Scenario, d.Record, d.Ambiguous = nil, nil, question
	return d
}

// submitFix submits the draft and lets the factory see the result.
func (r *rig) submitFix(i forge.Issue, d intake.FixDraft) string {
	r.t.Helper()
	rev, err := r.svc.SubmitFix(r.t.Context(), d)
	if err != nil {
		r.t.Fatalf("SubmitFix: %v", err)
	}
	r.settleAll(i)
	return rev
}

// fixRecordingIssue is a fix whose classification is confirmed and for which QE is asked for a record.
func (r *rig) fixRecordingIssue() forge.Issue {
	r.t.Helper()
	i := r.typedIssue(intake.TypeFix)
	if got := r.stateOf(i); got != "fix-recording" {
		r.t.Fatalf("state = %s, want fix-recording", got)
	}
	return i
}

// fixRow is the part of an issue row that holds the fix.
type fixRow struct {
	Fix *struct {
		Round       int    `json:"round"`
		Requested   string `json:"requested"`
		AnsweredKey string `json:"answered_key"`
		Recorded    *struct {
			Seq              int              `json:"seq"`
			Revision         string           `json:"revision"`
			ScenarioRevision string           `json:"scenario_revision"`
			PolicyGeneration int              `json:"policy_generation"`
			ContractRevision string           `json:"contract_revision"`
			Matches          []fix.ClassMatch `json:"matches"`
			Record           json.RawMessage  `json:"record"`
		} `json:"recorded"`
	} `json:"fix"`
	FixReturn *struct {
		Code string `json:"code"`
		Text string `json:"text"`
	} `json:"fix_return"`
}

func (r *rig) fixOf(i forge.Issue) fixRow {
	r.t.Helper()
	row, _ := r.mustRow(i)
	var w fixRow
	if err := json.Unmarshal(row.Payload, &w); err != nil {
		r.t.Fatal(err)
	}
	return w
}
