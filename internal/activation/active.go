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

// Active reads the repository's active policy fresh from the forge: the contract set at the active revision, which
// must be exactly the set the activation recorded, compiled under the install baseline, and the CODEOWNERS at the same
// revision. Nothing is cached across calls (SEC-10).
//
// No active policy is [ErrNoActivePolicy]. A contract set that does not load, is not the recorded one or does not
// compile is a *[BlockedError]. A failed CODEOWNERS load or digest check that a retry cannot clear goes into
// [Active].OwnersErr and the policy is still returned. A transient failure is a plain error.
func (a *Activator) Active(ctx context.Context, repo forge.RepoID) (*Active, error) {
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
		return nil, fmt.Errorf("read active policy: %w", err)
	}
	if row == nil {
		return nil, ErrNoActivePolicy
	}
	ps, err := decodePolicy(*row)
	if err != nil {
		return nil, err
	}
	rd := newReader(a.d.Forge)
	base := row.CurrentRevision
	_, pol, err := a.trustedPolicy(ctx, rd, repo, base, &ps)
	if err != nil {
		return nil, err
	}
	out := &Active{Revision: base, Generation: ps.Generation, Policy: pol}
	owners, err := a.trustedOwners(ctx, rd, repo, base, &ps)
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
