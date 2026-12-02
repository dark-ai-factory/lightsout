// Copyright 2026 The Lightsout Authors
// SPDX-License-Identifier: Apache-2.0

package intake

import (
	"context"
	"errors"
	"fmt"
	"slices"
	"strings"

	"github.com/elliott-davis/lightsout/internal/audit"
	"github.com/elliott-davis/lightsout/internal/forge"
	"github.com/elliott-davis/lightsout/internal/holdout"
	"github.com/elliott-davis/lightsout/internal/markdown"
	"github.com/elliott-davis/lightsout/internal/specplan"
	"github.com/elliott-davis/lightsout/internal/store"
	"github.com/elliott-davis/lightsout/internal/suitecap"
)

// HandoffResult is the outcome of [Service.Handoff].
type HandoffResult struct {
	// Committed says the spec of the current plan revision is committed, at SHA under Ref.
	Committed bool
	SHA, Ref  string
	// Waiting says the hand-off waits for the holdout suite, and Blocking lists the approved scenario IDs that block it.
	Waiting  bool
	Blocking []string
}

// handoffSnapshot is what a hand-off reads before it acts.
type handoffSnapshot struct {
	feat  featureState
	issue issueState
}

// readHandoff reads the issue row and the feature row in one transaction and checks the issue with the forge: it has to
// be the issue of the node (not a pull request) and live where the row says.
func (s *Service) readHandoff(ctx context.Context, node string) (handoffSnapshot, error) {
	var snap handoffSnapshot
	err := s.d.Store.Tx(ctx, func(ctx context.Context, tx store.Txn) error {
		snap = handoffSnapshot{}
		irow, err := tx.Get(ctx, store.KindIssue, node)
		if errors.Is(err, store.ErrNotFound) {
			return ErrStaleDraft
		}
		if err != nil {
			return fmt.Errorf("get issue row: %w", err)
		}
		if snap.issue, err = decodeRow(irow); err != nil {
			return err
		}
		frow, err := getFeatureRow(ctx, tx, node)
		if err != nil {
			return err
		}
		if frow == nil {
			return ErrStaleDraft
		}
		if snap.feat, err = decodeFeature(*frow); err != nil {
			return err
		}
		if serr := standing(&snap.issue, irow.ApprovedRevision, &snap.feat); serr != nil {
			return serr
		}
		return nil
	})
	if err != nil {
		return snap, err
	}
	issue, err := s.d.Forge.GetIssue(ctx, forge.RepoID(snap.feat.Repo), snap.feat.Number)
	if errors.Is(err, forge.ErrNotFound) {
		return snap, ErrStaleDraft
	}
	if err != nil {
		return snap, fmt.Errorf("get issue: %w", err)
	}
	if !issueStands(issue, node, &snap.issue) {
		return snap, ErrStaleDraft
	}
	return snap, nil
}

// issueStands reports whether the live issue is the issue of the node, not a pull request, where the row says, and has no
// unprocessed edit or close (INT-9, SEC-10).
func issueStands(issue forge.Issue, node string, st *issueState) bool {
	return issue.NodeID == node && !issue.IsPullRequest && identOf(issue) == st.Ident && liveMatches(issue, st)
}

