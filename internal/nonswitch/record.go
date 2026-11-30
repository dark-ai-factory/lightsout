// Copyright 2026 The Lightsout Authors
// SPDX-License-Identifier: Apache-2.0

package nonswitch

import (
	"cmp"
	"errors"
	"slices"

	"github.com/elliott-davis/lightsout/internal/contract"
	"github.com/elliott-davis/lightsout/internal/forge"
	"github.com/elliott-davis/lightsout/internal/oracle"
)

// GateResult is the gate execution a mandatory obligation passed or failed on (PIP-9: independent mandatory gate
// results).
type GateResult struct {
	Gate contract.GateRef
	// Disposition and Reason are the gate verdict: Reason is the raw gate.Reason.
	Disposition              Disposition
	Reason                   string
	RunID, RunAttempt, JobID string
}

// OracleResult is the oracle execution and the manifest and report it was judged on.
type OracleResult struct {
	Gate contract.GateRef
	// Disposition and Reason are the oracle verdict, and Observations and Differences its counts.
	Disposition              Disposition
	Reason                   oracle.Reason
	Observations             int
	Differences              int
	ManifestSHA256           string
	ReportSHA256             string
	RunID, RunAttempt, JobID string
}

// ExpandRef names the expand train a contract-phase change depends on.
type ExpandRef struct {
	Change string
	PR     int
	// Seq is the expand merge's train sequence number, union's ordering value.
	Seq           int
	MergeSHA      string
	Train         string
	Qualification string
	// RecordDigest is the [Record.Digest] of the expand change's record.
	RecordDigest string
}

// Record is the evidence of a declared change: what the owner approved, the declaration, the coverage disclosed and
// the gate and oracle results. WI-18 persists and audits it in the merge transaction. Every string is raw.
type Record struct {
	Forge string
	Repo  forge.RepoID
	// Change and PR name the change.
	Change string
	PR     int

	HeadSHA, BaselineSHA, CandidateSHA string
	PolicyRevision, InstallRevision    string

	Kind                             oracle.Kind
	Issue                            int
	AuthorizationID                  string
	ReleaseDefaults, CandidateConfig string
	Declaration                      Declaration
	DeclarationDigest                string
	Generation                       int
	Coverage                         Coverage
	ImpactRevision, RecoveryRevision string
	// ApprovalRevision is the [review.ApprovalManifest] digest review puts in authz.Target.Revision.
	ApprovalRevision string
	// Disposition is the decision's disposition when the record was made.
	Disposition  Disposition
	Gates        []GateResult
	Oracles      []OracleResult
	DetectionRan bool
	// Isolation is the independent isolation finding, or nil.
	Isolation *IsolationEvidence
	Expand    *ExpandRef
	// ContractTrain is the train the contract phase was assigned to, or "" when none or not a contract phase.
	ContractTrain string
	// ContractSeq is the sequence number of the contract phase's assignment, or 0 when none.
	ContractSeq int
}

// ErrNotExpandRecord means a record is not a well-formed expand record. Its text is fixed: no record string is echoed.
var ErrNotExpandRecord = errors.New("nonswitch: the record is not a well-formed expand record")

// CheckExpand checks, from the record alone, that it is a well-formed expand-phase record: a passing record of a
// named change and PR, whose declaration is valid, is for that change and PR, is the one the record's digest and
// approval revision cover, and is the expand phase of a migration (PIP-9, SEC-1). It says nothing about whether the
// factory made the record: that needs the factory's own persisted copy.
func (r Record) CheckExpand() error {
	m := r.Declaration.Migration
	switch {
	case m == nil || m.Phase != PhaseExpand,
		r.Change == "" || r.PR < 1,
		r.Declaration.Validate() != nil,
		r.Declaration.Change != r.Change, r.Declaration.PR != r.PR,
		r.DeclarationDigest != r.Declaration.Digest(),
		r.Disposition != Pass, r.Generation < 1,
		!fullSHA.MatchString(r.HeadSHA), !fullSHA.MatchString(r.CandidateSHA), !fullSHA.MatchString(r.BaselineSHA),
		r.BaselineSHA == r.CandidateSHA,
		r.ApprovalRevision != expectedApprovalRevision(&r):
		return ErrNotExpandRecord
	}
	return nil
}

type jsonGateRef struct {
	ProducerID       string `json:"producerId"`
	WorkflowID       string `json:"workflowId"`
	WorkflowRevision string `json:"workflowRevision"`
	CheckID          string `json:"checkId"`
}

func gateRefJSON(g contract.GateRef) jsonGateRef {
	return jsonGateRef{g.ProducerID, string(g.WorkflowID), g.WorkflowRevision, g.CheckID}
}

func gateKey(g contract.GateRef) [4]string {
	return [4]string{g.ProducerID, string(g.WorkflowID), g.WorkflowRevision, g.CheckID}
}

type jsonGateResult struct {
	Gate        jsonGateRef `json:"gate"`
	Disposition string      `json:"disposition"`
	Reason      string      `json:"reason"`
	RunID       string      `json:"runId"`
	RunAttempt  string      `json:"runAttempt"`
	JobID       string      `json:"jobId"`
}

type jsonOracleResult struct {
	Gate           jsonGateRef `json:"gate"`
	Disposition    string      `json:"disposition"`
	Reason         string      `json:"reason"`
	Observations   int         `json:"observations"`
	Differences    int         `json:"differences"`
	ManifestSHA256 string      `json:"manifestSha256"`
	ReportSHA256   string      `json:"reportSha256"`
	RunID          string      `json:"runId"`
	RunAttempt     string      `json:"runAttempt"`
	JobID          string      `json:"jobId"`
}

