// Copyright 2026 The Lightsout Authors
// SPDX-License-Identifier: Apache-2.0

package fix

import (
	"crypto/ed25519"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json/v2"
	"errors"
	"fmt"
	"slices"
	"strings"

	"github.com/elliott-davis/lightsout/internal/oracle"
	"github.com/elliott-davis/lightsout/internal/yamlsafe"
)

// Names and limits of the reproducer report (INT-17). It is a second artifact of the oracle job's run attempt, signed
// by the oracle harness key under its own domain, so the oracle's report signature can never stand for it.
const (
	// ReproducerArtifactName is the name of the report among the oracle job's artifacts.
	ReproducerArtifactName = "lightsout-reproducer-report"
	// ReproducerSignatureName is the name of the harness signature over the report.
	ReproducerSignatureName = "lightsout-reproducer-report.sig"
	// ReproducerSchema is the schema member of a report.
	ReproducerSchema = "lightsout.reproducer/v1"
	// reproducerDomain prefixes the signed message: domain, then the SHA-256 of the report bytes.
	reproducerDomain = "lightsout.reproducer-report/v1\x00"
	// MaxReproducerReport is the largest accepted report in bytes.
	MaxReproducerReport = 64 << 10

	maxEvidence = 16
	escapeLimit = 200
)

// Test results a report states.
const (
	ResultPassed = "passed"
	ResultFailed = "failed"
	ResultError  = "error"
	resultSkip   = "skipped"
	resultNotRun = "not-run"
)

// ReproducerReport is the JSON the harness signs. Every member is required (a missing or empty one is an error), and an
// unknown or duplicate member is an error. The overlay is the set of candidate files placed onto the baseline checkout: exactly the reproducer
// file. A build or load failure is reported as "error", never as "failed".
type ReproducerReport struct {
	Schema         string   `json:"schema"`
	Repo           string   `json:"repo"`
	Job            JobRef   `json:"job"`
	BaselineSHA    string   `json:"baselineSHA"`
	CandidateSHA   string   `json:"candidateSHA"`
	OracleRevision string   `json:"oracleRevision"`
	Configs        Configs  `json:"configs"`
	Overlay        []string `json:"overlay"`
	Test           TestRef  `json:"test"`
	Baseline       Outcome  `json:"baseline"`
	Candidate      Outcome  `json:"candidate"`
}

// JobRef identifies the oracle job's execution, as the gate decision does.
type JobRef struct {
	RunID      string `json:"runId"`
	RunAttempt string `json:"runAttempt"`
	JobID      string `json:"jobId"`
}

// Configs are the config digests the harness loaded at the baseline and the candidate.
type Configs struct {
	Baseline  string `json:"baseline"`
	Candidate string `json:"candidate"`
}

// TestRef names the reproducer and the digest of its file at the candidate.
type TestRef struct {
	Path   string `json:"path"`
	Name   string `json:"name"`
	SHA256 string `json:"sha256"`
}

// Outcome is the result of running the reproducer: passed, failed, error, skipped or not-run.
type Outcome struct {
	Result string `json:"result"`
}

// SignReproducerReport returns the signature artifact content for report, to be uploaded as
// [ReproducerSignatureName]. It is the harness's side of [EvaluateReproducer].
func SignReproducerReport(keyID string, key ed25519.PrivateKey, report []byte) ([]byte, error) {
	sig, err := oracle.SignHarnessArtifact(reproducerDomain, keyID, key, report)
	if err != nil {
		return nil, fmt.Errorf("sign reproducer report: %w", err)
	}
	return sig, nil
}

// ReproducerInput is what the caller fetched: the artifacts of the oracle job's run attempt, the registered harness
// keys, and the SHA-256 (hex) of the reproducer file at the candidate.
type ReproducerInput struct {
	Artifacts      []oracle.Artifact
	HarnessKeys    map[string]oracle.HarnessKey
	TestFileSHA256 string
}

// Reason says why the reproducer check did not pass. It is empty on a pass.
type Reason string

