// Copyright 2026 The Lightsout Authors
// SPDX-License-Identifier: Apache-2.0

package union

import (
	"context"
	"errors"
	"fmt"
	"slices"

	"github.com/elliott-davis/lightsout/internal/audit"
	"github.com/elliott-davis/lightsout/internal/forge"
	"github.com/elliott-davis/lightsout/internal/nonswitch"
	"github.com/elliott-davis/lightsout/internal/store"
	"github.com/elliott-davis/lightsout/internal/verify"
)

// Errors of the expand and contract handoff (PIP-9).
var (
	// ErrExpandNotQualified means the expand merge is not in a qualified train yet. It is queued: the next train
	// carries it, and asking again after that train qualified assigns the contract train.
	ErrExpandNotQualified = errors.New("union: the expand merge is not in a qualified train")
	// ErrExpandFull means [Config.MaxExpand] expand merges are already waiting.
	ErrExpandFull = errors.New("union: the expand queue is full")
	// ErrExpandUnproven means the forge does not confirm that the train bound to the expand merge contains it. It is
	// retryable and is not [ErrCorrupt]: the answer may be a lagging forge, so the bound row is kept as it is.
	ErrExpandUnproven = errors.New("union: the forge does not confirm that the expand train contains the merge")
	// ErrExpandNotMerged means Verify has no merge record of the expand change. That is also the answer for a pull
	// request that closed unmerged or that Verify does not know. It is retryable only while the pull request can
	// still merge, so callers must bound their retries. Nothing was written.
	ErrExpandNotMerged = errors.New("union: the factory has no merge record of the expand change")
	// ErrExpandMergeUnbound means the merge is not the expand change's recorded merge. It is final: the record is not
	// an expand record of this forge and repo, or Verify recorded another commit, another head, or a merge without
	// the factory's pass. Nothing was written.
	ErrExpandMergeUnbound = errors.New("union: the merge is not the expand change's recorded merge")
	// ErrExpandRecordMissing means the expand pull request merged with the factory's pass, but the factory holds no
	// non-switchable record of the merged candidate: the change was not declared, it merged before records were
	// stored, the merged candidate was not the one holding the record (a merge copies the digest only of a pass: an intent,
	// a published or an ejected candidate), or the stored record is missing or damaged ([verify.ErrNonswitchRecordDamaged], which the
	// error then also wraps). It is final: nothing re-creates a record the factory did not store at the intent. Nothing was written.
	ErrExpandRecordMissing = errors.New("union: the factory holds no non-switchable record of the merged expand change")
	// ErrContractTrainFull means the train the change would be assigned to already lists [MaxTrainAssignments] changes.
	// It is retryable once that train starts or is skipped. Nothing was written.
	ErrContractTrainFull = errors.New("union: the next train holds the most contract assignments")
)

// errExpandBound is the internal signal that an expand row appeared since it was read: the lookup runs again, and the
// stored row wins.
var errExpandBound = errors.New("union: the expand merge was bound meanwhile")

// maxAssignTries is how often an assignment is tried again when the schedule moved under it.
const maxAssignTries = 3

// expandHit is a qualified train that contains an expand merge, as loaded from its train row.
type expandHit struct {
	train  string
	seq    int
	exact  string
	source string
}

// qualifiedExpandAt loads the train of the sequence number in its own transaction. A train that did not qualify, or a
// probe or a replacement, is no evidence of an expand: only a train of the queue's own work is. Damage is an error.
func (s *Service) qualifiedExpandAt(ctx context.Context, repo forge.RepoID, seq int) (hit expandHit, found bool, err error) {
	err = s.d.Store.Tx(ctx, func(ctx context.Context, tx store.Txn) error {
		var gerr error
		hit, found, gerr = s.loadQualifiedExpand(ctx, tx, repo, seq)
		return gerr
	})
	if err != nil {
		return expandHit{}, false, err
	}
	return hit, found, nil
}

