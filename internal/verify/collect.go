// Copyright 2026 The Lightsout Authors
// SPDX-License-Identifier: Apache-2.0

package verify

import (
	"context"
	"errors"
	"fmt"
	"slices"
	"strconv"
	"strings"
	"time"

	"github.com/elliott-davis/lightsout/internal/activation"
	"github.com/elliott-davis/lightsout/internal/audit"
	"github.com/elliott-davis/lightsout/internal/authz"
	"github.com/elliott-davis/lightsout/internal/contract"
	"github.com/elliott-davis/lightsout/internal/forge"
	"github.com/elliott-davis/lightsout/internal/gate"
	"github.com/elliott-davis/lightsout/internal/intake"
	"github.com/elliott-davis/lightsout/internal/nonswitch"
	"github.com/elliott-davis/lightsout/internal/oracle"
	"github.com/elliott-davis/lightsout/internal/review"
	"github.com/elliott-davis/lightsout/internal/shape"
	"github.com/elliott-davis/lightsout/internal/specplan"
	"github.com/elliott-davis/lightsout/internal/store"
	"github.com/elliott-davis/lightsout/internal/switches"
)

// agentBranchPrefix starts the branch names of the factory's coders: the namespace of [specplan.BranchName].
const agentBranchPrefix = "lightsout/"

// member is one member of a live merge group, with everything collection reads about its place in the chain.
type member struct {
	repo     forge.RepoID
	pr       forge.PullRequest
	issue    forge.Issue
	group    forge.MergeGroup
	idx      int
	baseline string // the previous member's candidate, or the group's base for the first
	rules    RulesDecision
	required []forge.RequiredCheck
	state    prState
	now      time.Time
}

func (m *member) qm() forge.QueueMember { return m.group.Members[m.idx] }

// collected is a member's verdict inputs and what the intent and the publish re-check later.
type collected struct {
	in         Inputs
	eff        *contract.Effective
	active     *activation.Active
	gateDigest string
	// execs are the job executions of the candidate, read once: the gate and the oracle judge the same ones.
	execs      []forge.JobExecution
	generation int
	plan       *intake.PlanView
	planPR     string
}

// gateDigest is a digest of the gate obligations the verdict rests on: the gate's disposition and, per obligation,
// its disposition and the run it was decided from. The publish compares a fresh one with the intent's, so a re-run of a
// gate between them is noticed.
func gateObligationsDigest(d *gate.Decision) string {
	if d == nil {
		return ""
	}
	w := newDigest("lightsout/verify-gate/v1")
	w.str(string(d.Disposition)).str(d.CandidateSHA).str(d.PolicyRevision).str(d.InstallRevision)
	for i := range d.Obligations {
		o := &d.Obligations[i]
		w.str(o.Gate.ProducerID).str(string(o.Gate.WorkflowID)).str(o.Gate.CheckID).str(o.Gate.WorkflowRevision)
		w.str(string(o.Disposition)).str(string(o.Reason)).str(o.RunID).str(o.RunAttempt).str(o.JobID)
	}
	return w.sum()
}

// collect gathers one member's inputs and decides its verdict. A forge answer that was cut short sets
// InputsIncomplete: it is a policy outcome, not an error. Any other failure is returned, and a retry may clear it.
func (v *Verifier) collect(ctx context.Context, m *member) (*collected, Verdict, error) {
	c := &collected{generation: m.state.Generation}
	if m.state.ContentVersion != m.issue.ContentVersion {
		c.generation++
	}
	q := m.qm()
	in := &c.in
	*in = Inputs{
		Forge: v.cfg.Forge, Repo: m.repo, PR: m.pr.Number, Change: m.issue.NodeID, HeadSHA: q.HeadSHA, BaselineSHA: m.baseline,
		CandidateSHA: q.CandidateSHA, GroupBaseSHA: m.group.BaseSHA, Origin: OriginHuman, Rules: m.rules,
		ContentVersion: m.issue.ContentVersion, PendingTimeout: v.cfg.PendingTimeout,
	}
	if err := v.collectIdentity(ctx, m, c); err != nil {
		return nil, Verdict{}, err
	}
	if err := v.collectPolicy(ctx, m, c); err != nil {
		return nil, Verdict{}, err
	}
	if in.PolicyErr != nil || in.PolicyRevision == "" {
		return c, Decide(*in), nil //nolint:nilerr // a policy that does not apply is a blocked verdict, not an error
	}
	if err := v.collectEvidence(ctx, m, c); err != nil {
		return nil, Verdict{}, err
	}
	verdict := Decide(*in)
	// The approvals that match a pending decision are known only once the targets are.
	in.Matched = matchedApprovals(m.state.Pending, verdict.RequiredApprovals)
	return c, Decide(*in), nil
}

