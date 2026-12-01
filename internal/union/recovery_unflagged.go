// Copyright 2026 The Lightsout Authors
// SPDX-License-Identifier: Apache-2.0

package union

import (
	"context"
	"errors"
	"fmt"
	"maps"
	"slices"
	"strconv"
	"time"

	"github.com/elliott-davis/lightsout/internal/candidate"
)

// validateChanges checks the output of [Changes]: every field the scheduler relies on, and no duplicate.
func validateChanges(cs []Change) error {
	seenSHA, seenNum := map[string]bool{}, map[int]bool{}
	for i := range cs {
		c := &cs[i]
		switch {
		case c.Number < 0:
			return fmt.Errorf("%w: a negative number", ErrBadChanges)
		case c.Number > 0 && !validID(c.Node):
			return fmt.Errorf("%w: a change with no valid node", ErrBadChanges)
		case c.Number == 0 && c.Node != "":
			return fmt.Errorf("%w: a node without a number", ErrBadChanges)
		case !commitSHA.MatchString(c.SHA):
			return fmt.Errorf("%w: a malformed commit", ErrBadChanges)
		case seenSHA[c.SHA]:
			return fmt.Errorf("%w: a commit twice", ErrBadChanges)
		case c.Number > 0 && seenNum[c.Number]:
			return fmt.Errorf("%w: a number twice", ErrBadChanges)
		}
		seenSHA[c.SHA] = true
		seenNum[c.Number] = true
	}
	return nil
}

// prepareUnflagged fills the recovery of a train whose release defaults definitely failed (REC-2): the proposal it ran,
// if any, and the last train that qualified, which is the base of the search. It returns the reason to stop the line, or
// "".
//
// The replacement replays the proposal as it was queued: the manifest keeps only the values that differ from the flag's
// default at that revision, so an explicit value that equalled a default there would be lost, and a replacement on
// another revision could serve another default.
func (r *reread) prepareUnflagged(ctx context.Context, lt *loadedTrain, rec *recoveryRow, prop *proposalEntry) (string, error) {
	if lt.row.ProposalRef != "" {
		if prop == nil {
			return reasonRecoveryRowDamaged, nil
		}
		if len(prop.Values) > maxTargetValues || len(prop.Dependencies) > maxRecoveryDeps {
			return reasonTargetTooLarge, nil
		}
		for k, v := range prop.Values {
			if !validText(k) || !validText(v) {
				return reasonTargetTooLarge, nil
			}
		}
		rec.Target = maps.Clone(prop.Values)
		for _, d := range prop.Dependencies {
			if !validText(d.Switch) || !validText(d.When) || !validText(d.Requires) || !validText(d.Is) {
				return reasonTargetTooLarge, nil
			}
			rec.Dependencies = append(rec.Dependencies, d)
		}
		rec.normalize()
	}
	base, found, err := r.baseOf(ctx)
	if err != nil {
		return "", err
	}
	if !found {
		return reasonNoEligibleManifest, nil
	}
	rec.Base = &base
	if r.s.d.Changes == nil {
		return reasonChangesUnavailable, nil
	}
	return "", nil
}

// baseOf is the last eligible train: the one the schedule remembers, else the newest qualified train of the index that
// was a normal or replacement train, read from its row (a probe never is one).
func (r *reread) baseOf(ctx context.Context) (eligible, bool, error) {
	if r.sched.LastEligible != nil {
		return *r.sched.LastEligible, true, nil
	}
	for i := len(r.sched.Finished) - 1; i >= 0; i-- {
		f := &r.sched.Finished[i]
		if f.Verdict != stateQualified || f.Kind == kindProbe {
			continue
		}
		row, err := r.s.readTrainRow(ctx, r.repo, f.Seq)
		if err != nil {
			return eligible{}, false, fmt.Errorf("read an eligible train: %w", err)
		}
		if row.State != stateQualified || row.Kind == kindProbe {
			continue
		}
		return eligible{Train: row.ID, Seq: row.Seq, Candidate: row.Candidate, Policy: row.Policy, Exact: f.Exact}, true, nil
	}
	return eligible{}, false, nil
}

