// Copyright 2026 The Lightsout Authors
// SPDX-License-Identifier: Apache-2.0

package fix_test

import (
	"crypto/ed25519"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"fmt"
	"strings"
	"testing"
	"time"

	"github.com/elliott-davis/lightsout/internal/contract"
	"github.com/elliott-davis/lightsout/internal/fix"
	"github.com/elliott-davis/lightsout/internal/forge"
	"github.com/elliott-davis/lightsout/internal/gate"
	"github.com/elliott-davis/lightsout/internal/oracle"
	"github.com/elliott-davis/lightsout/internal/switches"
)

const (
	itRepo     = forge.RepoID("acme/app")
	itWfRepo   = forge.RepoID("4242")
	itWfPath   = ".github/workflows/oracle.yml"
	itPin      = "111111111111111111111111111111111111111a"
	itBase     = "bbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbb"
	itCand     = "aaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaa"
	itHead     = "cccccccccccccccccccccccccccccccccccccccc"
	itDefaults = "sha256:0000000000000000000000000000000000000000000000000000000000000001"
	itFixtureA = "sha256:aaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaa"
	itFixtureB = "sha256:bbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbb"
	itDigest1  = "sha256:1111111111111111111111111111111111111111111111111111111111111111"
	itDigest2  = "sha256:2222222222222222222222222222222222222222222222222222222222222222"
)

var itBoundaries = []struct{ name, observable string }{
	{"http-api", "responses"}, {"db-read", "reads"}, {"db-write", "writes"}, {"event-bus", "events"}, {"job-queue", "queued-jobs"},
}

func itManifest() []byte {
	var b strings.Builder
	b.WriteString("schema: lightsout.oracle-cases/v1\ncases:\n")
	fmt.Fprintf(&b, "  - {id: c1, fixture: '%s'}\n  - {id: c2, fixture: '%s'}\nboundaries:\n", itFixtureA, itFixtureB)
	for _, x := range itBoundaries {
		fmt.Fprintf(&b, "  - {name: %s, observable: %s}\n", x.name, x.observable)
	}
	b.WriteString("covers:\n  - 'src/**'\n")
	return []byte(b.String())
}

func itSum(b []byte) string {
	s := sha256.Sum256(b)
	return hex.EncodeToString(s[:])
}

// itDiff is one difference of the report: the case it is observed on and its fields.
type itDiff struct {
	caseID, boundary, record, field string
	before, after                   any
}

// itReport is a complete report whose observations differ exactly in diffs.
func itReport(t *testing.T, manifest []byte, diffs []itDiff) []byte {
	t.Helper()
	var obs []any
	for _, c := range []struct{ id, fixture string }{{"c1", itFixtureA}, {"c2", itFixtureB}} {
		for _, b := range itBoundaries {
			side := func(digest string) map[string]any {
				return map[string]any{"status": "completed", "fixture": c.fixture, "digest": digest}
			}
			var list []any
			cand := itDigest1
			for _, d := range diffs {
				if d.caseID == c.id && d.boundary == b.name {
					cand = itDigest2
					list = append(list, map[string]any{"record": d.record, "operation": "update", "field": d.field, "before": d.before, "after": d.after})
				}
			}
			if list == nil {
				list = []any{}
			}
			obs = append(obs, map[string]any{
				"case": c.id, "boundary": b.name, "baseline": side(itDigest1), "candidate": side(cand),
				"differencesComplete": true, "differences": list,
			})
		}
	}
	cand := oracle.DeriveConfig(itDefaults, nil)
	data, err := json.Marshal(map[string]any{
		"schema": "lightsout.oracle/v1", "repo": string(itRepo),
		"job":         map[string]any{"runId": "run1", "runAttempt": "1", "jobId": "job-oracle"},
		"baselineSHA": itBase, "candidateSHA": itCand, "oracleRevision": itPin,
		"comparison": "exact/v1", "caseManifest": "sha256:" + itSum(manifest),
		"switchOverrides": map[string]any{},
		"configs": map[string]any{
			"requested": map[string]any{"baseline": itDefaults, "candidate": cand},
			"loaded":    map[string]any{"baseline": itDefaults, "candidate": cand},
		},
		"observations": obs,
	})
	if err != nil {
		t.Fatal(err)
	}
	return data
}