// Reasons of [ReproducerDecision].
const (
	ReasonNone                Reason = ""
	ReasonInvalidInput        Reason = "invalid-input"
	ReasonComparisonNotPass   Reason = "comparison-not-pass"
	ReasonReportMissing       Reason = "report-missing"
	ReasonReportAmbiguous     Reason = "report-ambiguous"
	ReasonReportUnbound       Reason = "report-unbound"
	ReasonReportUnsigned      Reason = "report-unsigned"
	ReasonReportMalformed     Reason = "report-malformed"
	ReasonTestMismatch        Reason = "test-mismatch"
	ReasonNotRedOnBaseline    Reason = "not-red-on-baseline"
	ReasonNotGreenOnCandidate Reason = "not-green-on-candidate"
	// ReasonDeltaUnobserved: the oracle comparison showed no difference, or fewer than the record authorized. Every
	// authorized delta of a fix must be observed (INT-10, INT-17).
	ReasonDeltaUnobserved Reason = "delta-unobserved"
)

// ReproducerDecision is the verdict of [EvaluateReproducer]. Evidence lines are escaped for control characters but
// not for Markdown: render them in a code span. The other fields are bindings to store and audit.
type ReproducerDecision struct {
	Disposition oracle.Disposition
	// Reason is empty on a pass.
	Reason Reason
	// Evidence holds escaped detail lines, at most 16.
	Evidence []string
	// RunID, RunAttempt and JobID are the oracle execution the report was bound to.
	RunID, RunAttempt, JobID string
	// ReportSHA256 is the digest of the report, set once the artifact matched its bytes, and KeyID the harness key
	// that signed it, set once the signature verified.
	ReportSHA256 string
	KeyID        string
}

func (d *ReproducerDecision) failf(disp oracle.Disposition, reason Reason, format string, args ...any) {
	d.Disposition, d.Reason = disp, reason
	if len(d.Evidence) < maxEvidence {
		d.Evidence = append(d.Evidence, yamlsafe.Escape(fmt.Sprintf(format, args...), escapeLimit))
	}
}