// recoverUnflagged moves an unflagged recovery one step (REC-2, REC-3): fetch the commits since the base, probe the base
// when the policy moved, bisect them on the release-defaults leg, then replace the culprit's commit: by a build without
// it when there is one, else by an inverse change.
func (r *reread) recoverUnflagged(ctx context.Context, rec *recoveryRow, _ PolicyView) error {
	if rec.Phase == phaseInverse {
		return r.recoverInverse(ctx, rec)
	}
	if rec.Current != "" || rec.Base == nil {
		return r.stopLine(ctx, rec, reasonRecoveryTrainAborted)
	}
	if rec.Hi == 0 {
		stopped, err := r.fetchChanges(ctx, rec)
		if err != nil || stopped {
			return err
		}
	}
	if rec.Base.Policy != rec.Policy && !rec.BaseProbed {
		if len(rec.Probes) >= r.s.cfg.MaxProbes {
			return r.stopLine(ctx, rec, reasonProbeCap)
		}
		return r.unflaggedProbe(ctx, rec, 0, rec.Base.Candidate.SHA)
	}
	if rec.Hi-rec.Lo > 1 {
		if len(rec.Probes) >= r.s.cfg.MaxProbes {
			return r.stopLine(ctx, rec, reasonProbeCap)
		}
		mid := (rec.Lo + rec.Hi) / 2
		return r.unflaggedProbe(ctx, rec, mid, rec.Changes[mid-1].SHA)
	}
	return r.unflaggedCulprit(ctx, rec)
}

// fetchChanges reads the commits between the base and the failed candidate and records them. It reports whether the
// recovery is done for this re-read: it stopped the line, or the port failed or answered something malformed, which is
// waited out and stops the line only when it lasts the artifact timeout (REC-4). A malformed answer is never used.
func (r *reread) fetchChanges(ctx context.Context, rec *recoveryRow) (bool, error) {
	if r.s.d.Changes == nil {
		return true, r.stopLine(ctx, rec, reasonChangesUnavailable)
	}
	cs, err := r.s.d.Changes.MergedBetween(ctx, r.repo, rec.Base.Candidate.SHA, rec.Candidate.SHA)
	switch {
	case err != nil:
		return true, r.portFailed(ctx, rec, portChanges, r.s.cfg.ArtifactTimeout, reasonChangesUnavailable)
	case len(cs) > MaxSuspects:
		// Too many to validate or record: the count alone decides, before any per-change work on untrusted input.
		r.portOK(rec, portChanges)
		return true, r.stopLine(ctx, rec, reasonTooManyChanges)
	}
	if err = validateChanges(cs); err != nil {
		return true, r.portFailed(ctx, rec, portChanges, r.s.cfg.ArtifactTimeout, reasonChangesUnavailable)
	}
	r.portOK(rec, portChanges)
	switch {
	case len(cs) == 0:
		return true, r.stopLine(ctx, rec, reasonNoSuspectChange)
	case cs[len(cs)-1].SHA != rec.Candidate.SHA:
		return true, r.stopLine(ctx, rec, reasonChangesInconsistent)
	}
	chained, err := r.chained(ctx, rec.Base.Candidate.SHA, cs)
	if err != nil {
		return false, err
	}
	if !chained {
		return true, r.stopLine(ctx, rec, reasonChangesInconsistent)
	}
	for _, c := range cs {
		rec.Changes = append(rec.Changes, changeRow(c))
	}
	rec.Lo, rec.Hi = 0, len(cs)
	return false, nil
}

// chained proves with the ancestry that each change contains the one before it and the first contains the base: the
// list is the chain the port promised, in order, and the base is not in it. The search blames the first change whose
// build fails, so an order the port got wrong would blame an innocent change.
func (r *reread) chained(ctx context.Context, base string, cs []Change) (bool, error) {
	prev := base
	for i := range cs {
		if cs[i].SHA == prev {
			return false, nil
		}
		ok, err := r.s.d.Ancestry.Contains(ctx, r.repo, prev, cs[i].SHA)
		if err != nil {
			return false, fmt.Errorf("check the order of the changes: %w", err)
		}
		if !ok {
			return false, nil
		}
		prev = cs[i].SHA
	}
	return true, nil
}

