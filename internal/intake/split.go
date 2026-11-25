// Copyright 2026 The Lightsout Authors
// SPDX-License-Identifier: Apache-2.0

package intake

import (
	"context"
	"errors"
	"fmt"
	"strconv"
	"time"

	"github.com/elliott-davis/lightsout/internal/audit"
	"github.com/elliott-davis/lightsout/internal/forge"
	"github.com/elliott-davis/lightsout/internal/loop"
	"github.com/elliott-davis/lightsout/internal/markdown"
	"github.com/elliott-davis/lightsout/internal/store"
)

// errSkip means a step found the row no longer in the state it was planned for: another pass got there first.
var errSkip = errors.New("intake: step skipped")

// runSplit creates, identifies and links the kept children of a split parent, one child at a time and in order, each
// step in a transaction of its own (INT-11). The protocol makes a create that got no answer safe:
//
//  1. ready: a transaction records the attempt (sent, and when) before anything is sent;
//  2. the create is sent with the child's key, once. On an error the child stays sent;
//  3. a sent child is never created again until its key is looked up ([Locator]) and found absent for
//     [Config.CreateSettle]: an issue that is found is identified, an absent one that has settled is ready again;
//  4. identified: the child's own row is created in the transaction that records the number and node ID (it binds to
//     the parent's ideator and never from text), then the child is linked as a sub-issue, unless it already has
//     another parent: that is a link conflict, which is reported and never overridden.
//
// It returns how long to wait before an unresolved child needs another look, or 0.
func (s *Service) runSplit(ctx context.Context, issue forge.Issue) (time.Duration, error) {
	var wait time.Duration
	node := issue.NodeID
	for i := 0; ; i++ {
		for again := true; again; {
			var d time.Duration
			var err error
			d, again, err = s.stepChild(ctx, node, i)
			if err != nil {
				return 0, err
			}
			if d > 0 && (wait == 0 || d < wait) {
				wait = d
			}
		}
		cur, ok, err := s.splitting(ctx, node)
		if err != nil {
			return 0, err
		}
		if !ok || i+1 >= len(cur.st.Split.Children) {
			break
		}
	}
	if err := s.finishSplit(ctx, issue); err != nil {
		return 0, err
	}
	return wait, nil
}

// stepChild takes the next step for child i, according to its status. again says the child moved and should be
// looked at once more; wait is how long it may stay unresolved.
func (s *Service) stepChild(ctx context.Context, node string, i int) (wait time.Duration, again bool, err error) {
	cur, ok, err := s.splitting(ctx, node)
	if err != nil || !ok || i >= len(cur.st.Split.Children) {
		return 0, false, err
	}
	switch cur.st.Split.Children[i].Status {
	case childReady:
		wait, err = s.sendChild(ctx, node, i)
		return wait, err == nil, err // sent or identified now: look at it again
	case childSent:
		wait, again, err = s.resolveSent(ctx, node, cur.st, i)
		return wait, again || (err == nil && s.advanced(ctx, node, i, childSent)), err
	case childIdentified:
		return 0, false, s.linkChild(ctx, node, cur.st, i)
	}
	return 0, false, nil
}

// advanced reports whether child i is no longer in the given status, so a step that moved it should be followed by
// the next one.
func (s *Service) advanced(ctx context.Context, node string, i int, status string) bool {
	cur, ok, err := s.splitting(ctx, node)
	return err == nil && ok && i < len(cur.st.Split.Children) && cur.st.Split.Children[i].Status != status
}

// splitting reads the parent's row and reports whether it is still splitting.
func (s *Service) splitting(ctx context.Context, node string) (stored, bool, error) {
	cur, found, err := s.readStored(ctx, node)
	if err != nil {
		return stored{}, false, fmt.Errorf("read issue row: %w", err)
	}
	return cur, found && cur.st.State == stateSplitting && cur.st.Split != nil, nil
}

// childSlot returns the child i of a splitting row in the status it was planned for, or errSkip.
func childSlot(st *issueState, i int, statuses ...string) (*splitChild, error) {
	if st.State != stateSplitting || st.Split == nil || i >= len(st.Split.Children) {
		return nil, errSkip
	}
	ch := &st.Split.Children[i]
	for _, want := range statuses {
		if ch.Status == want {
			return ch, nil
		}
	}
	return nil, errSkip
}

