// Copyright 2026 The Lightsout Authors
// SPDX-License-Identifier: Apache-2.0

package nonswitch

import (
	"slices"
	"strconv"
	"strings"
	"testing"

	"github.com/elliott-davis/lightsout/internal/contract"
	"github.com/elliott-davis/lightsout/internal/gate"
	"github.com/elliott-davis/lightsout/internal/oracle"
)

func TestEvaluate_DeclarationNeedsCorroboratingFinding(t *testing.T) { // PIP-9
	t.Parallel()
	for name, mod := range map[string]func(e *env){
		"full coverage": func(*env) {},
		"coverage gap":  func(e *env) { e.gap(contract.ObservableQueuedJobs) },
	} {
		t.Run(name, func(t *testing.T) {
			t.Parallel()
			e := newEnv(t)
			mod(e)
			e.in.Detection.Findings = nil
			d := e.eval()
			wantDisp(t, d, Replan)
			o := wantOb(t, d, IDUndeclared, Replan, ReasonDeclarationUnsupported)
			if o.Action != ActionDeclareOrReplan {
				t.Errorf("action = %s", o.Action)
			}
			if name == "coverage gap" && !d.Uncovered {
				t.Error("the gap must stay disclosed")
			}
		})
	}
	t.Run("a matching finding passes", func(t *testing.T) {
		t.Parallel()
		wantDisp(t, newEnv(t).eval(), Pass)
	})
	t.Run("only an other-category finding is a mismatch, not support", func(t *testing.T) {
		t.Parallel()
		e := newEnv(t)
		e.in.Detection.Findings = []Finding{{Path: srcPath, Category: CategoryData}}
		wantOb(t, e.eval(), IDUndeclared, Blocked, ReasonCategoryMismatch)
	})
}

func TestEvaluate_GateConsistency(t *testing.T) { // PIP-9
	t.Parallel()
	tests := map[string]func(e *env){
		"pass with a blocked mandatory obligation": func(e *env) { e.in.Gate.Obligations[0].Disposition = gate.Blocked },
		"pass with no mandatory obligation":        func(e *env) { e.in.Gate.Obligations[0].Mandatory = false },
		"pass with empty run ID":                   func(e *env) { e.in.Gate.Obligations[0].RunID = "" },
		"pass with empty job ID":                   func(e *env) { e.in.Gate.Obligations[0].JobID = "" },
		"eff mandatory gate missing": func(e *env) {
			e.eff.VerifyGates = append(e.eff.VerifyGates, contract.Obligation{
				Gate: contract.Gate{GateRef: contract.GateRef{CheckID: "other"}, Mandatory: true},
			})
		},
		"unknown disposition":               func(e *env) { e.in.Gate.Disposition = "weird" },
		"no mandatory gate in the contract": func(e *env) { e.eff.VerifyGates = nil },
		"foreign mandatory obligation": func(e *env) {
			e.in.Gate.Obligations = append(e.in.Gate.Obligations, gate.ObligationResult{
				Gate: contract.GateRef{CheckID: "foreign"}, Mandatory: true, Disposition: gate.Pass, RunID: "1", JobID: "2",
			})
		},
	}
	for name, mod := range tests {
		t.Run(name, func(t *testing.T) {
			t.Parallel()
			e := newEnv(t)
			mod(e)
			wantInvalid(t, e.eval())
		})
	}
}

func TestEvaluate_AuthorizedFixDeltaBlocks(t *testing.T) { // PIP-9
	t.Parallel()
	e := newEnv(t)
	e.in.Kind, e.in.AuthorizationID = oracle.KindFix, "auth-1"
	e.in.Oracle.Kind, e.in.Oracle.AuthorizationID = oracle.KindFix, "auth-1"
	e.in.Oracle.Oracles[0].Differences = 3
	d := e.eval()
	wantDisp(t, d, Blocked)
	wantOb(t, d, IDSideEffects, Blocked, ReasonErrantSideEffect)
}

func TestEvaluate_OracleVerdictMustBeExplained(t *testing.T) { // PIP-9
	t.Parallel()
	blockedResult := oracle.Result{Gate: oracleRef, ManifestSHA256: manifestSum, Disposition: oracle.Blocked, Reason: oracle.ReasonReportMissing}
	tests := map[string]func(e *env){
		"blocked, no reasons, passing results": func(e *env) { e.in.Oracle.Disposition = oracle.Blocked },
		"pending, no reasons, passing results": func(e *env) { e.in.Oracle.Disposition = oracle.Pending },
		"pass with a blocked result":           func(e *env) { e.in.Oracle.Oracles = []oracle.Result{blockedResult} },
		"pass with oracle-incomplete": func(e *env) {
			e.in.Oracle.Reasons = []oracle.Reason{oracle.ReasonOracleIncomplete}
		},
	}
	for name, mod := range tests {
		t.Run(name, func(t *testing.T) {
			t.Parallel()
			e := newEnv(t)
			mod(e)
			wantInvalid(t, e.eval())
		})
	}
}

func TestRecord_ContractTrainIsRecorded(t *testing.T) { // PIP-9
	t.Parallel()
	var digests []string
	for _, train := range []string{"train-2", "train-3"} {
		e := contractEnv(t)
		e.in.Expand = expandEvidence(t)
		e.in.ContractTrain = train
		d := e.eval()
		wantDisp(t, d, Pass)
		if d.Record.ContractTrain != train {
			t.Errorf("ContractTrain = %q, want %q", d.Record.ContractTrain, train)
		}
		digests = append(digests, d.Record.Digest())
	}
	if digests[0] == digests[1] {
		t.Error("the contract train must change the record digest")
	}
}

func TestEvaluate_AttesterIsBounded(t *testing.T) { // SEC-10
	t.Parallel()
	tests := map[string]string{
		"too long":         strings.Repeat("a", 257),
		"newline":          "rev\niewer",
		"bidi override":    "reviewer\u202e",
		"empty":            "",
		"zero-width space": "rev\u200biewer",
	}
	for name, attester := range tests {
		t.Run(name, func(t *testing.T) {
			t.Parallel()
			e := newEnv(t)
			e.in.Isolation.Attester = attester
			wantInvalid(t, e.eval())
		})
	}
}

func TestEvaluate_FindingsAreBounded(t *testing.T) { // PIP-9
	t.Parallel()
	findings := func(n int) []Finding {
		out := make([]Finding, n)
		for i := range out {
			out[i] = Finding{Path: "db/migrations/" + strconv.Itoa(i) + ".sql", Category: CategorySchema}
		}
		return out
	}
	e := newEnv(t)
	e.in.Detection.Findings = findings(maxFindings + 1)
	wantInvalid(t, e.eval())
	e = newEnv(t)
	e.in.Detection.Findings = findings(maxFindings)
	d := e.eval()
	if slices.Equal(d.Reasons, []Reason{ReasonInvalidInput}) {
		t.Fatalf("exactly maxFindings valid findings must not be invalid: %+v", d.Reasons)
	}
}
