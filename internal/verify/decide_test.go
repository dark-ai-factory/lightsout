// Copyright 2026 The Lightsout Authors
// SPDX-License-Identifier: Apache-2.0

package verify_test

import (
	"errors"
	"strings"
	"testing"
	"time"

	"github.com/elliott-davis/lightsout/internal/activation"
	"github.com/elliott-davis/lightsout/internal/audit"
	"github.com/elliott-davis/lightsout/internal/authz"
	"github.com/elliott-davis/lightsout/internal/gate"
	"github.com/elliott-davis/lightsout/internal/nonswitch"
	"github.com/elliott-davis/lightsout/internal/oracle"
	"github.com/elliott-davis/lightsout/internal/review"
	"github.com/elliott-davis/lightsout/internal/shape"
	"github.com/elliott-davis/lightsout/internal/switches"
	"github.com/elliott-davis/lightsout/internal/verify"
)

var (
	headSHA = strings.Repeat("a", 40)
	candSHA = strings.Repeat("b", 40)
	baseSHA = strings.Repeat("c", 40)
)

// good is a factory task change that passes every stage on the dark route.
func good() verify.Inputs {
	return verify.Inputs{
		Forge: "github", Repo: "1000", PR: 7, Change: "PR_node7", HeadSHA: headSHA, BaselineSHA: baseSHA, CandidateSHA: candSHA,
		GroupBaseSHA: baseSHA, Origin: verify.OriginFactory, Kind: string(oracle.KindTask), Feature: "issue-12", PlanPR: "ui", PlanRevision: "rev1",
		Rules:          verify.RulesDecision{Mode: verify.RulesDark, Digest: strings.Repeat("d", 64)},
		PolicyRevision: strings.Repeat("e", 40), InstallRevision: "inst1", ContentVersion: "cv1",
		Gate:            &gate.Decision{Disposition: gate.Pass},
		PendingTimeout:  verify.DefaultPendingTimeout,
		Shape:           &shape.Decision{Disposition: shape.Pass},
		Switches:        &switches.Comparison{Verdict: switches.VerdictPass},
		OracleAvailable: true, Oracle: &oracle.Decision{Disposition: oracle.Pass},
		NonswitchAvailable: true, Nonswitch: &nonswitch.Decision{Disposition: nonswitch.Pass},
		Review: &review.Decision{Disposition: review.Pass},
	}
}

func lightsOnTarget(rev string) authz.Target {
	return authz.Target{
		Operation: authz.OpApproveLightsOn, Scope: authz.Scope{Kind: authz.ScopeRepo, ID: "1000"},
		Subject:  audit.Subject{Kind: audit.SubjectChange, Repo: "1000", ID: "PR_node7"},
		Revision: rev, Paths: []string{"svc/a.go"},
	}
}

func stage(t *testing.T, v verify.Verdict, id string) verify.Stage {
	t.Helper()
	for _, s := range v.Stages {
		if s.ID == id {
			return s
		}
	}
	t.Fatalf("no %s stage in %+v", id, v.Stages)
	return verify.Stage{}
}

func hasReason(v verify.Verdict, id, reason string) bool {
	for _, s := range v.Stages {
		if s.ID == id {
			for _, r := range s.Reasons {
				if r == reason {
					return true
				}
			}
		}
	}
	return false
}

func TestDecide_AllGoodPasses(t *testing.T) { // PIP-2
	t.Parallel()
	v := verify.Decide(good())
	if v.Disposition != verify.Pass || len(v.RequiredApprovals) != 0 || v.Route != verify.RouteDark {
		t.Fatalf("verdict = %s route %s, %+v", v.Disposition, v.Route, v.Stages)
	}
	if v.Digest() == "" || v.Digest() != verify.Decide(good()).Digest() {
		t.Error("the digest of the same inputs must be stable")
	}
}

