// Copyright 2026 The Lightsout Authors
// SPDX-License-Identifier: Apache-2.0

package loop

import (
	"context"
	"errors"
	"maps"
	"slices"
)

// Scope says whether an installation and repository belong to this install. It has the same contract as the
// ingest handler's scope: an empty repository ID means installation-only and must never match a repository-level
// entry, and an error fails closed. Scope comes only from the install config, never from a payload (SEC-10).
type Scope interface {
	Allowed(ctx context.Context, forge, installationID, repositoryID string) (bool, error)
}

// StaticScope is a [Scope] over fixed sets of installation and repository IDs, for one forge. A repository is
// allowed only under an allowed installation, and an empty repository ID is answered from the installation set
// alone: it never matches a repository entry.
type StaticScope struct {
	forge         string
	installations map[string]bool
	repositories  map[string]bool
}

// NewStaticScope returns a scope for forge. Empty IDs are rejected, so "" can never be an entry.
func NewStaticScope(forge string, installations, repositories []string) (*StaticScope, error) {
	if forge == "" || slices.Contains(installations, "") || slices.Contains(repositories, "") {
		return nil, errors.New("loop: scope needs a forge and non-empty IDs")
	}
	s := &StaticScope{forge: forge, installations: map[string]bool{}, repositories: map[string]bool{}}
	for _, i := range installations {
		s.installations[i] = true
	}
	for _, r := range repositories {
		s.repositories[r] = true
	}
	return s, nil
}

// Allowed implements [Scope].
func (s *StaticScope) Allowed(_ context.Context, forge, installationID, repositoryID string) (bool, error) {
	if forge != s.forge || !s.installations[installationID] {
		return false, nil
	}
	if repositoryID == "" {
		return true, nil // installation-only
	}
	return s.repositories[repositoryID], nil
}

// Repositories returns the in-scope repository IDs, sorted.
func (s *StaticScope) Repositories() []string { return slices.Sorted(maps.Keys(s.repositories)) }
