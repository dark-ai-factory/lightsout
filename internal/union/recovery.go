// Copyright 2026 The Lightsout Authors
// SPDX-License-Identifier: Apache-2.0

package union

import (
	"context"
	"errors"
	"fmt"
	"slices"
	"strconv"

	"github.com/elliott-davis/lightsout/internal/candidate"
	"github.com/elliott-davis/lightsout/internal/contract"
	"github.com/elliott-davis/lightsout/internal/forge"
)

// recoveryClass is what a blocked train's definite failures say to do (REC-1, REC-2).
type recoveryClass int

const (
	recoveryNone recoveryClass = iota
	// recoverySwitched: the exact or the all-on configuration definitely failed. The switches are bisected.
	recoverySwitched
	// recoveryUnflagged: the release defaults definitely failed. The commits since the last eligible train are bisected.
	recoveryUnflagged
	// recoveryStopAllOff: only the all-off configuration definitely failed. Nothing a switch does explains it.
	recoveryStopAllOff
)

// definiteFailures are, for each manifest that has one, the mandatory gates whose newest recorded attempt concluded
// failure. A gate is definitely failing only then: a timed-out, cancelled, stale or mismatched newest attempt is
// infrastructure or noise, and is no evidence about the code (REC-1, REC-2).
func definiteFailures(lt *loadedTrain, failing []candidate.FailingConfiguration) map[string][]contract.GateRef {
	out := map[string][]contract.GateRef{}
	for _, f := range failing {
		for _, g := range f.Gates {
			if j := newestJob(lt.row.Jobs, f.Manifest, g); j != nil && j.Recorded != nil && j.Recorded.Conclusion == candidate.ConclusionFailure {
				out[f.Manifest] = append(out[f.Manifest], g)
			}
		}
	}
	return out
}

// newestJob is the job with the highest attempt of the gate for the manifest, or nil.
func newestJob(jobs []trainJob, manifest string, g contract.GateRef) *trainJob {
	var best *trainJob
	for i := range jobs {
		if j := &jobs[i]; j.Manifest == manifest && j.Gate == g && (best == nil || j.Attempt > best.Attempt) {
			best = j
		}
	}
	return best
}

// classify decides what a blocked train starts. A timeout or an indeterminate result alone starts nothing: the train is
// carried as before.
func classify(lt *loadedTrain, mq candidate.MatrixQualification) recoveryClass {
	df := definiteFailures(lt, mq.Failing)
	fails := func(l candidate.Leg) bool {
		m, ok := lt.matrix.Leg(l)
		return ok && len(df[m.ID()]) > 0
	}
	switch {
	case fails(candidate.LegReleaseDefaults):
		return recoveryUnflagged
	case fails(candidate.LegExact), fails(candidate.LegAllOn):
		return recoverySwitched
	case fails(candidate.LegAllOff):
		return recoveryStopAllOff
	}
	return recoveryNone
}

// failingChecks are the sorted distinct check IDs of the definitely failing gates, at most [maxFailingChecks].
func failingChecks(df map[string][]contract.GateRef) []string {
	var gates []contract.GateRef
	for _, gs := range df {
		gates = append(gates, gs...)
	}
	return checksOf(gates)
}

// checksOf are the sorted distinct check IDs of the gates, at most [maxFailingChecks].
func checksOf(gates []contract.GateRef) []string {
	var out []string
	for _, g := range gates {
		out = append(out, clipText(g.CheckID, maxCheckText))
	}
	slices.Sort(out)
	out = slices.Compact(out)
	return out[:min(len(out), maxFailingChecks)]
}

// mergeChecks are the sorted distinct check IDs of both lists, at most [maxFailingChecks].
func mergeChecks(a, b []string) []string {
	out := slices.Concat(a, b)
	slices.Sort(out)
	out = slices.Compact(out)
	return out[:min(len(out), maxFailingChecks)]
}

// gatesOf are the gates of the failing configurations.
func gatesOf(failing []candidate.FailingConfiguration) []contract.GateRef {
	var out []contract.GateRef
	for _, f := range failing {
		out = append(out, f.Gates...)
	}
	return out
}