// Handoff publishes the spec of the feature's current plan to the repository (INT-5, INT-9). A feature waits until
// its holdout suite is eligible; a task or fix does not. The spec is committed under the factory's path
// ([specplan.SpecDir]) by [SpecCommitter.CommitSpec], and only recorded when the plan and the approvals it was made
// from still stand and the suite is still eligible with the same head. A hand-off that was paused while the plan moved
// gets [ErrStaleDraft] and records nothing. It is safe to call again after any failure.
func (s *Service) Handoff(ctx context.Context, featureNode string) (HandoffResult, error) {
	snap, err := s.readHandoff(ctx, featureNode)
	if err != nil {
		return HandoffResult{}, err
	}
	f := &snap.feat
	if f.State != featPlanned || f.Plan == nil {
		return HandoffResult{}, ErrStaleDraft
	}
	if f.Committed != nil && f.Committed.PlanRevision == f.PlanRevision {
		return HandoffResult{Committed: true, SHA: f.Committed.SHA, Ref: f.Committed.Ref}, nil
	}
	head, waiting, err := s.holdoutGate(ctx, f, featureNode)
	if err != nil || waiting != nil {
		return derefWaiting(waiting), err
	}
	claimed, issueAtClaim, err := s.claimHandoff(ctx, f, featureNode)
	if err != nil {
		return HandoffResult{}, err
	}
	ref, err := s.commitSpec(ctx, &claimed, &issueAtClaim, featureNode, head)
	if err != nil {
		return HandoffResult{}, err
	}
	// The issue is read again: an edit or a close that arrived while the spec was committed makes it stale.
	live, gerr := s.d.Forge.GetIssue(ctx, forge.RepoID(f.Repo), f.Number)
	if errors.Is(gerr, forge.ErrNotFound) {
		return HandoffResult{}, ErrStaleDraft
	}
	if gerr != nil {
		return HandoffResult{}, fmt.Errorf("get issue: %w", gerr)
	}
	if !issueStands(live, featureNode, &snap.issue) {
		return HandoffResult{}, ErrStaleDraft
	}
	if claimed.Kind == TypeFeature {
		// The suite is read again: what was committed counts only if it is still the eligible one.
		st, serr := s.d.Holdouts.Status(ctx, holdout.SuiteID{Repo: forge.RepoID(f.Repo), Issue: f.Number})
		if serr != nil {
			return HandoffResult{}, fmt.Errorf("holdout status: %w", serr)
		}
		if !st.Eligible || st.Head != head {
			return HandoffResult{Waiting: true, Blocking: slices.Clone(st.Blocking)}, nil
		}
	}
	recorded, rerr := s.recordCommitted(ctx, f, featureNode, &claimed, ref)
	if rerr != nil {
		return HandoffResult{}, rerr
	}
	return HandoffResult{Committed: true, SHA: recorded.SHA, Ref: recorded.Ref}, nil
}

func derefWaiting(w *HandoffResult) HandoffResult {
	if w == nil {
		return HandoffResult{}
	}
	return *w
}

// holdoutGate asks the suite of a feature. It returns the head the hand-off is made at, or the result of a hand-off that
// has to wait (and records what blocks it, once for each change of the list). A task or fix has no suite.
func (s *Service) holdoutGate(ctx context.Context, f *featureState, node string) (holdout.Revision, *HandoffResult, error) {
	if f.Kind != TypeFeature {
		return "", nil, nil
	}
	st, err := s.d.Holdouts.Status(ctx, holdout.SuiteID{Repo: forge.RepoID(f.Repo), Issue: f.Number})
	if err != nil {
		return "", nil, fmt.Errorf("holdout status: %w", err)
	}
	if st.Eligible {
		return st.Head, nil, nil
	}
	blocking := slices.Clone(st.Blocking)
	slices.Sort(blocking)
	capped := 0 // a suite stuck at its revision limit is told apart: only an owner raise moves it (PIP-15, INT-9)
	if st.Stuck() {
		capped = st.Limit
	}
	if !slices.Equal(blocking, f.LastBlocking) || capped != f.LastCapped {
		if rerr := s.recordBlocking(ctx, f, node, f.PlanRevision, blocking, capped); rerr != nil {
			return "", nil, rerr
		}
	}
	return "", &HandoffResult{Waiting: true, Blocking: blocking}, nil
}

// claimHandoff is the first transaction of a hand-off: it claims the revision, and returns the feature and the issue as
// they were at the claim, which the spec is made from.
func (s *Service) claimHandoff(ctx context.Context, f *featureState, node string) (featureState, issueState, error) {
	rev := f.PlanRevision
	key := "spec/" + node + "/" + rev
	var claimed featureState
	var issueAtClaim issueState
	err := s.featureTx(ctx, forge.RepoID(f.Repo), f.Number, node, "", func(ctx context.Context, tx store.Txn, c *featureCtx) ([]audit.Record, error) {
		if c.feat.State != featPlanned || c.feat.PlanRevision != rev {
			return nil, ErrStaleDraft
		}
		if serr := standing(&c.issue, c.issueRow.ApprovedRevision, &c.feat); serr != nil {
			return nil, serr
		}
		nf := c.feat.clone()
		nf.Publishing = &publishing{PlanRevision: rev, Key: key}
		ns := c.issue.clone()
		if perr := s.putBoth(ctx, tx, c, &ns, &nf); perr != nil {
			return nil, perr
		}
		claimed, issueAtClaim = nf, ns
		return nil, nil
	})
	return claimed, issueAtClaim, err
}

