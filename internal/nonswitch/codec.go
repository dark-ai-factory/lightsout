// Copyright 2026 The Lightsout Authors
// SPDX-License-Identifier: Apache-2.0

package nonswitch

import (
	"bytes"
	"encoding/json"
	jsonv2 "encoding/json/v2"
	"errors"

	"github.com/elliott-davis/lightsout/internal/contract"
	"github.com/elliott-davis/lightsout/internal/forge"
	"github.com/elliott-davis/lightsout/internal/oracle"
)

// ErrBadRecord means stored record bytes are not exactly one record. Its text is fixed: no record string is echoed.
var ErrBadRecord = errors.New("nonswitch: the stored record is malformed")

// The wire types mirror [Record] faithfully: every field, in the order given, without sorting. They are not the
// [Record.Digest] projection, which sorts and renames. Callers compare [Record.Digest], never bytes: a JSONB column
// reorders keys.
type wireGateRef struct {
	ProducerID       string `json:"producer_id"`
	WorkflowID       string `json:"workflow_id"`
	WorkflowRevision string `json:"workflow_revision"`
	CheckID          string `json:"check_id"`
}

type wireGate struct {
	Gate        wireGateRef `json:"gate"`
	Disposition string      `json:"disposition"`
	Reason      string      `json:"reason"`
	RunID       string      `json:"run_id"`
	RunAttempt  string      `json:"run_attempt"`
	JobID       string      `json:"job_id"`
}

type wireOracle struct {
	Gate           wireGateRef `json:"gate"`
	Disposition    string      `json:"disposition"`
	Reason         string      `json:"reason"`
	Observations   int         `json:"observations"`
	Differences    int         `json:"differences"`
	ManifestSHA256 string      `json:"manifest_sha256"`
	ReportSHA256   string      `json:"report_sha256"`
	RunID          string      `json:"run_id"`
	RunAttempt     string      `json:"run_attempt"`
	JobID          string      `json:"job_id"`
}

type wireGap struct {
	Path    string   `json:"path"`
	Missing []string `json:"missing"`
}

type wireMigration struct {
	ID    string `json:"id"`
	Phase string `json:"phase"`
}

type wireDeclaration struct {
	Change        string         `json:"change"`
	PR            int            `json:"pr"`
	Category      string         `json:"category"`
	Rationale     string         `json:"rationale"`
	Paths         []string       `json:"paths"`
	Effects       []string       `json:"effects"`
	Callers       []string       `json:"callers"`
	RolloutOrder  []string       `json:"rollout_order"`
	RecoveryKind  string         `json:"recovery_kind"`
	RecoverySteps []string       `json:"recovery_steps"`
	Migration     *wireMigration `json:"migration"`
}

type wireIsolation struct {
	HeadSHA           string `json:"head_sha"`
	DeclarationDigest string `json:"declaration_digest"`
	Attester          string `json:"attester"`
	Isolated          bool   `json:"isolated"`
}

type wireExpand struct {
	Change        string `json:"change"`
	PR            int    `json:"pr"`
	Seq           int    `json:"seq"`
	MergeSHA      string `json:"merge_sha"`
	Train         string `json:"train"`
	Qualification string `json:"qualification"`
	RecordDigest  string `json:"record_digest"`
}

type wireRecord struct {
	Forge             string          `json:"forge"`
	Repo              string          `json:"repo"`
	Change            string          `json:"change"`
	PR                int             `json:"pr"`
	HeadSHA           string          `json:"head_sha"`
	BaselineSHA       string          `json:"baseline_sha"`
	CandidateSHA      string          `json:"candidate_sha"`
	PolicyRevision    string          `json:"policy_revision"`
	InstallRevision   string          `json:"install_revision"`
	Kind              string          `json:"kind"`
	Issue             int             `json:"issue"`
	AuthorizationID   string          `json:"authorization_id"`
	ReleaseDefaults   string          `json:"release_defaults"`
	CandidateConfig   string          `json:"candidate_config"`
	Declaration       wireDeclaration `json:"declaration"`
	DeclarationDigest string          `json:"declaration_digest"`
	Generation        int             `json:"generation"`
	CoverageReasons   []string        `json:"coverage_reasons"`
	CoverageGaps      []wireGap       `json:"coverage_gaps"`
	ImpactRevision    string          `json:"impact_revision"`
	RecoveryRevision  string          `json:"recovery_revision"`
	ApprovalRevision  string          `json:"approval_revision"`
	Disposition       string          `json:"disposition"`
	Gates             []wireGate      `json:"gates"`
	Oracles           []wireOracle    `json:"oracles"`
	DetectionRan      bool            `json:"detection_ran"`
	Isolation         *wireIsolation  `json:"isolation"`
	Expand            *wireExpand     `json:"expand"`
	ContractTrain     string          `json:"contract_train"`
	ContractSeq       int             `json:"contract_seq"`
}

