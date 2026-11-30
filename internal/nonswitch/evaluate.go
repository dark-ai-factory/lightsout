// Copyright 2026 The Lightsout Authors
// SPDX-License-Identifier: Apache-2.0

package nonswitch

import (
	"cmp"
	"regexp"
	"slices"
	"unicode/utf8"

	"github.com/elliott-davis/lightsout/internal/contract"
	"github.com/elliott-davis/lightsout/internal/gate"
	"github.com/elliott-davis/lightsout/internal/oracle"
	"github.com/elliott-davis/lightsout/internal/pathglob"
	"github.com/elliott-davis/lightsout/internal/review"
)

var (
	fullSHA       = regexp.MustCompile(`^([0-9a-f]{40}|[0-9a-f]{64})$`)
	qualification = regexp.MustCompile(`^sha256:[0-9a-f]{64}$`)
)

// defaultMatchBudget bounds the pattern matching of one isolation check, in the units of matchWork. It is the
// default limit of contract's resolve budget.
const defaultMatchBudget int64 = 1_600_000_000

// matchWork is the work, in units, charged for matching a pattern against a path. It mirrors contract's matchWork:
// matching is memoized per segment pair, so (pattern runes + 1) times (path runes + 1) bounds it, and 16 covers the
// fixed overhead.
func matchWork(patternRunes, pathRunes int) int64 {
	return int64(patternRunes+1)*int64(pathRunes+1) + 16
}

// workBudget bounds the work of one evaluation. It is not safe for concurrent use.
type workBudget struct {
	limit, spent int64
}

func (b *workBudget) over() bool { return b.spent > b.limit }

// match is p.Match(path) charged to the budget. Once the budget is over it stops matching: the caller must check
// over() and fail closed.
func (b *workBudget) match(p pathglob.Pattern, path string, pathRunes int) bool {
	b.spent += matchWork(p.Runes(), pathRunes)
	if b.over() {
		return false
	}
	return p.Match(path)
}

// Obligation IDs. They are stable strings: checks and WI-18 refer to them.
const (
	IDDeclaration = "declaration"
	IDCoverage    = "coverage"
	IDUndeclared  = "undeclared"
	IDGates       = "gates"
	IDSideEffects = "side-effects"
	IDMigration   = "migration"
	IDIsolation   = "isolation"
)

// Disposition is the outcome of an obligation or of the whole change, ordered error > blocked > replan > pending >
// pass. An unknown value ranks as error.
type Disposition string

// Dispositions.
const (
	// Pass means the obligation holds.
	Pass Disposition = "pass"
	// Pending means evidence may still arrive. Retry later.
	Pending Disposition = "pending"
	// Replan means the plan must change: add coverage, declare the change non-switchable or split it.
	Replan Disposition = "replan"
	// Blocked is terminal for this evidence: repair the cause.
	Blocked Disposition = "blocked"
	// Error means the input is unusable.
	Error Disposition = "error"
)

func (d Disposition) rank() int {
	switch d {
	case Pass:
		return 0
	case Pending:
		return 1
	case Replan:
		return 2
	case Blocked:
		return 3
	case Error:
		return 4
	default:
		return 4 // an unknown disposition is as bad as an error
	}
}

// Reason says why an obligation or the change did not pass. A reason is a fixed word, never repository text.
type Reason string

// Reasons. ReasonNotApplicable is the reason of a pass that does not apply.
const (
	ReasonNone                Reason = ""
	ReasonInvalidInput        Reason = "invalid-input"
	ReasonNotApplicable       Reason = "not-applicable"
	ReasonInvalidDeclaration  Reason = "invalid-declaration"
	ReasonCoverageMissing     Reason = "coverage-missing"
	ReasonUndeclared          Reason = "undeclared-non-switchable"
	ReasonDetectionIncomplete Reason = "detection-incomplete"
	ReasonGatesNotPassed      Reason = "gates-not-passed"
	ReasonErrantSideEffect    Reason = "errant-side-effect"
	ReasonProtectedPath       Reason = "protected-path"
	ReasonOracleEvidence      Reason = "oracle-evidence"
	ReasonNotIsolated         Reason = "not-isolated"
	ReasonAwaitingExpandTrain Reason = "awaiting-expand-train"
	// ReasonDetectionMissing: detection has not run, so nothing is known about non-switchable changes.
	ReasonDetectionMissing Reason = "detection-missing"
	// ReasonTooComplex means the declared patterns and findings exceed the matching work budget (SEC-1).
	ReasonTooComplex Reason = "too-complex"
	// ReasonCategoryMismatch: detection found a change of another category than the declared one.
	ReasonCategoryMismatch Reason = "category-mismatch"
	// ReasonIsolationUnattested: no independent reviewer attested that the diff holds only the declared change.
	ReasonIsolationUnattested Reason = "isolation-unattested"
	// ReasonDeclarationUnsupported: detection is complete but found no change of the declared category inside the
	// declared paths, so nothing corroborates the declaration.
	ReasonDeclarationUnsupported Reason = "declaration-unsupported"
	// ReasonAwaitingContractTrain: the contract phase is not yet assigned to a train.
	ReasonAwaitingContractTrain Reason = "contract-train-unassigned"
	// ReasonExpandNotInPlan: Verify found no single expand change for this contract phase in the contract's own
	// approved plan, so no expand evidence can be bound to it.
	ReasonExpandNotInPlan Reason = "expand-not-in-plan"
	// ReasonExpandNotBound: the plan names exactly one expand change, but it has no complete intake binding yet. The
	// contract waits for the binding instead of blocking.
	ReasonExpandNotBound Reason = "expand-not-bound"
)

