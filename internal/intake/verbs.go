// Copyright 2026 The Lightsout Authors
// SPDX-License-Identifier: Apache-2.0

package intake

import (
	"context"
	"errors"
	"fmt"
	"strconv"
	"strings"

	"github.com/elliott-davis/lightsout/internal/activation"
	"github.com/elliott-davis/lightsout/internal/authz"
	"github.com/elliott-davis/lightsout/internal/forge"
	"github.com/elliott-davis/lightsout/internal/loop"
	"github.com/elliott-davis/lightsout/internal/markdown"
	"github.com/elliott-davis/lightsout/internal/store"
)

// generation is the active policy generation of the repository, 0 when there is none usable. A failure a retry may
// clear is returned.
func (s *Service) generation(ctx context.Context, repo forge.RepoID) (int, error) {
	ap, err := s.d.Policies.ActivePolicy(ctx, repo)
	var be *activation.BlockedError
	switch {
	case errors.Is(err, activation.ErrNoActivePolicy) || errors.As(err, &be):
		return 0, nil
	case err != nil:
		return 0, fmt.Errorf("read active policy: %w", err)
	}
	return ap.Generation, nil
}

func sameIdeator(a, b *principal) bool {
	if a == nil || b == nil {
		return a == b
	}
	return a.Forge == b.Forge && a.ID == b.ID
}

// HandleIssueCommand handles /lightsout confirm-classification and decide-split (INT-3, INT-11). It implements
// [loop.IssueHandler].
//
// Before the transaction it reads the issue's comments and the active policy and computes what the forge says now:
// the input digest, the identity and the policy generation. Inside the transaction it builds the authorization target
// from the row and those facts. The revision the command is checked against is the open proposal's only while the
// proposal still describes everything that was read, including its receipt in the comments; in any other case the
// command is denied (and audited) as stale. Authorization is checked at execution time against the live repository permission of the bound ideator
// (SEC-10): nothing is inferred from the comment text or cached from the proposal.
func (s *Service) HandleIssueCommand(ctx context.Context, cmd loop.IssueCommand) (func(ctx context.Context, tx store.Txn) error, error) {
	issue := cmd.Issue
	comments, err := s.d.Forge.ListComments(ctx, issue.Repo, issue.Number)
	if err != nil {
		return nil, fmt.Errorf("list comments: %w", err)
	}
	cur, found, err := s.readStored(ctx, issue.NodeID)
	if err != nil {
		return nil, fmt.Errorf("read issue row: %w", err)
	}
	if !commandStands(cmd.Comment, comments) {
		// The router read the command, and by now it is gone, or says something else, or was edited: it is not what
		// it was when the router read it, so nothing is granted for it. The issue is read again.
		if werr := s.wantReread(ctx, issue); werr != nil {
			return nil, werr
		}
		return nil, fmt.Errorf("%w: the command comment changed", loop.ErrRefused)
	}
	var ideator *principal
	if found {
		ideator = cur.st.Ideator
	}
	fresh := inputDigest(s.grammar, issue, comments, ideator)
	evidence := s.hasEvidence(issue, comments, ideator)
	id := identOf(issue)
	open := issue.State == forge.IssueOpen
	gen := 0
	intact := false
	if found && cur.st.State == stateProposed {
		if gen, err = s.generation(ctx, issue.Repo); err != nil {
			return nil, err
		}
		intact, _ = s.proposalIntact(&cur.st, comments)
	}
	var sc scenarioSeen
	scenarioOpen := found && cur.st.State == stateScenariosProposed
	if scenarioOpen {
		sc.intact, _ = s.scenariosIntact(&cur.st, comments)
		sc.titleBody, sc.rev = titleBodyDigest(issue), cur.current
		if cmd.Decision.Operation == authz.OpRejectScenarios {
			sc.reject = s.collectRejection(&cur.st, cmd.Comment, comments)
		}
	}
	// A command that arrives before the re-read that would notice the change is denied below, and the loop rolls
	// that transaction back, so the request for the re-read is made in a transaction of its own.
	if !found || (!scenarioOpen && cur.st.InputDigest != fresh) || cur.st.Ident != id || (cur.st.State == stateWithdrawn) == open ||
		(cur.st.State == stateProposed && (cur.st.PolicyGeneration != gen || !intact)) ||
		(scenarioOpen && (cur.st.TitleBodyDigest != sc.titleBody || !sc.intact)) {
		if werr := s.wantReread(ctx, issue); werr != nil {
			return nil, werr
		}
	}
	return func(ctx context.Context, tx store.Txn) error {
		return s.decide(ctx, tx, cmd, seen{
			fresh: fresh, id: id, open: open, gen: gen, ideator: ideator, intact: intact, evidence: evidence, sc: sc,
			issueVersion: issue.ContentVersion != "",
		})
	}, nil
}