func toWireRef(g contract.GateRef) wireGateRef {
	return wireGateRef{g.ProducerID, string(g.WorkflowID), g.WorkflowRevision, g.CheckID}
}

func fromWireRef(g wireGateRef) contract.GateRef {
	return contract.GateRef{
		ProducerID: g.ProducerID, WorkflowID: contract.WorkflowID(g.WorkflowID), WorkflowRevision: g.WorkflowRevision,
		CheckID: g.CheckID,
	}
}

// EncodeRecord returns the JSON of a record, faithful to every field. It fails only for a record that cannot be
// marshalled.
func EncodeRecord(r Record) ([]byte, error) {
	d := &r.Declaration
	w := wireRecord{
		Forge: r.Forge, Repo: string(r.Repo), Change: r.Change, PR: r.PR, HeadSHA: r.HeadSHA,
		BaselineSHA: r.BaselineSHA, CandidateSHA: r.CandidateSHA, PolicyRevision: r.PolicyRevision,
		InstallRevision: r.InstallRevision, Kind: string(r.Kind), Issue: r.Issue, AuthorizationID: r.AuthorizationID,
		ReleaseDefaults: r.ReleaseDefaults, CandidateConfig: r.CandidateConfig,
		Declaration: wireDeclaration{
			Change: d.Change, PR: d.PR, Category: string(d.Category), Rationale: d.Rationale, Paths: d.Paths,
			Effects: d.Effects, Callers: d.Callers, RolloutOrder: d.RolloutOrder, RecoveryKind: string(d.Recovery.Kind),
			RecoverySteps: d.Recovery.Steps,
		},
		DeclarationDigest: r.DeclarationDigest, Generation: r.Generation, ImpactRevision: r.ImpactRevision,
		RecoveryRevision: r.RecoveryRevision, ApprovalRevision: r.ApprovalRevision, Disposition: string(r.Disposition),
		DetectionRan: r.DetectionRan, ContractTrain: r.ContractTrain, ContractSeq: r.ContractSeq,
	}
	if m := d.Migration; m != nil {
		w.Declaration.Migration = &wireMigration{m.ID, string(m.Phase)}
	}
	for _, x := range r.Coverage.Reasons {
		w.CoverageReasons = append(w.CoverageReasons, string(x))
	}
	for i := range r.Coverage.Gaps {
		g := &r.Coverage.Gaps[i]
		wg := wireGap{Path: g.Path}
		for _, m := range g.Missing {
			wg.Missing = append(wg.Missing, string(m))
		}
		w.CoverageGaps = append(w.CoverageGaps, wg)
	}
	for i := range r.Gates {
		g := &r.Gates[i]
		w.Gates = append(w.Gates, wireGate{toWireRef(g.Gate), string(g.Disposition), g.Reason, g.RunID, g.RunAttempt, g.JobID})
	}
	for i := range r.Oracles {
		o := &r.Oracles[i]
		w.Oracles = append(w.Oracles, wireOracle{
			toWireRef(o.Gate), string(o.Disposition), string(o.Reason), o.Observations, o.Differences,
			o.ManifestSHA256, o.ReportSHA256, o.RunID, o.RunAttempt, o.JobID,
		})
	}
	if i := r.Isolation; i != nil {
		w.Isolation = &wireIsolation{i.HeadSHA, i.DeclarationDigest, i.Attester, i.Isolated}
	}
	if e := r.Expand; e != nil {
		w.Expand = &wireExpand{e.Change, e.PR, e.Seq, e.MergeSHA, e.Train, e.Qualification, e.RecordDigest}
	}
	b, err := json.Marshal(w)
	if err != nil {
		return nil, ErrBadRecord
	}
	return b, nil
}

