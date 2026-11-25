// Copyright 2026 The Lightsout Authors
// SPDX-License-Identifier: Apache-2.0

package intake

import (
	"context"
	"crypto/subtle"
	"errors"
	"fmt"

	"github.com/elliott-davis/lightsout/internal/forge"
	"github.com/elliott-davis/lightsout/internal/loop"
	"github.com/elliott-davis/lightsout/internal/store"
)

// maxDoneReceipts bounds how many receipts a row keeps once their comments were posted: the state stays small, and
// a done receipt is never looked at again.
const maxDoneReceipts = 6

// addReceipt appends r and drops the oldest done receipts beyond maxDoneReceipts.
func addReceipt(st *issueState, r receipt) {
	st.Receipts = append(st.Receipts, r)
	done := 0
	for _, x := range st.Receipts {
		if x.Done {
			done++
		}
	}
	if done <= maxDoneReceipts {
		return
	}
	drop := done - maxDoneReceipts
	kept := st.Receipts[:0:0]
	for _, x := range st.Receipts {
		if x.Done && drop > 0 {
			drop--
			continue
		}
		kept = append(kept, x)
	}
	st.Receipts = kept
}

// prepared is a draft turned into what the transaction writes. Everything that reads the forge or the policy, and
// the rendering, happens before the transaction.
type prepared struct {
	seq        int // the row's Seq this was prepared against
	generation int
	proposal   *proposal
	reasons    []reason
	rcpt       receipt
	kind       string // receipt kind
	revision   string
}

// Submit records a refinement's answer on the issue (INT-1, INT-2, INT-12). It returns the revision of the proposal
// the ideator is now asked to confirm, or "" for questions and refusals.
//
// Submitting a draft is a factory state transition, not an authorization decision: the draft carries no authority
// and grants nothing, it only has to answer the issue's current refinement request (ErrStaleDraft otherwise: an
// older answer, a duplicate, an issue that moved on). Everything in it is untrusted (SEC-1): it is bounded and
// validated first ([ErrInvalidDraft]), and the proposal the ideator sees is rendered from it escaped.
func (s *Service) Submit(ctx context.Context, d Draft) (string, error) {
	if err := d.validate(s.cfg.MaxChildren); err != nil {
		return "", err
	}
	for range 3 {
		rev, retry, err := s.submitOnce(ctx, d)
		if !retry {
			return rev, err
		}
	}
	return "", fmt.Errorf("submit draft: %w", store.ErrConflict)
}

func (s *Service) readStored(ctx context.Context, node string) (stored, bool, error) {
	var out stored
	found := false
	err := s.d.Store.Tx(ctx, func(ctx context.Context, tx store.Txn) error {
		out, found = stored{}, false
		row, err := tx.Get(ctx, store.KindIssue, node)
		if errors.Is(err, store.ErrNotFound) {
			return nil
		}
		if err != nil {
			return fmt.Errorf("get issue row: %w", err)
		}
		st, derr := decodeRow(row)
		if derr != nil {
			return derr
		}
		out, found = stored{st: st, version: row.Version, current: row.CurrentRevision, approved: row.ApprovedRevision}, true
		return nil
	})
	return out, found, err
}

func (s *Service) submitOnce(ctx context.Context, d Draft) (rev string, retry bool, err error) {
	cur, found, err := s.readStored(ctx, d.NodeID)
	if err != nil {
		return "", false, fmt.Errorf("read issue row: %w", err)
	}
	if !found || cur.st.State != stateRefining || !sameKey(d.RequestKey, cur.st.RefineRequested) || d.RequestKey == cur.st.AnsweredKey {
		return "", false, ErrStaleDraft
	}
	p, err := s.prepare(ctx, d, cur.st)
	if err != nil {
		return "", false, err
	}
	key := loop.IssueSubject(s.cfg.Forge, forge.RepoID(cur.st.Ident.Repo), cur.st.Ident.Number)
	err = s.d.Store.Tx(ctx, func(ctx context.Context, tx store.Txn) error {
		retry = false
		// The subject first, then the row: every intake transaction takes its locks in this order.
		if werr := loop.WantReread(ctx, tx, key); werr != nil {
			return werr
		}
		row, gerr := tx.Get(ctx, store.KindIssue, d.NodeID)
		if gerr != nil {
			if errors.Is(gerr, store.ErrNotFound) {
				return ErrStaleDraft
			}
			return fmt.Errorf("get issue row: %w", gerr)
		}
		st, derr := decodeRow(row)
		if derr != nil {
			return derr
		}
		if st.State != stateRefining || !sameKey(d.RequestKey, st.RefineRequested) || d.RequestKey == st.AnsweredKey || st.Ident != cur.st.Ident {
			return ErrStaleDraft
		}
		if st.Seq != p.seq {
			retry = true // the row moved on since the draft was prepared: prepare it again
			return nil
		}
		ns := st.clone()
		ns.Seq++
		ns.AnsweredKey = d.RequestKey // the request stays open (so the effects do not ask again), but is answered
		ns.PolicyGeneration = p.generation
		from := ns.State
		basis := "questions"
		switch {
		case p.proposal == nil && len(p.reasons) == 0: // questions
		case len(p.reasons) > 0:
			ns.State, basis = stateRefused, "refusal"
			ns.Refusal = &refusal{Seq: ns.Seq, Reasons: p.reasons}
			ns.Proposal = p.proposal
		default:
			ns.State, basis = stateProposed, "proposal"
			ns.Proposal, ns.Refusal = p.proposal, nil
		}
		addReceipt(&ns, p.rcpt)
		current := ""
		if ns.State == stateProposed {
			current = p.revision
		}
		out, rerr := ns.row(d.NodeID, current, row.ApprovedRevision)
		if rerr != nil {
			return rerr
		}
		if _, perr := tx.Put(ctx, out, row.Version, row.CurrentRevision); perr != nil {
			return fmt.Errorf("put issue row: %w", perr)
		}
		if _, aerr := tx.Append(ctx, s.transitionRecord(&ns, d.NodeID, from, basis, p.revision)); aerr != nil {
			return fmt.Errorf("append transition: %w", aerr)
		}
		rev = p.revision
		return nil
	})
	return rev, retry && err == nil, err
}

