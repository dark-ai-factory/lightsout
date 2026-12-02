// Copyright 2026 The Lightsout Authors
// SPDX-License-Identifier: Apache-2.0

package acceptance

import (
	"context"
	"errors"
	"fmt"
	"slices"

	"github.com/elliott-davis/lightsout/internal/forge"
	"github.com/elliott-davis/lightsout/internal/holdout"
	"github.com/elliott-davis/lightsout/internal/intake"
	"github.com/elliott-davis/lightsout/internal/store"
)

// Qualification says whether the feature of an issue qualifies now (PIP-3): its run passed, final and independent of
// the runner's own say; the plan is the revision that run was started under, complete, handed off and merged through
// Verify; and the approved scenarios are the ones the run was pinned to. It reads everything fresh: nothing is cached
// from an earlier look. A fix or a task never qualifies here.
func (s *Service) Qualification(ctx context.Context, repo forge.RepoID, number int) (Qualification, error) {
	issue, view, early, err := s.readFeature(ctx, repo, number)
	if err != nil || early != "" {
		return Qualification{Reason: early}, err
	}
	row, ledger, foreign, err := s.readRows(ctx, repo, issue.NodeID, number)
	if err != nil {
		return Qualification{}, err
	}
	if foreign || row.State != statePassed || row.Current == nil || row.Current.Verdict != verdictPassed || ledger.Overflow || row.CarriedOverflow {
		return Qualification{Reason: QualNotPassed}, nil
	}
	run := row.Current
	// The run ID hashes its own inputs: a row whose plan revision, merge set or sequence was rewritten to fit another
	// plan no longer names its run (SEC-10, PIP-3). Public IDs only.
	if !run.bound(row, issue.NodeID) {
		return Qualification{}, fmt.Errorf("%w: acceptance run %s does not match its inputs", ErrCorrupt, run.RunID)
	}
	if row.PassedPlanRevision != view.Revision || run.PlanRevision != view.Revision {
		return Qualification{Reason: QualPlanChanged}, nil
	}
	// The merge facts are read again here, the way the scheduler reads them: a merge that no re-read has processed yet
	// still counts (PIP-3, SEC-10).
	facts, err := mergeFactsOf(ctx, s.d.Merges, repo, view, ledger)
	if err != nil {
		return Qualification{}, err
	}
	if len(facts.offenders) > 0 || len(row.Offenders) > 0 || len(carriedIn(row.Carried, repo)) > 0 {
		return Qualification{Reason: QualUnverifiedMerge}, nil
	}
	for _, c := range facts.contains {
		if !slices.Contains(run.Contains, c) {
			return Qualification{Reason: QualStaleCandidate}, nil
		}
	}
	if !view.AcceptanceReady(facts.merged) || !view.HandedOff() {
		return Qualification{Reason: QualNotReady}, nil
	}
	if view.Intent == nil || view.Intent.Revision != run.Record.IntentRevision {
		return Qualification{Reason: QualIntentChanged}, nil
	}
	// The live intent is read again: an edit awaiting approval, or another approved revision, withdraws the pass even
	// when the plan view is stale (INT-9, SEC-10).
	if changed, ierr := s.liveIntentChanged(ctx, holdout.SuiteID{Repo: repo, Issue: number}, view.Intent.Revision, run.Record.IntentRevision); ierr != nil {
		return Qualification{}, ierr
	} else if changed {
		return Qualification{Reason: QualIntentChanged}, nil
	}
	// The scheduler's own row is not the evidence: the holdout store's run is, read again.
	cred, err := s.d.Credentials.SchedulerCredential(ctx, repo)
	if err != nil {
		return Qualification{}, fmt.Errorf("scheduler credential: %w", err)
	}
	res, err := s.d.Holdouts.RunResult(ctx, cred, run.RunID)
	if err != nil {
		return Qualification{}, fmt.Errorf("read the run: %w", err)
	}
	if !res.Final || !res.Passed || res.Record.CandidateSHA != run.Record.CandidateSHA || res.Revision != run.Record.SuiteRevision ||
		res.Suite != (holdout.SuiteID{Repo: repo, Issue: number}) || res.Record.RunID != run.RunID ||
		res.Record.IntentRevision != view.Intent.Revision ||
		res.Record.ArtifactDigest != run.Record.ArtifactDigest || res.Record.SwitchConfigDigest != run.Record.SwitchConfigDigest ||
		res.Record.SwitchKey != view.Key || res.Record.SwitchKey != run.Record.SwitchKey {
		return Qualification{Reason: QualRunNotFinal}, nil
	}
	// The stored config text is the evidence of what was served: it must parse strictly, hash to its digest and name
	// this run's candidate and feature key (PIP-3, NFR-4, SEC-10).
	cfg, perr := ParseSwitchConfig(res.Record.SwitchConfig)
	bound := perr == nil && SwitchConfigDigest(res.Record.SwitchConfig) == res.Record.SwitchConfigDigest &&
		cfg.SHA == res.Record.CandidateSHA && cfg.Feature == res.Record.SwitchKey
	if !bound {
		return Qualification{Reason: QualRunNotFinal}, nil
	}
	return Qualification{
		Passed: true, Reason: QualQualified, RunID: run.RunID, CandidateSHA: run.Record.CandidateSHA,
		PlanRevision: view.Revision, IntentRevision: res.Record.IntentRevision,
	}, nil
}