type jsonIsolation struct {
	HeadSHA           string `json:"headSha"`
	DeclarationDigest string `json:"declarationDigest"`
	Attester          string `json:"attester"`
	Isolated          bool   `json:"isolated"`
}

type jsonExpand struct {
	Change        string `json:"change"`
	PR            int    `json:"pr"`
	Seq           int    `json:"seq"`
	MergeSHA      string `json:"mergeSha"`
	Train         string `json:"train"`
	Qualification string `json:"qualification"`
	RecordDigest  string `json:"recordDigest"`
}

// sortedGates returns the gate results sorted by gate, run, attempt and job, never nil.
func sortedGates(in []GateResult) []GateResult {
	out := slices.Clone(in)
	if out == nil {
		out = []GateResult{}
	}
	slices.SortFunc(out, func(a, b GateResult) int {
		return cmp.Or(compareGateRefKey(gateKey(a.Gate), gateKey(b.Gate)), cmp.Compare(a.RunID, b.RunID),
			cmp.Compare(a.RunAttempt, b.RunAttempt), cmp.Compare(a.JobID, b.JobID),
			cmp.Compare(a.Disposition, b.Disposition), cmp.Compare(a.Reason, b.Reason))
	})
	return out
}

// sortedOracles returns the oracle results sorted like the gate results, never nil.
func sortedOracles(in []OracleResult) []OracleResult {
	out := slices.Clone(in)
	if out == nil {
		out = []OracleResult{}
	}
	slices.SortFunc(out, func(a, b OracleResult) int {
		return cmp.Or(compareGateRefKey(gateKey(a.Gate), gateKey(b.Gate)), cmp.Compare(a.RunID, b.RunID),
			cmp.Compare(a.RunAttempt, b.RunAttempt), cmp.Compare(a.JobID, b.JobID),
			cmp.Compare(a.ManifestSHA256, b.ManifestSHA256), cmp.Compare(a.ReportSHA256, b.ReportSHA256),
			cmp.Compare(a.Disposition, b.Disposition), cmp.Compare(a.Reason, b.Reason),
			cmp.Compare(a.Observations, b.Observations), cmp.Compare(a.Differences, b.Differences))
	})
	return out
}

// Digest returns "sha256:" and the hex digest of every field of the record, under its own domain. Lists whose order
// carries no meaning are sorted, so the order the caller listed them in does not matter.
func (r Record) Digest() string {
	gates := sortedGates(r.Gates)
	jg := make([]jsonGateResult, len(gates))
	for i := range gates {
		g := &gates[i]
		jg[i] = jsonGateResult{gateRefJSON(g.Gate), string(g.Disposition), g.Reason, g.RunID, g.RunAttempt, g.JobID}
	}
	oracles := sortedOracles(r.Oracles)
	jo := make([]jsonOracleResult, len(oracles))
	for i := range oracles {
		o := &oracles[i]
		jo[i] = jsonOracleResult{
			gateRefJSON(o.Gate), string(o.Disposition), string(o.Reason), o.Observations, o.Differences,
			o.ManifestSHA256, o.ReportSHA256, o.RunID, o.RunAttempt, o.JobID,
		}
	}
	var ex *jsonExpand
	if e := r.Expand; e != nil {
		ex = &jsonExpand{e.Change, e.PR, e.Seq, e.MergeSHA, e.Train, e.Qualification, e.RecordDigest}
	}
	var iso *jsonIsolation
	if i := r.Isolation; i != nil {
		iso = &jsonIsolation{i.HeadSHA, i.DeclarationDigest, i.Attester, i.Isolated}
	}
	d := &r.Declaration
	return "sha256:" + hexSum(canonical(recordDomain, struct {
		Forge             string             `json:"forge"`
		Repo              string             `json:"repo"`
		Change            string             `json:"change"`
		PR                int                `json:"pr"`
		HeadSHA           string             `json:"headSha"`
		BaselineSHA       string             `json:"baselineSha"`
		CandidateSHA      string             `json:"candidateSha"`
		PolicyRevision    string             `json:"policyRevision"`
		InstallRevision   string             `json:"installRevision"`
		Kind              string             `json:"kind"`
		Issue             int                `json:"issue"`
		AuthorizationID   string             `json:"authorizationId"`
		ReleaseDefaults   string             `json:"releaseDefaults"`
		CandidateConfig   string             `json:"candidateConfig"`
		Declaration       declarationJSON    `json:"declaration"`
		DeclarationDigest string             `json:"declarationDigest"`
		Generation        int                `json:"generation"`
		Coverage          jsonCoverage       `json:"coverage"`
		ImpactRevision    string             `json:"impactRevision"`
		RecoveryRevision  string             `json:"recoveryRevision"`
		ApprovalRevision  string             `json:"approvalRevision"`
		Disposition       string             `json:"disposition"`
		Gates             []jsonGateResult   `json:"gates"`
		Oracles           []jsonOracleResult `json:"oracles"`
		DetectionRan      bool               `json:"detectionRan"`
		Isolation         *jsonIsolation     `json:"isolation"`
		Expand            *jsonExpand        `json:"expand"`
		ContractTrain     string             `json:"contractTrain"`
		ContractSeq       int                `json:"contractSeq"`
	}{
		r.Forge, string(r.Repo), r.Change, r.PR, r.HeadSHA, r.BaselineSHA, r.CandidateSHA, r.PolicyRevision,
		r.InstallRevision, string(r.Kind), r.Issue, r.AuthorizationID, r.ReleaseDefaults, r.CandidateConfig,
		d.json(), r.DeclarationDigest, r.Generation, coverageJSON(r.Coverage), r.ImpactRevision, r.RecoveryRevision,
		r.ApprovalRevision, string(r.Disposition), jg, jo, r.DetectionRan, iso, ex, r.ContractTrain, r.ContractSeq,
	}))
}