// loadQualifiedExpand is [Service.qualifiedExpandAt] inside the caller's transaction.
func (s *Service) loadQualifiedExpand(ctx context.Context, tx store.Txn, repo forge.RepoID, seq int) (expandHit, bool, error) {
	lt, err := s.loadTrain(ctx, tx, repo, seq)
	if err != nil {
		return expandHit{}, false, err
	}
	if lt.row.State != stateQualified || lt.row.Kind != "" {
		return expandHit{}, false, nil
	}
	if !lt.hasMatrix {
		return expandHit{}, false, fmt.Errorf("%w: train %d has no matrix", ErrCorrupt, seq)
	}
	exact := lt.matrix.Exact()
	return expandHit{train: lt.row.ID, seq: seq, exact: exact.ID(), source: exact.Source()}, true, nil
}

// readExpandRow reads and validates the expand row of a merge. A row that does not decode strictly, or does not name
// the merge, a train of this repository and a manifest ID, is [ErrCorrupt].
func (s *Service) readExpandRow(ctx context.Context, tx store.Txn, repo forge.RepoID, merge string) (expandRow, heldRow, bool, error) {
	h, err := getRow(ctx, tx, expandRowID(repo, merge))
	if err != nil || !h.exists {
		return expandRow{}, h, false, err
	}
	var row expandRow
	if derr := decodeStrict(h.row.Payload, &row); derr != nil || row.V != payloadVersion || row.Merge != merge || row.Seq < 1 ||
		row.Train != trainName(repo, row.Seq) || !sha256Ref.MatchString(row.Manifest) {
		return expandRow{}, h, false, fmt.Errorf("%w: row %s is damaged", ErrCorrupt, h.row.ID)
	}
	return row, h, true, nil
}

// expandOf finds the qualified train that contains the expand merge. The merge's durable row comes first: its train is
// loaded, and the forge must confirm that it contains the merge, or the answer is [ErrExpandUnproven]. With no row, the
// index is asked, oldest first, and the train it names is loaded again by sequence number. fromRow says the hit is the
// stored row's. The ancestry port is never called inside a transaction.
func (s *Service) expandOf(ctx context.Context, repo forge.RepoID, sched scheduleRow, merge string) (hit expandHit, found, fromRow bool, err error) {
	var row expandRow
	var bound bool
	if terr := s.d.Store.Tx(ctx, func(ctx context.Context, tx store.Txn) error {
		var gerr error
		row, _, bound, gerr = s.readExpandRow(ctx, tx, repo, merge)
		return gerr
	}); terr != nil {
		return expandHit{}, false, false, terr
	}
	if bound {
		hit, found, err = s.qualifiedExpandAt(ctx, repo, row.Seq)
		if err != nil {
			return expandHit{}, false, false, err
		}
		if !found || hit.exact != row.Manifest {
			return expandHit{}, false, false, fmt.Errorf("%w: the expand row of %s does not agree with train %d", ErrCorrupt, merge, row.Seq)
		}
		ok, aerr := s.d.Ancestry.Contains(ctx, repo, merge, hit.source)
		if aerr != nil {
			return expandHit{}, false, false, fmt.Errorf("check the ancestry of an expand merge: %w", aerr)
		}
		if !ok {
			return expandHit{}, false, false, ErrExpandUnproven
		}
		return hit, true, true, nil
	}
	for i := range sched.Finished {
		f := &sched.Finished[i]
		if f.Verdict != stateQualified || f.Kind != "" {
			continue
		}
		ok, aerr := s.d.Ancestry.Contains(ctx, repo, merge, f.Candidate)
		if aerr != nil {
			return expandHit{}, false, false, fmt.Errorf("check the ancestry of an expand merge: %w", aerr)
		}
		if !ok {
			continue
		}
		hit, found, err = s.qualifiedExpandAt(ctx, repo, f.Seq)
		if err != nil {
			return expandHit{}, false, false, err
		}
		if !found || hit.source != f.Candidate {
			return expandHit{}, false, false, fmt.Errorf("%w: the index entry of train %d does not agree with its row", ErrCorrupt, f.Seq)
		}
		return hit, true, false, nil
	}
	return expandHit{}, false, false, nil
}