// beginRecovery starts the recovery of a blocked train (REC-1, REC-2): the row, the pointer on the schedule, the audit
// record and the receipt line. It starts no train and calls nothing: the next re-read does, which the wake asks for. The
// train's features are not carried yet (no count, no parking): they are if the recovery stops the line.
func (r *reread) beginRecovery(ctx context.Context, lt *loadedTrain, mq candidate.MatrixQualification, class recoveryClass, prop *proposalEntry) error {
	t := &lt.row
	if err := r.ensureEpoch(); err != nil {
		return err
	}
	df := definiteFailures(lt, mq.Failing)
	rec := &recoveryRow{
		V: payloadVersion, ID: recoveryID(r.repo, t.Seq), Failed: t.ID, FailedSeq: t.Seq, Phase: phaseProbing,
		Candidate: t.Candidate, Policy: t.Policy, Features: slices.Clone(t.Features),
		Contains: containsOf(t.Features, t.ExpandMerges), ExpandMerges: slices.Clone(t.ExpandMerges),
		FailingChecks: failingChecks(df), Proposed: t.ProposalRef != "",
	}
	rec.Bystanders = bystandersOf(lt, mq)
	rec.normalize()
	t.RecoveryStarted, t.Recovery = true, rec.ID
	r.rec, r.recHeld, r.recBefore = rec, heldRow{}, nil
	r.sched.Recovery = rec.ID
	kind := "switched"
	var stop string
	var err error
	if class == recoverySwitched {
		rec.Kind = recSwitched
		stop = r.prepareSwitched(lt, df, rec)
	} else {
		rec.Kind, kind = recUnflagged, "unflagged"
		if stop, err = r.prepareUnflagged(ctx, lt, rec, prop); err != nil {
			return err
		}
		if stop == "" {
			// The probes of the search are judged on the gates this leg of the failed train failed.
			m, _ := lt.matrix.Leg(candidate.LegReleaseDefaults)
			var fits bool
			if rec.SearchGates, fits = searchGates(df[m.ID()]); !fits {
				stop = reasonTargetTooLarge
			}
		}
	}
	r.audits = append(r.audits, r.featureRecord("recovery-started", t.ID, map[string]string{
		"kind": kind, attrRecovery: rec.ID, "failing_checks": strconv.Itoa(len(rec.FailingChecks)), "features": strconv.Itoa(len(rec.Features)),
	}))
	r.notes[t.ID] = append(r.notes[t.ID], "Recovery started: "+kind)
	r.wake = true
	if stop != "" {
		return r.stopLine(ctx, rec, stop)
	}
	return nil
}

// afterComplete is what a finished train owes a recovery: a stop for an all-off failure, a stop for a blocked
// replacement (there are no further rounds, REC-3), and the ejection when a replacement qualified. The stop names the
// checks of the train that caused it (REC-4).
func (r *reread) afterComplete(ctx context.Context, lt *loadedTrain, mq candidate.MatrixQualification, class recoveryClass) error {
	t := &lt.row
	switch {
	case class == recoveryStopAllOff:
		checks := failingChecks(definiteFailures(lt, mq.Failing))
		if len(checks) == 0 {
			checks = checksOf(gatesOf(mq.Failing))
		}
		return r.stopOnTrain(ctx, t, reasonInconclusiveAllOff, checks, r.exemptOf(lt, mq))
	case t.Kind == kindReplacement && r.rec != nil && t.State == stateQualified:
		return r.finishRecovery(ctx, lt)
	case t.Kind == kindReplacement && r.rec != nil:
		return r.stopLineChecks(ctx, r.rec, reasonReplacementFailed, checksOf(gatesOf(mq.Failing)))
	}
	return nil
}

// markEligible records a qualified train as the last eligible one, and ends a line stop: the first train that qualifies
// after a stop clears it (REC-4).
func (r *reread) markEligible(lt *loadedTrain, exact string) {
	t := &lt.row
	r.sched.LastEligible = &eligible{Train: t.ID, Seq: t.Seq, Candidate: t.Candidate, Policy: t.Policy, Exact: exact}
	if st := r.sched.Stop; st != nil {
		r.audits = append(r.audits, r.featureRecord("line-resumed", t.ID, map[string]string{
			attrReason: st.Reason, attrRecovery: st.Recovery, "stopped_train": st.Train,
		}))
		r.sched.Stop = nil
		r.notes[t.ID] = append(r.notes[t.ID], "Line stop cleared")
	}
}

// policyView reads the Union policy and checks what the scheduler relies on.
func (r *reread) policyView(ctx context.Context) (PolicyView, error) {
	view, err := r.s.d.Policies.UnionPolicy(ctx, r.repo)
	if err != nil {
		return PolicyView{}, fmt.Errorf("read the union policy: %w", err)
	}
	if !validView(view) {
		return PolicyView{}, errors.New("union: the policy view is malformed or inconsistent")
	}
	return view, nil
}

func policyMoved(view PolicyView, p policyRow) bool {
	return view.Revision != p.Revision || view.InstallRevision != p.InstallRevision
}

