// Copyright 2026 The Lightsout Authors
// SPDX-License-Identifier: Apache-2.0

package union

import (
	"context"
	"crypto/sha256"
	"encoding/binary"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"maps"
	"regexp"
	"slices"
	"strconv"
	"strings"
	"time"
	"unicode/utf8"

	"github.com/elliott-davis/lightsout/internal/acceptance"
	"github.com/elliott-davis/lightsout/internal/audit"
	"github.com/elliott-davis/lightsout/internal/candidate"
	"github.com/elliott-davis/lightsout/internal/forge"
	"github.com/elliott-davis/lightsout/internal/intake"
	"github.com/elliott-davis/lightsout/internal/store"
)

var (
	commitSHA = regexp.MustCompile(`^(?:[0-9a-f]{40}|[0-9a-f]{64})$`)
	sha256Ref = regexp.MustCompile(`^sha256:[0-9a-f]{64}$`)
)

// attrReason is the audit attribute that names why.
const (
	attrReason   = "reason"
	attrNode     = "node"
	attrTrain    = "train"
	attrNumber   = "number"
	attrRecovery = "recovery"
	attrRun      = "run"
)

// rowSlack is the room a train row keeps free below the payload limit.
const rowSlack = 64 << 10

// ErrBadCandidate says a candidate carries a malformed SHA or digest.
var ErrBadCandidate = errors.New("union: malformed candidate")

// terminal reports whether a qualification reason says the feature is gone for good: it is dropped from the
// schedule. Every other reason is a feature that may pass again.
func terminal(reason string) bool {
	switch reason {
	case acceptance.QualNoPlan, acceptance.QualNotFeature, acceptance.QualIssueClosed, acceptance.QualUnverifiedMerge:
		return true
	}
	return false
}

// idle runs when no train is running: it decides whether a train is due (PIP-11) and starts, skips or waits. After a
// train that could not start it waits min(interval, [Config.AbortBackoff]) from the abort, whatever changed, with no
// roll to a weekday: the abort's inputs are checked again once it has passed. An abort time after the clock (the clock
// stepped back, or a stored row is bad) is clamped to now and the clamp is saved with the schedule, so the wait is at
// most min(interval, AbortBackoff) from the moment the skew was seen and never runs to the stored time.
func (r *reread) idle(ctx context.Context) error {
	cadence, err := r.s.d.Cadence.TrainCadence(ctx, r.repo)
	if err != nil {
		return fmt.Errorf("read the train cadence: %w", err)
	}
	if cadence <= 0 {
		return errors.New("union: the train cadence must be positive")
	}
	interval := Interval(cadence, r.sched.lastRunDuration())
	due := NextDue(r.sched.LastSlot, interval, r.now)
	if due.After(r.now) {
		r.sched.After = due
		return nil
	}
	if a := r.sched.LastAbort; a != nil && !a.At.IsZero() {
		// A train that could not start is tried again when its inputs change, but no sooner than a backoff after the
		// abort, so a stream of changes does not become a stream of aborted rows and pages (P6, PIP-11).
		if a.At.After(r.now) {
			a.At = r.now
		}
		if until := a.At.Add(min(interval, r.s.cfg.AbortBackoff)); r.now.Before(until) {
			r.sched.After = until
			return nil
		}
	}
	return r.startTrain(ctx, interval)
}

func (r *reread) wait() {
	r.sched.After = r.now.Add(r.s.cfg.PollEvery)
}

// requalify reads each pending entry's qualification fresh (PIP-3): a terminal one is dropped, one that is not
// passed is left out of this train with its reason, and one that passed under another run is newly accepted again. It
// does not evict: that waits for the unusable drop ([reread.evictFull]).
func (r *reread) requalify(ctx context.Context) (passed map[string]acceptance.Qualification, left []leftOut, err error) {
	passed = map[string]acceptance.Qualification{}
	var keep []pendingEntry
	for _, e := range r.sched.Pending {
		q, qerr := r.s.d.Accepted.Qualification(ctx, r.repo, e.Number)
		if qerr != nil {
			return nil, nil, fmt.Errorf("read the qualification of a feature: %w", qerr)
		}
		switch {
		case q.Passed:
			if q.RunID != e.RunID {
				e.RunID, e.Train, e.Finished = q.RunID, "", 0
			}
			passed[e.Node] = q
		case terminal(q.Reason):
			continue
		default:
			left = append(left, leftOut{Node: e.Node, Number: e.Number, Reason: q.Reason})
		}
		keep = append(keep, e)
	}
	r.sched.Pending = nonNilOf(keep)
	return passed, left, nil
}

// reasonQueueFull is the reason of the feature-dropped record of an entry evicted from a full queue.
const reasonQueueFull = "queue-full"

// acceptanceLost reports whether a not-passed reason says the entry's Acceptance no longer holds ([acceptance.QualNotPassed],
// plan-changed, intent-changed, stale-candidate): its next pass adds it again through [Service.FeaturePassed], so
// evicting it loses nothing. Any other reason (plan-not-ready, run-not-final, ...) is an entry whose Acceptance pass
// stands and is reported once only, so evicting it loses the pass.
func acceptanceLost(reason string) bool {
	switch reason {
	case acceptance.QualNotPassed, acceptance.QualPlanChanged, acceptance.QualIntentChanged, acceptance.QualStaleCandidate:
		return true
	}
	return false
}

