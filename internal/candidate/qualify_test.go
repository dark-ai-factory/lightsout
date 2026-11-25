// Copyright 2026 The Lightsout Authors
// SPDX-License-Identifier: Apache-2.0

package candidate

import (
	"slices"
	"strings"
	"testing"

	"github.com/google/go-cmp/cmp"

	"github.com/elliott-davis/lightsout/internal/contract"
)

func res(m Manifest, check, rev string, attempt int, passed bool) Result {
	return Result{Manifest: m.ID(), Gate: gateRef(check, rev), Attempt: attempt, Passed: passed, Evidence: "run-" + check}
}

// passAll passes every mandatory gate of baseEff at attempt 1.
func passAll(m Manifest) []Result {
	return []Result{res(m, "unit", sha(12), 1, true), res(m, "e2e", sha(13), 1, true)}
}

func wantVerdict(t *testing.T, q Qualification, v Verdict, reason string) {
	t.Helper()
	if q.Verdict != v {
		t.Errorf("verdict = %s (%v), want %s", q.Verdict, q.Reasons, v)
	}
	if reason != "" && !slices.Contains(q.Reasons, reason) {
		t.Errorf("reasons = %v, want %s", q.Reasons, reason)
	}
}

func TestQualify_AllMandatoryPassQualifies(t *testing.T) { // PIP-14
	t.Parallel()
	f := newFixture(t)
	m := f.mustBuild(t)
	q := Qualify(m, baseEff(), passAll(m))
	wantVerdict(t, q, VerdictQualified, "")
	if q.Manifest != m.ID() || len(q.Failing) != 0 || len(q.Missing) != 0 {
		t.Errorf("qualification = %+v", q)
	}
}

func TestQualify_FailingExactConfigurationBlocks(t *testing.T) { // PIP-14
	t.Parallel()
	m := newFixture(t).mustBuild(t)
	rs := append(passAll(m), res(m, "unit", sha(12), 1, false))
	q := Qualify(m, baseEff(), rs)
	wantVerdict(t, q, VerdictBlocked, ReasonFailingExactConfig)
	if diff := cmp.Diff([]contract.GateRef{gateRef("unit", sha(12))}, q.Failing); diff != "" {
		t.Errorf("failing (-want +got):\n%s", diff)
	}
}

func TestQualify_NewerAttemptSupersedes(t *testing.T) { // PIP-14
	t.Parallel()
	m := newFixture(t).mustBuild(t)
	retry := []Result{res(m, "unit", sha(12), 1, false), res(m, "unit", sha(12), 2, true), res(m, "e2e", sha(13), 1, true)}
	wantVerdict(t, Qualify(m, baseEff(), retry), VerdictQualified, "")
	regress := []Result{res(m, "unit", sha(12), 1, true), res(m, "unit", sha(12), 2, false), res(m, "e2e", sha(13), 1, true)}
	wantVerdict(t, Qualify(m, baseEff(), regress), VerdictBlocked, ReasonFailingExactConfig)
}

func TestQualify_ResultForReplacedManifestDoesNotQualify(t *testing.T) { // PIP-14
	t.Parallel()
	a := newFixture(t).mustBuild(t)
	results := passAll(a)
	tests := map[string]func(*fixture){
		"artifact": func(f *fixture) { f.in.ArtifactDigest = digest2 },
		"proposal": func(f *fixture) { f.in.Proposal = map[string]string{"featA": "on"} },
	}
	for name, mut := range tests {
		f := newFixture(t)
		mut(f)
		b := f.mustBuild(t)
		q := Qualify(b, f.in.Policy, results)
		wantVerdict(t, q, VerdictPending, "")
		if q.Stale != len(results) {
			t.Errorf("%s: Stale = %d, want %d", name, q.Stale, len(results))
		}
	}
	policy := map[string]func(*fixture){
		"policy revision":     func(f *fixture) { f.in.Policy.Revision = sha(9) },
		"union gate revision": func(f *fixture) { f.in.Policy.UnionGates[0].Gate.WorkflowRevision = sha(9) },
	}
	for name, mut := range policy {
		t.Run(name, func(t *testing.T) {
			t.Parallel()
			f := newFixture(t)
			mut(f)
			b := f.mustBuild(t)
			wantVerdict(t, Qualify(b, f.in.Policy, results), VerdictPending, "")
			// The old policy against the new manifest is a mismatch, never a pass.
			wantVerdict(t, Qualify(b, baseEff(), results), VerdictError, ReasonPolicyMismatch)
		})
	}
}