// hasEvidence reports whether the forge gave the content versions the input digest relies on: the issue's, and that of
// every comment the digest counts. Without them an edit that was reverted before the read can not be told from no edit,
// so nothing is granted on the digest (SEC-10, INT-1).
func (s *Service) hasEvidence(issue forge.Issue, comments []forge.Comment, ideator *principal) bool {
	if issue.ContentVersion == "" {
		return false
	}
	for k := range comments {
		if c := &comments[k]; counted(s.grammar, ideator, c) && c.ContentVersion == "" {
			return false
		}
	}
	return true
}

// wantReread asks for a re-read of the issue in a transaction of its own.
func (s *Service) wantReread(ctx context.Context, issue forge.Issue) error {
	key := loop.IssueSubject(s.cfg.Forge, issue.Repo, issue.Number)
	if err := s.d.Store.Tx(ctx, func(ctx context.Context, tx store.Txn) error { return loop.WantReread(ctx, tx, key) }); err != nil {
		return fmt.Errorf("want reread: %w", err)
	}
	return nil
}

// commandStands reports whether the comment the router read as a command is, in the comments listed now, still the
// same comment: present, with the same author, body and edit state. A command whose edit state the router could not
// tell is denied by the authorizer, which audits it, so it is let through here.
func commandStands(c forge.Comment, listed []forge.Comment) bool {
	for k := range listed {
		l := &listed[k]
		if l.ID != c.ID {
			continue
		}
		return l.Body == c.Body && l.Author.ID == c.Author.ID && l.Author.Forge == c.Author.Forge &&
			(c.Edit == forge.EditUnknown || l.Edit == c.Edit)
	}
	return false
}

// proposalReceipt returns the receipt of the open proposal, or nil.
func proposalReceipt(st *issueState) *receipt {
	if st.Proposal == nil {
		return nil
	}
	for i := range st.Receipts {
		if r := &st.Receipts[i]; r.Kind == receiptProposal && r.Seq == st.Proposal.Seq {
			return r
		}
	}
	return nil
}

// proposalIntact reports whether the comments listed hold the open proposal's receipt as the factory wrote it: a
// comment of the factory, never edited, with exactly the stored body. tampered is true when the receipt was posted and
// is not there as it was (edited, replaced or deleted), or has no receipt at all; a receipt not yet posted (and not in the comments) is neither.
func (s *Service) proposalIntact(st *issueState, comments []forge.Comment) (intact, tampered bool) {
	r := proposalReceipt(st)
	if r == nil {
		return false, true
	}
	// A receipt not yet marked done may be in the comments all the same: the post was accepted and its answer lost.
	// Only the factory's own, unedited comment with exactly the body counts, as for a receipt that is done.
	for k := range comments {
		c := &comments[k]
		if c.Author.ID == s.cfg.FactoryActor.ID && c.Body == r.Body && c.Edit == forge.EditOriginal {
			return true, false
		}
	}
	return false, r.Done
}

// seen is what the forge said when the command was handled, before its transaction.
type seen struct {
	fresh   string // the input digest
	id      ident
	open    bool
	gen     int // the active policy generation, read only while a proposal is open
	ideator *principal
	intact  bool // the comments hold the open proposal's receipt, as the factory wrote it
	// evidence is true when the forge supplied the content versions of the issue and of every counted comment.
	evidence bool
	// sc is what was read for a command on a scenario proposal, and issueVersion says the forge gave the issue's content
	// version, which the scenario commands rely on to tell an edit that was reverted from none.
	sc           scenarioSeen
	issueVersion bool
}

// commandTarget is what a command is checked against, built from the row in the transaction.
type commandTarget struct {
	target  authz.Target
	roles   ideatorRoles
	st      issueState
	kept    []int
	current bool // the open proposal still describes everything that was read
}