// collectIdentity decides who made the pull request and fills the plan facts.
func (v *Verifier) collectIdentity(ctx context.Context, m *member, c *collected) error {
	in := &c.in
	// A pull request from a branch in the factory's namespace of this repository is held to the provenance trailers
	// even when no live plan binding claims it (NFR-6).
	in.AgentBranch = m.pr.HeadRepo == m.repo && strings.HasPrefix(m.pr.HeadRef, agentBranchPrefix)
	view, planPR, ok, err := v.d.Plans.PullRequestPlan(ctx, m.repo, m.pr)
	if err != nil {
		return fmt.Errorf("read the plan of pull request %d: %w", m.pr.Number, err)
	}
	if !ok {
		return nil
	}
	in.Origin = OriginFactory
	in.Feature, in.PlanPR, in.PlanRevision = view.Key, planPR, view.Revision
	switch view.Kind {
	case intake.TypeFeature:
		in.Kind = string(oracle.KindFeatureDark)
	case intake.TypeTask:
		in.Kind = string(oracle.KindTask)
	case intake.TypeFix:
		in.Kind = string(oracle.KindFix)
	}
	c.plan, c.planPR = &view, planPR
	return nil
}

func (v *Verifier) collectPolicy(ctx context.Context, m *member, c *collected) error {
	in := &c.in
	active, err := v.d.Policy.Active(ctx, m.repo)
	var be *activation.BlockedError
	switch {
	case errors.Is(err, activation.ErrNoActivePolicy) || errors.As(err, &be):
		in.PolicyErr = err
		return nil
	case err != nil:
		return fmt.Errorf("read the active policy: %w", err)
	}
	c.active = active
	in.PolicyRevision = active.Revision
	rev, err := v.d.Install.InstallRevision(ctx, m.repo)
	if err != nil {
		return fmt.Errorf("read the install revision: %w", err)
	}
	in.InstallRevision = rev
	return nil
}

// incomplete reports whether err means the forge's answer was cut short or over a limit.
func incomplete(err error) bool {
	return errors.Is(err, forge.ErrIncomplete) || errors.Is(err, forge.ErrTooLarge) || errors.Is(err, switches.ErrTooLarge)
}