// readFeature reads the issue and the plan of the place asked about. A non-empty early is the qualification reason to
// answer at once: the issue or the plan is not a feature at this place, or the issue is closed.
func (s *Service) readFeature(ctx context.Context, repo forge.RepoID, number int) (issue forge.Issue, view intake.PlanView, early string, err error) {
	issue, err = s.d.Forge.GetIssue(ctx, repo, number)
	if errors.Is(err, forge.ErrNotFound) || err == nil && (issue.IsPullRequest || issue.NodeID == "" || issue.Repo != repo || issue.Number != number) {
		return issue, view, QualNoPlan, nil
	}
	if err != nil {
		return issue, view, "", fmt.Errorf("get issue: %w", err)
	}
	if issue.State == forge.IssueClosed {
		return issue, view, QualIssueClosed, nil
	}
	view, err = s.d.Plans.Plan(ctx, issue.NodeID)
	if errors.Is(err, intake.ErrStaleDraft) {
		return issue, view, QualNoPlan, nil
	}
	if err != nil {
		return issue, view, "", fmt.Errorf("read plan: %w", err)
	}
	switch {
	case view.Repo != repo || view.Number != number:
		// Intake's feature row names another place (a transfer not re-approved yet): nothing here is read for this one.
		return issue, view, QualNoPlan, nil
	case view.Kind != intake.TypeFeature:
		return issue, view, QualNotFeature, nil
	}
	return issue, view, "", nil
}

// bound says the run's own inputs still hash to its ID and its sequence is the row's.
func (run *runRow) bound(row featureRow, node string) bool {
	return run.Seq == row.Seq && runIDOf(node, run.PlanRevision, run.SuiteNumber, run.Seq, run.Contains) == run.RunID
}

// liveIntentChanged reads the live intent and says it is no longer the revision the plan view and the run name.
func (s *Service) liveIntentChanged(ctx context.Context, suite holdout.SuiteID, viewRev, runRev string) (bool, error) {
	cur, err := s.d.Intents.Current(ctx, suite)
	if err != nil {
		return false, fmt.Errorf("read live intent: %w", err)
	}
	return cur.Pending || cur.Approved != viewRev || cur.Approved != runRev, nil
}

// readRows reads the feature row and the merge ledger of the feature at this place in one transaction. foreign says
// the feature row names another place: it is returned as stored and is never reset on a read path.
func (s *Service) readRows(ctx context.Context, repo forge.RepoID, node string, number int) (row featureRow, ledger ledgerRow, foreign bool, err error) {
	err = s.d.Store.Tx(ctx, func(ctx context.Context, tx store.Txn) error {
		held, gerr := getRow(ctx, tx, featureRowID(node))
		if gerr != nil {
			return gerr
		}
		var other *place
		if row, other, gerr = decodeFeature(held, repo, node, number); gerr != nil {
			return gerr
		}
		foreign = other != nil
		lheld, gerr := getRow(ctx, tx, ledgerRowID(node, repo, number))
		if gerr != nil {
			return gerr
		}
		ledger, gerr = decodeLedger(lheld, repo, number)
		return gerr
	})
	return row, ledger, foreign, err
}
