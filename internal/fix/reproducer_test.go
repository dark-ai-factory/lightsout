// Copyright 2026 The Lightsout Authors
// SPDX-License-Identifier: Apache-2.0

package fix_test

import (
	"bytes"
	"crypto/ed25519"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"strings"
	"testing"

	"github.com/elliott-davis/lightsout/internal/contract"
	"github.com/elliott-davis/lightsout/internal/fix"
	"github.com/elliott-davis/lightsout/internal/gate"
	"github.com/elliott-davis/lightsout/internal/oracle"
)

const (
	baseSHA  = "bbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbb"
	candSHA  = "aaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaa"
	headSHA  = "cccccccccccccccccccccccccccccccccccccccc"
	cfgBase  = "sha256:0000000000000000000000000000000000000000000000000000000000000001"
	cfgCand  = "sha256:0000000000000000000000000000000000000000000000000000000000000002"
	keyID    = "harness-1"
	policyRv = "pol1"
)

func harnessKey(seed string) ed25519.PrivateKey {
	return ed25519.NewKeyFromSeed(bytes.Repeat([]byte(seed), ed25519.SeedSize)[:ed25519.SeedSize])
}

func sha(b []byte) string {
	s := sha256.Sum256(b)
	return hex.EncodeToString(s[:])
}

// rig is a passing reproducer check that a test then breaks one thing in.
type rig struct {
	t      *testing.T
	auth   oracle.FixAuthorization
	rep    fix.Reproducer
	od     oracle.Decision
	report fix.ReproducerReport
	raw    []byte // used instead of the report when set
	sigKey ed25519.PrivateKey
	keyID  string
	noSig  bool
	// extra artifacts and edits
	edit      func([]oracle.Artifact) []oracle.Artifact
	testSHA   string
	harnessKs map[string]oracle.HarnessKey
}

func newRig(t *testing.T) *rig {
	t.Helper()
	rec := goodRecord()
	r := &rig{t: t, rep: rec.Reproducer, sigKey: harnessKey("k"), keyID: keyID, testSHA: hexOf("7")}
	r.auth = oracle.FixAuthorization{
		ID: approvedA, Repo: repoID, Issue: 12, ContractRevision: policyRv,
		Oracle: rec.Oracle.Key(), OracleRevision: rev40, CaseManifest: manifestSHA,
		Deltas: []oracle.Delta{{Case: "c1", Boundary: "http-api", Record: "r1", Operation: "update", Field: "total", Before: 10.0, After: 10.01}},
	}
	r.od = oracle.Decision{
		Target:      gate.Target{Forge: "github", Repo: repoID, PR: 7, HeadSHA: headSHA, CandidateSHA: candSHA},
		BaselineSHA: baseSHA, PolicyRevision: policyRv, Kind: oracle.KindFix, Issue: 12, AuthorizationID: approvedA,
		Disposition: oracle.Pass,
		Oracles: []oracle.Result{{
			Gate: rec.Oracle, Disposition: oracle.Pass, Observations: 1, Differences: 1, RunID: "run1", RunAttempt: "1", JobID: "job1", ManifestSHA256: manifestSHA,
			LoadedBaseline: cfgBase, LoadedCandidate: cfgCand,
		}},
	}
	r.report = fix.ReproducerReport{
		Schema: fix.ReproducerSchema, Repo: repoID, Job: fix.JobRef{RunID: "run1", RunAttempt: "1", JobID: "job1"},
		BaselineSHA: baseSHA, CandidateSHA: candSHA, OracleRevision: rev40,
		Configs: fix.Configs{Baseline: cfgBase, Candidate: cfgCand}, Overlay: []string{rec.Reproducer.Path},
		Test:     fix.TestRef{Path: rec.Reproducer.Path, Name: rec.Reproducer.Name, SHA256: r.testSHA},
		Baseline: fix.Outcome{Result: fix.ResultFailed}, Candidate: fix.Outcome{Result: fix.ResultPassed},
	}
	return r
}