// evictFull frees a full queue of entries that cannot join a train (PIP-11, P6). It runs after the terminal and the
// unusable (no switch key, plan mismatch) entries are dropped, so one re-read never evicts and pages for an entry the
// drop would have made room for anyway. left holds the not-passed reasons read by [reread.requalify]; the evicted
// entries are removed from it, and the rest is returned. It acts only while the queue still fills [Config.MaxPending]:
//
//   - every entry whose Acceptance no longer holds ([acceptanceLost]) is evicted, audited as feature-dropped (reason
//     queue-full, qualification the reason read) and the owner is paged once for all of them, under a key that is
//     stable for the same set of node and run pairs. Their next pass adds them again, so no pass is lost;
//   - when none of those exists and no usable passed entry remains (a real wedge: nothing in the queue can ever join a
//     train), the earliest accepted of the others (plan-not-ready, run-not-final, ...) is evicted, audited the same way
//     and paged under [ReasonFeatureEvictedNeedsRun]. Its Acceptance pass stands and is reported once only, so it
//     rejoins only when a new Acceptance run passes: this is the last resort;
//   - otherwise nothing is evicted: a usable passed entry drains through a train.
func (r *reread) evictFull(ctx context.Context, passed map[string]acceptance.Qualification, left []leftOut) ([]leftOut, error) {
	if len(r.sched.Pending) < r.s.cfg.MaxPending {
		return left, nil
	}
	reasonOf := map[string]string{}
	for _, l := range left {
		if r.sched.pendingIndex(l.Node) >= 0 {
			reasonOf[l.Node] = l.Reason
		}
	}
	var lost, other []pendingEntry
	usablePassed := false
	for _, e := range r.sched.Pending {
		why, notPassed := reasonOf[e.Node]
		switch {
		case !notPassed:
			if _, ok := passed[e.Node]; ok {
				usablePassed = true
			}
		case acceptanceLost(why):
			lost = append(lost, e)
		default:
			other = append(other, e)
		}
	}
	var victims []pendingEntry
	reason := ReasonFeatureEvicted
	switch {
	case len(lost) > 0:
		victims = lost
	case len(other) > 0 && !usablePassed:
		first := other[0]
		for _, e := range other[1:] {
			if e.AcceptedAt.Before(first.AcceptedAt) {
				first = e
			}
		}
		victims, reason = []pendingEntry{first}, ReasonFeatureEvictedNeedsRun
	default:
		return left, nil
	}
	var pairs []string
	for _, e := range victims {
		pairs = append(pairs, e.Node+":"+e.RunID)
		r.audits = append(r.audits, r.featureRecord("feature-dropped", trainName(r.repo, r.sched.Seq+1), map[string]string{
			attrNode: e.Node, attrNumber: strconv.Itoa(e.Number), attrRun: e.RunID, attrReason: reasonQueueFull, "qualification": reasonOf[e.Node],
		}))
		r.sched.Pending = nonNilOf(slices.DeleteFunc(r.sched.Pending, func(p pendingEntry) bool { return p.Node == e.Node }))
		left = slices.DeleteFunc(left, func(l leftOut) bool { return l.Node == e.Node })
	}
	slices.Sort(pairs)
	sum := sha256.Sum256([]byte(strings.Join(pairs, "\n")))
	key := "union-page:feature-evicted:" + repoHex(r.repo) + ":" + hex.EncodeToString(sum[:])
	if len(victims) == 1 {
		// A single victim keeps its own key, the run last.
		one := sha256.Sum256([]byte(victims[0].Node))
		key = "union-page:feature-evicted:" + repoHex(r.repo) + ":" + hex.EncodeToString(one[:]) + ":" + victims[0].RunID
	}
	if err := r.s.page(ctx, Page{Key: key, Repo: r.repo, Reason: reason}); err != nil {
		return nil, err
	}
	return left, nil
}

// planOf reads the plan of a feature and returns its switch key, or the reason the feature cannot join a train: it is
// not a feature with a key, or its plan is not the plan of the issue it was accepted under (the plan must name this
// repository, the number and the node; a transfer moves the plan elsewhere, SEC-10).
func (r *reread) planOf(ctx context.Context, node string, number int) (key, reason string, err error) {
	view, err := r.s.d.Plans.Plan(ctx, node)
	if err != nil {
		return "", "", fmt.Errorf("read a feature's plan: %w", err)
	}
	switch {
	case view.Repo != r.repo || view.Number != number || (view.Node != "" && view.Node != node):
		return "", reasonLeftOutPlanMismatch, nil
	case view.Kind != intake.TypeFeature || view.Key == "":
		return "", reasonLeftOutNoKey, nil
	}
	return view.Key, "", nil
}

// startTrain is a due repository with no running train (PIP-11): it re-reads every accepted feature, skips the train
// when nothing new would join it, and otherwise picks a candidate, checks what the train would be, and either starts
// it or aborts it, once.
func (r *reread) startTrain(ctx context.Context, interval time.Duration) error {
	passed, left, err := r.requalify(ctx)
	if err != nil {
		return err
	}
	prop, propPassed, propLeft, err := r.headProposal(ctx)
	if err != nil {
		return err
	}
	unresolved := r.unresolvedMerges()
	// A stopped line starts a train again only on a changed candidate or policy, and then with whatever it carries,
	// new work or none (REC-4): the train that qualifies is what ends the stop.
	stopped := r.sched.Stop != nil
	if !stopped && !r.hasWork(passed, prop, unresolved) {
		// No members are picked, so there is no unusable drop to wait for: a full queue with no passed entry to carry
		// (hasWork would be true) is all entries that cannot join, and is freed before the skip.
		if _, eerr := r.evictFull(ctx, passed, left); eerr != nil {
			return eerr
		}
		return r.skip(interval)
	}
	sp, err := r.members(ctx, passed, propPassed, prop, append(left, propLeft...))
	if err != nil {
		return err
	}
	if sp.left, err = r.evictFull(ctx, passed, sp.left); err != nil {
		return err
	}
	sp.unresolved = unresolved
	if !stopped && !r.hasNewWork(sp) {
		// What was newly accepted cannot join (no switch key, a plan that is not its own, a train that is full): a
		// train of nothing new would only repeat the release defaults.
		return r.skip(interval)
	}
	sp.contains = containsOf(sp.feats, unresolved)

	cand, ok, err := r.candidate(ctx, sp.contains)
	if err != nil || !ok {
		return err
	}
	view, err := r.s.d.Policies.UnionPolicy(ctx, r.repo)
	if err != nil {
		return fmt.Errorf("read the union policy: %w", err)
	}
	if !validView(view) {
		return errors.New("union: the policy view is malformed or inconsistent")
	}
	if st := r.sched.Stop; st != nil && st.sameInputs(candidateRow{SHA: cand.SHA, Artifact: cand.ArtifactDigest}, policyRow{Revision: view.Revision, InstallRevision: view.InstallRevision}) {
		// The candidate and policy (both revisions) that stopped the line, or the last a resume tried and blocked on:
		// nothing changed that could change the answer.
		r.wait()
		return nil
	}
	if eerr := r.ensureEpoch(); eerr != nil {
		return eerr
	}
	t := r.draft(sp, cand, view)
	if a := r.sched.LastAbort; a != nil && a.Fingerprint == t.Fingerprint {
		// The same inputs were aborted already: nothing changed that could change the answer.
		r.wait()
		return nil
	}
	if reason, aerr := r.checkInputs(ctx, t, sp.contains); aerr != nil || reason != "" {
		if aerr != nil {
			return aerr
		}
		return r.abortNew(ctx, t, reason)
	}
	return r.buildAndBegin(ctx, t, sp, view)
}