func TestDecide_Precedence(t *testing.T) { // PIP-2
	t.Parallel()
	pending := func(in *verify.Inputs) { in.Gate = &gate.Decision{Disposition: gate.Pending} }
	retrying := func(in *verify.Inputs) { in.Gate = &gate.Decision{Disposition: gate.Error} }
	blocked := func(in *verify.Inputs) { in.Shape = &shape.Decision{Disposition: shape.Blocked} }
	needs := func(in *verify.Inputs) {
		in.Shape = &shape.Decision{Disposition: shape.NeedsAuthorization, RequiredApprovals: []authz.Target{lightsOnTarget(strings.Repeat("1", 64))}}
	}
	tests := []struct {
		name string
		muts []func(*verify.Inputs)
		want verify.Disposition
	}{
		{"pending", []func(*verify.Inputs){pending}, verify.Pending},
		{"retrying", []func(*verify.Inputs){retrying}, verify.Retrying},
		{"blocked", []func(*verify.Inputs){blocked}, verify.Blocked},
		{"needs authorization", []func(*verify.Inputs){needs}, verify.NeedsAuthorization},
		{"retrying over pending", []func(*verify.Inputs){pending, retrying}, verify.Retrying},
		{"pending over needs authorization", []func(*verify.Inputs){needs, pending}, verify.Pending},
		{"blocked over retrying", []func(*verify.Inputs){retrying, blocked}, verify.Blocked},
		{"blocked over everything", []func(*verify.Inputs){needs, pending, retrying, blocked}, verify.Blocked},
	}
	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			in := good()
			for _, m := range tc.muts {
				m(&in)
			}
			if v := verify.Decide(in); v.Disposition != tc.want {
				t.Errorf("disposition = %s, want %s (%+v)", v.Disposition, tc.want, v.Stages)
			}
		})
	}
}

func TestDecide_NeverPassesWithOutstandingApproval(t *testing.T) { // SEC-10, CON-8
	t.Parallel()
	rev := strings.Repeat("1", 64)
	in := good()
	in.Shape = &shape.Decision{Disposition: shape.NeedsAuthorization, RequiredApprovals: []authz.Target{lightsOnTarget(rev)}}
	if v := verify.Decide(in); v.Disposition != verify.NeedsAuthorization || len(v.RequiredApprovals) != 1 {
		t.Fatalf("without the approval: %s %+v", v.Disposition, v.Stages)
	}
	// An approval for another revision, another place or other paths is not a match.
	for name, mut := range map[string]func(*authz.Target){
		"revision": func(t *authz.Target) { t.Revision = strings.Repeat("2", 64) },
		"subject":  func(t *authz.Target) { t.Subject.ID = "PR_other" },
		"paths":    func(t *authz.Target) { t.Paths = []string{"other.go"} },
	} {
		other := lightsOnTarget(rev)
		mut(&other)
		in.Matched = map[string]bool{verify.TargetKey(other): true}
		if v := verify.Decide(in); v.Disposition == verify.Pass {
			t.Errorf("an approval for another %s passed", name)
		}
	}
	in.Matched = map[string]bool{verify.TargetKey(lightsOnTarget(rev)): true}
	if v := verify.Decide(in); v.Disposition != verify.Pass {
		t.Errorf("with every approval matched: %s %+v", v.Disposition, v.Stages)
	}
	// A stage that wants an approval but names no target can never be satisfied.
	in = good()
	in.Shape = &shape.Decision{Disposition: shape.NeedsAuthorization}
	if v := verify.Decide(in); v.Disposition == verify.Pass {
		t.Error("a needs-authorization stage with no target passed")
	}
}

