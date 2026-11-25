// Copyright 2026 The Lightsout Authors
// SPDX-License-Identifier: Apache-2.0

package intake

import (
	"context"
	"errors"
	"fmt"
	"slices"
	"time"

	"github.com/elliott-davis/lightsout/internal/audit"
	"github.com/elliott-davis/lightsout/internal/forge"
	"github.com/elliott-davis/lightsout/internal/loop"
	"github.com/elliott-davis/lightsout/internal/store"
)

// Reasons for a transition (the "basis" attribute of its audit record).
const (
	basisArrival      = "arrival"
	basisTransferred  = "transferred"
	basisClosed       = "closed"
	basisReopened     = "reopened"
	basisInputChanged = "input-changed"
	basisPolicy       = "policy-changed"
	basisSplitChild   = "split-child"
	basisChildren     = "children-settled"
	basisTampered     = "proposal-tampered"
)

// featureOp is what a re-read does to the feature row in the transaction that records the plan: a task or fix that was
// classified gets one (resetting an earlier one), and one whose issue left the classified phase is superseded or
// withdrawn. prev is the row as it was read, nil if there was none; next is the state to write.
type featureOp struct {
	prev    *store.Row
	next    featureState
	from    string
	to      string
	basis   string
	created bool
}

type transition struct{ from, to, basis, revision string }

// plan is what one re-read decided: the state the row must have, the transitions that lead to it, and whether work
// is left for another pass.
type plan struct {
	node    string
	exists  bool
	version store.Version
	current string // the stored row's CurrentRevision, the compare-and-swap guard
	// approved is the stored row's ApprovedRevision, which the plan keeps.
	approved    string
	st          issueState
	transitions []transition
	changed     bool
	// postErr is why a receipt could not be posted: the pass waits and tries again (see RereadIssue).
	postErr error
	// feat is the change of the feature row this re-read makes, or nil.
	feat *featureOp
}

func (p *plan) move(to, basis string) {
	if p.st.State == to {
		return
	}
	p.transitions = append(p.transitions, transition{from: p.st.State, to: to, basis: basis})
	p.st.State = to
}

// RereadIssue re-reads one issue and brings its row, its receipts and its labels in line with what the forge says
// now. It implements [loop.IssueRereader]. Reads and the forge writes that follow from them (receipts, labels, the
// type, the request for refinement, the creation of children) happen here, outside any transaction and idempotently;
// the returned function records the outcome in the store transaction the loop runs, and only if the row is still
// the one that was read (NFR-5).
func (s *Service) RereadIssue(ctx context.Context, repo forge.RepoID, number int) (func(context.Context, store.Txn) error, error) {
	issue, err := s.d.Forge.GetIssue(ctx, repo, number)
	if errors.Is(err, forge.ErrNotFound) {
		return nil, nil //nolint:nilnil // the issue is gone (deleted or transferred away): nothing to do
	}
	if err != nil {
		return nil, fmt.Errorf("get issue: %w", err)
	}
	if issue.Repo != repo || issue.Number != number {
		// The forge answered for another place than the one asked about: nothing of it is acted on (SEC-1).
		s.d.Logger.InfoContext(ctx, "intake_reread_wrong_issue")
		return nil, nil //nolint:nilnil // nothing is written for an issue that is not the one asked for
	}
	if issue.IsPullRequest {
		s.d.Logger.InfoContext(ctx, "intake_refused_pull_request")
		return nil, nil //nolint:nilnil // intake reads issues only (INT-1)
	}
	cur, found, err := s.readStored(ctx, issue.NodeID)
	if err != nil {
		return nil, fmt.Errorf("read issue row: %w", err)
	}
	open := issue.State == forge.IssueOpen
	if !found && (issue.Author.ID == s.cfg.FactoryActor.ID || !open) {
		// Only a parent creates a row for an issue the factory authored, and a closed issue with no row was never ours.
		return nil, nil //nolint:nilnil // no row and nothing to start
	}
	var retryAfter time.Duration
	if found && cur.st.State == stateSplitting && open && cur.st.Ident == identOf(issue) {
		if retryAfter, err = s.runSplit(ctx, issue); err != nil {
			return nil, err
		}
		if cur, found, err = s.readStored(ctx, issue.NodeID); err != nil {
			return nil, fmt.Errorf("read issue row: %w", err)
		}
	}
	comments, err := s.d.Forge.ListComments(ctx, issue.Repo, issue.Number)
	if err != nil {
		return nil, fmt.Errorf("list comments: %w", err)
	}
	p, err := s.plan(ctx, issue, comments, cur, found)
	if err != nil {
		return nil, err
	}
	if eerr := s.effects(ctx, issue, comments, &p); eerr != nil {
		return nil, eerr
	}
	fn := s.commitPlan(p)
	var wait error
	switch {
	case retryAfter > 0:
		// A child create is still unresolved.
		wait = &loop.RetryError{After: retryAfter, Deferred: true, Err: errors.New("intake: child create unresolved")}
	case p.postErr != nil:
		// A receipt could not be posted. It stays pending; the item waits for the forge instead of asking for rework.
		wait = postRetry(p.postErr)
	}
	if wait == nil {
		return fn, nil
	}
	// What this pass decided is recorded now, then the item waits.
	if fn != nil {
		if cerr := s.d.Store.Tx(ctx, fn); cerr != nil {
			s.d.Logger.InfoContext(ctx, "intake_commit_deferred", "error_type", fmt.Sprintf("%T", cerr))
		}
	}
	return nil, wait
}

