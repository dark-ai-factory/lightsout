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
	"github.com/elliott-davis/lightsout/internal/nonswitch"
	"github.com/elliott-davis/lightsout/internal/store"
)

// watchSkew is the margin the first watch cutoff is moved back by, so a merge whose recorded time is a little before the
// pass that observes it is not taken for history.
const watchSkew = time.Minute

// Audit targets and outcomes of the verifier's own records.
const (
	targetMergeWithoutVerdict = "merge-without-verdict"
	targetRulesMode           = "rules-mode"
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
	started := v.d.Clock().UTC()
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
	// A queue or merge list the forge could not show completely is a refusal, not a stall: the install is not safe
	// while the factory cannot see the queue (SEC-2, PIP-2), and the refusal must reach the row for every member's
	// re-read to see. Any other error is transient and retried.
	groups, err := v.d.Forge.MergeGroups(ctx, repo)
	groupsKnown := true
	switch {
	case errors.Is(err, forge.ErrIncomplete):
		groupsKnown = false
		decision.Reasons = append(slices.Clone(decision.Reasons), ReasonQueueUnreadable)
	case err != nil:
		return nil, fmt.Errorf("list merge groups: %w", err)
	}
	merges, err := v.d.Forge.ObservedMerges(ctx, repo)
	mergesKnown := true
	switch {
	case errors.Is(err, forge.ErrIncomplete):
		mergesKnown = false
		decision.Reasons = append(slices.Clone(decision.Reasons), ReasonMergesUnreadable)
	case err != nil:
		return nil, fmt.Errorf("list observed merges: %w", err)
	}
	if !groupsKnown || !mergesKnown {
		decision.Mode = RulesRefused
	}
	now := v.d.Clock().UTC()
	// The baseline: the repository is watched from the start of the first pass that writes its row, or the factory's
	// start when that is earlier, less a margin for clock skew. Merges before it that the factory has no row for are
	// history, not breaches (SEC-2). A merge that landed during the reads, or that triggered the pass, is after it.
	watchFrom := started
	if !v.cfg.WatchFrom.IsZero() && v.cfg.WatchFrom.Before(watchFrom) {
		watchFrom = v.cfg.WatchFrom
	}
	cutoff := watchFrom.UTC().Add(-watchSkew).Truncate(time.Second)
	var prev repoState
	if err = v.d.Store.Tx(ctx, func(ctx context.Context, tx store.Txn) error {
		var gerr error
		prev, _, gerr = getRepoState(ctx, tx, repo)
		return gerr
	}); err != nil {
		return nil, fmt.Errorf("read the repository row: %w", err)
	}
	if prev.WatchedSince != "" {
		// An unparseable time fails closed: the cutoff is the zero time, so every unrecorded merge in the window is
		// observed.
		cutoff = time.Time{}
		if t, perr := time.Parse(time.RFC3339Nano, prev.WatchedSince); perr == nil {
			cutoff = t
		}
	}
	var fresh []observedMerge
	if mergesKnown {
		if fresh, err = v.newMerges(ctx, repo, merges, cutoff); err != nil {
			return nil, err
		}
	}
	var departed []departedCandidate
	if groupsKnown {
		departed = v.settleDeparted(ctx, repo, &prev, groups)
	}
	return func(ctx context.Context, tx store.Txn) error {
		return v.applyRepo(ctx, tx, repo, branch, decision, required, groups, fresh, departed, groupsKnown, mergesKnown, now, cutoff)
	}, nil
}

// Bounds of the departed list: how many candidates a pass follows, and how many passes follow one that never settles.
const (
	maxDeparted      = 64
	maxDepartedTries = 5
)

