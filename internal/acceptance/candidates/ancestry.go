// Copyright 2026 The Lightsout Authors
// SPDX-License-Identifier: Apache-2.0

package candidates

import (
	"context"
	"errors"
	"fmt"

	"github.com/elliott-davis/lightsout/internal/forge"
)

// Commits lists the commits reachable from head and not from base. forge.DiffReader is one.
type Commits interface {
	Commits(ctx context.Context, repo forge.RepoID, base, head string) ([]forge.Commit, error)
}

// Ancestry answers whether one commit contains another.
type Ancestry struct{ Forge Commits }

// Contains reports whether descendant contains ancestor: they are the same commit, or ancestor is reachable from
// descendant. It asks for the commits reachable from ancestor and not from descendant: an empty, complete answer proves
// containment. A non-empty answer, or commits with no common ancestor ([forge.ErrNotFound]), prove there is none. An
// incomplete answer proves nothing, whatever its cause (a count mismatch, a malformed ID or a cycle), so it is false:
// the picker never relies on containment it cannot show. Any other error is returned.
func (a Ancestry) Contains(ctx context.Context, repo forge.RepoID, ancestor, descendant string) (bool, error) {
	if ancestor == descendant {
		return true, nil
	}
	cs, err := a.Forge.Commits(ctx, repo, descendant, ancestor)
	switch {
	case errors.Is(err, forge.ErrNotFound), errors.Is(err, forge.ErrIncomplete):
		return false, nil
	case err != nil:
		return false, fmt.Errorf("list commits for ancestry: %w", err)
	}
	return len(cs) == 0, nil
}