// postRetry maps the failure of a comment post to what the loop does next: a rate limit waits as long as the forge
// said, without counting as a failure; any other error is a failure of the item, so the loop's own backoff and limits
// apply.
func postRetry(err error) error {
	var rl *forge.RateLimitError
	if errors.As(err, &rl) {
		return &loop.RetryError{After: rl.RetryAfter, Deferred: true, Err: fmt.Errorf("post receipt: %w", err)}
	}
	return fmt.Errorf("post receipt: %w", err)
}

// plan decides the row the issue requires. It reads the forge for the ideator's access (on arrival and transfer) and
// the policy (for a proposal or a refusal), and nothing else.
func (s *Service) plan(ctx context.Context, issue forge.Issue, comments []forge.Comment, cur stored, found bool) (plan, error) {
	p := plan{node: issue.NodeID, exists: found, version: cur.version, current: cur.current, approved: cur.approved}
	id := identOf(issue)
	open := issue.State == forge.IssueOpen
	if !found {
		st := issueState{V: payloadVersion, State: stateAwaiting, Ident: id, Receipts: []receipt{}}
		bound, err := s.bind(ctx, issue)
		if err != nil {
			return plan{}, err
		}
		if bound != nil {
			st.Ideator, st.BindingGen = bound, 1
			st.State = stateRefining
		}
		st.InputDigest = inputDigest(s.grammar, issue, comments, st.Ideator)
		st.TitleBodyDigest = titleBodyDigest(issue)
		p.st = st
		p.changed = true
		p.transitions = []transition{{from: stateNone, to: st.State, basis: basisArrival}}
		return p, nil
	}
	orig := cur.st
	p.st = cur.st.clone()
	if p.st.Ident != id {
		if err := s.transfer(ctx, issue, &p); err != nil {
			return plan{}, err
		}
	}
	switch {
	case !open && p.st.State != stateWithdrawn:
		p.move(stateWithdrawn, basisClosed)
	case open && p.st.State == stateWithdrawn:
		to := stateRefining
		if p.st.Ideator == nil {
			to = stateAwaiting
		}
		clearOpen(&p.st)
		p.move(to, basisReopened)
	}
	fresh := inputDigest(s.grammar, issue, comments, p.st.Ideator)
	tb := titleBodyDigest(issue)
	switch p.st.State {
	case stateRefining, stateProposed, stateRefused:
		if fresh != p.st.InputDigest {
			s.toRefining(&p, basisInputChanged)
			p.st.InputDigest, p.st.TitleBodyDigest = fresh, tb
		}
	case stateClassified, stateScenarios, stateScenariosProposed, statePlanning, stateFixRecording:
		if tb != p.st.TitleBodyDigest {
			s.toRefining(&p, basisInputChanged)
			p.st.InputDigest, p.st.TitleBodyDigest = fresh, tb
		}
	}
	if p.st.State == stateRefining && (p.st.InputDigest != fresh || p.st.TitleBodyDigest != tb) {
		p.st.InputDigest, p.st.TitleBodyDigest = fresh, tb // a transfer or a reopening: the input is read again
	}
	s.checkReceipts(&p, comments, fresh, tb)
	if err := s.followUp(ctx, issue, &p, orig.State); err != nil {
		return plan{}, err
	}
	switch p.st.State {
	case stateClassified, stateScenarios, stateScenariosProposed, statePlanning, stateFixRecording, stateSplitting, stateSplit:
	default:
		// The approval belongs to the classification or the split it granted. Once that authority is dropped (an edit,
		// a reopening, a transfer) the row keeps no approved revision (NFR-5).
		p.approved = ""
	}
	p.changed = len(p.transitions) > 0 || !sameState(orig, p.st) || p.approved != cur.approved
	return p, nil
}