// The ports a recovery waits on. A run of failures belongs to one of them (REC-4).
const (
	portChanges      = "changes"
	portInverseSub   = "inverse-submit"
	portInverseState = "inverse-status"
	portMatrix       = "matrix"
)

var recoveryPorts = []string{portChanges, portInverseSub, portInverseState, portMatrix}

// portFailed answers a port that failed or answered malformed (REC-4): the first failure of a run is recorded, audited
// by its fixed reason code alone (never what the port said) and committed, and the recovery waits and asks again; one
// that lasts the timeout stops the line with the reason. The run belongs to the port: another port failing starts a run
// of its own, and only a good answer of the failing port clears it, so a port that answers well while the one that keeps
// failing is asked again cannot restart the clock.
func (r *reread) portFailed(ctx context.Context, rec *recoveryRow, port string, timeout time.Duration, reason string) error {
	if rec.PortFailingSince.IsZero() || rec.PortFailing != port {
		rec.PortFailingSince, rec.PortFailing = r.now, port
		r.audits = append(r.audits, r.featureRecord("recovery-port-failing", rec.Failed, map[string]string{
			attrRecovery: rec.ID, "port": port, attrReason: reason,
		}))
		r.s.cfg.Logger.WarnContext(ctx, "union_port_failing", "port", port)
	}
	if r.now.Sub(rec.PortFailingSince) >= timeout {
		return r.stopLine(ctx, rec, reason)
	}
	r.wait()
	return nil
}

// portOK records a good answer of the port: it ends the run of failures when the run is the port's.
func (r *reread) portOK(rec *recoveryRow, port string) {
	if rec.PortFailing == port {
		rec.PortFailingSince, rec.PortFailing = time.Time{}, ""
	}
}

// pinnedCandidate asks for the build of one commit and refuses any other. It is not ok when there is none.
func (r *reread) pinnedCandidate(ctx context.Context, sha string) (Candidate, bool, error) {
	cand, err := r.s.d.Candidates.TrainCandidate(ctx, CandidateRequest{Repo: r.repo, At: sha})
	if errors.Is(err, ErrCandidateUnavailable) {
		return Candidate{}, false, nil
	}
	if err != nil {
		return Candidate{}, false, fmt.Errorf("ask for the candidate of a commit: %w", err)
	}
	if cand.SHA != sha || !commitSHA.MatchString(cand.SHA) || !sha256Ref.MatchString(cand.ArtifactDigest) {
		return Candidate{}, false, nil
	}
	return cand, true, nil
}

// unflaggedProbe starts the search probe of the commit: no features, the release defaults of the build at that commit,
// which must be that commit's own.
func (r *reread) unflaggedProbe(ctx context.Context, rec *recoveryRow, idx int, sha string) error {
	cand, ok, err := r.pinnedCandidate(ctx, sha)
	if err != nil {
		return err
	}
	if !ok {
		return r.stopLine(ctx, rec, reasonProbeArtifactMissing)
	}
	return r.startUnflaggedProbe(ctx, rec, idx, cand, probeSearch)
}

// startUnflaggedProbe starts the probe of a resolved candidate with the role.
func (r *reread) startUnflaggedProbe(ctx context.Context, rec *recoveryRow, idx int, cand Candidate, role string) error {
	_, err := r.beginRecoveryTrain(ctx, rec, recTrainSpec{
		kind: kindProbe, cand: cand,
		built: func(t *trainRow, mx candidate.Matrix) string {
			m, _ := mx.Leg(candidate.LegReleaseDefaults)
			rec.Probes = append(rec.Probes, probeRow{Train: t.ID, Index: idx, Verdict: verdictPending, Manifest: m.ID(), Switches: []string{}, Role: role})
			return ""
		},
	})
	return err
}

