// Copyright 2026 The Lightsout Authors
// SPDX-License-Identifier: Apache-2.0

package acceptance

import (
	"crypto/sha256"
	"encoding/hex"
	"strconv"
	"strings"

	"github.com/elliott-davis/lightsout/internal/forge"
	"github.com/elliott-davis/lightsout/internal/holdout"
	"github.com/elliott-davis/lightsout/internal/intake"
)

// Domains of the digests of a runner-unavailable block. Each digest starts with its own, so no two kinds can collide.
const (
	domainRunnerBlock      = "lightsout/acceptance/runner-block/v1\n"
	domainRunnerBlockNever = "lightsout/acceptance/runner-block-never/v1\n"
)

// blockRevision is the revision an operator's clear names: 64 lowercase hex digits of the SHA-256 over the domain line
// and the length-prefixed feature node, repository, issue number, run ID and attempt of the block. It is public data
// only. A new block (another run, or the same run blocked again at a later attempt) has another revision, so a clear
// for an earlier block is stale (SEC-10, NFR-5).
func blockRevision(node string, repo forge.RepoID, issue int, b runnerBlock) string {
	var s strings.Builder
	s.WriteString(domainRunnerBlock)
	lp(&s, node)
	lp(&s, string(repo))
	lp(&s, strconv.Itoa(issue))
	lp(&s, b.RunID)
	lp(&s, strconv.Itoa(b.Attempt))
	sum := sha256.Sum256([]byte(s.String()))
	return hex.EncodeToString(sum[:])
}

// differentBlockRevision is a revision that is not claimed. A clear that does not stand is checked against it, so the
// check fails as stale whatever the command carries: the real block revision is derivable from public data and must
// never be the one a grant is made for when there is nothing to clear.
func differentBlockRevision(node, claimed string) string {
	for i := 0; ; i++ {
		var s strings.Builder
		s.WriteString(domainRunnerBlockNever)
		lp(&s, node)
		lp(&s, strconv.Itoa(i))
		sum := sha256.Sum256([]byte(s.String()))
		if r := hex.EncodeToString(sum[:]); r != claimed {
			return r
		}
	}
}

// liveConfirms says the live intent is the plan view's: the view names an intent, nothing is pending and the approved
// revision is the view's (INT-9, SEC-10).
func liveConfirms(live holdout.IntentState, view intake.PlanView) bool {
	return view.Intent != nil && !live.Pending && live.Approved == view.Intent.Revision
}

// liftRunnerBlock takes the feature out of a runner-unavailable block, for the automatic lift (kind
// [liftRunnerHealthy]) and the operator's clear ([liftOperatorClear]). An undecided run is abandoned and archived, so
// the next pass starts a new one with the next sequence number; the repairs charged stay as they are (a repair-cap
// budget is only reset by an intent change). It freezes the note the lifted receipt is rendered from (its Repairs and Limit settle later) and returns the
// state the feature left. The caller checks everything that justifies the lift.
func (f *featureRow) liftRunnerBlock(kind string) (from string) {
	from = f.State
	attempted := 0
	if f.RunnerBlock != nil {
		attempted = f.RunnerBlock.Repairs
	}
	if f.Current != nil && f.Current.Verdict == verdictRunning {
		f.Current.Verdict = verdictAbandoned
	}
	f.archive()
	f.State, f.WaitReason = stateWaiting, ""
	if kind == liftOperatorClear {
		f.RunnerLifts = 0
	} else {
		f.RunnerLifts++
	}
	blockRun := ""
	if f.RunnerBlock != nil {
		blockRun = f.RunnerBlock.RunID
	}
	f.Lifted = &liftNote{
		Kind: kind, BlockRun: blockRun, Attempted: attempted, // Repairs and Limit settle in a later pass
	}
	f.RunnerBlock = nil
	return from
}
