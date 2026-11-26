// Copyright 2026 The Lightsout Authors
// SPDX-License-Identifier: Apache-2.0

package verify

import (
	"context"
	"errors"
	"fmt"
	"slices"
	"strconv"
	"time"

	"github.com/elliott-davis/lightsout/internal/audit"
	"github.com/elliott-davis/lightsout/internal/forge"
	"github.com/elliott-davis/lightsout/internal/loop"
	"github.com/elliott-davis/lightsout/internal/store"
)

// Audit targets and outcomes of the verifier's own records.
const (
	targetMergeWithoutVerdict = "merge-without-verdict"
	targetBlocked             = "verify-blocked"
	targetIntent              = "verify-pass-intent"
	targetPublished           = "verify-published"
	targetWithdrawn           = "verify-pass-withdrawn"
	targetRevoked             = "verify-pass-revoked"
	targetGateTimeout         = "gate-pending-timeout"

	// Attribute keys of the records.
	attrCandidate = "candidate"
	attrVerdict   = "verdict"
	attrHead      = "head"
)

// factoryRecord is an audit record of the factory's own decision.
func (v *Verifier) factoryRecord(subject audit.Subject, action audit.Action, target, outcome string, attrs map[string]string) audit.Record {
	return audit.Record{
		Actor:           audit.Actor{Kind: audit.ActorFactory, ID: v.cfg.FactoryActorID},
		TemplateVersion: v.cfg.TemplateVersion,
		Subject:         subject,
		Action:          action,
		Target:          target,
		Outcome:         outcome,
		Attrs:           attrs,
	}
}

func (v *Verifier) transition(subject audit.Subject, target, outcome string, attrs map[string]string) audit.Record {
	return v.factoryRecord(subject, audit.ActionStateTransition, target, outcome, attrs)
}

func (v *Verifier) changeSubject(repo forge.RepoID, node string) audit.Subject {
	return audit.Subject{Kind: audit.SubjectChange, Repo: string(repo), ID: node}
}

// PRSubject is the subject of a pull request's re-read: type "pr", ID "n<number>".
func PRSubject(forgeName string, repo forge.RepoID, number int) store.SubjectKey {
	return loop.PRSubject(forgeName, repo, number)
}

// observedMerge is a merge not yet recorded, with what the repository pass learned about it before the transaction.
type observedMerge struct {
	merge   forge.ObservedMerge
	node    string
	hadPass bool
	obs     MergeObservation
}

// RereadRepo is the repository pass (WI-18): one audited read of the branch rules, the install check, and what the
// merge queue says. In the loop's transaction it writes the repository row, records members the queue ejected and merges
// it observed, and wakes the pull request subject of every member of an active group, in group order, and of every
// ejected one. It collects no member's inputs: each member's own re-read does.
func (v *Verifier) RereadRepo(ctx context.Context, repo forge.RepoID) (func(ctx context.Context, tx store.Txn) error, error) {
	info, err := v.d.Forge.GetRepo(ctx, repo)
	if err != nil {
		return nil, fmt.Errorf("get repo: %w", err)
	}
	branch := info.DefaultBranch
	if branch == "" {
		return nil, errors.New("the repository has no default branch")
	}
	decision, required, err := v.readRules(ctx, repo, branch)
	if err != nil {
		return nil, err
	}
	groups, err := v.d.Forge.MergeGroups(ctx, repo)
	if err != nil {
		return nil, fmt.Errorf("list merge groups: %w", err)
	}
	merges, err := v.d.Forge.ObservedMerges(ctx, repo)
	if err != nil {
		return nil, fmt.Errorf("list observed merges: %w", err)
	}
	fresh, err := v.newMerges(ctx, repo, merges)
	if err != nil {
		return nil, err
	}
	now := v.d.Clock().UTC()
	return func(ctx context.Context, tx store.Txn) error {
		return v.applyRepo(ctx, tx, repo, decision, required, groups, fresh, now)
	}, nil
}

// readRules reads the rules once and runs the install check. An incomplete answer is a refusal, never an error.
func (v *Verifier) readRules(ctx context.Context, repo forge.RepoID, branch string) (RulesDecision, []checkRef, error) {
	rules, err := v.rules.BranchRules(ctx, repo, branch)
	switch {
	case errors.Is(err, forge.ErrIncomplete):
		return RulesDecision{Mode: RulesRefused, Reasons: []string{ReasonRulesIncomplete}, Digest: RulesDigest(forge.BranchRules{})}, nil, nil
	case err != nil:
		return RulesDecision{}, nil, fmt.Errorf("read the branch rules: %w", err)
	}
	var checks []checkRef
	for _, c := range rules.RequiredChecks {
		checks = append(checks, checkRef{Context: c.Context, AppID: c.AppID})
	}
	return CheckRules(rules, v.cfg.FactoryAppID), checks, nil
}

