// Copyright 2026 The Lightsout Authors
// SPDX-License-Identifier: Apache-2.0

package acceptance

import (
	"context"
	"errors"
	"fmt"
	"slices"
	"strings"
	"time"

	"github.com/elliott-davis/lightsout/internal/forge"
	"github.com/elliott-davis/lightsout/internal/loop"
	"github.com/elliott-davis/lightsout/internal/store"
	"github.com/elliott-davis/lightsout/internal/verify"
)

// MergeObserved records a merge attributed to a feature in the feature's merge ledger and puts the feature in the
// repository's open set (PIP-3, PIP-15). A merge without a Verify pass, and any overflow of the ledger, is also recorded
// on the feature row at whatever place it names (created when missing), see recordOnFeature. A merge of no feature is ignored. It is idempotent by (pull request, merged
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
	var moved place // where the feature is now, when it left this place
	var left bool
	err := s.d.Store.Tx(ctx, func(ctx context.Context, tx store.Txn) error {
		if err := loop.WantReread(ctx, tx, loop.AcceptanceSubject(s.cfg.Forge, repo, m.FeatureNumber)); err != nil {
			return fmt.Errorf("wake acceptance: %w", err)
		}
		ledger, err := s.recordInLedger(ctx, tx, repo, m)
		if err != nil {
			return err
		}
		var cerr error
		if moved, left, cerr = s.recordOnFeature(ctx, tx, repo, m, ledger.Overflow); cerr != nil {
			return cerr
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
	if err != nil || !left {
		return err
	}
	// The feature row names another place: wake that place's acceptance so it blocks promptly. The subject cannot be
	// taken here without reading the row first (subjects come before rows), so it is its own transaction, as verify's
	// wakeRepoPass does. The carried merge is already committed. An error here is returned and fails verify's repository
	// pass, and the retry is safe because MergeObserved is idempotent by (pull request, merged commit).
	return s.d.Store.Tx(ctx, func(ctx context.Context, tx store.Txn) error {
		if err := loop.WantReread(ctx, tx, loop.AcceptanceSubject(s.cfg.Forge, forge.RepoID(moved.Repo), moved.Issue)); err != nil {
			return fmt.Errorf("wake acceptance: %w", err)
		}
		return nil
	})
}

// recordInLedger adds the merge to the feature's ledger at this place unless it is known, and returns the ledger.
func (s *Service) recordInLedger(ctx context.Context, tx store.Txn, repo forge.RepoID, m verify.MergeObservation) (ledgerRow, error) {
	held, err := getRow(ctx, tx, ledgerRowID(m.Feature, repo, m.FeatureNumber))
	if err != nil {
		return ledgerRow{}, err
	}
	ledger, err := decodeLedger(held, repo, m.FeatureNumber)
	if err != nil {
		return ledgerRow{}, err
	}
	for _, e := range ledger.Entries {
		if e.PR == m.Merge.PR && e.Commit == m.Merge.MergedCommit {
			return ledger, nil
		}
	}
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
	ledger.V, ledger.Repo, ledger.Issue = payloadVersion, string(repo), m.FeatureNumber
	if err := putRow(ctx, tx, ledgerRowID(m.Feature, repo, m.FeatureNumber), repo, ledger, held); err != nil {
		return ledgerRow{}, err
	}
	return ledger, nil
}

// recordOnFeature records a merge without a Verify pass, and any overflow of the ledger just written, on the feature
// row itself, at whatever place the row names, creating the row when it is missing (PIP-3, SEC-10, NFR-5). The feature
// row is what a transfer's reset compares and swaps, so a merge observed during a reset, or before any row existed,
// makes the reset conflict and retry instead of being lost; and a row naming another place carries the offender onto
// that place. A merge with a pass and no overflow leaves the row alone. It returns the place the row names and whether
// that is another place than (repo, FeatureNumber).
func (s *Service) recordOnFeature(ctx context.Context, tx store.Txn, repo forge.RepoID, m verify.MergeObservation, overflowed bool) (place, bool, error) {
	held, err := getRow(ctx, tx, featureRowID(m.Feature))
	if err != nil {
		return place{}, false, err
	}
	row, foreign, err := decodeFeature(held, repo, m.Feature, m.FeatureNumber)
	if err != nil {
		return place{}, false, err
	}
	changed := false
	if !m.HadPass {
		c := carriedPR{Repo: string(repo), PR: m.Merge.PR}
		switch {
		case slices.Contains(row.Carried, c):
		case len(row.Carried) >= maxLedger:
			changed = !row.CarriedOverflow
			row.CarriedOverflow = true
		default:
			row.Carried = append(row.Carried, c)
			slices.SortFunc(row.Carried, func(a, b carriedPR) int {
				if d := strings.Compare(a.Repo, b.Repo); d != 0 {
					return d
				}
				return a.PR - b.PR
			})
			changed = true
		}
	}
	if overflowed && !row.CarriedOverflow {
		row.CarriedOverflow, changed = true, true
	}
	if changed {
		if err := putRow(ctx, tx, featureRowID(m.Feature), forge.RepoID(row.Repo), row, held); err != nil {
			return place{}, false, err
		}
	}
	if foreign == nil {
		return place{}, false, nil
	}
	return *foreign, true, nil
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
