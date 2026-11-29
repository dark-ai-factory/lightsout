// Copyright 2026 The Lightsout Authors
// SPDX-License-Identifier: Apache-2.0

package union

import (
	"context"
	"errors"
	"fmt"
	"slices"

	"github.com/elliott-davis/lightsout/internal/forge"
	"github.com/elliott-davis/lightsout/internal/nonswitch"
	"github.com/elliott-davis/lightsout/internal/store"
)

// Errors of the expand and contract handoff (PIP-9).
var (
	// ErrExpandNotQualified means the expand merge is not in a qualified train yet. It is queued: the next train
	// carries it, and asking again after that train qualified assigns the contract train.
	ErrExpandNotQualified = errors.New("union: the expand merge is not in a qualified train")
	// ErrExpandFull means [Config.MaxExpand] expand merges are already waiting.
	ErrExpandFull = errors.New("union: the expand queue is full")
)

// maxAssignTries is how often an assignment is tried again when the schedule moved under it.
const maxAssignTries = 3

// qualifiedTrainOf finds the earliest finished qualified train, oldest first, whose candidate contains the commit.
// It asks the ancestry port, so it must run outside a transaction.
func (s *Service) qualifiedTrainOf(ctx context.Context, repo forge.RepoID, sched scheduleRow, merge string) (finishedEntry, bool, error) {
	for i := range sched.Finished {
		f := &sched.Finished[i]
		if f.Verdict != stateQualified || f.Kind != "" {
			continue
		}
		ok, err := s.d.Ancestry.Contains(ctx, repo, merge, f.Candidate)
		if err != nil {
			return finishedEntry{}, false, fmt.Errorf("check the ancestry of an expand merge: %w", err)
		}
		if ok {
			return *f, true, nil
		}
	}
	return finishedEntry{}, false, nil
}

// AssignContractTrain assigns the contract-phase change to a train strictly later than the qualified train that
// contains its expand merge (PIP-9). It returns the train's ID. The assignment is the next sequence number after every
// train, finished or running, so no train holds both phases; it is recorded and idempotent by change. When the expand
// merge is not in a qualified train yet, including while it is in a running one, the merge is queued for the next
// train and the error is [ErrExpandNotQualified].
func (s *Service) AssignContractTrain(ctx context.Context, repo forge.RepoID, change, expandMergeSHA string) (string, error) {
	if !validID(change) || !commitSHA.MatchString(expandMergeSHA) {
		return "", errors.New("union: a change ID and a full expand merge commit are required")
	}
	for range maxAssignTries {
		train, err := s.assignOnce(ctx, repo, change, expandMergeSHA)
		if !errors.Is(err, store.ErrConflict) {
			return train, err
		}
	}
	return "", fmt.Errorf("assign a contract train: %w", store.ErrConflict)
}

func (s *Service) assignOnce(ctx context.Context, repo forge.RepoID, change, merge string) (string, error) {
	var held heldRow
	var sched scheduleRow
	err := s.d.Store.Tx(ctx, func(ctx context.Context, tx store.Txn) error {
		var gerr error
		if held, gerr = getRow(ctx, tx, scheduleRowID(repo)); gerr != nil {
			return gerr
		}
		sched, gerr = s.decodeSchedule(held, repo)
		return gerr
	})
	if err != nil {
		return "", err
	}
	if train, ok, aerr := s.existing(ctx, repo, sched, change, merge); aerr != nil || ok {
		return train, aerr
	}
	expand, found, err := s.expandTrain(ctx, repo, sched, change, merge)
	if err != nil {
		return "", err
	}
	if !found {
		return "", s.queueExpand(ctx, repo, sched, held, change, merge)
	}
	train := trainName(repo, sched.Seq+1)
	rec := assignment{Change: change, ExpandMerge: merge, ExpandTrain: expand.ID, Train: train}
	sched.ContractAssignments = slices.DeleteFunc(sched.ContractAssignments, func(a assignment) bool { return a.Change == change })
	sched.ContractAssignments = append(sched.ContractAssignments, rec)
	if n := len(sched.ContractAssignments) - MaxAssignments; n > 0 {
		sched.ContractAssignments = slices.Clone(sched.ContractAssignments[n:])
	}
	sched.ExpandPending = slices.DeleteFunc(sched.ExpandPending, func(e expandEntry) bool { return e.Change == change && e.ExpandMerge == merge })
	if werr := s.writeSchedule(ctx, repo, sched, held); werr != nil {
		return "", werr
	}
	return train, nil
}

// existing returns the change's recorded assignment when it still stands: its train is still to come, or ran. One that
// was skipped or aborted can never hold the change, so the change is assigned again.
func (s *Service) existing(ctx context.Context, repo forge.RepoID, sched scheduleRow, change, merge string) (string, bool, error) {
	i := slices.IndexFunc(sched.ContractAssignments, func(a assignment) bool { return a.Change == change })
	if i < 0 {
		return "", false, nil
	}
	a := sched.ContractAssignments[i]
	if a.ExpandMerge != merge {
		return "", false, errors.New("union: the change is assigned for another expand merge")
	}
	seq, ok := seqOf(repo, a.Train)
	if !ok {
		return "", false, nil
	}
	if seq > sched.Seq {
		return a.Train, true, nil
	}
	row, err := s.readTrainRow(ctx, repo, seq)
	if err != nil {
		return "", false, err
	}
	// A probe or a replacement does not hold the change either: it is assigned again, to a train of its own.
	return a.Train, row.State != stateSkipped && row.State != stateAborted && row.Kind == "", nil
}

