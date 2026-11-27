// Copyright 2026 The Lightsout Authors
// SPDX-License-Identifier: Apache-2.0

package activation

import (
	"context"
	"errors"
	"fmt"
	"slices"
	"strconv"

	"github.com/elliott-davis/lightsout/internal/contract"
	"github.com/elliott-davis/lightsout/internal/forge"
	"github.com/elliott-davis/lightsout/internal/store"
)

// Observe adopts the landed policy when the forge reports that the approved head of a proposal merged. Until then
// the previous policy governs every pull request, the proposal included.
//
// The given ObservedMerge is only a claim. Observe re-reads the pull request, which must be merged into the
// configured default branch at the approved head, requires the merged commit to be reachable from the default
// branch head and to contain the trusted base (a three-dot comparison alone is relative to the merge base, so a
// squash commit on an older branch could revert approved files and still compare clean), and requires the active
// state to be exactly the one the approval was planned under.
//
// A merge that fails any of these, or of a tree that is not what was approved, adopts nothing and returns a
// *[BlockedError]: it is a policy breach to report, not to adopt. Reporting it (and auditing it as a breach) is the
// caller's: the merge wiring of #30. Delivering the same observation again, even concurrently, is a no-op. The
// returned function writes the new active policy, the activated change and the audit record in one transaction.
func (a *Activator) Observe(ctx context.Context, repo forge.RepoID, merge forge.ObservedMerge) (func(ctx context.Context, tx store.Txn) error, error) {
	if merge.Repo != "" && merge.Repo != repo {
		return nil, errors.New("observed merge belongs to another repository")
	}
	if !validDigest(merge.HeadSHA) || !validDigest(merge.MergedCommit) {
		return nil, errors.New("observed merge lacks full commit SHAs")
	}
	rd := newReader(a.d.Forge)
	issue, err := rd.GetIssue(ctx, repo, merge.PR)
	if err != nil {
		return nil, fmt.Errorf("get pull request issue: %w", err)
	}
	if !issue.IsPullRequest || issue.NodeID == "" {
		return nil, errors.New("the pull request has no issue node ID")
	}
	st, err := a.readStored(ctx, repo, issue.NodeID)
	if err != nil {
		return nil, err
	}
	if st.change == nil {
		return nil, blocked(ReasonNotApproved)
	}
	ps, ok := decodeProposal(*st.change)
	switch {
	case !ok:
		return nil, blocked(ReasonProductChange)
	case ps.State == stateActivated:
		return func(context.Context, store.Txn) error { return nil }, nil // already adopted
	case ps.State != stateApproved || ps.MergeIntent == nil || st.change.CurrentRevision != ps.MergeIntent.Plan:
		return nil, blocked(ReasonNotApproved)
	case merge.HeadSHA != ps.MergeIntent.Head:
		return nil, blocked(ReasonUnapprovedHead)
	}
	intent := *ps.MergeIntent
	if cerr := a.intentCurrent(intent, st.active, st.activeState); cerr != nil {
		return nil, cerr
	}
	if cerr := a.confirmMerge(ctx, rd, repo, merge, intent); cerr != nil {
		return nil, cerr
	}
	plan := &Plan{rd: rd, repo: repo, pr: merge.PR, nodeID: issue.NodeID, head: intent.Head, base: intent.Base}
	if st.active != nil {
		plan.active, plan.generation = &st.activeState, st.activeState.Generation
	}
	if lerr := a.loadTrusted(ctx, plan); lerr != nil {
		return nil, lerr
	}
	landed, err := a.verifyLanded(ctx, plan, ps, merge.MergedCommit)
	if err != nil {
		return nil, err
	}
	owners, err := a.loadOwners(ctx, rd, repo, merge.MergedCommit)
	if err != nil {
		return nil, err
	}
	next := policyState{
		Generation: intent.Generation + 1, TrustDigest: a.trustDigest, InstallRevision: a.cfg.InstallRevision,
		Contracts: []fileDigest{}, Change: issue.NodeID,
	}
	for _, f := range landed.Files() {
		next.Contracts = append(next.Contracts, fileDigest{Path: f.Path, SHA256: f.SHA256})
	}
	if owners.Path() != "" {
		sum, serr := a.sumAt(ctx, rd, repo, merge.MergedCommit, owners.Path(), ReasonLandedMismatch)
		if serr != nil {
			return nil, serr
		}
		next.Codeowners = &fileDigest{Path: owners.Path(), SHA256: sum}
	}
	return func(ctx context.Context, tx store.Txn) error {
		return a.activate(ctx, tx, plan, intent, next, merge)
	}, nil
}