// commitSpec renders the spec of the claimed plan from the recorded plan and the approved scenarios and has the
// committer write it. The ref it answers has to be the one for this revision.
func (s *Service) commitSpec(ctx context.Context, claimed *featureState, issue *issueState, node string, head holdout.Revision) (SpecRef, error) {
	rev := claimed.PlanRevision
	meta := specplan.SpecMeta{Repo: claimed.Repo, Issue: claimed.Number, PlanRevision: rev, ScenarioRevision: claimed.ScenarioRevision}
	if claimed.Kind == TypeFeature {
		if issue.Scenarios == nil || issue.Scenarios.Approved == nil {
			return SpecRef{}, ErrStaleDraft
		}
		meta.Scenarios = slices.Clone(issue.Scenarios.Approved.Scenarios)
	}
	files, err := specplan.SpecFiles(meta, claimed.Plan)
	if err != nil {
		return SpecRef{}, fmt.Errorf("render spec: %w", err)
	}
	if claimed.Kind == TypeFix {
		// The visible scenario and the reproducer ride in the spec: the oracle harness reads the reproducer from it (INT-17).
		r := issue.Fix
		if r == nil || r.Recorded == nil || r.Recorded.Revision == "" || r.Recorded.Revision != claimed.FixRevision {
			return SpecRef{}, ErrStaleDraft
		}
		text, ferr := specplan.RenderFixSpec(claimed.Number, r.Recorded.Revision, r.Recorded.Scenario, r.Recorded.Record.Reproducer.Path, r.Recorded.Record.Reproducer.Name)
		if ferr != nil {
			return SpecRef{}, fmt.Errorf("render fix spec: %w", ferr)
		}
		files = append(files, forge.FileWrite{Path: specplan.FixSpecFile(claimed.Number), Data: []byte(text)})
	}
	ref, err := s.d.Committer.CommitSpec(ctx, SpecCommit{
		Key: "spec/" + node + "/" + rev, Repo: forge.RepoID(claimed.Repo), FeatureNode: node, Number: claimed.Number, SwitchKey: claimed.Key,
		PlanRevision: rev, ScenarioRevision: claimed.ScenarioRevision, SuiteHead: string(head), Files: files,
	})
	if err != nil {
		return SpecRef{}, fmt.Errorf("commit spec: %w", err)
	}
	if ref.SHA == "" || ref.Ref != specplan.SpecRef(claimed.Key, rev) {
		return SpecRef{}, errors.New("commit spec: the committer answered a ref that is not the one for this revision")
	}
	return ref, nil
}

// recordCommitted is the second transaction of a hand-off: it records the commit, only if the plan and the approvals are
// still the ones the spec was made from. A concurrent hand-off that already recorded the revision wins: this one
// writes nothing and answers the recorded ref. A hand-off whose claim is gone is stale.
func (s *Service) recordCommitted(ctx context.Context, f *featureState, node string, claimed *featureState, ref SpecRef) (SpecRef, error) {
	rev := claimed.PlanRevision
	recorded := ref
	err := s.featureTx(ctx, forge.RepoID(f.Repo), f.Number, node, "", func(ctx context.Context, tx store.Txn, c *featureCtx) ([]audit.Record, error) {
		cf := &c.feat
		if cf.State != featPlanned || cf.PlanRevision != rev || cf.ScenarioRevision != claimed.ScenarioRevision || c.featRow.CurrentRevision != rev {
			return nil, ErrStaleDraft
		}
		if cf.Committed != nil && cf.Committed.PlanRevision == rev {
			recorded = SpecRef{SHA: cf.Committed.SHA, Ref: cf.Committed.Ref}
			return nil, nil
		}
		if cf.Publishing == nil || cf.Publishing.PlanRevision != rev {
			return nil, ErrStaleDraft
		}
		if serr := standing(&c.issue, c.issueRow.ApprovedRevision, cf); serr != nil {
			return nil, serr
		}
		nf := cf.clone()
		nf.Committed = &committedSpec{PlanRevision: rev, SHA: ref.SHA, Ref: ref.Ref}
		nf.Publishing, nf.LastBlocking = nil, nil
		ns := c.issue.clone()
		ns.Seq++
		addReceipt(&ns, newReceipt(c.node, ns.Seq, receiptSpec, renderSpecReceipt(claimed.Key, rev, ref)))
		if perr := s.putBoth(ctx, tx, c, &ns, &nf); perr != nil {
			return nil, perr
		}
		attrs := map[string]string{attrRevision: rev, "sha": ref.SHA, "ref": ref.Ref, "switch": claimed.Key}
		return []audit.Record{s.featureRecord(&ns, c.node, cf.State, cf.State, basisSpecCommitted, attrs)}, nil
	})
	return recorded, err
}

