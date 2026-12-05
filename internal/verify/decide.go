// Copyright 2026 The Lightsout Authors
// SPDX-License-Identifier: Apache-2.0

package verify

import (
	"errors"
	"slices"
	"time"

	"github.com/elliott-davis/lightsout/internal/activation"
	"github.com/elliott-davis/lightsout/internal/authz"
	"github.com/elliott-davis/lightsout/internal/forge"
	"github.com/elliott-davis/lightsout/internal/gate"
	"github.com/elliott-davis/lightsout/internal/nonswitch"
	"github.com/elliott-davis/lightsout/internal/oracle"
	"github.com/elliott-davis/lightsout/internal/review"
	"github.com/elliott-davis/lightsout/internal/shape"
	"github.com/elliott-davis/lightsout/internal/switches"
)

// DefaultPendingTimeout is how long a gate may stay pending before the verdict blocks (the 2 hours of the WI-13 backlog note).
const DefaultPendingTimeout = 2 * time.Hour

// Reasons of the stages. A reason is a fixed word, never repository text.
const (
	ReasonNoActivePolicy      = "no-active-policy"
	ReasonPolicyBlocked       = "policy-blocked"
	ReasonPolicyUnavailable   = "policy-unavailable"
	ReasonInputsIncomplete    = "inputs-incomplete"
	ReasonTrailerMissing      = "provenance-trailer-missing"
	ReasonSpecPathEdited      = "spec-path-edited"
	ReasonFixUnwired          = "fix-merge-unwired"
	ReasonNotMember           = "not-member"
	ReasonShapeBlocked        = "shape-blocked"
	ReasonSwitchesBlocked     = "switches-blocked"
	ReasonSwitchIntroduction  = "switch-introduction"
	ReasonOracleInputs        = "oracle-inputs-unavailable"
	ReasonOracleNotPassed     = "oracle-not-passed"
	ReasonNonswitchInputs     = "nonswitch-inputs-unavailable"
	ReasonNonswitchNotPassed  = "nonswitch-not-passed"
	ReasonDeclarationMissing  = "declaration-missing"
	ReasonContentVersion      = "content-version-unknown"
	ReasonReviewersNotSent    = "reviewers-not-dispatched"
	ReasonReviewNotPassed     = "review-not-passed"
	ReasonEarlierUnpublished  = "earlier-member-unpublished"
	ReasonCheckPending        = "required-check-pending"
	ReasonCheckFailed         = "required-check-failed"
	ReasonApprovalMissing     = "approval-missing"
	ReasonGateTimeout         = "gate-pending-timeout"
	ReasonGateNotPassed       = "gate-not-passed"
	ReasonSwitchNeedsApproval = "switch-needs-approval"
	ReasonRulesLightsOn       = "rules-lights-on"
	ReasonCandidateLimit      = "candidate-limit"
	ReasonCandidateRevoked    = "candidate-revoked"
	ReasonCandidateEjected    = "candidate-ejected"
	ReasonCandidateLeftQueue  = "candidate-left-queue"
	ReasonLightsOnApproval    = "lights-on-approval-missing"
	ReasonPlanItemInvalid     = "plan-item-invalid"
	ReasonRulesRefused        = "rules-refused"
	ReasonAgentBranchUnbound  = "agent-branch-unbound"
	// ReasonNonswitchChanged withdraws or revokes a pass whose stored non-switchable record is no longer the one the
	// fresh evaluation makes (PIP-9). ReasonNonswitchRecordUnstorable blocks a pass whose record the store would refuse.
	ReasonNonswitchChanged          = "nonswitch-changed"
	ReasonNonswitchRecordUnstorable = "nonswitch-record-unstorable"
)

// CheckState is what the forge shows for another required check on the candidate.
type CheckState int

// Check states. Only a success from the pinned App is CheckSuccess: a failure, a neutral or skipped conclusion and
// a run of another App are CheckFailed, and a missing or unfinished run is CheckPending.
const (
	CheckPending CheckState = iota
	CheckSuccess
	CheckFailed
)

// RequiredCheckState is the state of one other required check of the branch.
type RequiredCheckState struct {
	Name  string
	AppID string
	State CheckState
}

// EarlierMember is an earlier member of the candidate's chain. A later member may pass only once every earlier one has
// published its pass for its current candidate: an intent alone is not enough (SEC-2).
type EarlierMember struct {
	PR        int
	Published bool
}