// startPlan is what a train is made of before its candidate is known.
type startPlan struct {
	feats      []trainFeature
	left       []leftOut
	prop       *proposalEntry
	unresolved []string
	contains   []string
}

// hasWork reports whether a train has something to do: a newly accepted passed feature, a usable proposal or an
// expand merge no qualified train contains yet.
func (r *reread) hasWork(passed map[string]acceptance.Qualification, prop *proposalEntry, unresolved []string) bool {
	if prop != nil || len(unresolved) > 0 {
		return true
	}
	full := len(r.sched.Pending) >= r.s.cfg.MaxPending
	for i := range r.sched.Pending {
		e := &r.sched.Pending[i]
		// A full queue of carried features is work too: the train qualifies them or moves them towards parking, and
		// the queue drains instead of deferring every new pass for good (PIP-11, P6).
		if _, ok := passed[e.Node]; ok && (e.Train == "" || full) {
			return true
		}
	}
	return false
}

// hasNewWork reports whether the train still has something to do after the members were picked: a newly accepted
// feature that joined, a proposal or an expand merge no qualified train contains yet. Carried features alone are not,
// unless the queue is full of them.
func (r *reread) hasNewWork(sp startPlan) bool {
	if sp.prop != nil || len(sp.unresolved) > 0 {
		return true
	}
	full := len(r.sched.Pending) >= r.s.cfg.MaxPending
	return slices.ContainsFunc(sp.feats, func(f trainFeature) bool {
		i := r.sched.pendingIndex(f.Node)
		return i >= 0 && (r.sched.Pending[i].Train == "" || full)
	})
}

// unresolvedMerges are the sorted distinct expand merges no qualified train contains yet.
func (r *reread) unresolvedMerges() []string {
	var out []string
	for i := range r.sched.ExpandPending {
		if e := &r.sched.ExpandPending[i]; e.Train == "" {
			out = append(out, e.ExpandMerge)
		}
	}
	slices.Sort(out)
	return slices.Compact(out)
}

// members picks the features of the train: the proposal's first, then the passed entries in order, up to the most a
// train carries, each with its switch key. A feature that cannot join is left out with its reason, and a proposal one of
// whose members cannot join is dropped from this train, because it cannot be tested.
func (r *reread) members(ctx context.Context, passed, propPassed map[string]acceptance.Qualification, prop *proposalEntry, left []leftOut) (startPlan, error) {
	sp := startPlan{prop: prop, left: left}
	add := func(node string, number int, q acceptance.Qualification) error {
		if slices.ContainsFunc(sp.feats, func(f trainFeature) bool { return f.Node == node }) {
			return nil
		}
		if len(sp.feats) >= MaxTrainFeatures {
			sp.left = append(sp.left, leftOut{Node: node, Number: number, Reason: reasonLeftOutTrainMax})
			return nil
		}
		key, reason, err := r.planOf(ctx, node, number)
		if err != nil {
			return err
		}
		if reason != "" {
			sp.left = append(sp.left, leftOut{Node: node, Number: number, Reason: reason})
			return nil
		}
		sp.feats = append(sp.feats, trainFeature{Node: node, Number: number, RunID: q.RunID, SwitchKey: key, AcceptanceCandidate: q.CandidateSHA})
		return nil
	}
	if prop != nil {
		for _, m := range prop.Members {
			if err := add(m.Node, m.Number, propPassed[m.Node]); err != nil {
				return startPlan{}, err
			}
		}
	}
	// Newly accepted features come before carried ones, so a full train never leaves a new feature out for a carried one.
	for _, carried := range []bool{false, true} {
		for i := range r.sched.Pending {
			e := &r.sched.Pending[i]
			q, ok := passed[e.Node]
			if !ok || (e.Train != "") != carried {
				continue
			}
			if err := add(e.Node, e.Number, q); err != nil {
				return startPlan{}, err
			}
		}
	}
	r.dropUnusable(sp.left)
	if prop != nil && slices.ContainsFunc(prop.Members, func(m memberRef) bool {
		return !slices.ContainsFunc(sp.feats, func(f trainFeature) bool { return f.Node == m.Node })
	}) {
		sp.prop = nil
		if r.unusableMember(sp, prop) {
			// A member that has no switch key or whose plan is not its own never becomes usable: the head is dropped
			// for good, or it would hold up every proposal behind it.
			r.dropHeadProposal("member-unusable")
		}
	}
	return sp, nil
}

// dropUnusable removes from the queue, with an audit record and no page, each feature left out because it has no switch
// key or its plan is not its own: such a feature never becomes usable by waiting, and it would keep a full queue full. A
// replan or a new Acceptance run adds it again through [Service.FeaturePassed].
func (r *reread) dropUnusable(left []leftOut) {
	for _, l := range left {
		if l.Reason != reasonLeftOutNoKey && l.Reason != reasonLeftOutPlanMismatch {
			continue
		}
		i := r.sched.pendingIndex(l.Node)
		if i < 0 {
			continue
		}
		e := r.sched.Pending[i]
		r.sched.Pending = nonNilOf(slices.Delete(r.sched.Pending, i, i+1))
		r.audits = append(r.audits, r.featureRecord("feature-dropped", trainName(r.repo, r.sched.Seq+1), map[string]string{
			attrNode: e.Node, attrNumber: strconv.Itoa(e.Number), attrRun: e.RunID, attrReason: l.Reason,
		}))
	}
}