// persistExpand binds the merge to the train of the hit, once. A row that is already there wins: the caller runs the
// lookup again.
func (s *Service) persistExpand(ctx context.Context, repo forge.RepoID, merge string, hit expandHit) (expandHit, error) {
	err := s.d.Store.Tx(ctx, func(ctx context.Context, tx store.Txn) error {
		_, held, ok, gerr := s.readExpandRow(ctx, tx, repo, merge)
		if gerr != nil {
			return gerr
		}
		if ok {
			return errExpandBound
		}
		return putRow(ctx, tx, expandRowID(repo, merge), repo, expandRow{V: payloadVersion, Merge: merge, Seq: hit.seq, Train: hit.train, Manifest: hit.exact}, held)
	})
	return hit, err
}

// expandRecord reads the expand change's merge and stored record from Verify and checks they bind to each other
// (PIP-9, SEC-1). The record is the factory's own stored record of the merged candidate, never one a caller built. It
// runs outside any transaction and reads no store row. Its messages are fixed text: record strings are never echoed.
// It returns the record and the merged commit.
func (s *Service) expandRecord(ctx context.Context, repo forge.RepoID, expandPR int) (nonswitch.Record, string, error) {
	unbound := func(what string) error { return fmt.Errorf("%w: %s", ErrExpandMergeUnbound, what) }
	if expandPR < 1 {
		return nonswitch.Record{}, "", errors.New("union: an expand pull request number is required")
	}
	m, ok, err := s.d.Merges.MergedChange(ctx, repo, expandPR)
	if errors.Is(err, verify.ErrNonswitchRecordDamaged) {
		// Final: the record row was overwritten or damaged, and nothing re-creates it. The text is fixed (SEC-1).
		return nonswitch.Record{}, "", fmt.Errorf("%w: the stored record is damaged (%w)", ErrExpandRecordMissing, verify.ErrNonswitchRecordDamaged)
	}
	if err != nil {
		return nonswitch.Record{}, "", fmt.Errorf("read the merge of the expand change: %w", err)
	}
	switch {
	case !ok:
		return nonswitch.Record{}, "", ErrExpandNotMerged
	case !m.HadPass:
		return nonswitch.Record{}, "", unbound("the recorded merge had no pass of the factory")
	case !commitSHA.MatchString(m.Commit):
		return nonswitch.Record{}, "", unbound("the recorded merge has a bad commit")
	case m.Record == nil:
		return nonswitch.Record{}, "", ErrExpandRecordMissing
	}
	rec := *m.Record
	switch {
	case rec.Forge != s.cfg.Forge || rec.Repo != repo:
		return nonswitch.Record{}, "", unbound("the record is of another forge or repository")
	case rec.PR != expandPR:
		return nonswitch.Record{}, "", unbound("the record is of another pull request")
	case m.Node == "" || rec.Change != m.Node:
		return nonswitch.Record{}, "", unbound("the record is of another change than the merged pull request")
	case rec.CandidateSHA != m.Commit:
		return nonswitch.Record{}, "", unbound("the record is of another candidate")
	case rec.HeadSHA != m.Head:
		return nonswitch.Record{}, "", unbound("the record is of another head")
	case rec.CheckExpand() != nil:
		return nonswitch.Record{}, "", unbound("the record is not a well-formed expand record")
	}
	return rec, m.Commit, nil
}

