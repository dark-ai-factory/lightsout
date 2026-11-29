// Copyright 2026 The Lightsout Authors
// SPDX-License-Identifier: Apache-2.0

package union

import (
	"context"
	"errors"
	"fmt"
	"slices"

	"github.com/elliott-davis/lightsout/internal/forge"
	"github.com/elliott-davis/lightsout/internal/loop"
	"github.com/elliott-davis/lightsout/internal/store"
	"github.com/elliott-davis/lightsout/internal/switches"
)

// exactOf reads and decodes the exact manifest row of a finished train, and returns its ID. It is read again from
// the row, never taken from the schedule's index alone: a damaged row is an error (FLG-3).
func (s *Service) exactOf(ctx context.Context, repo forge.RepoID, fin finishedEntry) (string, error) {
	var id string
	err := s.d.Store.Tx(ctx, func(ctx context.Context, tx store.Txn) error {
		m, merr := readManifest(ctx, tx, repo, fin.Exact)
		if merr != nil {
			return merr
		}
		id = m.ID()
		return nil
	})
	return id, err
}

// Qualified reports whether the manifest was the exact configuration of a qualified train (PIP-5). Only an exact
// manifest counts: a configuration that no train tested, such as one feature alone when only the mix was run, is
// not qualified. It is read from the durable row of the manifest, written by the train that qualified it, and
// checked against that train's row and the manifest row, which are read and decoded again: the answer does not
// depend on the schedule's index of finished trains (FLG-3). It is a historical fact about a finished train: it does
// not recheck the active policy revision or the current Acceptance run, so any activation path (PIP-6) must recheck the
// pinned inputs at execution time (PIP-14, SEC-10).
func (s *Service) Qualified(ctx context.Context, repo forge.RepoID, manifestID string) (bool, error) {
	if !sha256Ref.MatchString(manifestID) {
		return false, nil
	}
	ok := false
	err := s.d.Store.Tx(ctx, func(ctx context.Context, tx store.Txn) error {
		held, err := getRow(ctx, tx, qualRowID(repo, manifestID))
		if err != nil || !held.exists {
			return err
		}
		var q qualRow
		if derr := decodeStrict(held.row.Payload, &q); derr != nil || q.V != payloadVersion || q.Manifest != manifestID || q.Seq < 1 {
			return fmt.Errorf("%w: row %s is damaged", ErrCorrupt, held.row.ID)
		}
		row, err := s.loadTrainRow(ctx, tx, repo, q.Seq)
		if err != nil {
			return err
		}
		if row.State != stateQualified || row.Legs["exact"] != manifestID {
			return fmt.Errorf("%w: train %d is not the qualified train of manifest %s", ErrCorrupt, q.Seq, manifestID)
		}
		m, err := readManifest(ctx, tx, repo, manifestID)
		if err != nil {
			return err
		}
		ok = m.ID() == manifestID
		return nil
	})
	return ok, err
}

// SwitchQualification is the qualification of a feature's switch from the latest finished train that carried the
// feature (FLG-3, PIP-5): union-qualified with the exact manifest when that train qualified the feature, or
// union-blocked when it was blocked. A feature no train carried, or one a qualified train carried but did not qualify
// (no qualified leg set its switch on, or its Acceptance no longer stood), has no Union qualification: the zero value,
// which is "none". It is read from the feature's durable row and the train row, not from the schedule's index. Like
// [Service.Qualified] it is a historical fact about a finished train and does not recheck the active policy revision or
// the current Acceptance run: any activation path (PIP-6) must recheck the pinned inputs at execution time (PIP-14,
// SEC-10).
func (s *Service) SwitchQualification(ctx context.Context, repo forge.RepoID, node string) (switches.Qualification, error) {
	var out switches.Qualification
	if !validID(node) {
		return out, nil
	}
	err := s.d.Store.Tx(ctx, func(ctx context.Context, tx store.Txn) error {
		held, err := getRow(ctx, tx, featureRowID(repo, node))
		if err != nil || !held.exists {
			return err
		}
		var fr featureRow
		if derr := decodeStrict(held.row.Payload, &fr); derr != nil || fr.V != payloadVersion || fr.Node != node || fr.Seq < 1 {
			return fmt.Errorf("%w: row %s is damaged", ErrCorrupt, held.row.ID)
		}
		row, err := s.loadTrainRow(ctx, tx, repo, fr.Seq)
		if err != nil {
			return err
		}
		i := slices.IndexFunc(row.Features, func(f trainFeature) bool { return f.Node == node })
		if i < 0 || row.State != fr.Verdict || row.Features[i].RunID != fr.RunID || fr.Qualified != slices.Contains(row.QualifiedFeatures, node) {
			return fmt.Errorf("%w: train %d does not agree with the row of the feature it carried", ErrCorrupt, fr.Seq)
		}
		status := switches.QualUnionBlocked
		switch {
		case row.State == stateQualified && !fr.Qualified:
			return nil
		case row.State == stateQualified:
			status = switches.QualUnionQualified
		case row.State != stateBlocked:
			return fmt.Errorf("%w: train %d has unexpected verdict %q", ErrCorrupt, fr.Seq, row.State)
		}
		m, err := readManifest(ctx, tx, repo, row.Legs["exact"])
		if err != nil {
			return err
		}
		out = switches.Qualification{Status: status, AcceptanceRun: fr.RunID, ManifestID: m.ID()}
		return nil
	})
	return out, err
}

