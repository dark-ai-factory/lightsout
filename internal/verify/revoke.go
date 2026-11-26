// Copyright 2026 The Lightsout Authors
// SPDX-License-Identifier: Apache-2.0

package verify

import (
	"context"
	"fmt"
	"slices"
	"strconv"

	"github.com/elliott-davis/lightsout/internal/audit"
	"github.com/elliott-davis/lightsout/internal/forge"
	"github.com/elliott-davis/lightsout/internal/store"
)

// haltedReason is the reason a halt revokes with.
const haltedReason = "halted"

// RevokeHalted is the task that tightens the verdicts while the installation is halted (SEC-6). It is a task, not a
// halt.Fencer, and it is the exception to "no forge write outside the halt barrier": a revocation only ever makes a
// pass fail, so it is allowed while halted, and the loop's fence does not defer it.
//
// It does nothing unless the halt state reads halted. For every pull request of an active merge group that has an intent
// or a published pass and has not merged, it makes sure the factory's latest verify check run on the candidate is a
// failure that says "halted", writing one when it is not, and records the candidate revoked in a store transaction. It
// also re-revokes a candidate whose success landed after the halt (an intent that was being published when the halt
// came), so the next tick undoes it. It never writes a success and never calls Enqueue or Dequeue: dequeuing would
// reorder the queue and a resume would have to rebuild it. A pass that is revoked and not yet merged cannot merge,
// because the required check fails on its candidate; the residual window is a merge the forge performs between the halt
// and the next tick, and a resume re-queues factory pull requests.
func (v *Verifier) RevokeHalted(ctx context.Context) error {
	halted, err := v.haltedNow(ctx)
	if err != nil {
		return err
	}
	if !halted {
		return nil
	}
	var firstErr error
	for _, id := range v.d.Repos.Repositories() {
		if err = v.revokeRepo(ctx, forge.RepoID(id)); err != nil && firstErr == nil {
			firstErr = err
		}
	}
	return firstErr
}

func (v *Verifier) revokeRepo(ctx context.Context, repo forge.RepoID) error {
	var rs repoState
	err := v.d.Store.Tx(ctx, func(ctx context.Context, tx store.Txn) error {
		var gerr error
		rs, _, gerr = getRepoState(ctx, tx, repo)
		return gerr
	})
	if err != nil {
		return fmt.Errorf("read the verify repo row of %s: %w", repo, err)
	}
	// The members of the groups the repository row remembers and of the live groups: a group the repository pass has
	// not seen yet can hold a pass too. A forge read is allowed while halted.
	var prs []int
	for _, g := range rs.Groups {
		for _, m := range g.Members {
			prs = append(prs, m.PR)
		}
	}
	var firstErr error
	live, lerr := v.d.Forge.MergeGroups(ctx, repo)
	if lerr != nil {
		firstErr = fmt.Errorf("list merge groups: %w", lerr)
	}
	for i := range live {
		if live[i].State != forge.GroupActive {
			continue
		}
		for _, m := range live[i].Members {
			prs = append(prs, m.PR)
		}
	}
	slices.Sort(prs)
	for _, pr := range slices.Compact(prs) {
		if err = v.revokeMember(ctx, repo, pr); err != nil && firstErr == nil {
			firstErr = err
		}
	}
	return firstErr
}

func (v *Verifier) revokeMember(ctx context.Context, repo forge.RepoID, pr int) error {
	var st prState
	var row store.Row
	err := v.d.Store.Tx(ctx, func(ctx context.Context, tx store.Txn) error {
		var gerr error
		st, row, gerr = getPR(ctx, tx, repo, pr)
		return gerr
	})
	if err != nil {
		return fmt.Errorf("read the verify row of pull request %d: %w", pr, err)
	}
	if st.Merged != nil || row.Version == 0 {
		return nil
	}
	var revoke []string
	for i := range st.Candidates {
		cs := &st.Candidates[i]
		if cs.State != stateIntent && cs.State != statePublished && cs.State != stateRevoked {
			continue
		}
		runs, lerr := v.d.Forge.ListCheckRuns(ctx, repo, cs.SHA)
		if lerr != nil {
			return fmt.Errorf("list check runs of %s: %w", cs.SHA, lerr)
		}
		latest := v.latestFactoryRun(runs)
		switch {
		case cs.State == stateRevoked && (latest == nil || latest.Conclusion != forge.ConclusionSuccess):
			continue // a revoked pass is a failure already; only a success that landed later is undone again
		case latest != nil && latest.Conclusion == forge.ConclusionFailure && latest.Output.Summary == RevokedOutput(haltedReason).Summary:
			revoke = append(revoke, cs.SHA) // already a halted failure: record only
			continue
		}
		if _, werr := v.writeCheck(ctx, repo, cs.SHA, forge.CheckCompleted, forge.ConclusionFailure, RevokedOutput(haltedReason)); werr != nil {
			return werr
		}
		revoke = append(revoke, cs.SHA)
	}
	if len(revoke) == 0 {
		return nil
	}
	return v.recordRevoked(ctx, repo, pr, revoke)
}

// latestFactoryRun is the factory's newest verify check run in runs, or nil.
func (v *Verifier) latestFactoryRun(runs []forge.CheckRun) *forge.CheckRun {
	var latest *forge.CheckRun
	for i := range runs {
		r := &runs[i]
		if r.Name == CheckName && r.ProducerAppID == v.cfg.FactoryAppID && (latest == nil || newer(r, latest)) {
			latest = r
		}
	}
	return latest
}

// recordRevoked marks the candidates revoked. It is a store transaction and is not fenced: it only tightens.
func (v *Verifier) recordRevoked(ctx context.Context, repo forge.RepoID, pr int, shas []string) error {
	err := v.d.Store.Tx(ctx, func(ctx context.Context, tx store.Txn) error {
		st, row, gerr := getPR(ctx, tx, repo, pr)
		if gerr != nil {
			return gerr
		}
		// The row is written first and the audit records appended after it, as every other transaction does.
		var recs []audit.Record
		for _, sha := range shas {
			cs := st.candidate(sha)
			if cs == nil || cs.State == stateRevoked {
				continue
			}
			cs.State = stateRevoked
			recs = append(recs, v.transition(v.changeSubject(repo, st.Node), targetRevoked, haltedReason, map[string]string{
				"pr": strconv.Itoa(pr), attrCandidate: sha,
			}))
		}
		if len(recs) == 0 {
			return nil
		}
		if perr := putPR(ctx, tx, repo, &st, row); perr != nil {
			return perr
		}
		for i := range recs {
			if _, aerr := tx.Append(ctx, recs[i]); aerr != nil {
				return fmt.Errorf("append revoked record: %w", aerr)
			}
		}
		return nil
	})
	if err != nil {
		return fmt.Errorf("record the revocation of pull request %d: %w", pr, err)
	}
	return nil
}