// EvaluateReproducer checks that the reproducer test the fix declares fails on the baseline and passes on the
// candidate, as the oracle harness observed it (INT-17). It binds the report to the oracle comparison od of the same
// fix authorization, so a report from another run, another pair of commits or another test never counts. The first
// failing step decides:
//
//  1. invalid input: an empty authorization ID, an invalid reproducer, a TestFileSHA256 that is not 64 hex digits,
//     no harness keys, or an oracle decision that is not for this fix authorization (kind, ID, repo, issue, policy
//     revision).
//  2. comparison-not-pass: the oracle decision did not pass, or has no single passing result for the pinned oracle,
//     revision and case manifest. Pending and error mirror; everything else is blocked. The decision may carry
//     results for several oracles, and a result for an oracle the authorization does not target passes with
//     UnusedDeltas 0 when it shows no difference, so only the single passing result for the authorized oracle,
//     revision and case manifest is evidence.
//  3. delta-unobserved: the result shows no difference, or leaves an authorized delta unused. Every authorized delta
//     of a fix must be observed.
//  4. exactly one report and one signature artifact.
//  5. the report's bytes match its artifact digest.
//  6. the harness signature verifies under the reproducer domain, before the report is parsed.
//  7. the report parses strictly.
//  8. the report names this repo, this oracle job execution, both commits, the oracle revision and the configs the
//     oracle result loaded.
//  9. the test is the reproducer, its file digest is the one the caller computed, and the overlay is exactly that file.
//  10. the baseline result is exactly "failed" and the candidate's exactly "passed". An error, a skip and a test that
//     did not run are neither.
func EvaluateReproducer(auth oracle.FixAuthorization, rep Reproducer, od oracle.Decision, in ReproducerInput) ReproducerDecision {
	d := ReproducerDecision{Disposition: oracle.Pass}
	if bad := invalidInput(auth, rep, od, in); bad != "" {
		d.failf(oracle.Error, ReasonInvalidInput, "%s", bad)
		return d
	}
	res, ok := matchingResult(auth, od)
	if !ok {
		disp := oracle.Blocked
		if od.Disposition == oracle.Pending || od.Disposition == oracle.Error {
			disp = od.Disposition
		}
		d.failf(disp, ReasonComparisonNotPass, "the oracle comparison did not pass for the authorized oracle")
		return d
	}
	if res.Differences == 0 || res.UnusedDeltas != 0 {
		unused := res.UnusedDeltas
		if res.Differences == 0 {
			unused = len(auth.Deltas)
		}
		d.failf(oracle.Blocked, ReasonDeltaUnobserved, "%d of %d authorized deltas were not observed", unused, len(auth.Deltas))
		return d
	}
	d.RunID, d.RunAttempt, d.JobID = res.RunID, res.RunAttempt, res.JobID
	report, sig, ok := findArtifacts(&d, in.Artifacts)
	if !ok {
		return d
	}
	if len(report.Bytes) > MaxReproducerReport {
		d.failf(oracle.Error, ReasonReportMalformed, "report is %d bytes, the limit is %d", len(report.Bytes), MaxReproducerReport)
		return d
	}
	sum := sha256.Sum256(report.Bytes)
	if hex.EncodeToString(sum[:]) != report.SHA256 {
		d.failf(oracle.Blocked, ReasonReportUnbound, "report bytes do not match the artifact digest")
		return d
	}
	d.ReportSHA256 = report.SHA256
	keyID, err := oracle.VerifyHarnessSignature(sig, report.Bytes, reproducerDomain, in.HarnessKeys, od.Repo, auth.Oracle)
	switch {
	case err == nil:
		d.KeyID = keyID
	case errors.Is(err, oracle.ErrSignatureMalformed):
		d.failf(oracle.Error, ReasonReportMalformed, "%s", err.Error())
		return d
	case errors.Is(err, oracle.ErrSignatureUnbound):
		d.failf(oracle.Blocked, ReasonReportUnbound, "%s", err.Error())
		return d
	default:
		d.failf(oracle.Blocked, ReasonReportUnsigned, "%s", err.Error())
		return d
	}
	r, err := parseReproducerReport(report.Bytes)
	if err != nil {
		d.failf(oracle.Error, ReasonReportMalformed, "%v", err)
		return d
	}
	if what := bindingMismatch(r, auth, od, res); what != "" {
		d.failf(oracle.Blocked, ReasonReportUnbound, "report does not match the oracle comparison: %s", what)
		return d
	}
	if r.Test.Path != rep.Path || r.Test.Name != rep.Name || r.Test.SHA256 != in.TestFileSHA256 ||
		!slices.Equal(r.Overlay, []string{rep.Path}) {
		d.failf(oracle.Blocked, ReasonTestMismatch, "the report's test, file digest or overlay is not the reproducer")
		return d
	}
	if r.Baseline.Result != ResultFailed {
		d.failf(oracle.Blocked, ReasonNotRedOnBaseline, "the reproducer's result on the baseline is %s, want %s", r.Baseline.Result, ResultFailed)
		return d
	}
	if r.Candidate.Result != ResultPassed {
		d.failf(oracle.Blocked, ReasonNotGreenOnCandidate, "the reproducer's result on the candidate is %s, want %s", r.Candidate.Result, ResultPassed)
		return d
	}
	return d
}

func invalidInput(auth oracle.FixAuthorization, rep Reproducer, od oracle.Decision, in ReproducerInput) string {
	switch {
	case auth.ID == "":
		return "the authorization has no ID"
	case auth.ContractRevision == "" || auth.Issue <= 0 || auth.Repo == "" ||
		auth.Oracle.ProducerID == "" || auth.Oracle.WorkflowID == "" || auth.Oracle.CheckID == "":
		return "the authorization is not bound to a policy revision, repository, issue and oracle"
	case !hex64.MatchString(auth.CaseManifest) || !hex4064.MatchString(auth.OracleRevision) ||
		len(auth.Deltas) < 1 || len(auth.Deltas) > MaxDeltas:
		return "the authorization is not bound to an oracle revision, case manifest and deltas"
	case !validReproducerPath(rep.Path) || !printable(rep.Name, maxSymbol):
		return "the reproducer is invalid"
	case !hex64.MatchString(in.TestFileSHA256):
		return "the test file digest is not 64 hex digits"
	case len(in.HarnessKeys) == 0:
		return "no harness keys"
	case od.Kind != oracle.KindFix:
		return "the oracle decision is not for a fix"
	case od.AuthorizationID != auth.ID:
		return "the oracle decision is for another authorization"
	case od.Repo != auth.Repo:
		return "the oracle decision is for another repository"
	case od.Issue != auth.Issue:
		return "the oracle decision is for another issue"
	case od.PolicyRevision != auth.ContractRevision:
		return "the oracle decision is for another policy revision"
	}
	return ""
}

