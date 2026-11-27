// Copyright 2026 The Lightsout Authors
// SPDX-License-Identifier: Apache-2.0

package acceptance

import (
	"context"
	"errors"
	"fmt"
	"time"

	"github.com/elliott-davis/lightsout/internal/forge"
	"github.com/elliott-davis/lightsout/internal/loop"
	"github.com/elliott-davis/lightsout/internal/store"
	"github.com/elliott-davis/lightsout/internal/verify"
)

// MergeObserved records a merge attributed to a feature in the feature's merge ledger and puts the feature in the
// repository's open set (PIP-3, PIP-15). A merge of no feature is ignored. It is idempotent by (pull request, merged
// commit): verify reports a merge again when a later step failed. The ledger entry is built from the observation's own
// fields, and the feature is woken first, so every transaction takes the subject's lock before the rows' (the same
// order as the loop's re-read). verify calls it before it records the merge row, and wakes the feature again in the
// transaction that does. When the open set is full the entry is dropped with a static warning: the poll cannot
// name the feature, but the feature's own re-reads still find the merge through verify's rows.
func (s *Service) MergeObserved(ctx context.Context, repo forge.RepoID, m verify.MergeObservation) error {
	if m.Feature == "" || m.FeatureNumber < 1 {
		return nil
	}
	now := s.d.Clock().UTC()
	return s.d.Store.Tx(ctx, func(ctx context.Context, tx store.Txn) error {
		if err := loop.WantReread(ctx, tx, loop.AcceptanceSubject(s.cfg.Forge, repo, m.FeatureNumber)); err != nil {
			return fmt.Errorf("wake acceptance: %w", err)
		}
		held, err := getRow(ctx, tx, ledgerRowID(m.Feature))
		if err != nil {
			return err
		}
		ledger, err := decodeLedger(held)
		if err != nil {
			return err
		}
		known := false
		for _, e := range ledger.Entries {
			known = known || e.PR == m.Merge.PR && e.Commit == m.Merge.MergedCommit
		}
		if !known {
			if len(ledger.Entries) >= maxLedger {
				// The ledger is full: the feature's re-read sees the overflow and blocks (merge-ledger-full).
				s.d.Logger.WarnContext(ctx, "acceptance_merge_ledger_full")
				ledger.Overflow = true
			} else {
				ledger.Entries = append(ledger.Entries, ledgerEntry{
					PR: m.Merge.PR, Commit: m.Merge.MergedCommit, At: m.Merge.At.UTC().Format(time.RFC3339Nano),
					HadPass: m.HadPass, PlanPR: m.PlanPR,
				})
			}
			ledger.V = payloadVersion
			if gerr := putRow(ctx, tx, ledgerRowID(m.Feature), repo, ledger, held); gerr != nil {
				return gerr
			}
		}
		oheld, err := getRow(ctx, tx, openRowID(repo))
		if err != nil {
			return err
		}
		open, err := decodeOpen(oheld)
		if err != nil {
			return err
		}
		if !open.set(m.FeatureNumber, now) {
			s.d.Logger.WarnContext(ctx, "acceptance_open_set_full")
			return nil
		}
		open.V = payloadVersion
		return putRow(ctx, tx, openRowID(repo), repo, open, oheld)
	})
}

// Task is the poll: it wakes the features of each repository's open set whose time came. Register it with the loop.
func (s *Service) Task() loop.Task {
	return loop.Task{Name: "acceptance-poll", Every: s.cfg.PollEvery, Run: s.poll}
}

func (s *Service) poll(ctx context.Context) error {
	var errs []error
	for _, name := range s.d.Repos.Repositories() {
		repo := forge.RepoID(name)
		err := s.d.Store.Tx(ctx, func(ctx context.Context, tx store.Txn) error {
			held, err := getRow(ctx, tx, openRowID(repo))
			if err != nil || !held.exists {
				return err
			}
			open, err := decodeOpen(held)
			if err != nil {
				return err
			}
			now := s.d.Clock().UTC()
			for _, e := range open.Entries {
				after, _ := time.Parse(time.RFC3339Nano, e.After) // validated by decodeOpen
				if after.After(now) {
					continue
				}
				if err = loop.WantReread(ctx, tx, loop.AcceptanceSubject(s.cfg.Forge, repo, e.Number)); err != nil {
					return fmt.Errorf("wake acceptance: %w", err)
				}
			}
			return nil
		})
		if err != nil {
			// One repository's failure does not stop the others from being woken.
			errs = append(errs, fmt.Errorf("poll acceptance of %s: %w", repo, err))
		}
	}
	return errors.Join(errs...)
}