// Action says what to do next.
type Action string

// Actions.
const (
	ActionNone                Action = ""
	ActionFixDeclaration      Action = "fix-declaration"
	ActionAddCoverageOrPlan   Action = "add-coverage-or-replan"
	ActionDeclareOrReplan     Action = "declare-or-replan"
	ActionRerunDetection      Action = "rerun-detection"
	ActionRerunGates          Action = "rerun-gates"
	ActionRepairSideEffect    Action = "repair-side-effect"
	ActionShipExpandInTrain   Action = "ship-expand-in-train"
	ActionRunDetection        Action = "run-detection"
	ActionAttestIsolation     Action = "attest-isolation"
	ActionAssignContractTrain Action = "assign-contract-train"
	// ActionPlanExpandWithContract: replan so the plan holds exactly one expand-phase change of the same migration.
	ActionPlanExpandWithContract Action = "plan-expand-with-contract"
)

// Obligation is the verdict for one part of the change. Evidence lines are raw text.
type Obligation struct {
	ID          string
	Disposition Disposition
	Reason      Reason
	Action      Action
	Evidence    []string
}

// Finding is a changed path that detection found to be non-switchable, with its category.
type Finding struct {
	Path string
	Category
}

// Detection is the result of scanning the candidate for non-switchable changes (WI-14b). It is bound to the
// candidate SHA. Findings are untrusted: they come from parsing the candidate.
type Detection struct {
	CandidateSHA string
	// Complete is false when the scan could not finish, and then nothing is known.
	Complete bool
	Findings []Finding
}

// IsolationEvidence is an independent reviewer's finding that the diff at HeadSHA contains only the declared change,
// including within shared files (INT-18). Path matching cannot tell two logical changes in one file apart: this
// evidence can. It is bound to the head and to the exact declaration digest.
type IsolationEvidence struct {
	HeadSHA           string
	DeclarationDigest string
	Attester          string
	Isolated          bool
}

// ExpandEvidence is what WI-26 looked up about the expand train a contract-phase change depends on.
type ExpandEvidence struct {
	// Record is the expand change's record.
	Record Record
	// MergeSHA, Train and Qualification are the expand change's merge, train and qualified manifest digest.
	MergeSHA      string
	Train         string
	Qualification string
	// Qualified is true when the expand train qualified in production.
	Qualified bool
	// Seq is the expand merge's train sequence number, as union assigned it.
	Seq int
}

// ContractAssignment is the train WI-26 assigned a contract-phase change to, after its expand merge's train.
type ContractAssignment struct {
	Change, Train            string
	Seq                      int
	ExpandMerge, ExpandTrain string
}

// ExpandKey names the expand change of a contract-phase change, as Verify finds it in the contract's own approved plan.
type ExpandKey struct {
	Change string
	PR     int
}