// matchingResult returns the one passing oracle result for the pinned oracle, if the decision passed.
func matchingResult(auth oracle.FixAuthorization, od oracle.Decision) (oracle.Result, bool) {
	if od.Disposition != oracle.Pass {
		return oracle.Result{}, false
	}
	var found oracle.Result
	n := 0
	for i := range od.Oracles {
		r := &od.Oracles[i]
		if r.Gate.Key() == auth.Oracle && r.Gate.WorkflowRevision == auth.OracleRevision && r.ManifestSHA256 == auth.CaseManifest {
			found = *r
			n++
		}
	}
	return found, n == 1 && found.Disposition == oracle.Pass
}

func findArtifacts(d *ReproducerDecision, arts []oracle.Artifact) (report, sig oracle.Artifact, ok bool) {
	pick := func(name string) (oracle.Artifact, bool) {
		var found []oracle.Artifact
		for _, a := range arts {
			if a.Name == name {
				found = append(found, a)
			}
		}
		switch len(found) {
		case 1:
			return found[0], true
		case 0:
			d.failf(oracle.Blocked, ReasonReportMissing, "no artifact named %s", name)
		default:
			d.failf(oracle.Blocked, ReasonReportAmbiguous, "%d artifacts named %s", len(found), name)
		}
		return oracle.Artifact{}, false
	}
	if report, ok = pick(ReproducerArtifactName); !ok {
		return report, sig, false
	}
	if sig, ok = pick(ReproducerSignatureName); !ok {
		return report, sig, false
	}
	return report, sig, true
}

// parseReproducerReport reads a report strictly and checks its enumerations.
func parseReproducerReport(data []byte) (*ReproducerReport, error) {
	var r ReproducerReport
	if err := json.Unmarshal(data, &r, json.RejectUnknownMembers(true)); err != nil {
		return nil, errors.New("reproducer report: malformed, or a member is missing, unknown or duplicated")
	}
	if r.Schema != ReproducerSchema {
		return nil, errors.New("reproducer report: unsupported schema")
	}
	strs := []string{
		r.Repo, r.Job.RunID, r.Job.RunAttempt, r.Job.JobID, r.BaselineSHA, r.CandidateSHA, r.OracleRevision,
		r.Configs.Baseline, r.Configs.Candidate, r.Test.Path, r.Test.Name, r.Test.SHA256,
	}
	strs = append(strs, r.Overlay...)
	for _, s := range strs {
		if strings.ContainsRune(s, 0) {
			return nil, errors.New("reproducer report: a string holds a NUL")
		}
		if s == "" {
			return nil, errors.New("reproducer report: a member is missing or empty")
		}
	}
	if r.Overlay == nil {
		return nil, errors.New("reproducer report: a member is missing or empty")
	}
	for _, res := range []string{r.Baseline.Result, r.Candidate.Result} {
		if !slices.Contains([]string{ResultPassed, ResultFailed, ResultError, resultSkip, resultNotRun}, res) {
			return nil, errors.New("reproducer report: unknown result")
		}
	}
	return &r, nil
}

// bindingMismatch names the first binding of the report that is not the oracle comparison's, or returns "".
func bindingMismatch(r *ReproducerReport, auth oracle.FixAuthorization, od oracle.Decision, res oracle.Result) string {
	switch {
	case r.Repo != string(od.Repo):
		return "repo"
	case r.Job.RunID != res.RunID || r.Job.RunAttempt != res.RunAttempt || r.Job.JobID != res.JobID:
		return "job"
	case r.BaselineSHA != od.BaselineSHA:
		return "baselineSHA"
	case r.CandidateSHA != od.CandidateSHA:
		return "candidateSHA"
	case r.OracleRevision != auth.OracleRevision:
		return "oracleRevision"
	case r.Configs.Baseline != res.LoadedBaseline || r.Configs.Candidate != res.LoadedCandidate:
		return "configs"
	}
	return ""
}