func (r *rig) eval() fix.ReproducerDecision {
	r.t.Helper()
	data := r.raw
	if data == nil {
		var err error
		if data, err = json.Marshal(r.report); err != nil {
			r.t.Fatal(err)
		}
	}
	arts := []oracle.Artifact{{Name: fix.ReproducerArtifactName, SHA256: sha(data), Bytes: data}}
	if !r.noSig {
		sig, err := fix.SignReproducerReport(r.keyID, r.sigKey, data)
		if err != nil {
			r.t.Fatal(err)
		}
		arts = append(arts, oracle.Artifact{Name: fix.ReproducerSignatureName, SHA256: sha(sig), Bytes: sig})
	}
	if r.edit != nil {
		arts = r.edit(arts)
	}
	keys := r.harnessKs
	if keys == nil {
		keys = map[string]oracle.HarnessKey{keyID: {
			Public: ed25519.PublicKey(harnessKey("k")[ed25519.SeedSize:]), Repo: repoID, Oracle: r.auth.Oracle,
		}}
	}
	return fix.EvaluateReproducer(r.auth, r.rep, r.od, fix.ReproducerInput{Artifacts: arts, HarnessKeys: keys, TestFileSHA256: r.testSHA})
}

func wantRepro(t *testing.T, d fix.ReproducerDecision, disp oracle.Disposition, reason fix.Reason) {
	t.Helper()
	if d.Disposition != disp || d.Reason != reason {
		t.Errorf("decision = %v %q (%v), want %v %q", d.Disposition, d.Reason, d.Evidence, disp, reason)
	}
}

func TestEvaluateReproducer_RedThenGreenPasses(t *testing.T) { // INT-17
	t.Parallel()
	r := newRig(t)
	d := r.eval()
	wantRepro(t, d, oracle.Pass, fix.ReasonNone)
	if d.RunID != "run1" || d.RunAttempt != "1" || d.JobID != "job1" || d.KeyID != keyID || len(d.ReportSHA256) != 64 {
		t.Errorf("bindings = %+v", d)
	}
}