// DecodeRecord parses what [EncodeRecord] wrote, strictly, with encoding/json/v2: exactly one JSON object, no
// unknown member, no duplicate member, no member whose name differs in case, no trailing data and no wrong type. The error wraps [ErrBadRecord] and echoes nothing. Callers check [Record.Digest] against
// the digest they hold, never the bytes.
func DecodeRecord(b []byte) (Record, error) {
	if t := bytes.TrimSpace(b); len(t) == 0 || t[0] != '{' {
		return Record{}, ErrBadRecord
	}
	var w wireRecord
	if err := jsonv2.Unmarshal(b, &w, jsonv2.RejectUnknownMembers(true)); err != nil {
		return Record{}, ErrBadRecord
	}
	wd := &w.Declaration
	r := Record{
		Forge: w.Forge, Repo: forge.RepoID(w.Repo), Change: w.Change, PR: w.PR, HeadSHA: w.HeadSHA,
		BaselineSHA: w.BaselineSHA, CandidateSHA: w.CandidateSHA, PolicyRevision: w.PolicyRevision,
		InstallRevision: w.InstallRevision, Kind: oracle.Kind(w.Kind), Issue: w.Issue,
		AuthorizationID: w.AuthorizationID, ReleaseDefaults: w.ReleaseDefaults, CandidateConfig: w.CandidateConfig,
		Declaration: Declaration{
			Change: wd.Change, PR: wd.PR, Category: Category(wd.Category), Rationale: wd.Rationale, Paths: wd.Paths,
			Effects: wd.Effects, Callers: wd.Callers, RolloutOrder: wd.RolloutOrder,
			Recovery: Recovery{Kind: RecoveryKind(wd.RecoveryKind), Steps: wd.RecoverySteps},
		},
		DeclarationDigest: w.DeclarationDigest, Generation: w.Generation, ImpactRevision: w.ImpactRevision,
		RecoveryRevision: w.RecoveryRevision, ApprovalRevision: w.ApprovalRevision, Disposition: Disposition(w.Disposition),
		DetectionRan: w.DetectionRan, ContractTrain: w.ContractTrain, ContractSeq: w.ContractSeq,
	}
	if m := wd.Migration; m != nil {
		r.Declaration.Migration = &Migration{ID: m.ID, Phase: Phase(m.Phase)}
	}
	for _, x := range w.CoverageReasons {
		r.Coverage.Reasons = append(r.Coverage.Reasons, oracle.Reason(x))
	}
	for i := range w.CoverageGaps {
		g := &w.CoverageGaps[i]
		og := oracle.Gap{Path: g.Path}
		for _, m := range g.Missing {
			og.Missing = append(og.Missing, contract.Observable(m))
		}
		r.Coverage.Gaps = append(r.Coverage.Gaps, og)
	}
	for i := range w.Gates {
		g := &w.Gates[i]
		r.Gates = append(r.Gates, GateResult{
			Gate: fromWireRef(g.Gate), Disposition: Disposition(g.Disposition), Reason: g.Reason,
			RunID: g.RunID, RunAttempt: g.RunAttempt, JobID: g.JobID,
		})
	}
	for i := range w.Oracles {
		o := &w.Oracles[i]
		r.Oracles = append(r.Oracles, OracleResult{
			Gate: fromWireRef(o.Gate), Disposition: Disposition(o.Disposition), Reason: oracle.Reason(o.Reason),
			Observations: o.Observations, Differences: o.Differences, ManifestSHA256: o.ManifestSHA256,
			ReportSHA256: o.ReportSHA256, RunID: o.RunID, RunAttempt: o.RunAttempt, JobID: o.JobID,
		})
	}
	if i := w.Isolation; i != nil {
		r.Isolation = &IsolationEvidence{i.HeadSHA, i.DeclarationDigest, i.Attester, i.Isolated}
	}
	if e := w.Expand; e != nil {
		r.Expand = &ExpandRef{
			Change: e.Change, PR: e.PR, Seq: e.Seq, MergeSHA: e.MergeSHA, Train: e.Train,
			Qualification: e.Qualification, RecordDigest: e.RecordDigest,
		}
	}
	return r, nil
}