func TestQualify_ForeignGateRevisionDoesNotCount(t *testing.T) { // PIP-14, SEC-11
	t.Parallel()
	m := newFixture(t).mustBuild(t)
	otherRev := Result{Manifest: m.ID(), Gate: gateRef("unit", sha(9)), Attempt: 1, Passed: true, Evidence: "x"}
	otherProducer := gateRef("e2e", sha(13))
	otherProducer.ProducerID = "app-evil"
	foreign := Result{Manifest: m.ID(), Gate: otherProducer, Attempt: 1, Passed: true, Evidence: "x"}
	q := Qualify(m, baseEff(), []Result{otherRev, foreign})
	wantVerdict(t, q, VerdictPending, "")
	if q.Foreign != 2 || len(q.Missing) != 2 {
		t.Errorf("Foreign = %d, Missing = %v", q.Foreign, q.Missing)
	}
	// A foreign failure does not block either: it is not this gate's result.
	foreignFail := otherRev
	foreignFail.Passed = false
	rs := append(passAll(m), foreignFail)
	wantVerdict(t, Qualify(m, baseEff(), rs), VerdictQualified, "")
}

func TestQualify_PolicyMismatchIsError(t *testing.T) { // PIP-14
	t.Parallel()
	m := newFixture(t).mustBuild(t)
	good := passAll(m)
	tests := []struct {
		name    string
		m       Manifest
		eff     *contract.Effective
		results []Result
		reason  string
	}{
		{"nil policy", m, nil, good, ReasonPolicyMismatch},
		{"zero manifest with forged result", Manifest{}, effOf("", "", union("unit", "", true)), []Result{{Manifest: "", Gate: gateRef("unit", ""), Attempt: 1, Passed: true, Evidence: "x"}}, ReasonInvalidManifest},
		{"other revision", m, effOf(sha(9), sha(11), baseEff().UnionGates...), good, ReasonPolicyMismatch},
		{"other install revision", m, effOf(sha(10), sha(9), baseEff().UnionGates...), good, ReasonPolicyMismatch},
		{"other union set", m, effOf(sha(10), sha(11), union("unit", sha(12), true)), good, ReasonPolicyMismatch},
		{"conflicts", m, func() *contract.Effective { e := baseEff(); e.Conflicts = []contract.Conflict{{}}; return e }(), good, ReasonPolicyConflict},
	}
	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			q := Qualify(tc.m, tc.eff, tc.results)
			if q.Verdict == VerdictQualified {
				t.Error("qualified")
			}
			wantVerdict(t, q, VerdictError, tc.reason)
		})
	}
}

func TestQualify_PolicyPinDenials(t *testing.T) { // PIP-14, SEC-11
	t.Parallel()
	t.Run("demoted mandatory gate", func(t *testing.T) {
		t.Parallel()
		m := newFixture(t).mustBuild(t)
		eff := baseEff()
		eff.UnionGates[0].Gate.Mandatory = false
		wantVerdict(t, Qualify(m, eff, passAll(m)), VerdictError, ReasonPolicyMismatch)
	})
	t.Run("duplicate obligation", func(t *testing.T) {
		t.Parallel()
		f := newFixture(t)
		f.in.Policy = effOf(sha(10), sha(11), union("unit", sha(12), false), union("unit", sha(12), true))
		m := f.mustBuild(t)
		advisoryOnly := effOf(sha(10), sha(11), union("unit", sha(12), false))
		wantVerdict(t, Qualify(m, advisoryOnly, nil), VerdictError, ReasonPolicyMismatch)
		q := Qualify(m, f.in.Policy, nil)
		wantVerdict(t, q, VerdictPending, "")
		if diff := cmp.Diff([]contract.GateRef{gateRef("unit", sha(12))}, q.Missing); diff != "" {
			t.Errorf("missing (-want +got):\n%s", diff)
		}
	})
}

func TestQualify_MalformedResultIsError(t *testing.T) { // SEC-11
	t.Parallel()
	m := newFixture(t).mustBuild(t)
	mut := map[string]func(*Result){
		"empty evidence":      func(r *Result) { r.Evidence = "" },
		"whitespace evidence": func(r *Result) { r.Evidence = "  \t " },
		"control evidence":    func(r *Result) { r.Evidence = "ok\x1b[31m" },
		"long evidence":       func(r *Result) { r.Evidence = strings.Repeat("x", 257) },
		"attempt zero":        func(r *Result) { r.Attempt = 0 },
		"empty producer":      func(r *Result) { r.Gate.ProducerID = "" },
		"empty workflow":      func(r *Result) { r.Gate.WorkflowID = "" },
		"empty revision":      func(r *Result) { r.Gate.WorkflowRevision = "" },
		"empty check":         func(r *Result) { r.Gate.CheckID = "" },
		"bidi check":          func(r *Result) { r.Gate.CheckID = "unit\u202e" },
		"zero-width evidence": func(r *Result) { r.Evidence = "ok\u200b" },
		"malformed manifest":  func(r *Result) { r.Manifest = "sha256:XYZ" },
		"empty manifest":      func(r *Result) { r.Manifest = "" },
	}
	for name, fn := range mut {
		bad := res(m, "unit", sha(12), 1, true)
		fn(&bad)
		alone := Qualify(m, baseEff(), []Result{bad})
		wantVerdict(t, alone, VerdictError, ReasonMalformedResult)
		beside := Qualify(m, baseEff(), append(passAll(m), bad))
		if beside.Verdict != VerdictError {
			t.Errorf("%s alongside valid passes: verdict = %s", name, beside.Verdict)
		}
	}
}