func (v *Verifier) collectEvidence(ctx context.Context, m *member, c *collected) error {
	in := &c.in
	q := m.qm()
	files, err := v.d.Forge.Compare(ctx, m.repo, m.baseline, q.CandidateSHA)
	switch {
	case incomplete(err):
		in.InputsIncomplete = true
		return nil
	case err != nil:
		return fmt.Errorf("compare %s and %s: %w", m.baseline, q.CandidateSHA, err)
	case len(files) >= forge.CompareFileLimit:
		in.InputsIncomplete = true // the comparison may have been cut short
		return nil
	}
	paths := touchedPaths(files)
	if len(paths) == 0 {
		in.InputsIncomplete = true
		return nil
	}
	eff, err := c.active.Policy.Resolve(paths)
	switch {
	case errors.Is(err, contract.ErrTooComplex):
		in.InputsIncomplete = true
		return nil
	case err != nil:
		in.InputsIncomplete = true // an invalid path cannot be judged
		return nil                 //nolint:nilerr // a path that cannot be resolved is a blocked verdict, not an error
	}
	c.eff = eff
	in.ContractLightsOn = eff.LightsOn
	if body, ok := ParseDeclaration(m.issue.Body); ok {
		in.Declaration = &body
	}
	if err = v.collectGate(ctx, m, c); err != nil || in.InputsIncomplete {
		return err
	}
	if serr := v.collectShape(ctx, m, c); serr != nil {
		return serr
	}
	if err = v.collectSwitches(ctx, m, c); err != nil || in.InputsIncomplete {
		return err
	}
	if in.Origin == OriginFactory || in.AgentBranch {
		if err = v.collectProvenance(ctx, m, c); err != nil || in.InputsIncomplete {
			return err
		}
	}
	if in.Origin == OriginFactory {
		if err = v.collectFactory(ctx, m, c, files); err != nil || in.InputsIncomplete {
			return err
		}
	}
	if rerr := v.collectReview(ctx, m, c, files); rerr != nil {
		return rerr
	}
	if cerr := v.collectChecks(ctx, m, c); cerr != nil {
		return cerr
	}
	if eerr := v.collectEarlier(ctx, m, c); eerr != nil {
		return eerr
	}
	in.Features, err = v.featuresOf(ctx, m.repo, m.group, m.idx)
	return err
}

// touchedPaths lists every path of the change, both sides of a rename, sorted and unique.
func touchedPaths(files []forge.ChangedFile) []string {
	var out []string
	for i := range files {
		out = append(out, files[i].Path)
		if files[i].PreviousPath != "" {
			out = append(out, files[i].PreviousPath)
		}
	}
	slices.Sort(out)
	return slices.Compact(out)
}

func (v *Verifier) collectGate(ctx context.Context, m *member, c *collected) error {
	in := &c.in
	q := m.qm()
	execs, err := v.d.Forge.ListJobExecutions(ctx, m.repo, q.CandidateSHA)
	switch {
	case incomplete(err):
		in.InputsIncomplete = true
		return nil
	case err != nil:
		return fmt.Errorf("list job executions of %s: %w", q.CandidateSHA, err)
	}
	c.execs = execs
	// The target is this member's own candidate, never the group's tip (PIP-2, INT-14).
	t := gate.Target{Forge: v.cfg.Forge, Repo: m.repo, PR: m.pr.Number, HeadSHA: q.HeadSHA, CandidateSHA: q.CandidateSHA}
	d := gate.Evaluate(c.eff, t, gate.Evidence{Executions: execs, Complete: true})
	in.Gate = &d
	c.gateDigest = gateObligationsDigest(&d)
	if d.Disposition == gate.Pending {
		first := m.now
		if cs := m.state.candidate(q.CandidateSHA); cs != nil && !cs.firstSeen().IsZero() {
			first = cs.firstSeen()
		}
		in.GatePendingFor = max(0, m.now.Sub(first))
	}
	return nil
}

func (v *Verifier) collectShape(ctx context.Context, m *member, c *collected) error {
	in := &c.in
	var item *shape.PlanItem
	if c.plan != nil && c.plan.Plan != nil {
		it, err := c.plan.Plan.Item(c.planPR, m.issue.NodeID, m.pr.Number, c.plan.Revision)
		if err != nil {
			in.ShapeErr = err
			return nil //nolint:nilerr // a plan item that is not valid is a blocked verdict, not an error
		}
		item = &it
	}
	tr := shape.Trusted{Policy: c.active.Policy, Owners: c.active.Owners, OwnersErr: c.active.OwnersErr}
	snap, err := shape.Collect(ctx, v.d.Forge, shape.Input{Forge: v.cfg.Forge, Repo: m.repo, Change: m.issue.NodeID, PR: m.pr.Number, Group: m.group}, tr)
	switch {
	case errors.Is(err, shape.ErrNotMember):
		in.ShapeErr = err
		return nil
	case incomplete(err):
		in.InputsIncomplete = true
		return nil
	case err != nil:
		return fmt.Errorf("collect the change shape: %w", err)
	}
	d := shape.Evaluate(snap, item)
	in.Shape = &d
	return nil
}