// expandTrain finds the qualified train that contains the expand merge: the index, oldest first, then the queue entry
// a train resolved when the index no longer reaches it. A resolved entry is checked against its train row, read by
// sequence number: the index is a cache and the train may be gone from it.
func (s *Service) expandTrain(ctx context.Context, repo forge.RepoID, sched scheduleRow, change, merge string) (finishedEntry, bool, error) {
	fin, found, err := s.qualifiedTrainOf(ctx, repo, sched, merge)
	if err != nil || found {
		return fin, found, err
	}
	for i := range sched.ExpandPending {
		e := &sched.ExpandPending[i]
		if e.Change != change || e.ExpandMerge != merge || e.Train == "" {
			continue
		}
		if fin, found, err = s.qualifiedTrainRow(ctx, repo, e.Train); err != nil || found {
			return fin, found, err
		}
	}
	return finishedEntry{}, false, nil
}

// qualifiedTrainRow reads the train row of a train ID and returns it as a finished entry when the train qualified.
func (s *Service) qualifiedTrainRow(ctx context.Context, repo forge.RepoID, train string) (finishedEntry, bool, error) {
	seq, ok := seqOf(repo, train)
	if !ok {
		return finishedEntry{}, false, fmt.Errorf("%w: %q", ErrUnknownTrain, train)
	}
	var row trainRow
	err := s.d.Store.Tx(ctx, func(ctx context.Context, tx store.Txn) error {
		var gerr error
		row, gerr = s.loadTrainRow(ctx, tx, repo, seq)
		return gerr
	})
	if err != nil || row.State != stateQualified || row.Kind != "" {
		// A probe or a replacement is no evidence of an expand: only a train of the queue's own work is.
		return finishedEntry{}, false, err
	}
	return finishedEntry{ID: row.ID, Seq: row.Seq, Candidate: row.Candidate.SHA, Verdict: row.State, Exact: row.Legs["exact"]}, true, nil
}

// queueExpand queues the expand merge for the next train, once, and says it is not qualified yet.
func (s *Service) queueExpand(ctx context.Context, repo forge.RepoID, sched scheduleRow, held heldRow, change, merge string) error {
	if slices.ContainsFunc(sched.ExpandPending, func(e expandEntry) bool { return e.Change == change && e.ExpandMerge == merge }) {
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

// stateOf is the state of the train row of the sequence number.
func (s *Service) stateOf(ctx context.Context, repo forge.RepoID, seq int) (string, error) {
	var state string
	err := s.d.Store.Tx(ctx, func(ctx context.Context, tx store.Txn) error {
		row, gerr := s.loadTrainRow(ctx, tx, repo, seq)
		state = row.State
		return gerr
	})
	return state, err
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

// ExpandEvidence is the lookup nonswitch needs for a contract-phase change (PIP-9): the earliest qualified train
// that contains the expand change's merge, and the manifest that train qualified. A blocked train that contains the
// merge is not evidence. With none, Train is empty, and nonswitch stays pending.
func (s *Service) ExpandEvidence(ctx context.Context, repo forge.RepoID, rec nonswitch.Record, mergeSHA string) (nonswitch.ExpandEvidence, error) {
	ev := nonswitch.ExpandEvidence{Record: rec, MergeSHA: mergeSHA}
	if !commitSHA.MatchString(mergeSHA) {
		return ev, errors.New("union: a full expand merge commit is required")
	}
	var sched scheduleRow
	if err := s.d.Store.Tx(ctx, func(ctx context.Context, tx store.Txn) error {
		held, gerr := getRow(ctx, tx, scheduleRowID(repo))
		if gerr != nil {
			return gerr
		}
		sched, gerr = s.decodeSchedule(held, repo)
		return gerr
	}); err != nil {
		return ev, err
	}
	fin, found, err := s.qualifiedTrainOf(ctx, repo, sched, mergeSHA)
	if err != nil {
		return ev, err
	}
	// The index reaches the last [MaxFinished] trains. A merge a train resolved is found by its train row: through the
	// queue while it waits, and through the contract assignment after.
	for i := 0; err == nil && !found && i < len(sched.ExpandPending); i++ {
		if e := &sched.ExpandPending[i]; e.ExpandMerge == mergeSHA && e.Train != "" {
			fin, found, err = s.qualifiedTrainRow(ctx, repo, e.Train)
		}
	}
	for i := 0; err == nil && !found && i < len(sched.ContractAssignments); i++ {
		if a := &sched.ContractAssignments[i]; a.ExpandMerge == mergeSHA {
			fin, found, err = s.qualifiedTrainRow(ctx, repo, a.ExpandTrain)
		}
	}
	if err != nil || !found {
		return ev, err
	}
	exact, err := s.exactOf(ctx, repo, fin)
	if err != nil {
		return ev, err
	}
	ev.Train, ev.Qualification, ev.Qualified = fin.ID, exact, true
	return ev, nil
}