// featureRecord is an audit record about a feature in the queue.
func (r *reread) featureRecord(target, subjectID string, attrs map[string]string) audit.Record {
	return audit.Record{
		Actor:           r.s.actor(),
		TemplateVersion: r.s.cfg.BuildVersion,
		Subject:         audit.Subject{Kind: audit.SubjectTrain, Repo: string(r.repo), ID: subjectID},
		Action:          audit.ActionStateTransition,
		Target:          target,
		Outcome:         "ok",
		Attrs:           attrs,
	}
}

// unusableMember reports whether a member of the proposal was left out for a reason that does not pass with time.
func (r *reread) unusableMember(sp startPlan, prop *proposalEntry) bool {
	return slices.ContainsFunc(sp.left, func(l leftOut) bool {
		return (l.Reason == reasonLeftOutNoKey || l.Reason == reasonLeftOutPlanMismatch) &&
			slices.ContainsFunc(prop.Members, func(m memberRef) bool { return m.Node == l.Node })
	})
}

// containsOf is the sorted distinct commits the candidate must contain: each feature's acceptance candidate and every
// unresolved expand merge.
func containsOf(feats []trainFeature, unresolved []string) []string {
	var out []string
	for i := range feats {
		out = append(out, feats[i].AcceptanceCandidate)
	}
	out = append(out, unresolved...)
	slices.Sort(out)
	return slices.Compact(out)
}

// candidate asks for the train candidate. It is not ok when there is none yet: the train waits and writes no row.
func (r *reread) candidate(ctx context.Context, contains []string) (Candidate, bool, error) {
	cand, err := r.s.d.Candidates.TrainCandidate(ctx, CandidateRequest{Repo: r.repo, Contains: slices.Clone(contains)})
	if errors.Is(err, ErrCandidateUnavailable) {
		r.wait()
		return Candidate{}, false, nil
	}
	if err != nil {
		return Candidate{}, false, fmt.Errorf("ask for a train candidate: %w", err)
	}
	if !commitSHA.MatchString(cand.SHA) || !sha256Ref.MatchString(cand.ArtifactDigest) {
		return Candidate{}, false, ErrBadCandidate
	}
	return cand, true, nil
}

// draft is the row of the train as far as it is known before the matrix: its members, candidate, policy and the
// fingerprint of those.
func (r *reread) draft(sp startPlan, cand Candidate, view PolicyView) *trainRow {
	t := &trainRow{
		V: payloadVersion, Seq: r.sched.Seq + 1, State: stateRunning, Created: r.now, Started: r.now, PrevSlot: r.sched.LastSlot,
		Features: nonNilOf(sp.feats), LeftOut: nonNilOf(sp.left), Candidate: candidateRow{SHA: cand.SHA, Artifact: cand.ArtifactDigest},
		Policy: policyRow{Revision: view.Revision, InstallRevision: view.InstallRevision},
		Legs:   map[string]string{}, Unsatisfiable: map[string][]string{}, Manifests: []trainManifest{}, Rejections: []rejection{},
		ExpandMerges: nonNilOf(sp.unresolved), Jobs: []trainJob{}, Failing: []failingRow{}, Reasons: []string{},
		Epoch: r.sched.Epoch,
	}
	t.ID = trainName(r.repo, t.Seq)
	if sp.prop != nil {
		t.ProposalRef = sp.prop.Ref
	}
	t.Fingerprint = fingerprintOf(r.repo, t, sp.prop)
	return t
}

// checkInputs proves the candidate contains every commit it must (PIP-3) and that no train holds both phases of a
// migration (PIP-9). A reason is the abort's.
func (r *reread) checkInputs(ctx context.Context, t *trainRow, contains []string) (string, error) {
	for _, c := range contains {
		ok, err := r.s.d.Ancestry.Contains(ctx, r.repo, c, t.Candidate.SHA)
		if err != nil {
			return "", fmt.Errorf("check ancestry of the candidate: %w", err)
		}
		if !ok {
			return reasonNotContaining, nil
		}
	}
	ok, err := r.phasesHold(ctx, t)
	if err != nil {
		return "", err
	}
	if !ok {
		return reasonBothPhases, nil
	}
	return "", nil
}

// maxRebuilds is the most times one re-read builds the matrix again to isolate what a candidate rejects.
const maxRebuilds = 2

// buildAndBegin builds the matrix and starts the train, or aborts it when the matrix is rejected, or waits when the
// tree or the verifier cannot be read. A rejection that a member feature or the proposal caused does not wedge the
// others: the features whose switch the candidate lacks are left out and the matrix is built again, and a proposal the
// candidate still rejects is consumed and the train runs without it. At most [maxRebuilds] rebuilds are made. Only a
// rejection that is not isolated aborts the train.
func (r *reread) buildAndBegin(ctx context.Context, t *trainRow, sp startPlan, view PolicyView) error {
	orig := *t
	cur := sp
	mx, err := r.buildMatrix(ctx, t, cur, view)
	var first, culprit *candidate.MatrixRejectError
	var consumed *proposalEntry
	triedFeatures := false
	for range maxRebuilds {
		var mre *candidate.MatrixRejectError
		if !errors.As(err, &mre) {
			break
		}
		if first == nil {
			first = mre
		}
		if mre.Has(candidate.CodeUnverifiedArtifact) {
			break
		}
		next := cur
		var dropped *proposalEntry
		if bad := badSwitches(cur, mre); len(bad) > 0 && !triedFeatures {
			triedFeatures = true
			next = cur.without(bad)
		} else if cur.prop != nil {
			dropped = cur.prop
			next.prop = nil
		} else {
			break
		}
		if !r.hasNewWork(next) {
			break
		}
		cur = next
		if dropped != nil {
			consumed, culprit = dropped, mre
		}
		r.redraft(t, cur)
		mx, err = r.buildMatrix(ctx, t, cur, view)
	}
	var mre *candidate.MatrixRejectError
	switch {
	case errors.As(err, &mre):
		// Not isolated: the train is what it was drafted as, and it aborts, once, with the first rejection.
		*t = orig
		t.Rejections = rejectionsOf(first)
		reason := reasonRejected
		if first.Has(candidate.CodeUnverifiedArtifact) {
			reason = reasonUnverified
		}
		return r.abortNew(ctx, t, reason)
	case errors.Is(err, candidate.ErrUnverifiedArtifact):
		*t = orig
		return r.abortNew(ctx, t, reasonUnverified)
	case errors.Is(err, candidate.ErrInvalidInput):
		return fmt.Errorf("build the matrix: %w", err)
	case err != nil:
		// The tree or the verifier could not be read: the answer is unknown, so the train waits.
		r.s.cfg.Logger.WarnContext(ctx, "union_matrix_unavailable")
		r.wait()
		return nil //nolint:nilerr // an unreadable tree or verifier is not a verdict: the train waits and asks again
	}
	if consumed != nil {
		if perr := r.consumeRejected(ctx, t, consumed, culprit); perr != nil {
			return perr
		}
	}
	return r.begin(ctx, t, mx)
}