// settleDeparted completes the factory's in-progress verify run on every candidate that left the merge queue, in place
// and as cancelled, so a Retrying check written for a member that was then ejected, merged or closed does not stay in
// progress with nothing to clear it (PIP-2). It is only called when the groups were read. The candidates are the ones
// the row remembers as members and the ones an earlier pass kept in Departed, less every candidate of a member of an
// active group now.
//
// Each pass reads the candidate's runs. No factory run, or a completed one, settles the entry. An in-progress run is
// cancelled with [Verifier.cancelRun] and the entry is kept with one more try: the next pass confirms it, and catches a
// Retrying run that a re-read racing this pass wrote after the list. A read or write that failed is logged by type and
// kept for the next pass, and an entry that is still unsettled after [maxDepartedTries] passes, or past the cap of
// [maxDeparted], is dropped with a log line. It never returns an error: the repository pass carries the SEC-2 refusals
// and breach records, and a cleanup that cannot finish must not stop them.
//
// A merged member needs no exclusion. The update keeps the run's start time, so the run is the same latest run for
// [Verifier.latestFactoryRun], [Verifier.publishedRun] and [Verifier.hadPass], and one that is still in progress is
// never a pass. The cancel can only touch the run that was latest when the list was read: a success written after
// the list is a newer run and stays the latest.
func (v *Verifier) settleDeparted(ctx context.Context, repo forge.RepoID, prev *repoState, groups []forge.MergeGroup) []departedCandidate {
	live := memberCandidates(groups)
	tries := map[string]int{}
	for _, d := range prev.Departed {
		tries[d.SHA] = d.Tries
	}
	var shas []string
	add := func(sha string) {
		if sha != "" && !live[sha] && !slices.Contains(shas, sha) {
			shas = append(shas, sha)
		}
	}
	for gi := range prev.Groups {
		for _, m := range prev.Groups[gi].Members {
			add(m.Candidate)
		}
	}
	for _, d := range prev.Departed {
		add(d.SHA)
	}
	return v.settleCandidates(ctx, repo, prev, shas, tries, live)
}

// memberCandidates is the set of candidate SHAs of the members of every active group.
func memberCandidates(groups []forge.MergeGroup) map[string]bool {
	live := map[string]bool{}
	for gi := range groups {
		if groups[gi].State != forge.GroupActive {
			continue
		}
		for _, m := range groups[gi].Members {
			live[m.CandidateSHA] = true
		}
	}
	return live
}

// settleCandidates is the settling half of [Verifier.settleDeparted], shared with the departed drain task: it cancels
// the in-progress factory run of each candidate in shas that is not live, and returns the entries to keep, with one
// more try each. shas is capped at [maxDeparted]; tries holds the tries each candidate already has.
func (v *Verifier) settleCandidates(ctx context.Context, repo forge.RepoID, rs *repoState, shas []string, tries map[string]int, live map[string]bool) []departedCandidate {
	if len(shas) > maxDeparted {
		for _, sha := range shas[maxDeparted:] {
			v.d.Logger.WarnContext(ctx, "verify_departed_dropped", "repo", string(repo), "candidate", sha, "reason", "cap")
		}
		shas = shas[:maxDeparted]
	}
	var kept []departedCandidate
	for _, sha := range shas {
		if live[sha] {
			continue // a member of an active group again: its run is the verdict's to write
		}
		runs, err := v.d.Forge.ListCheckRuns(ctx, repo, sha)
		if err == nil {
			latest := v.latestFactoryRun(runs)
			if latest == nil || latest.Status == forge.CheckCompleted {
				continue // settled
			}
			err = v.cancelRun(ctx, repo, *latest, LeftQueueOutput(rs))
		}
		if err != nil {
			v.d.Logger.WarnContext(ctx, "verify_departed_check_not_settled", "repo", string(repo), "candidate", sha, "error_type", fmt.Sprintf("%T", err))
		}
		d := departedCandidate{SHA: sha, Tries: tries[sha] + 1}
		if d.Tries > maxDepartedTries {
			v.d.Logger.WarnContext(ctx, "verify_departed_dropped", "repo", string(repo), "candidate", sha, "reason", "tries")
			continue
		}
		kept = append(kept, d)
	}
	return kept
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
	if !v.cfg.RulesAudited {
		// No auditor: a bypass list the reader shows empty is not evidence of an empty list, because GitHub hides it from a
		// caller that may not write the ruleset. The bypass list is unknown, so every merge needs lights-on (#25, CON-8).
		rules.BypassUnknown, rules.BypassOther, rules.EnforceAdmins = true, true, false
	}
	var checks []checkRef
	for _, c := range rules.RequiredChecks {
		checks = append(checks, checkRef{Context: c.Context, AppID: c.AppID})
	}
	return checkRules(rules, v.cfg.FactoryAppID, v.advisory[repo]), checks, nil
}