// Input is everything [Evaluate] needs besides the effective contract.
type Input struct {
	// Change and Target name the change. BaselineSHA is the oracle's baseline.
	Change      string
	Target      gate.Target
	BaselineSHA string
	// Kind, Issue and AuthorizationID are the oracle's.
	Kind            oracle.Kind
	Issue           int
	AuthorizationID string
	// Declaration is the plan's declaration, or nil for a switchable change. History is its persisted history.
	Declaration *Declaration
	History     History
	// Gate is the gate decision of the change, and Oracle the oracle decision. Oracle is required: oracle.Evaluate
	// handles zero oracles and keeps protected-path.
	Gate   gate.Decision
	Oracle *oracle.Decision
	// Detection is nil when detection has not run. A nil Detection never passes.
	Detection *Detection
	// Isolation is the independent isolation finding of a declared change. It must be nil for an undeclared change.
	Isolation *IsolationEvidence
	// Expand is the expand train evidence of a contract-phase change, and Contract the assignment of the contract
	// phase to a train, when known. ExpandOf is the expand change the contract's own approved plan names: the expand
	// record must be that change's.
	Expand   *ExpandEvidence
	Contract *ContractAssignment
	ExpandOf *ExpandKey
	// ExpandPlanned says the plan names exactly one expand change for this contract phase but it has no complete
	// binding, so ExpandOf is nil. It is only valid on a contract-phase change with a nil ExpandOf.
	ExpandPlanned bool
	// ExpandUnverified is set by Verify when the source supplied expand evidence that Verify could not match to its
	// own stored merge and record of the expand change. It is invalid input: the evidence is not Verify's (PIP-9,
	// SEC-1, SEC-11).
	ExpandUnverified bool
}

// Decision is the result of [Evaluate]. It binds to the change, the target, both SHAs and the revisions. Every
// string in it is raw text from the plan or the repo: escape before output.
type Decision struct {
	gate.Target
	Change          string
	BaselineSHA     string
	PolicyRevision  string
	InstallRevision string
	Kind            oracle.Kind
	Issue           int
	AuthorizationID string
	// Declared is true when the plan declared the change non-switchable, valid or not.
	Declared bool
	// Disposition is the worst obligation. For an undeclared change it does not include the oracle verdict (a
	// protected-path or a difference still gives a Pass here): WI-18 must require both this Pass and an
	// oracle.Decision Pass. Only a declared change's Pass replaces the oracle precondition.
	Disposition Disposition
	// Reasons are decision-level reasons: only invalid-input.
	Reasons     []Reason
	Obligations []Obligation // sorted by ID
	// Approval is the data for review.Snapshot.NonSwitchable. It is set for a valid declaration.
	Approval *review.Approval
	// Coverage is the oracle gap disclosed to the owner. Uncovered is true when it has any reason.
	Coverage     Coverage
	Uncovered    bool
	DetectionRan bool
	// Record is set for a valid declaration. Its Disposition equals the decision's.
	Record *Record
}

func fromGate(d gate.Disposition) Disposition {
	switch d {
	case gate.Pass:
		return Pass
	case gate.Pending:
		return Pending
	case gate.Blocked:
		return Blocked
	case gate.Error:
		return Error
	default:
		return Error
	}
}

func refString(g contract.GateRef) string {
	return g.ProducerID + " " + string(g.WorkflowID) + "@" + g.WorkflowRevision + " " + g.CheckID
}

// Evaluate decides the non-switchable gates of one change (PIP-9). It is deterministic, does no I/O and does not
// modify its inputs. It fails closed on invalid input.
//
// An undeclared change is switchable: it needs oracle coverage, and detection must find nothing non-switchable. A
// declared change needs a valid declaration, passing gates, no errant flag-off side effect, isolation to its
// declared paths and, in the contract phase of a migration, a qualified expand train. Missing oracle coverage does
// not block it by itself: the owner approves the exact gap through the impact revision.
//
// For an undeclared change the Decision does not include the oracle verdict, so WI-18 must require BOTH a nonswitch
// Pass and an oracle.Decision Pass. Only a declared change's nonswitch Pass replaces the oracle precondition.
func Evaluate(eff *contract.Effective, in Input) Decision {
	return evaluate(eff, in, defaultMatchBudget)
}

// evaluate is Evaluate with an explicit matching work limit, so tests can exhaust it without a huge input.
func evaluate(eff *contract.Effective, in Input, limit int64) Decision {
	d := Decision{
		Target: in.Target, Change: in.Change, BaselineSHA: in.BaselineSHA, Kind: in.Kind, Issue: in.Issue,
		AuthorizationID: in.AuthorizationID, Declared: in.Declaration != nil,
	}
	if eff != nil {
		d.PolicyRevision, d.InstallRevision = eff.Revision, eff.InstallRevision
	}
	if !validInput(eff, &in) {
		return invalid(d)
	}
	decl := in.Declaration
	if decl != nil && decl.Validate() != nil {
		d.Obligations = []Obligation{{ID: IDDeclaration, Disposition: Blocked, Reason: ReasonInvalidDeclaration, Action: ActionFixDeclaration}}
		d.finish()
		return d
	}
	d.Coverage = CoverageOf(in.Oracle)
	d.Uncovered = len(d.Coverage.Reasons) > 0
	d.DetectionRan = in.Detection != nil
	if decl == nil {
		d.undeclared(&in)
		d.finish()
		return d
	}
	if !d.declared(eff, &in, &workBudget{limit: limit}) {
		return invalid(d)
	}
	d.finish()
	d.Record.Disposition = d.Disposition
	return d
}

