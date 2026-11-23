// Copyright 2026 The Lightsout Authors
// SPDX-License-Identifier: Apache-2.0

package activation

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"errors"
	"fmt"
	"maps"
	"slices"
	"strconv"
	"strings"

	"github.com/elliott-davis/lightsout/internal/authz"
	"github.com/elliott-davis/lightsout/internal/forge"
	"github.com/elliott-davis/lightsout/internal/loop"
	"github.com/elliott-davis/lightsout/internal/store"
)

// Approve is the execution step. The merge path calls it right before it enqueues the proposal. It plans fresh,
// requires the head to be the candidate and the trusted policy's gates to have passed, re-reads every pending
// comment from the forge, and returns the function that authorizes one decision per area and writes the approved
// state in a single transaction (SEC-10: authorize at execution, nothing cached).
//
// An authz error from the returned function is returned unchanged: the caller must roll back.
func (a *Activator) Approve(ctx context.Context, repo forge.RepoID, pr int, candidateSHA string) (func(ctx context.Context, tx store.Txn) error, error) {
	plan, err := a.Prepare(ctx, repo, pr)
	if err != nil {
		return nil, err
	}
	if plan.head != candidateSHA {
		return nil, blocked(ReasonHeadMismatch)
	}
	ok, err := a.d.Gates.ProposalGates(ctx, plan.trusted, repo, pr, candidateSHA, plan.approvalPaths())
	switch {
	case err != nil:
		return nil, fmt.Errorf("gate evidence: %w", err)
	case !ok:
		return nil, blocked(ReasonGatesNotPassed)
	}
	if plan.stored != nil && plan.storedRev != plan.digest && plan.stored.State != stateCollecting &&
		!plan.stored.mayStartOver(plan.head) {
		// Approved for another plan while its merge intent still names this head: intake refuses to reset it, so
		// only a new commit (or abandoning the proposal, #30) can get it re-approved.
		return nil, blocked(ReasonStaleApproval)
	}
	if plan.stored == nil || plan.storedRev != plan.digest {
		return nil, blocked(ReasonIncompleteApprovals) // approvals bound to another plan are stale
	}
	if plan.stored.State != stateCollecting {
		return nil, blocked(ReasonNotCollecting)
	}
	az, err := a.authorizer(plan)
	if err != nil {
		return nil, err
	}
	chosen, err := a.collect(ctx, plan, az)
	if err != nil {
		return nil, err
	}
	reqs := make([]authz.Request, 0, len(plan.areas))
	used := make([]string, 0, len(plan.areas))
	for _, area := range plan.areas {
		c, ok := chosen[area.Key]
		if !ok {
			return nil, blocked(ReasonIncompleteApprovals)
		}
		reqs = append(reqs, authz.Request{Decision: c.d, Target: a.target(plan, area)})
		used = append(used, c.id)
	}
	if len(plan.stored.Used)+len(reqs) > maxUsed {
		return nil, blocked(ReasonApprovalLimit)
	}
	evidence := evidenceDigest(plan, reqs)
	pending := len(plan.stored.Pending)
	ev, attrs := a.evidence(plan)
	return func(ctx context.Context, tx store.Txn) error {
		if err := a.checkActive(ctx, tx, plan); err != nil {
			return err
		}
		row, err := tx.Get(ctx, store.KindChange, plan.nodeID)
		if err != nil {
			return fmt.Errorf("get change row: %w", err)
		}
		cur, ok := decodeProposal(row)
		switch {
		case !ok:
			return blocked(ReasonProductChange)
		case row.CurrentRevision != plan.digest:
			return fmt.Errorf("%w: the plan moved", store.ErrConflict)
		case cur.State != stateCollecting:
			return fmt.Errorf("%w: proposal is %s", store.ErrConflict, cur.State)
		}
		if len(cur.Used)+len(used) > maxUsed {
			return blocked(ReasonApprovalLimit)
		}
		grants, err := az.AuthorizeAll(ctx, tx, reqs)
		if err != nil {
			return err
		}
		cur.State = stateApproved
		cur.MergeIntent = &mergeIntent{
			Head: plan.head, Plan: plan.digest, Base: plan.base, Generation: plan.generation,
			TrustDigest: a.trustDigest, InstallRevision: a.cfg.InstallRevision,
		}
		cur.Used = append(cur.Used, used...)
		cur.Evidence = &ev
		payload, err := encode(cur)
		if err != nil {
			return err
		}
		row.ApprovedRevision, row.Payload = plan.digest, payload
		if _, err = tx.Put(ctx, row, row.Version, plan.digest); err != nil {
			return fmt.Errorf("put change row: %w", err)
		}
		rec := maps.Clone(attrs)
		rec["plan"], rec["evidence"] = plan.digest, evidence
		rec["head"], rec["base"] = plan.head, plan.base
		rec["generation"], rec["areas"] = strconv.Itoa(plan.generation), strconv.Itoa(len(plan.areas))
		rec["grants"], rec["pending"] = strconv.Itoa(len(grants)), strconv.Itoa(pending)
		_, err = tx.Append(ctx, a.transition(plan.subject(), stateApproved, rec))
		if err != nil {
			return fmt.Errorf("append approval record: %w", err)
		}
		return nil
	}, nil
}