func (v *Verifier) collectSwitches(ctx context.Context, m *member, c *collected) error {
	in := &c.in
	q := m.qm()
	detect := func(sha string) (switches.Set, bool, error) {
		tree, err := v.d.Forge.Tree(ctx, m.repo, sha)
		if incomplete(err) {
			return switches.Set{}, false, nil
		}
		if err != nil {
			return switches.Set{}, false, fmt.Errorf("read the tree of %s: %w", sha, err)
		}
		set, err := switches.Detect(ctx, tree, switches.DefaultLimits())
		if errors.Is(err, switches.ErrTooLarge) {
			return switches.Set{}, false, nil
		}
		if err != nil {
			return switches.Set{}, false, fmt.Errorf("detect the switches at %s: %w", sha, err)
		}
		return set, true, nil
	}
	base, ok, err := detect(m.baseline)
	if err != nil || !ok {
		in.InputsIncomplete = in.InputsIncomplete || err == nil
		return err
	}
	head, ok, err := detect(q.CandidateSHA)
	if err != nil || !ok {
		in.InputsIncomplete = in.InputsIncomplete || err == nil
		return err
	}
	cmp := switches.Compare(base, head)
	in.Switches = &cmp
	if cmp.Verdict == switches.VerdictNeedsAuthorization {
		files := switches.ApprovalFiles(base, head, cmp)
		// One target per owner area of the switch files, all over the same revision (it binds the head and every
		// file), so each area's owner approves its own files (FLG-2, CON-8).
		rev := switchApprovalRevision(v.cfg.Forge, m.repo, m.pr.Number, q.HeadSHA, files)
		for _, area := range v.ownerAreas(ctx, c, files) {
			in.SwitchTargets = append(in.SwitchTargets, authz.Target{
				Operation: authz.OpApproveLightsOn, Scope: authz.Scope{Kind: authz.ScopeRepo, ID: string(m.repo)},
				Subject:  audit.Subject{Kind: audit.SubjectChange, Repo: string(m.repo), ID: m.issue.NodeID},
				Revision: rev, Paths: area,
			})
		}
	}
	if c.plan != nil && c.plan.Plan != nil && in.Origin == OriginFactory {
		in.SwitchIntroErr = specplan.CheckSwitchIntroduction(c.plan.Plan, c.planPR, cmp)
	}
	return nil
}

// switchApprovalRevision binds the approval of a changed switch to the exact head and to the files that define it.
func switchApprovalRevision(forgeName string, repo forge.RepoID, pr int, head string, files []string) string {
	w := newDigest("lightsout/verify-switch-approval/v1")
	w.str(forgeName).str(string(repo)).str(strconv.Itoa(pr)).str(head)
	w.list(files)
	return w.sum()
}

// collectProvenance reads the trailers of every commit of the pull request, for a factory pull request or one on a
// branch of the factory's namespace (NFR-6).
func (v *Verifier) collectProvenance(ctx context.Context, m *member, c *collected) error {
	in := &c.in
	q := m.qm()
	commits, err := v.d.Forge.Commits(ctx, m.repo, m.group.BaseSHA, q.HeadSHA)
	switch {
	case incomplete(err):
		in.InputsIncomplete = true // too many commits blocks this pull request only
		return nil
	case err != nil:
		return fmt.Errorf("list commits of %s: %w", q.HeadSHA, err)
	}
	in.TrailerMisses = CheckTrailers(commits, c.eff.ProvenanceTrailers)
	return nil
}