func invalid(d Decision) Decision {
	return Decision{
		Target: d.Target, Change: d.Change, BaselineSHA: d.BaselineSHA, PolicyRevision: d.PolicyRevision,
		InstallRevision: d.InstallRevision, Kind: d.Kind, Issue: d.Issue, AuthorizationID: d.AuthorizationID,
		Declared: d.Declared, Disposition: Error, Reasons: []Reason{ReasonInvalidInput},
	}
}

// finish sorts the obligations and sets the overall disposition to the worst one.
func (d *Decision) finish() {
	slices.SortFunc(d.Obligations, func(a, b Obligation) int { return cmp.Compare(a.ID, b.ID) })
	d.Disposition = Pass
	for i := range d.Obligations {
		if d.Obligations[i].Disposition.rank() > d.Disposition.rank() {
			d.Disposition = d.Obligations[i].Disposition
		}
	}
}

// validInput is step (a): the binding checks. Anything out of place is invalid input and nothing else is said.
func validInput(eff *contract.Effective, in *Input) bool {
	t := in.Target
	if eff == nil || eff.Revision == "" || eff.InstallRevision == "" || !validToken(in.Change) || !validContract(in) || !validExpandOf(in) || in.ExpandUnverified ||
		t.Forge == "" || t.Repo == "" || t.PR < 1 ||
		!fullSHA.MatchString(t.HeadSHA) || !fullSHA.MatchString(t.CandidateSHA) || !fullSHA.MatchString(in.BaselineSHA) ||
		in.BaselineSHA == t.CandidateSHA {
		return false
	}
	g := &in.Gate
	if g.Target != t || g.PolicyRevision != eff.Revision || g.InstallRevision != eff.InstallRevision {
		return false
	}
	return validGate(eff, in) && validOracle(eff, in) && validDetection(in) && validDeclarationBinding(in)
}

// validGate checks that the gate decision is consistent with itself and with the effective contract: a known
// disposition, a pass only with passing mandatory obligations that name their run and job, and every mandatory gate
// of the contract present.
func validGate(eff *contract.Effective, in *Input) bool {
	g := &in.Gate
	switch g.Disposition {
	case gate.Pass, gate.Pending, gate.Blocked, gate.Error:
	default:
		return false
	}
	if g.Disposition == gate.Pass {
		mandatory := 0
		for i := range g.Obligations {
			o := &g.Obligations[i]
			if !o.Mandatory {
				continue
			}
			mandatory++
			if o.Disposition != gate.Pass || o.RunID == "" || o.JobID == "" {
				return false
			}
		}
		if mandatory == 0 || !slices.ContainsFunc(eff.VerifyGates, func(o contract.Obligation) bool { return o.Gate.Mandatory }) {
			return false
		}
	}
	for i := range g.Obligations {
		o := &g.Obligations[i]
		if o.Mandatory && !slices.ContainsFunc(eff.VerifyGates, func(vg contract.Obligation) bool {
			return vg.Gate.Mandatory && vg.Gate.GateRef == o.Gate
		}) {
			return false // a foreign mandatory obligation
		}
	}
	for i := range eff.VerifyGates {
		vg := &eff.VerifyGates[i]
		if !vg.Gate.Mandatory {
			continue
		}
		if !slices.ContainsFunc(g.Obligations, func(o gate.ObligationResult) bool {
			return o.Mandatory && o.Gate == vg.Gate.GateRef
		}) {
			return false
		}
	}
	return true
}

func validOracle(eff *contract.Effective, in *Input) bool {
	o := in.Oracle
	if o == nil || o.Target != in.Target || o.BaselineSHA != in.BaselineSHA || o.PolicyRevision != eff.Revision ||
		o.InstallRevision != eff.InstallRevision || o.Kind != in.Kind || o.Issue != in.Issue ||
		o.AuthorizationID != in.AuthorizationID {
		return false
	}
	nonPass := slices.ContainsFunc(o.Oracles, func(r oracle.Result) bool { return r.Disposition != oracle.Pass })
	switch o.Disposition {
	case oracle.Pass:
		if len(o.Reasons) > 0 || nonPass {
			return false
		}
	case oracle.Pending, oracle.Blocked:
		// A non-pass verdict must be explained by a change-level reason or a non-passing result.
		if len(o.Reasons) == 0 && !nonPass {
			return false
		}
	case oracle.Error:
		// An error verdict must say why: a change-level invalid input or an errored oracle result.
		if !slices.Contains(o.Reasons, oracle.ReasonInvalidInput) &&
			!slices.ContainsFunc(o.Oracles, func(r oracle.Result) bool { return r.Disposition == oracle.Error }) {
			return false
		}
	default:
		return false
	}
	if !validOracleResults(eff, o) {
		return false
	}
	changeLevel := []oracle.Reason{
		oracle.ReasonInvalidInput, oracle.ReasonOracleMissing, oracle.ReasonOracleIncomplete, oracle.ReasonProtectedPath,
	}
	for _, r := range o.Reasons {
		if !slices.Contains(changeLevel, r) {
			return false
		}
	}
	return true
}