// buildMatrix builds the matrix of the plan.
func (r *reread) buildMatrix(ctx context.Context, t *trainRow, sp startPlan, view PolicyView) (candidate.Matrix, error) {
	in := candidate.MatrixInput{
		Input: candidate.Input{
			Forge: r.s.cfg.Forge, Repo: r.repo, Source: t.Candidate.SHA, ArtifactDigest: t.Candidate.Artifact, Policy: view.Effective,
		},
		Accepted: acceptedKeys(sp.feats),
	}
	if sp.prop != nil {
		in.Exact = &candidate.Proposal{Values: maps.Clone(sp.prop.Values)}
		for _, d := range sp.prop.Dependencies {
			in.Dependencies = append(in.Dependencies, candidate.Dependency(d))
		}
	}
	mx, err := candidate.BuildMatrix(ctx, r.s.d.Trees, r.s.d.Verifier, in)
	if err != nil {
		return candidate.Matrix{}, fmt.Errorf("build the matrix: %w", err)
	}
	return mx, nil
}

// badSwitches are the switch keys of members that the candidate's tree lacks or cannot switch, with the reason a
// feature of the key is left out.
func badSwitches(sp startPlan, mre *candidate.MatrixRejectError) map[string]string {
	out := map[string]string{}
	for _, re := range mre.Legs {
		for _, rs := range re.Reasons {
			if !slices.ContainsFunc(sp.feats, func(f trainFeature) bool { return f.SwitchKey == rs.Key }) {
				continue
			}
			if reason := leftOutReasonOf(rs.Code); reason != "" {
				out[rs.Key] = reason
			}
		}
	}
	return out
}

// leftOutReasonOf is the reason a feature is left out for a rejection code about its switch, or "".
func leftOutReasonOf(c candidate.Code) string {
	if c == candidate.CodeUnknownFlag {
		return reasonLeftOutNotInTree
	}
	if c == candidate.CodeNotSwitchable {
		return reasonLeftOutNotSwitchable
	}
	return ""
}

// without leaves the features of the keys out, with their reasons. A proposal one of whose members is left out is
// dropped from this train: it cannot be tested.
func (sp startPlan) without(bad map[string]string) startPlan {
	out := sp
	out.feats, out.left = nil, slices.Clone(sp.left)
	for _, f := range sp.feats {
		if reason, isBad := bad[f.SwitchKey]; isBad {
			out.left = append(out.left, leftOut{Node: f.Node, Number: f.Number, Reason: reason})
			continue
		}
		out.feats = append(out.feats, f)
	}
	if sp.prop != nil && slices.ContainsFunc(sp.prop.Members, func(m memberRef) bool {
		return !slices.ContainsFunc(out.feats, func(f trainFeature) bool { return f.Node == m.Node })
	}) {
		out.prop = nil
	}
	out.contains = containsOf(out.feats, out.unresolved)
	return out
}

// redraft sets what the plan changes on the draft of the train: its features, what was left out and its proposal. The
// fingerprint stays the one of the original draft, the inputs startTrain compares with the last abort: an abort of an
// isolated train must stop the same inputs from being drafted again (P6).
func (r *reread) redraft(t *trainRow, sp startPlan) {
	t.Features, t.LeftOut, t.ProposalRef = nonNilOf(sp.feats), nonNilOf(sp.left), ""
	if sp.prop != nil {
		t.ProposalRef = sp.prop.Ref
	}
}

// consumeRejected removes a proposal the candidate rejected although the train runs without it: it keeps its
// rejections and a reason on the train row, audits it and pages once for it.
func (r *reread) consumeRejected(ctx context.Context, t *trainRow, p *proposalEntry, mre *candidate.MatrixRejectError) error {
	r.sched.Proposals = nonNilOf(slices.DeleteFunc(r.sched.Proposals, func(e proposalEntry) bool { return e.Ref == p.Ref }))
	t.Rejections = rejectionsOf(mre)
	t.Reasons = []string{reasonProposalRejected}
	r.auditProposal("proposal-rejected", p.Ref, map[string]string{attrTrain: t.ID, "rejections": strconv.Itoa(len(t.Rejections))})
	return r.s.page(ctx, Page{Key: "union-page:proposal-rejected:" + repoHex(r.repo) + ":" + p.Ref, Repo: r.repo, Reason: ReasonProposalRejected})
}

// acceptedKeys is the sorted distinct switch keys of the members.
func acceptedKeys(feats []trainFeature) []string {
	keys := []string{}
	for _, f := range feats {
		keys = append(keys, f.SwitchKey)
	}
	slices.Sort(keys)
	return slices.Compact(keys)
}

// rejectionsOf keeps the codes and keys of the rejected legs, bounded. The keys are repository text: they are
// escaped where they are shown.
func rejectionsOf(mre *candidate.MatrixRejectError) []rejection {
	var out []rejection
	for _, l := range candidate.Legs() {
		re := mre.Legs[l]
		if re == nil {
			continue
		}
		for _, rs := range re.Reasons {
			if len(out) >= maxRejections {
				return out
			}
			out = append(out, rejection{Leg: string(l), Code: string(rs.Code), Key: clipText(rs.Key, maxRejectionText), Detail: unsatDetail(rs)})
		}
	}
	return nonNilOf(out)
}

