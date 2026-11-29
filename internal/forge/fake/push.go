// Copyright 2026 The Lightsout Authors
// SPDX-License-Identifier: Apache-2.0

package fake

import (
	"context"
	"fmt"
	"slices"
	"strings"

	"github.com/elliott-davis/lightsout/internal/forge"
	"github.com/elliott-davis/lightsout/internal/forge/gittree"
	"github.com/elliott-davis/lightsout/internal/forge/pushrule"
)

// assignment is a change issued to one coder, on top of one trusted base.
type assignment struct {
	owner forge.Actor
	base  string
}

// AssignChange models the control plane issuing a change to one coder identity (SEC-3): only owner may push to
// refs/heads/factory/<changeID> of repo. baseSHA is the trusted base the control plane chose, the head of the base
// branch, and must be an existing commit of repo (ErrInvalid otherwise). Every push must descend from it, and the
// push policy is evaluated over everything that differs from it. Assigning an already assigned change moves it to
// the new owner and base. The factory identity itself cannot be assigned a change: the merger is never a coder
// (SEC-2).
func (f *Forge) AssignChange(ctx context.Context, repo forge.RepoID, changeID string, owner forge.Actor, baseSHA string) error {
	release, err := f.acquire(ctx)
	if err != nil {
		return err
	}
	defer release()
	r, err := f.repo(repo)
	if err != nil {
		return err
	}
	if owner.Forge == f.factory.Forge && owner.ID == f.factory.ID {
		return fmt.Errorf("the factory identity merges and cannot be a coder: %w", forge.ErrForbidden)
	}
	if !pushrule.ValidChangeID(changeID) {
		return fmt.Errorf("change ID %q: %w", changeID, forge.ErrInvalid)
	}
	if _, ok := r.commits[baseSHA]; !ok {
		return fmt.Errorf("trusted base %q is not a commit of %s: %w", baseSHA, repo, forge.ErrInvalid)
	}
	r.assigned[changeID] = assignment{owner: owner, base: baseSHA}
	return nil
}

// Pusher is bound at construction to one principal, one repo and one ref (SEC-2, SEC-3). It cannot merge or
// enqueue, because it has no such methods.
type Pusher struct {
	f         *Forge
	principal forge.Actor
	repo      forge.RepoID
	changeID  string
	policy    forge.PushPolicy
}

// canPush checks the principal against the live actor record and the change's assignment, matching on both the
// forge and the ID. Callers hold the lock.
func (f *Forge) canPush(r *repoRec, principal forge.Actor, change string) error {
	as, ok := r.assigned[change]
	if owner := as.owner; !ok || owner.Forge != principal.Forge || owner.ID != principal.ID {
		return fmt.Errorf("change %q is not assigned to %s/%s: %w", change, principal.Forge, principal.ID, forge.ErrForbidden)
	}
	a, ok := f.actors[principal.ID]
	if !ok || a.Forge != principal.Forge || a.revoked || a.reviewer {
		return fmt.Errorf("principal %s/%s may not push: %w", principal.Forge, principal.ID, forge.ErrForbidden)
	}
	return nil
}

// Pusher binds a pusher. The ref must be refs/heads/factory/<change-id>, that change must be assigned (see
// [Forge.AssignChange]) to this principal, and the principal must be a live, non-reviewer account of this forge.
// Each is ErrForbidden, and each is checked again at every Push. The policy bounds what the branch may differ in
// from the trusted base: a path under .github/workflows/ needs policy.Workflows, and a path policy.Deny reports is
// never changed. policy.Deny is required, and a nil one is ErrInvalid.
func (f *Forge) Pusher(ctx context.Context, principal forge.Actor, repo forge.RepoID, ref string, policy forge.PushPolicy) (*Pusher, error) {
	release, err := f.acquire(ctx)
	if err != nil {
		return nil, err
	}
	defer release()
	if policy.Deny == nil {
		return nil, fmt.Errorf("a push policy needs a Deny function: %w", forge.ErrInvalid)
	}
	id, ok := strings.CutPrefix(ref, pushrule.FactoryRefPrefix)
	if !ok || !pushrule.ValidChangeID(id) {
		return nil, fmt.Errorf("ref %q is not %s<change-id>: %w", ref, pushrule.FactoryRefPrefix, forge.ErrForbidden)
	}
	r, err := f.repo(repo)
	if err != nil {
		return nil, err
	}
	if err := f.canPush(r, principal, id); err != nil {
		return nil, err
	}
	return &Pusher{f: f, principal: principal, repo: repo, changeID: id, policy: policy}, nil
}

