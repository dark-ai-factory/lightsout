// Copyright 2026 The Lightsout Authors
// SPDX-License-Identifier: Apache-2.0

package verify

import (
	"context"
	"errors"
	"fmt"
	"slices"

	"github.com/elliott-davis/lightsout/internal/audit"
	"github.com/elliott-davis/lightsout/internal/authz"
	"github.com/elliott-davis/lightsout/internal/codeowners"
	"github.com/elliott-davis/lightsout/internal/forge"
	"github.com/elliott-davis/lightsout/internal/loop"
)

// writeCheck creates one check run of the factory on sha. It never writes a success, a neutral or a skipped conclusion:
// the only success is [Verifier.publishSuccess].
func (v *Verifier) writeCheck(ctx context.Context, repo forge.RepoID, sha string, status forge.CheckStatus, conclusion forge.CheckConclusion, out forge.CheckOutput) (forge.CheckRun, error) {
	if conclusion != forge.ConclusionNone && conclusion != forge.ConclusionFailure {
		return forge.CheckRun{}, fmt.Errorf("verify: refusing to write a %s check", conclusion)
	}
	run, err := v.d.Forge.CreateCheckRun(ctx, repo, forge.CheckRunInput{HeadSHA: sha, Name: CheckName, Status: status, Conclusion: conclusion, Output: out})
	if err != nil {
		return forge.CheckRun{}, fmt.Errorf("create check run on %s: %w", sha, err)
	}
	return run, nil
}

// publishSuccess is the one place the factory writes a success (PIP-2, SEC-2). The callers are the publish of a
// verified pass for a merge group candidate and the admission of a pull request head.
func (v *Verifier) publishSuccess(ctx context.Context, repo forge.RepoID, sha string, out forge.CheckOutput) (forge.CheckRun, error) {
	run, err := v.d.Forge.CreateCheckRun(ctx, repo, forge.CheckRunInput{
		HeadSHA: sha, Name: CheckName, Status: forge.CheckCompleted, Conclusion: forge.ConclusionSuccess, Output: out,
	})
	if err != nil {
		return forge.CheckRun{}, fmt.Errorf("create the success check run on %s: %w", sha, err)
	}
	return run, nil
}

// cancelRun completes an in-progress run of the factory's own verify check as cancelled, in place, with out. It is the
// only caller of UpdateCheckRun in this package, and cancelled is used only here: a neutral or skipped conclusion is
// never written, because GitHub counts neutral as passing. writeCheck stays None or Failure and publishSuccess stays
// the only success writer. A run of another App, one with another name and one already completed are refused
// without a request (SEC-2, SEC-11): only the factory's own unfinished verdict is ever changed.
func (v *Verifier) cancelRun(ctx context.Context, repo forge.RepoID, run forge.CheckRun, out forge.CheckOutput) error {
	switch {
	case run.ProducerAppID != v.cfg.FactoryAppID:
		return errors.New("verify: refusing to cancel a check run of another app")
	case run.Name != CheckName:
		return errors.New("verify: refusing to cancel a check run that is not the verify check")
	case run.Status == forge.CheckCompleted:
		return errors.New("verify: refusing to cancel a check run that is completed")
	}
	if _, err := v.d.Forge.UpdateCheckRun(ctx, repo, run.ID, forge.CheckCompleted, forge.ConclusionCancelled, &out); err != nil {
		return fmt.Errorf("cancel check run %s: %w", run.ID, err)
	}
	return nil
}

// Approval verbs.
const (
	VerbApproveLightsOn      = "approve-lights-on"
	VerbApprovePathException = "approve-path-exception"
)

// authorizer builds the per-execution authorizer, over the trusted CODEOWNERS of this execution (CON-2, SEC-10).
func (v *Verifier) authorizer(c *collected) (*authz.Authorizer, error) {
	az, err := authz.New(v.cfg.Authz, codeowners.NewRoleSource(c.active.Owners, v.d.Identities), v.d.Denials, v.d.Clock)
	if err != nil {
		return nil, fmt.Errorf("build the authorizer: %w", err)
	}
	return az, nil
}

