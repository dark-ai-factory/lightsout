// Copyright 2026 The Lightsout Authors
// SPDX-License-Identifier: Apache-2.0

package union

import (
	"context"
	"errors"
	"fmt"
	"slices"
	"strconv"
	"time"

	"github.com/elliott-davis/lightsout/internal/forge"
	"github.com/elliott-davis/lightsout/internal/store"
)

// Reasons the line stops: fixed codes, never text from a repository (REC-4). Each one says what recovery could not do.
const (
	reasonInconclusiveAllOff         = "inconclusive-all-off"
	reasonInconclusiveSwitchesOff    = "inconclusive-switches-off"
	reasonProbeInconclusive          = "probe-inconclusive"
	reasonProbeCap                   = "probe-cap"
	reasonProbeRejected              = "probe-rejected"
	reasonProbeArtifactMissing       = "probe-artifact-missing"
	reasonReplacementFailed          = "replacement-failed"
	reasonReplacementArtifactMissing = "replacement-artifact-missing"
	reasonRecoveryTrainAborted       = "recovery-train-aborted"
	reasonDependencyCycle            = "dependency-cycle"
	reasonCulpritNotDisabled         = "culprit-not-disabled"
	reasonTargetTooLarge             = "target-too-large"
	reasonNoEligibleManifest         = "no-eligible-manifest"
	reasonChangesUnavailable         = "changes-unavailable"
	reasonTooManyChanges             = "too-many-changes"
	reasonNoSuspectChange            = "no-suspect-change"
	reasonEligibleBaseFails          = "eligible-base-fails"
	reasonUnattributedChange         = "unattributed-change"
	reasonFlaggedChange              = "flagged-change-fails-release-defaults"
	reasonChangesInconsistent        = "changes-inconsistent"
	reasonInverseUnavailable         = "inverse-unavailable"
	reasonInverseTimeout             = "inverse-timeout"
	reasonInverseConflictCap         = "inverse-conflict-cap"
	reasonInverseVerifyFailed        = "inverse-verify-failed"
	reasonInverseClosed              = "inverse-closed"
	reasonInverseUnverified          = "inverse-unverified"
	reasonTrainRowDamaged            = "train-row-damaged"
	reasonRecoveryRowDamaged         = "recovery-row-damaged"
	reasonScheduleRewound            = "schedule-rewound"
	reasonScheduleDamaged            = "schedule-damaged"
	// reasonFailureNotReproduced: the confirming run of the configuration at the final bound passed, or failed only
	// search gates the bad run at Hi did not fail, so the bad result that set that bound (the failed train's own, or a
	// search probe's) did not reproduce and nothing is blamed (REC-1, REC-2).
	reasonFailureNotReproduced = "failure-not-reproduced"
	// reasonLoNotReproduced: with Lo > 0, the fresh run of the commit at the passing bound Lo failed a search gate, so
	// the single pass that set Lo did not reproduce, and nothing is reverted. At the base (Lo == 0) a bad passing-bound
	// probe stops with eligible-base-fails instead, as a bad base search probe does (REC-2, P4).
	reasonLoNotReproduced = "pass-not-reproduced"
	// reasonProbeUnrelatedFailure: a probe failed only gates the failed train did not fail, so it says nothing about the
	// search (REC-1, REC-2).
	reasonProbeUnrelatedFailure = "probe-unrelated-failure"
)

// stopReasons are every reason a stop may carry. A schedule row with another is damaged.
var stopReasons = []string{
	reasonInconclusiveAllOff, reasonInconclusiveSwitchesOff, reasonProbeInconclusive, reasonProbeCap, reasonProbeRejected,
	reasonProbeArtifactMissing, reasonReplacementFailed, reasonReplacementArtifactMissing, reasonRecoveryTrainAborted,
	reasonDependencyCycle, reasonCulpritNotDisabled, reasonTargetTooLarge, reasonNoEligibleManifest, reasonChangesUnavailable,
	reasonTooManyChanges, reasonNoSuspectChange, reasonEligibleBaseFails, reasonUnattributedChange, reasonFlaggedChange,
	reasonChangesInconsistent, reasonInverseUnavailable, reasonInverseTimeout, reasonInverseConflictCap,
	reasonInverseVerifyFailed, reasonInverseClosed, reasonInverseUnverified, reasonTrainRowDamaged, reasonRecoveryRowDamaged,
	reasonScheduleRewound, reasonScheduleDamaged, reasonPolicyChanged, reasonFailureNotReproduced, reasonProbeUnrelatedFailure,
	reasonLoNotReproduced,
}