// AssignContractTrain assigns the contract-phase change to a train strictly later than the qualified train that
// contains its expand merge (PIP-9). It returns the assignment: the change, the train and its sequence number, and the
// expand merge and train it follows.
//
// expandPR is the expand pull request of the contract's own approved plan, as Verify chose it
// (verify.NonswitchRequest.ExpandPR), never the adapter's own choice. The expand record and merge come from Verify's
// stored pass record of that pull request: the factory's own record of the merged candidate, whose change must be the
// merged pull request's node ID. contract is verify.NonswitchRequest.Declaration, and must be a valid contract-phase
// declaration of the same migration as the expand record, in another change and pull request than the expand's.
//
// The assignment is the next sequence number after every train, finished or running, so no train holds both phases. It
// is durable and idempotent by change: the assign row is authoritative, and the schedule's list is a cache. A standing
// assignment never moves to another expand merge; one that no longer stands (its train was skipped or aborted, or is a
// probe or a replacement) is assigned again. Each assignment is audited. When the expand merge is not in a qualified
// train yet, including while it is in a running one, the merge is queued for the next train and the error is
// [ErrExpandNotQualified].
//
// Before anything else, even for a standing assignment, the expand change is read from Verify. [ErrExpandNotMerged]
// means Verify has not recorded the merge, [ErrExpandRecordMissing] (final, also for a record row that is missing or damaged) that it holds no usable record of it, and
// [ErrExpandMergeUnbound] that the record does not bind to the merge, the pull request, the change, the head or the
// contract's migration, or that the merge had no pass of the factory. None of them queues or writes anything.
// [ErrContractTrainFull] means the next train's assignment index lists [MaxTrainAssignments] changes already: it is
// retryable once that train starts or is skipped, and nothing is written.
func (s *Service) AssignContractTrain(ctx context.Context, repo forge.RepoID, contract nonswitch.Declaration, expandPR int) (nonswitch.ContractAssignment, error) {
	change := contract.Change
	if !validID(change) {
		return nonswitch.ContractAssignment{}, errors.New("union: a change ID is required")
	}
	expand, merge, err := s.expandRecord(ctx, repo, expandPR)
	if err != nil {
		return nonswitch.ContractAssignment{}, err
	}
	if cerr := checkContractOf(contract, expand); cerr != nil {
		return nonswitch.ContractAssignment{}, cerr
	}
	for range maxAssignTries {
		a, aerr := s.assignOnce(ctx, repo, change, merge)
		if !errors.Is(aerr, store.ErrConflict) {
			return a, aerr
		}
	}
	return nonswitch.ContractAssignment{}, fmt.Errorf("assign a contract train: %w", store.ErrConflict)
}

// checkContractOf says the contract declaration is the contract phase of the expand record's migration, in another
// change and pull request (PIP-9, SEC-1). Its messages are fixed text.
func checkContractOf(contract nonswitch.Declaration, expand nonswitch.Record) error {
	unbound := func(what string) error { return fmt.Errorf("%w: %s", ErrExpandMergeUnbound, what) }
	em := expand.Declaration.Migration
	switch {
	case contract.Validate() != nil:
		return unbound("the contract declaration is invalid")
	case contract.Migration == nil || contract.Migration.Phase != nonswitch.PhaseContract:
		return unbound("the declaration is not a contract-phase declaration")
	case em == nil || contract.Migration.ID != em.ID:
		return unbound("the contract is of another migration than the expand")
	case contract.PR == expand.PR || contract.Change == expand.Change:
		return unbound("the contract is the expand change")
	}
	return nil
}

func (s *Service) assignOnce(ctx context.Context, repo forge.RepoID, change, merge string) (nonswitch.ContractAssignment, error) {
	none := nonswitch.ContractAssignment{}
	var held, assignHeld heldRow
	var sched scheduleRow
	var a assignRow
	var haveAssign bool
	err := s.d.Store.Tx(ctx, func(ctx context.Context, tx store.Txn) error {
		var gerr error
		if held, gerr = getRow(ctx, tx, scheduleRowID(repo)); gerr != nil {
			return gerr
		}
		if sched, gerr = s.decodeSchedule(held, repo); gerr != nil {
			return gerr
		}
		if rerr := s.refuseRewound(ctx, tx, repo, sched); rerr != nil {
			return rerr
		}
		if assignHeld, gerr = getRow(ctx, tx, assignRowID(repo, change)); gerr != nil {
			return gerr
		}
		if assignHeld.exists {
			if derr := decodeStrict(assignHeld.row.Payload, &a); derr != nil {
				return fmt.Errorf("%w: row %s: %w", ErrCorrupt, assignHeld.row.ID, derr)
			}
			haveAssign = true
		}
		return nil
	})
	if err != nil {
		return none, err
	}
	standing, stands, old, err := s.existing(ctx, repo, sched, change, merge, a, haveAssign)
	if err != nil {
		return none, err
	}
	if stands {
		return contractAssignment(repo, standing), nil
	}
	hit, found, _, err := s.expandOf(ctx, repo, sched, merge)
	if err != nil {
		return none, err
	}
	if !found {
		// The re-read that resolved the entry wrote the expand row in the same transaction: a resolved entry with no
		// row is damage, not a merge still waiting.
		if sched.resolvedExpand(merge) {
			return none, fmt.Errorf("%w: the expand queue resolved %s but its expand row is missing", ErrCorrupt, merge)
		}
		return none, s.queueExpand(ctx, repo, sched, held, change, merge)
	}
	rec := assignRow{V: payloadVersion, Change: change, ExpandMerge: merge, ExpandTrain: hit.train, Train: trainName(repo, sched.Seq+1)}
	replaced := ""
	if old != nil {
		replaced = old.Train
	}
	if werr := s.writeAssignment(ctx, repo, sched, held, assignHeld, rec, hit, replaced); werr != nil {
		return none, werr
	}
	return contractAssignment(repo, rec), nil
}