// unsatDetail keeps only the static closure codes of an unsatisfiable extreme, so no repository text reaches a row or
// a receipt. Other reasons have no detail.
func unsatDetail(rs candidate.Reason) string {
	if rs.Code != candidate.CodeUnsatisfiableExtreme {
		return ""
	}
	var kept []string
	for _, p := range strings.Split(rs.Detail, ",") {
		switch p {
		case candidate.UnsatConflictsAccepted, candidate.UnsatConflictsPrerequisite, candidate.UnsatUnacceptedPrerequisite:
			kept = append(kept, p)
		}
	}
	return clipText(strings.Join(kept, ","), maxRejectionText)
}

//nolint:unparam // n is each caller's own row limit; maxRejectionText and maxCheckText are equal today but validated separately
func clipText(s string, n int) string {
	if len(s) <= n {
		return s
	}
	for n > 0 && !utf8.RuneStart(s[n]) {
		n--
	}
	return s[:n]
}

// phasesHold checks the both-phases rule (PIP-9): a contract-phase change is assigned to a train strictly later than
// the qualified expand train, so no train holds both. The train's durable assignment index and the assign rows it
// lists are authoritative; the schedule's capped list is only a cross-check, so an assignment that left the cache is
// still rechecked. The expand train must be a qualified train of the queue's own work whose exact manifest is the
// expand row's, as [Service.existing] requires. Damage or any disagreement aborts this train, not the repo: the
// caller pages it (both-phases), the line does not stop, and the next train starts once its inputs change, as after
// any abort. This detects damage and lost writes, not an actor who can rewrite the assign, expand and index rows
// together. A lost index row is detected only while the schedule cache still holds one of the train's assignments;
// once the cache is evicted or rebuilt, a missing index row reads as no assignments and the recheck passes.
func (r *reread) phasesHold(ctx context.Context, t *trainRow) (bool, error) {
	r.tassignSeq, r.tassignHeld, r.tassignRead = 0, heldRow{}, false
	if t.Kind != "" {
		// An assignment never holds a probe or a replacement (see [Service.existing]): the change is assigned again.
		return true, nil
	}
	var reason, change string
	err := r.s.d.Store.Tx(ctx, func(ctx context.Context, tx store.Txn) error {
		var terr error
		reason, change, terr = r.gatherPhases(ctx, tx, t)
		return terr
	})
	switch {
	case err != nil:
		return false, fmt.Errorf("recheck both phases: %w", err)
	case reason != "":
		attrs := []any{"train_seq", t.Seq, "reason", reason}
		if validID(change) {
			attrs = append(attrs, "change", change)
		}
		r.s.cfg.Logger.WarnContext(ctx, "union_assignment_damaged", attrs...)
		return false, nil
	}
	return true, nil
}

// gatherPhases is the evidence of phasesHold in one transaction. A transient error is returned; damage (anything that
// wraps [ErrCorrupt]) and a failed check are reported as a fixed reason code and the change involved, so the closure
// can run again with fresh memos. An empty reason means the assignments hold.
func (r *reread) gatherPhases(ctx context.Context, tx store.Txn, t *trainRow) (reason, change string, err error) {
	idx, held, found, err := r.s.readTrainAssignRow(ctx, tx, r.repo, t.Seq)
	if err != nil {
		if errors.Is(err, ErrCorrupt) {
			return "index_damaged", "", nil
		}
		return "", "", err
	}
	r.tassignSeq, r.tassignHeld, r.tassignRead = t.Seq, held, true
	if !found {
		idx = trainAssignRow{}
	}
	cached := map[string]assignment{}
	for _, c := range r.sched.ContractAssignments {
		if c.Train == t.ID {
			cached[c.Change] = c
		}
	}
	for change := range cached {
		if _, listed := slices.BinarySearch(idx.Changes, change); !listed {
			return "cache_not_indexed", change, nil
		}
	}
	pc := phaseCheck{r: r, tx: tx, t: t, cached: cached, expandRows: map[string]expandRow{}, expandHits: map[int]expandHit{}}
	for _, change := range idx.Changes {
		reason, cerr := pc.check(ctx, change)
		if cerr != nil || reason != "" {
			return reason, change, cerr
		}
	}
	return "", "", nil
}

// Reason codes of a damaged assignment, logged by phasesHold. They are fixed strings, never payload text.
const (
	reasonAssignDamaged  = "assign_damaged"
	reasonExpandDamaged  = "expand_damaged"
	reasonExpandMismatch = "expand_train_mismatch"
)

// phaseCheck checks the assignments of one train, with memos of the expand rows and trains it has loaded.
type phaseCheck struct {
	r          *reread
	tx         store.Txn
	t          *trainRow
	cached     map[string]assignment
	expandRows map[string]expandRow
	expandHits map[int]expandHit
}

// check returns the reason code the assignment of the change is damaged or disagrees with its evidence, or "" if it
// holds. The error is transient.
func (pc *phaseCheck) check(ctx context.Context, change string) (reason string, err error) {
	h, gerr := getRow(ctx, pc.tx, assignRowID(pc.r.repo, change))
	if gerr != nil {
		if errors.Is(gerr, ErrCorrupt) {
			return reasonAssignDamaged, nil
		}
		return "", gerr
	}
	if !h.exists {
		return "assign_missing", nil
	}
	var a assignRow
	derr := decodeStrict(h.row.Payload, &a)
	if derr != nil {
		return reasonAssignDamaged, nil //nolint:nilerr // a row that does not decode is damage, which is this check's result
	}
	if a.V != payloadVersion || a.Change != change || !commitSHA.MatchString(a.ExpandMerge) {
		return reasonAssignDamaged, nil
	}
	if a.Train != pc.t.ID {
		return "assign_mismatch", nil
	}
	eseq, eok := seqOf(pc.r.repo, a.ExpandTrain)
	if _, tok := seqOf(pc.r.repo, a.Train); !tok || !eok || eseq >= pc.t.Seq {
		return "expand_train_not_earlier", nil
	}
	if c, inCache := pc.cached[change]; inCache && (c.ExpandMerge != a.ExpandMerge || c.ExpandTrain != a.ExpandTrain) {
		return "cache_disagrees", nil
	}
	return pc.checkExpand(ctx, a)
}