func stopReasonOK(s string) bool { return slices.Contains(stopReasons, s) }

// stopSpec is what a stop is made of.
type stopSpec struct {
	// train is the failed train's ID, or "" when there is none to name.
	train  string
	rec    *recoveryRow
	feats  []trainFeature
	cand   candidateRow
	policy policyRow
	reason string
	attrs  map[string]string
	// checks are the check IDs of the train that caused the stop, besides those of the recovery's own failed train.
	checks []string
	// exempt are the nodes the failed train does not count: the bystanders of a proposal (see [counted]).
	exempt map[string]bool
}

// stopLine stops the line on the failed train of the recovery (REC-4). It runs in the deciding transaction: it makes no
// external effect but the owner's feature-parked pages the carried counts may owe. The owner is paged by a later
// re-read, once this stop is committed.
func (r *reread) stopLine(ctx context.Context, rec *recoveryRow, reason string) error {
	return r.stopLineChecks(ctx, rec, reason, nil)
}

// stopLineChecks is [reread.stopLine] with the failing checks of another train, a failed replacement say, which the stop
// names besides those of the recovery's own.
func (r *reread) stopLineChecks(ctx context.Context, rec *recoveryRow, reason string, checks []string) error {
	exempt := map[string]bool{}
	for _, n := range rec.Bystanders {
		exempt[n] = true
	}
	return r.applyStop(ctx, stopSpec{train: rec.Failed, rec: rec, feats: rec.Features, cand: rec.Candidate, policy: rec.Policy, reason: reason, checks: checks, exempt: exempt})
}

// stopOnTrain stops the line on a finished train that began no recovery. checks are its failing checks, and exempt the
// nodes it does not count.
func (r *reread) stopOnTrain(ctx context.Context, t *trainRow, reason string, checks []string, exempt map[string]bool) error {
	return r.applyStop(ctx, stopSpec{train: t.ID, feats: t.Features, cand: t.Candidate, policy: t.Policy, reason: reason, checks: checks, exempt: exempt})
}

// applyStop records the stop. The failed train's features have waited through it: each counts the train once, as after
// any blocked train, and one at the limit is parked (P6). A bystander of a failed proposal (sp.exempt) counts nothing,
// and neither does a feature this re-read already carried.
func (r *reread) applyStop(ctx context.Context, sp stopSpec) error {
	if err := r.ensureEpoch(); err != nil {
		return err
	}
	if len(sp.feats) > 0 {
		// The failed train's features have waited through it: each counts the train once, and a feature at the limit is
		// parked, as after any blocked train (P6).
		for i := range r.sched.Pending {
			e := &r.sched.Pending[i]
			if r.carried[e.Node] || sp.exempt[e.Node] || !slices.ContainsFunc(sp.feats, func(f trainFeature) bool { return f.Node == e.Node && f.RunID == e.RunID }) {
				continue
			}
			e.Train = sp.train
			e.Finished++
			r.carried[e.Node] = true
		}
		if err := r.parkCarried(ctx, sp.train); err != nil {
			return err
		}
	}
	stop := &lineStop{Train: sp.train, Reason: sp.reason, Since: r.now, Candidate: sp.cand, Policy: sp.policy}
	stop.FailingChecks = mergeChecks(nil, sp.checks)
	switch {
	case r.sched.LastEligible != nil:
		stop.LastEligible = r.sched.LastEligible.Exact
	case sp.rec != nil && sp.rec.Base != nil:
		// A schedule from before the last eligible train was remembered: the recovery found its base in the index.
		stop.LastEligible = sp.rec.Base.Exact
	default:
		base, found, err := r.baseOf(ctx)
		if err != nil {
			return err
		}
		if found {
			stop.LastEligible = base.Exact
		}
	}
	attempts := 0
	if sp.rec != nil {
		stop.FailingChecks = mergeChecks(sp.rec.FailingChecks, sp.checks)
		stop.Recovery = sp.rec.ID
		// A probe still running when the line stops is given up, as abortRecoveryTrain does: searchInvariant rejects a
		// pending confirming probe once Current is clear.
		for i, p := range sp.rec.Probes {
			if p.Train == sp.rec.Current && p.Verdict == verdictPending {
				sp.rec.Probes[i].Verdict = verdictInconclusive
			}
		}
		sp.rec.Phase, sp.rec.Outcome, sp.rec.Current = phaseStopped, sp.reason, ""
		attempts = sp.rec.Attempts
	}
	r.sched.Stop = stop
	r.sched.Current, r.sched.Recovery = "", ""
	attrs := map[string]string{
		attrReason: sp.reason, attrRecovery: stop.Recovery, "last_eligible": stop.LastEligible, "attempts": strconv.Itoa(attempts),
	}
	for k, v := range sp.attrs {
		attrs[k] = v
	}
	r.audits = append(r.audits, r.featureRecord("line-stop", r.subjectTrain(sp.train), attrs))
	r.wake, r.stopNow = true, true
	return nil
}