// sendChild records the attempt, then sends the create once. It returns how long the child may stay unresolved.
func (s *Service) sendChild(ctx context.Context, node string, i int) (time.Duration, error) {
	var ch splitChild
	var repo forge.RepoID
	var number int
	var draft childDraft
	now := s.d.Now()
	err := s.mutateRow(ctx, node, nil, func(_ context.Context, _ store.Txn, st *issueState) ([]audit.Record, error) {
		c, serr := childSlot(st, i, childReady)
		if serr != nil {
			return nil, serr
		}
		c.Status, c.SentAt = childSent, now
		ch, repo, number = *c, forge.RepoID(st.Ident.Repo), st.Ident.Number
		draft = st.Proposal.Children[c.Index-1]
		return nil, nil
	})
	if errors.Is(err, errSkip) {
		return 0, nil
	}
	if err != nil {
		return 0, fmt.Errorf("record child attempt: %w", err)
	}
	created, err := s.d.Forge.CreateIssue(ctx, forge.NewIssue{
		Repo:  repo,
		Title: markdown.Escape(draft.Title, maxTitleBytes),
		Body:  "Split from #" + strconv.Itoa(number) + "\n\n" + markdown.Escape(draft.Summary, escSummary),
		Type:  "feature",
	}, ch.Key)
	if err != nil {
		// Whether the issue exists is not known: it stays sent, and its key is looked up before any second create.
		s.d.Logger.WarnContext(ctx, "intake_child_create_unresolved", "error_type", fmt.Sprintf("%T", err))
		return s.cfg.CreateSettle, nil
	}
	return 0, s.recordIdentified(ctx, node, i, created)
}

// resolveSent looks the sent child's key up. It returns how long to wait when the child is still unresolved, and
// reset when the attempt has settled with no issue and the child is ready to be sent again.
func (s *Service) resolveSent(ctx context.Context, node string, st issueState, i int) (wait time.Duration, reset bool, err error) {
	ch := st.Split.Children[i]
	found, ok, err := s.d.Locator.FindIssueByKey(ctx, forge.RepoID(st.Ident.Repo), ch.Key)
	if err != nil {
		return 0, false, fmt.Errorf("find child by key: %w", err)
	}
	if ok {
		return 0, false, s.recordIdentified(ctx, node, i, found)
	}
	elapsed := s.d.Now().Sub(ch.SentAt)
	if elapsed < s.cfg.CreateSettle {
		return s.cfg.CreateSettle - elapsed, false, nil
	}
	err = s.mutateRow(ctx, node, nil, func(_ context.Context, _ store.Txn, ns *issueState) ([]audit.Record, error) {
		c, serr := childSlot(ns, i, childSent)
		if serr != nil {
			return nil, serr
		}
		c.Status, c.SentAt = childReady, time.Time{}
		return nil, nil
	})
	if errors.Is(err, errSkip) {
		return 0, false, nil
	}
	return 0, err == nil, err
}

// recordIdentified records the child's number and node ID and creates the child's own row, in one transaction. A
// child that is not in the parent's repository, or whose node already has a row, is a link conflict: nothing about it
// is adopted.
func (s *Service) recordIdentified(ctx context.Context, node string, i int, created forge.Issue) error {
	// Only an issue that may become a child is asked to be read; anything else is left alone.
	var wants []store.SubjectKey
	if s.factoryAuthored(created) && !created.IsPullRequest {
		wants = []store.SubjectKey{loop.IssueSubject(s.cfg.Forge, created.Repo, created.Number)}
	}
	err := s.mutateRow(ctx, node, wants, func(ctx context.Context, tx store.Txn, st *issueState) ([]audit.Record, error) {
		c, serr := childSlot(st, i, childSent, childReady)
		if serr != nil {
			return nil, serr
		}
		if !s.factoryAuthored(created) || created.IsPullRequest {
			// An issue somebody else wrote under the child's key is never adopted (SEC-11): it gets no row of its own and
			// is not linked, and its number and node are not recorded.
			c.Status = childLinkConflict
			addReceipt(st, conflictReceipt(node, st, *c, "the issue found for the child was not created by the factory"))
			return nil, nil
		}
		c.Number, c.NodeID = created.Number, created.NodeID
		if string(created.Repo) != st.Ident.Repo {
			c.Status = childLinkConflict
			addReceipt(st, conflictReceipt(node, st, *c, "the child was created in another repository"))
			return nil, nil
		}
		_, gerr := tx.Get(ctx, store.KindIssue, created.NodeID)
		switch {
		case gerr == nil || created.NodeID == node:
			c.Status = childLinkConflict
			addReceipt(st, conflictReceipt(node, st, *c, "the child already has a record"))
			return nil, nil
		case !errors.Is(gerr, store.ErrNotFound):
			return nil, fmt.Errorf("get child row: %w", gerr)
		}
		c.Status = childIdentified
		if st.Ideator == nil {
			c.Status = childLinkConflict
			addReceipt(st, conflictReceipt(node, st, *c, "the issue has no ideator"))
			return nil, nil
		}
		ideator := *st.Ideator
		ideator.Basis = basisSplitParent
		child := issueState{
			V: payloadVersion, State: stateRefining, Ident: identOf(created), Ideator: &ideator,
			Parent: &parentLink{NodeID: node, Number: st.Ident.Number}, Receipts: []receipt{},
		}
		out, rerr := child.row(created.NodeID, "", "")
		if rerr != nil {
			return nil, rerr
		}
		if _, perr := tx.Put(ctx, out, 0, ""); perr != nil {
			return nil, fmt.Errorf("put child row: %w", perr)
		}
		return []audit.Record{s.transitionRecord(&child, created.NodeID, stateNone, basisSplitChild, "")}, nil
	})
	if errors.Is(err, errSkip) {
		return nil
	}
	if err != nil {
		return fmt.Errorf("record identified child: %w", err)
	}
	return nil
}

