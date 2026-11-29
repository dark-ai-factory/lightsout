// Copyright 2026 The Lightsout Authors
// SPDX-License-Identifier: Apache-2.0

package github

import (
	"context"
	"fmt"
	"strconv"
	"strings"

	"github.com/elliott-davis/lightsout/internal/forge"
)

// GetActor implements [forge.IdentityReader]. Accounts are read by numeric ID, never by login, so a rename keeps
// the identity and a recycled login names a different one (SEC-10). A deleted or suspended account is ErrNotFound.
func (c *Client) GetActor(ctx context.Context, id string) (forge.Actor, error) {
	a, suspended, err := c.getActor(ctx, id)
	if err != nil {
		return forge.Actor{}, err
	}
	if suspended {
		return forge.Actor{}, fmt.Errorf("actor %s is suspended: %w", id, forge.ErrNotFound)
	}
	return a, nil
}

func (c *Client) getActor(ctx context.Context, id string) (forge.Actor, bool, error) {
	if !numeric.MatchString(id) {
		return forge.Actor{}, false, fmt.Errorf("actor %q: %w", id, forge.ErrNotFound)
	}
	var u userDTO
	if _, err := c.get(ctx, "get actor", mustEsc("user", id), nil, &u); err != nil {
		return forge.Actor{}, false, err
	}
	if strconv.FormatInt(u.ID, 10) != id {
		return forge.Actor{}, false, fmt.Errorf("github: get actor: answer for account %d, asked %s: %w", u.ID, id, forge.ErrIncomplete)
	}
	return u.actor(), u.SuspendedAt != nil, nil
}

// IsTeamMember implements [forge.IdentityReader]. Membership is decided by account ID: the team's member list (every
// page, bounded) is searched for the ID, so no login is ever used to ask about an account and a recycled or swapped
// login cannot answer for another. The list holds active members only, so a pending invitation is not a member
// (SEC-10). A deleted or suspended account is no member. A team too large for the page bound is ErrIncomplete, not
// false. An unknown team is no membership.
func (c *Client) IsTeamMember(ctx context.Context, org, team, actorID string) (bool, error) {
	_, suspended, err := c.getActor(ctx, actorID)
	switch {
	case isNotFound(err):
		return false, nil // a revoked or unknown account is no member
	case err != nil:
		return false, err
	case suspended:
		return false, nil
	}
	path, err := esc("orgs", org, "teams", team, "members")
	if err != nil {
		return false, err
	}
	members, err := listArray[userDTO](ctx, c, "list team members", path, nil)
	if isNotFound(err) {
		return false, nil
	}
	if err != nil {
		return false, err
	}
	for i := range members {
		if strconv.FormatInt(members[i].ID, 10) == actorID && members[i].SuspendedAt == nil {
			return true, nil
		}
	}
	return false, nil
}

type repoDTO struct {
	ID     int64  `json:"id"`
	NodeID string `json:"node_id"`
	Name   string `json:"name"`
	Owner  struct {
		Login string `json:"login"`
	} `json:"owner"`
	DefaultBranch string `json:"default_branch"`
}

// GetRepo implements [forge.PermissionReader].
func (c *Client) GetRepo(ctx context.Context, repo forge.RepoID) (forge.Repo, error) {
	rp, err := repoPath(repo)
	if err != nil {
		return forge.Repo{}, err
	}
	var r repoDTO
	if _, err := c.get(ctx, "get repo", rp, nil, &r); err != nil {
		return forge.Repo{}, err
	}
	if strconv.FormatInt(r.ID, 10) != string(repo) || r.Name == "" || r.Owner.Login == "" {
		return forge.Repo{}, fmt.Errorf("github: get repo %s: malformed answer: %w", repo, forge.ErrIncomplete)
	}
	return forge.Repo{ID: repo, Name: r.Name, Owner: r.Owner.Login, DefaultBranch: r.DefaultBranch}, nil
}

type permissionDTO struct {
	Permission string `json:"permission"`
	User       struct {
		ID          int64            `json:"id"`
		Permissions *permissionFlags `json:"permissions"`
	} `json:"user"`
}

// permissionFlags is the permissions object GitHub reports for an account or a team on a repository.
type permissionFlags struct {
	Admin    bool `json:"admin"`
	Maintain bool `json:"maintain"`
	Push     bool `json:"push"`
	Triage   bool `json:"triage"`
	Pull     bool `json:"pull"`
}