// Inputs is everything [Decide] judges. Collect gathers it, Decide is pure.
type Inputs struct {
	Forge        string
	Repo         forge.RepoID
	PR           int
	Change       string
	HeadSHA      string
	BaselineSHA  string
	CandidateSHA string
	GroupBaseSHA string

	Origin       Origin
	Kind         string
	Feature      string
	PlanPR       string
	PlanRevision string
	Features     []string

	Rules          RulesDecision
	PolicyRevision string
	// PolicyErr is why no policy applies: [activation.ErrNoActivePolicy], a *[activation.BlockedError], or another
	// error (the policy could not be read, which retries).
	PolicyErr       error
	InstallRevision string
	// InputsIncomplete says a forge answer was cut short (forge.ErrIncomplete) or a source limit was reached.
	InputsIncomplete bool

	ContentVersion string
	Declaration    *Declaration
	// ContractLightsOn is the effective contract's lightsOn.
	ContractLightsOn bool

	// AgentBranch says the pull request's head is a branch of the factory's own namespace in this repository, whatever
	// the plan lookup says (NFR-6): provenance is checked for it as for a factory pull request.
	AgentBranch bool
	// Factory origin evidence.
	TrailerMisses  []TrailerMiss
	SpecPathEdited bool

	Gate           *gate.Decision
	GatePendingFor time.Duration // how long the gate has been pending, 0 when it is not
	PendingTimeout time.Duration

	Shape    *shape.Decision
	ShapeErr error

	Switches *switches.Comparison
	// SwitchTargets are the CON-8 targets over the files that define a changed switch, one per owner area.
	SwitchTargets  []authz.Target
	SwitchIntroErr error

	OracleAvailable bool
	Oracle          *oracle.Decision

	NonswitchAvailable bool
	Nonswitch          *nonswitch.Decision
	Declared           bool

	Review    *review.Decision
	NoReviews bool

	Earlier []EarlierMember
	Checks  []RequiredCheckState

	// Matched holds the [TargetKey] of every required approval that has a valid pending decision now.
	Matched map[string]bool
}

// RouteFor is the route a change takes: lights-on when the rules leave a bypass unknown (#25), when a switch change
// needs authorization (FLG-2, #11), when the contract says so (CON-8), or when the plan declares the change
// non-switchable (PIP-9), whose approval is the owner's lights-on approval.
func RouteFor(rules RulesMode, sw *switches.Comparison, contractLightsOn, declared bool) Route {
	if rules == RulesLightsOn || contractLightsOn || declared || (sw != nil && sw.Verdict == switches.VerdictNeedsAuthorization) {
		return RouteLightsOn
	}
	// RulesAdvisory takes the dark route: the rules hold apart from the requirement, so the verdict is the one the dark
	// route gives, and nothing gates on it.
	return RouteDark
}

type deciding struct {
	in      Inputs
	v       Verdict
	targets []authz.Target
	needs   bool // some stage needs an approval
	// unsatisfiable is set by a stage that needs an approval and names no target of its own: whatever other stages
	// contribute, the approvals stay outstanding.
	unsatisfiable bool
}

func (d *deciding) stage(id string, disp Disposition, reasons ...string) {
	d.v.Stages = append(d.v.Stages, Stage{ID: id, Disposition: disp, Reasons: reasons})
}

// Decide decides a member's verdict. It is pure and deterministic, and fails closed: anything unknown blocks.
func Decide(in Inputs) Verdict {
	d := &deciding{in: in}
	d.v = Verdict{
		Forge: in.Forge, Repo: in.Repo, PR: in.PR, Change: in.Change, HeadSHA: in.HeadSHA, BaselineSHA: in.BaselineSHA,
		CandidateSHA: in.CandidateSHA, GroupBaseSHA: in.GroupBaseSHA, Origin: in.Origin, Kind: in.Kind, Feature: in.Feature,
		PlanPR: in.PlanPR, PlanRevision: in.PlanRevision, PolicyRevision: in.PolicyRevision, InstallRevision: in.InstallRevision,
		ContentVersion: in.ContentVersion, Rules: in.Rules, Features: slices.Clone(in.Features), Gate: in.Gate, Shape: in.Shape,
		Switches: in.Switches, Oracle: in.Oracle, Nonswitch: in.Nonswitch, Review: in.Review,
		Route: RouteFor(in.Rules.Mode, in.Switches, in.ContractLightsOn, in.Declared),
	}
	if !d.rules() || !d.policy() {
		return d.finish()
	}
	if in.InputsIncomplete {
		d.stage(StageInputs, Blocked, ReasonInputsIncomplete)
		return d.finish()
	}
	factory := in.Origin == OriginFactory
	if factory || in.AgentBranch {
		d.provenance()
	}
	if in.AgentBranch && !factory {
		// A branch of the factory's namespace that no plan binding claims is not a human's change: it must not take
		// the human route to a dark pass, whatever its trailers say (P2, INT-5, INT-18, NFR-6).
		d.stage(StageIdentity, Blocked, ReasonAgentBranchUnbound)
	}
	if factory {
		d.factory()
	}
	d.gate()
	d.shape()
	d.switches(factory)
	d.oracleAndNonswitch(factory)
	d.declaration()
	d.review()
	d.v.TargetsComplete = in.Shape != nil && in.ShapeErr == nil && in.Switches != nil && in.Review != nil && !in.NoReviews &&
		in.Review.Disposition != review.Error
	d.earlier()
	d.requiredChecks()
	return d.finish()
}

