// Copyright 2026 The Lightsout Authors
// SPDX-License-Identifier: Apache-2.0

package union

import (
	"context"
	"errors"
	"fmt"

	"github.com/elliott-davis/lightsout/internal/acceptance"
	"github.com/elliott-davis/lightsout/internal/forge"
	"github.com/elliott-davis/lightsout/internal/store"
)

// ErrPendingFull means the schedule holds [Config.MaxPending] accepted features and cannot take another. It wraps
// [acceptance.ErrObserverDeferred], so the pass is deferred and recorded after a train drains the queue.
var ErrPendingFull = fmt.Errorf("union: the pending queue is full: %w", acceptance.ErrObserverDeferred)

var _ acceptance.PassObserver = (*Service)(nil)

// FeaturePassed records a feature whose Acceptance passed for good, in the transaction that records the pass (PIP-3,
// PIP-11). It upserts the feature by node: the same run is a no-op, and a new run makes the feature newly accepted
// again. It does no external I/O and pages nobody: a full queue is paged from [Service.RereadTrain]. At the
// limit it returns [ErrPendingFull] and writes nothing.
func (s *Service) FeaturePassed(ctx context.Context, tx store.Txn, p acceptance.PassObservation) error {
	if !validID(p.Node) || !validID(p.RunID) || p.Number < 1 || p.Repo == "" {
		return errors.New("union: a pass observation needs a repository, a feature node and run ID, and an issue number")
	}
	held, err := getRow(ctx, tx, scheduleRowID(p.Repo))
	if err != nil {
		return err
	}
	sched, err := s.decodeSchedule(held, p.Repo)
	if err != nil {
		return err
	}
	// A pass of the run a recovery ejected the feature under is not a new pass: the feature joins again only under a new
	// run (REC-1).
	fheld, err := getRow(ctx, tx, featureRowID(p.Repo, p.Node))
	if err != nil {
		return err
	}
	if fheld.exists {
		fr, ferr := decodeFeatureRow(fheld, p.Node)
		if ferr != nil {
			return ferr
		}
		if fr.Ejected && fr.RunID == p.RunID {
			return nil
		}
	}
	if i := sched.pendingIndex(p.Node); i >= 0 {
		e := &sched.Pending[i]
		if e.RunID == p.RunID && e.Number == p.Number {
			return nil
		}
		e.Number, e.RunID, e.Train, e.AcceptedAt, e.Finished = p.Number, p.RunID, "", s.now(), 0
	} else {
		if len(sched.Pending) >= s.cfg.MaxPending {
			return ErrPendingFull
		}
		sched.Pending = append(sched.Pending, pendingEntry{Node: p.Node, Number: p.Number, RunID: p.RunID, AcceptedAt: s.now()})
	}
	return putRow(ctx, tx, scheduleRowID(p.Repo), p.Repo, sched, held)
}

// validID reports whether s is usable as a node or run ID in a row: 1 to maxID bytes of the JSON-plain charset (see
// [jsonPlain]), with no space.
func validID(s string) bool {
	if s == "" || len(s) > maxID {
		return false
	}
	for i := range len(s) {
		if s[i] == ' ' || !jsonPlain(s[i]) {
			return false
		}
	}
	return true
}

// decodeFeatureRow decodes a feature's durable row and checks it names the node.
func decodeFeatureRow(h heldRow, node string) (featureRow, error) {
	var fr featureRow
	if err := decodeStrict(h.row.Payload, &fr); err != nil || fr.V != payloadVersion || fr.Node != node || fr.Seq < 1 {
		return featureRow{}, fmt.Errorf("%w: row %s is damaged", ErrCorrupt, h.row.ID)
	}
	return fr, nil
}

// ejectedRun reports whether a recovery ejected the feature under this run of its Acceptance.
func (s *Service) ejectedRun(ctx context.Context, repo forge.RepoID, node, run string) (bool, error) {
	ejected := false
	err := s.d.Store.Tx(ctx, func(ctx context.Context, tx store.Txn) error {
		held, err := getRow(ctx, tx, featureRowID(repo, node))
		if err != nil || !held.exists {
			return err
		}
		fr, derr := decodeFeatureRow(held, node)
		if derr != nil {
			return derr
		}
		ejected = fr.Ejected && fr.RunID == run
		return nil
	})
	if err != nil {
		return false, fmt.Errorf("read the feature's last verdict: %w", err)
	}
	return ejected, nil
}