// unflaggedCulprit acts on the change the search found: C_Hi, the first commit whose build fails the release defaults
// (REC-2). A change the factory did not merge, or one that carried a flag, is not one it can answer. The checks that
// need no probe run first, so a change that cannot be answered spends none. Then a fresh confirming run of the commit's
// build must fail too: a failure that does not reproduce blames nothing. When no build of the source revision exists, the
// commit at the passing bound Lo must pass again in a fresh probe before an inverse is submitted.
func (r *reread) unflaggedCulprit(ctx context.Context, rec *recoveryRow) error {
	// Culprits are re-derived on every pass until a method is committed, so one left by a replacement that could not
	// start never stays on a row stopped later.
	rec.Culprits = nil
	if rec.Hi < 1 || rec.Hi > len(rec.Changes) {
		return r.stopLine(ctx, rec, reasonRecoveryRowDamaged)
	}
	c := rec.Changes[rec.Hi-1]
	switch {
	case c.Number == 0:
		return r.stopLine(ctx, rec, reasonUnattributedChange)
	case c.Flagged:
		return r.stopLine(ctx, rec, reasonFlaggedChange)
	}
	inFailed, err := r.s.d.Ancestry.Contains(ctx, r.repo, c.SHA, rec.Candidate.SHA)
	if err != nil {
		return fmt.Errorf("check the ancestry of the culprit: %w", err)
	}
	inBase, err := r.s.d.Ancestry.Contains(ctx, r.repo, c.SHA, rec.Base.Candidate.SHA)
	if err != nil {
		return fmt.Errorf("check the ancestry of the culprit: %w", err)
	}
	if !inFailed || inBase {
		return r.stopLine(ctx, rec, reasonChangesInconsistent)
	}
	if !hasProbe(rec, probeConfirm) {
		if len(rec.Probes) >= r.s.cfg.MaxProbes {
			return r.stopLine(ctx, rec, reasonProbeCap)
		}
		// At the head the commit's build is the failed train's own: it is run again, never asked for.
		cand := Candidate{SHA: rec.Candidate.SHA, ArtifactDigest: rec.Candidate.Artifact}
		if rec.Hi < len(rec.Changes) {
			var ok bool
			if cand, ok, err = r.pinnedCandidate(ctx, c.SHA); err != nil {
				return err
			} else if !ok {
				return r.stopLine(ctx, rec, reasonProbeArtifactMissing)
			}
		}
		return r.startUnflaggedProbe(ctx, rec, rec.Hi, cand, probeConfirm)
	}
	// Only a bad confirming run blames (REC-2): any other verdict on a row that got here is damage.
	if probeVerdict(rec, probeConfirm) != verdictBad {
		return r.stopLine(ctx, rec, reasonRecoveryRowDamaged)
	}
	if hasProbe(rec, probeConfirmLo) {
		// Starting the confirm-lo committed the recovery to the inverse: the source revision is not asked again.
		if probeVerdict(rec, probeConfirmLo) != verdictGood {
			return r.stopLine(ctx, rec, reasonRecoveryRowDamaged)
		}
		rec.Culprits = []culpritRow{{Number: c.Number, Node: c.Node, Reason: reasonCulprit, Change: &c}}
		r.intendInverse(rec, 1)
		return nil
	}
	cand, ok, err := r.sourceRevision(ctx, rec, c)
	if err != nil {
		return err
	}
	if ok {
		rec.Culprits = []culpritRow{{Number: c.Number, Node: c.Node, Reason: reasonCulprit, Change: &c}}
		return r.startUnflaggedReplacement(ctx, rec, cand, methodSourceRevision, rec.Contains)
	}
	if len(rec.Probes) >= r.s.cfg.MaxProbes {
		return r.stopLine(ctx, rec, reasonProbeCap)
	}
	sha := rec.Base.Candidate.SHA
	if rec.Lo > 0 {
		sha = rec.Changes[rec.Lo-1].SHA
	}
	lo, ok, err := r.pinnedCandidate(ctx, sha)
	if err != nil {
		return err
	}
	if !ok {
		return r.stopLine(ctx, rec, reasonProbeArtifactMissing)
	}
	// An inverse lands on the default branch before any replacement is judged, so the passing bound must reproduce too
	// (REC-2, P4).
	return r.startUnflaggedProbe(ctx, rec, rec.Lo, lo, probeConfirmLo)
}