// intentCurrent requires the active state to be the one the approval was planned under: the same generation (none
// when the intent is generation 0), the same active revision, and the same install trust digest and revision. An
// approval made before another proposal activated, or before the install changed, adopts nothing (no generation
// mixing).
func (a *Activator) intentCurrent(intent mergeIntent, row *store.Row, cur policyState) error {
	switch {
	case row == nil && intent.Generation != 0,
		row != nil && (intent.Generation != cur.Generation || row.CurrentRevision != intent.Base):
		return blocked(ReasonStaleBase)
	case intent.TrustDigest != a.trustDigest || intent.InstallRevision != a.cfg.InstallRevision:
		return blocked(ReasonInstallChanged)
	}
	return nil
}

// confirmMerge checks the claim of an observed merge against the forge: the pull request is merged into the
// default branch at the approved head, and the merged commit is on the default branch and contains the trusted
// base.
func (a *Activator) confirmMerge(ctx context.Context, rd Forge, repo forge.RepoID, merge forge.ObservedMerge, intent mergeIntent) error {
	pull, err := rd.GetPullRequest(ctx, repo, merge.PR)
	if err != nil {
		return fmt.Errorf("get pull request: %w", err)
	}
	defRef, err := a.defaultRef(ctx, repo)
	if err != nil {
		return err
	}
	switch {
	case pull.State != forge.PRMerged:
		return blocked(ReasonNotMerged)
	case pull.HeadSHA != intent.Head:
		return blocked(ReasonUnapprovedHead)
	case "refs/heads/"+pull.BaseRef != defRef:
		return blocked(ReasonWrongBase)
	}
	mainHead, err := rd.ResolveRef(ctx, repo, defRef)
	if err != nil {
		return fmt.Errorf("resolve default branch head: %w", err)
	}
	if aerr := a.requireAncestor(ctx, rd, repo, mainHead, merge.MergedCommit, ReasonNotOnDefaultBranch); aerr != nil {
		return aerr
	}
	return a.requireAncestor(ctx, rd, repo, merge.MergedCommit, intent.Base, ReasonNotDescendant)
}

// activate is the transaction of [Activator.Observe].
func (a *Activator) activate(ctx context.Context, tx store.Txn, plan *Plan, intent mergeIntent, next policyState, merge forge.ObservedMerge) error {
	// The change row is locked first so a second delivery of the same observation waits for the first one's
	// transaction and then sees activated (a no-op) instead of a moved repo row. Unlike the repo row at generation 0,
	// it always exists for an approved proposal. The lock order is change row, then repo row, then audit head.
	crow, err := tx.GetForUpdate(ctx, store.KindChange, plan.nodeID)
	if err != nil {
		return fmt.Errorf("get change row: %w", err)
	}
	cur, ok := decodeProposal(crow)
	switch {
	case !ok:
		return blocked(ReasonProductChange)
	case cur.State == stateActivated:
		return nil // a second delivery of the same observation
	case cur.State != stateApproved || cur.MergeIntent == nil || *cur.MergeIntent != intent || crow.CurrentRevision != intent.Plan:
		return fmt.Errorf("%w: the proposal changed", store.ErrConflict)
	}
	payload, err := encode(next)
	if err != nil {
		return err
	}
	rrow := store.Row{
		Kind: store.KindRepo, ID: string(plan.repo), Repo: string(plan.repo), CurrentRevision: merge.MergedCommit,
		SchemaVersion: payloadVersion, Payload: payload,
	}
	// The active state must still be the one the approval was planned under: no row at generation 0, else the same
	// revision and generation. Anything else means another proposal activated first, and this one adopts nothing.
	old, err := tx.Get(ctx, store.KindRepo, string(plan.repo))
	switch {
	case errors.Is(err, store.ErrNotFound):
		if intent.Generation != 0 {
			return blocked(ReasonStaleBase)
		}
		_, err = tx.Put(ctx, rrow, 0, "")
	case err != nil:
		return fmt.Errorf("get repo row: %w", err)
	default:
		var prev policyState
		if prev, err = decodePolicy(old); err != nil {
			return err
		}
		if cerr := a.intentCurrent(intent, &old, prev); cerr != nil {
			return cerr
		}
		_, err = tx.Put(ctx, rrow, old.Version, intent.Base)
	}
	if err != nil {
		return fmt.Errorf("put repo row: %w", err)
	}
	cur.State = stateActivated
	if payload, err = encode(cur); err != nil {
		return err
	}
	crow.Payload = payload
	if _, err = tx.Put(ctx, crow, crow.Version, crow.CurrentRevision); err != nil {
		return fmt.Errorf("put change row: %w", err)
	}
	_, err = tx.Append(ctx, a.transition(plan.subject(), stateActivated, map[string]string{
		"plan":       intent.Plan,
		"head":       intent.Head,
		"base":       intent.Base,
		"merged":     merge.MergedCommit,
		"generation": strconv.Itoa(next.Generation),
		"contracts":  strconv.Itoa(len(next.Contracts)),
	}))
	if err != nil {
		return fmt.Errorf("append activation record: %w", err)
	}
	return nil
}