// recordBlocking records the scenarios that block the hand-off and posts a receipt that names them, once for each
// change of the list or of the limit a stuck suite holds (capped, 0 if it is not stuck).
func (s *Service) recordBlocking(ctx context.Context, f *featureState, node, rev string, blocking []string, capped int) error {
	return s.featureTx(ctx, forge.RepoID(f.Repo), f.Number, node, "", func(ctx context.Context, tx store.Txn, c *featureCtx) ([]audit.Record, error) {
		if c.feat.State != featPlanned || c.feat.PlanRevision != rev {
			return nil, ErrStaleDraft
		}
		if serr := standing(&c.issue, c.issueRow.ApprovedRevision, &c.feat); serr != nil {
			return nil, serr
		}
		if slices.Equal(c.feat.LastBlocking, blocking) && c.feat.LastCapped == capped {
			return nil, nil
		}
		nf := c.feat.clone()
		nf.LastBlocking, nf.LastCapped = slices.Clone(blocking), capped
		ns := c.issue.clone()
		ns.Seq++
		addReceipt(&ns, newReceipt(c.node, ns.Seq, receiptWaiting, renderWaiting(rev, blocking, capped, suitecap.Revision(c.node, holdout.SuiteID{Repo: forge.RepoID(c.feat.Repo), Issue: c.feat.Number}, capped))))
		if err := s.putBoth(ctx, tx, c, &ns, &nf); err != nil {
			return nil, err
		}
		return nil, nil
	})
}

// raiseSuiteCapVerb is the issue verb of an installation admin's raise of a suite's revision limit
// (acceptance.VerbRaiseSuiteCap; a test pins the two).
const raiseSuiteCapVerb = "raise-suite-cap"

// renderWaiting is the waiting receipt. capped is the revision limit a stuck suite holds, or 0; below
// [holdout.MaxRevisions] the receipt names the command that raises it (raiseRev is the revision it takes), and at the
// ceiling it says the feature has to be filed again. It is fixed text and counts.
func renderWaiting(rev string, blocking []string, capped int, raiseRev string) string {
	var b strings.Builder
	b.WriteString("**Lightsout is waiting for the holdout suite.**\n\n")
	fmt.Fprintf(&b, "The spec of plan revision %s is committed once the suite is eligible.\n", markdown.Code(rev, 64))
	if len(blocking) > 0 {
		b.WriteString("\nBlocking scenarios:\n\n")
		for i, id := range blocking {
			if i == 50 {
				fmt.Fprintf(&b, "- %d more not shown\n", len(blocking)-i)
				break
			}
			fmt.Fprintf(&b, "- %s\n", markdown.Code(id, 64))
		}
	}
	switch {
	case capped == 0:
	case capped >= holdout.MaxRevisions:
		fmt.Fprintf(&b, "\nThe suite holds the most revisions it may (%d), so no new revision can be proposed. The feature has to be filed again as a new issue.\n", capped)
	default:
		fmt.Fprintf(&b, "\nThe suite holds its limit of %d revisions, so no new revision can be proposed. An installation admin can raise the limit by %d with:\n\n```\n/lightsout %s %s\n```\n",
			capped, holdout.RevisionRaiseStep, raiseSuiteCapVerb, raiseRev)
	}
	return b.String()
}

func renderSpecReceipt(key, rev string, ref SpecRef) string {
	var b strings.Builder
	b.WriteString("**Lightsout committed the spec.**\n\n")
	fmt.Fprintf(&b, "- Path: %s\n", markdown.Code(specplan.SpecDir+"/"+key+"/spec.md", 200))
	fmt.Fprintf(&b, "- Ref: %s\n", markdown.Code(ref.Ref, 200))
	fmt.Fprintf(&b, "- Commit: %s\n", markdown.Code(ref.SHA, 64))
	fmt.Fprintf(&b, "- Plan revision: %s\n", markdown.Code(rev, 64))
	return b.String()
}
