// Copyright 2026 The Lightsout Authors
// SPDX-License-Identifier: Apache-2.0

package verify

import (
	"context"
	"errors"
	"fmt"
	"slices"
	"strconv"
	"sync"
	"time"

	"github.com/elliott-davis/lightsout/internal/audit"
	"github.com/elliott-davis/lightsout/internal/forge"
	"github.com/elliott-davis/lightsout/internal/loop"
	"github.com/elliott-davis/lightsout/internal/store"
)

// Task is [Verifier.RevokeHalted] as a periodic task for the loop's [loop.Deps].Tasks, every RevokeEvery.
func (v *Verifier) Task() loop.Task {
	return loop.Task{Name: "verify-revoke-halted", Every: v.cfg.RevokeEvery, Run: v.RevokeHalted}
}

// haltedReason is the reason a halt revokes with.
const haltedReason = "halted"

const (
	// revokeGrace is how long after a halt (or after a sweep that wrote) every tick sweeps. It must exceed the loop's
	// handler budget (LeaseTTL - Reserve, 48s) plus the 30s client timeout, because that bounds a publish already in
	// flight when the halt came; every success write re-reads the halt state just before writing, so a success that
	// lands later than this is not possible.
	revokeGrace = 2 * time.Minute
	// revokeSettledEvery is how often a settled halt is swept again, and the cap of the error backoff.
	revokeSettledEvery = time.Minute
	// revokeMaxWait is the longest a rate limit is waited out.
	revokeMaxWait = time.Hour
)

// revokePace is the state that paces [Verifier.RevokeHalted] across ticks, keyed on the halt revision.
type revokePace struct {
	mu sync.Mutex
	// rev is the halt revision the pacing belongs to.
	rev string
	// haltedSince starts the grace window; lastSweep is the end of the sweep that settled the halt.
	haltedSince, lastSweep time.Time
	// nextAllowed is the earliest time of the next forge call after an error or a rate limit.
	nextAllowed time.Time
	// settled says a clean sweep after the grace window found nothing to write.
	settled bool
	// backoff is the current wait after a forge error, 0 after a clean sweep.
	backoff time.Duration
}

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
//
// The cadence is paced by the halt revision so a long halt does not spend the installation's rate limit. For
// revokeGrace after the halt, and after any sweep that wrote, every tick sweeps. After that a sweep that finds nothing
// to do settles the halt, and a settled halt is swept again only every revokeSettledEvery. A new halt revision starts
// over at once. A rate limit aborts the sweep and waits out the forge's retry-after; another forge error backs off
// exponentially up to revokeSettledEvery.
func (v *Verifier) RevokeHalted(ctx context.Context) error {
	halted, rev, err := v.stateNow(ctx)
	if err != nil {
		return err
	}
	p := &v.revokePace
	now := v.d.Clock()
	p.mu.Lock()
	if !halted || rev != p.rev {
		p.rev, p.haltedSince, p.lastSweep, p.nextAllowed = rev, now, time.Time{}, time.Time{}
		p.settled, p.backoff = false, 0
	}
	if !halted || now.Before(p.nextAllowed) || (p.settled && now.Sub(p.lastSweep) < revokeSettledEvery) {
		p.mu.Unlock()
		return nil
	}
	p.mu.Unlock()

	var wrote bool
	var firstErr error
	for _, id := range v.d.Repos.Repositories() {
		w, rerr := v.revokeRepo(ctx, forge.RepoID(id))
		wrote = wrote || w
		if rerr != nil && firstErr == nil {
			firstErr = rerr
		}
		if errors.Is(rerr, forge.ErrRateLimited) {
			firstErr = rerr
			break
		}
	}

	end := v.d.Clock()
	p.mu.Lock()
	defer p.mu.Unlock()
	if p.rev != rev {
		return firstErr // the state moved on under this sweep; the next tick paces the new revision
	}
	if wrote {
		p.haltedSince, p.settled = end, false
	}
	switch {
	case errors.Is(firstErr, forge.ErrRateLimited):
		wait := v.cfg.RevokeEvery
		var rl *forge.RateLimitError
		if errors.As(firstErr, &rl) {
			wait = rl.RetryAfter
		}
		p.nextAllowed = end.Add(min(max(wait, v.cfg.RevokeEvery), revokeMaxWait))
	case firstErr != nil:
		if p.backoff == 0 {
			p.backoff = v.cfg.RevokeEvery
		} else {
			p.backoff = min(p.backoff*2, revokeSettledEvery)
		}
		p.nextAllowed = end.Add(p.backoff)
	default:
		p.backoff, p.nextAllowed = 0, time.Time{}
		if !wrote && end.Sub(p.haltedSince) >= revokeGrace {
			p.settled, p.lastSweep = true, end
		}
	}
	return firstErr
}

// revokeRepo sweeps one repository and reports whether it wrote a check run or changed a row.
func (v *Verifier) revokeRepo(ctx context.Context, repo forge.RepoID) (bool, error) {
	var rs repoState
	err := v.d.Store.Tx(ctx, func(ctx context.Context, tx store.Txn) error {
		var gerr error
		rs, _, gerr = getRepoState(ctx, tx, repo)
		return gerr
	})
	if err != nil {
		return false, fmt.Errorf("read the verify repo row of %s: %w", repo, err)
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
		if errors.Is(lerr, forge.ErrRateLimited) {
			return false, fmt.Errorf("list merge groups: %w", lerr)
		}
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
	var wrote bool
	for _, pr := range slices.Compact(prs) {
		w, merr := v.revokeMember(ctx, repo, pr)
		wrote = wrote || w
		if merr != nil && errors.Is(merr, forge.ErrRateLimited) {
			return wrote, merr
		}
		if merr != nil && firstErr == nil {
			firstErr = merr
		}
	}
	return wrote, firstErr
}

func (v *Verifier) revokeMember(ctx context.Context, repo forge.RepoID, pr int) (bool, error) {
	var st prState
	var row store.Row
	err := v.d.Store.Tx(ctx, func(ctx context.Context, tx store.Txn) error {
		var gerr error
		st, row, gerr = getPR(ctx, tx, repo, pr)
		return gerr
	})
	if err != nil {
		return false, fmt.Errorf("read the verify row of pull request %d: %w", pr, err)
	}
	if st.Merged != nil || row.Version == 0 {
		return false, nil
	}
	var wrote bool
	var revoke []string
	for i := range st.Candidates {
		cs := &st.Candidates[i]
		if cs.State != stateIntent && cs.State != statePublished && cs.State != stateRevoked {
			continue
		}
		runs, lerr := v.d.Forge.ListCheckRuns(ctx, repo, cs.SHA)
		if lerr != nil {
			return wrote, fmt.Errorf("list check runs of %s: %w", cs.SHA, lerr)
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
			return wrote, werr
		}
		wrote = true
		revoke = append(revoke, cs.SHA)
	}
	if len(revoke) == 0 {
		return wrote, nil
	}
	changed, rerr := v.recordRevoked(ctx, repo, pr, revoke)
	return wrote || changed, rerr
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

// recordRevoked marks the candidates revoked and reports whether it changed the row. It is a store transaction and is
// not fenced: it only tightens.
func (v *Verifier) recordRevoked(ctx context.Context, repo forge.RepoID, pr int, shas []string) (bool, error) {
	changed := false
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
			cs.NonswitchRecord = ""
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
		changed = true
		return nil
	})
	if err != nil {
		return false, fmt.Errorf("record the revocation of pull request %d: %w", pr, err)
	}
	return changed, nil
}