// intendInverse records the decision to use an inverse change, and the attempt to ask for, before any call of the port
// (REC-2, REC-3): the next re-read submits it with the same key. A decision that is committed is never reconsidered, so
// a lost answer cannot make a later re-read pick a build of the source revision and abandon a real inverse change.
func (r *reread) intendInverse(rec *recoveryRow, attempt int) {
	rec.Method, rec.Phase = methodInverse, phaseInverse
	rec.Inverse = &inverseRow{Attempt: attempt, State: string(InversePending), Unsubmitted: true, Since: r.now}
	r.wake = true
}

// sourceRevision asks for a build that has everything the failed train had but the culprit, and proves it with the
// ancestry. A build that fails the proof is refused, and so is none: the caller falls through to an inverse change.
func (r *reread) sourceRevision(ctx context.Context, rec *recoveryRow, c changeRow) (Candidate, bool, error) {
	cand, err := r.s.d.Candidates.TrainCandidate(ctx, CandidateRequest{Repo: r.repo, Contains: slices.Clone(rec.Contains), Excludes: []string{c.SHA}})
	if errors.Is(err, ErrCandidateUnavailable) {
		return Candidate{}, false, nil
	}
	if err != nil {
		return Candidate{}, false, fmt.Errorf("ask for a candidate without the culprit: %w", err)
	}
	ok, err := r.proveCandidate(ctx, cand, rec.Contains, []string{c.SHA})
	if err != nil || !ok {
		return Candidate{}, false, err
	}
	// The build must also be on the failed commit's history, or it carries commits the failed train never had (REC-2).
	onHistory, err := r.s.d.Ancestry.Contains(ctx, r.repo, cand.SHA, rec.Candidate.SHA)
	if err != nil {
		return Candidate{}, false, fmt.Errorf("check the ancestry of the candidate: %w", err)
	}
	if !onHistory {
		return Candidate{}, false, nil
	}
	return cand, true, nil
}

// proveCandidate proves with the ancestry that the candidate contains every commit of contains and none of excludes.
func (r *reread) proveCandidate(ctx context.Context, cand Candidate, contains, excludes []string) (bool, error) {
	if !commitSHA.MatchString(cand.SHA) || !sha256Ref.MatchString(cand.ArtifactDigest) {
		return false, nil
	}
	for _, c := range contains {
		ok, err := r.s.d.Ancestry.Contains(ctx, r.repo, c, cand.SHA)
		if err != nil {
			return false, fmt.Errorf("check the ancestry of the candidate: %w", err)
		}
		if !ok {
			return false, nil
		}
	}
	for _, e := range excludes {
		has, err := r.s.d.Ancestry.Contains(ctx, r.repo, e, cand.SHA)
		if err != nil {
			return false, fmt.Errorf("check the ancestry of the candidate: %w", err)
		}
		if has {
			return false, nil
		}
	}
	return true, nil
}

// startUnflaggedReplacement starts the replacement of an unflagged recovery: the failed train's features, and its
// proposal if it ran one, on the recovered candidate.
func (r *reread) startUnflaggedReplacement(ctx context.Context, rec *recoveryRow, cand Candidate, method string, contains []string) error {
	spec := recTrainSpec{kind: kindReplacement, feats: rec.Features, cand: cand, contains: contains}
	if rec.Proposed {
		spec.exact = &candidate.Proposal{Values: rec.Target}
		spec.deps = candidateDeps(rec.Dependencies)
	}
	out, err := r.beginRecoveryTrain(ctx, rec, spec)
	if err != nil {
		return err
	}
	switch out.res {
	case startOK:
		rec.Method, rec.Replacement, rec.Phase = method, rec.Current, phaseReplacing
	case startRefused:
		return r.stopLine(ctx, rec, reasonReplacementFailed)
	case startStopped, startWaiting:
	}
	return nil
}

// inverseKey is the idempotency key of one attempt of the inverse of a recovery's culprit.
func (r *reread) inverseKey(rec *recoveryRow, attempt int) string {
	return "union-inverse:" + r.sched.Epoch + ":" + rec.ID + ":" + strconv.Itoa(attempt)
}