// collectFactory gathers what applies only to pull requests of a plan: the spec paths, the oracle and the
// non-switchable evaluation. Each is bound to this member's own target (INT-14).
func (v *Verifier) collectFactory(ctx context.Context, m *member, c *collected, files []forge.ChangedFile) error {
	in := &c.in
	prefix := specplan.SpecDir + "/"
	for i := range files {
		if strings.HasPrefix(files[i].Path, prefix) || strings.HasPrefix(files[i].PreviousPath, prefix) {
			in.SpecPathEdited = true
		}
	}
	return v.collectOracle(ctx, m, c)
}

func (v *Verifier) collectOracle(ctx context.Context, m *member, c *collected) error {
	in := &c.in
	q := m.qm()
	t := gate.Target{Forge: v.cfg.Forge, Repo: m.repo, PR: m.pr.Number, HeadSHA: q.HeadSHA, CandidateSHA: q.CandidateSHA}
	kind := oracle.Kind(in.Kind)
	issue := 0
	if c.plan != nil {
		issue = c.plan.Number
	}
	oin := oracle.Input{
		Target: t, BaselineSHA: m.baseline, Kind: kind, Issue: issue,
		Evidence: gate.Evidence{Complete: true}, Switches: *in.Switches,
	}
	// The oracle and the gate see the same executions, read once, so a run of another candidate is never evidence and
	// the two cannot disagree about a run that landed in between.
	oin.Evidence.Executions = c.execs
	if v.d.Oracle != nil {
		in.OracleAvailable = true
		oi, err := v.d.Oracle.OracleInputs(ctx, OracleRequest{Target: t, BaselineSHA: m.baseline, Kind: kind, Issue: issue})
		if err != nil {
			return fmt.Errorf("read the oracle evidence: %w", err)
		}
		oin.ReleaseDefaults, oin.HarnessKeys, oin.Reports, oin.Fix = oi.ReleaseDefaults, oi.HarnessKeys, oi.Reports, oi.Fix
	}
	od := oracle.Evaluate(c.eff, oin)
	in.Oracle = &od
	return v.collectNonswitch(ctx, m, c, t)
}

func (v *Verifier) collectNonswitch(ctx context.Context, m *member, c *collected, t gate.Target) error {
	in := &c.in
	in.NonswitchAvailable = true
	var decl *nonswitch.Declaration
	var hist nonswitch.History
	if c.plan != nil && c.plan.Plan != nil {
		decl = c.plan.Plan.Declaration(c.planPR, m.issue.NodeID, m.pr.Number)
		hist = c.plan.Histories[c.planPR]
	}
	in.Declared = decl != nil
	ni := nonswitch.Input{
		Change: m.issue.NodeID, Target: t, BaselineSHA: m.baseline, Kind: in.Oracle.Kind, Issue: in.Oracle.Issue,
		AuthorizationID: in.Oracle.AuthorizationID, Declaration: decl, History: hist, Gate: *in.Gate, Oracle: in.Oracle,
	}
	req := NonswitchRequest{Target: t, BaselineSHA: m.baseline, Change: m.issue.NodeID, Declaration: decl.Clone()}
	if decl != nil {
		// The expand change is the contract's own plan's, found by Verify (PIP-9). Anything but exactly one bound
		// expand leaves the key zero, and the evaluation blocks as expand-not-in-plan.
		if id, ok := c.plan.Plan.ExpandOf(c.planPR); ok {
			// Planned but not yet bound: the contract waits (pending), it is not blocked.
			ni.ExpandPlanned = true
			for _, b := range c.plan.Bindings {
				if b.PR == id && b.Number >= 1 && b.Change != "" {
					ni.ExpandOf = &nonswitch.ExpandKey{Change: b.Change, PR: b.Number}
					ni.ExpandPlanned = false
					req.ExpandPR, req.ExpandChange = b.Number, b.Change
					break
				}
			}
		}
	}
	if v.d.Nonswitch != nil {
		ns, err := v.d.Nonswitch.NonswitchInputs(ctx, req)
		if err != nil {
			return fmt.Errorf("read the non-switchable evidence: %w", err)
		}
		ni.Detection, ni.Isolation, ni.Expand, ni.Contract = ns.Detection, ns.Isolation, ns.Expand, ns.Contract
		if ns.Expand != nil && req.ExpandPR >= 1 {
			verified, verr := v.expandIsVerifys(ctx, m, req, ns.Expand)
			if verr != nil {
				return verr
			}
			ni.ExpandUnverified = !verified
		}
		// The oracle's authorization ID stands. A source that names a different one makes the evaluation reject the
		// input (fail closed); a source that names none changes nothing.
		if ns.AuthorizationID != "" {
			ni.AuthorizationID = ns.AuthorizationID
		}
	}
	d := nonswitch.Evaluate(c.eff, ni)
	in.Nonswitch = &d
	return nil
}