// collect re-reads every pending comment by ID, parses it exactly as the router does and rebuilds its decision from
// what the forge says now. A deleted, edited, moved or no-longer-matching comment drops out, and so does a decision
// that fails the pre-execution checks now (a revoked owner, for example), which are audited. For each area the
// oldest remaining decision wins.
func (a *Activator) collect(ctx context.Context, plan *Plan, az *authz.Authorizer) (map[string]candidate, error) {
	best := map[string]candidate{}
	loc := a.location(plan)
	used := map[string]bool{}
	for _, id := range plan.stored.Used {
		used[id] = true
	}
	for _, pend := range plan.stored.Pending {
		if used[pend.Comment] {
			continue // consumed by a committed approval: authorizing it again is a replay that would poison this one
		}
		area, ok := plan.areaByKey(pend.Area)
		if !ok {
			continue
		}
		c, err := a.d.Forge.GetComment(ctx, plan.repo, pend.Comment)
		switch {
		case errors.Is(err, forge.ErrNotFound):
			continue
		case err != nil:
			return nil, fmt.Errorf("get comment: %w", err)
		case c.ID != pend.Comment || c.Repo != plan.repo || c.Issue != plan.pr:
			continue
		}
		cmd, code := a.grammar.Parse(c.Body)
		if code != "" || cmd.Verb != VerbName || cmd.Revision != area.Revision {
			continue
		}
		d := loop.CommentDecision(a.cfg.Forge, c, loc, authz.OpActivateContract, cmd)
		if err = az.Check(ctx, d, a.target(plan, area)); err != nil {
			if finalDenial(err) {
				continue // audited by Check
			}
			return nil, fmt.Errorf("check pending approval: %w", err)
		}
		cand := candidate{d: d, created: d.Created.UnixNano(), id: c.ID}
		if cur, ok := best[area.Key]; !ok || older(cand.created, cand.id, cur.created, cur.id) {
			best[area.Key] = cand
		}
	}
	return best, nil
}

// candidate is a re-read approval: its decision, when it was made and the forge comment ID it came from, which is
// what the proposal remembers as consumed.
type candidate struct {
	d       authz.Decision
	created int64
	id      string
}

// older orders comments by creation time, then by ID (shorter first, as numeric IDs grow in length).
func older(t1 int64, id1 string, t2 int64, id2 string) bool {
	switch {
	case t1 != t2:
		return t1 < t2
	case len(id1) != len(id2):
		return len(id1) < len(id2)
	}
	return id1 < id2
}

// evidence is what an approval was decided on, beyond the plan digest: the trusted CODEOWNERS revision and path, the
// install revision, the contract files validated and the registry's answers. The row keeps them in bounded form, and
// the audit record carries counts and digests of the full lists (the 4 KiB attribute limit).
func (a *Activator) evidence(plan *Plan) (evidenceState, map[string]string) {
	ev := evidenceState{
		CodeownersRevision: plan.owners.Revision(), CodeownersPath: plan.owners.Path(), InstallRevision: a.cfg.InstallRevision,
		Checked:  plan.checked[:min(len(plan.checked), maxChecked)],
		Registry: plan.registry[:min(len(plan.registry), maxRegistry)],
	}
	answers := make([]string, len(plan.registry))
	for i, r := range plan.registry {
		answers[i] = r.Gate + "=" + strconv.FormatBool(r.Registered)
	}
	return ev, map[string]string{
		"codeowners_revision": plan.owners.Revision(),
		"codeowners_path":     plan.owners.Path(),
		"install_revision":    a.cfg.InstallRevision,
		"checked_count":       strconv.Itoa(len(plan.checked)),
		"checked_digest":      listDigest("lightsout/contract-activation-checked/v1", plan.checked),
		"registry_count":      strconv.Itoa(len(plan.registry)),
		"registry_digest":     listDigest("lightsout/contract-activation-registry/v1", answers),
	}
}

// listDigest is the SHA-256 of a domain string and the length-prefixed items, in order.
func listDigest(domain string, items []string) string {
	h := sha256.New()
	lp(h, domain)
	lp(h, strconv.Itoa(len(items)))
	for _, it := range items {
		lp(h, it)
	}
	return hex.EncodeToString(h.Sum(nil))
}

// evidenceDigest binds the chosen decisions to the plan for the audit record.
func evidenceDigest(plan *Plan, reqs []authz.Request) string {
	h := sha256.New()
	lp(h, "lightsout/contract-activation-evidence/v1")
	lp(h, plan.digest)
	rs := slices.Clone(reqs)
	slices.SortFunc(rs, func(x, y authz.Request) int { return strings.Compare(x.Target.Revision, y.Target.Revision) })
	for i := range rs {
		lp(h, rs[i].Target.Revision)
		lp(h, rs[i].Decision.ID)
		lp(h, rs[i].Decision.Principal.Forge+":"+rs[i].Decision.Principal.ID)
	}
	return hex.EncodeToString(h.Sum(nil))
}