// checkReceipts sends an issue back when the comment it asks the ideator to answer was edited, replaced or deleted: the
// revision in it is not what the ideator saw (SEC-11).
func (s *Service) checkReceipts(p *plan, comments []forge.Comment, fresh, tb string) {
	switch p.st.State {
	case stateProposed:
		// The proposal the ideator confirms is the comment the factory posted: the issue is refined again and gets a new proposal.
		if _, tampered := s.proposalIntact(&p.st, comments); tampered {
			s.toRefining(p, basisTampered)
			p.st.InputDigest, p.st.TitleBodyDigest = fresh, tb
		}
	case stateScenariosProposed:
		// The scenarios are asked for again.
		if _, tampered := s.scenariosIntact(&p.st, comments); tampered {
			p.st.Scenarios.Proposed = nil
			dropUndone(&p.st, receiptScenarios)
			p.st.Scenarios.Requested, p.st.Scenarios.AnsweredKey = "", ""
			p.st.Scenarios.Round++
			p.move(stateScenarios, basisScenariosTampered)
		}
	}
}

// followUp does what the state the checks left the issue in requires: the next phase of a classified issue, the
// feasibility of an open proposal, and the feature row of an issue that left the classified phase.
func (s *Service) followUp(ctx context.Context, issue forge.Issue, p *plan, from string) error {
	if p.st.State == stateClassified {
		if err := s.advanceClassified(ctx, p); err != nil {
			return err
		}
	}
	if p.st.State == stateProposed || p.st.State == stateRefused {
		if err := s.refeasibility(ctx, issue, p); err != nil {
			return err
		}
	}
	return s.supersedeFeature(ctx, p, from)
}

// clearOpen drops what an open proposal, a refusal or a classification held, and the request for refinement with it.
// That starts a new refinement round: the next request gets a key no earlier request had.
//
// The round's receipts that were not posted yet go with it: a proposal or a refusal that was dropped must not be posted
// afterwards as if it were open. Decision and conflict receipts record things that happened and stay.
func clearOpen(st *issueState) {
	st.Proposal, st.Refusal, st.Classification = nil, nil, nil
	dropScenarioRound(st)
	dropFixRound(st)
	dropUndone(st, receiptProposal, receiptQuestions, receiptRefusal)
	st.RefineRequested = ""
	st.RefineRound++
}

// dropUndone removes the receipts of the given kinds that are not posted yet.
func dropUndone(st *issueState, kinds ...string) {
	kept := st.Receipts[:0:0]
	for _, r := range st.Receipts {
		if !r.Done && slices.Contains(kinds, r.Kind) {
			continue
		}
		kept = append(kept, r)
	}
	st.Receipts = kept
}

// toRefining sends the issue back to refinement: the open proposal's revision goes with it (the row's current
// revision is only kept in state proposed).
func (s *Service) toRefining(p *plan, basis string) {
	clearOpen(&p.st)
	p.move(stateRefining, basis)
}