// newMerges finds the merges no row records yet, reads whether the factory had published its pass for each, and tells
// the merge observers (which are idempotent, so a retry of the transaction is safe).
//
// A merge of a pull request the factory has no row for, from before the cutoff (the repository's watched-since time), is
// baseline history: it is skipped before anything is read or told to anyone. A pull request with a row is always
// recorded, because a member's re-read can run before the first repository pass.
func (v *Verifier) newMerges(ctx context.Context, repo forge.RepoID, merges []forge.ObservedMerge, cutoff time.Time) ([]observedMerge, error) {
	var out []observedMerge
	for i := range merges {
		m := merges[i]
		var recorded bool
		var st prState
		var hasRow bool
		err := v.d.Store.Tx(ctx, func(ctx context.Context, tx store.Txn) error {
			var gerr error
			var row store.Row
			st, row, gerr = getPR(ctx, tx, repo, m.PR)
			hasRow = row.Version != 0
			recorded = gerr == nil && st.Merged != nil && st.Merged.Commit == m.MergedCommit
			return gerr
		})
		if err != nil {
			return nil, fmt.Errorf("read the row of pull request %d: %w", m.PR, err)
		}
		if recorded || (!hasRow && m.At.Before(cutoff)) {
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

// MergeRecord is what the verify row holds of a merged pull request.
type MergeRecord struct {
	// Head is the pull request's head at merge.
	Head string
	// Commit is the merged commit on the default branch.
	Commit string
	// At is when the forge merged it.
	At time.Time
	// HadPass says the factory had published its pass for the merged candidate.
	HadPass bool
}

// MergedPullRequest reads the merge the verify row records for a pull request, in its own transaction. ok is false
// when there is no row or the pull request is not recorded as merged. A malformed merge time is an error (PIP-3).
func (v *Verifier) MergedPullRequest(ctx context.Context, repo forge.RepoID, number int) (rec MergeRecord, ok bool, err error) {
	err = v.d.Store.Tx(ctx, func(ctx context.Context, tx store.Txn) error {
		rec, ok = MergeRecord{}, false
		st, row, gerr := getPR(ctx, tx, repo, number)
		if gerr != nil {
			return gerr
		}
		if row.ID == "" || st.Merged == nil {
			return nil
		}
		at, perr := time.Parse(time.RFC3339Nano, st.Merged.At)
		if perr != nil {
			return fmt.Errorf("verify row %s: malformed merge time", row.ID)
		}
		rec, ok = MergeRecord{Head: st.Merged.Head, Commit: st.Merged.Commit, At: at.UTC(), HadPass: st.Merged.HadPass}, true
		return nil
	})
	if err != nil {
		return MergeRecord{}, false, fmt.Errorf("read merge of pull request %d: %w", number, err)
	}
	return rec, ok, nil
}

// MergedChange is a merged pull request as Verify recorded it, with the PR's node ID and the non-switchable record of the
// merged candidate.
type MergedChange struct {
	MergeRecord
	// Node is the node ID of the pull request's change, as the verify row holds it.
	Node string
	// Record is the factory's stored record of the merged candidate, or nil when the merge holds none (an undeclared
	// change, a merge without the factory's pass, or a merge from before records were stored).
	Record *nonswitch.Record
}

// MergedChange reads the merge the verify row records for a pull request, with its node ID and the stored
// non-switchable record of the merged candidate, in one transaction. ok is false when there is no row or the pull
// request is not recorded as merged. A malformed merge time is an error, and so is a record row that is missing or
// is not the one the merge recorded ([ErrNonswitchRecordDamaged]): on any error the value is zero and ok is false.
func (v *Verifier) MergedChange(ctx context.Context, repo forge.RepoID, number int) (MergedChange, bool, error) {
	var out MergedChange
	var ok bool
	err := v.d.Store.Tx(ctx, func(ctx context.Context, tx store.Txn) error {
		out, ok = MergedChange{}, false
		st, row, gerr := getPR(ctx, tx, repo, number)
		if gerr != nil {
			return gerr
		}
		if row.ID == "" || st.Merged == nil {
			return nil
		}
		at, perr := time.Parse(time.RFC3339Nano, st.Merged.At)
		if perr != nil {
			return fmt.Errorf("verify row %s: malformed merge time", row.ID)
		}
		mc := MergedChange{
			MergeRecord: MergeRecord{Head: st.Merged.Head, Commit: st.Merged.Commit, At: at.UTC(), HadPass: st.Merged.HadPass},
			Node:        st.Node,
		}
		if d := st.Merged.NonswitchRecord; d != "" {
			rec, rerr := readNonswitchRecord(ctx, tx, repo, number, st.Merged.Commit, d)
			if rerr != nil {
				return rerr
			}
			mc.Record = &rec
		}
		out, ok = mc, true
		return nil
	})
	if err != nil {
		return MergedChange{}, false, fmt.Errorf("read merged change of pull request %d: %w", number, err)
	}
	return out, ok, nil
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
func (v *Verifier) applyRepo(ctx context.Context, tx store.Txn, repo forge.RepoID, branch string, rules RulesDecision, required []checkRef, groups []forge.MergeGroup, fresh []observedMerge, departed []departedCandidate, groupsKnown, mergesKnown bool, now, cutoff time.Time) error {
	prev, prevRow, err := getRepoState(ctx, tx, repo)
	if err != nil {
		return err
	}
	next := repoState{
		V: payloadVersion, RulesMode: string(rules.Mode), RulesReasons: rules.Reasons, RulesDigest: rules.Digest,
		ReadAt: now.Format(time.RFC3339Nano), Checks: required, WatchedSince: prev.WatchedSince,
	}
	if next.WatchedSince == "" {
		next.WatchedSince = cutoff.Format(time.RFC3339Nano)
	}
	next.Departed = prev.Departed
	if groupsKnown {
		next.Departed = departed
	}
	groupRows, wake, active := groupStates(groups)
	next.Groups = groupRows
	merged := map[int]bool{}
	for i := range fresh {
		merged[fresh[i].merge.PR] = true
	}
	var ejected []int
	next.Groups, next.Left, wake, ejected = settleGroups(&prev, next.Groups, wake, merged, active, groupsKnown, mergesKnown)
	subjects := append(slices.Clone(wake), ejected...)
	for i := range fresh {
		subjects = append(subjects, fresh[i].merge.PR)
	}
	// The subjects are taken in the install's one order (see [loop.AcceptanceSubject]): pull requests, then issues,
	// then acceptance subjects, each in ascending number, so two transactions that wake overlapping sets cannot
	// deadlock (NFR-5, P6).
	slices.Sort(subjects)
	subjects = slices.Compact(subjects)
	var features []int
	for i := range fresh {
		if om := &fresh[i]; om.obs.Feature != "" && om.obs.FeatureNumber > 0 {
			features = append(features, om.obs.FeatureNumber)
		}
	}
	slices.Sort(features)
	features = slices.Compact(features)
	var errs []error
	for _, pr := range subjects {
		if werr := loop.WantReread(ctx, tx, PRSubject(v.cfg.Forge, repo, pr)); werr != nil {
			errs = append(errs, fmt.Errorf("wake pull request %d: %w", pr, werr))
		}
	}
	for _, n := range features {
		if werr := loop.WantReread(ctx, tx, loop.IssueSubject(v.cfg.Forge, repo, n)); werr != nil {
			errs = append(errs, fmt.Errorf("wake the feature issue: %w", werr))
		}
	}
	// MergeObserved (in observe, before applyRepo) already woke acceptance and wrote its ledger, with HadPass taken from
	// the forge's published check run. This is a second wake, in the transaction that records the merge, so a re-read
	// that raced ahead of that row commit is woken again (PIP-3).
	for _, n := range features {
		if werr := loop.WantReread(ctx, tx, loop.AcceptanceSubject(v.cfg.Forge, repo, n)); werr != nil {
			errs = append(errs, fmt.Errorf("wake the feature acceptance: %w", werr))
		}
	}
	if joined := errors.Join(errs...); joined != nil {
		return joined
	}
	if perr := putRepoState(ctx, tx, repo, &next, prevRow); perr != nil {
		return perr
	}
	if rerr := v.recordRulesMode(ctx, tx, repo, branch, prev.RulesMode, next.RulesMode); rerr != nil {
		return rerr
	}
	for _, pr := range ejected {
		if eerr := v.recordEjected(ctx, tx, repo, pr); eerr != nil {
			return eerr
		}
	}
	for i := range fresh {
		if merr := v.recordMerge(ctx, tx, repo, &fresh[i], now, prev.RulesMode, next.RulesMode); merr != nil {
			return merr
		}
	}
	return nil
}

// recordRulesMode audits a move of the rules mode into or out of advisory: the merge queue's gate changed, so the log
// says so. Other moves are not recorded here.
func (v *Verifier) recordRulesMode(ctx context.Context, tx store.Txn, repo forge.RepoID, branch, prev, next string) error {
	advisory := string(RulesAdvisory)
	if prev == next || (prev != advisory && next != advisory) {
		return nil
	}
	sub := audit.Subject{Kind: audit.SubjectRepo, Repo: string(repo), ID: branch}
	if _, err := tx.Append(ctx, v.transition(sub, targetRulesMode, next, map[string]string{"prev_mode": prev})); err != nil {
		return fmt.Errorf("append rules-mode record: %w", err)
	}
	return nil
}

// settleGroups decides what the row remembers of the groups, whom to wake and whom to record ejected, from what the pass
// could read. Both lists readable: the live groups, and the remembered members (and the ones that left unclassified
// earlier) that neither merged nor are live are ejected. Groups unreadable: the remembered groups and the unclassified
// leavers are kept, the members woken so their re-reads see the refusal, and no ejection recorded. Merges unreadable:
// the live groups are stored, the live members and the remembered ones that are no longer live are woken, and no
// ejection is recorded, because a member that left may have merged or been ejected; those members are kept in Left so
// the next pass that reads both classifies them.
func settleGroups(prev *repoState, live []groupState, wake []int, merged, active map[int]bool, groupsKnown, mergesKnown bool) (groups []groupState, left, woken, ejected []int) {
	switch {
	case groupsKnown && mergesKnown:
		return live, nil, wake, ejectedMembers(prev, merged, active)
	case !groupsKnown:
		return prev.Groups, prev.Left, memberPRs(prev.Groups), nil
	}
	left = slices.Clone(prev.Left)
	for _, pr := range memberPRs(prev.Groups) {
		if active[pr] {
			continue
		}
		if !slices.Contains(wake, pr) {
			wake = append(wake, pr)
		}
		if !slices.Contains(left, pr) {
			left = append(left, pr)
		}
	}
	return live, left, wake, nil
}

// ejectedMembers are the members of the remembered groups, and the ones that left unclassified, that were neither
// merged nor are in an active group now.
func ejectedMembers(prev *repoState, merged, active map[int]bool) []int {
	var ejected []int
	for _, pr := range append(memberPRs(prev.Groups), prev.Left...) {
		if !merged[pr] && !active[pr] && !slices.Contains(ejected, pr) {
			ejected = append(ejected, pr)
		}
	}
	return ejected
}

// memberPRs are the pull requests of the groups, in group order.
func memberPRs(groups []groupState) []int {
	var prs []int
	for gi := range groups {
		for _, m := range groups[gi].Members {
			prs = append(prs, m.PR)
		}
	}
	return prs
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
	if st.Merged != nil {
		return nil // a merged pull request's candidate was not ejected, whatever the remembered groups say
	}
	changed := false
	for i := range st.Candidates {
		// A block stays a block: the failure is on the head and a new push is what clears it (PIP-1).
		if c := &st.Candidates[i]; c.State != stateEjected && c.State != stateRevoked && c.State != stateWithdrawn && c.State != stateBlocked {
			// Only a pass (an intent or a published candidate) can still merge with the factory's pass, when the merge
			// listing lags the repository pass that ejected it, so only it keeps its record digest (PIP-9).
			if c.State != stateIntent && c.State != statePublished {
				c.NonswitchRecord = ""
			}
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
func (v *Verifier) recordMerge(ctx context.Context, tx store.Txn, repo forge.RepoID, om *observedMerge, now time.Time, prevMode, nextMode string) error {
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
	// Only the digest of a pass is copied: an intent, a published candidate, or one ejected after its pass (the merge
	// listing can lag the repository pass that ejected it). Ejecting clears the digest of any other candidate, and a
	// withdrawn, revoked, blocked or evaluated candidate holds none, so such a merge has no record and the union
	// answers ErrExpandRecordMissing. A pass whose row a later intent overwrote reads as ErrNonswitchRecordDamaged,
	// which the union maps to the same final answer (PIP-9, SEC-11).
	if cs := st.candidate(om.merge.MergedCommit); om.hadPass && cs != nil &&
		(cs.State == stateIntent || cs.State == statePublished || cs.State == stateEjected) {
		st.Merged.NonswitchRecord = cs.NonswitchRecord
	}
	if perr := putPR(ctx, tx, repo, &st, row); perr != nil {
		return perr
	}
	if om.hadPass {
		return nil
	}
	attrs := map[string]string{
		"prev_mode": prevMode, "rules_mode": nextMode,
		"pr": strconv.Itoa(om.merge.PR), attrHead: om.merge.HeadSHA, "merged_commit": om.merge.MergedCommit,
		"merged_by": om.merge.MergedBy.Forge + ":" + om.merge.MergedBy.ID, "observed_at": now.Format(time.RFC3339Nano),
	}
	_, err = tx.Append(ctx, v.transition(v.changeSubject(repo, om.node), targetMergeWithoutVerdict, "breach", attrs))
	if err != nil {
		return fmt.Errorf("append merge-without-verdict record: %w", err)
	}
	return nil
}