// expandIsVerifys reports whether the source's expand evidence is Verify's own: the plan's expand pull request is
// recorded as merged with the factory's pass, for the planned change, at the evidence's merge commit, and its stored
// record is the evidence's record. The source is an adapter and untrusted (SEC-1): evidence Verify cannot match is not
// Verify's and the evaluation is invalid input (PIP-9, SEC-11). A damaged record is the same answer; any other read
// error is returned for a retry. collect runs outside any store transaction.
func (v *Verifier) expandIsVerifys(ctx context.Context, m *member, req NonswitchRequest, ev *nonswitch.ExpandEvidence) (bool, error) {
	mc, ok, err := v.MergedChange(ctx, m.repo, req.ExpandPR)
	if errors.Is(err, ErrNonswitchRecordDamaged) {
		return false, nil
	}
	if err != nil {
		return false, fmt.Errorf("read the merge of the expand change: %w", err)
	}
	return ok && mc.HadPass && mc.Node == req.ExpandChange && mc.Record != nil &&
		mc.Record.Digest() == ev.Record.Digest() && mc.Commit == ev.MergeSHA, nil
}

// collectReview builds the review decision: the owner areas, the approval data of a lights-on change and the gate
// decision the reviewers' evidence is checked against.
func (v *Verifier) collectReview(ctx context.Context, m *member, c *collected, files []forge.ChangedFile) error {
	in := &c.in
	q := m.qm()
	if in.Gate == nil {
		return nil
	}
	route := RouteFor(in.Rules.Mode, in.Switches, in.ContractLightsOn, in.Declared)
	tgt := review.Target{Forge: v.cfg.Forge, Repo: m.repo, PR: m.pr.Number, Change: m.issue.NodeID, HeadSHA: q.HeadSHA}
	eff := c.eff
	if route == RouteLightsOn && !eff.LightsOn {
		clone := *eff
		clone.LightsOn, clone.LightsOnSources = true, append(slices.Clone(eff.LightsOnSources), "install:"+string(in.Rules.Mode))
		eff = &clone
	}
	changed := make([]review.ChangedPath, 0, len(files))
	for i := range files {
		changed = append(changed, review.ChangedPath{Path: files[i].Path, OldPath: files[i].PreviousPath, Status: files[i].Status})
	}
	ri, err := v.d.Reviews.ReviewInputs(ctx, ReviewRequest{Target: tgt, Policy: eff, Gate: *in.Gate, Changed: changed})
	if errors.Is(err, ErrNoReviews) {
		in.NoReviews = true
		return nil
	}
	if err != nil {
		return fmt.Errorf("read the review evidence: %w", err)
	}
	snap := ri.Snapshot
	snap.ChangedPaths = changed
	snap.Gate = in.Gate
	snap.NonSwitchable, snap.LightsOn = approvalData(in, route, c.generation)
	if route == RouteLightsOn || snap.NonSwitchable != nil {
		snap.OwnerAreas = v.ownerAreas(ctx, c, touchedPaths(files))
	}
	d := review.Evaluate(eff, tgt, snap, ri.Config, ri.Keys, m.now)
	in.Review = &d
	return nil
}