// contractAssignment is the assignment a row holds, with its train's sequence number. Both trains of a row that was
// written or validated name a sequence number of this repository.
func contractAssignment(repo forge.RepoID, a assignRow) nonswitch.ContractAssignment {
	seq, _ := seqOf(repo, a.Train)
	return nonswitch.ContractAssignment{Change: a.Change, Train: a.Train, Seq: seq, ExpandMerge: a.ExpandMerge, ExpandTrain: a.ExpandTrain}
}

// refuseRewound is [ErrCorrupt] when the schedule is behind its trains: the train after its Seq has a row, which is the
// condition the re-read detects as a rewind. An assignment made from such a schedule could name a train that already
// ran, or the expand train itself (PIP-9, SEC-11).
func (s *Service) refuseRewound(ctx context.Context, tx store.Txn, repo forge.RepoID, sched scheduleRow) error {
	next, err := getRow(ctx, tx, trainRowID(repo, sched.Seq+1))
	if err != nil {
		return err
	}
	if next.exists {
		return fmt.Errorf("%w: the schedule is at train %d, but train %d exists", ErrCorrupt, sched.Seq, sched.Seq+1)
	}
	return nil
}

// existing validates the change's assign row and says whether it still stands: its train is still to come, or ran as
// a train of the queue's own work. One that was skipped or aborted can never hold the change, nor can a probe or a
// replacement: the change is assigned again, and old is the assignment it replaces. Without a row the change has no
// assignment: the schedule's list is a cache and is not asked. The expand train is loaded and must still agree with the
// expand row (qualified, of the queue's own work, same manifest). Ancestry is not asked here: it was proven when the
// assignment was written.
func (s *Service) existing(ctx context.Context, repo forge.RepoID, sched scheduleRow, change, merge string, a assignRow, ok bool) (standing assignRow, stands bool, old *assignRow, err error) {
	if !ok {
		return assignRow{}, false, nil, nil
	}
	bad := func(what string) error {
		return fmt.Errorf("%w: the assign row of %s has %s", ErrCorrupt, change, what)
	}
	seq, tok := seqOf(repo, a.Train)
	eseq, eok := seqOf(repo, a.ExpandTrain)
	switch {
	case a.V != payloadVersion || a.Change != change:
		return assignRow{}, false, nil, bad("the wrong version or change")
	case !commitSHA.MatchString(a.ExpandMerge):
		return assignRow{}, false, nil, bad("a bad expand merge")
	case !tok || !eok:
		return assignRow{}, false, nil, bad("a bad train ID")
	case eseq >= seq:
		return assignRow{}, false, nil, bad("an expand train that is not before the contract train")
	}
	var er expandRow
	var found bool
	if terr := s.d.Store.Tx(ctx, func(ctx context.Context, tx store.Txn) error {
		var gerr error
		er, _, found, gerr = s.readExpandRow(ctx, tx, repo, a.ExpandMerge)
		return gerr
	}); terr != nil {
		return assignRow{}, false, nil, terr
	}
	if !found || er.Train != a.ExpandTrain {
		return assignRow{}, false, nil, bad("an expand train that its expand row does not confirm")
	}
	// The expand train is loaded and checked against the row, so a damaged, blocked, probe or replacement train is
	// refused here too (SEC-11). Ancestry is not asked: it was proven when the assignment was written.
	hit, hfound, herr := s.qualifiedExpandAt(ctx, repo, er.Seq)
	if herr != nil {
		return assignRow{}, false, nil, herr
	}
	if !hfound || hit.train != er.Train || hit.exact != er.Manifest {
		return assignRow{}, false, nil, bad("an expand train that does not agree with its expand row")
	}
	if seq > sched.Seq+1 {
		return assignRow{}, false, nil, bad("a contract train beyond the next train")
	}
	stands = seq > sched.Seq
	if !stands {
		var lt loadedTrain
		if terr := s.d.Store.Tx(ctx, func(ctx context.Context, tx store.Txn) error {
			var gerr error
			lt, gerr = s.loadTrain(ctx, tx, repo, seq)
			return gerr
		}); terr != nil {
			return assignRow{}, false, nil, terr
		}
		stands = lt.row.State != stateSkipped && lt.row.State != stateAborted && lt.row.Kind == ""
	}
	if !stands {
		return assignRow{}, false, &a, nil
	}
	if a.ExpandMerge != merge {
		return assignRow{}, false, nil, errors.New("union: the change is assigned for another expand merge")
	}
	return a, true, nil, nil
}