// inverseRequest is the request of one attempt. It is not ok when the recovery names no change to undo.
func (r *reread) inverseRequest(rec *recoveryRow, attempt int) (InverseRequest, bool) {
	if len(rec.Culprits) == 0 || rec.Culprits[0].Change == nil {
		return InverseRequest{}, false
	}
	c := rec.Culprits[0].Change
	return InverseRequest{
		Key: r.inverseKey(rec, attempt), Repo: r.repo, Train: rec.Failed, Attempt: attempt,
		Change: Change{Number: c.Number, Node: c.Node, SHA: c.SHA, Flagged: c.Flagged},
	}, true
}

// checkInverse refuses a status that is not for the attempt asked about, or is malformed: it is never used.
func checkInverse(st InverseStatus, attempt int) error {
	if st.Attempt != attempt {
		return fmt.Errorf("%w: the status is for attempt %d, not %d", ErrBadInverse, st.Attempt, attempt)
	}
	if !slices.Contains(inverseStates, string(st.State)) || st.PR < 0 {
		return fmt.Errorf("%w: an unknown state or a negative pull request", ErrBadInverse)
	}
	// The port's text is untrusted (SEC-1): a commit is a commit and a run is an ID, or the answer is refused and never
	// stored.
	for _, sha := range []string{st.Head, st.MergeSHA} {
		if sha != "" && !commitSHA.MatchString(sha) {
			return fmt.Errorf("%w: a malformed commit", ErrBadInverse)
		}
	}
	if st.VerifyRun != "" && !validID(st.VerifyRun) {
		return fmt.Errorf("%w: a malformed verify run", ErrBadInverse)
	}
	return nil
}

// submitInverse asks for the inverse change of the culprit, or for the repair of the last one (REC-3). It is one call of
// the port, behind the halt rule, idempotent by its key, and only for an attempt an earlier re-read recorded as intended.
func (r *reread) submitInverse(ctx context.Context, rec *recoveryRow, attempt int) error {
	if r.s.d.Inverses == nil {
		return r.stopLine(ctx, rec, reasonInverseUnavailable)
	}
	if err := r.ensureEpoch(); err != nil {
		return err
	}
	if err := r.s.guard(ctx); err != nil {
		return err
	}
	req, ok := r.inverseRequest(rec, attempt)
	if !ok {
		return r.stopLine(ctx, rec, reasonRecoveryRowDamaged)
	}
	st, err := r.s.d.Inverses.Submit(ctx, req)
	if err == nil {
		err = checkInverse(st, attempt)
	}
	if err != nil {
		return r.portFailed(ctx, rec, portInverseSub, r.s.cfg.ArtifactTimeout, reasonInverseUnavailable)
	}
	r.portOK(rec, portInverseSub)
	rec.Inverse = &inverseRow{Attempt: attempt, State: string(st.State), PR: st.PR, Head: st.Head, MergeSHA: st.MergeSHA, VerifyRun: st.VerifyRun, Since: r.now}
	rec.InverseHistory = append(rec.InverseHistory, inverseAttempt{Attempt: attempt, PR: st.PR, State: string(st.State)})
	rec.Phase = phaseInverse
	rec.Attempts++
	target := "inverse-submitted"
	if attempt > 1 {
		target = "inverse-repair-requested"
	}
	r.audits = append(r.audits, r.featureRecord(target, rec.Failed, map[string]string{
		attrRecovery: rec.ID, "attempt": strconv.Itoa(attempt), attrNumber: strconv.Itoa(req.Change.Number),
	}))
	r.wake = true
	return nil
}