func TestQualify_NoMandatoryUnionGatesBlocks(t *testing.T) { // PIP-14
	t.Parallel()
	f := newFixture(t)
	f.in.Policy = effOf(sha(10), sha(11), union("lint", sha(14), false))
	m := f.mustBuild(t)
	wantVerdict(t, Qualify(m, f.in.Policy, nil), VerdictBlocked, ReasonNoUnionGates)
	g := newFixture(t)
	g.in.Policy = effOf(sha(10), sha(11))
	n := g.mustBuild(t)
	wantVerdict(t, Qualify(n, g.in.Policy, nil), VerdictBlocked, ReasonNoUnionGates)
}

func TestQualify_MissingGatePending(t *testing.T) { // PIP-14
	t.Parallel()
	m := newFixture(t).mustBuild(t)
	q := Qualify(m, baseEff(), []Result{res(m, "unit", sha(12), 1, true)})
	wantVerdict(t, q, VerdictPending, "")
	if diff := cmp.Diff([]contract.GateRef{gateRef("e2e", sha(13))}, q.Missing); diff != "" {
		t.Errorf("missing (-want +got):\n%s", diff)
	}
	wantVerdict(t, Qualify(m, baseEff(), nil), VerdictPending, "")
}

func TestQualify_AdvisoryFailureDoesNotBlock(t *testing.T) {
	t.Parallel()
	m := newFixture(t).mustBuild(t)
	rs := append(passAll(m), res(m, "lint", sha(14), 1, false))
	wantVerdict(t, Qualify(m, baseEff(), rs), VerdictQualified, "")
}

func TestQualify_MalformedGateIsError(t *testing.T) { // PIP-14, SEC-11
	t.Parallel()
	m := newFixture(t).mustBuild(t)
	badCheck := gateRef("unit\xff", sha(12))
	badRev := gateRef("unit", "main")
	for name, g := range map[string]contract.GateRef{"invalid utf-8": badCheck, "non-commit revision": badRev} {
		t.Run(name, func(t *testing.T) {
			t.Parallel()
			q := Qualify(m, baseEff(), []Result{{Manifest: m.ID(), Gate: g, Attempt: 1, Passed: true, Evidence: "x"}})
			wantVerdict(t, q, VerdictError, ReasonMalformedResult)
		})
	}
}

func TestQualify_AdvisoryGateIsNotForeign(t *testing.T) { // SEC-11
	t.Parallel()
	mand := gateRef("unit", sha(12))
	advisory := gateRef("unit", sha(12))
	advisory.WorkflowID = "wf-repo/.github/workflows/b.yml"
	undeclared := gateRef("unit", sha(12))
	undeclared.WorkflowID = "wf-repo/.github/workflows/c.yml"
	f := newFixture(t)
	f.in.Policy = effOf(sha(10), sha(11),
		contract.Obligation{Gate: contract.Gate{GateRef: mand, Mandatory: true}},
		contract.Obligation{Gate: contract.Gate{GateRef: advisory}},
	)
	m := f.mustBuild(t)
	res := func(g contract.GateRef) []Result {
		return []Result{{Manifest: m.ID(), Gate: g, Attempt: 1, Passed: true, Evidence: "x"}}
	}
	q := Qualify(m, f.in.Policy, res(advisory))
	if q.Foreign != 0 {
		t.Errorf("declared advisory gate: Foreign = %d, want 0", q.Foreign)
	}
	wantVerdict(t, q, VerdictPending, "")
	if d := cmp.Diff([]contract.GateRef{mand}, q.Missing); d != "" {
		t.Errorf("declared advisory gate: Missing mismatch (-want +got):\n%s", d)
	}
	q = Qualify(m, f.in.Policy, res(undeclared))
	if q.Foreign != 1 {
		t.Errorf("undeclared gate: Foreign = %d, want 1", q.Foreign)
	}
	wantVerdict(t, q, VerdictPending, "")
	if d := cmp.Diff([]contract.GateRef{mand}, q.Missing); d != "" {
		t.Errorf("undeclared gate: Missing mismatch (-want +got):\n%s", d)
	}
}
