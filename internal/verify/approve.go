// Copyright 2026 The Lightsout Authors
// SPDX-License-Identifier: Apache-2.0

package verify

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"fmt"
	"slices"

	"github.com/elliott-davis/lightsout/internal/authz"
	"github.com/elliott-davis/lightsout/internal/codeowners"
	"github.com/elliott-davis/lightsout/internal/forge"
	"github.com/elliott-davis/lightsout/internal/loop"
	"github.com/elliott-davis/lightsout/internal/store"
)

// Verbs returns the change verbs the orchestrator registers with the router: the lights-on approval (CON-8) and the
// path-exception approval (CON-7). A verb only keeps checked evidence; nothing is granted or consumed until the intent
// (SEC-10).
func (v *Verifier) Verbs() []loop.ChangeVerb {
	return []loop.ChangeVerb{
		{Name: VerbApproveLightsOn, Operation: authz.OpApproveLightsOn, Handler: approvalHandler{v: v, op: authz.OpApproveLightsOn}},
		{Name: VerbApprovePathException, Operation: authz.OpApprovePathException, Handler: approvalHandler{v: v, op: authz.OpApprovePathException}},
	}
}

type approvalHandler struct {
	v  *Verifier
	op authz.Operation
}

// areaKey is the digest of the paths an approval is for.
func areaKey(paths []string) string {
	h := sha256.New()
	for _, p := range paths {
		fmt.Fprintf(h, "%d:%s", len(p), p)
	}
	return hex.EncodeToString(h.Sum(nil))
}

// currentVerdict plans a member of an active merge group fresh and returns its row state, its collected inputs and its
// verdict. A pull request that is not an open member of an active group is refused ([loop.ErrRefused]).
func (v *Verifier) currentVerdict(ctx context.Context, repo forge.RepoID, pr *forge.PullRequest, issue *forge.Issue) (prState, *collected, Verdict, error) {
	var st prState
	var rs repoState
	err := v.d.Store.Tx(ctx, func(ctx context.Context, tx store.Txn) error {
		var gerr error
		if st, _, gerr = getPR(ctx, tx, repo, pr.Number); gerr != nil {
			return gerr
		}
		rs, _, gerr = getRepoState(ctx, tx, repo)
		return gerr
	})
	if err != nil {
		return prState{}, nil, Verdict{}, fmt.Errorf("read the verify rows: %w", err)
	}
	groups, err := v.d.Forge.MergeGroups(ctx, repo)
	if err != nil {
		return prState{}, nil, Verdict{}, fmt.Errorf("list merge groups: %w", err)
	}
	g, idx, ok := findMember(groups, pr.Number)
	if !ok || pr.State != forge.PROpen || issue.NodeID == "" {
		return prState{}, nil, Verdict{}, fmt.Errorf("%w: the pull request is not a member of an active merge group", loop.ErrRefused)
	}
	m := v.newMember(repo, pr, issue, &rs, &g, idx, st, v.d.Clock().UTC())
	c, verdict, err := v.collect(ctx, m)
	if err != nil {
		return prState{}, nil, Verdict{}, err
	}
	return st, c, verdict, nil
}

// RequiredApprovals returns the approval targets the pull request's verdict needs now, from a fresh collection. It is
// the target an owner's command names the revision of. A pull request that is not an open member of an active merge
// group has none ([loop.ErrRefused]).
func (v *Verifier) RequiredApprovals(ctx context.Context, repo forge.RepoID, number int) ([]authz.Target, error) {
	pr, err := v.d.Forge.GetPullRequest(ctx, repo, number)
	if err != nil {
		return nil, fmt.Errorf("get pull request %d: %w", number, err)
	}
	issue, err := v.d.Forge.GetIssue(ctx, repo, number)
	if err != nil {
		return nil, fmt.Errorf("get issue of pull request %d: %w", number, err)
	}
	_, _, verdict, err := v.currentVerdict(ctx, repo, &pr, &issue)
	if err != nil {
		return nil, err
	}
	return verdict.RequiredApprovals, nil
}