// validOracleResults requires the oracle results to match the effective contract's oracles one to one, keyed by gate
// and pinned case manifest. An invalid-input error carries no results and stays a valid input. With no oracles in
// the contract there is nothing to pass: the decision must not be a pass and must say oracle-missing.
func validOracleResults(eff *contract.Effective, o *oracle.Decision) bool {
	if o.Disposition == oracle.Error && slices.Equal(o.Reasons, []oracle.Reason{oracle.ReasonInvalidInput}) {
		return len(o.Oracles) == 0
	}
	if len(eff.Oracles) == 0 {
		return o.Disposition != oracle.Pass && slices.Contains(o.Reasons, oracle.ReasonOracleMissing)
	}
	type key struct {
		gate contract.GateRef
		sha  string
	}
	want := make(map[key]int, len(eff.Oracles))
	for i := range eff.Oracles {
		want[key{eff.Oracles[i].Oracle.GateRef, eff.Oracles[i].Oracle.CaseManifest.SHA256}]++
	}
	got := make(map[key]int, len(o.Oracles))
	for i := range o.Oracles {
		got[key{o.Oracles[i].Gate, o.Oracles[i].ManifestSHA256}]++
	}
	if len(got) != len(o.Oracles) || len(want) != len(eff.Oracles) {
		return false
	}
	for k := range got {
		if _, ok := want[k]; !ok {
			return false
		}
	}
	return len(got) == len(want)
}

// maxFindings bounds the findings of one detection, like the paths one contract resolution accepts.
const maxFindings = contract.MaxResolvePaths

func validDetection(in *Input) bool {
	det := in.Detection
	if det == nil {
		return true
	}
	if det.CandidateSHA != in.Target.CandidateSHA || len(det.Findings) > maxFindings {
		return false
	}
	for _, f := range det.Findings {
		if pathglob.ValidatePath(f.Path) != nil || !f.valid() {
			return false
		}
	}
	return true
}

func validContract(in *Input) bool {
	c := in.Contract
	return c == nil || (c.Change == in.Change && validToken(c.Train) && validToken(c.ExpandTrain) && c.Seq >= 1 &&
		fullSHA.MatchString(c.ExpandMerge))
}

func validExpandOf(in *Input) bool {
	k := in.ExpandOf
	return k == nil || (k.Change != "" && validToken(k.Change) && k.PR >= 1)
}

func validDeclarationBinding(in *Input) bool {
	decl := in.Declaration
	if decl == nil {
		// A removal is observed as the empty digest: a digest here is the history of some declaration.
		return in.Expand == nil && in.Contract == nil && in.ExpandOf == nil && !in.ExpandPlanned && in.Isolation == nil &&
			in.History.Digest == ""
	}
	if decl.Change != in.Change || decl.PR != in.Target.PR {
		return false
	}
	valid := decl.Validate() == nil
	if valid && (in.History.Digest != decl.Digest() || in.History.Generation < 1) {
		return false
	}
	if iso := in.Isolation; iso != nil {
		if iso.HeadSHA != in.Target.HeadSHA || !validToken(iso.Attester) ||
			(valid && iso.DeclarationDigest != decl.Digest()) {
			return false
		}
	}
	if (in.Expand != nil || in.Contract != nil) && in.ExpandOf == nil {
		return false
	}
	if in.ExpandPlanned && in.ExpandOf != nil {
		return false
	}
	if in.Expand == nil && in.Contract == nil && in.ExpandOf == nil && !in.ExpandPlanned {
		return true
	}
	return decl.Migration != nil && decl.Migration.Phase == PhaseContract
}