// advanceClassified moves an issue whose classification the ideator confirmed (and whose approved revision is the
// classification's) on: a feature to the scenarios, a fix to QE's fix record (INT-17) and a task straight to the plan, creating or resetting
// its feature row in the transaction that records this. A classification that does not match the approved revision moves
// nothing (INT-3).
func (s *Service) advanceClassified(ctx context.Context, p *plan) error {
	cl := p.st.Classification
	if cl == nil || cl.Revision == "" || cl.Revision != p.approved {
		return nil
	}
	switch cl.Type {
	case TypeFeature:
		startScenarios(p)
	case TypeFix:
		startFixRecording(p)
	case TypeTask:
		prev, err := s.readFeatureRow(ctx, p.node)
		if err != nil {
			return err
		}
		var old *featureState
		if prev != nil {
			o, derr := decodeFeature(*prev)
			if derr != nil {
				return derr
			}
			old = &o
		}
		next := resetFeature(old, &p.st)
		p.st.Feature = &featureLink{Round: next.Round, State: next.State, Key: next.Key}
		p.feat = &featureOp{prev: prev, next: next, from: stateNone, to: featPlanning, basis: basisPlanRequested, created: true}
		if old != nil {
			p.feat.from = old.State
		}
		p.move(statePlanning, basisPlanRequested)
	}
	return nil
}

// supersedeFeature marks the feature row superseded when the issue left the classified phase for refinement (or
// awaiting an ideator), and withdrawn when the issue was closed: the plan belonged to an intent that is gone.
func (s *Service) supersedeFeature(ctx context.Context, p *plan, from string) error {
	if p.feat != nil || !classifiedPhase(from) || classifiedPhase(p.st.State) {
		return nil
	}
	prev, err := s.readFeatureRow(ctx, p.node)
	if err != nil || prev == nil {
		return err
	}
	old, err := decodeFeature(*prev)
	if err != nil {
		return err
	}
	if old.State == featSuperseded || old.State == featWithdrawn {
		return nil
	}
	to, basis := featSuperseded, basisSuperseded
	if p.st.State == stateWithdrawn {
		to, basis = featWithdrawn, basisFeatWithdrawn
	}
	next := old.clone()
	next.State = to
	p.st.Feature = &featureLink{Round: next.Round, State: to, Key: next.Key, PlanRevision: next.PlanRevision}
	p.feat = &featureOp{prev: prev, next: next, from: old.State, to: to, basis: basis}
	return nil
}

// readFeatureRow reads the feature row of a node in a transaction of its own, nil when there is none.
func (s *Service) readFeatureRow(ctx context.Context, node string) (*store.Row, error) {
	var out *store.Row
	err := s.d.Store.Tx(ctx, func(ctx context.Context, tx store.Txn) error {
		var gerr error
		out, gerr = getFeatureRow(ctx, tx, node)
		return gerr
	})
	if err != nil {
		return nil, fmt.Errorf("read feature row: %w", err)
	}
	return out, nil
}

// bind returns the principal an issue is bound to on arrival (and on transfer): its author, when the author is a
// person with at least the minimum access, read now. A bot, an app or a person without access binds nobody, and
// nothing else (a commenter, a mention, the text of the issue) ever does (SEC-11).
func (s *Service) bind(ctx context.Context, issue forge.Issue) (*principal, error) {
	if issue.Author.Kind != forge.ActorUser || issue.Author.ID == "" {
		return nil, nil //nolint:nilnil // no eligible author binds nobody
	}
	perm, err := s.d.Forge.RepoPermission(ctx, issue.Repo, issue.Author.ID)
	switch {
	case errors.Is(err, forge.ErrNotFound):
		return nil, nil //nolint:nilnil // an unknown or deleted account holds no access
	case err != nil:
		return nil, fmt.Errorf("read author permission: %w", err)
	}
	if !perm.AtLeast(s.cfg.MinIdeatorPermission) {
		return nil, nil //nolint:nilnil // not enough access to take part
	}
	return &principal{Forge: issue.Author.Forge, ID: issue.Author.ID, Login: issue.Author.Login, Basis: basisAuthor}, nil
}