func itContract(manifest []byte) string {
	return writableAll + "gates:\n  darkMergeOracle:\n    producerId: github-app:15368\n    workflowId: '4242/.github/workflows/oracle.yml'\n" +
		"    workflowRevision: " + itPin + "\n    checkId: oracle\n    observables: [responses, reads, writes, events, queued-jobs]\n" +
		"    caseManifest: {path: oracle/cases.yaml, sha256: " + itSum(manifest) + "}\n" +
		"fixes:\n  unflagged:\n" + classYAML("any-total", "http-api, db-write", "update", "total, tax, flag, name")
}

func itDelta(caseID, boundary, record, field string, before, after fix.Scalar) fix.Delta {
	return fix.Delta{Case: caseID, Boundary: boundary, Record: record, Operation: "update", Field: field, Before: before, After: after}
}

func num(s string) fix.Scalar    { return fix.Scalar{Kind: fix.KindNumber, Text: s} }
func str(s string) fix.Scalar    { return fix.Scalar{Kind: fix.KindString, Text: s} }
func itBool(s string) fix.Scalar { return fix.Scalar{Kind: fix.KindBool, Text: s} }

var null = fix.Scalar{Kind: fix.KindNull}

// TestAuthorize_OutputDrivesOracleEvaluate runs the authorization Authorize derives from a record through
// oracle.Evaluate with a signed report, so the two sides agree on what each delta means.
func TestAuthorize_OutputDrivesOracleEvaluate(t *testing.T) { // INT-10, PIP-13, INT-17
	t.Parallel()
	manifest := itManifest()
	pol := compile(t, tc{"", itContract(manifest)})
	eff := resolve(t, pol, "src/cart/total.go", "src/cart/total_test.go")
	eff.InstallRevision = "inst1" // the oracle binds it; the test policy has no install baseline
	ref := contract.GateRef{
		ProducerID: "github-app:15368", WorkflowID: contract.WorkflowID(string(itWfRepo) + "/" + itWfPath), WorkflowRevision: itPin, CheckID: "oracle",
	}
	key := ed25519.NewKeyFromSeed([]byte(strings.Repeat("k", ed25519.SeedSize)))

	two := []fix.Delta{
		itDelta("c1", "http-api", "r1", "total", num("10.0"), num("10.01")),
		itDelta("c2", "db-write", "r2", "tax", null, str("x")),
	}
	exact := []itDiff{
		{"c1", "http-api", "r1", "total", json.Number("10.0"), json.Number("10.01")},
		{"c2", "db-write", "r2", "tax", nil, "x"},
	}
	tests := []struct {
		name     string
		deltas   []fix.Delta
		observed []itDiff
		disp     oracle.Disposition
		reason   oracle.Reason
		unused   int
		differs  int
	}{
		{"exactly the authorized differences", two, exact, oracle.Pass, oracle.ReasonNone, 0, 2},
		{"a number written 10.0 is observed as 10", two, []itDiff{
			{"c1", "http-api", "r1", "total", json.Number("10"), json.Number("10.010")},
			{"c2", "db-write", "r2", "tax", nil, "x"},
		}, oracle.Pass, oracle.ReasonNone, 0, 2},
		{"a number written 10 is observed as 10.0", []fix.Delta{itDelta("c1", "http-api", "r1", "total", num("10"), num("11"))}, []itDiff{
			{"c1", "http-api", "r1", "total", json.Number("10.0"), json.Number("11.00")},
		}, oracle.Pass, oracle.ReasonNone, 0, 1},
		{"a bool", []fix.Delta{itDelta("c1", "http-api", "r1", "flag", itBool("false"), itBool("true"))}, []itDiff{
			{"c1", "http-api", "r1", "flag", false, true},
		}, oracle.Pass, oracle.ReasonNone, 0, 1},
		{"a bool observed as a string", []fix.Delta{itDelta("c1", "http-api", "r1", "flag", itBool("false"), itBool("true"))}, []itDiff{
			{"c1", "http-api", "r1", "flag", "false", "true"},
		}, oracle.Blocked, oracle.ReasonUnauthorizedDifference, 1, 1},
		{"a null before value", []fix.Delta{itDelta("c2", "db-write", "r2", "tax", null, num("0"))}, []itDiff{
			{"c2", "db-write", "r2", "tax", nil, json.Number("0")},
		}, oracle.Pass, oracle.ReasonNone, 0, 1},
		{"a string that looks like a number", []fix.Delta{itDelta("c1", "http-api", "r1", "name", str("10"), str("11"))}, []itDiff{
			{"c1", "http-api", "r1", "name", json.Number("10"), json.Number("11")},
		}, oracle.Blocked, oracle.ReasonUnauthorizedDifference, 1, 1},
		{
			"one extra difference", two, append(append([]itDiff{}, exact...), itDiff{"c1", "db-write", "r9", "tax", nil, "y"}),
			oracle.Blocked, oracle.ReasonUnauthorizedDifference, 0, 3,
		},
		{"the same field with another after value", two, []itDiff{
			{"c1", "http-api", "r1", "total", json.Number("10.0"), json.Number("10.02")},
			{"c2", "db-write", "r2", "tax", nil, "x"},
		}, oracle.Blocked, oracle.ReasonUnauthorizedDifference, 1, 2},
		{"a delta observed on another case", two, []itDiff{
			{"c2", "http-api", "r1", "total", json.Number("10.0"), json.Number("10.01")},
			{"c2", "db-write", "r2", "tax", nil, "x"},
		}, oracle.Blocked, oracle.ReasonUnauthorizedDifference, 1, 2},
		{"a delta observed on another record", two, []itDiff{
			{"c1", "http-api", "r7", "total", json.Number("10.0"), json.Number("10.01")},
			{"c2", "db-write", "r2", "tax", nil, "x"},
		}, oracle.Blocked, oracle.ReasonUnauthorizedDifference, 1, 2},
		{"one of two authorized deltas unused", two, exact[:1], oracle.Pass, oracle.ReasonNone, 1, 1},
		{"no difference at all", two, nil, oracle.Pass, oracle.ReasonNone, 2, 0},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			t.Parallel()
			rec := goodRecord()
			rec.Oracle, rec.CaseManifest, rec.Deltas = ref, itSum(manifest), tt.deltas
			rec.Callers[0].Path = "src/cart/total.go"
			auth, err := fix.Authorize(eff, approved(rec))
			if err != nil {
				t.Fatalf("Authorize: %v", err)
			}
			report := itReport(t, manifest, tt.observed)
			sig, err := oracle.SignReport("harness-1", key, report)
			if err != nil {
				t.Fatal(err)
			}
			in := oracle.Input{
				Target: gate.Target{Forge: "github", Repo: itRepo, PR: 7, HeadSHA: itHead, CandidateSHA: itCand},
				Evidence: gate.Evidence{Complete: true, Executions: []forge.JobExecution{{
					Repo: itRepo, CandidateSHA: itCand, Event: "merge_group", ProducerAppID: "15368", WorkflowRepo: itWfRepo, WorkflowPath: itWfPath,
					WorkflowCommit: itPin, JobKey: "oracle", RunID: "run1", RunAttempt: "1", JobID: "job-oracle",
					Started: time.Date(2026, 11, 1, 12, 0, 0, 0, time.UTC), Completed: time.Date(2026, 11, 1, 12, 1, 0, 0, time.UTC),
					Conclusion: forge.ConclusionSuccess, Provenance: forge.ProvenanceComplete,
				}}},
				BaselineSHA: itBase, Kind: oracle.KindFix, Issue: 12, Fix: &auth, ReleaseDefaults: itDefaults,
				Switches: switches.Comparison{Verdict: switches.VerdictPass},
				HarnessKeys: map[string]oracle.HarnessKey{"harness-1": {
					Public: ed25519.PublicKey(key[ed25519.SeedSize:]), Repo: itRepo, Oracle: ref.Key(),
				}},
				Reports: map[contract.GateRef]oracle.Report{ref: {Manifest: manifest, Artifacts: []oracle.Artifact{
					{Name: oracle.ReportArtifactName, SHA256: itSum(report), Bytes: report},
					{Name: oracle.SignatureArtifactName, SHA256: itSum(sig), Bytes: sig},
				}}},
			}
			d := oracle.Evaluate(eff, in)
			if len(d.Oracles) != 1 {
				t.Fatalf("decision = %v %v, oracles %d", d.Disposition, d.Reasons, len(d.Oracles))
			}
			r := d.Oracles[0]
			if r.Reason != tt.reason || r.Disposition != tt.disp || r.UnusedDeltas != tt.unused || r.Differences != tt.differs {
				t.Fatalf("result = %v %q unused %d differences %d (%v), want %v %q unused %d differences %d",
					r.Disposition, r.Reason, r.UnusedDeltas, r.Differences, r.Evidence, tt.disp, tt.reason, tt.unused, tt.differs)
			}
		})
	}
}

