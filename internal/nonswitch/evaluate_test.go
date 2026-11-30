// Copyright 2026 The Lightsout Authors
// SPDX-License-Identifier: Apache-2.0

package nonswitch

import (
	"errors"
	"fmt"
	"slices"
	"strconv"
	"strings"
	"testing"
	"time"

	"github.com/google/go-cmp/cmp"
	"github.com/google/go-cmp/cmp/cmpopts"

	"github.com/elliott-davis/lightsout/internal/contract"
	"github.com/elliott-davis/lightsout/internal/gate"
	"github.com/elliott-davis/lightsout/internal/oracle"
)

func TestEvaluate_Pass(t *testing.T) { // PIP-9
	t.Parallel()
	d := newEnv(t).eval()
	wantDisp(t, d, Pass)
	if !d.Declared || d.Approval == nil || d.Record == nil || d.Uncovered {
		t.Fatalf("decision = %+v", d)
	}
	ids := []string{IDDeclaration, IDGates, IDIsolation, IDMigration, IDSideEffects, IDUndeclared}
	var got []string
	for _, o := range d.Obligations {
		got = append(got, o.ID)
	}
	if !slices.Equal(got, ids) {
		t.Errorf("obligations = %v, want %v", got, ids)
	}
}

func TestEvaluate_GatesMustPass(t *testing.T) { // PIP-9
	t.Parallel()
	for _, disp := range []gate.Disposition{gate.Pending, gate.Blocked, gate.Error} {
		e := newEnv(t)
		e.in.Gate.Disposition = disp
		d := e.eval()
		o, _ := find(d, IDGates)
		if o.Disposition == Pass || o.Reason != ReasonGatesNotPassed || o.Action != ActionRerunGates {
			t.Errorf("gate %s: obligation = %+v", disp, o)
		}
		if d.Disposition == Pass {
			t.Errorf("gate %s: decision passes", disp)
		}
		if d.Approval == nil || d.Record == nil {
			t.Errorf("gate %s: a declared change keeps its approval data and record", disp)
		}
	}
	e := newEnv(t)
	e.in.Gate.Disposition = gate.Pending
	wantOb(t, e.eval(), IDGates, Pending, ReasonGatesNotPassed)
}