// recover moves a recovery one step (REC-1, REC-2): at most one new train or one call of the inverse port per re-read.
func (r *reread) recover(ctx context.Context) error {
	rec := r.rec
	view, err := r.policyView(ctx)
	if err != nil {
		return err
	}
	if policyMoved(view, rec.Policy) {
		return r.stopLine(ctx, rec, reasonPolicyChanged)
	}
	if rec.Phase == phaseReplacing {
		// The replacement is the running train, which advance handles: with none running, it was lost.
		return r.stopLine(ctx, rec, reasonRecoveryTrainAborted)
	}
	if rec.Kind == recSwitched {
		return r.recoverSwitched(ctx, rec)
	}
	return r.recoverUnflagged(ctx, rec, view)
}

// recTrainSpec is a probe or a replacement to start.
type recTrainSpec struct {
	kind     string
	feats    []trainFeature
	cand     Candidate
	exact    *candidate.Proposal
	deps     []candidate.Dependency
	contains []string
	ejects   []string
	// built runs on the built matrix, before the train begins. A reason it returns refuses the train.
	built func(t *trainRow, mx candidate.Matrix) string
	// refusable makes a probe's rejected matrix startRefused rather than a stop: the caller has an answer for it.
	refusable bool
}

type startResult int

const (
	startOK startResult = iota
	// startStopped: the line was stopped, or the train aborted.
	startStopped
	// startWaiting: the tree or the verifier could not be read; nothing was written.
	startWaiting
	// startRefused: the matrix, or the check of built, refused the train. The caller decides.
	startRefused
)

type startOutcome struct {
	res startResult
	mre *candidate.MatrixRejectError
	// reason is what built returned.
	reason string
}

// beginRecoveryTrain drafts and begins a probe or replacement train, with the explicit exact configuration and
// dependencies. A probe whose matrix is rejected stops the line (probe-rejected); a replacement's rejection is the
// caller's to answer. Every effect behind the halt rule is the matrix build's reads alone: nothing is dispatched here.
func (r *reread) beginRecoveryTrain(ctx context.Context, rec *recoveryRow, sp recTrainSpec) (startOutcome, error) {
	if !commitSHA.MatchString(sp.cand.SHA) || !sha256Ref.MatchString(sp.cand.ArtifactDigest) {
		return startOutcome{}, ErrBadCandidate
	}
	view, err := r.policyView(ctx)
	if err != nil {
		return startOutcome{}, err
	}
	if policyMoved(view, rec.Policy) {
		return startOutcome{res: startStopped}, r.stopLine(ctx, rec, reasonPolicyChanged)
	}
	if eerr := r.ensureEpoch(); eerr != nil {
		return startOutcome{}, eerr
	}
	failReason := reasonReplacementFailed
	if sp.kind == kindProbe {
		failReason = reasonProbeRejected
	}
	t := r.draftRecovery(rec, sp, view)
	if reason, cerr := r.checkInputs(ctx, t, sp.contains); cerr != nil || reason != "" {
		if cerr != nil {
			return startOutcome{}, cerr
		}
		return startOutcome{res: startStopped}, r.stopLine(ctx, rec, failReason)
	}
	mx, err := candidate.BuildMatrix(ctx, r.s.d.Trees, r.s.d.Verifier, candidate.MatrixInput{
		Input: candidate.Input{
			Forge: r.s.cfg.Forge, Repo: r.repo, Source: t.Candidate.SHA, ArtifactDigest: t.Candidate.Artifact, Policy: view.Effective,
			Dependencies: sp.deps,
		},
		Accepted: acceptedKeys(sp.feats), Exact: sp.exact,
	})
	var mre *candidate.MatrixRejectError
	switch {
	case errors.As(err, &mre):
		if sp.kind == kindProbe && !sp.refusable {
			return startOutcome{res: startStopped}, r.stopLine(ctx, rec, reasonProbeRejected)
		}
		return startOutcome{res: startRefused, mre: mre}, nil
	case errors.Is(err, candidate.ErrUnverifiedArtifact):
		return startOutcome{res: startStopped}, r.stopLine(ctx, rec, failReason)
	case errors.Is(err, candidate.ErrInvalidInput):
		return startOutcome{}, fmt.Errorf("build the matrix: %w", err)
	case err != nil:
		// The tree or the verifier could not be read: the answer is unknown, so the recovery waits.
		r.s.cfg.Logger.WarnContext(ctx, "union_matrix_unavailable")
		return startOutcome{res: startWaiting}, r.portFailed(ctx, rec, portMatrix, r.s.cfg.ArtifactTimeout, failReason)
	}
	r.portOK(rec, portMatrix)
	if sp.built != nil {
		if reason := sp.built(t, mx); reason != "" {
			return startOutcome{res: startRefused, reason: reason}, nil
		}
	}
	if berr := r.begin(ctx, t, mx); berr != nil {
		return startOutcome{}, berr
	}
	if r.sched.Current != t.ID {
		// The train never started (begin aborted it): the probe recorded for it names a train with no row. The stop
		// is applied to this same recovery row, so the removal reaches it.
		rec.Probes = slices.DeleteFunc(rec.Probes, func(p probeRow) bool { return p.Train == t.ID })
		return startOutcome{res: startStopped}, nil
	}
	rec.Current = t.ID
	rec.Attempts++
	return startOutcome{res: startOK}, nil
}