func TestDecide_UndeclaredNonswitchPassDoesNotMerge(t *testing.T) { // PIP-9
	t.Parallel()
	in := good()
	in.Oracle = &oracle.Decision{Disposition: oracle.Blocked}
	if v := verify.Decide(in); v.Disposition != verify.Blocked || stage(t, v, verify.StageOracle).Disposition != verify.Blocked {
		t.Fatalf("an undeclared change needs the oracle too: %s %+v", v.Disposition, v.Stages)
	}
	in = good()
	in.OracleAvailable, in.Oracle = false, nil
	if v := verify.Decide(in); v.Disposition != verify.Blocked || !hasReason(v, verify.StageOracle, verify.ReasonOracleInputs) {
		t.Fatalf("no oracle source: %s %+v", v.Disposition, v.Stages)
	}
	// A declared change is judged by its nonswitch decision, which holds the oracle evidence, and by the owner's
	// lights-on approval of the declaration (CON-8).
	in = good()
	in.Declared = true
	in.OracleAvailable, in.Oracle = false, nil
	in.Declaration = &verify.Declaration{ImpactRevision: "sha256:" + strings.Repeat("1", 64), RecoveryRevision: "sha256:" + strings.Repeat("2", 64)}
	tg := lightsOnTarget(strings.Repeat("3", 64))
	in.Review = &review.Decision{Disposition: review.NeedsAuthorization, RequiredApprovals: []authz.Target{tg}}
	in.Matched = map[string]bool{verify.TargetKey(tg): true}
	if v := verify.Decide(in); v.Disposition != verify.Pass {
		t.Fatalf("a declared change with a passing nonswitch decision and its approval: %s %+v", v.Disposition, v.Stages)
	}
	in.Nonswitch = &nonswitch.Decision{Disposition: nonswitch.Replan}
	if v := verify.Decide(in); v.Disposition != verify.Blocked {
		t.Errorf("a declared change whose nonswitch decision asks for a replan: %s", v.Disposition)
	}
	in = good()
	in.NonswitchAvailable, in.Nonswitch = false, nil
	if v := verify.Decide(in); v.Disposition != verify.Blocked || !hasReason(v, verify.StageNonswitch, verify.ReasonNonswitchInputs) {
		t.Errorf("no nonswitch result: %s", v.Disposition)
	}
}

func TestDecide_EarlierMemberIntentIsNotEnough(t *testing.T) { // SEC-2
	t.Parallel()
	in := good()
	in.Earlier = []verify.EarlierMember{{PR: 5, Published: true}, {PR: 6, Published: false}}
	v := verify.Decide(in)
	if v.Disposition != verify.Pending || !hasReason(v, verify.StageEarlierMembers, verify.ReasonEarlierUnpublished) {
		t.Fatalf("verdict = %s %+v", v.Disposition, v.Stages)
	}
	in.Earlier[1].Published = true
	if v := verify.Decide(in); v.Disposition != verify.Pass {
		t.Errorf("every earlier member published: %s %+v", v.Disposition, v.Stages)
	}
}

func TestDecide_OtherRequiredCheckPending(t *testing.T) { // PIP-2
	t.Parallel()
	tests := []struct {
		name  string
		state verify.CheckState
		want  verify.Disposition
		why   string
	}{
		{"success", verify.CheckSuccess, verify.Pass, ""},
		{"pending", verify.CheckPending, verify.Pending, verify.ReasonCheckPending},
		{"failed, neutral, skipped or foreign", verify.CheckFailed, verify.Blocked, verify.ReasonCheckFailed},
	}
	for _, tc := range tests {
		in := good()
		in.Checks = []verify.RequiredCheckState{{Name: "ci", AppID: "15368", State: tc.state}}
		v := verify.Decide(in)
		if v.Disposition != tc.want || (tc.why != "" && !hasReason(v, verify.StageRequiredChecks, tc.why)) {
			t.Errorf("%s: %s %+v", tc.name, v.Disposition, v.Stages)
		}
	}
}

func TestDecide_InputsIncompleteBlocks(t *testing.T) { // PIP-2
	t.Parallel()
	in := good()
	in.InputsIncomplete = true
	v := verify.Decide(in)
	if v.Disposition != verify.Blocked || !hasReason(v, verify.StageInputs, verify.ReasonInputsIncomplete) {
		t.Fatalf("verdict = %s %+v", v.Disposition, v.Stages)
	}
}

func TestDecide_FixKindBlocked(t *testing.T) { // INT-10
	t.Parallel()
	in := good()
	in.Kind = string(oracle.KindFix)
	v := verify.Decide(in)
	if v.Disposition != verify.Blocked || !hasReason(v, verify.StageFix, verify.ReasonFixUnwired) {
		t.Fatalf("verdict = %s %+v", v.Disposition, v.Stages)
	}
	in = good()
	in.Origin = verify.OriginHuman
	in.Kind = string(oracle.KindFix)
	// A human pull request carries no plan kind, so the fix check does not apply.
	if v := verify.Decide(in); !stageMissing(v, verify.StageFix) {
		t.Errorf("a human pull request got a fix stage: %+v", v.Stages)
	}
}