// TestAuthorizeEvaluateReproducer_EndToEnd runs the whole chain: Authorize, oracle.Evaluate with a signed oracle
// report, then EvaluateReproducer with a reproducer report signed by the harness key and bound to the Decision's own
// run, attempt, job, SHAs, configs and oracle revision.
func TestAuthorizeEvaluateReproducer_EndToEnd(t *testing.T) { // INT-10, INT-17
	t.Parallel()
	manifest := itManifest()
	pol := compile(t, tc{"", itContract(manifest)})
	eff := resolve(t, pol, "src/cart/total.go", "src/cart/total_test.go")
	eff.InstallRevision = "inst1"
	ref := contract.GateRef{
		ProducerID: "github-app:15368", WorkflowID: contract.WorkflowID(string(itWfRepo) + "/" + itWfPath), WorkflowRevision: itPin, CheckID: "oracle",
	}
	key := ed25519.NewKeyFromSeed([]byte(strings.Repeat("k", ed25519.SeedSize)))
	harnessKs := map[string]oracle.HarnessKey{"harness-1": {
		Public: ed25519.PublicKey(key[ed25519.SeedSize:]), Repo: itRepo, Oracle: ref.Key(),
	}}
	deltas := []fix.Delta{
		itDelta("c1", "http-api", "r1", "total", num("10.0"), num("10.01")),
		itDelta("c2", "db-write", "r2", "tax", null, str("x")),
	}
	exact := []itDiff{
		{"c1", "http-api", "r1", "total", json.Number("10.0"), json.Number("10.01")},
		{"c2", "db-write", "r2", "tax", nil, "x"},
	}
	extra := append(append([]itDiff{}, exact...), itDiff{"c1", "db-write", "r9", "tax", nil, "y"})

	tests := []struct {
		name       string
		observed   []itDiff
		oracleDisp oracle.Disposition
		disp       oracle.Disposition
		reason     fix.Reason
	}{
		{"red on the baseline, green on the candidate", exact, oracle.Pass, oracle.Pass, fix.ReasonNone},
		{"one extra observed difference", extra, oracle.Blocked, oracle.Blocked, fix.ReasonComparisonNotPass},
		{"one authorized delta not observed", exact[:1], oracle.Pass, oracle.Blocked, fix.ReasonDeltaUnobserved},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			t.Parallel()
			rec := goodRecord()
			rec.Oracle, rec.CaseManifest, rec.Deltas = ref, itSum(manifest), deltas
			rec.Callers[0].Path = "src/cart/total.go"
			auth, err := fix.Authorize(eff, approved(rec))
			if err != nil {
				t.Fatalf("Authorize: %v", err)
			}
			report := itReport(t, manifest, tt.observed)
			sig, err := oracle.SignReport("harness-1", key, report)
			if err != nil {
				t.Fatal(err)
			}
			od := oracle.Evaluate(eff, oracle.Input{
				Target: gate.Target{Forge: "github", Repo: itRepo, PR: 7, HeadSHA: itHead, CandidateSHA: itCand},
				Evidence: gate.Evidence{Complete: true, Executions: []forge.JobExecution{{
					Repo: itRepo, CandidateSHA: itCand, Event: "merge_group", ProducerAppID: "15368", WorkflowRepo: itWfRepo, WorkflowPath: itWfPath,
					WorkflowCommit: itPin, JobKey: "oracle", RunID: "run1", RunAttempt: "1", JobID: "job-oracle",
					Started: time.Date(2026, 11, 1, 12, 0, 0, 0, time.UTC), Completed: time.Date(2026, 11, 1, 12, 1, 0, 0, time.UTC),
					Conclusion: forge.ConclusionSuccess, Provenance: forge.ProvenanceComplete,
				}}},
				BaselineSHA: itBase, Kind: oracle.KindFix, Issue: 12, Fix: &auth, ReleaseDefaults: itDefaults,
				Switches:    switches.Comparison{Verdict: switches.VerdictPass},
				HarnessKeys: harnessKs,
				Reports: map[contract.GateRef]oracle.Report{ref: {Manifest: manifest, Artifacts: []oracle.Artifact{
					{Name: oracle.ReportArtifactName, SHA256: itSum(report), Bytes: report},
					{Name: oracle.SignatureArtifactName, SHA256: itSum(sig), Bytes: sig},
				}}},
			})
			if od.Disposition != tt.oracleDisp || len(od.Oracles) != 1 {
				t.Fatalf("oracle decision = %v %v, oracles %d, want %v", od.Disposition, od.Reasons, len(od.Oracles), tt.oracleDisp)
			}
			res := od.Oracles[0]
			testSHA := itSum([]byte("func TestTotalRoundsHalfUp(t *testing.T) {}"))
			rr := fix.ReproducerReport{
				Schema: fix.ReproducerSchema, Repo: string(itRepo), Job: fix.JobRef{RunID: res.RunID, RunAttempt: res.RunAttempt, JobID: res.JobID},
				BaselineSHA: od.BaselineSHA, CandidateSHA: od.CandidateSHA, OracleRevision: auth.OracleRevision,
				Configs: fix.Configs{Baseline: res.LoadedBaseline, Candidate: res.LoadedCandidate}, Overlay: []string{rec.Reproducer.Path},
				Test:     fix.TestRef{Path: rec.Reproducer.Path, Name: rec.Reproducer.Name, SHA256: testSHA},
				Baseline: fix.Outcome{Result: fix.ResultFailed}, Candidate: fix.Outcome{Result: fix.ResultPassed},
			}
			data, err := json.Marshal(rr)
			if err != nil {
				t.Fatal(err)
			}
			rsig, err := fix.SignReproducerReport("harness-1", key, data)
			if err != nil {
				t.Fatal(err)
			}
			d := fix.EvaluateReproducer(auth, rec.Reproducer, od, fix.ReproducerInput{
				Artifacts: []oracle.Artifact{
					{Name: fix.ReproducerArtifactName, SHA256: itSum(data), Bytes: data},
					{Name: fix.ReproducerSignatureName, SHA256: itSum(rsig), Bytes: rsig},
				},
				HarnessKeys: harnessKs, TestFileSHA256: testSHA,
			})
			if d.Disposition != tt.disp || d.Reason != tt.reason {
				t.Errorf("reproducer decision = %v %q (%v), want %v %q", d.Disposition, d.Reason, d.Evidence, tt.disp, tt.reason)
			}
		})
	}
}