// level is the highest permission the flags grant. All false is none.
func (p permissionFlags) level() forge.Permission {
	switch {
	case p.Admin:
		return forge.PermAdmin
	case p.Maintain:
		return forge.PermMaintain
	case p.Push:
		return forge.PermWrite
	case p.Triage:
		return forge.PermTriage
	case p.Pull:
		return forge.PermRead
	}
	return forge.PermNone
}

// RepoPermission implements [forge.PermissionReader]: live, from the permission flags GitHub reports (which keep
// maintain and triage apart, unlike the legacy single word), for the account named by ID. A deleted account is
// ErrNotFound, which the contract allows in place of PermNone.
func (c *Client) RepoPermission(ctx context.Context, repo forge.RepoID, actorID string) (forge.Permission, error) {
	if _, err := c.GetRepo(ctx, repo); err != nil {
		return forge.PermUnknown, err
	}
	actor, suspended, err := c.getActor(ctx, actorID)
	if err != nil {
		return forge.PermUnknown, err
	}
	if suspended {
		return forge.PermNone, nil
	}
	path, err := esc("repositories", string(repo), "collaborators", actor.Login, "permission")
	if err != nil {
		return forge.PermUnknown, err
	}
	var p permissionDTO
	if _, err := c.get(ctx, "get repo permission", path, nil, &p); err != nil {
		return forge.PermUnknown, err
	}
	if strconv.FormatInt(p.User.ID, 10) != actorID {
		return forge.PermUnknown, fmt.Errorf("github: repo permission: answer for account %d, asked %s: %w", p.User.ID, actorID, forge.ErrIncomplete)
	}
	if p.User.Permissions != nil {
		return p.User.Permissions.level(), nil
	}
	switch p.Permission {
	case "admin":
		return forge.PermAdmin, nil
	case "write":
		return forge.PermWrite, nil
	case levelRead:
		return forge.PermRead, nil
	case "none":
		return forge.PermNone, nil
	}
	return forge.PermUnknown, nil
}

type teamDTO struct {
	Slug         string `json:"slug"`
	Privacy      string `json:"privacy"`
	Organization struct {
		Login string `json:"login"`
	} `json:"organization"`
}

// GetTeam implements [forge.PermissionReader]. GitHub's "closed" privacy (every org member can see it) is
// PrivacyVisible. Any other value is PrivacyUnknown, which fails closed.
func (c *Client) GetTeam(ctx context.Context, org, team string) (forge.Team, error) {
	path, err := esc("orgs", org, "teams", team)
	if err != nil {
		return forge.Team{}, err
	}
	var t teamDTO
	if _, err := c.get(ctx, "get team", path, nil, &t); err != nil {
		return forge.Team{}, err
	}
	privacy := forge.PrivacyUnknown
	switch t.Privacy {
	case stateClosed:
		privacy = forge.PrivacyVisible
	case "secret":
		privacy = forge.PrivacySecret
	}
	return forge.Team{Org: strings.ToLower(t.Organization.Login), Slug: strings.ToLower(t.Slug), Privacy: privacy}, nil
}

type teamRepoDTO struct {
	ID          int64            `json:"id"`
	Permissions *permissionFlags `json:"permissions"`
}

// TeamRepoPermission implements [forge.PermissionReader]. The route names the repository by owner and name, so
// they come from [Client.GetRepo] first. A 404 on the team's route, with the repository known, means the team has
// no access (or no such team exists, which GitHub does not distinguish): PermNone.
func (c *Client) TeamRepoPermission(ctx context.Context, repo forge.RepoID, org, team string) (forge.Permission, error) {
	r, err := c.GetRepo(ctx, repo)
	if err != nil {
		return forge.PermUnknown, err
	}
	path, err := esc("orgs", org, "teams", team, "repos", r.Owner, r.Name)
	if err != nil {
		return forge.PermUnknown, err
	}
	var t teamRepoDTO
	_, err = c.get(ctx, "get team repo permission", path, nil, &t, accept("application/vnd.github.v3.repository+json"))
	switch {
	case isNotFound(err):
		return forge.PermNone, nil
	case err != nil:
		return forge.PermUnknown, err
	}
	if strconv.FormatInt(t.ID, 10) != string(repo) || t.Permissions == nil {
		return forge.PermUnknown, nil // unmapped: fails closed
	}
	return t.Permissions.level(), nil
}