func (d *deciding) rules() bool {
	switch d.in.Rules.Mode {
	case RulesDark:
		d.stage(StageRules, Pass, d.in.Rules.Reasons...)
	case RulesLightsOn:
		d.stage(StageRules, Pass, d.in.Rules.Reasons...)
	case RulesAdvisory:
		d.stage(StageRules, Pass, d.in.Rules.Reasons...)
	case RulesRefused:
		d.stage(StageRules, Blocked, d.in.Rules.Reasons...)
		return false
	default:
		d.stage(StageRules, Blocked, ReasonRulesIncomplete)
		return false
	}
	return true
}

func (d *deciding) policy() bool {
	var be *activation.BlockedError
	switch err := d.in.PolicyErr; {
	case err == nil && d.in.PolicyRevision != "":
		d.stage(StagePolicy, Pass)
		return true
	case errors.Is(err, activation.ErrNoActivePolicy) || (err == nil):
		d.stage(StagePolicy, Blocked, ReasonNoActivePolicy)
	case errors.As(err, &be):
		d.stage(StagePolicy, Blocked, ReasonPolicyBlocked)
	default:
		d.stage(StagePolicy, Retrying, ReasonPolicyUnavailable)
	}
	return false
}

// provenance checks the trailers of every commit of a factory pull request or of a pull request on a factory branch
// (NFR-6).
func (d *deciding) provenance() {
	if len(d.in.TrailerMisses) > 0 {
		d.stage(StageProvenance, Blocked, ReasonTrailerMissing)
	} else {
		d.stage(StageProvenance, Pass)
	}
}

// factory runs the checks that apply only to pull requests of a plan.
func (d *deciding) factory() {
	if d.in.SpecPathEdited {
		d.stage(StageSpecPaths, Blocked, ReasonSpecPathEdited)
	} else {
		d.stage(StageSpecPaths, Pass)
	}
	if d.in.Kind == string(oracle.KindFix) {
		d.stage(StageFix, Blocked, ReasonFixUnwired)
	}
}

func (d *deciding) gate() {
	g := d.in.Gate
	if g == nil {
		d.stage(StageGate, Retrying, ReasonGateNotPassed)
		return
	}
	switch g.Disposition {
	case gate.Pass:
		d.stage(StageGate, Pass)
	case gate.Pending:
		if d.in.PendingTimeout > 0 && d.in.GatePendingFor > d.in.PendingTimeout {
			d.stage(StageGate, Blocked, ReasonGateTimeout)
		} else {
			d.stage(StageGate, Pending, reasonStrings(g.Reasons, ReasonGateNotPassed)...)
		}
	case gate.Blocked:
		d.stage(StageGate, Blocked, reasonStrings(g.Reasons, ReasonGateNotPassed)...)
	case gate.Error:
		d.stage(StageGate, Retrying, reasonStrings(g.Reasons, ReasonGateNotPassed)...)
	default:
		d.stage(StageGate, Blocked, ReasonGateNotPassed)
	}
}

func reasonStrings[R ~string](rs []R, fallback string) []string {
	out := make([]string, 0, len(rs))
	for _, r := range rs {
		out = append(out, string(r))
	}
	if len(out) == 0 {
		out = append(out, fallback)
	}
	return out
}