// transfer handles an issue that moved: its old binding, proposal and receipts belong to the old identity and are
// dropped, the binding generation moves on (it never resets), and the author is bound again under the arrival rules
// in the new repository. Children that were never created are not created from here.
func (s *Service) transfer(ctx context.Context, issue forge.Issue, p *plan) error {
	st := &p.st
	bound, err := s.bind(ctx, issue)
	if err != nil {
		return err
	}
	st.Ident = identOf(issue)
	st.BindingGen++
	st.Ideator = bound
	st.PolicyGeneration = 0
	clearOpen(st)
	// An approval and the reasons of a rejection belong to the identity and the ideator they were made for (SEC-11).
	if st.Scenarios != nil {
		st.Scenarios.LastRejection, st.Scenarios.EverApproved = nil, false
	}
	kept := st.Receipts[:0:0]
	for _, r := range st.Receipts {
		if r.Done {
			kept = append(kept, r)
		}
	}
	st.Receipts = kept
	if st.Split != nil {
		for i := range st.Split.Children {
			if st.Split.Children[i].Status == childReady {
				st.Split.Children[i].Status = childLinkConflict
			}
		}
	}
	to := stateAwaiting
	if bound != nil {
		to = stateRefining
	}
	if st.State == to {
		p.transitions = append(p.transitions, transition{from: st.State, to: to, basis: basisTransferred})
		return nil
	}
	p.move(to, basisTransferred)
	return nil
}

// refeasibility re-evaluates an open proposal or a refusal when the active policy generation moved: with no reasons
// the issue goes back to refining, with reasons it is refused. The reasons that do not depend on the policy (the
// refiner's own finding and other repositories) are carried over.
func (s *Service) refeasibility(ctx context.Context, issue forge.Issue, p *plan) error {
	st := &p.st
	gen, err := s.generation(ctx, issue.Repo)
	if err != nil {
		return err
	}
	if gen == st.PolicyGeneration {
		return nil
	}
	var paths []string
	var units [][]string
	var carried []reason
	if st.Proposal != nil {
		units = changeUnits(st.Proposal)
		paths = append(paths, st.Proposal.Paths...)
		for _, c := range st.Proposal.Children {
			paths = append(paths, c.Paths...)
		}
	}
	if st.Refusal != nil {
		for _, r := range st.Refusal.Reasons {
			if r.Code == codeInfeasible || r.Code == codeMultiRepo { // neither depends on the policy
				carried = append(carried, r)
			}
		}
	}
	var a assessment
	if len(paths) > 0 {
		typ := ""
		if st.Proposal != nil {
			typ = st.Proposal.Type
		}
		if a, err = s.assess(ctx, issue.Repo, paths, units, nil, typ); err != nil {
			return err
		}
	} else {
		a.Generation = gen
	}
	reasons := append(append([]reason(nil), a.Reasons...), carried...)
	st.PolicyGeneration = a.Generation
	if len(reasons) == 0 {
		s.toRefining(p, basisPolicy)
		return nil
	}
	if st.State == stateRefused && st.Refusal != nil && sameReasons(st.Refusal.Reasons, reasons) {
		return nil
	}
	st.Seq++
	st.Refusal = &refusal{Seq: st.Seq, Reasons: reasons}
	dropUndone(st, receiptProposal, receiptRefusal) // the proposal is withdrawn, and an earlier refusal is replaced
	addReceipt(st, newReceipt(p.node, st.Seq, receiptRefusal, renderRefusal(reasons, a.Notes)))
	if st.State == stateProposed {
		st.Proposal.Revision = ""
		p.move(stateRefused, basisPolicy)
	}
	return nil
}

func sameState(a, b issueState) bool {
	ra, err1 := a.row("n", "", "")
	rb, err2 := b.row("n", "", "")
	return err1 == nil && err2 == nil && string(ra.Payload) == string(rb.Payload) && ra.Repo == rb.Repo
}

// commitPlan returns the transaction function that records the plan, or nil if there is nothing to record. It
// requires the row to be unchanged since it was read.
func (s *Service) commitPlan(p plan) func(context.Context, store.Txn) error {
	if !p.changed {
		return nil
	}
	return func(ctx context.Context, tx store.Txn) error {
		if p.feat != nil && p.feat.created {
			// The request for the next pass comes first, as in every transaction of the write order: the plan for a
			// task or fix is asked for by the pass that sees the feature row.
			if werr := loop.WantReread(ctx, tx, loop.IssueSubject(s.cfg.Forge, forge.RepoID(p.st.Ident.Repo), p.st.Ident.Number)); werr != nil {
				return werr
			}
		}
		row, err := tx.Get(ctx, store.KindIssue, p.node)
		if cerr := p.checkRead(row, err); cerr != nil {
			return cerr
		}
		out, err := p.st.row(p.node, p.currentRevision(), p.approved)
		if err != nil {
			return err
		}
		if !p.exists {
			_, err = tx.Put(ctx, out, 0, "")
		} else {
			_, err = tx.Put(ctx, out, p.version, row.CurrentRevision)
		}
		if err != nil {
			return fmt.Errorf("put issue row: %w", err)
		}
		if p.feat != nil {
			if ferr := s.commitFeature(ctx, tx, p); ferr != nil {
				return ferr
			}
		}
		for _, t := range p.transitions {
			v := p.st
			v.State = t.to
			if _, err = tx.Append(ctx, s.transitionRecord(&v, p.node, t.from, t.basis, t.revision)); err != nil {
				return fmt.Errorf("append transition: %w", err)
			}
		}
		return nil
	}
}

