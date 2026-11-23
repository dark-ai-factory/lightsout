// Copyright 2026 The Lightsout Authors
// SPDX-License-Identifier: Apache-2.0

package activation

import (
	"context"
	"errors"
	"fmt"
	"slices"

	"github.com/elliott-davis/lightsout/internal/authz"
	"github.com/elliott-davis/lightsout/internal/codeowners"
	"github.com/elliott-davis/lightsout/internal/forge"
	"github.com/elliott-davis/lightsout/internal/loop"
	"github.com/elliott-davis/lightsout/internal/store"
)

// HandleChangeCommand is the intake of an owner's approval comment (CON-2). It plans fresh, then returns the
// function the loop runs in its transaction: it checks the decision against the named area under the trusted
// CODEOWNERS and, on a pass, keeps the comment as pending evidence. Nothing is consumed and no grant is written
// here, because authorization happens at execution time, in [Activator.Approve] (SEC-10).
//
// A command on a plan that is blocked, or on a pull request that is no longer the one the comment was routed for, is
// refused through an audited denial (see [Activator.refusal]) and not silently, so probing a blocked proposal leaves
// a record. The router logs the refusal; this function only returns it.
func (a *Activator) HandleChangeCommand(ctx context.Context, cmd loop.ChangeCommand) (func(ctx context.Context, tx store.Txn) error, error) {
	if cmd.Command.Verb != VerbName {
		return nil, fmt.Errorf("%w: unexpected verb", loop.ErrRefused)
	}
	// Cheap gates first: the commenter must be a user holding write access on the repository, and the comment must be
	// unedited. Anyone else would make the factory read and plan a proposal before any authorization, so they are
	// refused here, audited, with no forge read of the proposal (SEC-10 holds at execution: this only saves work).
	if ok, gerr := a.mayCommand(ctx, cmd); gerr != nil {
		return nil, gerr
	} else if !ok {
		return a.refusal(cmd), nil
	}
	plan, err := a.Prepare(ctx, cmd.PR.Repo, cmd.PR.Number)
	if err != nil {
		var be *BlockedError
		if errors.As(err, &be) {
			return a.refusal(cmd), nil
		}
		return nil, err
	}
	if plan.nodeID != cmd.PR.NodeID {
		return a.refusal(cmd), nil
	}
	az, err := a.authorizer(plan)
	if err != nil {
		return nil, err
	}
	// An unknown revision is checked against the first area, so it is denied (stale) and audited.
	area, ok := plan.areaByRevision(cmd.Command.Revision)
	if !ok {
		area = plan.areas[0]
	}
	target := a.target(plan, area)
	entry := pendingState{
		Comment: cmd.Comment.ID, Area: area.Key, Principal: cmd.Decision.Principal.Forge + ":" + cmd.Decision.Principal.ID,
	}
	return func(ctx context.Context, tx store.Txn) error {
		if err := az.Check(ctx, cmd.Decision, target); err != nil {
			return fmt.Errorf("check approval: %w", err)
		}
		if err := a.checkActive(ctx, tx, plan); err != nil {
			return err
		}
		return a.recordPending(ctx, tx, cmd, plan, entry)
	}, nil
}

// mayCommand is the pre-authorization screen of a command: the principal is a user (not a bot or an app), the
// comment is the original one, and the forge says the principal holds at least write access on the repository. A
// lookup that fails for a reason a retry may clear is an error, not a no.
func (a *Activator) mayCommand(ctx context.Context, cmd loop.ChangeCommand) (bool, error) {
	d := cmd.Decision
	if d.Principal.Kind != authz.PrincipalUser || d.Integrity != authz.IntegrityOriginal {
		return false, nil
	}
	perm, err := a.d.Identities.RepoPermission(ctx, cmd.PR.Repo, d.Principal.ID)
	switch {
	case errors.Is(err, forge.ErrNotFound):
		return false, nil
	case err != nil:
		return false, fmt.Errorf("read repo permission: %w", err)
	}
	return perm.AtLeast(forge.PermWrite), nil
}

// refusal is the transaction of a command that cannot be planned. It checks the decision against the change subject
// with an empty target (no revision, no area), which authz denies and audits on the denial chain whoever the
// commenter is, mirroring how the issue-verb path audits a command on a missing row. Its error is that denial, which
// the router maps to a refusal. A pass cannot happen, and is refused all the same.
func (a *Activator) refusal(cmd loop.ChangeCommand) func(ctx context.Context, tx store.Txn) error {
	return func(ctx context.Context, _ store.Txn) error {
		az, err := authz.New(a.cfg.Authz, codeowners.NewRoleSource(nil, a.d.Identities), a.d.Denials, a.d.Clock)
		if err != nil {
			return fmt.Errorf("build authorizer: %w", err)
		}
		t := authz.Target{
			Operation: authz.OpActivateContract, Scope: cmd.Decision.Location.Scope, Subject: cmd.Decision.Location.Subject,
		}
		if err = az.Check(ctx, cmd.Decision, t); err != nil {
			return fmt.Errorf("refused activation command: %w", err)
		}
		return fmt.Errorf("%w: activation command without a plan", loop.ErrRefused)
	}
}

