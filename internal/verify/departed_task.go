// Copyright 2026 The Lightsout Authors
// SPDX-License-Identifier: Apache-2.0

package verify

import (
	"context"
	"errors"
	"fmt"
	"slices"

	"github.com/elliott-davis/lightsout/internal/forge"
	"github.com/elliott-davis/lightsout/internal/loop"
	"github.com/elliott-davis/lightsout/internal/store"
)

// DepartedTask is [Verifier.SettleDeparted] as a periodic task for the loop's [loop.Deps].Tasks, every DepartedEvery.
func (v *Verifier) DepartedTask() loop.Task {
	return loop.Task{Name: "verify-settle-departed", Every: v.cfg.DepartedEvery, Run: v.SettleDeparted}
}

// SettleDeparted drains the departed lists of the repository rows (PIP-2). The repository pass records a candidate
// that left the merge queue in the row's Departed list and cancels its in-progress run, but when that cancel fails
// and no webhook or delivery follows, nothing runs the pass again. This task retries the cancel on its own clock, so
// a Retrying check never stays in progress with nothing to clear it.
//
// It does nothing while the installation is halted: the halt's own revocation task owns the checks then (SEC-6). A
// repository whose row has no departed entries costs no forge call. Only the entries of the list are settled; the
// repository pass still owns the members it remembers. The result is written back with the row's version, and a row
// that changed meanwhile is skipped, since the repository pass that changed it owns the list. One repository's
// failure never stops the others. It returns an error only when the store cannot be read.
func (v *Verifier) SettleDeparted(ctx context.Context) error {
	halted, _, err := v.stateNow(ctx)
	if err != nil {
		return err
	}
	if halted {
		return nil
	}
	var errs []error
	for _, name := range v.d.Repos.Repositories() {
		if ctx.Err() != nil {
			break
		}
		if rerr := v.settleDepartedOf(ctx, forge.RepoID(name)); rerr != nil {
			errs = append(errs, rerr)
		}
	}
	return errors.Join(errs...)
}

// settleDepartedOf settles the departed list of one repository. It returns an error only for a store read failure.
func (v *Verifier) settleDepartedOf(ctx context.Context, repo forge.RepoID) error {
	var rs repoState
	var row store.Row
	if err := v.d.Store.Tx(ctx, func(ctx context.Context, tx store.Txn) error {
		var gerr error
		rs, row, gerr = getRepoState(ctx, tx, repo)
		return gerr
	}); err != nil {
		return fmt.Errorf("read the repository row of %s: %w", repo, err)
	}
	if row.Version == 0 || len(rs.Departed) == 0 {
		return nil
	}
	groups, err := v.d.Forge.MergeGroups(ctx, repo)
	if err != nil {
		v.d.Logger.WarnContext(ctx, "verify_departed_groups_not_read", "repo", string(repo), "error_type", fmt.Sprintf("%T", err))
		return nil
	}
	live := memberCandidates(groups)
	tries := map[string]int{}
	var shas []string
	for _, d := range rs.Departed {
		tries[d.SHA] = d.Tries
		if d.SHA != "" && !live[d.SHA] && !slices.Contains(shas, d.SHA) {
			shas = append(shas, d.SHA)
		}
	}
	kept := v.settleCandidates(ctx, repo, &rs, shas, tries, live)
	next := rs
	next.Departed = kept
	werr := v.d.Store.Tx(ctx, func(ctx context.Context, tx store.Txn) error {
		cur, curRow, gerr := getRepoState(ctx, tx, repo)
		if gerr != nil {
			return gerr
		}
		if curRow.Version != row.Version {
			return nil // a repository pass wrote the row meanwhile and owns the list
		}
		cur.Departed = next.Departed
		return putRepoState(ctx, tx, repo, &cur, curRow)
	})
	switch {
	case werr == nil, errors.Is(werr, store.ErrConflict), errors.Is(werr, store.ErrRetry):
	default:
		v.d.Logger.WarnContext(ctx, "verify_departed_not_recorded", "repo", string(repo), "error_type", fmt.Sprintf("%T", werr))
	}
	return nil
}