// approvalData is the approval data the review is told about. A declared change is non-switchable whatever its body
// says: the declaration stage blocks a missing declaration, but the owner's approval target must exist either way
// (PIP-9, CON-8). Any other change on the lights-on route takes it from the declaration in the body.
func approvalData(in *Inputs, route Route, generation int) (nonSwitchable, lightsOn *review.Approval) {
	switch {
	case in.Declared && in.Nonswitch != nil && in.Nonswitch.Approval != nil:
		ap := *in.Nonswitch.Approval
		return &ap, nil
	case in.Declaration != nil && route == RouteLightsOn:
		return nil, &review.Approval{Generation: generation, ImpactRevision: in.Declaration.ImpactRevision, RecoveryRevision: in.Declaration.RecoveryRevision}
	}
	return nil, nil
}

// ownerAreas groups the changed paths, old paths included, by the CODEOWNERS rule that owns them (CON-8). With no
// trusted CODEOWNERS every path is one unowned area, which no owner can approve.
func (v *Verifier) ownerAreas(ctx context.Context, c *collected, paths []string) [][]string {
	if c.active.Owners == nil {
		return [][]string{slices.Clone(paths)}
	}
	groups := map[string][]string{}
	for _, p := range paths {
		os, rule, err := c.active.Owners.Owners(ctx, p)
		if err != nil {
			return [][]string{slices.Clone(paths)} // a path whose owners cannot be found is unowned: one area no owner can approve
		}
		key := "unowned"
		if len(os) > 0 {
			key = "rule:" + strconv.Itoa(rule.Line)
		}
		groups[key] = append(groups[key], p)
	}
	keys := make([]string, 0, len(groups))
	for k := range groups {
		keys = append(keys, k)
	}
	slices.Sort(keys)
	out := make([][]string, 0, len(keys))
	for _, k := range keys {
		out = append(out, groups[k])
	}
	return out
}

// collectChecks matches the branch's other required checks against the runs on the candidate, by name and App.
func (v *Verifier) collectChecks(ctx context.Context, m *member, c *collected) error {
	q := m.qm()
	var wanted []forge.RequiredCheck
	for _, rc := range m.required {
		if rc.Context != CheckName {
			wanted = append(wanted, rc)
		}
	}
	if len(wanted) == 0 {
		return nil
	}
	runs, err := v.d.Forge.ListCheckRuns(ctx, m.repo, q.CandidateSHA)
	switch {
	case incomplete(err):
		c.in.InputsIncomplete = true
		return nil
	case err != nil:
		return fmt.Errorf("list check runs of %s: %w", q.CandidateSHA, err)
	}
	for _, rc := range wanted {
		c.in.Checks = append(c.in.Checks, RequiredCheckState{Name: rc.Context, AppID: rc.AppID, State: checkState(runs, rc)})
	}
	return nil
}

// checkState is what the runs on a candidate say about one required check. Only a success of the pinned App counts;
// a run of another App, a failure, a neutral, skipped, cancelled or timed-out conclusion are failures, and a missing or
// unfinished run is pending. The newest run of the name and App wins.
func checkState(runs []forge.CheckRun, rc forge.RequiredCheck) CheckState {
	var mine, foreign []*forge.CheckRun
	for i := range runs {
		r := &runs[i]
		if r.Name != rc.Context {
			continue
		}
		// An unpinned check (no App) is never matched by a producer: any App could write it (PIP-2).
		if rc.AppID != "" && r.ProducerAppID == rc.AppID {
			mine = append(mine, r)
		} else {
			foreign = append(foreign, r)
		}
	}
	if len(mine) == 0 {
		if len(foreign) > 0 {
			return CheckFailed
		}
		return CheckPending
	}
	latest := mine[0]
	for _, r := range mine[1:] {
		if newer(r, latest) {
			latest = r
		}
	}
	switch {
	case latest.Status != forge.CheckCompleted:
		return CheckPending
	case latest.Conclusion == forge.ConclusionSuccess:
		return CheckSuccess
	}
	return CheckFailed
}