// checkExpand checks the expand row of the assignment and the train it names, as [Service.existing] does. It returns a
// reason code, or "" if they hold.
func (pc *phaseCheck) checkExpand(ctx context.Context, a assignRow) (reason string, err error) {
	er, seen := pc.expandRows[a.ExpandMerge]
	if !seen {
		row, _, found, rerr := pc.r.s.readExpandRow(ctx, pc.tx, pc.r.repo, a.ExpandMerge)
		if rerr != nil {
			if errors.Is(rerr, ErrCorrupt) {
				return reasonExpandDamaged, nil
			}
			return "", rerr
		}
		if !found {
			return "expand_missing", nil
		}
		er = row
		pc.expandRows[a.ExpandMerge] = er
	}
	if er.Train != a.ExpandTrain {
		return reasonExpandMismatch, nil
	}
	hit, seen := pc.expandHits[er.Seq]
	if !seen {
		h, found, lerr := pc.r.s.loadQualifiedExpand(ctx, pc.tx, pc.r.repo, er.Seq)
		if lerr != nil {
			if errors.Is(lerr, ErrCorrupt) {
				return reasonExpandDamaged, nil
			}
			return "", lerr
		}
		if !found {
			return "expand_train_not_qualified", nil
		}
		hit = h
		pc.expandHits[er.Seq] = hit
	}
	if hit.train != er.Train {
		return reasonExpandMismatch, nil
	}
	if hit.exact != er.Manifest {
		return "expand_manifest_mismatch", nil
	}
	return "", nil
}

// fingerprintOf hashes everything that decides what a train would be, so the same inputs are recognized (P6).
func fingerprintOf(repo forge.RepoID, t *trainRow, prop *proposalEntry) string {
	h := sha256.New()
	put := func(s string) {
		h.Write(binary.AppendUvarint(nil, uint64(len(s))))
		h.Write([]byte(s))
	}
	put("lightsout/union/fingerprint/v1")
	put(string(repo))
	put(t.Candidate.SHA)
	put(t.Candidate.Artifact)
	put(t.Policy.Revision)
	put(t.Policy.InstallRevision)
	feats := slices.Clone(t.Features)
	slices.SortFunc(feats, func(a, b trainFeature) int { return strings.Compare(a.Node, b.Node) })
	for _, f := range feats {
		put(f.Node)
		put(f.RunID)
		put(f.SwitchKey)
		put(f.AcceptanceCandidate)
	}
	put("expand")
	for _, m := range t.ExpandMerges {
		put(m)
	}
	put("proposal")
	if prop != nil {
		cp := *prop
		cp.QueuedAt = time.Time{}
		raw, _ := json.Marshal(cp) //nolint:errchkjson // plain strings, ints and string maps always encode
		put(string(raw))
	}
	return hex.EncodeToString(h.Sum(nil))
}

// headProposal re-reads the head proposal's members. It returns the proposal when every member passed, the passed
// qualifications by node, and the members left out. A proposal with a gone member, or a member whose node is not the
// node of the issue of its number, is dropped for good: a member's Node is only ever the issue whose Acceptance passed
// (PIP-3, SEC-10).
func (r *reread) headProposal(ctx context.Context) (*proposalEntry, map[string]acceptance.Qualification, []leftOut, error) {
	if len(r.sched.Proposals) == 0 {
		return nil, nil, nil, nil
	}
	head := r.sched.Proposals[0]
	passed := map[string]acceptance.Qualification{}
	var left []leftOut
	ready := true
	for _, m := range head.Members {
		issue, err := r.s.d.Forge.GetIssue(ctx, r.repo, m.Number)
		switch {
		case errors.Is(err, forge.ErrNotFound):
			r.dropHeadProposal("member-not-found")
			return nil, nil, nil, nil
		case err != nil:
			return nil, nil, nil, fmt.Errorf("get a proposal member's issue: %w", err)
		case issue.IsPullRequest || issue.NodeID != m.Node:
			r.dropHeadProposal("member-not-bound")
			return nil, nil, nil, nil
		}
		q, err := r.s.d.Accepted.Qualification(ctx, r.repo, m.Number)
		if err != nil {
			return nil, nil, nil, fmt.Errorf("read the qualification of a proposal member: %w", err)
		}
		ejected := false
		if q.Passed {
			if ejected, err = r.s.ejectedRun(ctx, r.repo, m.Node, q.RunID); err != nil {
				return nil, nil, nil, err
			}
		}
		switch {
		case q.Passed && ejected:
			ready = false
			left = append(left, leftOut{Node: m.Node, Number: m.Number, Reason: reasonLeftOutEjected})
		case q.Passed:
			passed[m.Node] = q
		case terminal(q.Reason):
			r.dropHeadProposal("member-gone")
			return nil, nil, nil, nil
		default:
			ready = false
			left = append(left, leftOut{Node: m.Node, Number: m.Number, Reason: q.Reason})
		}
	}
	if !ready {
		return nil, nil, left, nil
	}
	return &head, passed, left, nil
}

// dropHeadProposal removes the head proposal for good, and audits why.
func (r *reread) dropHeadProposal(reason string) {
	head := r.sched.Proposals[0]
	r.sched.Proposals = nonNilOf(slices.Delete(r.sched.Proposals, 0, 1))
	r.auditProposal("proposal-dropped", head.Ref, map[string]string{attrReason: reason})
}

// auditProposal buffers an audit record of an event of a proposal. It holds public data only.
func (r *reread) auditProposal(target, ref string, attrs map[string]string) {
	attrs["proposal"] = ref
	r.audits = append(r.audits, audit.Record{
		Actor:           r.s.actor(),
		TemplateVersion: r.s.cfg.BuildVersion,
		Subject:         audit.Subject{Kind: audit.SubjectTrain, Repo: string(r.repo), ID: "proposal:" + ref},
		Action:          audit.ActionStateTransition,
		Target:          target,
		Outcome:         "ok",
		Attrs:           attrs,
	})
}