// subjectTrain is the train ID an audit record of a stop names: the failed train, or the newest the schedule knows.
func (r *reread) subjectTrain(train string) string {
	if train != "" {
		return train
	}
	return trainName(r.repo, max(r.sched.Seq, 1))
}

// ensureEpoch gives a schedule that has none one: a train that was running when the upgrade came keeps its old keys, and
// the keys of everything after it carry the epoch.
func (r *reread) ensureEpoch() error {
	if r.sched.Epoch != "" {
		return nil
	}
	var err error
	r.sched.Epoch, err = r.s.newEpoch()
	return err
}

// damaged reports whether load found something a stop must answer: a schedule that is damaged or behind its train
// rows, a running train whose row is damaged, or a recovery whose row is.
func (r *reread) damaged() bool {
	return r.rewound > 0 || r.damagedDigest != "" || r.damagedTrain != "" || r.recDamaged ||
		(r.cur != nil && r.cur.row.Kind != "" && r.rec == nil)
}

// stopDamaged stops the line on what load found damaged (REC-4). It never rewrites the damaged row: the schedule's
// pointer to it is cleared, and the owner is paged.
func (r *reread) stopDamaged(ctx context.Context) error {
	sp := stopSpec{attrs: map[string]string{}}
	switch {
	case r.rewound > 0 || r.damagedDigest != "":
		sp.reason = reasonScheduleRewound
		if r.damagedDigest != "" {
			sp.reason = reasonScheduleDamaged
			sp.attrs["damaged_digest"] = r.damagedDigest
		}
		if r.rewound > 0 {
			r.sched.Seq = r.rewound
			sp.train = trainName(r.repo, r.rewound)
			if t, ok := r.peekTrain(ctx, r.rewound); ok {
				sp.cand, sp.policy = t.Candidate, t.Policy
			}
		}
	case r.damagedTrain != "":
		sp.reason, sp.train = reasonTrainRowDamaged, r.damagedTrain
		sp.attrs["damaged_train"] = r.damagedTrain
		// A damaged probe or replacement belongs to a recovery: stop it, with its features and checks, rather than
		// letting the failed candidate start again as a normal train (REC-4).
		switch seq, ok := recoverySeqOf(r.repo, r.sched.Recovery); {
		case r.rec != nil:
			sp.train, sp.rec, sp.feats = r.rec.Failed, r.rec, r.rec.Features
			sp.cand, sp.policy = r.rec.Candidate, r.rec.Policy
		case ok:
			sp.train = trainName(r.repo, seq)
			if t, found := r.peekTrain(ctx, seq); found {
				sp.cand, sp.policy = t.Candidate, t.Policy
			}
		}
	case r.recDamaged:
		sp.reason = reasonRecoveryRowDamaged
		if seq, ok := recoverySeqOf(r.repo, r.sched.Recovery); ok {
			sp.train = trainName(r.repo, seq)
			if t, found := r.peekTrain(ctx, seq); found {
				sp.cand, sp.policy = t.Candidate, t.Policy
			}
		}
	default:
		// A recovery train with no recovery: the row it names is gone.
		sp.reason, sp.train = reasonRecoveryRowDamaged, r.cur.row.ID
		sp.cand, sp.policy = r.cur.row.Candidate, r.cur.row.Policy
	}
	return r.applyStop(ctx, sp)
}