// commandTargetOf builds the authorization target from the row and what was read. The revision is the open
// proposal's only while it is current; in any other case it is [pendingRevision].
func (s *Service) commandTargetOf(cmd loop.IssueCommand, row store.Row, missing bool, f seen) (commandTarget, error) {
	issue, d := cmd.Issue, cmd.Decision
	node, repo := issue.NodeID, string(issue.Repo)
	ct := commandTarget{target: authz.Target{
		Operation: d.Operation, Scope: authz.Scope{Kind: authz.ScopeRepo, ID: repo}, Subject: subjectOf(repo, node),
		Revision: pendingRevision(node, f.fresh),
	}}
	ct.roles = ideatorRoles{subject: ct.target.Subject, perms: s.d.Forge, min: s.cfg.MinIdeatorPermission}
	if missing {
		return ct, nil
	}
	st, err := decodeRow(row)
	if err != nil {
		return ct, err
	}
	ct.st = st
	ct.target.Scope = authz.Scope{Kind: authz.ScopeRepo, ID: st.Ident.Repo}
	ct.target.Subject = subjectOf(st.Ident.Repo, node)
	ct.roles.subject = ct.target.Subject
	if st.Ideator != nil {
		ct.roles.bound = &binding{Forge: st.Ideator.Forge, ID: st.Ideator.ID}
	}
	if st.State == stateScenariosProposed {
		// The target is the command's own operation when it is an approval or a rejection of scenarios. Any other
		// command is checked against an approval, so it is denied as the wrong operation.
		ct.target.Operation = authz.OpApproveScenarios
		if d.Operation == authz.OpApproveScenarios || d.Operation == authz.OpRejectScenarios {
			ct.target.Operation = d.Operation
		}
		if ct.current = scenarioCurrent(&ct, row, f); ct.current {
			ct.target.Revision = row.CurrentRevision
		}
		return ct, nil
	}
	if st.Proposal != nil {
		switch st.Proposal.Kind {
		case kindIdea:
			ct.target.Operation = authz.OpConfirmClassification
		case kindSplit:
			ct.target.Operation = authz.OpDecideSplit
		}
	}
	ct.current = st.State == stateProposed && st.Proposal != nil && row.CurrentRevision != "" && st.InputDigest == f.fresh &&
		st.Ident == f.id && f.open && st.PolicyGeneration == f.gen && sameIdeator(st.Ideator, f.ideator) && f.intact && f.evidence
	if !ct.current {
		return ct, nil
	}
	ct.target.Revision = row.CurrentRevision
	if ct.target.Operation == authz.OpDecideSplit {
		if ct.kept = matchChoice(row.CurrentRevision, len(st.Proposal.Children), d.Choice); ct.kept != nil {
			ct.target.Choice = d.Choice
		}
	}
	return ct, nil
}

// decide is the transaction of a command. Its order is the one of every intake transaction: the issue's subject
// (WantReread), then the row (Get), then the write (Put with a compare-and-swap), then the audit record.
func (s *Service) decide(ctx context.Context, tx store.Txn, cmd loop.IssueCommand, f seen) error {
	issue, d := cmd.Issue, cmd.Decision
	node := issue.NodeID
	if err := loop.WantReread(ctx, tx, loop.IssueSubject(s.cfg.Forge, issue.Repo, issue.Number)); err != nil {
		return err
	}
	row, err := tx.Get(ctx, store.KindIssue, node)
	missing := errors.Is(err, store.ErrNotFound)
	if err != nil && !missing {
		return fmt.Errorf("get issue row: %w", err)
	}
	ct, err := s.commandTargetOf(cmd, row, missing, f)
	if err != nil {
		return err
	}
	// The feature row is read before the authorization, as the write order requires (docs/design/specplan.md): an
	// approval of scenarios creates or resets it in this transaction.
	var frow *store.Row
	if !missing && ct.st.State == stateScenariosProposed {
		if frow, err = getFeatureRow(ctx, tx, node); err != nil {
			return err
		}
	}
	// The active policy is read again here, in the transaction: a generation that moved since the command was handled
	// makes the proposal stale, and the issue is read again (INT-12).
	policyMoved := false
	if ct.current && ct.st.State == stateProposed {
		g, gerr := s.d.Policies.FenceGenerationTx(ctx, tx, forge.RepoID(ct.st.Ident.Repo))
		if gerr != nil {
			return fmt.Errorf("fence active policy generation: %w", gerr)
		}
		if g != ct.st.PolicyGeneration {
			ct.current, policyMoved = false, true
		}
	}
	if missing || !ct.current {
		// No proposal is open for this command. The pending revision can be worked out from public data, so the target
		// never carries it: whatever the command names, it is denied as stale, and audited (SEC-10, SEC-11).
		ct.target.Revision = differentRevision(node, d.Revision)
	}
	az, err := authz.New(s.cfg.Authz, ct.roles, s.d.Denials, s.d.Now)
	if err != nil {
		return fmt.Errorf("build authorizer: %w", err)
	}
	grant, err := az.Authorize(ctx, tx, d, ct.target)
	if err != nil {
		if policyMoved && errors.Is(err, authz.ErrDenied) && !loop.TransientDenial(err) {
			// The denial is audited, and nothing else was written but the request for the re-read, which commits. A denial
			// that could not be audited (or a check that could not run) is not final: the error goes back and the loop
			// runs the command again (SEC-10, NFR-4).
			return nil
		}
		return err // a denial was audited by Authorize; the router maps it to a refusal
	}
	// A grant is acted on only for the open proposal.
	if missing || !ct.current || grant.Target.Revision != row.CurrentRevision {
		return fmt.Errorf("%w: the command names no open proposal", loop.ErrRefused)
	}
	if ct.st.State == stateScenariosProposed {
		return s.decideScenarios(ctx, tx, cmd, ct, grant, f, row, frow)
	}
	ns, basis, err := s.granted(ct, grant, d)
	if err != nil {
		return err
	}
	from := ct.st.State
	addReceipt(&ns, newReceipt(node, ns.Seq, receiptDecision, renderDecision(d.Principal, ct.target.Operation, grant.Target.Revision, d.Choice, ct.st.Proposal, ct.kept)))
	out, err := ns.row(node, "", grant.Target.Revision)
	if err != nil {
		return err
	}
	if _, err = tx.Put(ctx, out, row.Version, row.CurrentRevision); err != nil {
		return fmt.Errorf("put issue row: %w", err)
	}
	if _, err = tx.Append(ctx, s.transitionRecord(&ns, node, from, basis, grant.Target.Revision)); err != nil {
		return fmt.Errorf("append transition: %w", err)
	}
	return nil
}