// prepare validates what needs the forge and the policy, assesses feasibility and renders the receipt. It runs
// outside any transaction.
func (s *Service) prepare(ctx context.Context, d Draft, st issueState) (prepared, error) {
	p := prepared{seq: st.Seq, generation: st.PolicyGeneration}
	seq := st.Seq + 1
	switch d.Kind {
	case kindQuest:
		p.kind = receiptQuestions
		p.rcpt = newReceipt(d.NodeID, seq, p.kind, renderQuestions(d.Questions))
	case kindRefuse:
		p.kind = receiptRefusal
		p.reasons = []reason{{Code: codeInfeasible, Detail: d.Refusal.Explanation}}
		p.rcpt = newReceipt(d.NodeID, seq, p.kind, renderRefusal(p.reasons, nil))
	default:
		if err := s.prepareIdea(ctx, d, st, seq, &p); err != nil {
			return prepared{}, err
		}
	}
	if len(p.rcpt.Body) > maxCommentBytes {
		return prepared{}, invalidDraft("the rendered comment is %d bytes, over %d", len(p.rcpt.Body), maxCommentBytes)
	}
	return p, nil
}

func (s *Service) prepareIdea(ctx context.Context, d Draft, st issueState, seq int, p *prepared) error {
	if st.Parent != nil {
		// A kept child of a split stays a feature and is not split again (INT-11): the ideator chose it as it was proposed.
		if d.Kind == kindSplit {
			return invalidDraft("a kept child of a split is not split again")
		}
		if d.Type != TypeFeature {
			return invalidDraft("a kept child of a split stays a feature")
		}
	}
	repo := forge.RepoID(st.Ident.Repo)
	prop := &proposal{Seq: seq, Kind: d.Kind, Summary: d.Summary, Type: d.Type, Paths: sortedUnique(d.AffectedPaths)}
	for _, r := range d.Related {
		if r.Number == st.Ident.Number {
			return invalidDraft("a related issue is the issue itself")
		}
		other, err := s.d.Forge.GetIssue(ctx, repo, r.Number)
		if errors.Is(err, forge.ErrNotFound) {
			return invalidDraft("a related issue does not exist")
		}
		if err != nil {
			return fmt.Errorf("get related issue: %w", err)
		}
		prop.Related = append(prop.Related, related{Number: r.Number, Relation: r.Relation, IsPR: other.IsPullRequest})
	}
	all := append([]string(nil), d.AffectedPaths...)
	for _, c := range d.Children {
		prop.Children = append(prop.Children, childDraft{Title: c.Title, Summary: c.Summary, Paths: sortedUnique(c.AffectedPaths)})
		all = append(all, c.AffectedPaths...)
	}
	a, err := s.assess(ctx, repo, all, changeUnits(prop), d.OtherRepos, d.Type)
	if err != nil {
		return err
	}
	p.generation = a.Generation
	if len(a.Reasons) > 0 {
		p.kind, p.reasons, p.proposal = receiptRefusal, a.Reasons, prop
		p.rcpt = newReceipt(d.NodeID, seq, p.kind, renderRefusal(a.Reasons, a.Notes))
		return nil
	}
	prop.Revision = proposalRevision(s.cfg.Forge, d.NodeID, prop)
	p.kind, p.proposal, p.revision = receiptProposal, prop, prop.Revision
	if d.Kind == kindSplit {
		p.rcpt = newReceipt(d.NodeID, seq, p.kind, renderSplit(prop, a.Notes))
	} else {
		p.rcpt = newReceipt(d.NodeID, seq, p.kind, renderIdea(prop, a.Notes))
	}
	return nil
}

// changeUnits are the sets of paths Verify resolves as one change: an idea's own paths, or each child's paths of a split.
func changeUnits(p *proposal) [][]string {
	if p.Kind != kindSplit {
		return [][]string{p.Paths}
	}
	units := make([][]string, 0, len(p.Children))
	for _, c := range p.Children {
		units = append(units, c.Paths)
	}
	return units
}

// sameKey compares two refinement keys without leaking where they differ.
func sameKey(a, b string) bool {
	return len(a) == len(b) && subtle.ConstantTimeCompare([]byte(a), []byte(b)) == 1
}