// pushPlan is what Push works out under the lock.
type pushPlan struct {
	parent  *commit
	entries []gittree.Entry
	paths   []string // every path that differs between the trusted base and the new tree
}

// plan validates a push and applies it to a new tree without writing anything. Callers hold the lock.
func (p *Pusher) plan(r *repoRec, expectedParentSHA string, change forge.Change) (*pushPlan, error) {
	if err := p.f.canPush(r, p.principal, p.changeID); err != nil {
		return nil, err
	}
	ref := pushrule.FactoryRefPrefix + p.changeID
	if ref == r.defaultRef || r.protected[ref] {
		return nil, fmt.Errorf("ref %q is protected: %w", ref, forge.ErrForbidden)
	}
	if head, exists := r.refs[ref]; exists && head != expectedParentSHA {
		return nil, fmt.Errorf("ref %q is at %s, not %s: %w", ref, head, expectedParentSHA, forge.ErrConflict)
	}
	parent, ok := r.commits[expectedParentSHA]
	if !ok {
		return nil, fmt.Errorf("parent %s: %w", expectedParentSHA, forge.ErrNotFound)
	}
	base := r.assigned[p.changeID].base
	if _, exists := r.refs[ref]; !exists && expectedParentSHA != base {
		return nil, fmt.Errorf("a new factory ref must start at the trusted base %s, not %s: %w", base, expectedParentSHA, forge.ErrForbidden)
	}
	if !r.ancestors(expectedParentSHA)[base] {
		return nil, fmt.Errorf("parent %s does not descend from the trusted base %s: %w", expectedParentSHA, base, forge.ErrForbidden)
	}
	entries, err := pushrule.Apply(parent.entries, change)
	if err != nil {
		return nil, err
	}
	if err := checkEntries(entries); err != nil {
		return nil, fmt.Errorf("push: %w", err)
	}
	// SEC-3: a symlink or gitlink the parent carries beyond the trusted base is refused like the GitHub pusher does.
	// SEC-3: the fake compares bytes, never a SHA a caller put on an entry, so both lists lose their SHAs here.
	baseBytes, nextBytes := byContent(r.commits[base].entries), byContent(entries)
	if err := pushrule.CheckModes(baseBytes, nextBytes); err != nil {
		return nil, err
	}
	return &pushPlan{parent: parent, entries: entries, paths: pushrule.Diff(baseBytes, nextBytes)}, nil
}

// byContent returns a copy of es with the SHA cleared on every entry but a gitlink, whose SHA is its content. The
// fake holds the bytes, so a caller-supplied SHA must not decide whether two files are the same.
func byContent(es []gittree.Entry) []gittree.Entry {
	out := slices.Clone(es)
	for i := range out {
		if out[i].Mode != gittree.ModeGitlink {
			out[i].SHA = ""
		}
	}
	return out
}

// Push implements [forge.BranchPusher]. It is a compare-and-swap on the parent: when the ref exists its head
// must be expectedParentSHA, and when it does not the parent must be the change's trusted base itself (SEC-2, SEC-3).
// Either way the parent must descend from the change's trusted base, and the policy is evaluated over every path that differs between
// that base and the new tree, so a parent that already carries a forbidden change is refused whatever the push
// lists. The change is applied to the parent's tree as a new commit authored by the principal, and pull requests on
// the branch follow it. Deny runs outside the lock, so the parent is checked again before the write.
func (p *Pusher) Push(ctx context.Context, expectedParentSHA string, change forge.Change) (string, error) {
	release, err := p.f.acquire(ctx)
	if err != nil {
		return "", err
	}
	r, err := p.f.repo(p.repo)
	if err != nil {
		release()
		return "", err
	}
	plan, err := p.plan(r, expectedParentSHA, change)
	release()
	if err != nil {
		return "", err
	}
	for _, path := range plan.paths {
		if perr := pushrule.CheckPath(path, p.policy); perr != nil {
			return "", perr
		}
	}
	release, err = p.f.acquire(ctx)
	if err != nil {
		return "", err
	}
	defer release()
	r, err = p.f.repo(p.repo)
	if err != nil {
		return "", err
	}
	// Everything may have changed while the policy ran: plan again, and require the same outcome.
	again, err := p.plan(r, expectedParentSHA, change)
	if err != nil {
		return "", err
	}
	if !slices.Equal(again.paths, plan.paths) {
		return "", fmt.Errorf("the trusted base changed during the push: %w", forge.ErrConflict)
	}
	sha := p.f.addCommit(r, []string{again.parent.sha}, change.Message, p.f.sig(p.f.actors[p.principal.ID].Actor), again.entries)
	p.f.moveRef(r, pushrule.FactoryRefPrefix+p.changeID, sha)
	return sha, nil
}
