// Copyright 2026 The Lightsout Authors
// SPDX-License-Identifier: Apache-2.0

package quota

import (
	"context"
	"errors"
	"fmt"
	"time"

	"github.com/elliott-davis/lightsout/internal/forge"
)

// CIPusher wraps a [forge.BranchPusher] so that every push, which triggers CI, is counted against the change's
// hourly limit (COST-3) and takes a CI-run slot of the team that pays for the repo (COST-2).
//
// It is for agent-origin pushes: WI-30 must route agent pushes through it. A pusher is bound to one factory change,
// so the limit is per (repo ID, change). A CI-run slot is held until its lease (CIRunLease) ends: WI-18 adds
// ReleaseCIRun, fenced by the pushed head SHA, to free it when the run finishes. A merge_group run takes a COST-2 slot
// at MergeQueue.Enqueue, in a follow-up.
//
// Interim COST-2 gap: later pushes of the same change share one slot (Live++), and with no run-completion signal one
// change can have up to ciRunsPerPRPerHour gate-of-record runs in flight on one CI-run slot. WI-18 must add
// ReleaseCIRun and per-run slot accounting, and WI-30 must not land before it.
type CIPusher struct {
	q             *Quota
	inner         forge.BranchPusher
	run           CIRun
	detachTimeout time.Duration
}

var _ forge.BranchPusher = (*CIPusher)(nil)

// NewCIPusher returns a pusher for run. detachTimeout bounds a refund that must finish after the caller's context
// is gone; it must be positive.
func NewCIPusher(q *Quota, inner forge.BranchPusher, run CIRun, detachTimeout time.Duration) (*CIPusher, error) {
	switch {
	case q == nil:
		return nil, errors.New("new ci pusher: nil quota")
	case inner == nil:
		return nil, errors.New("new ci pusher: nil pusher")
	case detachTimeout <= 0:
		return nil, errors.New("new ci pusher: detach timeout must be positive")
	}
	if err := validRun(run); err != nil {
		return nil, fmt.Errorf("new ci pusher: %w", err)
	}
	return &CIPusher{q: q, inner: inner, run: run, detachTimeout: detachTimeout}, nil
}

// definitive are the failures of a push that wrote nothing, so the CI trigger it was charged for never happened.
var definitive = []error{forge.ErrConflict, forge.ErrForbidden, forge.ErrInvalid, forge.ErrTooLarge, forge.ErrSymlink, forge.ErrNotFound, forge.ErrUnsupported}

// Push charges the trigger, then pushes. A charge that fails (queued, rate limited, or an error) is returned and
// nothing is pushed. A push that failed definitively is refunded, and the refund's error is joined to the push's.
// Any other failure keeps both charges: the push may have reached the forge, so the limit fails closed, and the slot
// expires after CIRunLease.
func (p *CIPusher) Push(ctx context.Context, parent string, change forge.Change) (string, error) {
	grant, err := p.q.ChargeCIRun(ctx, p.run)
	if err != nil {
		return "", err
	}
	sha, perr := p.inner.Push(ctx, parent, change)
	if perr == nil {
		return sha, nil
	}
	if !isDefinitive(perr) {
		return "", perr
	}
	rctx, cancel := context.WithTimeout(context.WithoutCancel(ctx), p.detachTimeout)
	defer cancel()
	if rerr := p.q.RefundCIRun(rctx, grant); rerr != nil {
		return "", errors.Join(perr, fmt.Errorf("refund ci run: %w", rerr))
	}
	return "", perr
}

// isDefinitive reports whether err proves the push wrote nothing. A context error never does, even beside a definitive
// sentinel: the push may have reached the forge, so the charge stays (COST-3 fails closed).
func isDefinitive(err error) bool {
	if errors.Is(err, context.Canceled) || errors.Is(err, context.DeadlineExceeded) {
		return false
	}
	for _, d := range definitive {
		if errors.Is(err, d) {
			return true
		}
	}
	return false
}