// undeclared is step (c): the change is switchable.
func (d *Decision) undeclared(in *Input) {
	d.Obligations = []Obligation{{ID: IDDeclaration, Disposition: Pass, Reason: ReasonNotApplicable}}
	cov := Obligation{ID: IDCoverage, Disposition: Pass}
	switch {
	case slices.Contains(in.Oracle.Reasons, oracle.ReasonInvalidInput):
		cov = Obligation{ID: IDCoverage, Disposition: Error, Reason: ReasonInvalidInput}
	case d.Uncovered:
		cov = Obligation{ID: IDCoverage, Disposition: Replan, Reason: ReasonCoverageMissing, Action: ActionAddCoverageOrPlan}
	}
	und := Obligation{ID: IDUndeclared, Disposition: Pass}
	switch det := in.Detection; {
	case det == nil:
		und = detectionMissing()
	case !det.Complete:
		und = Obligation{ID: IDUndeclared, Disposition: Pending, Reason: ReasonDetectionIncomplete, Action: ActionRerunDetection}
	case len(det.Findings) > 0:
		paths := make([]string, 0, len(det.Findings))
		for _, f := range det.Findings {
			paths = append(paths, f.Path)
		}
		slices.Sort(paths)
		und = Obligation{
			ID: IDUndeclared, Disposition: Replan, Reason: ReasonUndeclared, Action: ActionDeclareOrReplan,
			Evidence: slices.Compact(paths),
		}
	}
	d.Obligations = append(d.Obligations, cov, und)
}

// detectionMissing is the obligation while detection has not run: nothing is known, so nothing passes.
func detectionMissing() Obligation {
	return Obligation{ID: IDUndeclared, Disposition: Pending, Reason: ReasonDetectionMissing, Action: ActionRunDetection}
}

// declared is step (d). It returns false when the contract-phase evidence is not bound to this change, which makes
// the whole decision invalid input.
func (d *Decision) declared(eff *contract.Effective, in *Input, b *workBudget) bool {
	decl := in.Declaration
	mig, ok := d.migration(in)
	if !ok {
		return false
	}
	d.Obligations = []Obligation{
		{ID: IDDeclaration, Disposition: Pass},
		d.gates(in),
		d.sideEffects(in),
		d.isolation(in, b),
		d.isolationEvidence(in),
		mig,
	}
	a, err := decl.Approval(in.History, d.Coverage)
	if err != nil {
		return false // never a Pass without approval data
	}
	d.Approval = &a
	d.Record = d.record(eff, in)
	return true
}

func (d *Decision) gates(in *Input) Obligation {
	o := Obligation{ID: IDGates, Disposition: fromGate(in.Gate.Disposition)}
	if o.Disposition != Pass {
		o.Reason, o.Action = ReasonGatesNotPassed, ActionRerunGates
	}
	return o
}

func (d *Decision) sideEffects(in *Input) Obligation {
	o := Obligation{ID: IDSideEffects, Disposition: Pass}
	var errant, other []string
	worst := Pass
	for i := range in.Oracle.Oracles {
		r := &in.Oracle.Oracles[i]
		switch {
		case r.Reason == oracle.ReasonDifference || r.Reason == oracle.ReasonUnauthorizedDifference || r.Differences > 0:
			errant = append(errant, refString(r.Gate))
		case fromGate(r.Disposition) != Pass:
			other = append(other, refString(r.Gate))
			if fromGate(r.Disposition).rank() > worst.rank() {
				worst = fromGate(r.Disposition)
			}
		}
	}
	switch {
	case len(errant) > 0:
		// Nothing downgrades an errant flag-off side effect, not even a coverage gap the owner would approve.
		return Obligation{ID: IDSideEffects, Disposition: Blocked, Reason: ReasonErrantSideEffect, Action: ActionRepairSideEffect, Evidence: errant}
	case slices.Contains(in.Oracle.Reasons, oracle.ReasonInvalidInput):
		o.Disposition, o.Reason = Error, ReasonInvalidInput
	case slices.Contains(in.Oracle.Reasons, oracle.ReasonProtectedPath):
		o.Disposition, o.Reason = Blocked, ReasonProtectedPath
	case len(other) > 0:
		o.Disposition, o.Reason, o.Evidence = worst, ReasonOracleEvidence, other
	}
	return o
}