// skip writes the skipped row of a train that nothing new would join (PIP-11). It takes the slot, and leaves LastRun
// alone.
func (r *reread) skip(interval time.Duration) error {
	t := &trainRow{
		V: payloadVersion, Seq: r.sched.Seq + 1, State: stateSkipped, Reason: reasonNothingNew, Created: r.now, Started: r.now,
		Finished: r.now, PrevSlot: r.sched.LastSlot, Features: []trainFeature{}, LeftOut: []leftOut{},
		Legs: map[string]string{}, Unsatisfiable: map[string][]string{}, Manifests: []trainManifest{}, Rejections: []rejection{},
		ExpandMerges: []string{}, Jobs: []trainJob{}, Failing: []failingRow{}, Reasons: []string{},
	}
	t.ID = trainName(r.repo, t.Seq)
	r.newTrain = t
	r.sched.Seq = t.Seq
	r.sched.LastSlot = r.now
	r.sched.After = NextDue(r.now, interval, r.now)
	r.record(t, "idle")
	return nil
}

// abortNew records a train that could not start. The slot is not taken, the inputs are remembered, with when, so the
// same ones are not tried again and others not before the abort backoff has passed, and the owner is paged once for
// them.
func (r *reread) abortNew(ctx context.Context, t *trainRow, reason string) error {
	t.State, t.Reason, t.Finished = stateAborted, reason, r.now
	r.newTrain = t
	r.sched.Seq = t.Seq
	r.sched.LastAbort = &lastAbort{Fingerprint: t.Fingerprint, Train: t.ID, At: r.now}
	r.wait()
	r.record(t, "idle")
	if err := r.s.page(ctx, Page{Key: "union-page:aborted:" + t.Fingerprint, Repo: r.repo, Reason: ReasonAborted}); err != nil {
		return err
	}
	return r.announce(ctx, t, "aborted", nil, nil, nil)
}

// begin starts the train: it builds the manifest rows and records the matrix on the train row, running, with no jobs.
// It dispatches nothing and announces nothing: a job sent before the transaction commits would be orphaned by a
// conflict (COST-5, NFR-5). The next re-read, which the commit wakes, sends attempt 1 of every gate and posts the
// running receipt.
func (r *reread) begin(ctx context.Context, t *trainRow, mx candidate.Matrix) error {
	variants := mx.SwitchVariants()
	t.Features = slices.Clone(t.Features)
	for i := range t.Features {
		v := variants[t.Features[i].SwitchKey]
		t.Features[i].OnVariant, t.Features[i].OffVariant = v.On, v.Off
	}
	for _, l := range candidate.Legs() {
		if m, ok := mx.Leg(l); ok {
			t.Legs[string(l)] = m.ID()
		} else if codes := mx.Unsatisfiable(l); len(codes) > 0 {
			t.Unsatisfiable[string(l)] = codes
		}
	}
	mandatory, worstJob := 0, 0
	manifests := mx.Manifests()
	for i := range manifests {
		m := &manifests[i]
		env, err := m.Envelope()
		if err != nil {
			return fmt.Errorf("make an envelope: %w", err)
		}
		raw, err := json.Marshal(env)
		if err != nil {
			return fmt.Errorf("encode an envelope: %w", err)
		}
		if len(raw) > r.s.cfg.MaxManifestBytes {
			t.Legs, t.Unsatisfiable, t.Manifests, r.newManifests = map[string]string{}, map[string][]string{}, []trainManifest{}, nil
			return r.abortBegin(ctx, t, reasonManifestTooBig)
		}
		digest, err := r.adoptDigest(ctx, *m, env.Digest)
		if err != nil {
			return err
		}
		t.Manifests = append(t.Manifests, trainManifest{ID: m.ID(), EnvelopeDigest: digest})
		r.newManifests = append(r.newManifests, manifestWrite{id: m.ID(), digest: digest, raw: raw})
		for _, o := range m.Policy().UnionGates {
			if o.Mandatory {
				mandatory++
				raw, merr := json.Marshal(trainJob{
					Manifest: m.ID(), Gate: o.Gate, Attempt: 99, DispatchedAt: r.now, Note: noteEvidenceRedacted,
					Recorded: &recordedResult{Conclusion: candidate.ConclusionMismatch, Evidence: strings.Repeat("<", 256)},
				})
				if merr != nil {
					return fmt.Errorf("size a job: %w", merr)
				}
				worstJob = max(worstJob, len(raw))
			}
		}
	}
	// The row holds every attempt of every gate of every manifest, and the failing gates again: its worst case must
	// fit a payload with room to spare, or the train does not start.
	base, merr := json.Marshal(t)
	if merr != nil {
		return fmt.Errorf("size the train row: %w", merr)
	}
	if jobs := mandatory * r.s.cfg.MaxAttempts; jobs > MaxTrainJobs || len(base)+2*jobs*worstJob > store.MaxPayloadBytes-rowSlack {
		t.Legs, t.Unsatisfiable, t.Manifests, r.newManifests = map[string]string{}, map[string][]string{}, []trainManifest{}, nil
		return r.abortBegin(ctx, t, reasonTooManyJobs)
	}
	r.newTrain = t
	r.sched.Seq = t.Seq
	r.sched.Current = t.ID
	if t.Kind == "" {
		// A probe or a replacement does not take the repository's slot: it is part of the recovery of a train that did.
		r.sched.LastSlot = r.now
	}
	r.sched.After = r.now
	r.fence = t.Policy.Revision
	r.wake = true
	r.record(t, "idle")
	return nil
}

// adoptDigest returns the envelope digest of the manifest as the store holds it, or digest when there is no row.
// Manifests are immutable and shared by trains: the same artifact verified again with other provenance is the same
// candidate, and its row stays as it was written.
func (r *reread) adoptDigest(ctx context.Context, m candidate.Manifest, digest string) (string, error) {
	out := digest
	err := r.s.d.Store.Tx(ctx, func(ctx context.Context, tx store.Txn) error {
		have, rerr := getRow(ctx, tx, manifestRowID(r.repo, m.ID()))
		if rerr != nil || !have.exists {
			return rerr
		}
		stored, derr := decodeManifestRow(have, m.ID())
		if derr != nil {
			return derr
		}
		env, eerr := stored.Envelope()
		if eerr != nil {
			return fmt.Errorf("%w: %w", ErrCorrupt, eerr)
		}
		out = env.Digest
		return nil
	})
	return out, err
}