// writeAssignment writes the assignment in one transaction, if the schedule and the assign row are still as read: the
// expand row if it is absent, the schedule's caches, the assign row and the audit record, last.
func (s *Service) writeAssignment(ctx context.Context, repo forge.RepoID, sched scheduleRow, schedHeld, assignHeld heldRow, rec assignRow, hit expandHit, replaced string) error {
	seq, tok := seqOf(repo, rec.Train)
	eseq, eok := seqOf(repo, rec.ExpandTrain)
	if !tok || !eok || eseq >= seq {
		return fmt.Errorf("%w: the assignment of %s names bad trains", ErrCorrupt, rec.Change)
	}
	return s.d.Store.Tx(ctx, func(ctx context.Context, tx store.Txn) error {
		cur, err := getRow(ctx, tx, scheduleRowID(repo))
		if err != nil {
			return err
		}
		curAssign, err := getRow(ctx, tx, assignRowID(repo, rec.Change))
		if err != nil {
			return err
		}
		if cur.version() != schedHeld.version() || curAssign.version() != assignHeld.version() {
			return fmt.Errorf("%w: the union schedule or the assignment moved since it was read", store.ErrConflict)
		}
		if rerr := s.refuseRewound(ctx, tx, repo, sched); rerr != nil {
			return rerr
		}
		if hit.seq > sched.Seq {
			return fmt.Errorf("%w: the expand train %d is beyond the schedule at %d", ErrCorrupt, hit.seq, sched.Seq)
		}
		er, eheld, ok, err := s.readExpandRow(ctx, tx, repo, rec.ExpandMerge)
		if err != nil {
			return err
		}
		switch {
		case !ok:
			row := expandRow{V: payloadVersion, Merge: rec.ExpandMerge, Seq: hit.seq, Train: hit.train, Manifest: hit.exact}
			if perr := putRow(ctx, tx, expandRowID(repo, rec.ExpandMerge), repo, row, eheld); perr != nil {
				return perr
			}
		case er.Seq != hit.seq:
			return fmt.Errorf("%w: the expand merge was bound to another train meanwhile", store.ErrConflict)
		case er.Manifest != hit.exact:
			return fmt.Errorf("%w: the expand row of %s does not agree with train %d", ErrCorrupt, rec.ExpandMerge, hit.seq)
		}
		if ierr := s.indexAssignment(ctx, tx, repo, seq, rec); ierr != nil {
			return ierr
		}
		sched.ContractAssignments = slices.DeleteFunc(sched.ContractAssignments, func(a assignment) bool { return a.Change == rec.Change })
		sched.ContractAssignments = append(sched.ContractAssignments, assignment{
			Change: rec.Change, ExpandMerge: rec.ExpandMerge, ExpandTrain: rec.ExpandTrain, Train: rec.Train,
		})
		if n := len(sched.ContractAssignments) - MaxAssignments; n > 0 {
			sched.ContractAssignments = slices.Clone(sched.ContractAssignments[n:])
		}
		// A change has one expand merge, so its unresolved entries for any merge are dropped: a leftover would force
		// every later train to contain that merge and would hold a MaxExpand slot. Its resolved entry for the assigned
		// merge is dropped too, because this transaction writes that merge's expand row (above, when it is missing),
		// and that row is the durable evidence. Its resolved entries for other merges stay: they are the evidence
		// resolvedExpand reads and the ErrCorrupt tripwire for a lost expand row.
		sched.ExpandPending = slices.DeleteFunc(sched.ExpandPending, func(e expandEntry) bool {
			return e.Change == rec.Change && (e.Train == "" || e.ExpandMerge == rec.ExpandMerge)
		})
		sched.normalize()
		sched.V = payloadVersion
		if perr := putRow(ctx, tx, scheduleRowID(repo), repo, sched, cur); perr != nil {
			return perr
		}
		if perr := putRow(ctx, tx, assignRowID(repo, rec.Change), repo, rec, curAssign); perr != nil {
			return perr
		}
		return s.appendAssigned(ctx, tx, repo, rec, hit.exact, replaced)
	})
}