// checkRead requires the issue row to be as it was when the plan was made: absent if it was absent, at the same version.
func (p *plan) checkRead(row store.Row, err error) error {
	switch {
	case p.exists && errors.Is(err, store.ErrNotFound):
		return fmt.Errorf("%w: the issue row vanished", store.ErrConflict)
	case !p.exists && err == nil:
		return fmt.Errorf("%w: the issue row appeared", store.ErrConflict)
	case err != nil && !errors.Is(err, store.ErrNotFound):
		return fmt.Errorf("get issue row: %w", err)
	case p.exists && row.Version != p.version:
		return fmt.Errorf("%w: the issue row moved since it was read", store.ErrConflict)
	}
	return nil
}

// currentRevision is the revision of the proposal the row asks the ideator to answer, "" when there is none.
func (p *plan) currentRevision() string {
	switch {
	case p.st.State == stateProposed && p.st.Proposal != nil:
		return p.st.Proposal.Revision
	case p.st.State == stateScenariosProposed && p.st.Scenarios != nil && p.st.Scenarios.Proposed != nil:
		return p.st.Scenarios.Proposed.Revision
	}
	return ""
}

// mutateRow runs fn on a copy of the row's state in a transaction of its own and writes it back with a
// compare-and-swap. wants are the subjects to ask a re-read of: they are taken before the row, as everywhere.
func (s *Service) mutateRow(ctx context.Context, node string, wants []store.SubjectKey,
	fn func(ctx context.Context, tx store.Txn, st *issueState) ([]audit.Record, error),
) error {
	return s.d.Store.Tx(ctx, func(ctx context.Context, tx store.Txn) error {
		for _, k := range wants {
			if err := loop.WantReread(ctx, tx, k); err != nil {
				return err
			}
		}
		row, err := tx.Get(ctx, store.KindIssue, node)
		if err != nil {
			return fmt.Errorf("get issue row: %w", err)
		}
		st, err := decodeRow(row)
		if err != nil {
			return err
		}
		ns := st.clone()
		recs, err := fn(ctx, tx, &ns)
		if err != nil {
			return err
		}
		out, err := ns.row(node, row.CurrentRevision, row.ApprovedRevision)
		if err != nil {
			return err
		}
		if _, err = tx.Put(ctx, out, row.Version, row.CurrentRevision); err != nil {
			return fmt.Errorf("put issue row: %w", err)
		}
		for k := range recs {
			if _, err = tx.Append(ctx, recs[k]); err != nil {
				return fmt.Errorf("append transition: %w", err)
			}
		}
		return nil
	})
}

// commitFeature writes the change of the feature row a re-read decided, if the row is still as it was read, and its
// audit record. It runs after the issue row is written and before the audit records of the issue.
func (s *Service) commitFeature(ctx context.Context, tx store.Txn, p plan) error {
	cur, err := getFeatureRow(ctx, tx, p.node)
	if err != nil {
		return err
	}
	if (cur == nil) != (p.feat.prev == nil) || (cur != nil && (cur.Version != p.feat.prev.Version || cur.CurrentRevision != p.feat.prev.CurrentRevision)) {
		return fmt.Errorf("%w: the feature row moved since it was read", store.ErrConflict)
	}
	if perr := putFeatureRow(ctx, tx, p.node, &p.feat.next, cur); perr != nil {
		return perr
	}
	st := p.st
	rec := s.featureRecord(&st, p.node, p.feat.from, p.feat.to, p.feat.basis, nil)
	if _, err = tx.Append(ctx, rec); err != nil {
		return fmt.Errorf("append feature transition: %w", err)
	}
	return nil
}