func stageMissing(v verify.Verdict, id string) bool {
	for _, s := range v.Stages {
		if s.ID == id {
			return false
		}
	}
	return true
}

func TestDecide_SpecPathEdited(t *testing.T) { // INT-5
	t.Parallel()
	in := good()
	in.SpecPathEdited = true
	v := verify.Decide(in)
	if v.Disposition != verify.Blocked || !hasReason(v, verify.StageSpecPaths, verify.ReasonSpecPathEdited) {
		t.Fatalf("verdict = %s %+v", v.Disposition, v.Stages)
	}
	in.Origin = verify.OriginHuman
	if v := verify.Decide(in); !stageMissing(v, verify.StageSpecPaths) {
		t.Errorf("a human pull request is not held to the spec path rule: %+v", v.Stages)
	}
}

func TestDecide_ProvenanceAppliesToFactoryOnly(t *testing.T) { // NFR-6
	t.Parallel()
	in := good()
	in.TrailerMisses = []verify.TrailerMiss{{SHA: "x", Missing: []string{"Assisted-by"}}}
	if v := verify.Decide(in); v.Disposition != verify.Blocked || !hasReason(v, verify.StageProvenance, verify.ReasonTrailerMissing) {
		t.Fatalf("factory: %s", v.Disposition)
	}
	in.Origin = verify.OriginHuman
	if v := verify.Decide(in); !stageMissing(v, verify.StageProvenance) {
		t.Errorf("human: %+v", v.Stages)
	}
}

func TestDecide_PolicyAndRules(t *testing.T) { // CON-2, SEC-2
	t.Parallel()
	in := good()
	in.PolicyRevision, in.PolicyErr = "", activation.ErrNoActivePolicy
	if v := verify.Decide(in); v.Disposition != verify.Blocked || !hasReason(v, verify.StagePolicy, verify.ReasonNoActivePolicy) {
		t.Errorf("no active policy: %s %+v", v.Disposition, v.Stages)
	}
	in = good()
	in.PolicyErr = &activation.BlockedError{Reason: activation.ReasonHeadMismatch}
	if v := verify.Decide(in); v.Disposition != verify.Blocked || !hasReason(v, verify.StagePolicy, verify.ReasonPolicyBlocked) {
		t.Errorf("blocked policy: %s", v.Disposition)
	}
	in = good()
	in.PolicyErr = errors.New("forge down")
	if v := verify.Decide(in); v.Disposition != verify.Retrying {
		t.Errorf("unreadable policy: %s, want retrying", v.Disposition)
	}
	in = good()
	in.Rules = verify.RulesDecision{Mode: verify.RulesRefused, Reasons: []string{verify.ReasonNoMergeQueue}}
	if v := verify.Decide(in); v.Disposition != verify.Blocked || len(v.Stages) != 1 {
		t.Errorf("refused rules must stop at the first stage: %s %+v", v.Disposition, v.Stages)
	}
	in = good()
	in.Rules = verify.RulesDecision{}
	if v := verify.Decide(in); v.Disposition != verify.Blocked {
		t.Errorf("an undecided rules mode: %s", v.Disposition)
	}
}

func TestDecide_LightsOnRoute(t *testing.T) { // CON-8, #25, FLG-2
	t.Parallel()
	in := good()
	in.Rules = verify.RulesDecision{Mode: verify.RulesLightsOn, Digest: strings.Repeat("d", 64)}
	v := verify.Decide(in)
	if v.Route != verify.RouteLightsOn || v.Disposition != verify.Blocked || !hasReason(v, verify.StageDeclaration, verify.ReasonDeclarationMissing) {
		t.Fatalf("no declaration: %s route %s %+v", v.Disposition, v.Route, v.Stages)
	}
	in.Declaration = &verify.Declaration{ImpactRevision: "sha256:" + strings.Repeat("1", 64), RecoveryRevision: "sha256:" + strings.Repeat("2", 64)}
	in.ContentVersion = ""
	if v := verify.Decide(in); v.Disposition != verify.Blocked || !hasReason(v, verify.StageDeclaration, verify.ReasonContentVersion) {
		t.Fatalf("no content version: %s %+v", v.Disposition, v.Stages)
	}
	in.ContentVersion = "cv"
	in.Review = &review.Decision{Disposition: review.NeedsAuthorization, RequiredApprovals: []authz.Target{lightsOnTarget(strings.Repeat("3", 64))}}
	if v := verify.Decide(in); v.Disposition != verify.NeedsAuthorization {
		t.Fatalf("declared, awaiting the owner: %s %+v", v.Disposition, v.Stages)
	}
	in.Matched = map[string]bool{verify.TargetKey(lightsOnTarget(strings.Repeat("3", 64))): true}
	if v := verify.Decide(in); v.Disposition != verify.Pass {
		t.Fatalf("approved: %s %+v", v.Disposition, v.Stages)
	}
}