func (d *deciding) shape() {
	if errors.Is(d.in.ShapeErr, shape.ErrNotMember) {
		d.stage(StageShape, Blocked, ReasonNotMember)
		return
	}
	if d.in.ShapeErr != nil {
		// The plan item comes from the plan alone, so a refusal of it is the same on every retry (PIP-1).
		d.stage(StageShape, Blocked, ReasonPlanItemInvalid)
		return
	}
	s := d.in.Shape
	if s == nil {
		d.stage(StageShape, Retrying, ReasonShapeBlocked)
		return
	}
	switch s.Disposition {
	case shape.Pass:
		d.stage(StageShape, Pass)
	case shape.NeedsAuthorization:
		d.needs = true
		d.targets = append(d.targets, s.RequiredApprovals...)
		d.unsatisfiable = d.unsatisfiable || len(s.RequiredApprovals) == 0
		d.stage(StageShape, NeedsAuthorization, ReasonApprovalMissing)
	case shape.Blocked, shape.Error:
		d.stage(StageShape, Blocked, d.shapeReasons(s)...)
	default:
		d.stage(StageShape, Blocked, ReasonShapeBlocked)
	}
}

// shapeReasons names the gates of s that did not pass.
func (d *deciding) shapeReasons(s *shape.Decision) []string {
	var rs []string
	for i := range s.Results {
		if s.Results[i].Disposition != shape.Pass {
			rs = append(rs, string(s.Results[i].Reason))
		}
	}
	return append(rs, ReasonShapeBlocked)
}

func (d *deciding) switches(factory bool) {
	c := d.in.Switches
	if c == nil {
		d.stage(StageSwitches, Retrying, ReasonSwitchesBlocked)
		return
	}
	switch c.Verdict {
	case switches.VerdictPass:
		d.stage(StageSwitches, Pass)
	case switches.VerdictNeedsAuthorization:
		d.needs = true
		d.targets = append(d.targets, d.in.SwitchTargets...)
		d.unsatisfiable = d.unsatisfiable || len(d.in.SwitchTargets) == 0
		d.stage(StageSwitches, NeedsAuthorization, ReasonSwitchNeedsApproval)
	case switches.VerdictBlocked, switches.VerdictError:
		d.stage(StageSwitches, Blocked, ReasonSwitchesBlocked)
	default:
		d.stage(StageSwitches, Blocked, ReasonSwitchesBlocked)
	}
	if factory {
		if d.in.SwitchIntroErr != nil {
			d.stage(StageSwitchIntro, Blocked, ReasonSwitchIntroduction)
		} else {
			d.stage(StageSwitchIntro, Pass)
		}
	}
}

// oracleAndNonswitch applies PIP-9 and PIP-13: the nonswitch evaluation runs for every factory change. A declared
// change is judged by it alone, because its decision holds the oracle evidence it needs. An undeclared change needs
// the nonswitch decision and, for feature-dark and task work, the dark-merge oracle as well, so a pass of the
// nonswitch evaluation of an undeclared change never merges by itself.
func (d *deciding) oracleAndNonswitch(factory bool) {
	if !factory {
		return
	}
	if ns := d.in.Nonswitch; ns == nil {
		d.stage(StageNonswitch, Blocked, ReasonNonswitchInputs)
	} else {
		disp, reason := mapNonswitch(ns.Disposition)
		d.stage(StageNonswitch, disp, reason)
	}
	if d.in.Declared {
		return // a declared change is judged by its nonswitch decision alone (PIP-9)
	}
	if d.in.Kind != string(oracle.KindFeatureDark) && d.in.Kind != string(oracle.KindTask) {
		return
	}
	switch o := d.in.Oracle; {
	case !d.in.OracleAvailable:
		d.stage(StageOracle, Blocked, ReasonOracleInputs)
	case o == nil:
		d.stage(StageOracle, Retrying, ReasonOracleNotPassed)
	case o.Disposition == oracle.Pass:
		d.stage(StageOracle, Pass)
	case o.Disposition == oracle.Pending:
		d.stage(StageOracle, Pending, reasonStrings(o.Reasons, ReasonOracleNotPassed)...)
	case o.Disposition == oracle.Blocked:
		d.stage(StageOracle, Blocked, reasonStrings(o.Reasons, ReasonOracleNotPassed)...)
	default:
		d.stage(StageOracle, Retrying, reasonStrings(o.Reasons, ReasonOracleNotPassed)...)
	}
}