// draftRecovery is the row of a probe or replacement before its matrix: the failed train's candidate and policy, the
// sequence number after every row, and the recovery it belongs to.
func (r *reread) draftRecovery(rec *recoveryRow, sp recTrainSpec, view PolicyView) *trainRow {
	t := &trainRow{
		V: payloadVersion, Seq: r.sched.Seq + 1, State: stateRunning, Created: r.now, Started: r.now, PrevSlot: r.sched.LastSlot,
		Features: nonNilOf(slices.Clone(sp.feats)), LeftOut: []leftOut{}, Candidate: candidateRow{SHA: sp.cand.SHA, Artifact: sp.cand.ArtifactDigest},
		Policy: policyRow{Revision: view.Revision, InstallRevision: view.InstallRevision},
		Legs:   map[string]string{}, Unsatisfiable: map[string][]string{}, Manifests: []trainManifest{}, Rejections: []rejection{},
		ExpandMerges: nonNilOf(slices.Clone(rec.ExpandMerges)), Jobs: []trainJob{}, Failing: []failingRow{}, Reasons: []string{},
		Kind: sp.kind, Recovery: rec.ID, Ejects: slices.Clone(sp.ejects), Epoch: r.sched.Epoch,
	}
	t.ID = trainName(r.repo, t.Seq)
	t.Fingerprint = fingerprintOf(r.repo, t, nil)
	return t
}

// abortBegin is the end of a train that could not start: a normal train is recorded aborted, a probe or replacement
// stops the line, as any abort of a recovery's train does.
func (r *reread) abortBegin(ctx context.Context, t *trainRow, reason string) error {
	if t.Kind != "" && r.rec != nil {
		return r.stopLine(ctx, r.rec, reasonRecoveryTrainAborted)
	}
	return r.abortNew(ctx, t, reason)
}

// abortRecoveryTrain ends a running probe or replacement that cannot be judged. It gives nothing back and remembers
// nothing as an abort does (no slot, never LastAbort): it stops the line (REC-3).
func (r *reread) abortRecoveryTrain(ctx context.Context, lt *loadedTrain, reason string) error {
	t := &lt.row
	from := t.State
	t.State, t.Reason, t.Finished = stateAborted, reason, r.now
	r.sched.Current = ""
	r.record(t, from)
	if r.rec == nil {
		return nil
	}
	if i := slices.IndexFunc(r.rec.Probes, func(p probeRow) bool { return p.Train == t.ID }); i >= 0 {
		r.rec.Probes[i].Verdict = verdictInconclusive
	}
	if t.Kind == kindReplacement {
		labels, err := r.previousLabels(ctx, t)
		if err != nil {
			return err
		}
		if aerr := r.announce(ctx, t, stateAborted, labels, nil, nil); aerr != nil {
			return aerr
		}
	}
	return r.stopLine(ctx, r.rec, reasonRecoveryTrainAborted)
}

// verdictLeg is the leg a probe of the recovery is judged on, and no other: the exact configuration for switched
// probes, the release defaults for unflagged ones.
func (r *reread) verdictLeg() candidate.Leg {
	if r.rec != nil && r.rec.Kind == recUnflagged {
		return candidate.LegReleaseDefaults
	}
	return candidate.LegExact
}

// probeManifest is the ID of the manifest of the probe's verdict leg.
func (r *reread) probeManifest(lt *loadedTrain) string { return lt.row.Legs[string(r.verdictLeg())] }