func TestDecide_SwitchesNeedAuthorizationForceLightsOn(t *testing.T) { // FLG-2 #11
	t.Parallel()
	in := good()
	in.Origin = verify.OriginHuman
	in.Switches = &switches.Comparison{Verdict: switches.VerdictNeedsAuthorization}
	target := lightsOnTarget(strings.Repeat("4", 64))
	target.Paths = []string{"flags/demo.flagd.json"}
	in.SwitchTargets = []authz.Target{target}
	in.Declaration = &verify.Declaration{ImpactRevision: "sha256:" + strings.Repeat("1", 64), RecoveryRevision: "sha256:" + strings.Repeat("2", 64)}
	v := verify.Decide(in)
	if v.Route != verify.RouteLightsOn || v.Disposition != verify.NeedsAuthorization || len(v.RequiredApprovals) != 1 {
		t.Fatalf("verdict = %s route %s %+v", v.Disposition, v.Route, v.Stages)
	}
	in.Matched = map[string]bool{verify.TargetKey(target): true}
	if v := verify.Decide(in); v.Disposition != verify.Pass {
		t.Fatalf("approved: %s %+v", v.Disposition, v.Stages)
	}
	in = good()
	in.Switches = &switches.Comparison{Verdict: switches.VerdictBlocked}
	if v := verify.Decide(in); v.Disposition != verify.Blocked {
		t.Errorf("blocked switches: %s", v.Disposition)
	}
	in = good()
	in.SwitchIntroErr = errors.New("wrong switch")
	if v := verify.Decide(in); v.Disposition != verify.Blocked || !hasReason(v, verify.StageSwitchIntro, verify.ReasonSwitchIntroduction) {
		t.Errorf("a failed introduction check: %s", v.Disposition)
	}
}

func TestDecide_ReviewAndGate(t *testing.T) { // PIP-2, AGT-3
	t.Parallel()
	in := good()
	in.NoReviews, in.Review = true, nil
	if v := verify.Decide(in); v.Disposition != verify.Pending || !hasReason(v, verify.StageReview, verify.ReasonReviewersNotSent) {
		t.Errorf("no reviews: %s", v.Disposition)
	}
	in = good()
	in.Gate = &gate.Decision{Disposition: gate.Blocked, Reasons: []gate.Reason{gate.ReasonConflict}}
	if v := verify.Decide(in); v.Disposition != verify.Blocked {
		t.Errorf("blocked gate: %s", v.Disposition)
	}
	in = good()
	in.Gate = nil
	if v := verify.Decide(in); v.Disposition != verify.Retrying {
		t.Errorf("no gate decision: %s", v.Disposition)
	}
	in = good()
	in.Shape, in.ShapeErr = nil, shape.ErrNotMember
	if v := verify.Decide(in); v.Disposition != verify.Blocked || !hasReason(v, verify.StageShape, verify.ReasonNotMember) {
		t.Errorf("not a member: %s", v.Disposition)
	}
}

func TestDecide_GatePendingTimeout(t *testing.T) { // PIP-2
	t.Parallel()
	in := good()
	in.Gate = &gate.Decision{Disposition: gate.Pending}
	in.GatePendingFor = time.Hour
	if v := verify.Decide(in); v.Disposition != verify.Pending {
		t.Fatalf("an hour: %s", v.Disposition)
	}
	in.GatePendingFor = 3 * time.Hour
	if v := verify.Decide(in); v.Disposition != verify.Blocked || !hasReason(v, verify.StageGate, verify.ReasonGateTimeout) {
		t.Errorf("three hours: %s %+v", v.Disposition, v.Stages)
	}
}