// peekTrain reads a train row for the inputs of a stop, if it can be read.
func (r *reread) peekTrain(ctx context.Context, seq int) (trainRow, bool) {
	row, err := r.s.readTrainRow(ctx, r.repo, seq)
	return row, err == nil
}

// readTrainRow reads one train row in a transaction of its own, without its manifests.
func (s *Service) readTrainRow(ctx context.Context, repo forge.RepoID, seq int) (trainRow, error) {
	var row trainRow
	err := s.d.Store.Tx(ctx, func(ctx context.Context, tx store.Txn) error {
		var gerr error
		row, gerr = s.loadTrainRow(ctx, tx, repo, seq)
		return gerr
	})
	return row, err
}

// readRecovery reads a recovery row in a transaction of its own.
func (s *Service) readRecovery(ctx context.Context, repo forge.RepoID, id string) (recoveryRow, error) {
	rec, _, err := s.readRecoveryHeld(ctx, repo, id)
	return rec, err
}

// readRecoveryHeld reads a recovery row in a transaction of its own, with the row as stored, to put it back under.
func (s *Service) readRecoveryHeld(ctx context.Context, repo forge.RepoID, id string) (recoveryRow, heldRow, error) {
	seq, ok := recoverySeqOf(repo, id)
	if !ok {
		return recoveryRow{}, heldRow{}, fmt.Errorf("%w: %q is not a recovery of this repository", ErrCorrupt, id)
	}
	var rec recoveryRow
	var held heldRow
	err := s.d.Store.Tx(ctx, func(ctx context.Context, tx store.Txn) error {
		var gerr error
		held, gerr = getRow(ctx, tx, recoveryRowID(repo, seq))
		if gerr != nil {
			return gerr
		}
		if !held.exists {
			return fmt.Errorf("%w: recovery %d has no row", ErrCorrupt, seq)
		}
		rec, gerr = s.decodeRecovery(held, repo, seq)
		return gerr
	})
	return rec, held, err
}

// notifyStop tells the owner about a stop that is committed: one page, with what was tried, and a receipt on each issue
// of the failed train. Both are idempotent, so a re-read that fails after them runs them again with the same keys, and
// Paged stays false until the one that goes on (REC-4).
func (r *reread) notifyStop(ctx context.Context) error {
	st := r.sched.Stop
	if err := r.ensureEpoch(); err != nil {
		return err
	}
	detail := StopDetail{Train: st.Train, Reason: st.Reason, LastEligibleManifest: st.LastEligible, FailingChecks: slices.Clone(st.FailingChecks)}
	var failed *trainRow
	if seq, ok := seqOf(r.repo, st.Train); ok {
		if row, err := r.s.readTrainRow(ctx, r.repo, seq); err == nil {
			failed = &row
		} else if !errors.Is(err, ErrCorrupt) {
			return fmt.Errorf("read the failed train: %w", err)
		}
	}
	if st.Recovery != "" {
		rec, err := r.s.readRecovery(ctx, r.repo, st.Recovery)
		switch {
		case err == nil:
			if detail.Attempts, err = r.attemptsOf(ctx, &rec); err != nil {
				return err
			}
		case !errors.Is(err, ErrCorrupt):
			return fmt.Errorf("read the recovery: %w", err)
		}
	}
	id := st.Recovery
	if id == "" {
		id = st.Train
	}
	if id == "" {
		id = "none"
	}
	key := "union-page:line-stop:" + r.sched.Epoch + ":" + id
	if err := r.s.page(ctx, Page{Key: key, Repo: r.repo, Reason: ReasonLineStop, Stop: &detail}); err != nil {
		return err
	}
	if failed != nil {
		body := renderLineStop(failed, detail)
		for _, f := range failed.Features {
			issue, err := r.s.d.Forge.GetIssue(ctx, r.repo, f.Number)
			if errors.Is(err, forge.ErrNotFound) {
				continue
			}
			if err != nil {
				return fmt.Errorf("get a member issue: %w", err)
			}
			if issue.IsPullRequest || issue.NodeID != f.Node {
				continue
			}
			if perr := r.s.postReceipt(ctx, r.repo, f.Number, markerLine(failed.markerID(), "line-stop"), body); perr != nil {
				return perr
			}
		}
	}
	st.Paged = true
	r.audits = append(r.audits, r.featureRecord("line-stop-paged", r.subjectTrain(st.Train), map[string]string{
		attrReason: st.Reason, attrRecovery: st.Recovery,
	}))
	return nil
}

