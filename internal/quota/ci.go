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

// RefundFailedError says a push was refused, so its CI trigger never happened, but the refund of the charge failed.
// It unwraps to the push error only, so [forge.IsPushRefusal] stays true for it. The charge stays until its lease ends.
type RefundFailedError struct {
	// Push is the push's refusal.
	Push error
	// Refund is why the refund failed.
	Refund error
}

func (e *RefundFailedError) Error() string {
	return fmt.Sprintf("%v (and the charge could not be refunded: %v)", e.Push, e.Refund)
}

// Unwrap returns the push's refusal only.
func (e *RefundFailedError) Unwrap() error { return e.Push }

// Push charges the trigger, then pushes. A charge that fails (queued, rate limited, or an error) is returned and
// nothing is pushed. A push that [forge.IsPushRefusal] proves caused no ref transition is refunded, and when the
// refund fails the push's error is returned inside a [RefundFailedError]. Any other failure keeps the charge: a
// joined error, an [forge.UnresolvedPushError], a context error or an unknown error may hide a push that reached the
// forge, so the limit fails closed, and the slot expires after CIRunLease.
func (p *CIPusher) Push(ctx context.Context, parent string, change forge.Change) (string, error) {
	grant, err := p.q.ChargeCIRun(ctx, p.run)
	if err != nil {
		return "", err
	}
	sha, perr := p.inner.Push(ctx, parent, change)
	if perr == nil {
		return sha, nil
	}
	if !forge.IsPushRefusal(perr) {
		return "", perr
	}
	rctx, cancel := context.WithTimeout(context.WithoutCancel(ctx), p.detachTimeout)
	defer cancel()
	if rerr := p.q.RefundCIRun(rctx, grant); rerr != nil {
		return "", &RefundFailedError{Push: perr, Refund: fmt.Errorf("refund ci run: %w", rerr)}
	}
	return "", perr
}