// decisionOf re-reads an approval comment and rebuilds its decision exactly as the router does: from what the forge says
// now, with the place taken from the comment itself, so a comment copied to another pull request or repository is
// wrong-place. The entry is only a pointer: the comment must still be the one named, in this repository and on this pull
// request, and its body must still parse, with the grammar the router uses, to the entry's verb and revision. A comment
// that is gone, moved or edited to say something else is not evidence (present is false). Like activation's re-read, it
// never trusts what the entry says about the comment's content (SEC-10).
func (v *Verifier) decisionOf(ctx context.Context, repo forge.RepoID, pr int, p pendingApproval) (authz.Decision, bool, error) {
	c, err := v.d.Forge.GetComment(ctx, repo, p.Comment)
	if errors.Is(err, forge.ErrNotFound) {
		return authz.Decision{}, false, nil
	}
	if err != nil {
		return authz.Decision{}, false, fmt.Errorf("get comment %s: %w", p.Comment, err)
	}
	if c.ID != p.Comment || c.Repo != repo || c.Issue != pr {
		return authz.Decision{}, false, nil
	}
	cmd, code := v.grammar.Parse(c.Body)
	if code != "" || cmd.Verb != p.Op || cmd.Revision != p.Revision {
		return authz.Decision{}, false, nil
	}
	issue, err := v.d.Forge.GetIssue(ctx, c.Repo, c.Issue)
	if errors.Is(err, forge.ErrNotFound) {
		return authz.Decision{}, false, nil
	}
	if err != nil {
		return authz.Decision{}, false, fmt.Errorf("get the issue of comment %s: %w", p.Comment, err)
	}
	loc := authz.Location{
		Scope:   authz.Scope{Kind: authz.ScopeRepo, ID: string(c.Repo)},
		Subject: audit.Subject{Kind: audit.SubjectChange, Repo: string(c.Repo), ID: issue.NodeID},
	}
	return loop.CommentDecision(v.cfg.Forge, c, loc, authz.Operation(p.Op), cmd), true, nil
}

// targetFor finds the verdict's target an approval is for: by operation, revision and owner area.
func targetFor(targets []authz.Target, p pendingApproval) (authz.Target, bool) {
	for i := range targets {
		if approvalIsFor(p, &targets[i]) {
			return targets[i], true
		}
	}
	return authz.Target{}, false
}

// checkApprovals checks each approval against the verdict's current targets with the per-execution authorizer, as the
// intent and the publish do. It returns the approvals that hold and those that were denied or are gone. A denial is
// audited by Check; any other error is returned.
func (v *Verifier) checkApprovals(ctx context.Context, repo forge.RepoID, pr int, c *collected, targets []authz.Target, in []pendingApproval) (ok, dropped []pendingApproval, err error) {
	az, err := v.authorizer(c)
	if err != nil {
		return nil, nil, err
	}
	for _, p := range in {
		t, found := targetFor(targets, p)
		if !found {
			dropped = append(dropped, p)
			continue
		}
		d, present, derr := v.decisionOf(ctx, repo, pr, p)
		if derr != nil {
			return nil, nil, derr
		}
		if !present {
			dropped = append(dropped, p)
			continue
		}
		cerr := az.Check(ctx, d, t)
		var denied *authz.DeniedError
		switch {
		case cerr == nil:
			ok = append(ok, p)
		case errors.As(cerr, &denied) && !loop.TransientDenial(cerr):
			dropped = append(dropped, p)
		default:
			return nil, nil, fmt.Errorf("check approval %s: %w", p.Comment, cerr)
		}
	}
	return ok, dropped, nil
}

// errIncompleteApprovals says some target has no approval that holds.
var errIncompleteApprovals = errors.New("verify: an approval is missing")

// prepareIntent re-checks every pending approval against the verdict's targets and picks one decision per target. It
// returns errIncompleteApprovals when some target has no decision that holds: the verdict stays needs-authorization.
// Denied entries are dropped from the pending list.
func (v *Verifier) prepareIntent(ctx context.Context, repo forge.RepoID, c *collected, verdict *Verdict, st *prState) (*intentWork, error) {
	ok, dropped, err := v.checkApprovals(ctx, repo, st.PR, c, verdict.RequiredApprovals, st.Pending)
	if err != nil {
		return nil, err
	}
	st.Pending = slices.DeleteFunc(st.Pending, func(p pendingApproval) bool {
		return slices.ContainsFunc(dropped, func(d pendingApproval) bool { return d.Comment == p.Comment })
	})
	az, err := v.authorizer(c)
	if err != nil {
		return nil, err
	}
	chosen, err := chooseApprovals(verdict.RequiredApprovals, ok)
	if err != nil {
		return nil, err
	}
	iw := &intentWork{az: az}
	for i := range verdict.RequiredApprovals {
		d, present, derr := v.decisionOf(ctx, repo, st.PR, chosen[i])
		if derr != nil {
			return nil, derr
		}
		if !present {
			return nil, errIncompleteApprovals
		}
		iw.requests = append(iw.requests, authz.Request{Decision: d, Target: verdict.RequiredApprovals[i]})
		iw.used = append(iw.used, chosen[i])
	}
	return iw, nil
}

// chooseApprovals picks one approval per target, in the targets' order. A decision stands for one target only: an entry
// whose comment an earlier target took is skipped, and a target left with none is errIncompleteApprovals (CON-8, SEC-10).
func chooseApprovals(targets []authz.Target, ok []pendingApproval) ([]pendingApproval, error) {
	var chosen []pendingApproval
	for i := range targets {
		j := slices.IndexFunc(ok, func(p pendingApproval) bool {
			return approvalIsFor(p, &targets[i]) && !slices.ContainsFunc(chosen, func(u pendingApproval) bool { return u.Comment == p.Comment })
		})
		if j < 0 {
			return nil, errIncompleteApprovals
		}
		chosen = append(chosen, ok[j])
	}
	return chosen, nil
}