// granted returns the state a grant leads to: classified for a confirmation, splitting for a decision.
func (s *Service) granted(ct commandTarget, grant authz.Grant, d authz.Decision) (issueState, string, error) {
	ns := ct.st.clone()
	if ct.target.Operation == authz.OpConfirmClassification {
		ns.State = stateClassified
		ns.Classification = &classification{
			Type: ct.st.Proposal.Type, Revision: grant.Target.Revision, Paths: ct.st.Proposal.Paths, DecisionID: grant.DecisionID,
		}
		return ns, "confirmed", nil
	}
	if ct.target.Operation != authz.OpDecideSplit {
		return ns, "", fmt.Errorf("%w: unexpected operation", loop.ErrRefused)
	}
	ns.State = stateSplitting
	sp := &splitState{Revision: grant.Target.Revision, Choice: d.Choice, Kept: ct.kept}
	for _, idx := range ct.kept {
		sp.Children = append(sp.Children, splitChild{
			Index: idx, Status: childReady, Key: "lightsout-split-" + grant.Target.Revision + "-" + strconv.Itoa(idx),
		})
	}
	ns.Split = sp
	return ns, "split-decided", nil
}

// matchChoice returns the kept indexes whose ChoiceDigest at revision is choice, or nil when none is.
func matchChoice(revision string, children int, choice string) []int {
	if choice == "" {
		return nil
	}
	for _, s := range subsets(children) {
		if ChoiceDigest(revision, s) == choice {
			return s
		}
	}
	return nil
}

// renderDecision is the receipt of a granted decision: who decided, what, at which revision and with which choice.
func renderDecision(p authz.Principal, op authz.Operation, revision, choice string, prop *proposal, kept []int) string {
	var b strings.Builder
	b.WriteString("**Lightsout recorded a decision.**\n\n")
	fmt.Fprintf(&b, "- Decided by: %s (%s)\n", markdown.Escape(p.Login, escLogin), markdown.Code(p.Forge+":"+p.ID, escLogin))
	fmt.Fprintf(&b, "- Operation: %s\n", markdown.Code(string(op), 64))
	fmt.Fprintf(&b, "- Revision: %s\n", markdown.Code(revision, 64))
	if choice != "" {
		fmt.Fprintf(&b, "- Choice: %s\n", markdown.Code(choice, 64))
	}
	if op == authz.OpConfirmClassification {
		fmt.Fprintf(&b, "- Classified as: %s\n", markdown.Code(prop.Type, 32))
		return b.String()
	}
	titles := make([]string, len(kept))
	for i, idx := range kept {
		titles[i] = strconv.Itoa(idx) + ". " + markdown.Escape(prop.Children[idx-1].Title, escTitle)
	}
	b.WriteString("- Kept: " + strings.Join(titles, "; ") + "\n")
	return b.String()
}