// isolation is the "undeclared" obligation of a declared change: every finding must match a declared pattern.
func (d *Decision) isolation(in *Input, b *workBudget) Obligation {
	o := Obligation{ID: IDUndeclared, Disposition: Pass}
	det := in.Detection
	if det == nil {
		return detectionMissing()
	}
	if !det.Complete {
		return Obligation{ID: IDUndeclared, Disposition: Pending, Reason: ReasonDetectionIncomplete, Action: ActionRerunDetection}
	}
	pats := make([]pathglob.Pattern, 0, len(in.Declaration.Paths))
	for _, p := range in.Declaration.Paths {
		if pat, err := pathglob.Compile(p); err == nil { // Validate compiled every pattern
			pats = append(pats, pat)
		}
	}
	// Match each unique path once, charged to the budget: findings and patterns are untrusted (SEC-1).
	inside := make(map[string]bool, len(det.Findings))
	var outside []string
	for _, f := range det.Findings {
		if _, done := inside[f.Path]; done {
			continue
		}
		runes := utf8.RuneCountInString(f.Path)
		ok := slices.ContainsFunc(pats, func(p pathglob.Pattern) bool { return b.match(p, f.Path, runes) })
		if b.over() {
			return Obligation{ID: IDUndeclared, Disposition: Error, Reason: ReasonTooComplex, Action: ActionFixDeclaration}
		}
		inside[f.Path] = ok
		if !ok {
			outside = append(outside, f.Path)
		}
	}
	if len(outside) > 0 {
		slices.Sort(outside)
		return Obligation{
			ID: IDUndeclared, Disposition: Blocked, Reason: ReasonNotIsolated, Action: ActionDeclareOrReplan,
			Evidence: slices.Compact(outside),
		}
	}
	var mismatched []string
	for _, f := range det.Findings {
		if f.Category != in.Declaration.Category {
			mismatched = append(mismatched, f.Path)
		}
	}
	if len(mismatched) > 0 {
		slices.Sort(mismatched)
		return Obligation{
			ID: IDUndeclared, Disposition: Blocked, Reason: ReasonCategoryMismatch, Action: ActionDeclareOrReplan,
			Evidence: slices.Compact(mismatched),
		}
	}
	// A declared change needs detection to corroborate it: a finding inside the paths with the declared category.
	if !slices.ContainsFunc(det.Findings, func(f Finding) bool { return f.Category == in.Declaration.Category }) {
		return Obligation{ID: IDUndeclared, Disposition: Replan, Reason: ReasonDeclarationUnsupported, Action: ActionDeclareOrReplan}
	}
	return o
}

// isolationEvidence is the within-file half of INT-18: an independent reviewer attests that the diff holds only the
// declared change. The binding to the head and the declaration digest is checked in validDeclarationBinding.
func (d *Decision) isolationEvidence(in *Input) Obligation {
	switch iso := in.Isolation; {
	case iso == nil:
		return Obligation{ID: IDIsolation, Disposition: Pending, Reason: ReasonIsolationUnattested, Action: ActionAttestIsolation}
	case !iso.Isolated:
		return Obligation{ID: IDIsolation, Disposition: Blocked, Reason: ReasonNotIsolated, Action: ActionDeclareOrReplan}
	default:
		return Obligation{ID: IDIsolation, Disposition: Pass}
	}
}

// migration judges the expand and contract phases. The bool is false when qualified expand evidence is not bound to
// this change.
func (d *Decision) migration(in *Input) (Obligation, bool) {
	m := in.Declaration.Migration
	if m == nil || m.Phase != PhaseContract {
		return Obligation{ID: IDMigration, Disposition: Pass}, true
	}
	if in.ExpandOf == nil {
		if in.ExpandPlanned {
			return Obligation{
				ID: IDMigration, Disposition: Pending, Reason: ReasonExpandNotBound, Action: ActionShipExpandInTrain,
			}, true
		}
		return Obligation{
			ID: IDMigration, Disposition: Blocked, Reason: ReasonExpandNotInPlan, Action: ActionPlanExpandWithContract,
		}, true
	}
	ex := in.Expand
	if ex == nil || !ex.Qualified {
		return Obligation{
			ID: IDMigration, Disposition: Pending, Reason: ReasonAwaitingExpandTrain, Action: ActionShipExpandInTrain,
		}, true
	}
	if !expandBound(in) {
		return Obligation{ID: IDMigration}, false
	}
	if in.Contract == nil {
		return Obligation{
			ID: IDMigration, Disposition: Pending, Reason: ReasonAwaitingContractTrain, Action: ActionAssignContractTrain,
		}, true
	}
	return Obligation{ID: IDMigration, Disposition: Pass}, true
}

// expandBound checks that qualified expand evidence is the evidence of the expand change the plan names. It
// requires, of the expand record: it passes [Record.CheckExpand]; its migration ID is this migration's; its forge and
// repo are this change's; its change and PR are not this change's and are the ones in.ExpandOf; its issue is
// in.Issue; its candidate is the evidence's merge SHA. It requires, of the evidence: a full merge SHA, a token train,
// a qualification digest and Seq >= 1. When the contract phase is assigned it also requires that the assignment's
// expand merge and train are the evidence's, that its Seq is later than the evidence's and that its train differs.
func expandBound(in *Input) bool {
	ex := in.Expand
	rm := ex.Record.Declaration.Migration
	m := in.Declaration.Migration
	switch {
	case ex.Record.CheckExpand() != nil, rm.ID != m.ID,
		ex.Record.Forge != in.Target.Forge || ex.Record.Repo != in.Target.Repo,
		ex.Record.Change == in.Change || ex.Record.PR == in.Target.PR,
		ex.Record.PR != in.ExpandOf.PR, ex.Record.Change != in.ExpandOf.Change,
		ex.Record.Issue != in.Issue,
		ex.Record.CandidateSHA != ex.MergeSHA,
		!fullSHA.MatchString(ex.MergeSHA), !validToken(ex.Train), !qualification.MatchString(ex.Qualification),
		ex.Seq < 1:
		return false
	}
	if c := in.Contract; c != nil {
		return c.ExpandMerge == ex.MergeSHA && c.ExpandTrain == ex.Train && c.Seq > ex.Seq && c.Train != ex.Train
	}
	return true
}

