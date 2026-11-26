// Copyright 2026 The Lightsout Authors
// SPDX-License-Identifier: Apache-2.0

package codeowners

import (
	"context"
	"errors"
	"fmt"
	"slices"
	"strings"

	"github.com/elliott-davis/lightsout/internal/forge"
	"github.com/elliott-davis/lightsout/internal/pathglob"
)

// MentionableOwners returns the owners of the paths that are safe to @-mention in a notification (COST-1): the union
// of [File.Owners] over the distinct paths, deduplicated and sorted by their CODEOWNERS spelling. An invalid path is
// an error, and so are more than [MaxPaths] distinct paths (wrapping [forge.ErrTooLarge]).
//
// It answers who may be told, not who may approve, so it never grants anything. A team survives only if it would pass
// the rules of an ownership check without the membership test: its org is the repository's owner (ASCII
// case-insensitive), GetTeam finds it and it is visible, and it holds at least write access on the repository. More
// than [MaxTeamLookups] distinct teams is an error. A user survives if its login is a valid GitHub login. The forge
// has no by-login permission lookup, so a user's write access is NOT checked: a CODEOWNERS user without access to
// the repository is still mentioned, which is the same as GitHub's own CODEOWNERS notification. Email owners are
// dropped. Any lookup error is returned. A nil file has no owners.
func (r *RoleSource) MentionableOwners(ctx context.Context, paths []string) ([]Owner, error) {
	distinct, err := distinctPaths(paths)
	if err != nil {
		return nil, fmt.Errorf("mentionable owners: %w", err)
	}
	if r.file == nil || r.file.repo == "" {
		return nil, nil
	}
	budget := maxWork
	charge := func(steps int) error {
		if budget -= steps; budget < 0 {
			return fmt.Errorf("more than %d units of pattern work: %w", maxWork, forge.ErrTooLarge)
		}
		return nil
	}
	c := &checker{ids: r.ids, repo: r.file.repo, members: map[string]bool{}}
	out := map[string]Owner{}
	for _, path := range distinct {
		if err := ctx.Err(); err != nil {
			return nil, fmt.Errorf("mentionable owners: %w", err)
		}
		rule, err := r.file.lookup(ctx, path, charge)
		if err != nil {
			return nil, fmt.Errorf("mentionable owners: %w", err)
		}
		for _, o := range rule.Owners {
			ok, err := c.mentionable(ctx, o)
			if err != nil {
				return nil, fmt.Errorf("mentionable owners: %w", err)
			}
			if ok {
				out[o.String()] = o
			}
		}
	}
	list := make([]Owner, 0, len(out))
	for _, o := range out {
		list = append(list, o)
	}
	slices.SortFunc(list, func(a, b Owner) int { return strings.Compare(a.String(), b.String()) })
	return list, nil
}

// distinctPaths validates paths and removes duplicates, at most [MaxPaths].
func distinctPaths(paths []string) ([]string, error) {
	distinct := make([]string, 0, min(len(paths), MaxPaths))
	seen := make(map[string]bool, cap(distinct))
	for _, path := range paths {
		if err := pathglob.ValidatePath(path); err != nil {
			return nil, escapedError{err}
		}
		if seen[path] {
			continue
		}
		if len(distinct) >= MaxPaths {
			return nil, fmt.Errorf("more than %d distinct paths: %w", MaxPaths, forge.ErrTooLarge)
		}
		seen[path] = true
		distinct = append(distinct, path)
	}
	return distinct, nil
}

// mentionable reports whether one owner may be mentioned. An email owner never is.
func (c *checker) mentionable(ctx context.Context, o Owner) (bool, error) {
	switch o.Kind {
	case OwnerUser:
		return validLogin(o.Login), nil
	case OwnerTeam:
		return c.teamMentionable(ctx, o)
	case OwnerInvalid, OwnerEmail:
	}
	return false, nil
}

// teamMentionable is teamOwns without the membership check. Its cache is c.members, which holds visibility and
// write access here.
func (c *checker) teamMentionable(ctx context.Context, o Owner) (bool, error) {
	owner, err := c.repoOwner(ctx)
	if err != nil || !equalFoldASCII(owner, o.Org) {
		return false, err
	}
	key := o.Org + "/" + o.Team
	if m, seen := c.members[key]; seen {
		return m, nil
	}
	if len(c.members) >= MaxTeamLookups {
		return false, fmt.Errorf("more than %d distinct team owners to check: %w", MaxTeamLookups, forge.ErrTooLarge)
	}
	team, err := c.ids.GetTeam(ctx, o.Org, o.Team)
	switch {
	case errors.Is(err, forge.ErrNotFound):
		c.members[key] = false
		return false, nil
	case err != nil:
		return false, fmt.Errorf("team %s: %w", key, err)
	case team.Privacy != forge.PrivacyVisible:
		c.members[key] = false
		return false, nil
	}
	perm, err := c.ids.TeamRepoPermission(ctx, c.repo, o.Org, o.Team)
	if err != nil {
		return false, fmt.Errorf("team %s permission: %w", key, err)
	}
	c.members[key] = perm.AtLeast(forge.PermWrite)
	return c.members[key], nil
}