func TestEvaluate_GateDecisionForOtherCandidateIsInvalid(t *testing.T) { // PIP-9, SEC-10
	t.Parallel()
	tests := map[string]func(e *env){
		"candidate": func(e *env) { e.in.Gate.CandidateSHA = baseSHA },
		"head":      func(e *env) { e.in.Gate.HeadSHA = candSHA },
		"pr":        func(e *env) { e.in.Gate.PR = 8 },
		"repo":      func(e *env) { e.in.Gate.Repo = "acme/other" },
		"policy":    func(e *env) { e.in.Gate.PolicyRevision = "pol-0" },
		"install":   func(e *env) { e.in.Gate.InstallRevision = "inst-0" },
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

func TestEvaluate_RecordsDeclaration(t *testing.T) { // PIP-9
	t.Parallel()
	e := newEnv(t)
	e.in.Detection = &Detection{CandidateSHA: candSHA, Complete: true, Findings: []Finding{{Path: srcPath, Category: CategorySchema}}}
	d := e.eval()
	wantDisp(t, d, Pass)
	r := d.Record
	if r == nil || d.Approval == nil {
		t.Fatalf("decision = %+v", d)
	}
	decl := e.in.Declaration
	want := &Record{
		Forge: "github", Repo: testRepo, Change: "change-7", PR: 7,
		HeadSHA: headSHA, BaselineSHA: baseSHA, CandidateSHA: candSHA, PolicyRevision: "pol-1", InstallRevision: "inst-1",
		Kind: oracle.KindTask, Issue: 12, ReleaseDefaults: defaults, CandidateConfig: cand,
		Declaration: *decl, DeclarationDigest: decl.Digest(), Generation: 1,
		Coverage:       CoverageOf(e.in.Oracle),
		ImpactRevision: d.Approval.ImpactRevision, RecoveryRevision: d.Approval.RecoveryRevision,
		ApprovalRevision: r.ApprovalRevision,
		Disposition:      Pass,
		Isolation:        &IsolationEvidence{HeadSHA: headSHA, DeclarationDigest: decl.Digest(), Attester: "reviewer-1", Isolated: true},
		Gates:            []GateResult{{Gate: gateRef, Disposition: Pass, RunID: "100", RunAttempt: "1", JobID: "200"}},
		Oracles: []OracleResult{{
			Gate: oracleRef, Disposition: Pass, ManifestSHA256: manifestSum, ReportSHA256: "r1", RunID: "101", RunAttempt: "1", JobID: "201",
		}},
		DetectionRan: true,
	}
	if diff := cmp.Diff(want, r); diff != "" {
		t.Errorf("Record mismatch (-want +got):\n%s", diff)
	}
	if r.ApprovalRevision == "" || len(r.ApprovalRevision) != 64 {
		t.Errorf("ApprovalRevision = %q", r.ApprovalRevision)
	}
	if !d.DetectionRan {
		t.Error("DetectionRan")
	}
}

func resultDiff(reason oracle.Reason) oracle.Result {
	return oracle.Result{Gate: oracleRef, ManifestSHA256: manifestSum, Disposition: oracle.Blocked, Reason: reason, RunID: "101", RunAttempt: "1", JobID: "201"}
}

func TestEvaluate_OracleDifferenceBlocks(t *testing.T) { // PIP-9
	t.Parallel()
	for _, reason := range []oracle.Reason{oracle.ReasonDifference, oracle.ReasonUnauthorizedDifference} {
		e := newEnv(t)
		e.in.Oracle.Oracles = []oracle.Result{resultDiff(reason)}
		e.in.Oracle.Disposition = oracle.Blocked
		d := e.eval()
		wantDisp(t, d, Blocked)
		o := wantOb(t, d, IDSideEffects, Blocked, ReasonErrantSideEffect)
		if o.Action != ActionRepairSideEffect || len(o.Evidence) != 1 {
			t.Errorf("obligation = %+v", o)
		}
		if d.Record == nil || d.Approval == nil {
			t.Error("a blocked declared change still has its approval data and record")
		}
	}
}

func TestEvaluate_DifferenceNotDowngradedWhenUncovered(t *testing.T) { // PIP-9
	t.Parallel()
	e := newEnv(t)
	e.gap(contract.ObservableQueuedJobs)
	e.in.Oracle.Oracles = []oracle.Result{resultDiff(oracle.ReasonDifference)}
	e.in.Oracle.Reasons = []oracle.Reason{oracle.ReasonOracleIncomplete, oracle.ReasonProtectedPath}
	d := e.eval()
	wantDisp(t, d, Blocked)
	wantOb(t, d, IDSideEffects, Blocked, ReasonErrantSideEffect)
	if !d.Uncovered {
		t.Error("Uncovered")
	}
}

func TestEvaluate_ProtectedPathBlocksWithoutOracles(t *testing.T) { // PIP-9
	t.Parallel()
	e := newEnv(t)
	e.in.Oracle.Oracles, e.eff.Oracles = nil, nil
	e.in.Oracle.Reasons = []oracle.Reason{oracle.ReasonOracleMissing, oracle.ReasonProtectedPath}
	e.in.Oracle.Disposition = oracle.Blocked
	d := e.eval()
	wantDisp(t, d, Blocked)
	wantOb(t, d, IDSideEffects, Blocked, ReasonProtectedPath)
	if !d.Uncovered || d.Record == nil || len(d.Record.Oracles) != 0 {
		t.Errorf("decision = %+v", d)
	}
}

func TestEvaluate_OracleChangeLevelInvalidInputIsError(t *testing.T) { // PIP-9
	t.Parallel()
	e := newEnv(t)
	e.in.Oracle.Oracles, e.eff.Oracles = nil, nil
	e.in.Oracle.Reasons = []oracle.Reason{oracle.ReasonInvalidInput}
	e.in.Oracle.Disposition = oracle.Error
	d := e.eval()
	wantDisp(t, d, Error)
	wantOb(t, d, IDSideEffects, Error, ReasonInvalidInput)
}

func TestEvaluate_OracleEvidenceKeepsDisposition(t *testing.T) { // PIP-9
	t.Parallel()
	for _, disp := range []oracle.Disposition{oracle.Pending, oracle.Blocked, oracle.Error} {
		e := newEnv(t)
		e.in.Oracle.Oracles = []oracle.Result{{Gate: oracleRef, ManifestSHA256: manifestSum, Disposition: disp, Reason: oracle.ReasonReportMissing}}
		e.in.Oracle.Disposition = disp
		d := e.eval()
		wantOb(t, d, IDSideEffects, fromGate(disp), ReasonOracleEvidence)
	}
}

func TestEvaluate_NilOracleIsInvalid(t *testing.T) { // PIP-9
	t.Parallel()
	e := newEnv(t)
	e.in.Oracle = nil
	wantInvalid(t, e.eval())
	e = newEnv(t)
	e.undeclare()
	e.in.Oracle = nil
	wantInvalid(t, e.eval())
}

func TestEvaluate_FixDecisionForTaskIsInvalid(t *testing.T) { // PIP-9, INT-10
	t.Parallel()
	tests := map[string]func(e *env){
		"kind":             func(e *env) { e.in.Oracle.Kind = oracle.KindFix },
		"issue":            func(e *env) { e.in.Oracle.Issue = 13 },
		"authorization":    func(e *env) { e.in.Oracle.AuthorizationID = "auth-1" },
		"input kind":       func(e *env) { e.in.Kind = oracle.KindFix },
		"install revision": func(e *env) { e.in.Oracle.InstallRevision = "inst-0" },
		"policy revision":  func(e *env) { e.in.Oracle.PolicyRevision = "pol-0" },
		"baseline":         func(e *env) { e.in.Oracle.BaselineSHA = headSHA },
		"target":           func(e *env) { e.in.Oracle.CandidateSHA = baseSHA },
		"oracle reason":    func(e *env) { e.in.Oracle.Reasons = []oracle.Reason{oracle.ReasonCoverage} },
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

func TestEvaluate_SwitchableUncoveredNeedsReplan(t *testing.T) { // PIP-9
	t.Parallel()
	for _, r := range []oracle.Reason{oracle.ReasonOracleMissing, oracle.ReasonOracleIncomplete} {
		e := newEnv(t)
		e.undeclare()
		e.in.Oracle.Reasons = []oracle.Reason{r}
		e.in.Oracle.Disposition = oracle.Blocked
		d := e.eval()
		wantDisp(t, d, Replan)
		o := wantOb(t, d, IDCoverage, Replan, ReasonCoverageMissing)
		if o.Action != ActionAddCoverageOrPlan {
			t.Errorf("action = %s", o.Action)
		}
		wantOb(t, d, IDDeclaration, Pass, ReasonNotApplicable)
		if d.Approval != nil || d.Record != nil || d.Declared {
			t.Error("an undeclared change has no approval data or record")
		}
	}
	e := newEnv(t)
	e.undeclare()
	d := e.eval()
	wantDisp(t, d, Pass)
	wantOb(t, d, IDCoverage, Pass, ReasonNone)
	e = newEnv(t)
	e.undeclare()
	e.in.Oracle.Reasons = []oracle.Reason{oracle.ReasonProtectedPath}
	e.in.Oracle.Disposition = oracle.Blocked
	wantOb(t, e.eval(), IDCoverage, Pass, ReasonNone) // WI-16's verdict, not re-judged
}

func TestEvaluate_DeclaredUncoveredIsDisclosed(t *testing.T) { // PIP-9
	t.Parallel()
	e := newEnv(t)
	e.gap(contract.ObservableQueuedJobs)
	d := e.eval()
	wantDisp(t, d, Pass)
	if !d.Uncovered {
		t.Fatal("Uncovered")
	}
	wantGaps := []oracle.Gap{{Path: srcPath, Missing: []contract.Observable{contract.ObservableQueuedJobs}}}
	if diff := cmp.Diff(wantGaps, d.Coverage.Gaps); diff != "" {
		t.Errorf("Gaps (-want +got):\n%s", diff)
	}
	if diff := cmp.Diff(d.Coverage, d.Record.Coverage, cmpopts.EquateEmpty()); diff != "" {
		t.Errorf("record coverage differs:\n%s", diff)
	}
	if _, ok := find(d, IDCoverage); ok {
		t.Error("a declared change has no coverage obligation")
	}
	full := newEnv(t).eval()
	if full.Approval.ImpactRevision == d.Approval.ImpactRevision {
		t.Error("the gap must change the impact revision")
	}
}

func TestEvaluate_UndeclaredFindingNeedsReplan(t *testing.T) { // PIP-9
	t.Parallel()
	e := newEnv(t)
	e.undeclare()
	e.in.Detection = &Detection{CandidateSHA: candSHA, Complete: true, Findings: []Finding{
		{Path: "z.proto", Category: CategoryProto}, {Path: "a.sql", Category: CategorySchema}, {Path: "a.sql", Category: CategoryData},
	}}
	d := e.eval()
	wantDisp(t, d, Replan)
	o := wantOb(t, d, IDUndeclared, Replan, ReasonUndeclared)
	if o.Action != ActionDeclareOrReplan || !slices.Equal(o.Evidence, []string{"a.sql", "z.proto"}) {
		t.Errorf("obligation = %+v", o)
	}
	if !d.DetectionRan {
		t.Error("DetectionRan")
	}
}

func TestEvaluate_DetectionBinding(t *testing.T) { // PIP-9, SEC-10
	t.Parallel()
	t.Run("nothing ran", func(t *testing.T) {
		t.Parallel()
		for _, declared := range []bool{false, true} {
			e := newEnv(t)
			if !declared {
				e.undeclare()
			}
			e.in.Detection = nil
			d := e.eval()
			o := wantOb(t, d, IDUndeclared, Pending, ReasonDetectionMissing)
			if o.Action != ActionRunDetection {
				t.Errorf("action = %s", o.Action)
			}
			if d.Disposition == Pass || d.DetectionRan {
				t.Errorf("declared %v: disposition %s, DetectionRan %v", declared, d.Disposition, d.DetectionRan)
			}
		}
	})
	t.Run("incomplete", func(t *testing.T) {
		t.Parallel()
		for _, declared := range []bool{false, true} {
			e := newEnv(t)
			if !declared {
				e.undeclare()
			}
			e.in.Detection = &Detection{CandidateSHA: candSHA}
			d := e.eval()
			o := wantOb(t, d, IDUndeclared, Pending, ReasonDetectionIncomplete)
			if o.Action != ActionRerunDetection {
				t.Errorf("action = %s", o.Action)
			}
			wantDisp(t, d, Pending)
		}
	})
	t.Run("clean", func(t *testing.T) {
		t.Parallel()
		e := newEnv(t)
		e.undeclare()
		e.in.Detection = &Detection{CandidateSHA: candSHA, Complete: true}
		wantDisp(t, e.eval(), Pass)
	})
	t.Run("another candidate", func(t *testing.T) {
		t.Parallel()
		e := newEnv(t)
		e.in.Detection = &Detection{CandidateSHA: baseSHA, Complete: true}
		wantInvalid(t, e.eval())
	})
	t.Run("invalid finding", func(t *testing.T) {
		t.Parallel()
		for _, f := range []Finding{{Path: "", Category: CategoryAPI}, {Path: "a/../b", Category: CategoryAPI}, {Path: "a.sql", Category: "other"}} {
			e := newEnv(t)
			e.in.Detection = &Detection{CandidateSHA: candSHA, Complete: true, Findings: []Finding{f}}
			wantInvalid(t, e.eval())
		}
	})
	t.Run("finding outside the declared paths", func(t *testing.T) {
		t.Parallel()
		e := newEnv(t)
		e.in.Detection = &Detection{CandidateSHA: candSHA, Complete: true, Findings: []Finding{
			{Path: srcPath, Category: CategorySchema}, {Path: "api/v1.proto", Category: CategoryProto},
		}}
		d := e.eval()
		wantDisp(t, d, Blocked)
		o := wantOb(t, d, IDUndeclared, Blocked, ReasonNotIsolated)
		if !slices.Equal(o.Evidence, []string{"api/v1.proto"}) {
			t.Errorf("evidence = %v", o.Evidence)
		}
	})
}

func contractEnv(t *testing.T) *env {
	t.Helper()
	e := newEnv(t)
	e.in.Declaration.Migration = &Migration{ID: "orders.v2", Phase: PhaseContract}
	e.in.ExpandOf = &ExpandKey{Change: "change-5", PR: 5}
	e.rehistory(t)
	return e
}

// assign sets the contract assignment of e to train, after the expand evidence's train, with seq 2.
func assign(e *env, train string) {
	e.in.Contract = &ContractAssignment{
		Change: e.in.Change, Train: train, Seq: 2, ExpandMerge: e.in.Expand.MergeSHA, ExpandTrain: e.in.Expand.Train,
	}
}

func expandEvidence(t *testing.T) *ExpandEvidence {
	t.Helper()
	ex := newEnv(t)
	ex.in.Change = "change-5"
	ex.in.Target.PR, ex.in.Gate.PR, ex.in.Oracle.PR = 5, 5, 5
	ex.in.Declaration.Change, ex.in.Declaration.PR = "change-5", 5
	ex.in.Declaration.Migration = &Migration{ID: "orders.v2", Phase: PhaseExpand}
	ex.rehistory(t)
	d := ex.eval()
	wantDisp(t, d, Pass)
	return &ExpandEvidence{Record: *d.Record, MergeSHA: d.Record.CandidateSHA, Train: "train-1", Qualification: qualSum, Qualified: true, Seq: 1}
}

func TestEvaluate_ContractRefusesExpandMergeOfAnotherCandidate(t *testing.T) { // PIP-9, SEC-1
	t.Parallel()
	e := contractEnv(t)
	e.in.Expand = expandEvidence(t)
	e.in.Expand.MergeSHA = mergeSHA
	assign(e, "train-2")
	if e.in.Expand.Record.CandidateSHA == mergeSHA {
		t.Fatal("the fixture's candidate is the merge")
	}
	d := e.eval()
	if d.Disposition == Pass {
		t.Errorf("disposition = %s, want it not to pass", d.Disposition)
	}
	if o, ok := find(d, IDMigration); ok && o.Disposition == Pass {
		t.Errorf("migration obligation = %+v, want it not to pass", o)
	}
}

func TestEvaluate_ContractWaitsForExpandTrain(t *testing.T) { // PIP-9
	t.Parallel()
	e := contractEnv(t)
	d := e.eval()
	wantDisp(t, d, Pending)
	o := wantOb(t, d, IDMigration, Pending, ReasonAwaitingExpandTrain)
	if o.Action != ActionShipExpandInTrain {
		t.Errorf("action = %s", o.Action)
	}
	e = contractEnv(t)
	e.in.Expand = expandEvidence(t)
	e.in.Expand.Qualified = false
	wantOb(t, e.eval(), IDMigration, Pending, ReasonAwaitingExpandTrain)

	e = contractEnv(t)
	e.in.Expand = expandEvidence(t)
	assign(e, "train-2")
	d = e.eval()
	wantDisp(t, d, Pass)
	wantOb(t, d, IDMigration, Pass, ReasonNone)
	want := &ExpandRef{
		Change: "change-5", PR: 5, Seq: 1, MergeSHA: e.in.Expand.Record.CandidateSHA, Train: "train-1", Qualification: qualSum,
		RecordDigest: e.in.Expand.Record.Digest(),
	}
	if diff := cmp.Diff(want, d.Record.Expand); diff != "" {
		t.Errorf("Expand mismatch (-want +got):\n%s", diff)
	}
	e = newEnv(t) // the expand phase never waits
	e.in.Declaration.Migration = &Migration{ID: "orders.v2", Phase: PhaseExpand}
	e.rehistory(t)
	wantDisp(t, e.eval(), Pass)
}

func TestEvaluate_ExpandEvidenceMismatch(t *testing.T) { // PIP-9
	t.Parallel()
	tests := map[string]func(e *env){
		"no migration in the record": func(e *env) { e.in.Expand.Record.Declaration.Migration = nil },
		"record is a contract phase": func(e *env) { e.in.Expand.Record.Declaration.Migration.Phase = PhaseContract },
		"another migration":          func(e *env) { e.in.Expand.Record.Declaration.Migration.ID = "orders.v3" },
		"another forge":              func(e *env) { e.in.Expand.Record.Forge = "gitlab" },
		"another repo":               func(e *env) { e.in.Expand.Record.Repo = "acme/other" },
		"same change":                func(e *env) { e.in.Expand.Record.Change = "change-7" },
		"same PR":                    func(e *env) { e.in.Expand.Record.PR = 7 },
		"short merge SHA":            func(e *env) { e.in.Expand.MergeSHA = "abc" },
		"empty train":                func(e *env) { e.in.Expand.Train = "" },
		"bad qualification":          func(e *env) { e.in.Expand.Qualification = "sha256:abc" },
		"qualification without form": func(e *env) { e.in.Expand.Qualification = "" },
		"same train":                 func(e *env) { assign(e, "train-1") },
		"record without a change": func(e *env) {
			e.in.Expand.Record.Change = ""
			e.in.Expand.Record.Declaration.Change = ""
		},
		"record PR zero": func(e *env) {
			e.in.Expand.Record.PR = 0
			e.in.Expand.Record.Declaration.PR = 0
		},
		"record declaration invalid": func(e *env) {
			e.in.Expand.Record.Declaration.Effects = nil
			e.in.Expand.Record.DeclarationDigest = e.in.Expand.Record.Declaration.Digest()
		},
		"declaration for another change": func(e *env) {
			e.in.Expand.Record.Declaration.Change = "change-9"
			e.in.Expand.Record.DeclarationDigest = e.in.Expand.Record.Declaration.Digest()
		},
		"declaration for another PR": func(e *env) {
			e.in.Expand.Record.Declaration.PR = 9
			e.in.Expand.Record.DeclarationDigest = e.in.Expand.Record.Declaration.Digest()
		},
		"declaration digest mismatch": func(e *env) { e.in.Expand.Record.DeclarationDigest = "sha256:x" },
		"record blocked":              func(e *env) { e.in.Expand.Record.Disposition = Blocked },
		"record pending":              func(e *env) { e.in.Expand.Record.Disposition = Pending },
		"record disposition empty":    func(e *env) { e.in.Expand.Record.Disposition = "" },
		"record generation 0":         func(e *env) { e.in.Expand.Record.Generation = 0 },
		"record approval empty":       func(e *env) { e.in.Expand.Record.ApprovalRevision = "" },
		"record approval sha256 form": func(e *env) { e.in.Expand.Record.ApprovalRevision = qualSum },
		"record approval wrong":       func(e *env) { e.in.Expand.Record.ApprovalRevision = strings.Repeat("a", 64) },
		"record generation edited":    func(e *env) { e.in.Expand.Record.Generation = 2 },
	}
	for name, mod := range tests {
		t.Run(name, func(t *testing.T) {
			t.Parallel()
			e := contractEnv(t)
			e.in.Expand = expandEvidence(t)
			mod(e)
			wantInvalid(t, e.eval())
		})
	}
}

func TestEvaluate_ExpandPhaseRejectsExpandEvidence(t *testing.T) { // PIP-9
	t.Parallel()
	e := newEnv(t)
	e.in.Expand = expandEvidence(t)
	wantInvalid(t, e.eval()) // no migration
	e.in.Declaration.Migration = &Migration{ID: "orders.v2", Phase: PhaseExpand}
	e.rehistory(t)
	wantInvalid(t, e.eval())
	e = newEnv(t)
	e.undeclare()
	e.in.Expand = expandEvidence(t)
	wantInvalid(t, e.eval())
}

func TestEvaluate_BindingMismatchIsInvalid(t *testing.T) { // PIP-9, SEC-10
	t.Parallel()
	tests := map[string]func(e *env){
		"empty change":              func(e *env) { e.in.Change = "" },
		"empty forge":               func(e *env) { e.in.Target.Forge = "" },
		"empty repo":                func(e *env) { e.in.Target.Repo = "" },
		"zero PR":                   func(e *env) { e.in.Target.PR = 0 },
		"short head":                func(e *env) { e.in.Target.HeadSHA = "abc" },
		"uppercase head":            func(e *env) { e.in.Target.HeadSHA = "AAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAA" },
		"short candidate":           func(e *env) { e.in.Target.CandidateSHA = "abc" },
		"short baseline":            func(e *env) { e.in.BaselineSHA = "abc" },
		"baseline is candidate":     func(e *env) { e.in.BaselineSHA = candSHA },
		"declaration for a change":  func(e *env) { e.in.Declaration.Change = "change-8" },
		"declaration for a PR":      func(e *env) { e.in.Declaration.PR = 8 },
		"history of another digest": func(e *env) { e.in.History.Digest = "sha256:x" },
		"history generation zero":   func(e *env) { e.in.History.Generation = 0 },
		"history after an edit":     func(e *env) { e.in.Declaration.Rationale = "edited" },
	}
	for name, mod := range tests {
		t.Run(name, func(t *testing.T) {
			t.Parallel()
			e := newEnv(t)
			mod(e)
			wantInvalid(t, e.eval())
		})
	}
	t.Run("nil contract", func(t *testing.T) {
		t.Parallel()
		e := newEnv(t)
		wantInvalid(t, Evaluate(nil, e.in))
	})
	t.Run("empty revisions", func(t *testing.T) {
		t.Parallel()
		e := newEnv(t)
		e.eff.Revision = ""
		wantInvalid(t, e.eval())
		e = newEnv(t)
		e.eff.InstallRevision = ""
		wantInvalid(t, e.eval())
	})
	t.Run("binding fields are filled", func(t *testing.T) {
		t.Parallel()
		e := newEnv(t)
		e.in.Change = "change-7"
		e.in.Oracle = nil
		d := e.eval()
		if d.Change != "change-7" || d.Target != e.in.Target || d.PolicyRevision != "pol-1" || d.InstallRevision != "inst-1" || !d.Declared {
			t.Errorf("binding = %+v", d)
		}
	})
}

func TestEvaluate_InvalidDeclarationBlocks(t *testing.T) { // PIP-9
	t.Parallel()
	e := newEnv(t)
	e.in.Declaration.Paths = []string{"**"}
	d := e.eval()
	wantDisp(t, d, Blocked)
	if !d.Declared || d.Approval != nil || d.Record != nil || len(d.Obligations) != 1 {
		t.Fatalf("decision = %+v", d)
	}
	o := wantOb(t, d, IDDeclaration, Blocked, ReasonInvalidDeclaration)
	if o.Action != ActionFixDeclaration {
		t.Errorf("action = %s", o.Action)
	}
	// An invalid declaration needs no history of its own digest.
	e = newEnv(t)
	e.in.Declaration.Effects = nil
	e.in.History = History{}
	wantDisp(t, e.eval(), Blocked)
}

func TestEvaluate_DoesNotModifyInputs(t *testing.T) { // PIP-9
	t.Parallel()
	e := newEnv(t)
	e.gap(contract.ObservableReads)
	e.in.Declaration.Migration = &Migration{ID: "orders.v2", Phase: PhaseContract}
	e.rehistory(t)
	e.in.Expand = expandEvidence(t)
	e.in.ExpandOf = &ExpandKey{Change: "change-5", PR: 5}
	e.in.Detection = &Detection{CandidateSHA: candSHA, Complete: true, Findings: []Finding{{Path: srcPath, Category: CategoryData}}}
	e.in.Oracle.Gaps = append(e.in.Oracle.Gaps, oracle.Gap{Path: "a", Missing: []contract.Observable{contract.ObservableWrites, contract.ObservableEvents}})
	beforeDecl, beforeOracle, beforeExpand := cloneDeclaration(e.in.Declaration), *e.in.Oracle, e.in.Expand.Record.Declaration
	beforeGaps := slices.Clone(e.in.Oracle.Gaps)
	d1 := e.eval()
	d2 := e.eval()
	if diff := cmp.Diff(d1, d2); diff != "" {
		t.Errorf("Evaluate is not deterministic:\n%s", diff)
	}
	if diff := cmp.Diff(beforeDecl, *e.in.Declaration); diff != "" {
		t.Errorf("declaration modified:\n%s", diff)
	}
	if diff := cmp.Diff(beforeOracle, *e.in.Oracle); diff != "" {
		t.Errorf("oracle decision modified:\n%s", diff)
	}
	if diff := cmp.Diff(beforeExpand, e.in.Expand.Record.Declaration); diff != "" {
		t.Errorf("expand evidence modified:\n%s", diff)
	}
	if diff := cmp.Diff(beforeGaps, e.in.Oracle.Gaps); diff != "" {
		t.Errorf("gaps modified:\n%s", diff)
	}
	// The record does not alias the input.
	d1.Record.Declaration.Paths[0] = "mutated"
	d1.Record.Coverage.Gaps[0].Path = "mutated"
	d1.Approval.Callers[0] = "mutated"
	if e.in.Declaration.Paths[0] == "mutated" || e.in.Oracle.Gaps[0].Path == "mutated" || e.in.Declaration.Callers[0] == "mutated" {
		t.Error("the decision aliases its input")
	}
}

func TestEvaluate_NoDetectionNeverPasses(t *testing.T) { // PIP-9
	t.Parallel()
	e := newEnv(t)
	e.undeclare()
	e.in.Detection = nil // full coverage, nothing known about non-switchable changes
	d := e.eval()
	if d.Disposition == Pass {
		t.Fatalf("an undeclared change with no detection passes: %+v", d)
	}
	wantOb(t, d, IDCoverage, Pass, ReasonNone)
	wantOb(t, d, IDUndeclared, Pending, ReasonDetectionMissing)
}

func TestEvaluate_DeclaredCategoryMismatch(t *testing.T) { // PIP-9, INT-18
	t.Parallel()
	finding := func(p string, c Category) Finding { return Finding{Path: p, Category: c} }
	t.Run("dependency finding in a schema declaration", func(t *testing.T) {
		t.Parallel()
		e := newEnv(t) // schema declaration whose Paths include go.mod
		e.in.Detection = &Detection{CandidateSHA: candSHA, Complete: true, Findings: []Finding{finding("go.mod", CategoryDependency)}}
		d := e.eval()
		wantDisp(t, d, Blocked)
		o := wantOb(t, d, IDUndeclared, Blocked, ReasonCategoryMismatch)
		if o.Action != ActionDeclareOrReplan || !slices.Equal(o.Evidence, []string{"go.mod"}) {
			t.Errorf("obligation = %+v", o)
		}
	})
	t.Run("sorted and deduplicated", func(t *testing.T) {
		t.Parallel()
		e := newEnv(t)
		e.in.Detection = &Detection{CandidateSHA: candSHA, Complete: true, Findings: []Finding{
			finding("go.mod", CategoryDependency), finding(srcPath, CategoryData), finding("go.mod", CategoryAPI), finding(srcPath, CategorySchema),
		}}
		o := wantOb(t, e.eval(), IDUndeclared, Blocked, ReasonCategoryMismatch)
		if !slices.Equal(o.Evidence, []string{srcPath, "go.mod"}) {
			t.Errorf("evidence = %v", o.Evidence)
		}
	})
	t.Run("not-isolated wins", func(t *testing.T) {
		t.Parallel()
		e := newEnv(t)
		e.in.Detection = &Detection{CandidateSHA: candSHA, Complete: true, Findings: []Finding{
			finding("go.mod", CategoryDependency), finding("api/v1.proto", CategoryProto),
		}}
		o := wantOb(t, e.eval(), IDUndeclared, Blocked, ReasonNotIsolated)
		if !slices.Equal(o.Evidence, []string{"api/v1.proto"}) {
			t.Errorf("evidence = %v", o.Evidence)
		}
	})
}

func TestEvaluate_IsolationEvidence(t *testing.T) { // PIP-9, INT-18, SEC-10
	t.Parallel()
	t.Run("missing", func(t *testing.T) {
		t.Parallel()
		e := newEnv(t)
		e.in.Isolation = nil
		d := e.eval()
		o := wantOb(t, d, IDIsolation, Pending, ReasonIsolationUnattested)
		if o.Action != ActionAttestIsolation {
			t.Errorf("action = %s", o.Action)
		}
		wantDisp(t, d, Pending)
		if d.Record.Isolation != nil {
			t.Error("record isolation")
		}
	})
	t.Run("not isolated within a shared file", func(t *testing.T) {
		t.Parallel()
		e := newEnv(t) // a declared schema edit plus an unrelated edit in the same file
		e.in.Isolation.Isolated = false
		d := e.eval()
		o := wantOb(t, d, IDIsolation, Blocked, ReasonNotIsolated)
		if o.Action != ActionDeclareOrReplan {
			t.Errorf("action = %s", o.Action)
		}
		wantDisp(t, d, Blocked)
	})
	t.Run("recorded", func(t *testing.T) {
		t.Parallel()
		e := newEnv(t)
		d := e.eval()
		if diff := cmp.Diff(e.in.Isolation, d.Record.Isolation); diff != "" {
			t.Errorf("record isolation (-want +got):\n%s", diff)
		}
		if d.Record.Isolation == e.in.Isolation {
			t.Error("the record aliases the input")
		}
	})
	tests := map[string]func(e *env){
		"another head":               func(e *env) { e.in.Isolation.HeadSHA = candSHA },
		"another declaration digest": func(e *env) { e.in.Isolation.DeclarationDigest = "sha256:x" },
		"edited declaration": func(e *env) {
			e.in.Declaration.Rationale = "edited" // the declaration changed after the reviewer's attestation
			e.in.History, _ = History{}.Observe(e.in.Declaration)
		},
		"no attester":      func(e *env) { e.in.Isolation.Attester = "" },
		"invalid attester": func(e *env) { e.in.Isolation.Attester = "a\xff" },
		"undeclared change": func(e *env) {
			iso := *e.in.Isolation
			e.undeclare()
			e.in.Isolation = &iso
		},
	}
	for name, mod := range tests {
		t.Run("invalid input: "+name, func(t *testing.T) {
			t.Parallel()
			e := newEnv(t)
			mod(e)
			wantInvalid(t, e.eval())
		})
	}
}

func TestEvaluate_ContractTrainUnassignedIsPending(t *testing.T) { // PIP-9
	t.Parallel()
	e := contractEnv(t)
	e.in.Expand = expandEvidence(t)
	e.in.Contract = nil
	d := e.eval()
	o := wantOb(t, d, IDMigration, Pending, ReasonAwaitingContractTrain)
	if o.Action != ActionAssignContractTrain {
		t.Errorf("action = %s", o.Action)
	}
	wantDisp(t, d, Pending)
	assign(e, "train-1") // the same train stays invalid input
	wantInvalid(t, e.eval())
}

func TestEvaluate_UndeclaredHistory(t *testing.T) { // SEC-10
	t.Parallel()
	e := newEnv(t)
	e.undeclare()
	e.in.History = History{Generation: 1, Digest: newDecl().Digest()}
	wantInvalid(t, e.eval())
	e = newEnv(t)
	e.undeclare()
	e.in.History = History{Generation: 2, Digest: ""} // a removal
	wantDisp(t, e.eval(), Pass)
}

func TestEvaluate_UndeclaredInvalidOracleIsNotCovered(t *testing.T) { // PIP-9
	t.Parallel()
	e := newEnv(t)
	e.undeclare()
	e.in.Oracle.Oracles, e.eff.Oracles = nil, nil
	e.in.Oracle.Reasons = []oracle.Reason{oracle.ReasonInvalidInput}
	e.in.Oracle.Disposition = oracle.Error
	d := e.eval()
	wantOb(t, d, IDCoverage, Error, ReasonInvalidInput)
	wantDisp(t, d, Error)
}

func TestEvaluate_OracleDispositionMustBeKnown(t *testing.T) { // PIP-9
	t.Parallel()
	e := newEnv(t)
	e.in.Oracle.Disposition = "bogus"
	wantInvalid(t, e.eval())
	e = newEnv(t) // an error with nothing to explain it
	e.in.Oracle.Oracles, e.eff.Oracles = nil, nil
	e.in.Oracle.Disposition = oracle.Error
	wantInvalid(t, e.eval())
	e = newEnv(t) // an errored oracle result explains it
	e.in.Oracle.Oracles = []oracle.Result{{Gate: oracleRef, ManifestSHA256: manifestSum, Disposition: oracle.Error, Reason: oracle.ReasonReportMissing}}
	e.in.Oracle.Disposition = oracle.Error
	wantDisp(t, e.eval(), Error)
}

func TestRecord_CarriesVerdicts(t *testing.T) { // PIP-9
	t.Parallel()
	t.Run("gate verdict changes the digest", func(t *testing.T) {
		t.Parallel()
		pass := newEnv(t).eval()
		e := newEnv(t)
		e.in.Gate.Obligations[0].Disposition = gate.Blocked
		e.in.Gate.Obligations[0].Reason = "failed"
		e.in.Gate.Disposition = gate.Blocked
		blocked := e.eval()
		if blocked.Disposition == Pass {
			t.Errorf("a blocked gate must not pass: %s", blocked.Disposition)
		}
		if g := blocked.Record.Gates[0]; g.Disposition != Blocked || g.Reason != "failed" {
			t.Errorf("gate result = %+v", g)
		}
		if pass.Record.Gates[0].Disposition != Pass {
			t.Errorf("gate result = %+v", pass.Record.Gates[0])
		}
		if pass.Record.Digest() == blocked.Record.Digest() {
			t.Error("a blocked gate must change the record digest")
		}
	})
	t.Run("oracle difference changes the digest", func(t *testing.T) {
		t.Parallel()
		pass := newEnv(t).eval()
		e := newEnv(t)
		e.in.Oracle.Oracles = []oracle.Result{{
			Gate: oracleRef, Disposition: oracle.Blocked, Reason: oracle.ReasonDifference, RunID: "101", RunAttempt: "1",
			JobID: "201", ManifestSHA256: manifestSum, ReportSHA256: "r1", Observations: 5, Differences: 2,
		}}
		e.in.Oracle.Disposition = oracle.Blocked
		diff := e.eval()
		if o := diff.Record.Oracles[0]; o.Disposition != Blocked || o.Reason != oracle.ReasonDifference || o.Differences != 2 {
			t.Errorf("oracle result = %+v", o)
		}
		if pass.Record.Digest() == diff.Record.Digest() {
			t.Error("an oracle difference must change the record digest")
		}
	})
	t.Run("only mandatory obligations", func(t *testing.T) {
		t.Parallel()
		d := newEnv(t).eval() // one mandatory and one advisory obligation
		if len(d.Record.Gates) != 1 || d.Record.Gates[0].Gate != gateRef {
			t.Errorf("gates = %+v", d.Record.Gates)
		}
	})
	t.Run("disposition equals the decision's", func(t *testing.T) {
		t.Parallel()
		for name, mod := range map[string]func(e *env){
			"pass":    func(*env) {},
			"blocked": func(e *env) { e.in.Isolation.Isolated = false },
			"pending": func(e *env) { e.in.Gate.Disposition = gate.Pending },
		} {
			e := newEnv(t)
			mod(e)
			d := e.eval()
			if d.Record.Disposition != d.Disposition {
				t.Errorf("%s: record %s, decision %s", name, d.Record.Disposition, d.Disposition)
			}
		}
		e := newEnv(t)
		e.in.Isolation.Isolated = false
		if got := e.eval().Record.Disposition; got != Blocked {
			t.Errorf("blocked record disposition = %s", got)
		}
	})
}

func TestEvaluate_RealExpandRecordQualifiesContract(t *testing.T) { // PIP-9
	t.Parallel()
	ex := newEnv(t)
	ex.in.Change = "change-5"
	ex.in.Target.PR, ex.in.Gate.PR, ex.in.Oracle.PR = 5, 5, 5
	ex.in.Declaration.Change, ex.in.Declaration.PR = "change-5", 5
	ex.in.Declaration.Migration = &Migration{ID: "orders.v2", Phase: PhaseExpand}
	ex.rehistory(t)
	d := ex.eval()
	wantDisp(t, d, Pass)
	if len(d.Record.ApprovalRevision) != 64 || strings.HasPrefix(d.Record.ApprovalRevision, "sha256:") {
		t.Fatalf("ApprovalRevision = %q", d.Record.ApprovalRevision)
	}
	e := contractEnv(t)
	e.in.Expand = &ExpandEvidence{Record: *d.Record, MergeSHA: d.Record.CandidateSHA, Train: "train-1", Qualification: qualSum, Qualified: true, Seq: 1}
	assign(e, "train-2")
	wantDisp(t, e.eval(), Pass)
}

func TestEvaluate_IsolationMatchBudget(t *testing.T) { // PIP-9, SEC-1
	t.Parallel()
	hostile := func(e *env) {
		e.in.Declaration.Paths = e.in.Declaration.Paths[:0]
		for i := range 64 {
			e.in.Declaration.Paths = append(e.in.Declaration.Paths, fmt.Sprintf("d/**/*a*a*a*a/**/*a*a*a*a/**/*b%d", i))
		}
		e.rehistory(t)
		var fs []Finding
		for i := range 2000 {
			fs = append(fs, Finding{Path: "d/" + strings.Repeat("a/", 100) + strings.Repeat("a", 50) + strconv.Itoa(i), Category: CategorySchema})
		}
		e.in.Detection.Findings = fs
	}
	t.Run("exhausted budget fails closed", func(t *testing.T) {
		t.Parallel()
		e := newEnv(t)
		hostile(e)
		start := time.Now()
		d := evaluate(e.eff, e.in, 10_000)
		if time.Since(start) > 5*time.Second {
			t.Errorf("took %s", time.Since(start))
		}
		if d.Disposition == Pass {
			t.Fatal("must not pass")
		}
		o := wantOb(t, d, IDUndeclared, Error, ReasonTooComplex)
		if o.Action != ActionFixDeclaration {
			t.Errorf("action = %s", o.Action)
		}
	})
	t.Run("duplicates are charged once", func(t *testing.T) {
		t.Parallel()
		e := newEnv(t)
		e.in.Detection.Findings = slices.Repeat([]Finding{{Path: srcPath, Category: CategorySchema}}, 5000)
		// One path against two patterns, charged once per pattern: well under the limit of 5 charges.
		one := matchWork(len("db/migrations/**"), len(srcPath)) + matchWork(len("go.mod"), len(srcPath))
		wantDisp(t, evaluate(e.eff, e.in, one+16), Pass)
		wantOb(t, evaluate(e.eff, e.in, 10), IDUndeclared, Error, ReasonTooComplex)
	})
	t.Run("default budget passes", func(t *testing.T) {
		t.Parallel()
		wantDisp(t, newEnv(t).eval(), Pass)
	})
}

func TestEvaluate_OracleResultsMatchContract(t *testing.T) { // PIP-9, SEC-10
	t.Parallel()
	good := func(e *env) oracle.Result { return e.in.Oracle.Oracles[0] }
	invalid := map[string]func(e *env){
		"pass without results": func(e *env) { e.in.Oracle.Oracles = nil },
		"foreign gate": func(e *env) {
			e.in.Oracle.Oracles[0].Gate = contract.GateRef{CheckID: "foreign"}
		},
		"wrong manifest": func(e *env) { e.in.Oracle.Oracles[0].ManifestSHA256 = "other" },
		"duplicate result": func(e *env) {
			e.in.Oracle.Oracles = []oracle.Result{good(e), good(e)}
		},
		"extra foreign result": func(e *env) {
			x := good(e)
			x.Gate = contract.GateRef{CheckID: "foreign"}
			e.in.Oracle.Oracles = []oracle.Result{good(e), x}
		},
		"no oracles in the contract, pass": func(e *env) { e.eff.Oracles, e.in.Oracle.Oracles = nil, nil },
	}
	for name, mod := range invalid {
		t.Run(name, func(t *testing.T) {
			t.Parallel()
			e := newEnv(t)
			mod(e)
			wantInvalid(t, e.eval())
		})
	}
	t.Run("normal env passes", func(t *testing.T) {
		t.Parallel()
		wantDisp(t, newEnv(t).eval(), Pass)
	})
	t.Run("invalid-input error with no results", func(t *testing.T) {
		t.Parallel()
		e := newEnv(t)
		e.in.Oracle.Oracles = nil
		e.in.Oracle.Reasons = []oracle.Reason{oracle.ReasonInvalidInput}
		e.in.Oracle.Disposition = oracle.Error
		wantDisp(t, e.eval(), Error)
	})
	t.Run("no oracles in the contract, oracle-missing", func(t *testing.T) {
		t.Parallel()
		e := newEnv(t)
		e.eff.Oracles, e.in.Oracle.Oracles = nil, nil
		e.in.Oracle.Reasons = []oracle.Reason{oracle.ReasonOracleMissing}
		e.in.Oracle.Disposition = oracle.Blocked
		wantDisp(t, e.eval(), Pass) // coverage gaps never block a declared change by themselves
	})
}

func TestEvaluate_TrainIdentifiers(t *testing.T) { // PIP-9, SEC-10
	t.Parallel()
	for _, train := range []string{"t\xff", "train 2", "x\u200by"} {
		e := contractEnv(t)
		e.in.Expand = expandEvidence(t)
		assign(e, train)
		wantInvalid(t, e.eval())
	}
	for _, train := range []string{"a\xfe", "train 1"} {
		e := contractEnv(t)
		e.in.Expand = expandEvidence(t)
		e.in.Expand.Train = train
		assign(e, "train-2")
		wantInvalid(t, e.eval())
	}
}

func TestEvaluate_ChangeIDWhitespaceIsInvalid(t *testing.T) { // PIP-9
	t.Parallel()
	e := newEnv(t)
	e.undeclare()
	e.in.Change = "change 7"
	wantInvalid(t, e.eval())
}

func TestEvaluate_UndeclaredPassExcludesOracleVerdict(t *testing.T) { // PIP-9
	t.Parallel()
	e := newEnv(t)
	e.undeclare()
	e.in.Oracle.Reasons = []oracle.Reason{oracle.ReasonProtectedPath}
	e.in.Oracle.Disposition = oracle.Blocked
	d := e.eval()
	// WI-18 must still require oracle.Decision Pass for an undeclared change: this pins that nonswitch does not.
	wantDisp(t, d, Pass)
	wantOb(t, d, IDCoverage, Pass, ReasonNone)
}

func TestRecord_CheckExpand(t *testing.T) { // PIP-9, SEC-1
	t.Parallel()
	good := expandEvidence(t).Record
	if err := good.CheckExpand(); err != nil {
		t.Fatalf("CheckExpand(valid expand record) = %v", err)
	}
	cases := map[string]func(r *Record){
		"no migration":                  func(r *Record) { r.Declaration.Migration = nil },
		"contract phase":                func(r *Record) { r.Declaration.Migration.Phase = PhaseContract },
		"no change":                     func(r *Record) { r.Change = "" },
		"no PR":                         func(r *Record) { r.PR = 0 },
		"invalid declaration":           func(r *Record) { r.Declaration.Rationale = "" },
		"declaration of another change": func(r *Record) { r.Declaration.Change = "other" },
		"declaration of another PR":     func(r *Record) { r.Declaration.PR++ },
		"digest mismatch":               func(r *Record) { r.DeclarationDigest = "sha256:" + strings.Repeat("0", 64) },
		"disposition blocked":           func(r *Record) { r.Disposition = Blocked },
		"generation 0":                  func(r *Record) { r.Generation = 0 },
		"approval revision":             func(r *Record) { r.ApprovalRevision = "sha256:" + strings.Repeat("0", 64) },
		"no head":                       func(r *Record) { r.HeadSHA = "" },
		"short candidate":               func(r *Record) { r.CandidateSHA = r.CandidateSHA[:20] },
		"no baseline":                   func(r *Record) { r.BaselineSHA = "" },
		"baseline is candidate":         func(r *Record) { r.BaselineSHA = r.CandidateSHA },
	}
	for name, mut := range cases {
		t.Run(name, func(t *testing.T) {
			t.Parallel()
			r := good
			r.Declaration = cloneDeclaration(&good.Declaration)
			mut(&r)
			if err := r.CheckExpand(); !errors.Is(err, ErrNotExpandRecord) {
				t.Errorf("CheckExpand = %v, want ErrNotExpandRecord", err)
			}
		})
	}
}

// boundContract is a contract-phase env with qualified expand evidence and a bound assignment to train-2.
func boundContract(t *testing.T) *env {
	t.Helper()
	e := contractEnv(t)
	e.in.Expand = expandEvidence(t)
	assign(e, "train-2")
	return e
}

func TestEvaluate_ContractAssignmentOfAnotherExpandMergeIsError(t *testing.T) { // PIP-9, SEC-11
	t.Parallel()
	e := boundContract(t)
	e.in.Contract.ExpandMerge = mergeSHA
	d := e.eval()
	wantDisp(t, d, Error)
	if len(d.Reasons) != 1 || d.Reasons[0] != ReasonInvalidInput {
		t.Errorf("reasons = %v", d.Reasons)
	}
}

func TestEvaluate_ContractAssignmentOfAnotherExpandTrainIsError(t *testing.T) { // PIP-9, SEC-11
	t.Parallel()
	e := boundContract(t)
	e.in.Contract.ExpandTrain = "train-9"
	wantInvalid(t, e.eval())
}

func TestEvaluate_ContractTrainNotAfterExpandTrainIsError(t *testing.T) { // PIP-9, SEC-11
	t.Parallel()
	for _, seq := range []int{1, 0} { // equal to the expand's seq, and lower
		e := boundContract(t)
		e.in.Contract.Seq = seq
		wantInvalid(t, e.eval())
	}
	e := boundContract(t)
	e.in.Contract.Train = e.in.Expand.Train
	wantInvalid(t, e.eval())
	// Both sequence numbers are valid and the trains differ, but the contract's is lower than the expand's.
	e = boundContract(t)
	e.in.Expand.Seq, e.in.Contract.Seq = 3, 2
	wantInvalid(t, e.eval())
}

func TestEvaluate_ContractAssignmentOfAnotherChangeIsInvalidInput(t *testing.T) { // PIP-9, SEC-11
	t.Parallel()
	e := boundContract(t)
	e.in.Contract.Change = "change-9"
	wantInvalid(t, e.eval())
}

func TestEvaluate_QualifiedExpandWithoutSeqIsError(t *testing.T) { // PIP-9
	t.Parallel()
	e := boundContract(t)
	e.in.Expand.Seq = 0
	wantInvalid(t, e.eval())
}

func TestEvaluate_ContractAssignmentWithoutContractPhaseIsInvalidInput(t *testing.T) { // PIP-9, SEC-11
	t.Parallel()
	c := &ContractAssignment{Change: "change-7", Train: "train-2", Seq: 2, ExpandMerge: mergeSHA, ExpandTrain: "train-1"}
	e := newEnv(t)
	e.undeclare()
	e.in.Contract = c
	wantInvalid(t, e.eval())
	e = newEnv(t)
	e.in.Declaration.Migration = &Migration{ID: "orders.v2", Phase: PhaseExpand}
	e.rehistory(t)
	e.in.Contract = c
	wantInvalid(t, e.eval())
	e = newEnv(t) // no migration at all, and an expand key without a contract phase
	e.in.ExpandOf = &ExpandKey{Change: "change-5", PR: 5}
	wantInvalid(t, e.eval())
}

func TestEvaluate_BoundContractAssignmentPasses(t *testing.T) { // PIP-9
	t.Parallel()
	e := boundContract(t)
	d := e.eval()
	wantDisp(t, d, Pass)
	if d.Record.ContractTrain != "train-2" || d.Record.ContractSeq != 2 || d.Record.Expand == nil || d.Record.Expand.Seq != 1 {
		t.Errorf("record = train %q seq %d expand %+v", d.Record.ContractTrain, d.Record.ContractSeq, d.Record.Expand)
	}
}

func TestEvaluate_ExpandRecordOfAnotherFeatureIsError(t *testing.T) { // PIP-9, SEC-11
	t.Parallel()
	tests := map[string]func(e *env){
		"another PR":     func(e *env) { e.in.ExpandOf.PR = 6 },
		"another change": func(e *env) { e.in.ExpandOf.Change = "change-6" },
		"another issue":  func(e *env) { e.in.Expand.Record.Issue = 13 },
	}
	for name, mod := range tests {
		t.Run(name, func(t *testing.T) {
			t.Parallel()
			e := boundContract(t)
			mod(e)
			wantInvalid(t, e.eval())
		})
	}
}

func TestEvaluate_ContractWithoutPlannedExpandIsBlocked(t *testing.T) { // PIP-9
	t.Parallel()
	e := contractEnv(t)
	e.in.ExpandOf = nil
	d := e.eval()
	wantDisp(t, d, Blocked)
	o := wantOb(t, d, IDMigration, Blocked, ReasonExpandNotInPlan)
	if o.Action != ActionPlanExpandWithContract {
		t.Errorf("action = %s", o.Action)
	}
}

func TestEvaluate_ExpandEvidenceWithoutKeyIsInvalidInput(t *testing.T) { // PIP-9
	t.Parallel()
	e := contractEnv(t)
	e.in.Expand = expandEvidence(t)
	e.in.ExpandOf = nil
	wantInvalid(t, e.eval())
}

func TestEvaluate_PlannedButUnboundExpandIsPending(t *testing.T) { // PIP-9
	t.Parallel()
	e := contractEnv(t)
	e.in.ExpandOf, e.in.ExpandPlanned = nil, true
	d := e.eval()
	wantDisp(t, d, Pending)
	o := wantOb(t, d, IDMigration, Pending, ReasonExpandNotBound)
	if o.Action != ActionShipExpandInTrain {
		t.Errorf("action = %s", o.Action)
	}
}

func TestEvaluate_ExpandPlannedContradictionsAreInvalidInput(t *testing.T) { // PIP-9, SEC-11
	t.Parallel()
	tests := map[string]func(e *env){
		"with a key": func(e *env) { e.in.ExpandPlanned = true },
		"on an expand phase": func(e *env) {
			e.in.ExpandOf, e.in.ExpandPlanned = nil, true
			e.in.Declaration.Migration.Phase = PhaseExpand
		},
		"on a switchable change": func(e *env) {
			e.in.ExpandOf, e.in.ExpandPlanned, e.in.Declaration, e.in.History = nil, true, nil, History{}
		},
		"with expand evidence and no key": func(e *env) {
			e.in.Expand, e.in.ExpandOf, e.in.ExpandPlanned = expandEvidence(t), nil, true
		},
		"with an assignment and no key": func(e *env) {
			e.in.Contract = &ContractAssignment{Change: e.in.Change, Train: "train-2", Seq: 2, ExpandMerge: strings.Repeat("e", 40), ExpandTrain: "train-1"}
			e.in.ExpandOf, e.in.ExpandPlanned = nil, true
		},
	}
	for name, mod := range tests {
		t.Run(name, func(t *testing.T) {
			t.Parallel()
			e := contractEnv(t)
			mod(e)
			wantInvalid(t, e.eval())
		})
	}
}