// verifyLanded checks that the merged tree is what was approved: every protected path that differs from the trusted
// base is an approved path, every approved path holds the approved head's bytes and mode, and the landed contract
// set loads, compiles and equals the approved head's.
func (a *Activator) verifyLanded(ctx context.Context, plan *Plan, ps proposalState, merged string) (*contract.Set, error) {
	approved := map[string]bool{}
	for _, ar := range ps.Areas {
		for _, p := range ar.Paths {
			approved[p] = true
		}
	}
	delta, err := plan.rd.Compare(ctx, plan.repo, plan.base, merged)
	if err != nil {
		return nil, forgeError(ReasonLandedMismatch, "compare trusted base and merged commit", err)
	}
	if paths := deltaPaths(delta); len(paths) > 0 {
		prot, _, serr := a.protectedSplit(plan.trusted, paths)
		if serr != nil {
			return nil, serr
		}
		for _, p := range prot {
			if !approved[p] {
				return nil, blocked(ReasonLandedMismatch)
			}
		}
	}
	headTree, err := plan.rd.Tree(ctx, plan.repo, plan.head)
	if err != nil {
		return nil, forgeError(ReasonLandedMismatch, "read tree "+plan.head, err)
	}
	mergedTree, err := plan.rd.Tree(ctx, plan.repo, merged)
	if err != nil {
		return nil, forgeError(ReasonLandedMismatch, "read tree "+merged, err)
	}
	for p := range approved {
		want, werr := readEntry(headTree, p)
		if werr != nil {
			return nil, werr
		}
		got, gerr := readEntry(mergedTree, p)
		if gerr != nil {
			return nil, gerr
		}
		if !want.equal(got) {
			return nil, blocked(ReasonLandedMismatch)
		}
	}
	headSet, err := a.loadSet(ctx, plan.rd, plan.repo, plan.head, ReasonLandedMismatch)
	if err != nil {
		return nil, err
	}
	landed, err := a.loadSet(ctx, plan.rd, plan.repo, merged, ReasonLandedMismatch)
	if err != nil {
		return nil, err
	}
	if _, err = contract.Compile(landed, a.baseline, a.cfg.Defaults); err != nil {
		return nil, a.landedError(err)
	}
	if !slices.Equal(headSet.Files(), landed.Files()) {
		return nil, blocked(ReasonLandedMismatch)
	}
	return landed, nil
}

func (a *Activator) landedError(err error) error {
	var ve *contract.ValidationError
	if errors.As(err, &ve) {
		return blocked(ReasonLandedMismatch)
	}
	return fmt.Errorf("compile landed contracts: %w", err)
}