// loadTrainRow reads one train row without its manifests.
func (s *Service) loadTrainRow(ctx context.Context, tx store.Txn, repo forge.RepoID, seq int) (trainRow, error) {
	h, err := getRow(ctx, tx, trainRowID(repo, seq))
	if err != nil {
		return trainRow{}, err
	}
	if !h.exists {
		return trainRow{}, fmt.Errorf("%w: train %d has no row", ErrCorrupt, seq)
	}
	return s.decodeTrain(h, repo, seq)
}

// TrainFeatures returns the sorted feature nodes of a train: none for a skipped train, and for an aborted one the
// features it carried, because they shared the CI cost it ran up before it aborted (#120).
func (s *Service) TrainFeatures(ctx context.Context, repo forge.RepoID, trainID string) ([]string, error) {
	seq, ok := seqOf(repo, trainID)
	if !ok {
		return nil, fmt.Errorf("%w: %q", ErrUnknownTrain, trainID)
	}
	out := []string{}
	err := s.d.Store.Tx(ctx, func(ctx context.Context, tx store.Txn) error {
		h, gerr := getRow(ctx, tx, trainRowID(repo, seq))
		if gerr != nil {
			return gerr
		}
		if !h.exists {
			return fmt.Errorf("%w: %q", ErrUnknownTrain, trainID)
		}
		row, gerr := s.decodeTrain(h, repo, seq)
		if gerr != nil {
			return gerr
		}
		for _, f := range row.Features {
			out = append(out, f.Node)
		}
		return nil
	})
	slices.Sort(out)
	return out, err
}

// Task is the poll: it wakes the schedule of each repository that is due, or has none yet. Register it with the loop.
func (s *Service) Task() loop.Task {
	return loop.Task{Name: "union-poll", Every: s.cfg.PollEvery, Run: s.poll}
}

func (s *Service) poll(ctx context.Context) error {
	var errs []error
	for _, name := range s.d.Repos.Repositories() {
		repo := forge.RepoID(name)
		var corrupt error
		err := s.d.Store.Tx(ctx, func(ctx context.Context, tx store.Txn) error {
			held, err := getRow(ctx, tx, scheduleRowID(repo))
			if err != nil {
				return err
			}
			due := true
			if held.exists {
				sched, derr := s.decodeSchedule(held, repo)
				switch {
				case errors.Is(derr, ErrCorrupt):
					// A damaged schedule is rebuilt by the re-read, which stops the line (REC-4): wake it, commit the
					// wake, and report the damage once.
					corrupt = derr
				case derr != nil:
					return derr
				default:
					due = !sched.After.After(s.now())
				}
			}
			if !due {
				return nil
			}
			if err = loop.WantReread(ctx, tx, loop.TrainSubject(s.cfg.Forge, repo)); err != nil {
				return fmt.Errorf("wake union: %w", err)
			}
			return nil
		})
		if err == nil && corrupt != nil {
			err = corrupt
		}
		if err != nil {
			// One repository's failure does not stop the others from being woken.
			errs = append(errs, fmt.Errorf("poll union of %s: %w", repo, err))
		}
	}
	return errors.Join(errs...)
}