// judgeProbe judges a probe on its verdict leg alone (REC-1, REC-2). Qualified is good; a definitely failing mandatory
// gate of the search (matched by its key, never by the check's name) is bad; anything else, a timeout or a failure of
// another gate say, is not an answer, and the line stops. A probe qualifies nothing: no queue,
// no feature row, no index, no label, no receipt, no last run.
func (r *reread) judgeProbe(ctx context.Context, lt *loadedTrain, view PolicyView) error {
	m, ok := lt.manifests[r.probeManifest(lt)]
	if !ok {
		return fmt.Errorf("%w: probe %s has no verdict manifest", ErrCorrupt, lt.row.ID)
	}
	q := candidate.Qualify(m, view.Effective, resultsOf(lt))
	switch q.Verdict {
	case candidate.VerdictError:
		return r.abortRunning(ctx, lt, reasonQualifyError)
	case candidate.VerdictPending:
		r.wait()
		return nil
	case candidate.VerdictQualified:
		return r.completeProbe(ctx, lt, q, verdictGood, "", nil)
	case candidate.VerdictBlocked:
	}
	failing := []candidate.FailingConfiguration{{Legs: lt.matrix.LegsOf(m.ID()), Manifest: m.ID(), Gates: q.Failing}}
	definite := definiteFailures(lt, failing)[m.ID()]
	if len(definite) == 0 {
		return r.completeProbe(ctx, lt, q, verdictInconclusive, reasonProbeInconclusive, nil)
	}
	var hits []string
	for _, g := range definite {
		if d := gateDigest(g); slices.Contains(r.rec.SearchGates, d) {
			hits = append(hits, d)
		}
	}
	slices.Sort(hits)
	hits = slices.Compact(hits)
	if len(hits) == 0 {
		// A gate the failed train did not fail is no evidence about the failure being searched for (REC-1, REC-2).
		return r.completeProbe(ctx, lt, q, verdictInconclusive, reasonProbeUnrelatedFailure, nil)
	}
	i := slices.IndexFunc(r.rec.Probes, func(p probeRow) bool { return p.Train == lt.row.ID })
	if i < 0 {
		return fmt.Errorf("%w: probe %s is not in its recovery", ErrCorrupt, lt.row.ID)
	}
	if r.rec.Probes[i].Role == probeConfirm && !slices.ContainsFunc(hits, func(g string) bool { return slices.Contains(badGatesAtHi(r.rec), g) }) {
		// Two different search gates failed once each, so neither reproduced (P4).
		return r.completeProbe(ctx, lt, q, verdictInconclusive, reasonFailureNotReproduced, nil)
	}
	return r.completeProbe(ctx, lt, q, verdictBad, "", hits)
}

// completeProbe records a probe's verdict and moves the search. reason is the stop of an inconclusive verdict. A
// confirming probe never moves the bounds: a good one stops the line (the failure did not reproduce), a bad one is the
// second failed run of the configuration at Hi. A solo probe is evidence for the receipt alone. A confirming probe of the
// passing bound stops the line when it fails (REC-2). gates are the search gates a bad probe failed; any other verdict
// records none.
func (r *reread) completeProbe(ctx context.Context, lt *loadedTrain, q candidate.Qualification, verdict, reason string, gates []string) error {
	t, rec := &lt.row, r.rec
	from := t.State
	t.State, t.Finished, t.Reason = stateBlocked, r.now, "probe-"+verdict
	if verdict == verdictGood {
		t.State = stateQualified
	}
	t.Failing = []failingRow{}
	if len(q.Failing) > 0 {
		t.Failing = append(t.Failing, failingRow{Legs: legNames(lt.matrix.LegsOf(q.Manifest)), Manifest: q.Manifest, Gates: q.Failing})
	}
	t.CostRecorded = r.s.d.Costs != nil
	r.sched.Current, rec.Current = "", ""
	r.fence = t.Policy.Revision
	r.record(t, from)
	i := slices.IndexFunc(rec.Probes, func(p probeRow) bool { return p.Train == t.ID })
	if i < 0 {
		return fmt.Errorf("%w: probe %s is not in its recovery", ErrCorrupt, t.ID)
	}
	rec.Probes[i].Verdict = verdict
	if verdict == verdictBad {
		rec.Probes[i].Gates = slices.Clone(gates)
	}
	idx, role := rec.Probes[i].Index, rec.Probes[i].Role
	r.wake = true
	// The stop names the probe's failing checks besides those of the failed train (REC-4).
	checks := checksOf(q.Failing)
	switch {
	case verdict == verdictInconclusive:
		return r.stopLineChecks(ctx, rec, reason, checks)
	case role == probeConfirmLo && verdict == verdictBad && idx == 0:
		// The base is the passing bound and it fails again: the same stop as a bad base search probe (REC-2, P4).
		return r.stopLineChecks(ctx, rec, reasonEligibleBaseFails, checks)
	case role == probeConfirmLo && verdict == verdictBad:
		return r.stopLineChecks(ctx, rec, reasonLoNotReproduced, checks)
	case role == probeConfirm && verdict == verdictGood:
		return r.stopLineChecks(ctx, rec, reasonFailureNotReproduced, checks)
	case role == probeConfirmLo:
		// A good passing-bound run is recorded and nothing more: the next re-read submits the inverse.
	case role != probeSearch:
		// A bad confirming probe and a solo probe are recorded and nothing more: Hi stays, and neither stops the line.
	case idx == 0 && verdict == verdictBad && rec.Kind == recSwitched:
		// With every switch off the failure is still there: these switches did not cause it.
		return r.stopLineChecks(ctx, rec, reasonInconclusiveSwitchesOff, checks)
	case idx == 0 && rec.Kind == recUnflagged:
		if verdict == verdictBad {
			return r.stopLineChecks(ctx, rec, reasonEligibleBaseFails, checks)
		}
		rec.BaseProbed = true
	case idx > 0 && verdict == verdictGood:
		rec.Lo = idx
	case idx > 0:
		rec.Hi = idx
	}
	return nil
}