func TestVerdict_DigestBindsIdentity(t *testing.T) { // SEC-10
	t.Parallel()
	base := verify.Decide(good())
	for name, mut := range map[string]func(*verify.Inputs){
		"head":      func(in *verify.Inputs) { in.HeadSHA = strings.Repeat("9", 40) },
		"candidate": func(in *verify.Inputs) { in.CandidateSHA = strings.Repeat("9", 40) },
		"policy":    func(in *verify.Inputs) { in.PolicyRevision = strings.Repeat("9", 40) },
		"content":   func(in *verify.Inputs) { in.ContentVersion = "other" },
		"pr":        func(in *verify.Inputs) { in.PR = 8 },
		"features":  func(in *verify.Inputs) { in.Features = []string{"x"} },
	} {
		in := good()
		mut(&in)
		if verify.Decide(in).Digest() == base.Digest() {
			t.Errorf("%s did not change the digest", name)
		}
	}
}

func TestDecide_DeclaredChangeWithoutApprovalTargetNeverPasses(t *testing.T) { // PIP-9, CON-8
	t.Parallel()
	in := good()
	in.Declared = true
	in.Nonswitch = &nonswitch.Decision{Disposition: nonswitch.Pass, Approval: &review.Approval{}}
	in.OracleAvailable, in.Oracle = false, nil
	in.Review = &review.Decision{Disposition: review.Pass} // no approval target at all
	v := verify.Decide(in)
	if v.Disposition == verify.Pass {
		t.Fatalf("a declared change passed with no owner approval target: %+v", v.Stages)
	}
	if v.Route != verify.RouteLightsOn || !hasReason(v, verify.StageDeclaration, verify.ReasonDeclarationMissing) {
		t.Errorf("a declared change is lights-on and needs its declaration: route %s %+v", v.Route, v.Stages)
	}
	// With the declaration it still needs a target of the lights-on operation, which only the review can name.
	in.Declaration = &verify.Declaration{ImpactRevision: "sha256:" + strings.Repeat("1", 64), RecoveryRevision: "sha256:" + strings.Repeat("2", 64)}
	if v = verify.Decide(in); v.Disposition == verify.Pass {
		t.Errorf("a declared change with a declaration and no target passed: %+v", v.Stages)
	}
}

func TestDecide_LightsOnRouteWithoutTargetNeverPasses(t *testing.T) { // CON-8, #25
	t.Parallel()
	in := good()
	in.Rules = verify.RulesDecision{Mode: verify.RulesLightsOn, Digest: strings.Repeat("d", 64)}
	in.Declaration = &verify.Declaration{ImpactRevision: "sha256:" + strings.Repeat("1", 64), RecoveryRevision: "sha256:" + strings.Repeat("2", 64)}
	in.Review = &review.Decision{Disposition: review.Pass} // no targets
	if v := verify.Decide(in); v.Disposition == verify.Pass {
		t.Fatalf("a lights-on change with no approval target passed: %+v", v.Stages)
	}
	// A target of another operation is no lights-on approval.
	other := lightsOnTarget(strings.Repeat("3", 64))
	other.Operation = authz.OpApprovePathException
	in.Review = &review.Decision{Disposition: review.Pass, RequiredApprovals: []authz.Target{other}}
	in.Matched = map[string]bool{verify.TargetKey(other): true}
	if v := verify.Decide(in); v.Disposition == verify.Pass {
		t.Errorf("a path-exception approval stood for the lights-on approval: %+v", v.Stages)
	}
}