// recordPending appends a checked approval to the change row, creating the row, or resetting it when it holds
// another plan. A proposal that is not collecting is reset only when it is approved and the pull request head has
// moved away from the head the approval named. It never resets from a plan computed against an older row than the one it finds: the plan then
// reflects a state that has moved, and the work is redone ([store.ErrConflict]).
func (a *Activator) recordPending(ctx context.Context, tx store.Txn, cmd loop.ChangeCommand, plan *Plan, entry pendingState) error {
	row, err := tx.Get(ctx, store.KindChange, plan.nodeID)
	var (
		ps         proposalState
		version    store.Version
		expectRev  string
		approvedAt string
	)
	switch {
	case errors.Is(err, store.ErrNotFound):
		if plan.stored != nil {
			return fmt.Errorf("%w: the change row vanished", store.ErrConflict)
		}
		ps = a.newProposal(plan, nil)
	case err != nil:
		return fmt.Errorf("get change row: %w", err)
	default:
		cur, ok := decodeProposal(row)
		if !ok {
			return fmt.Errorf("%w: product change", loop.ErrRefused)
		}
		if slices.Contains(cur.Used, entry.Comment) {
			// Consumed by a committed approval: it decided nothing new, so no action and no audit record. Adding it
			// to pending would only make a later Approve replay a consumed decision.
			return nil
		}
		if !cur.mayStartOver(plan.head) {
			// An approved proposal whose merge intent still names the pull request head is in the merge queue:
			// resetting it would erase the approval the head merges under, and nothing would then activate.
			// Refused as audited, like a command on a blocked plan.
			return a.refusal(cmd)(ctx, tx)
		}
		version, expectRev, approvedAt = row.Version, row.CurrentRevision, row.ApprovedRevision
		switch {
		case row.CurrentRevision == plan.digest:
			ps = cur
		case plan.stored != nil && row.Version == plan.storedVersion:
			// Approvals bound to another plan are stale: start over, keeping what was consumed.
			ps, approvedAt = a.newProposal(plan, cur.Used), ""
		default:
			return fmt.Errorf("%w: the change row moved since the plan was read", store.ErrConflict)
		}
	}
	if ps.State != stateCollecting {
		return fmt.Errorf("%w: proposal is %s", loop.ErrRefused, ps.State)
	}
	// A principal keeps one entry per area (a newer comment supersedes its older one), and each area holds at most
	// maxPendingPerArea entries, so one owner cannot fill the list and a full area refuses only itself.
	i := slices.IndexFunc(ps.Pending, func(p pendingState) bool {
		return p.Comment == entry.Comment || (p.Principal == entry.Principal && p.Area == entry.Area)
	})
	switch {
	case i >= 0:
		ps.Pending[i] = entry
	case countArea(ps.Pending, entry.Area) >= maxPendingPerArea:
		return fmt.Errorf("%w: too many pending approvals for the area", loop.ErrRefused)
	default:
		ps.Pending = append(ps.Pending, entry)
	}
	payload, err := encode(ps)
	if err != nil {
		return err
	}
	_, err = tx.Put(ctx, store.Row{
		Kind: store.KindChange, ID: plan.nodeID, Repo: string(plan.repo), CurrentRevision: plan.digest,
		ApprovedRevision: approvedAt, SchemaVersion: payloadVersion, Payload: payload,
	}, version, expectRev)
	if err != nil {
		return fmt.Errorf("put change row: %w", err)
	}
	return nil
}

// mayStartOver reports whether a command may reset the proposal to a new plan: it is collecting, or it is approved
// for a head the pull request no longer has.
func (ps proposalState) mayStartOver(head string) bool {
	switch ps.State {
	case stateCollecting:
		return true
	case stateApproved:
		return ps.MergeIntent != nil && ps.MergeIntent.Head != head
	}
	return false
}

func countArea(pending []pendingState, area string) int {
	n := 0
	for _, p := range pending {
		if p.Area == area {
			n++
		}
	}
	return n
}

func (a *Activator) newProposal(plan *Plan, used []string) proposalState {
	areas := make([]areaState, len(plan.areas))
	for i, ar := range plan.areas {
		areas[i] = areaState{Key: ar.Key, Paths: append([]string(nil), ar.Paths...), Revision: ar.Revision}
	}
	return proposalState{
		Type: changeType, PR: plan.pr, Head: plan.head, Plan: plan.digest, Areas: areas, Pending: []pendingState{},
		Used: append([]string{}, used...), State: stateCollecting,
	}
}

// checkActive confirms in the transaction that the active policy is still the one the plan was computed under: no
// row at generation 0, or the same revision and generation after that. Otherwise the plan is stale and the work is
// redone ([store.ErrConflict]).
func (a *Activator) checkActive(ctx context.Context, tx store.Txn, plan *Plan) error {
	row, err := tx.Get(ctx, store.KindRepo, string(plan.repo))
	switch {
	case errors.Is(err, store.ErrNotFound):
		if plan.active != nil {
			return fmt.Errorf("%w: active policy row vanished", store.ErrConflict)
		}
		return nil
	case err != nil:
		return fmt.Errorf("get repo row: %w", err)
	case plan.active == nil || row.CurrentRevision != plan.base:
		return fmt.Errorf("%w: active policy moved", store.ErrConflict)
	}
	cur, err := decodePolicy(row)
	if err != nil {
		return err
	}
	if cur.Generation != plan.generation {
		return fmt.Errorf("%w: active generation moved", store.ErrConflict)
	}
	return nil
}
