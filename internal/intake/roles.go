// Copyright 2026 The Lightsout Authors
// SPDX-License-Identifier: Apache-2.0

package intake

import (
	"context"
	"errors"
	"fmt"

	"github.com/elliott-davis/lightsout/internal/audit"
	"github.com/elliott-davis/lightsout/internal/authz"
	"github.com/elliott-davis/lightsout/internal/forge"
)

// permissionReader is the live permission lookup.
type permissionReader interface {
	RepoPermission(ctx context.Context, repo forge.RepoID, actorID string) (forge.Permission, error)
}

// binding is the principal an issue row is bound to.
type binding struct{ Forge, ID string }

// ideatorRoles is the [authz.RoleSource] for one execution. The ideator role is held by exactly one principal, the
// one the row is bound to (INT-1), and only while the forge says that principal still has repository access.
// Everything is checked now: nothing is cached from the proposal or from an earlier check (SEC-10).
type ideatorRoles struct {
	subject audit.Subject
	bound   *binding
	perms   permissionReader
	min     forge.Permission
}

// HasRole implements [authz.RoleSource]. A principal that is not the bound user, a lookup that says no access, an
// unknown permission and a missing account all give false. Any other error is returned, so the caller retries.
func (r ideatorRoles) HasRole(ctx context.Context, p authz.Principal, role authz.Role, t authz.Target) (bool, error) {
	if role != authz.RoleIdeator || p.Kind != authz.PrincipalUser || r.bound == nil || r.perms == nil {
		return false, nil
	}
	if t.Scope.Kind != authz.ScopeRepo || t.Subject != r.subject || t.Scope.ID != r.subject.Repo {
		return false, nil
	}
	if p.Forge != r.bound.Forge || p.ID != r.bound.ID {
		return false, nil
	}
	perm, err := r.perms.RepoPermission(ctx, forge.RepoID(t.Scope.ID), p.ID)
	switch {
	case errors.Is(err, forge.ErrNotFound):
		return false, nil
	case err != nil:
		return false, fmt.Errorf("read repo permission: %w", err)
	}
	return perm.AtLeast(r.min), nil
}