// newer says a is a later run than b: by start time when both have one, then by ID, which grows with time on the forge. IDs are decimal
// strings of any length, so a longer one is the larger.
func newer(a, b *forge.CheckRun) bool {
	// A run with no start time (a queued one) is never older than one with a start time and a lower ID: only two real
	// and different start times are compared by time.
	if !a.Started.IsZero() && !b.Started.IsZero() && !a.Started.Equal(b.Started) {
		return a.Started.After(b.Started)
	}
	if len(a.ID) != len(b.ID) {
		return len(a.ID) > len(b.ID)
	}
	return a.ID > b.ID
}

// collectEarlier reads whether every earlier member of the chain has published its pass for its current candidate.
func (v *Verifier) collectEarlier(ctx context.Context, m *member, c *collected) error {
	for i := range m.idx {
		prev := m.group.Members[i]
		var published bool
		err := v.d.Store.Tx(ctx, func(ctx context.Context, tx store.Txn) error {
			st, _, gerr := getPR(ctx, tx, m.repo, prev.PR)
			if gerr != nil {
				return gerr
			}
			cs := st.candidate(prev.CandidateSHA)
			published = cs != nil && cs.State == statePublished && st.Head == prev.HeadSHA
			return nil
		})
		if err != nil {
			return fmt.Errorf("read the row of pull request %d: %w", prev.PR, err)
		}
		c.in.Earlier = append(c.in.Earlier, EarlierMember{PR: prev.PR, Published: published})
	}
	return nil
}

// featuresOf is the distinct feature nodes of the bound members 0..idx of the group (#120): a merge-group CI job
// shared by several features is split among them.
func (v *Verifier) featuresOf(ctx context.Context, repo forge.RepoID, g forge.MergeGroup, idx int) ([]string, error) {
	var out []string
	for i := 0; i <= idx && i < len(g.Members); i++ {
		pr, err := v.d.Forge.GetPullRequest(ctx, repo, g.Members[i].PR)
		if err != nil {
			return nil, fmt.Errorf("get pull request %d: %w", g.Members[i].PR, err)
		}
		view, _, ok, err := v.d.Plans.PullRequestPlan(ctx, repo, pr)
		if err != nil {
			return nil, fmt.Errorf("read the plan of pull request %d: %w", pr.Number, err)
		}
		if ok {
			out = append(out, view.Node)
		}
	}
	slices.Sort(out)
	return slices.Compact(out), nil
}

// CandidateFeatures returns the feature nodes of the merge group that holds the candidate, up to and including the
// pull request's own member (#120). A candidate that is not a member of an active group has none.
func (v *Verifier) CandidateFeatures(ctx context.Context, repo forge.RepoID, pr int, candidateSHA string) ([]string, error) {
	groups, err := v.d.Forge.MergeGroups(ctx, repo)
	if err != nil {
		return nil, fmt.Errorf("list merge groups: %w", err)
	}
	for _, g := range groups {
		if g.State != forge.GroupActive {
			continue
		}
		for i, mem := range g.Members {
			if mem.PR == pr && mem.CandidateSHA == candidateSHA {
				return v.featuresOf(ctx, repo, g, i)
			}
		}
	}
	return nil, nil
}

// approvalIsFor says a pending approval is for the target: an approval is identified by its operation, its revision and
// the owner area it was checked against, so one owner's approval of one area never stands for another (CON-8, SEC-10).
func approvalIsFor(p pendingApproval, t *authz.Target) bool {
	return p.Op == string(t.Operation) && p.Revision == t.Revision && p.Area == areaKey(t.Paths)
}

// matchedApprovals returns the keys of the targets that have a pending decision for their operation, revision and area.
func matchedApprovals(pending []pendingApproval, targets []authz.Target) map[string]bool {
	out := map[string]bool{}
	for i := range targets {
		t := &targets[i]
		if slices.ContainsFunc(pending, func(p pendingApproval) bool { return approvalIsFor(p, t) }) {
			out[TargetKey(*t)] = true
		}
	}
	return out
}