// expectedApprovalRevision recomputes the approval revision from the record's own fields, as record does.
func expectedApprovalRevision(r *Record) string {
	return review.ApprovalManifest{
		Forge: r.Forge, Repo: string(r.Repo), PR: r.PR, Generation: r.Generation, HeadSHA: r.HeadSHA,
		ImpactRevision: r.ImpactRevision, RecoveryRevision: r.RecoveryRevision, Callers: r.Declaration.Callers,
		RolloutOrder: r.Declaration.RolloutOrder,
	}.Digest()
}

func (d *Decision) record(eff *contract.Effective, in *Input) *Record {
	decl := in.Declaration
	imp, rec := decl.ImpactRevision(d.Coverage), decl.RecoveryRevision()
	r := &Record{
		Forge: in.Target.Forge, Repo: in.Target.Repo, Change: in.Change, PR: in.Target.PR,
		HeadSHA: in.Target.HeadSHA, BaselineSHA: in.BaselineSHA, CandidateSHA: in.Target.CandidateSHA,
		PolicyRevision: eff.Revision, InstallRevision: eff.InstallRevision,
		Kind: in.Oracle.Kind, Issue: in.Oracle.Issue, AuthorizationID: in.Oracle.AuthorizationID,
		ReleaseDefaults: in.Oracle.ReleaseDefaults, CandidateConfig: in.Oracle.CandidateConfig,
		Declaration: cloneDeclaration(decl), DeclarationDigest: decl.Digest(), Generation: in.History.Generation,
		Coverage: d.Coverage, ImpactRevision: imp, RecoveryRevision: rec,
		Gates: []GateResult{}, Oracles: []OracleResult{}, DetectionRan: in.Detection != nil,
	}
	if c := in.Contract; c != nil {
		r.ContractTrain, r.ContractSeq = c.Train, c.Seq
	}
	r.ApprovalRevision = expectedApprovalRevision(r)
	if iso := in.Isolation; iso != nil {
		c := *iso
		r.Isolation = &c
	}
	for i := range in.Gate.Obligations {
		g := &in.Gate.Obligations[i]
		if g.Mandatory {
			r.Gates = append(r.Gates, GateResult{
				Gate: g.Gate, Disposition: fromGate(g.Disposition), Reason: string(g.Reason),
				RunID: g.RunID, RunAttempt: g.RunAttempt, JobID: g.JobID,
			})
		}
	}
	r.Gates = sortedGates(r.Gates)
	for i := range in.Oracle.Oracles {
		o := &in.Oracle.Oracles[i]
		r.Oracles = append(r.Oracles, OracleResult{
			Gate: o.Gate, Disposition: fromGate(o.Disposition), Reason: o.Reason,
			Observations: o.Observations, Differences: o.Differences,
			ManifestSHA256: o.ManifestSHA256, ReportSHA256: o.ReportSHA256,
			RunID: o.RunID, RunAttempt: o.RunAttempt, JobID: o.JobID,
		})
	}
	r.Oracles = sortedOracles(r.Oracles)
	if ex := in.Expand; ex != nil && ex.Qualified {
		r.Expand = &ExpandRef{
			Change: ex.Record.Change, PR: ex.Record.PR, Seq: ex.Seq, MergeSHA: ex.MergeSHA, Train: ex.Train,
			Qualification: ex.Qualification, RecordDigest: ex.Record.Digest(),
		}
	}
	return r
}

func cloneDeclaration(d *Declaration) Declaration {
	c := *d
	c.Paths, c.Effects, c.Callers = slices.Clone(d.Paths), slices.Clone(d.Effects), slices.Clone(d.Callers)
	c.RolloutOrder, c.Recovery.Steps = slices.Clone(d.RolloutOrder), slices.Clone(d.Recovery.Steps)
	if d.Migration != nil {
		m := *d.Migration
		c.Migration = &m
	}
	return c
}
