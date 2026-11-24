// Copyright 2026 The Lightsout Authors
// SPDX-License-Identifier: Apache-2.0

package nonswitch

import (
	"slices"
	"testing"

	"github.com/elliott-davis/lightsout/internal/contract"
	"github.com/elliott-davis/lightsout/internal/forge"
	"github.com/elliott-davis/lightsout/internal/gate"
	"github.com/elliott-davis/lightsout/internal/oracle"
)

const (
	testRepo = forge.RepoID("acme/app")
	headSHA  = "1111111111111111111111111111111111111111"
	candSHA  = "cccccccccccccccccccccccccccccccccccccccc"
	baseSHA  = "bbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbb"
	mergeSHA = "dddddddddddddddddddddddddddddddddddddddd"
	qualSum  = "sha256:eeeeeeeeeeeeeeeeeeeeeeeeeeeeeeeeeeeeeeeeeeeeeeeeeeeeeeeeeeeeeeee"
	defaults = "sha256:0000000000000000000000000000000000000000000000000000000000000001"
	cand     = "sha256:0000000000000000000000000000000000000000000000000000000000000002"
	srcPath  = "db/migrations/001.sql"
	// manifestSum is the pinned case manifest digest of the test oracle.
	manifestSum = "m1"
)

var (
	gateRef = contract.GateRef{
		ProducerID: "github-app:1", WorkflowID: "42/.github/workflows/v.yml", WorkflowRevision: headSHA, CheckID: "unit",
	}
	oracleRef = contract.GateRef{
		ProducerID: "github-app:1", WorkflowID: "42/.github/workflows/o.yml", WorkflowRevision: headSHA, CheckID: "oracle",
	}
)

// newDecl returns a valid declaration for change "change-7" (PR 7).
func newDecl() *Declaration {
	return &Declaration{
		Change: "change-7", PR: 7, Category: CategorySchema,
		Rationale: "adds a column; a column cannot sit behind a switch",
		Paths:     []string{"db/migrations/**", "go.mod"},
		Effects:   []string{"orders gains a nullable column", "writes keep working"},
		Callers:   []string{"svc-a", "svc-b"}, RolloutOrder: []string{"svc-b", "svc-a"},
		Recovery: Recovery{Kind: RecoveryRollback, Steps: []string{"drop the column", "redeploy svc-a"}},
	}
}

// env is one valid, passing, declared change.
type env struct {
	eff *contract.Effective
	in  Input
}

func newEnv(t *testing.T) *env {
	t.Helper()
	tgt := gate.Target{Forge: "github", Repo: testRepo, PR: 7, HeadSHA: headSHA, CandidateSHA: candSHA}
	d := newDecl()
	h, err := History{}.Observe(d)
	if err != nil {
		t.Fatal(err)
	}
	return &env{
		eff: &contract.Effective{
			Revision: "pol-1", InstallRevision: "inst-1",
			VerifyGates: []contract.Obligation{{Gate: contract.Gate{GateRef: gateRef, Mandatory: true}}},
			Oracles: []contract.OracleObligation{{Oracle: contract.Oracle{
				GateRef: oracleRef, CaseManifest: contract.CaseManifest{SHA256: manifestSum},
			}}},
		},
		in: Input{
			Change: "change-7", Target: tgt, BaselineSHA: baseSHA, Kind: oracle.KindTask, Issue: 12,
			Declaration: d, History: h,
			// Detection ran, complete and clean, and an independent reviewer attested the isolation.
			Detection: &Detection{CandidateSHA: candSHA, Complete: true, Findings: []Finding{{Path: srcPath, Category: CategorySchema}}},
			Isolation: &IsolationEvidence{HeadSHA: headSHA, DeclarationDigest: d.Digest(), Attester: "reviewer-1", Isolated: true},
			Gate: gate.Decision{
				Target: tgt, PolicyRevision: "pol-1", InstallRevision: "inst-1", Disposition: gate.Pass,
				Obligations: []gate.ObligationResult{
					{Gate: gateRef, Mandatory: true, Disposition: gate.Pass, RunID: "100", RunAttempt: "1", JobID: "200"},
					{Gate: contract.GateRef{CheckID: "advisory"}, Disposition: gate.Pass},
				},
			},
			Oracle: &oracle.Decision{
				Target: tgt, BaselineSHA: baseSHA, PolicyRevision: "pol-1", InstallRevision: "inst-1",
				Kind: oracle.KindTask, Issue: 12, ReleaseDefaults: defaults, CandidateConfig: cand,
				Disposition: oracle.Pass,
				Oracles: []oracle.Result{{
					Gate: oracleRef, Disposition: oracle.Pass, RunID: "101", RunAttempt: "1", JobID: "201",
					ManifestSHA256: manifestSum, ReportSHA256: "r1",
				}},
			},
		},
	}
}

func (e *env) eval() Decision { return Evaluate(e.eff, e.in) }

// undeclare makes the change switchable.
func (e *env) undeclare() {
	e.in.Declaration, e.in.History, e.in.Isolation = nil, History{}, nil
	e.in.Detection.Findings = nil // a switchable change has nothing non-switchable in it
}

// gap makes the oracle decision disclose a gap on srcPath lacking the given observables.
func (e *env) gap(missing ...contract.Observable) {
	e.in.Oracle.Reasons = []oracle.Reason{oracle.ReasonOracleIncomplete}
	e.in.Oracle.Disposition = oracle.Blocked
	e.in.Oracle.Gaps = []oracle.Gap{{Path: srcPath, Missing: missing}}
}

// rehistory records the current declaration in the history.
func (e *env) rehistory(t *testing.T) {
	t.Helper()
	h, err := History{}.Observe(e.in.Declaration)
	if err != nil {
		t.Fatal(err)
	}
	e.in.History = h
	if e.in.Isolation != nil && e.in.Declaration != nil {
		e.in.Isolation.DeclarationDigest = e.in.Declaration.Digest()
	}
}

func find(d Decision, id string) (Obligation, bool) {
	for _, o := range d.Obligations {
		if o.ID == id {
			return o, true
		}
	}
	return Obligation{}, false
}

func wantDisp(t *testing.T, d Decision, want Disposition) {
	t.Helper()
	if d.Disposition != want {
		t.Fatalf("disposition = %s, want %s\n%+v", d.Disposition, want, d)
	}
	wantDeclaredPassIsComplete(t, d)
}

// wantDeclaredPassIsComplete fails when a declared decision passes without its approval data or record (PIP-9).
func wantDeclaredPassIsComplete(t *testing.T, d Decision) {
	t.Helper()
	if d.Declared && d.Disposition == Pass && (d.Approval == nil || d.Record == nil) {
		t.Fatalf("a declared pass must carry approval data and a record: %+v", d)
	}
}

func wantOb(t *testing.T, d Decision, id string, disp Disposition, reason Reason) Obligation {
	t.Helper()
	o, ok := find(d, id)
	if !ok {
		t.Fatalf("no obligation %q in %+v", id, d.Obligations)
	}
	if o.Disposition != disp || o.Reason != reason {
		t.Fatalf("obligation %s = %s/%s, want %s/%s", id, o.Disposition, o.Reason, disp, reason)
	}
	return o
}

func wantInvalid(t *testing.T, d Decision) {
	t.Helper()
	wantDisp(t, d, Error)
	if !slices.Equal(d.Reasons, []Reason{ReasonInvalidInput}) || d.Record != nil || d.Approval != nil {
		t.Fatalf("want invalid input, got reasons %v record %v approval %v", d.Reasons, d.Record, d.Approval)
	}
}