// recoverInverse follows the inverse change one step (REC-3). A status for another attempt is an error, never used. A
// merge counts only with the evidence the port promised, proved again with the ancestry.
func (r *reread) recoverInverse(ctx context.Context, rec *recoveryRow) error {
	if rec.Inverse == nil || len(rec.Culprits) == 0 || r.s.d.Inverses == nil {
		return r.stopLine(ctx, rec, reasonInverseUnavailable)
	}
	inv := rec.Inverse
	if inv.Unsubmitted {
		return r.submitInverse(ctx, rec, inv.Attempt)
	}
	req, ok := r.inverseRequest(rec, inv.Attempt)
	if !ok {
		return r.stopLine(ctx, rec, reasonRecoveryRowDamaged)
	}
	st, err := r.s.d.Inverses.Status(ctx, req)
	if err == nil {
		err = checkInverse(st, inv.Attempt)
	}
	if err != nil {
		return r.portFailed(ctx, rec, portInverseState, r.s.cfg.InverseTimeout, reasonInverseUnverified)
	}
	r.portOK(rec, portInverseState)
	inv.State, inv.PR, inv.Head, inv.MergeSHA, inv.VerifyRun = string(st.State), st.PR, st.Head, st.MergeSHA, st.VerifyRun
	if i := slices.IndexFunc(rec.InverseHistory, func(h inverseAttempt) bool { return h.Attempt == inv.Attempt }); i >= 0 {
		rec.InverseHistory[i].PR, rec.InverseHistory[i].State = st.PR, string(st.State)
	}
	switch st.State {
	case InversePending:
		if r.now.Sub(inv.Since) > r.s.cfg.InverseTimeout {
			return r.stopLine(ctx, rec, reasonInverseTimeout)
		}
		r.wait()
		return nil
	case InverseConflict:
		if inv.Attempt > r.s.cfg.InverseRetries {
			return r.stopLine(ctx, rec, reasonInverseConflictCap)
		}
		r.intendInverse(rec, inv.Attempt+1)
		return nil
	case InverseVerifyFailed:
		return r.stopLine(ctx, rec, reasonInverseVerifyFailed)
	case InverseClosed:
		return r.stopLine(ctx, rec, reasonInverseClosed)
	case InverseMerged:
		return r.inverseMerged(ctx, rec)
	}
	return r.stopLine(ctx, rec, reasonInverseUnverified)
}

// inverseMerged takes a merged inverse: the head, the merge and a passing verify run must be well formed, the merge must
// contain the head of the attempt and the failed commit, and only then is a build that contains the merge asked for.
func (r *reread) inverseMerged(ctx context.Context, rec *recoveryRow) error {
	inv := rec.Inverse
	if !commitSHA.MatchString(inv.Head) || !commitSHA.MatchString(inv.MergeSHA) || !validID(inv.VerifyRun) {
		return r.stopLine(ctx, rec, reasonInverseUnverified)
	}
	for _, anc := range []string{inv.Head, rec.Candidate.SHA} {
		ok, err := r.s.d.Ancestry.Contains(ctx, r.repo, anc, inv.MergeSHA)
		if err != nil {
			return fmt.Errorf("check the ancestry of the inverse merge: %w", err)
		}
		if !ok {
			return r.stopLine(ctx, rec, reasonInverseUnverified)
		}
	}
	// The merge and the head are new: neither may already be in the failed commit, or the "inverse" is the failure itself.
	for _, anc := range []string{inv.MergeSHA, inv.Head} {
		in, err := r.s.d.Ancestry.Contains(ctx, r.repo, anc, rec.Candidate.SHA)
		if err != nil {
			return fmt.Errorf("check the ancestry of the inverse merge: %w", err)
		}
		if in {
			return r.stopLine(ctx, rec, reasonInverseUnverified)
		}
	}
	contains := slices.Clone(rec.Contains)
	contains = append(contains, inv.MergeSHA)
	slices.Sort(contains)
	contains = slices.Compact(contains)
	cand, err := r.s.d.Candidates.TrainCandidate(ctx, CandidateRequest{Repo: r.repo, Contains: slices.Clone(contains)})
	proved := false
	switch {
	case errors.Is(err, ErrCandidateUnavailable):
	case err != nil:
		return fmt.Errorf("ask for a candidate with the inverse: %w", err)
	default:
		if proved, err = r.proveCandidate(ctx, cand, contains, nil); err != nil {
			return err
		}
	}
	if !proved {
		// The build of the merge is not there yet: wait for it, up to the artifact timeout.
		if rec.WaitingSince.IsZero() {
			rec.WaitingSince = r.now
		}
		if !r.now.Before(rec.WaitingSince.Add(r.s.cfg.ArtifactTimeout)) {
			return r.stopLine(ctx, rec, reasonReplacementArtifactMissing)
		}
		r.wait()
		return nil
	}
	return r.startUnflaggedReplacement(ctx, rec, cand, methodInverse, contains)
}