func TestDecide_PlanItemInvalidBlocks(t *testing.T) { // PIP-1
	t.Parallel()
	in := good()
	in.Shape, in.ShapeErr = nil, errors.New("the declaration is invalid")
	v := verify.Decide(in)
	if v.Disposition != verify.Blocked || !hasReason(v, verify.StageShape, verify.ReasonPlanItemInvalid) {
		t.Errorf("a plan item that is not valid: %s %+v, want blocked with plan-item-invalid", v.Disposition, v.Stages)
	}
	// No shape decision and no error is a source that did not answer: it retries.
	in = good()
	in.Shape = nil
	if v = verify.Decide(in); v.Disposition != verify.Retrying {
		t.Errorf("no shape decision: %s, want retrying", v.Disposition)
	}
}

func TestDecide_ReviewNotPassedNeverPasses(t *testing.T) { // PIP-2
	t.Parallel()
	tests := []struct {
		name string
		disp review.Disposition
		want verify.Disposition
	}{
		{"pending", review.Pending, verify.Pending},
		{"error", review.Error, verify.Retrying},
		{"replan", review.Replan, verify.Blocked},
		{"blocked", review.Blocked, verify.Blocked},
		{"escalated", review.Escalated, verify.Blocked},
		{"unknown", review.Disposition("unheard-of"), verify.Blocked},
	}
	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			in := good()
			in.Review = &review.Decision{Disposition: tc.disp}
			v := verify.Decide(in)
			if v.Disposition == verify.Pass || v.Disposition != tc.want {
				t.Fatalf("disposition = %s, want %s (%+v)", v.Disposition, tc.want, v.Stages)
			}
			if s := stage(t, v, verify.StageReview); s.Disposition != tc.want || !hasReason(v, verify.StageReview, verify.ReasonReviewNotPassed) {
				t.Errorf("review stage = %+v, want %s with review-not-passed", s, tc.want)
			}
		})
	}
}

func TestDecide_StageNeedingApprovalWithNoTargetsNeverPasses(t *testing.T) { // CON-8, FLG-2
	t.Parallel()
	in := good()
	// The switches stage wants an approval and names no target; the review's one target is matched.
	in.Switches = &switches.Comparison{Verdict: switches.VerdictNeedsAuthorization}
	in.SwitchTargets = nil
	rev := strings.Repeat("1", 64)
	tg := lightsOnTarget(rev)
	in.Review = &review.Decision{Disposition: review.NeedsAuthorization, RequiredApprovals: []authz.Target{tg}}
	in.Matched = map[string]bool{verify.TargetKey(tg): true}
	v := verify.Decide(in)
	if v.Disposition == verify.Pass {
		t.Fatalf("passed with a stage whose approval has no target: %+v", v.Stages)
	}
	// The same for a shape decision that needs an approval and names none.
	in = good()
	in.Shape = &shape.Decision{Disposition: shape.NeedsAuthorization}
	in.Review = &review.Decision{Disposition: review.NeedsAuthorization, RequiredApprovals: []authz.Target{tg}}
	in.Matched = map[string]bool{verify.TargetKey(tg): true}
	if v = verify.Decide(in); v.Disposition == verify.Pass {
		t.Errorf("passed with a shape stage whose approval has no target: %+v", v.Stages)
	}
	// And for a review decision that needs an approval and names none, even when the shape stage's one target is
	// matched: the matched target must not stand for the review's approval (CON-8).
	in = good()
	in.Shape = &shape.Decision{Disposition: shape.NeedsAuthorization, RequiredApprovals: []authz.Target{tg}}
	in.Review = &review.Decision{Disposition: review.NeedsAuthorization}
	in.Matched = map[string]bool{verify.TargetKey(tg): true}
	if v = verify.Decide(in); v.Disposition == verify.Pass {
		t.Errorf("passed with a review stage whose approval has no target: %+v", v.Stages)
	}
}

func hasStage(v verify.Verdict, id string) bool {
	for _, s := range v.Stages {
		if s.ID == id {
			return true
		}
	}
	return false
}