func mapNonswitch(d nonswitch.Disposition) (Disposition, string) {
	switch d {
	case nonswitch.Pass:
		return Pass, ""
	case nonswitch.Pending:
		return Pending, ReasonNonswitchNotPassed
	case nonswitch.Error:
		return Retrying, ReasonNonswitchNotPassed
	case nonswitch.Replan, nonswitch.Blocked:
		return Blocked, ReasonNonswitchNotPassed
	}
	return Blocked, ReasonNonswitchNotPassed
}

func (d *deciding) declaration() {
	if d.v.Route != RouteLightsOn {
		return
	}
	switch {
	case d.in.Declaration == nil:
		d.stage(StageDeclaration, Blocked, ReasonDeclarationMissing)
	case d.in.ContentVersion == "":
		d.stage(StageDeclaration, Blocked, ReasonContentVersion)
	default:
		d.stage(StageDeclaration, Pass)
	}
}

func (d *deciding) review() {
	if d.in.NoReviews || d.in.Review == nil {
		d.stage(StageReview, Pending, ReasonReviewersNotSent)
		return
	}
	r := d.in.Review
	d.targets = append(d.targets, r.RequiredApprovals...)
	switch r.Disposition {
	case review.Pass:
		d.stage(StageReview, Pass)
	case review.NeedsAuthorization:
		d.needs = true
		d.unsatisfiable = d.unsatisfiable || len(r.RequiredApprovals) == 0
		d.stage(StageReview, NeedsAuthorization, ReasonApprovalMissing)
	case review.Pending:
		d.stage(StageReview, Pending, ReasonReviewNotPassed)
	case review.Error:
		d.stage(StageReview, Retrying, ReasonReviewNotPassed)
	case review.Replan, review.Blocked, review.Escalated:
		d.stage(StageReview, Blocked, ReasonReviewNotPassed)
	default:
		d.stage(StageReview, Blocked, ReasonReviewNotPassed)
	}
}

func (d *deciding) earlier() {
	for _, m := range d.in.Earlier {
		if !m.Published {
			d.stage(StageEarlierMembers, Pending, ReasonEarlierUnpublished)
			return
		}
	}
	if len(d.in.Earlier) > 0 {
		d.stage(StageEarlierMembers, Pass)
	}
}

func (d *deciding) requiredChecks() {
	disp := Pass
	var reasons []string
	for _, c := range d.in.Checks {
		switch c.State {
		case CheckSuccess:
		case CheckFailed:
			disp, reasons = Blocked, append(reasons, ReasonCheckFailed)
		case CheckPending:
			if disp != Blocked {
				disp = Pending
			}
			reasons = append(reasons, ReasonCheckPending)
		default:
			disp, reasons = Blocked, append(reasons, ReasonCheckFailed)
		}
	}
	if len(d.in.Checks) > 0 {
		d.stage(StageRequiredChecks, disp, slices.Compact(reasons)...)
	}
}

// finish computes the approvals stage and the overall disposition.
func (d *deciding) finish() Verdict {
	v := d.v
	v.RequiredApprovals = sortTargets(d.targets)
	outstanding := false
	for i := range v.RequiredApprovals {
		if !d.in.Matched[TargetKey(v.RequiredApprovals[i])] {
			outstanding = true
		}
	}
	if (d.needs && len(v.RequiredApprovals) == 0) || d.unsatisfiable {
		outstanding = true // a stage wants an approval that names no target: nothing can satisfy it
	}
	// A lights-on or declared change passes only on an owner's lights-on approval (CON-8, PIP-9): with no such target
	// nothing can satisfy it, so it never passes.
	missingLightsOn := (v.Route == RouteLightsOn || d.in.Declared) &&
		!slices.ContainsFunc(v.RequiredApprovals, func(t authz.Target) bool { return t.Operation == authz.OpApproveLightsOn })
	if missingLightsOn {
		outstanding = true
	}
	if len(v.RequiredApprovals) > 0 || d.needs || missingLightsOn {
		if outstanding {
			reasons := []string{ReasonApprovalMissing}
			if missingLightsOn {
				reasons = append(reasons, ReasonLightsOnApproval)
			}
			v.Stages = append(v.Stages, Stage{ID: StageApprovals, Disposition: NeedsAuthorization, Reasons: reasons})
		} else {
			v.Stages = append(v.Stages, Stage{ID: StageApprovals, Disposition: Pass})
		}
	}
	disp := Pass
	for _, s := range v.Stages {
		sd := s.Disposition
		if sd == NeedsAuthorization && s.ID != StageApprovals && !outstanding {
			continue // satisfied by its approvals
		}
		disp = worse(disp, sd)
	}
	v.Disposition = disp
	return v
}
