// Copyright 2026 The Lightsout Authors
// SPDX-License-Identifier: Apache-2.0

package activation

import (
	"context"
	"errors"
	"fmt"

	"github.com/elliott-davis/lightsout/internal/codeowners"
	"github.com/elliott-davis/lightsout/internal/contract"
	"github.com/elliott-davis/lightsout/internal/forge"
	"github.com/elliott-davis/lightsout/internal/store"
)

// ErrNoActivePolicy means the repository has no active policy yet (generation 0). A caller blocks every product
// change: no contract covers any path (CON-1).
var ErrNoActivePolicy = errors.New("activation: no active policy")

// Active is the trusted policy of a repository at its active revision. Its fields map one to one onto the
// change-shape gates' trusted input (internal/shape): Policy and Owners are read at Revision, never from a change.
type Active struct {
	// Revision is the active revision, the commit the policy and CODEOWNERS were read at.
	Revision   string
	Generation int
	Policy     *contract.Policy
	// Owners is the CODEOWNERS at Revision. It is nil if and only if OwnersErr is set.
	Owners *codeowners.File
	// OwnersErr says the trusted CODEOWNERS could not be trusted: it does not parse, cannot be read as it stands, or is
	// not the file the activation recorded. The policy is still returned, so a caller can report the failure under its
	// own gate. It is a *[BlockedError] for a policy outcome.
	OwnersErr error
}

// ActivePolicy is the trusted policy of a repository at its active revision, without CODEOWNERS.
type ActivePolicy struct {
	// Revision is the active revision, the commit the policy was read at.
	Revision   string
	Generation int
	Policy     *contract.Policy
}

// ActivePolicy reads the repository's active policy fresh from the forge exactly as [Activator.Active] does (the
// contract set at the active revision, which must be exactly the set the activation recorded, compiled under the
// install baseline), but never loads or checks CODEOWNERS. Intake uses it to ask whether the contracts cover the
// paths an idea would change, which needs no owner (INT-8). Its errors are those of Active.
func (a *Activator) ActivePolicy(ctx context.Context, repo forge.RepoID) (*ActivePolicy, error) {
	_, _, out, err := a.activePolicy(ctx, repo)
	return out, err
}

// IsProposal reports whether the change node of a pull request holds a protected contract proposal of this repository:
// a change row this package wrote when it recorded the first approval of a proposal. A pull request with no such row
// is not known to be a proposal, which is why the verify orchestrator, which skips proposals (CON-6), never relies on
// this alone: the proposal's protected paths fail its own shape and policy checks.
func (a *Activator) IsProposal(ctx context.Context, repo forge.RepoID, prNode string) (bool, error) {
	var is bool
	err := a.d.State.Tx(ctx, func(ctx context.Context, tx store.Txn) error {
		is = false
		row, err := tx.Get(ctx, store.KindChange, prNode)
		if errors.Is(err, store.ErrNotFound) {
			return nil
		}
		if err != nil {
			return fmt.Errorf("get change row: %w", err)
		}
		_, ok := decodeProposal(row)
		is = ok && row.Repo == string(repo)
		return nil
	})
	if err != nil {
		return false, fmt.Errorf("read proposal state: %w", err)
	}
	return is, nil
}

// FenceGenerationTx returns the repository's active policy generation as the activation recorded it, read in tx, or 0
// when there is no activation (as [ErrNoActivePolicy] says), and fences the read: it rewrites the repository row
// unchanged with a compare-and-swap on the version it read, exactly as an activation's own write is made (observe.go).
// Two transactions that rewrite the row can not both commit, so a transaction that holds this fence either commits
// before an activation does (which then finds the row moved and retries) or fails with [store.ErrConflict], and the
// generation it returned is the active one at its commit. A plain read does not give that on PostgreSQL (READ
// COMMITTED). No row writes nothing and returns 0.
//
// The cost is contention: every transaction that calls it takes the repository's row for writing, so two of them on
// one repository commit one after the other, and an activation waits for (or loses to) any that is open. Call it only
// where the generation decides something, as the command of a proposal that is still current. It reads the store row
// only, never the forge, so a policy that is blocked at the active revision still has its generation here: a caller
// that must treat that as no policy compares it with what [Activator.ActivePolicy] said. tx must be a transaction of
// the store the activation state lives in.
func (a *Activator) FenceGenerationTx(ctx context.Context, tx store.Txn, repo forge.RepoID) (int, error) {
	row, err := tx.Get(ctx, store.KindRepo, string(repo))
	if errors.Is(err, store.ErrNotFound) {
		return 0, nil
	}
	if err != nil {
		return 0, fmt.Errorf("get repo row: %w", err)
	}
	ps, err := decodePolicy(row)
	if err != nil {
		return 0, err
	}
	if _, err = tx.Put(ctx, row, row.Version, row.CurrentRevision); err != nil {
		return 0, fmt.Errorf("fence repo row: %w", err)
	}
	return ps.Generation, nil
}

// activePolicy is the policy read shared by [Activator.Active] and [Activator.ActivePolicy]. It also returns the
// forge reader and the recorded policy state, so Active can go on to read CODEOWNERS at the same revision.
func (a *Activator) activePolicy(ctx context.Context, repo forge.RepoID) (Forge, *policyState, *ActivePolicy, error) {
	var row *store.Row
	err := a.d.State.Tx(ctx, func(ctx context.Context, tx store.Txn) error {
		row = nil // a retried transaction starts over
		r, gerr := tx.Get(ctx, store.KindRepo, string(repo))
		switch {
		case errors.Is(gerr, store.ErrNotFound):
			return nil
		case gerr != nil:
			return fmt.Errorf("get repo row: %w", gerr)
		}
		row = &r
		return nil
	})
	if err != nil {
		return nil, nil, nil, fmt.Errorf("read active policy: %w", err)
	}
	if row == nil {
		return nil, nil, nil, ErrNoActivePolicy
	}
	ps, err := decodePolicy(*row)
	if err != nil {
		return nil, nil, nil, err
	}
	rd := newReader(a.d.Forge)
	base := row.CurrentRevision
	_, pol, err := a.trustedPolicy(ctx, rd, repo, base, &ps)
	if err != nil {
		return nil, nil, nil, err
	}
	return rd, &ps, &ActivePolicy{Revision: base, Generation: ps.Generation, Policy: pol}, nil
}

// Active reads the repository's active policy fresh from the forge: the contract set at the active revision, which
// must be exactly the set the activation recorded, compiled under the install baseline, and the CODEOWNERS at the same
// revision. Nothing is cached across calls (SEC-10).
//
// No active policy is [ErrNoActivePolicy]. A contract set that does not load, is not the recorded one or does not
// compile is a *[BlockedError]. A failed CODEOWNERS load or digest check that a retry cannot clear goes into
// [Active].OwnersErr and the policy is still returned. A transient failure is a plain error.
func (a *Activator) Active(ctx context.Context, repo forge.RepoID) (*Active, error) {
	rd, ps, ap, err := a.activePolicy(ctx, repo)
	if err != nil {
		return nil, err
	}
	base := ap.Revision
	out := &Active{Revision: base, Generation: ap.Generation, Policy: ap.Policy}
	owners, err := a.trustedOwners(ctx, rd, repo, base, ps)
	var be *BlockedError
	switch {
	case errors.As(err, &be):
		out.OwnersErr = err
	case err != nil:
		return nil, err
	default:
		out.Owners = owners
	}
	return out, nil
}