// newMerges finds the merges no row records yet, reads whether the factory had published its pass for each, and tells
// the merge observers (which are idempotent, so a retry of the transaction is safe).
func (v *Verifier) newMerges(ctx context.Context, repo forge.RepoID, merges []forge.ObservedMerge) ([]observedMerge, error) {
	var out []observedMerge
	for i := range merges {
		m := merges[i]
		var recorded bool
		var st prState
		err := v.d.Store.Tx(ctx, func(ctx context.Context, tx store.Txn) error {
			var gerr error
			st, _, gerr = getPR(ctx, tx, repo, m.PR)
			recorded = gerr == nil && st.Merged != nil && st.Merged.Commit == m.MergedCommit
			return gerr
		})
		if err != nil {
			return nil, fmt.Errorf("read the row of pull request %d: %w", m.PR, err)
		}
		if recorded {
			continue
		}
		om, err := v.observe(ctx, repo, m, &st)
		if err != nil {
			return nil, err
		}
		out = append(out, om)
	}
	return out, nil
}

// observe reads what a merge needs before its transaction: the pull request, and whether the factory had published its
// pass for the merged commit. st is the pull request's verify row.
func (v *Verifier) observe(ctx context.Context, repo forge.RepoID, m forge.ObservedMerge, st *prState) (observedMerge, error) {
	om := observedMerge{merge: m}
	issue, err := v.d.Forge.GetIssue(ctx, repo, m.PR)
	if err != nil {
		return om, fmt.Errorf("get pull request %d: %w", m.PR, err)
	}
	om.node = issue.NodeID
	om.hadPass, err = v.hadPass(ctx, repo, st, m.MergedCommit)
	if err != nil {
		return om, err
	}
	om.obs = MergeObservation{Merge: m, HadPass: om.hadPass}
	pr, err := v.d.Forge.GetPullRequest(ctx, repo, m.PR)
	if err != nil {
		return om, fmt.Errorf("get pull request %d: %w", m.PR, err)
	}
	view, planPR, ok, err := v.d.Plans.PullRequestPlan(ctx, repo, pr)
	if err != nil {
		return om, fmt.Errorf("read the plan of pull request %d: %w", m.PR, err)
	}
	if ok {
		om.obs.Feature, om.obs.FeatureNumber, om.obs.PlanPR = view.Node, view.Number, planPR
	}
	for _, o := range v.d.MergeObservers {
		if err := o.MergeObserved(ctx, repo, om.obs); err != nil {
			return om, fmt.Errorf("tell a merge observer: %w", err)
		}
	}
	return om, nil
}

// hadPass says the factory had published its pass for the merged commit, from what the forge shows: the factory App's
// latest verify check run on the merged commit is a candidate publish's success. The row is not the evidence, because
// the merge can be observed before the publish's transaction is, and a lagging row would then be a false breach (SEC-2).
// A success that is not a candidate's publish never counts: the admission of a pull request head is a success too, and a
// head can be a merged commit. A revoked, blocked or withdrawn candidate's latest run is a failure, so it never counts
// either. A merged commit the row knows nothing of has no pass.
func (v *Verifier) hadPass(ctx context.Context, repo forge.RepoID, st *prState, merged string) (bool, error) {
	if st.candidate(merged) == nil {
		return false, nil
	}
	runs, err := v.d.Forge.ListCheckRuns(ctx, repo, merged)
	if err != nil {
		return false, fmt.Errorf("list check runs of the merged commit: %w", err)
	}
	return v.publishedRun(runs) != nil, nil
}

// publishedRun is the factory's newest verify check run in runs when it is a candidate's published success, else nil.
// Only the factory's App counts: a run of any other App with the same name is not the verdict (SEC-2), and the
// admission success of a pull request head is not a publish.
func (v *Verifier) publishedRun(runs []forge.CheckRun) *forge.CheckRun {
	latest := v.latestFactoryRun(runs)
	if latest == nil || latest.Status != forge.CheckCompleted || latest.Conclusion != forge.ConclusionSuccess || latest.Output.Title != publishTitle() {
		return nil
	}
	return latest
}

// publishTitle is the title of the check run [Verifier.publishSuccess] writes for a verified pass.
func publishTitle() string { return Render(Verdict{Disposition: Pass}).Title }