// indexAssignment lists the change in its train's durable assignment index, if it is not listed, and refuses it with
// [ErrContractTrainFull] when the index is full. It runs after the schedule row is read: that is the lock order.
func (s *Service) indexAssignment(ctx context.Context, tx store.Txn, repo forge.RepoID, seq int, rec assignRow) error {
	idx, held, found, err := s.readTrainAssignRow(ctx, tx, repo, seq)
	if err != nil {
		return err
	}
	pos, listed := slices.BinarySearch(idx.Changes, rec.Change)
	if listed {
		return nil
	}
	if len(idx.Changes) >= MaxTrainAssignments {
		return ErrContractTrainFull
	}
	if !found {
		idx = trainAssignRow{V: payloadVersion, Train: rec.Train}
	}
	idx.Changes = slices.Insert(idx.Changes, pos, rec.Change)
	return putRow(ctx, tx, trainAssignRowID(repo, seq), repo, idx, held)
}

// appendAssigned appends the audit record of an assignment.
func (s *Service) appendAssigned(ctx context.Context, tx store.Txn, repo forge.RepoID, rec assignRow, manifest, replaced string) error {
	attrs := map[string]string{
		"change": rec.Change, "expand_merge": rec.ExpandMerge, "expand_train": rec.ExpandTrain, attrTrain: rec.Train, "manifest": manifest,
	}
	if replaced != "" {
		attrs["replaced_train"] = replaced
	}
	record := audit.Record{
		Actor:           s.actor(),
		TemplateVersion: s.cfg.BuildVersion,
		Subject:         audit.Subject{Kind: audit.SubjectTrain, Repo: string(repo), ID: "contract:" + rec.Change},
		Action:          audit.ActionStateTransition,
		Target:          "contract-train-assigned",
		Outcome:         "ok",
		Attrs:           attrs,
	}
	if _, err := tx.Append(ctx, record); err != nil {
		return fmt.Errorf("append union record: %w", err)
	}
	return nil
}

// queueExpand queues the expand merge for the next train, once, and says it is not qualified yet.
func (s *Service) queueExpand(ctx context.Context, repo forge.RepoID, sched scheduleRow, held heldRow, change, merge string) error {
	// The latest request for a change wins, and queueExpand runs only when no assignment stands.
	before := len(sched.ExpandPending)
	sched.ExpandPending = slices.DeleteFunc(sched.ExpandPending, func(e expandEntry) bool {
		return e.Change == change && e.Train == "" && e.ExpandMerge != merge
	})
	dropped := len(sched.ExpandPending) != before
	if slices.ContainsFunc(sched.ExpandPending, func(e expandEntry) bool { return e.Change == change && e.ExpandMerge == merge }) {
		if !dropped {
			return ErrExpandNotQualified
		}
		if err := s.writeSchedule(ctx, repo, sched, held); err != nil {
			return err
		}
		return ErrExpandNotQualified
	}
	if sched.unresolvedExpand() >= s.cfg.MaxExpand {
		return ErrExpandFull
	}
	sched.ExpandPending = append(sched.ExpandPending, expandEntry{Change: change, ExpandMerge: merge})
	sched.capResolved()
	if err := s.writeSchedule(ctx, repo, sched, held); err != nil {
		return err
	}
	return ErrExpandNotQualified
}