// HandleChangeCommand keeps an owner's approval comment as pending evidence. It plans fresh, finds the target of its
// operation the command's revision names, checks the decision against it (which audits a denial), and in the loop's
// transaction records the comment within the caps. It never grants and never consumes. A command with no target of its
// operation is refused without audit; a revision that matches none is denied as stale against the first target of the
// operation, audited.
func (h approvalHandler) HandleChangeCommand(ctx context.Context, cmd loop.ChangeCommand) (func(ctx context.Context, tx store.Txn) error, error) {
	v := h.v
	if cmd.Command.Verb != string(h.op) {
		return nil, fmt.Errorf("%w: unexpected verb", loop.ErrRefused)
	}
	repo := cmd.PR.Repo
	pr, err := v.d.Forge.GetPullRequest(ctx, repo, cmd.PR.Number)
	if err != nil {
		return nil, fmt.Errorf("get pull request %d: %w", cmd.PR.Number, err)
	}
	st, c, verdict, err := v.currentVerdict(ctx, repo, &pr, &cmd.PR)
	if err != nil {
		return nil, err
	}
	var ofOp []authz.Target
	for i := range verdict.RequiredApprovals {
		if verdict.RequiredApprovals[i].Operation == h.op {
			ofOp = append(ofOp, verdict.RequiredApprovals[i])
		}
	}
	if len(ofOp) == 0 {
		return nil, fmt.Errorf("%w: no approval of this kind is required", loop.ErrRefused)
	}
	target := v.approvalTarget(ctx, c, &st, h.op, ofOp, cmd)
	az, err := v.authorizer(c)
	if err != nil {
		return nil, err
	}
	entry := pendingApproval{
		Comment: cmd.Comment.ID, Op: string(h.op), Revision: cmd.Command.Revision,
		Principal: cmd.Decision.Principal.Forge + ":" + cmd.Decision.Principal.ID, Area: areaKey(target.Paths),
	}
	return func(ctx context.Context, tx store.Txn) error {
		if err := az.Check(ctx, cmd.Decision, target); err != nil {
			return fmt.Errorf("check approval: %w", err)
		}
		if err := loop.WantReread(ctx, tx, PRSubject(v.cfg.Forge, repo, pr.Number)); err != nil {
			return fmt.Errorf("wake the pull request: %w", err)
		}
		cur, curRow, gerr := getPR(ctx, tx, repo, pr.Number)
		if gerr != nil {
			return gerr
		}
		// What the target was computed against must still be what the row holds. A look that rewrote the row for
		// another reason (the version moved) does not matter: the approval is merged into the row as it is now.
		if cur.Generation != st.Generation || cur.ContentVersion != st.ContentVersion || cur.Head != st.Head {
			return fmt.Errorf("%w: the verify row moved since it was read", store.ErrConflict)
		}
		if cur.Node == "" {
			cur.PR, cur.Node, cur.Head = pr.Number, cmd.PR.NodeID, pr.HeadSHA
		}
		// The target the approval was checked against is for the generation of this content version. When the row
		// has not seen that version yet, the row learns it here: otherwise an edit and a restore before the next
		// look would land on the same generation the row still holds, and the approval would be fresh again (SEC-10).
		if c.generation != st.Generation && cur.ContentVersion == st.ContentVersion {
			cur.Generation, cur.ContentVersion = c.generation, cmd.PR.ContentVersion
		}
		if !cur.addPending(entry) {
			return fmt.Errorf("%w: too many pending approvals for the area", loop.ErrRefused)
		}
		return putPR(ctx, tx, repo, &cur, curRow)
	}, nil
}

// roleOf is the role an operation's approval needs, as the authorization policy table says.
func roleOf(op authz.Operation) authz.Role {
	if op == authz.OpApprovePathException {
		return authz.RolePathOwner
	}
	return authz.RoleCodeOwner
}

// approvalTarget picks the target an approval comment is checked against. A comment names an operation and a
// revision, and with several owner areas under one revision it names no area, so the area is the first one the
// principal holds the role for and has no pending approval of yet: an owner of two areas approves them by commenting
// twice, and one decision ID never stands for two targets (CON-8, SEC-10). The role is probed with HasRole, which
// audits nothing. When no area qualifies, or the revision matches no target, the first target is checked, so a denial is
// audited once.
func (v *Verifier) approvalTarget(ctx context.Context, c *collected, st *prState, op authz.Operation, ofOp []authz.Target, cmd loop.ChangeCommand) authz.Target {
	// An unknown revision is checked against the first target, so it is denied as stale and audited.
	var named []authz.Target
	for i := range ofOp {
		if ofOp[i].Revision == cmd.Command.Revision {
			named = append(named, ofOp[i])
		}
	}
	if len(named) == 0 {
		return ofOp[0]
	}
	// A comment that is routed again keeps the area it was recorded for: the area search below skips an area its
	// principal already approved, and a redelivery would otherwise move to the next one (CON-8, SEC-10).
	if i := slices.IndexFunc(st.Pending, func(p pendingApproval) bool { return p.Comment == cmd.Comment.ID }); i >= 0 {
		p := st.Pending[i]
		for j := range named {
			if p.Op == string(op) && p.Revision == named[j].Revision && p.Area == areaKey(named[j].Paths) {
				return named[j]
			}
		}
	}
	who := cmd.Decision.Principal.Forge + ":" + cmd.Decision.Principal.ID
	roles := codeowners.NewRoleSource(c.active.Owners, v.d.Identities)
	for i := range named {
		t := &named[i]
		have := slices.ContainsFunc(st.Pending, func(p pendingApproval) bool {
			return p.Principal == who && p.Op == string(op) && p.Revision == t.Revision && p.Area == areaKey(t.Paths)
		})
		if have {
			continue
		}
		if ok, err := roles.HasRole(ctx, cmd.Decision.Principal, roleOf(op), *t); err == nil && ok {
			return *t
		}
	}
	return named[0]
}