// applyRepo is the repository pass's transaction. Subjects are woken before any row is written, so every transaction
// takes the subject's lock before the row's.
func (v *Verifier) applyRepo(ctx context.Context, tx store.Txn, repo forge.RepoID, rules RulesDecision, required []checkRef, groups []forge.MergeGroup, fresh []observedMerge, now time.Time) error {
	prev, prevRow, err := getRepoState(ctx, tx, repo)
	if err != nil {
		return err
	}
	next := repoState{
		V: payloadVersion, RulesMode: string(rules.Mode), RulesReasons: rules.Reasons, RulesDigest: rules.Digest,
		ReadAt: now.Format(time.RFC3339Nano), Checks: required,
	}
	groupRows, wake, active := groupStates(groups)
	next.Groups = groupRows
	var ejected []int
	merged := map[int]bool{}
	for i := range fresh {
		merged[fresh[i].merge.PR] = true
	}
	// Members that were in an active group and are neither in one now nor merged were ejected.
	for gi := range prev.Groups {
		for _, m := range prev.Groups[gi].Members {
			if !merged[m.PR] && !active[m.PR] && !slices.Contains(ejected, m.PR) {
				ejected = append(ejected, m.PR)
			}
		}
	}
	subjects := append(slices.Clone(wake), ejected...)
	for i := range fresh {
		subjects = append(subjects, fresh[i].merge.PR)
	}
	var errs []error
	seen := map[int]bool{}
	for _, pr := range subjects {
		if seen[pr] {
			continue
		}
		seen[pr] = true
		if werr := loop.WantReread(ctx, tx, PRSubject(v.cfg.Forge, repo, pr)); werr != nil {
			errs = append(errs, fmt.Errorf("wake pull request %d: %w", pr, werr))
		}
	}
	for i := range fresh {
		om := &fresh[i]
		if om.obs.Feature != "" && om.obs.FeatureNumber > 0 {
			if werr := loop.WantReread(ctx, tx, loop.IssueSubject(v.cfg.Forge, repo, om.obs.FeatureNumber)); werr != nil {
				errs = append(errs, fmt.Errorf("wake the feature issue: %w", werr))
			}
		}
	}
	if joined := errors.Join(errs...); joined != nil {
		return joined
	}
	if perr := putRepoState(ctx, tx, repo, &next, prevRow); perr != nil {
		return perr
	}
	for _, pr := range ejected {
		if eerr := v.recordEjected(ctx, tx, repo, pr); eerr != nil {
			return eerr
		}
	}
	for i := range fresh {
		if merr := v.recordMerge(ctx, tx, repo, &fresh[i], now); merr != nil {
			return merr
		}
	}
	return nil
}

// groupStates is the active groups as the repository row remembers them, the pull requests to wake in group order, and
// the set of pull requests that are members now.
func groupStates(groups []forge.MergeGroup) (states []groupState, wake []int, active map[int]bool) {
	active = map[int]bool{}
	for gi := range groups {
		g := &groups[gi]
		if g.State != forge.GroupActive {
			continue
		}
		gs := groupState{Candidate: g.CandidateSHA, Base: g.BaseSHA}
		for _, m := range g.Members {
			gs.Members = append(gs.Members, memberState{PR: m.PR, Head: m.HeadSHA, Candidate: m.CandidateSHA})
			active[m.PR] = true
			wake = append(wake, m.PR)
		}
		states = append(states, gs)
	}
	return states, wake, active
}

// recordEjected marks the current candidate of an ejected member. Its published pass, if any, is for a candidate that
// no longer exists.
func (v *Verifier) recordEjected(ctx context.Context, tx store.Txn, repo forge.RepoID, pr int) error {
	st, row, err := getPR(ctx, tx, repo, pr)
	if err != nil || row.Version == 0 {
		return err
	}
	changed := false
	for i := range st.Candidates {
		// A block stays a block: the failure is on the head and a new push is what clears it (PIP-1).
		if c := &st.Candidates[i]; c.State != stateEjected && c.State != stateRevoked && c.State != stateWithdrawn && c.State != stateBlocked {
			c.State, changed = stateEjected, true
		}
	}
	if !changed {
		return nil
	}
	return putPR(ctx, tx, repo, &st, row)
}

// recordMerge records a merge in the pull request's row, and the breach when the factory had published no pass for the
// merged candidate (SEC-2): a merge the verdict did not allow.
func (v *Verifier) recordMerge(ctx context.Context, tx store.Txn, repo forge.RepoID, om *observedMerge, now time.Time) error {
	st, row, err := getPR(ctx, tx, repo, om.merge.PR)
	if err != nil {
		return err
	}
	if st.Merged != nil && st.Merged.Commit == om.merge.MergedCommit {
		return nil
	}
	st.Merged = &mergedState{
		Head: om.merge.HeadSHA, Commit: om.merge.MergedCommit, At: om.merge.At.UTC().Format(time.RFC3339Nano),
		By: om.merge.MergedBy.Forge + ":" + om.merge.MergedBy.ID, HadPass: om.hadPass,
	}
	if st.Node == "" {
		st.Node = om.node
	}
	if perr := putPR(ctx, tx, repo, &st, row); perr != nil {
		return perr
	}
	if om.hadPass {
		return nil
	}
	attrs := map[string]string{
		"pr": strconv.Itoa(om.merge.PR), attrHead: om.merge.HeadSHA, "merged_commit": om.merge.MergedCommit,
		"merged_by": om.merge.MergedBy.Forge + ":" + om.merge.MergedBy.ID, "observed_at": now.Format(time.RFC3339Nano),
	}
	_, err = tx.Append(ctx, v.transition(v.changeSubject(repo, om.node), targetMergeWithoutVerdict, "breach", attrs))
	if err != nil {
		return fmt.Errorf("append merge-without-verdict record: %w", err)
	}
	return nil
}