func TestDecide_DeclaredChangeIsJudgedByNonswitchAlone(t *testing.T) { // PIP-9
	t.Parallel()
	for _, tc := range []struct {
		name string
		disp nonswitch.Disposition
		want verify.Disposition
	}{
		{"pending", nonswitch.Pending, verify.Pending},
		{"error", nonswitch.Error, verify.Retrying},
	} {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			in := good()
			in.Declared, in.Kind = true, string(oracle.KindFeatureDark)
			in.OracleAvailable, in.Oracle = false, nil
			in.Nonswitch = &nonswitch.Decision{Disposition: tc.disp}
			in.Declaration = &verify.Declaration{ImpactRevision: "sha256:" + strings.Repeat("1", 64), RecoveryRevision: "sha256:" + strings.Repeat("2", 64)}
			tg := lightsOnTarget(strings.Repeat("3", 64))
			in.Review = &review.Decision{Disposition: review.NeedsAuthorization, RequiredApprovals: []authz.Target{tg}}
			in.Matched = map[string]bool{verify.TargetKey(tg): true}
			v := verify.Decide(in)
			if v.Disposition != tc.want || hasStage(v, verify.StageOracle) {
				t.Errorf("disposition = %s, want %s with no oracle stage: %+v", v.Disposition, tc.want, v.Stages)
			}
		})
	}
}

func TestDecide_AgentBranchWithoutFactoryOriginIsBlocked(t *testing.T) { // P2, INT-5, INT-18, NFR-6
	t.Parallel()
	in := good()
	in.Origin, in.AgentBranch = verify.OriginHuman, true
	v := verify.Decide(in)
	if v.Disposition != verify.Blocked || !hasReason(v, verify.StageIdentity, verify.ReasonAgentBranchUnbound) {
		t.Fatalf("an agent branch with no factory origin: %s %+v", v.Disposition, v.Stages)
	}
	in.AgentBranch = false
	if v = verify.Decide(in); hasStage(v, verify.StageIdentity) {
		t.Errorf("a human branch got the identity stage: %+v", v.Stages)
	}
}

func TestDecide_TargetsCompleteOnlyWhenEveryTargetStageAnswered(t *testing.T) { // CON-8, SEC-10
	t.Parallel()
	if v := verify.Decide(good()); !v.TargetsComplete {
		t.Fatal("a verdict that decided every stage must have complete targets")
	}
	for name, mut := range map[string]func(*verify.Inputs){
		"no reviews":       func(in *verify.Inputs) { in.NoReviews = true },
		"review nil":       func(in *verify.Inputs) { in.Review = nil },
		"review error":     func(in *verify.Inputs) { in.Review = &review.Decision{Disposition: review.Error} },
		"no shape":         func(in *verify.Inputs) { in.Shape = nil },
		"shape error":      func(in *verify.Inputs) { in.Shape, in.ShapeErr = nil, errors.New("bad item") },
		"no switches":      func(in *verify.Inputs) { in.Switches = nil },
		"incomplete":       func(in *verify.Inputs) { in.InputsIncomplete = true },
		"no policy":        func(in *verify.Inputs) { in.PolicyRevision, in.PolicyErr = "", activation.ErrNoActivePolicy },
		"refused rules":    func(in *verify.Inputs) { in.Rules = verify.RulesDecision{Mode: verify.RulesRefused} },
		"shape not member": func(in *verify.Inputs) { in.Shape, in.ShapeErr = nil, shape.ErrNotMember },
	} {
		t.Run(name, func(t *testing.T) {
			t.Parallel()
			in := good()
			mut(&in)
			if v := verify.Decide(in); v.TargetsComplete {
				t.Errorf("targets complete although %s", name)
			}
		})
	}
}

func TestDecide_AdvisoryRulesStagePasses(t *testing.T) { // PIP-1
	t.Parallel()
	in := good()
	in.Rules = verify.RulesDecision{Mode: verify.RulesAdvisory, Reasons: []string{verify.ReasonVerifyAdvisory}, Digest: strings.Repeat("d", 64)}
	v := verify.Decide(in)
	if s := stage(t, v, verify.StageRules); s.Disposition != verify.Pass || !hasReason(v, verify.StageRules, verify.ReasonVerifyAdvisory) {
		t.Fatalf("rules stage = %+v, want a pass with %s", s, verify.ReasonVerifyAdvisory)
	}
	if v.Route != verify.RouteDark {
		t.Fatalf("route = %s, want dark", v.Route)
	}
	if got := verify.Render(v).Summary; !strings.Contains(got, "not a required check on this branch") {
		t.Fatalf("summary lacks the advisory note:\n%s", got)
	}
}
