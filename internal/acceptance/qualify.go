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
	issue, err := s.d.Forge.GetIssue(ctx, repo, number)
	if errors.Is(err, forge.ErrNotFound) || err == nil && (issue.IsPullRequest || issue.NodeID == "") {
		return Qualification{Reason: QualNoPlan}, nil
	}
	if err != nil {
		return Qualification{}, fmt.Errorf("get issue: %w", err)
	}
	if issue.State == forge.IssueClosed {
		return Qualification{Reason: QualIssueClosed}, nil
	}
	view, err := s.d.Plans.Plan(ctx, issue.NodeID)
	if errors.Is(err, intake.ErrStaleDraft) {
		return Qualification{Reason: QualNoPlan}, nil
	}
	if err != nil {
		return Qualification{}, fmt.Errorf("read plan: %w", err)
	}
	if view.Kind != intake.TypeFeature {
		return Qualification{Reason: QualNotFeature}, nil
	}
	row, ledger, err := s.readRows(ctx, repo, issue.NodeID, number)
	if err != nil {
		return Qualification{}, err
	}
	if row.State != statePassed || row.Current == nil || row.Current.Verdict != verdictPassed || ledger.Overflow {
		return Qualification{Reason: QualNotPassed}, nil
	}
	run := row.Current
	if row.PassedPlanRevision != view.Revision || run.PlanRevision != view.Revision {
		return Qualification{Reason: QualPlanChanged}, nil
	}
	// The merge facts are read again here, the way the scheduler reads them: a merge that no re-read has processed yet
	// still counts (PIP-3, SEC-10).
	facts, err := mergeFactsOf(ctx, s.d.Merges, repo, view, ledger)
	if err != nil {
		return Qualification{}, err
	}
	if len(facts.offenders) > 0 || len(row.Offenders) > 0 {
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
		res.Record.ArtifactDigest != run.Record.ArtifactDigest || res.Record.SwitchConfigDigest != run.Record.SwitchConfigDigest {
		return Qualification{Reason: QualRunNotFinal}, nil
	}
	return Qualification{
		Passed: true, Reason: QualQualified, RunID: run.RunID, CandidateSHA: run.Record.CandidateSHA,
		PlanRevision: view.Revision, IntentRevision: res.Record.IntentRevision,
	}, nil
}

// readRows reads the feature row and the merge ledger in one transaction.
func (s *Service) readRows(ctx context.Context, repo forge.RepoID, node string, number int) (row featureRow, ledger ledgerRow, err error) {
	err = s.d.Store.Tx(ctx, func(ctx context.Context, tx store.Txn) error {
		held, gerr := getRow(ctx, tx, featureRowID(node))
		if gerr != nil {
			return gerr
		}
		if row, gerr = decodeFeature(held, repo, node, number); gerr != nil {
			return gerr
		}
		lheld, gerr := getRow(ctx, tx, ledgerRowID(node))
		if gerr != nil {
			return gerr
		}
		ledger, gerr = decodeLedger(lheld)
		return gerr
	})
	return row, ledger, err
}