// attemptsOf is what recovery tried, for the page: every probe, the replacement and the inverse. It holds IDs and
// fixed codes only.
func (r *reread) attemptsOf(ctx context.Context, rec *recoveryRow) ([]Attempt, error) {
	var out []Attempt
	for i := range rec.Probes {
		p := &rec.Probes[i]
		kind := "probe"
		switch p.Role {
		case probeConfirm:
			kind = "confirming-probe"
		case probeSolo:
			kind = "solo-probe"
		case probeConfirmLo:
			kind = "confirming-pass-probe"
		}
		a := Attempt{Kind: kind, Train: p.Train, Manifest: p.Manifest, Switches: slices.Clone(p.Switches), Verdict: p.Verdict}
		if rec.Kind == recUnflagged && p.Index >= 1 && p.Index <= len(rec.Changes) {
			a.Change = rec.Changes[p.Index-1].Number
		}
		out = append(out, a)
	}
	if rec.Replacement != "" {
		a := Attempt{Kind: "replacement", Train: rec.Replacement, Verdict: "pending"}
		if seq, ok := seqOf(r.repo, rec.Replacement); ok {
			row, err := r.s.readTrainRow(ctx, r.repo, seq)
			if err != nil && !errors.Is(err, ErrCorrupt) {
				return nil, fmt.Errorf("read the replacement: %w", err)
			}
			if err == nil {
				a.Manifest, a.Verdict = row.Legs["exact"], row.State
				for _, f := range row.Features {
					a.Switches = append(a.Switches, f.SwitchKey)
				}
				slices.Sort(a.Switches)
			}
		}
		out = append(out, a)
	}
	change := 0
	if len(rec.Culprits) > 0 && rec.Culprits[0].Change != nil {
		change = rec.Culprits[0].Change.Number
	}
	for _, h := range rec.InverseHistory {
		out = append(out, Attempt{Kind: "inverse", Verdict: h.State, Change: change, PR: h.PR})
	}
	if len(rec.InverseHistory) == 0 && rec.Inverse != nil {
		out = append(out, Attempt{Kind: "inverse", Verdict: rec.Inverse.State, Change: change, PR: rec.Inverse.PR})
	}
	return out, nil
}

// LineStopView is a stopped line: the failed train, the recovery that gave up, the fixed reason code, when, the exact
// manifest of the last train that qualified, and whether the owner was paged (REC-4).
type LineStopView struct {
	Train, Recovery, Reason string
	Since                   time.Time
	LastEligibleManifest    string
	Paged                   bool
}

// LineStop reports whether the repository's line is stopped, and why. The line stays stopped until a train qualifies.
func (s *Service) LineStop(ctx context.Context, repo forge.RepoID) (LineStopView, bool, error) {
	var out LineStopView
	var stopped bool
	err := s.d.Store.Tx(ctx, func(ctx context.Context, tx store.Txn) error {
		held, err := getRow(ctx, tx, scheduleRowID(repo))
		if err != nil || !held.exists {
			return err
		}
		sched, err := s.decodeSchedule(held, repo)
		if err != nil || sched.Stop == nil {
			return err
		}
		st := sched.Stop
		out = LineStopView{Train: st.Train, Recovery: st.Recovery, Reason: st.Reason, Since: st.Since, LastEligibleManifest: st.LastEligible, Paged: st.Paged}
		stopped = true
		return nil
	})
	return out, stopped, err
}