func TestEvaluateReproducer_BindsOracleDecision(t *testing.T) { // INT-17, PIP-13, SEC-1
	t.Parallel()
	resign := func(r *rig, mod func(*fix.ReproducerReport)) {
		mod(&r.report)
	}
	tests := []struct {
		name   string
		mod    func(*rig)
		disp   oracle.Disposition
		reason fix.Reason
	}{
		// 1. invalid input
		{"empty authorization ID", func(r *rig) { r.auth.ID = "" }, oracle.Error, fix.ReasonInvalidInput},
		// SEC-11: a blank authorization must not match a blank decision.
		{"blank policy revision on both sides", func(r *rig) { r.auth.ContractRevision, r.od.PolicyRevision = "", "" }, oracle.Error, fix.ReasonInvalidInput},
		{"zero issue on both sides", func(r *rig) { r.auth.Issue, r.od.Issue = 0, 0 }, oracle.Error, fix.ReasonInvalidInput},
		{"blank repository on both sides", func(r *rig) { r.auth.Repo, r.od.Repo = "", "" }, oracle.Error, fix.ReasonInvalidInput},
		{"zero oracle key", func(r *rig) { r.auth.Oracle = contract.GateKey{} }, oracle.Error, fix.ReasonInvalidInput},
		// INT-10, SEC-11: the authorization must be bound to an oracle revision, case manifest and deltas.
		{"blank case manifest on both sides", func(r *rig) { r.auth.CaseManifest, r.od.Oracles[0].ManifestSHA256 = "", "" }, oracle.Error, fix.ReasonInvalidInput},
		{"blank oracle revision on both sides", func(r *rig) { r.auth.OracleRevision, r.od.Oracles[0].Gate.WorkflowRevision = "", "" }, oracle.Error, fix.ReasonInvalidInput},
		{"no deltas and nothing unused", func(r *rig) {
			r.auth.Deltas = nil
			r.od.Oracles[0].Differences, r.od.Oracles[0].UnusedDeltas = 1, 0
		}, oracle.Error, fix.ReasonInvalidInput},
		{"oracle key without a check ID", func(r *rig) { r.auth.Oracle.CheckID = "" }, oracle.Error, fix.ReasonInvalidInput},
		{"invalid reproducer", func(r *rig) { r.rep.Name = "" }, oracle.Error, fix.ReasonInvalidInput},
		{"test digest not hex", func(r *rig) { r.testSHA = "abc" }, oracle.Error, fix.ReasonInvalidInput},
		{"no keys", func(r *rig) { r.harnessKs = map[string]oracle.HarnessKey{} }, oracle.Error, fix.ReasonInvalidInput},
		{"oracle decision for a feature", func(r *rig) { r.od.Kind = oracle.KindFeatureDark }, oracle.Error, fix.ReasonInvalidInput},
		{"oracle decision for another authorization", func(r *rig) { r.od.AuthorizationID = hexOf("9") }, oracle.Error, fix.ReasonInvalidInput},
		{"oracle decision for another repo", func(r *rig) { r.od.Repo = "acme/other" }, oracle.Error, fix.ReasonInvalidInput},
		{"oracle decision for another issue", func(r *rig) { r.od.Issue = 13 }, oracle.Error, fix.ReasonInvalidInput},
		{"oracle decision for another policy", func(r *rig) { r.od.PolicyRevision = "pol2" }, oracle.Error, fix.ReasonInvalidInput},
		// 2. the comparison must have passed for the pinned oracle
		{"oracle blocked", func(r *rig) { r.od.Disposition = oracle.Blocked }, oracle.Blocked, fix.ReasonComparisonNotPass},
		{"oracle pending", func(r *rig) { r.od.Disposition = oracle.Pending }, oracle.Pending, fix.ReasonComparisonNotPass},
		{"oracle error", func(r *rig) { r.od.Disposition = oracle.Error }, oracle.Error, fix.ReasonComparisonNotPass},
		{"no oracle results", func(r *rig) { r.od.Oracles = nil }, oracle.Blocked, fix.ReasonComparisonNotPass},
		{"another oracle revision", func(r *rig) { r.od.Oracles[0].Gate.WorkflowRevision = rev40b }, oracle.Blocked, fix.ReasonComparisonNotPass},
		{"another case manifest", func(r *rig) { r.od.Oracles[0].ManifestSHA256 = hexOf("1") }, oracle.Blocked, fix.ReasonComparisonNotPass},
		{"another oracle", func(r *rig) { r.od.Oracles[0].Gate.CheckID = "other" }, oracle.Blocked, fix.ReasonComparisonNotPass},
		{"the result did not pass", func(r *rig) { r.od.Oracles[0].Disposition = oracle.Blocked }, oracle.Blocked, fix.ReasonComparisonNotPass},
		{"two matching results", func(r *rig) { r.od.Oracles = append(r.od.Oracles, r.od.Oracles[0]) }, oracle.Blocked, fix.ReasonComparisonNotPass},
		// 3. artifacts
		{"no report", func(r *rig) {
			r.edit = func(a []oracle.Artifact) []oracle.Artifact { return a[1:] }
		}, oracle.Blocked, fix.ReasonReportMissing},
		{"no signature", func(r *rig) { r.noSig = true }, oracle.Blocked, fix.ReasonReportMissing},
		{"two reports", func(r *rig) {
			r.edit = func(a []oracle.Artifact) []oracle.Artifact { return append(a, a[0]) }
		}, oracle.Blocked, fix.ReasonReportAmbiguous},
		{"two signatures", func(r *rig) {
			r.edit = func(a []oracle.Artifact) []oracle.Artifact { return append(a, a[1]) }
		}, oracle.Blocked, fix.ReasonReportAmbiguous},
		// 4. digest
		{"report bytes differ from the digest", func(r *rig) {
			r.edit = func(a []oracle.Artifact) []oracle.Artifact { a[0].SHA256 = hexOf("0"); return a }
		}, oracle.Blocked, fix.ReasonReportUnbound},
		{"oversized report", func(r *rig) { r.raw = bytes.Repeat([]byte(" "), fix.MaxReproducerReport+1) }, oracle.Error, fix.ReasonReportMalformed},
		// 5. signature
		{"signed by an unregistered key", func(r *rig) { r.sigKey = harnessKey("z") }, oracle.Blocked, fix.ReasonReportUnsigned},
		{"unknown key ID", func(r *rig) { r.keyID = "other" }, oracle.Blocked, fix.ReasonReportUnsigned},
		{"signature digest mismatch", func(r *rig) {
			r.edit = func(a []oracle.Artifact) []oracle.Artifact { a[1].SHA256 = hexOf("0"); return a }
		}, oracle.Blocked, fix.ReasonReportUnbound},
		{"signature is not an envelope", func(r *rig) {
			r.edit = func(a []oracle.Artifact) []oracle.Artifact {
				a[1].Bytes = []byte(`{"schema":"x"}`)
				a[1].SHA256 = sha(a[1].Bytes)
				return a
			}
		}, oracle.Error, fix.ReasonReportMalformed},
		{"the oracle's own signature domain", func(r *rig) {
			r.edit = func(a []oracle.Artifact) []oracle.Artifact {
				sig, err := oracle.SignReport(keyID, harnessKey("k"), a[0].Bytes)
				if err != nil {
					t.Fatal(err)
				}
				a[1].Bytes, a[1].SHA256 = sig, sha(sig)
				return a
			}
		}, oracle.Blocked, fix.ReasonReportUnsigned},
		{"a key registered for another oracle", func(r *rig) {
			other := r.auth.Oracle
			other.CheckID = "other"
			r.harnessKs = map[string]oracle.HarnessKey{keyID: {Public: ed25519.PublicKey(harnessKey("k")[ed25519.SeedSize:]), Repo: repoID, Oracle: other}}
		}, oracle.Blocked, fix.ReasonReportUnsigned},
		// 6. parse
		{"report is not JSON", func(r *rig) { r.raw = []byte("nope") }, oracle.Error, fix.ReasonReportMalformed},
		{"unknown member", func(r *rig) {
			r.raw = []byte(strings.Replace(mustMarshal(t, r.report), `{"schema"`, `{"extra":1,"schema"`, 1))
		}, oracle.Error, fix.ReasonReportMalformed},
		{"duplicate member", func(r *rig) {
			r.raw = []byte(strings.Replace(mustMarshal(t, r.report), `{"schema"`, `{"repo":"x","schema"`, 1))
		}, oracle.Error, fix.ReasonReportMalformed},
		{"missing member", func(r *rig) {
			r.raw = []byte(strings.Replace(mustMarshal(t, r.report), `"overlay"`, `"overlays"`, 1))
		}, oracle.Error, fix.ReasonReportMalformed},
		{"wrong schema", func(r *rig) { resign(r, func(p *fix.ReproducerReport) { p.Schema = "lightsout.reproducer/v2" }) }, oracle.Error, fix.ReasonReportMalformed},
		{"NUL in a string", func(r *rig) { resign(r, func(p *fix.ReproducerReport) { p.Test.Name += "\x00" }) }, oracle.Error, fix.ReasonReportMalformed},
		{"unknown result", func(r *rig) { resign(r, func(p *fix.ReproducerReport) { p.Baseline.Result = "red" }) }, oracle.Error, fix.ReasonReportMalformed},
		// 7. bindings
		{"another repo", func(r *rig) { resign(r, func(p *fix.ReproducerReport) { p.Repo = "acme/other" }) }, oracle.Blocked, fix.ReasonReportUnbound},
		{"another run", func(r *rig) { resign(r, func(p *fix.ReproducerReport) { p.Job.RunID = "run2" }) }, oracle.Blocked, fix.ReasonReportUnbound},
		{"another attempt", func(r *rig) { resign(r, func(p *fix.ReproducerReport) { p.Job.RunAttempt = "2" }) }, oracle.Blocked, fix.ReasonReportUnbound},
		{"another job", func(r *rig) { resign(r, func(p *fix.ReproducerReport) { p.Job.JobID = "job2" }) }, oracle.Blocked, fix.ReasonReportUnbound},
		{"another baseline", func(r *rig) { resign(r, func(p *fix.ReproducerReport) { p.BaselineSHA = headSHA }) }, oracle.Blocked, fix.ReasonReportUnbound},
		{"another candidate", func(r *rig) { resign(r, func(p *fix.ReproducerReport) { p.CandidateSHA = headSHA }) }, oracle.Blocked, fix.ReasonReportUnbound},
		{"another oracle revision in the report", func(r *rig) { resign(r, func(p *fix.ReproducerReport) { p.OracleRevision = rev40b }) }, oracle.Blocked, fix.ReasonReportUnbound},
		{"another baseline config", func(r *rig) { resign(r, func(p *fix.ReproducerReport) { p.Configs.Baseline = cfgCand }) }, oracle.Blocked, fix.ReasonReportUnbound},
		{"another candidate config", func(r *rig) { resign(r, func(p *fix.ReproducerReport) { p.Configs.Candidate = cfgBase }) }, oracle.Blocked, fix.ReasonReportUnbound},
		// 8. the test
		{"another test path", func(r *rig) { resign(r, func(p *fix.ReproducerReport) { p.Test.Path = "src/other_test.go" }) }, oracle.Blocked, fix.ReasonTestMismatch},
		{"another test name", func(r *rig) { resign(r, func(p *fix.ReproducerReport) { p.Test.Name = "TestOther" }) }, oracle.Blocked, fix.ReasonTestMismatch},
		{"another test file digest", func(r *rig) { resign(r, func(p *fix.ReproducerReport) { p.Test.SHA256 = hexOf("8") }) }, oracle.Blocked, fix.ReasonTestMismatch},
		{"overlay with another file", func(r *rig) {
			resign(r, func(p *fix.ReproducerReport) { p.Overlay = []string{"src/cart/total.go"} })
		}, oracle.Blocked, fix.ReasonTestMismatch},
		{"overlay with the fix too", func(r *rig) {
			resign(r, func(p *fix.ReproducerReport) { p.Overlay = append(p.Overlay, "src/cart/total.go") })
		}, oracle.Blocked, fix.ReasonTestMismatch},
		{"empty overlay", func(r *rig) { resign(r, func(p *fix.ReproducerReport) { p.Overlay = []string{} }) }, oracle.Blocked, fix.ReasonTestMismatch},
		// 9. red then green
		{"green on the baseline", func(r *rig) { resign(r, func(p *fix.ReproducerReport) { p.Baseline.Result = fix.ResultPassed }) }, oracle.Blocked, fix.ReasonNotRedOnBaseline},
		{"build error on the baseline", func(r *rig) { resign(r, func(p *fix.ReproducerReport) { p.Baseline.Result = fix.ResultError }) }, oracle.Blocked, fix.ReasonNotRedOnBaseline},
		{"skipped on the baseline", func(r *rig) { resign(r, func(p *fix.ReproducerReport) { p.Baseline.Result = "skipped" }) }, oracle.Blocked, fix.ReasonNotRedOnBaseline},
		{"not run on the baseline", func(r *rig) { resign(r, func(p *fix.ReproducerReport) { p.Baseline.Result = "not-run" }) }, oracle.Blocked, fix.ReasonNotRedOnBaseline},
		{"red on the candidate", func(r *rig) { resign(r, func(p *fix.ReproducerReport) { p.Candidate.Result = fix.ResultFailed }) }, oracle.Blocked, fix.ReasonNotGreenOnCandidate},
		{"error on the candidate", func(r *rig) { resign(r, func(p *fix.ReproducerReport) { p.Candidate.Result = fix.ResultError }) }, oracle.Blocked, fix.ReasonNotGreenOnCandidate},
		{"skipped on the candidate", func(r *rig) { resign(r, func(p *fix.ReproducerReport) { p.Candidate.Result = "skipped" }) }, oracle.Blocked, fix.ReasonNotGreenOnCandidate},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			t.Parallel()
			r := newRig(t)
			tt.mod(r)
			d := r.eval()
			wantRepro(t, d, tt.disp, tt.reason)
			if tt.reason != fix.ReasonNone && len(d.Evidence) == 0 {
				t.Error("a failure has no evidence")
			}
			for _, e := range d.Evidence {
				if strings.ContainsAny(e, "\n\x00") || len(d.Evidence) > 16 {
					t.Errorf("evidence %q is not escaped or bounded", e)
				}
			}
		})
	}
}