// finishRecovery ends the recovery whose replacement qualified: the culprits leave the queue and are ejected with their
// evidence (REC-1, REC-2). The deciding transaction only changes rows and appends the audit records: the receipts and
// labels are owed, and a later re-read posts them once this decision is committed (see [reread.announceOwed]), so a
// transaction that conflicts leaves no label on a feature that was not ejected.
func (r *reread) finishRecovery(ctx context.Context, lt *loadedTrain) error {
	rec := r.rec
	rec.Phase, rec.Outcome, rec.Current = phaseRecovered, "recovered", ""
	r.sched.Recovery = ""
	if rec.Method == methodSwitchOff {
		return r.ejectFeatures(lt)
	}
	return r.ejectChange(ctx, lt)
}

// issueOf reads the issue of a number and reports whether it is the one with the node: a number that is another node's,
// gone, or a pull request where a feature is expected, is never labelled or answered (SEC-10).
func (r *reread) issueOf(ctx context.Context, number int, node string, wantPR bool) (forge.Issue, bool, error) {
	issue, err := r.s.d.Forge.GetIssue(ctx, r.repo, number)
	if errors.Is(err, forge.ErrNotFound) {
		return forge.Issue{}, false, nil
	}
	if err != nil {
		return forge.Issue{}, false, fmt.Errorf("get an issue: %w", err)
	}
	if issue.NodeID != node || (!wantPR && issue.IsPullRequest) {
		return forge.Issue{}, false, nil
	}
	return issue, true, nil
}

// owe records that the recovery's receipts and labels are not posted yet.
func (r *reread) owe(rec *recoveryRow) error {
	if len(r.sched.Owed) >= MaxOwed {
		return fmt.Errorf("%w: %d announcements are owed already", ErrCorrupt, len(r.sched.Owed))
	}
	rec.Announced = false
	r.sched.Owed = append(r.sched.Owed, rec.ID)
	return nil
}

// ejectFeatures records the features a switched recovery left out: they leave the queue (the run they were ejected
// under only: a newer run of the same feature stays), keep a blocked row marked ejected (their qualification stays
// union-blocked with the failed exact manifest) and are audited with the evidence (REC-1). Their receipts and labels
// are owed.
func (r *reread) ejectFeatures(lt *loadedTrain) error {
	t, rec := &lt.row, r.rec
	for _, c := range rec.Culprits {
		run := ""
		if i := slices.IndexFunc(rec.Features, func(f trainFeature) bool { return f.Node == c.Node }); i >= 0 {
			run = rec.Features[i].RunID
		}
		r.sched.Pending = nonNilOf(slices.DeleteFunc(r.sched.Pending, func(e pendingEntry) bool { return e.Node == c.Node && e.RunID == run }))
		r.featWrites = append(r.featWrites, featureRow{V: payloadVersion, Node: c.Node, Seq: rec.FailedSeq, Verdict: stateBlocked, RunID: run, Ejected: true})
		r.audits = append(r.audits, r.featureRecord("feature-ejected", t.ID, map[string]string{
			"node": c.Node, "number": strconv.Itoa(c.Number), "failed": rec.Failed, attrRecovery: rec.ID, attrReason: c.Reason,
		}))
	}
	return r.owe(rec)
}