// writeSchedule puts the schedule row in its own transaction if it is still as read.
func (s *Service) writeSchedule(ctx context.Context, repo forge.RepoID, sched scheduleRow, read heldRow) error {
	return s.d.Store.Tx(ctx, func(ctx context.Context, tx store.Txn) error {
		held, err := getRow(ctx, tx, scheduleRowID(repo))
		if err != nil {
			return err
		}
		if held.version() != read.version() {
			return fmt.Errorf("%w: the union schedule moved since it was read", store.ErrConflict)
		}
		sched.normalize()
		sched.V = payloadVersion
		return putRow(ctx, tx, scheduleRowID(repo), repo, sched, held)
	})
}

// ExpandEvidence is the lookup nonswitch needs for a contract-phase change (PIP-9): the qualified train that contains
// the expand change's merge, and the manifest that train qualified. expandPR is the expand pull request of the
// contract's own approved plan, as Verify chose it (verify.NonswitchRequest.ExpandPR), never the adapter's own choice.
// The record and the merge are Verify's stored pass record of that pull request ([Service.AssignContractTrain] says
// what is checked), and the evidence's Seq is the train's sequence number, for the evaluator's ordering check.
//
// The train is the one in the merge's durable expand row; failing that, the oldest qualified train of the index that
// contains it, which is then bound for good: the first hit is the answer from then on, however many trains qualify
// after it and whatever the index still holds. Every path loads the train through [Service.loadTrain] and asks the
// forge whether it contains the merge, at the manifest's exact source. A bound train the forge does not confirm is
// [ErrExpandUnproven], which is retryable. A blocked train, a probe or a replacement that contains the merge is not
// evidence. With none, Train is empty and Qualified false, and nonswitch stays pending.
//
// Every error returns the zero value. [ErrExpandNotMerged] means Verify has not recorded the expand merge yet: a
// NonswitchInputs adapter must treat it as no expand evidence (a nil Expand, so nonswitch reports Pending and asks to
// ship the expand in a train), not as a read failure, while still bounding how long it waits on a PR that cannot
// merge. [ErrExpandRecordMissing] (which also covers a damaged stored record) and [ErrExpandMergeUnbound] are final. Nothing is written for any of them.
func (s *Service) ExpandEvidence(ctx context.Context, repo forge.RepoID, expandPR int) (nonswitch.ExpandEvidence, error) {
	rec, mergeSHA, err := s.expandRecord(ctx, repo, expandPR)
	if err != nil {
		return nonswitch.ExpandEvidence{}, err
	}
	ev := nonswitch.ExpandEvidence{Record: rec, MergeSHA: mergeSHA}
	for range maxAssignTries {
		var sched scheduleRow
		if err := s.d.Store.Tx(ctx, func(ctx context.Context, tx store.Txn) error {
			held, gerr := getRow(ctx, tx, scheduleRowID(repo))
			if gerr != nil {
				return gerr
			}
			sched, gerr = s.decodeSchedule(held, repo)
			return gerr
		}); err != nil {
			return nonswitch.ExpandEvidence{}, err
		}
		hit, found, fromRow, err := s.expandOf(ctx, repo, sched, mergeSHA)
		if err != nil {
			return nonswitch.ExpandEvidence{}, err
		}
		if !found {
			if sched.resolvedExpand(mergeSHA) {
				return nonswitch.ExpandEvidence{}, fmt.Errorf("%w: the expand queue resolved %s but its expand row is missing", ErrCorrupt, mergeSHA)
			}
			return ev, nil
		}
		if !fromRow {
			if _, err = s.persistExpand(ctx, repo, mergeSHA, hit); errors.Is(err, errExpandBound) || errors.Is(err, store.ErrConflict) {
				continue
			} else if err != nil {
				return nonswitch.ExpandEvidence{}, err
			}
		}
		ev.Train, ev.Qualification, ev.Qualified, ev.Seq = hit.train, hit.exact, true, hit.seq
		return ev, nil
	}
	return nonswitch.ExpandEvidence{}, fmt.Errorf("bind an expand merge: %w", store.ErrConflict)
}

// resolvedExpand says whether the expand queue holds a resolved entry for the merge. The re-read that resolves an entry
// writes the expand row in the same transaction, so a resolved entry with no row is damage (PIP-9).
func (r *scheduleRow) resolvedExpand(merge string) bool {
	return slices.ContainsFunc(r.ExpandPending, func(e expandEntry) bool { return e.ExpandMerge == merge && e.Train != "" })
}