// factoryAuthored reports whether the issue was written by the factory's own account.
func (s *Service) factoryAuthored(i forge.Issue) bool {
	f := s.cfg.FactoryActor
	return i.Author.ID == f.ID && (f.Forge == "" || i.Author.Forge == f.Forge)
}

// linkChild makes the identified child a sub-issue of the parent. A child that is missing, moved, not the recorded
// node, or already under another parent is a link conflict, reported on the parent and never moved.
func (s *Service) linkChild(ctx context.Context, node string, st issueState, i int) error {
	ch := st.Split.Children[i]
	repo := forge.RepoID(st.Ident.Repo)
	setStatus := func(status, why string) error {
		err := s.mutateRow(ctx, node, nil, func(_ context.Context, _ store.Txn, ns *issueState) ([]audit.Record, error) {
			c, serr := childSlot(ns, i, childIdentified)
			if serr != nil {
				return nil, serr
			}
			c.Status = status
			if status == childLinkConflict {
				addReceipt(ns, conflictReceipt(node, ns, *c, why))
			}
			return nil, nil
		})
		if errors.Is(err, errSkip) {
			return nil
		}
		return err
	}
	child, err := s.d.Forge.GetIssue(ctx, repo, ch.Number)
	switch {
	case errors.Is(err, forge.ErrNotFound):
		return setStatus(childLinkConflict, "the child is missing or was moved")
	case err != nil:
		return fmt.Errorf("get child: %w", err)
	case child.NodeID != ch.NodeID || child.IsPullRequest:
		return setStatus(childLinkConflict, "the child is not the issue that was created")
	case child.Parent == st.Ident.Number:
		return setStatus(childLinked, "")
	case child.Parent != 0:
		return setStatus(childLinkConflict, "the child already has another parent")
	}
	if err = s.d.Forge.AddSubIssue(ctx, repo, st.Ident.Number, ch.Number); err != nil {
		return fmt.Errorf("link child: %w", err)
	}
	return setStatus(childLinked, "")
}

// conflictReceipt is the comment on the parent that says a child could not be linked.
func conflictReceipt(node string, st *issueState, c splitChild, why string) receipt {
	title := ""
	if st.Proposal != nil && c.Index >= 1 && c.Index <= len(st.Proposal.Children) {
		title = markdown.Escape(st.Proposal.Children[c.Index-1].Title, escTitle)
	}
	content := fmt.Sprintf("**Lightsout did not link a child of this split.**\n\n- Child %d: %s\n- Why: %s\n- Revision: %s\n",
		c.Index, title, why, markdown.Code(st.Split.Revision, 64))
	if c.Number > 0 {
		content += fmt.Sprintf("- Issue: #%d\n", c.Number)
	}
	return newReceipt(node, st.Seq, receiptConflict, content)
}

// finishSplit moves the parent from splitting to split once every kept child is linked or reported as a conflict.
func (s *Service) finishSplit(ctx context.Context, issue forge.Issue) error {
	cur, ok, err := s.splitting(ctx, issue.NodeID)
	if err != nil || !ok {
		return err
	}
	for _, c := range cur.st.Split.Children {
		if c.Status != childLinked && c.Status != childLinkConflict {
			return nil
		}
	}
	self := loop.IssueSubject(s.cfg.Forge, issue.Repo, issue.Number)
	err = s.mutateRow(ctx, issue.NodeID, []store.SubjectKey{self}, func(_ context.Context, _ store.Txn, st *issueState) ([]audit.Record, error) {
		if st.State != stateSplitting {
			return nil, errSkip
		}
		st.State = stateSplit
		return []audit.Record{s.transitionRecord(st, issue.NodeID, stateSplitting, basisChildren, st.Split.Revision)}, nil
	})
	if errors.Is(err, errSkip) {
		return nil
	}
	return err
}