// ejectChange records the change an unflagged recovery left out, only now that the replacement qualified: the evidence
// is proved again with the ancestry, and a change that is not proved is recorded as recovered-unproved, audited, and
// left unlabelled (REC-2, REC-3, P4). The audit names the replacement and, for an inverse, the pull request, the merge
// and the verify run; the receipt and the label are owed.
func (r *reread) ejectChange(ctx context.Context, lt *loadedTrain) error {
	t, rec := &lt.row, r.rec
	var c changeRow
	hasChange := len(rec.Culprits) > 0 && rec.Culprits[0].Change != nil
	if hasChange {
		c = *rec.Culprits[0].Change
	}
	var proved bool
	var err error
	switch {
	case !hasChange:
	case rec.Method == methodSourceRevision:
		var has bool
		if has, err = r.s.d.Ancestry.Contains(ctx, r.repo, c.SHA, t.Candidate.SHA); err == nil && !has {
			proved, err = r.s.d.Ancestry.Contains(ctx, r.repo, t.Candidate.SHA, rec.Candidate.SHA)
		}
	case rec.Method == methodInverse:
		if rec.Inverse != nil && commitSHA.MatchString(rec.Inverse.MergeSHA) {
			proved, err = r.s.d.Ancestry.Contains(ctx, r.repo, rec.Inverse.MergeSHA, t.Candidate.SHA)
		}
	}
	if err != nil {
		return fmt.Errorf("prove the replacement's evidence: %w", err)
	}
	attrs := map[string]string{
		"number": strconv.Itoa(c.Number), "sha": c.SHA, "failed": rec.Failed, "probe": confirmTrain(rec), attrRecovery: rec.ID, "method": rec.Method,
		"replacement_sha": t.Candidate.SHA, "replacement_artifact": t.Candidate.Artifact,
	}
	if pass := passTrain(rec); pass != "" {
		attrs["pass_probe"] = pass
	}
	if rec.Method == methodInverse && rec.Inverse != nil {
		attrs["inverse_pr"], attrs["merge_sha"], attrs["verify_run"] = strconv.Itoa(rec.Inverse.PR), rec.Inverse.MergeSHA, rec.Inverse.VerifyRun
	}
	if !hasChange || !proved {
		// The replacement qualified, so the line goes on, but the change is not shown to be out of it: nothing is owed or
		// labelled, and the outcome says so (P4).
		rec.Outcome = outcomeRecoveredUnproved
		r.audits = append(r.audits, r.featureRecord("change-ejection-unproved", t.ID, attrs))
		return nil
	}
	r.audits = append(r.audits, r.featureRecord("change-ejected", t.ID, attrs))
	return r.owe(rec)
}

// confirmTrain is the train ID of the bad confirming probe at the final bound, or "".
func confirmTrain(rec *recoveryRow) string {
	if i := slices.IndexFunc(rec.Probes, func(p probeRow) bool {
		return p.Role == probeConfirm && p.Index == rec.Hi && p.Verdict == verdictBad
	}); i >= 0 {
		return rec.Probes[i].Train
	}
	return ""
}

// passTrain is the train ID of the good confirming probe of the passing bound, or "".
func passTrain(rec *recoveryRow) string {
	if i := slices.IndexFunc(rec.Probes, func(p probeRow) bool {
		return p.Role == probeConfirmLo && p.Index == rec.Lo && p.Verdict == verdictGood
	}); i >= 0 {
		return rec.Probes[i].Train
	}
	return ""
}

// owedWrite is a recovery row whose announcements this re-read posted: it is put with Announced set.
type owedWrite struct {
	held heldRow
	rec  recoveryRow
}

// announceOwed posts the receipts and labels of the ejections decided by earlier re-reads and marks them announced
// (REC-1, REC-2). It is the first thing a re-read does, so an ejection is announced only after the transaction that
// decided it committed. Every effect is idempotent (the same markers) and behind the halt rule; an error leaves the
// announcement owed. A recovery row that is damaged is audited and given up: there is nothing to announce from.
func (r *reread) announceOwed(ctx context.Context) error {
	for _, id := range slices.Clone(r.sched.Owed) {
		rec, held, err := r.s.readRecoveryHeld(ctx, r.repo, id)
		if err == nil && !rec.Announced {
			err = r.announceEjection(ctx, &rec)
		}
		switch {
		case err == nil && rec.Announced:
			// Posted already (a re-read that failed after the put): nothing is posted or written again.
		case errors.Is(err, ErrCorrupt):
			r.audits = append(r.audits, r.featureRecord("ejection-announcement-lost", r.subjectTrain(""), map[string]string{
				attrRecovery: clipText(id, maxRejectionText), attrReason: reasonRecoveryRowDamaged,
			}))
		case err != nil:
			return err
		default:
			rec.Announced = true
			r.owedWrites = append(r.owedWrites, owedWrite{held: held, rec: rec})
		}
		r.sched.Owed = slices.DeleteFunc(r.sched.Owed, func(o string) bool { return o == id })
	}
	r.sched.Owed = nonNilOrNil(r.sched.Owed)
	return nil
}