func mustMarshal(t *testing.T, v any) string {
	t.Helper()
	b, err := json.Marshal(v)
	if err != nil {
		t.Fatal(err)
	}
	return string(b)
}

func TestEvaluateReproducer_OraclePinCheckedWithoutDifferences(t *testing.T) { // PIP-13
	t.Parallel()
	// oracle.Evaluate returns early on zero differences without checking the pin, so a passing decision for another
	// oracle revision must not carry the reproducer check.
	r := newRig(t)
	r.od.Oracles[0].Gate.WorkflowRevision = rev40b
	wantRepro(t, r.eval(), oracle.Blocked, fix.ReasonComparisonNotPass)
}

func TestEvaluateReproducer_EveryAuthorizedDeltaMustBeObserved(t *testing.T) { // INT-10, INT-17, SEC-11
	t.Parallel()
	two := func(r *rig) {
		r.auth.Deltas = append(r.auth.Deltas, oracle.Delta{Case: "c2", Boundary: "http-api", Record: "r2", Operation: "update", Field: "total", Before: 1.0, After: 2.0})
	}
	tests := []struct {
		name string
		mod  func(*rig)
		want string // evidence
	}{
		{"the oracle shows no difference", func(r *rig) { r.od.Oracles[0].Differences = 0 }, "1 of 1 authorized deltas were not observed"},
		{"two deltas, one observed", func(r *rig) {
			two(r)
			r.od.Oracles[0].UnusedDeltas = 1
		}, "1 of 2 authorized deltas were not observed"},
		{"two deltas, none observed", func(r *rig) {
			two(r)
			r.od.Oracles[0].Differences = 0
		}, "2 of 2 authorized deltas were not observed"},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			t.Parallel()
			r := newRig(t)
			tt.mod(r)
			d := r.eval()
			wantRepro(t, d, oracle.Blocked, fix.ReasonDeltaUnobserved)
			if len(d.Evidence) != 1 || d.Evidence[0] != tt.want {
				t.Errorf("evidence = %q, want %q", d.Evidence, tt.want)
			}
			if got := fix.Reroute(oracle.KindFix, nil, &r.od, &d); got != fix.RouteReclassify {
				t.Errorf("Reroute = %q, want reclassify", got)
			}
		})
	}
	t.Run("every delta observed passes", func(t *testing.T) {
		t.Parallel()
		r := newRig(t)
		two(r)
		r.od.Oracles[0].Differences = 2
		wantRepro(t, r.eval(), oracle.Pass, fix.ReasonNone)
	})
}

func TestEvaluateReproducer_ReportIsAuthenticatedBeforeItIsParsed(t *testing.T) { // SEC-1
	t.Parallel()
	r := newRig(t)
	r.raw = []byte(`{"not":"a report"}`)
	r.sigKey = harnessKey("z") // a step of the job, not the harness
	wantRepro(t, r.eval(), oracle.Blocked, fix.ReasonReportUnsigned)
}

func TestEvaluateReproducer_EvidenceIsEscaped(t *testing.T) { // SEC-1
	t.Parallel()
	r := newRig(t)
	r.keyID = "evil\n##[error]\u202e"
	d := r.eval()
	wantRepro(t, d, oracle.Blocked, fix.ReasonReportUnsigned)
	for _, e := range d.Evidence {
		if strings.ContainsAny(e, "\n#\u202e") {
			t.Errorf("evidence %q holds raw hostile text", e)
		}
	}
}