// nonNilOrNil makes an empty list nil, so the row omits it.
func nonNilOrNil[T any](s []T) []T {
	if len(s) == 0 {
		return nil
	}
	return s
}

// announceEjection posts the receipt and the label of each ejected feature or of the ejected change.
func (r *reread) announceEjection(ctx context.Context, rec *recoveryRow) error {
	seq, ok := seqOf(r.repo, rec.Replacement)
	if !ok || rec.Phase != phaseRecovered || (rec.Kind == recSwitched) != (rec.Method == methodSwitchOff) {
		return fmt.Errorf("%w: recovery %s has nothing to announce", ErrCorrupt, rec.ID)
	}
	repl, err := r.s.readTrainRow(ctx, r.repo, seq)
	if err != nil {
		return fmt.Errorf("read the replacement: %w", err)
	}
	// A forge write follows from the replacement alone: it must be this recovery's own, and qualified (SEC-10).
	if repl.Kind != kindReplacement || repl.State != stateQualified || repl.Recovery != rec.ID {
		return fmt.Errorf("%w: recovery %s names a replacement that did not qualify", ErrCorrupt, rec.ID)
	}
	if rec.Method != methodSwitchOff {
		return r.announceChange(ctx, rec, &repl)
	}
	failed, err := r.s.readTrainRow(ctx, r.repo, rec.FailedSeq)
	if err != nil {
		return fmt.Errorf("read the failed train: %w", err)
	}
	probe, perr := r.confirmingProbe(ctx, rec)
	if perr != nil {
		return perr
	}
	// Only a solo probe that passed has a train to cite: a refused one has none.
	var solo *trainRow
	soloI := slices.IndexFunc(rec.Probes, func(p probeRow) bool { return p.Role == probeSolo && p.Verdict == verdictGood })
	if row, ok, serr := r.readProbe(ctx, rec, soloI, "solo"); serr != nil {
		return serr
	} else if ok {
		solo = &row
	}
	for _, c := range rec.Culprits {
		issue, found, ierr := r.issueOf(ctx, c.Number, c.Node, false)
		if ierr != nil {
			return ierr
		}
		if !found {
			continue
		}
		if perr := r.s.postReceipt(ctx, r.repo, c.Number, markerLine(repl.markerID(), "ejected"), renderEjected(c, rec, &failed, probe, solo, &repl)); perr != nil {
			return perr
		}
		if lerr := r.s.setLabel(ctx, r.repo, issue, labelEjected); lerr != nil {
			return lerr
		}
	}
	return nil
}

// readProbe reads the train of the probe at i: it is false when there is none, as a refused probe has none.
func (r *reread) readProbe(ctx context.Context, rec *recoveryRow, i int, what string) (trainRow, bool, error) {
	if i < 0 || i >= len(rec.Probes) {
		return trainRow{}, false, nil
	}
	pseq, ok := seqOf(r.repo, rec.Probes[i].Train)
	if !ok {
		return trainRow{}, false, nil
	}
	row, err := r.s.readTrainRow(ctx, r.repo, pseq)
	if err != nil {
		return trainRow{}, false, fmt.Errorf("read the %s probe: %w", what, err)
	}
	return row, true, nil
}

// confirmingProbe reads the train of the bad confirming probe at the final bound, or nil when there is none.
func (r *reread) confirmingProbe(ctx context.Context, rec *recoveryRow) (*trainRow, error) {
	i := slices.IndexFunc(rec.Probes, func(p probeRow) bool {
		return p.Role == probeConfirm && p.Index == rec.Hi && p.Verdict == verdictBad
	})
	row, ok, err := r.readProbe(ctx, rec, i, "confirming")
	if err != nil || !ok {
		return nil, err
	}
	return &row, nil
}

// announceChange posts the receipt and the label of the change an unflagged recovery left out.
func (r *reread) announceChange(ctx context.Context, rec *recoveryRow, repl *trainRow) error {
	if len(rec.Culprits) == 0 || rec.Culprits[0].Change == nil {
		return fmt.Errorf("%w: recovery %s names no change", ErrCorrupt, rec.ID)
	}
	c := *rec.Culprits[0].Change
	issue, ok, err := r.issueOf(ctx, c.Number, c.Node, true)
	if err != nil || !ok {
		return err
	}
	probe, err := r.confirmingProbe(ctx, rec)
	if err != nil {
		return err
	}
	if perr := r.s.postReceipt(ctx, r.repo, c.Number, markerLine(repl.markerID(), "change-ejected"), renderChangeEjected(rec, c, probe, repl)); perr != nil {
		return perr
	}
	return r.s.setLabel(ctx, r.repo, issue, labelEjected)
}
