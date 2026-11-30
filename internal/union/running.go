// Copyright 2026 The Lightsout Authors
// SPDX-License-Identifier: Apache-2.0

package union

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"errors"
	"fmt"
	"maps"
	"slices"
	"strconv"
	"strings"
	"unicode"
	"unicode/utf8"

	"github.com/elliott-davis/lightsout/internal/audit"
	"github.com/elliott-davis/lightsout/internal/candidate"
	"github.com/elliott-davis/lightsout/internal/contract"
	"github.com/elliott-davis/lightsout/internal/cost"
	"github.com/elliott-davis/lightsout/internal/forge"
	"github.com/elliott-davis/lightsout/internal/runrecord"
	"github.com/elliott-davis/lightsout/internal/store"
)

// Static evidence the factory records itself.
const (
	evidenceTimeout  = "factory-timeout"
	evidenceMismatch = "factory-mismatch"
	// evidenceRedacted replaces the evidence of a non-success result whose text was not clean.
	evidenceRedacted = "factory-redacted"
)

// Notes of a job's recorded result: the field [judge] found wrong, or why it recorded what it did.
const (
	// noteSupersession marks a result whose superseded-by does not name a later attempt of the same job. It is final.
	noteSupersession = "supersession"
	// noteEvidenceRedacted marks a non-success result whose evidence was replaced by evidenceRedacted.
	noteEvidenceRedacted = "evidence-redacted"
)

// validView checks what the scheduler relies on in a policy view.
func validView(v PolicyView) bool {
	return v.Effective != nil && commitSHA.MatchString(v.Revision) && commitSHA.MatchString(v.InstallRevision) &&
		v.Effective.Revision == v.Revision && v.Effective.InstallRevision == v.InstallRevision
}

// advance is a running train: it sends and reads the gate jobs, re-reads the policy, and finishes the train when
// every configuration has its answer.
func (r *reread) advance(ctx context.Context) error {
	lt := r.cur
	t := &lt.row
	if !lt.hasMatrix {
		return fmt.Errorf("%w: running train %s has no matrix", ErrCorrupt, t.ID)
	}
	view, err := r.s.d.Policies.UnionPolicy(ctx, r.repo)
	if err != nil {
		return fmt.Errorf("read the union policy: %w", err)
	}
	if !validView(view) {
		return errors.New("union: the policy view is malformed or inconsistent")
	}
	if view.Revision != t.Policy.Revision || view.InstallRevision != t.Policy.InstallRevision {
		return r.abortRunning(ctx, lt, reasonPolicyChanged)
	}
	first := len(t.Jobs) == 0
	if derr := r.drive(ctx, lt); derr != nil {
		return derr
	}
	r.fence = t.Policy.Revision
	if first && t.Kind != kindProbe {
		// The train row was written running with no jobs: its first attempts were just sent, and the receipt that
		// says so is posted now, after the row that makes them the train's own.
		if aerr := r.announce(ctx, t, "running", uniformLabel(t, labelRunning), nil, nil); aerr != nil {
			return aerr
		}
	}
	if inFlight(t.Jobs) {
		r.wait()
		return nil
	}
	if t.Kind == kindProbe {
		return r.judgeProbe(ctx, lt, view)
	}
	mq := candidate.QualifyMatrix(lt.matrix, view.Effective, resultsOf(lt))
	switch mq.Verdict {
	case candidate.VerdictError:
		return r.abortRunning(ctx, lt, reasonQualifyError)
	case candidate.VerdictQualified, candidate.VerdictBlocked:
		return r.complete(ctx, lt, mq)
	case candidate.VerdictPending:
	}
	r.wait()
	return nil
}

// inFlight reports whether a job has no result yet.
func inFlight(jobs []trainJob) bool {
	for i := range jobs {
		if jobs[i].Recorded == nil {
			return true
		}
	}
	return false
}

// resultsOf is the recorded jobs as the results [candidate.QualifyMatrix] judges. A recorded result always ran
// what its manifest pins: a result that did not was recorded as a mismatch.
func resultsOf(lt *loadedTrain) []candidate.Result {
	out := make([]candidate.Result, 0, len(lt.row.Jobs))
	for i := range lt.row.Jobs {
		j := &lt.row.Jobs[i]
		m, ok := lt.manifests[j.Manifest]
		if j.Recorded == nil || !ok {
			continue
		}
		out = append(out, candidate.Result{
			Manifest: m.ID(), Gate: j.Gate, Attempt: j.Attempt, Conclusion: j.Recorded.Conclusion, Source: m.Source(),
			Artifact: m.ArtifactDigest(), Configuration: m.Configuration(), Evidence: j.Recorded.Evidence,
		})
	}
	return out
}

// drive moves every (manifest, mandatory gate) pair forward by one step: the first attempt is sent; an attempt
// with no result is read, or recorded as timed out past its deadline; a retryable result is followed by the next
// attempt while the cap allows (P6). A recorded result is never read again.
func (r *reread) drive(ctx context.Context, lt *loadedTrain) error {
	manifests := lt.matrix.Manifests()
	for i := range manifests {
		m := manifests[i]
		if lt.row.Kind == kindProbe && m.ID() != r.probeManifest(lt) {
			// A probe is judged on one leg alone: only that manifest is dispatched (REC-1, REC-2).
			continue
		}
		gates := m.Policy().UnionGates
		for k := range gates {
			if !gates[k].Mandatory {
				continue
			}
			if err := r.step(ctx, lt, m, gates[k].Gate); err != nil {
				return err
			}
		}
	}
	return nil
}

// step moves one gate of one manifest forward.
func (r *reread) step(ctx context.Context, lt *loadedTrain, m candidate.Manifest, g contract.GateRef) error {
	t := &lt.row
	var idx []int
	for i := range t.Jobs {
		if t.Jobs[i].Manifest == m.ID() && t.Jobs[i].Gate == g {
			idx = append(idx, i)
		}
	}
	if len(idx) == 0 {
		return r.dispatch(ctx, lt, m, g, 1)
	}
	last := idx[len(idx)-1]
	if t.Jobs[last].Recorded == nil {
		if err := r.collect(ctx, lt, m, last); err != nil {
			return err
		}
	}
	if rec := t.Jobs[last].Recorded; rec != nil && rec.Conclusion.Retryable() && t.Jobs[last].Note != noteSupersession &&
		len(idx) < r.s.cfg.MaxAttempts {
		return r.dispatch(ctx, lt, m, g, len(idx)+1)
	}
	return nil
}

func (r *reread) jobOf(lt *loadedTrain, m candidate.Manifest, g contract.GateRef, attempt int) Job {
	return Job{
		Key: jobKey(lt.row.Epoch, lt.row.ID, m.ID(), g, attempt), Train: lt.row.ID, Repo: r.repo, Manifest: m.ID(),
		Legs: lt.matrix.LegsOf(m.ID()), Source: m.Source(), Artifact: m.ArtifactDigest(), Configuration: m.Configuration(),
		Flags: m.Flags(), Gate: g, Attempt: attempt,
	}
}

func (r *reread) dispatch(ctx context.Context, lt *loadedTrain, m candidate.Manifest, g contract.GateRef, attempt int) error {
	if err := r.s.guard(ctx); err != nil {
		return err
	}
	if err := r.s.d.Dispatcher.Dispatch(ctx, r.jobOf(lt, m, g, attempt)); err != nil {
		return fmt.Errorf("dispatch a gate job: %w", err)
	}
	lt.row.Jobs = append(lt.row.Jobs, trainJob{Manifest: m.ID(), Gate: g, Attempt: attempt, DispatchedAt: r.now})
	return nil
}

// collect reads the result of the job at index i, or records it as timed out.
func (r *reread) collect(ctx context.Context, lt *loadedTrain, m candidate.Manifest, i int) error {
	t := &lt.row
	j := &t.Jobs[i]
	ex, ok, err := r.s.d.Results.Result(ctx, r.jobOf(lt, m, j.Gate, j.Attempt))
	if err != nil {
		return fmt.Errorf("read a gate result: %w", err)
	}
	if !ok {
		if r.now.Sub(j.DispatchedAt) > r.s.cfg.JobTimeout {
			j.Recorded = &recordedResult{Conclusion: candidate.ConclusionTimedOut, Evidence: evidenceTimeout}
		}
		return nil
	}
	c, evidence, why := judge(r.repo, m, j.Gate, ex)
	if r.s.d.Costs != nil && len(ex.Jobs) > 0 && ranThisJob(why) {
		// Every attempt of this job costs (COST-5), whatever it concluded. The ledger is idempotent by job, so a
		// re-read that records this result again counts nothing twice. An execution of another gate, source, artifact
		// or configuration is not this train's work: it is never charged to it.
		if gerr := r.s.guard(ctx); gerr != nil {
			return gerr
		}
		if _, err = r.s.d.Costs.RecordCIJobs(ctx, cost.Attribution{Repo: r.repo, Train: t.ID}, ex.Jobs); err != nil {
			return fmt.Errorf("record the train's CI cost: %w", err)
		}
	}
	j.Recorded, j.Note = &recordedResult{Conclusion: c, Evidence: evidence}, why
	switch {
	case c == candidate.ConclusionMismatch:
		r.audits = append(r.audits, r.mismatchRecord(t, j, why))
	case why == noteEvidenceRedacted:
		rec := r.mismatchRecord(t, j, why)
		rec.Target = "union-result-redacted"
		r.audits = append(r.audits, rec)
	}
	return nil
}

// ranThisJob reports whether the field [judge] found wrong, if any, still leaves the execution the job's own: a
// mismatch of the conclusion or the evidence is the job's, one of what it ran is not.
func ranThisJob(mismatched string) bool {
	switch mismatched {
	case "gate", "source", "artifact", "configuration", "job-repo":
		return false // noteSupersession and noteEvidenceRedacted ran this job
	}
	return true
}

// judge checks an execution against the job it answers. What CI says is untrusted: an execution of another gate,
// source, artifact or configuration (a job of the execution that ran on another commit or in another repository
// included), a conclusion only the factory may record, a success with no live successful job behind it or with a
// superseded-by that is not a later attempt of the same job, or a failure with no live failing job behind it is a
// mismatch with the factory's own evidence, and never a pass (PIP-2, CON-4, SEC-11). A bad supersession is final: the
// step does not retry it. A job key shared by two jobs of one attempt is no supersession (see [supersederExists]). Evidence that is not clean text is never trusted either: on a success it is a mismatch
// (retryable, bounded by MaxAttempts); on any other conclusion the conclusion stands, since it only blocks, and the
// evidence is replaced by the factory's own with the note noteEvidenceRedacted (P6, PIP-2, SEC-11).
func judge(repo forge.RepoID, m candidate.Manifest, g contract.GateRef, ex Execution) (candidate.Conclusion, string, string) {
	mismatch := func(why string) (candidate.Conclusion, string, string) {
		return candidate.ConclusionMismatch, evidenceMismatch, why
	}
	switch {
	case ex.Gate != g:
		return mismatch("gate")
	case ex.Source != m.Source():
		return mismatch("source")
	case ex.Artifact != m.ArtifactDigest():
		return mismatch("artifact")
	case ex.Configuration != m.Configuration():
		return mismatch("configuration")
	case slices.ContainsFunc(ex.Jobs, func(j forge.JobExecution) bool { return j.CandidateSHA != m.Source() }):
		// A job that ran on another commit is not this train's work, whatever the execution says it is.
		return mismatch("source")
	case slices.ContainsFunc(ex.Jobs, func(j forge.JobExecution) bool { return j.Repo != repo }):
		// A job of another repository is not this train's work, and is never charged to it (COST-5).
		return mismatch("job-repo")
	}
	switch ex.Conclusion {
	case candidate.ConclusionSuccess, candidate.ConclusionFailure, candidate.ConclusionNeutral,
		candidate.ConclusionSkipped, candidate.ConclusionCancelled:
	case candidate.ConclusionTimedOut, candidate.ConclusionStale, candidate.ConclusionMismatch:
		return mismatch("conclusion") // only the factory records these
	default:
		return mismatch("conclusion")
	}
	for i := range ex.Jobs {
		if sb := ex.Jobs[i].SupersededBy; sb != "" && !supersederExists(ex.Jobs, i, sb) {
			return mismatch(noteSupersession) // a supersession that is not a later attempt of the job hides a failure
		}
	}
	if ex.Conclusion == candidate.ConclusionSuccess && slices.ContainsFunc(ex.Jobs, func(j forge.JobExecution) bool {
		return j.SupersededBy == "" && j.Conclusion != forge.ConclusionSuccess
	}) {
		// A success that folds a skipped, neutral, cancelled or failed job is not one (PIP-2): only a superseded
		// attempt may have another conclusion.
		return mismatch("conclusion")
	}
	if ex.Conclusion == candidate.ConclusionSuccess && !slices.ContainsFunc(ex.Jobs, func(j forge.JobExecution) bool {
		return j.SupersededBy == "" && j.Conclusion == forge.ConclusionSuccess
	}) {
		// A success needs a live successful job behind it: none, or only superseded ones, is nothing that ran (PIP-2).
		return mismatch("conclusion")
	}
	if ex.Conclusion == candidate.ConclusionFailure && !slices.ContainsFunc(ex.Jobs, func(j forge.JobExecution) bool {
		return j.SupersededBy == "" && j.Conclusion == forge.ConclusionFailure
	}) {
		// A failure needs a live failing job behind it, as a success needs a live successful one: a failure with none
		// still blocks, but it is no evidence about the code, and never starts a recovery (SEC-11, REC-1, REC-2).
		return mismatch("conclusion")
	}
	if !cleanEvidence(ex.Evidence) {
		if ex.Conclusion == candidate.ConclusionSuccess {
			return mismatch("evidence")
		}
		return ex.Conclusion, evidenceRedacted, noteEvidenceRedacted
	}
	return ex.Conclusion, ex.Evidence, ""
}

// supersederExists reports whether supersededBy, the SupersededBy of the job at index i, names a later attempt of the
// same job: another job of jobs with the same non-empty run and job key, the same non-empty producer, workflow
// repository, workflow path, workflow commit and event, and a greater attempt. supersededBy is that job's JobID, or
// "attempt:<n>" for its attempt n. Provenance that is missing on the superseded job (the workflow commit and the event
// included), or an attempt that is not a plain positive integer, is no supersession (fail closed): a failure is never
// hidden behind a job of another version of the workflow or of another trigger. A job key shared by two jobs of one
// attempt (a duplicate name, or a matrix with a static name) is no supersession either: the superseder could be a
// different job than the one that failed. That holds when another job has the superseded job's attempt, and when more
// than one job has the superseder's attempt.
func supersederExists(jobs []forge.JobExecution, i int, supersededBy string) bool {
	me := &jobs[i]
	if me.RunID == "" || me.JobKey == "" || me.ProducerAppID == "" || me.WorkflowRepo == "" || me.WorkflowPath == "" ||
		me.WorkflowCommit == "" || me.Event == "" {
		return false
	}
	mine, ok := attemptOf(me.RunAttempt)
	if !ok {
		return false
	}
	want, byAttempt := 0, false
	if n, cut := strings.CutPrefix(supersededBy, "attempt:"); cut {
		if want, byAttempt = attemptOf(n); !byAttempt {
			return false
		}
	}
	same := func(k int) bool {
		o := &jobs[k]
		return k != i && o.RunID == me.RunID && o.JobKey == me.JobKey && o.ProducerAppID == me.ProducerAppID &&
			o.WorkflowRepo == me.WorkflowRepo && o.WorkflowPath == me.WorkflowPath && o.WorkflowCommit == me.WorkflowCommit && o.Event == me.Event
	}
	superseder := 0 // the attempt of the job that supersededBy names, 0 while none is found
	for k := range jobs {
		if !same(k) {
			continue
		}
		o := &jobs[k]
		got, ok := attemptOf(o.RunAttempt)
		if ok && got == mine {
			return false // a job key shared by two jobs of one attempt names no one job (fail closed)
		}
		if !ok || got <= mine {
			continue
		}
		if byAttempt && got == want || !byAttempt && o.JobID == supersededBy {
			superseder = got
		}
	}
	if superseder == 0 {
		return false
	}
	n := 0
	for k := range jobs {
		if got, ok := attemptOf(jobs[k].RunAttempt); same(k) && ok && got == superseder {
			n++
		}
	}
	return n == 1
}

// attemptOf parses a run attempt strictly: a positive integer written without a sign, space or leading zero.
func attemptOf(s string) (int, bool) {
	n, err := strconv.Atoi(s)
	if err != nil || n < 1 || strconv.Itoa(n) != s {
		return 0, false
	}
	return n, true
}

// cleanEvidence reports whether s is a non-blank string of at most 256 bytes with no control or format character.
func cleanEvidence(s string) bool {
	if len(s) > 256 || !utf8.ValidString(s) || strings.TrimSpace(s) == "" {
		return false
	}
	return !strings.ContainsFunc(s, func(r rune) bool { return unicode.IsControl(r) || unicode.Is(unicode.Cf, r) })
}

// complete finishes a train that has its answer: qualified or blocked.
func (r *reread) complete(ctx context.Context, lt *loadedTrain, mq candidate.MatrixQualification) error {
	t := &lt.row
	from := t.State
	proposalRejected := slices.Contains(t.Reasons, reasonProposalRejected)
	t.State, t.Finished, t.Reasons = string(mq.Verdict), r.now, slices.Clone(nonNilOf(mq.Reasons))
	if len(mq.Reasons) > 0 {
		t.Reason = mq.Reasons[0]
	}
	t.Failing = nil
	for _, f := range mq.Failing {
		t.Failing = append(t.Failing, failingRow{Legs: legNames(f.Legs), Manifest: f.Manifest, Gates: f.Gates})
	}
	t.Failing = nonNilOf(t.Failing)
	t.CostRecorded = r.s.d.Costs != nil

	var totals *runrecord.Totals
	if r.s.d.Costs != nil {
		tt, err := r.s.d.Costs.Train(ctx, t.ID)
		if err != nil {
			return fmt.Errorf("read the train's cost: %w", err)
		}
		totals = &tt
	}
	exact := lt.matrix.Exact().ID()
	qualified, lost := map[string]bool{}, map[string]bool{}
	if t.State == stateQualified {
		var err error
		if qualified, lost, err = r.qualifiedFeatures(ctx, lt); err != nil {
			return err
		}
	}
	t.QualifiedFeatures = slices.Sorted(maps.Keys(qualified))
	// A blocked train that no stop or recovery is on is classified by the gates that definitely failed (REC-1, REC-2).
	class := recoveryNone
	// A train from before epochs (WI-27) has no epoch: its recorded failures predate the live-failing-job rule, so they
	// are not definite evidence and it is carried as before.
	if t.State == stateBlocked && t.Kind == "" && t.Epoch != "" && r.sched.Stop == nil && r.sched.Recovery == "" {
		class = classify(lt, mq)
	}
	if st := r.sched.Stop; st != nil && t.State == stateBlocked && t.Kind == "" {
		// A train started while the line is stopped that blocks again: its inputs are not tried again (REC-4).
		st.Resumed = &resumeInputs{Candidate: t.Candidate, Policy: t.Policy}
	}
	// The proposal the train ran is consumed below, but an unflagged recovery replays it as it was queued: the values the
	// proposer set, not the ones the exact manifest happens to fix.
	var prop *proposalEntry
	if i := slices.IndexFunc(r.sched.Proposals, func(p proposalEntry) bool { return t.ProposalRef != "" && p.Ref == t.ProposalRef }); i >= 0 {
		p := r.sched.Proposals[i]
		prop = &p
	}
	if err := r.settleQueues(ctx, t, exact, qualified, lost, class == recoverySwitched || class == recoveryUnflagged, r.exemptOf(lt, mq)); err != nil {
		return err
	}
	if proposalRejected {
		t.Reasons = append(t.Reasons, reasonProposalRejected)
	}
	r.indexFinished(t, exact, qualified)
	r.sched.Current = ""
	r.sched.LastRun = &lastRun{Train: t.ID, Started: t.Started, Finished: t.Finished}
	cadence, err := r.s.d.Cadence.TrainCadence(ctx, r.repo)
	if err != nil {
		return fmt.Errorf("read the train cadence: %w", err)
	}
	r.sched.After = NextDue(r.sched.LastSlot, Interval(max(cadence, 0), r.sched.lastRunDuration()), r.now)

	// The label of a feature is its own qualification (FLG-3): a qualified train labels only the features it
	// qualified, and the others are cleared, so no issue is labelled qualified that SwitchQualification calls none.
	labels := uniformLabel(t, labelBlocked)
	if t.State == stateQualified {
		for _, f := range t.Features {
			labels[f.Node] = labelClear
			if qualified[f.Node] {
				labels[f.Node] = labelQualified
			}
		}
	}
	r.fence = t.Policy.Revision
	r.record(t, from)
	switch {
	case class == recoverySwitched || class == recoveryUnflagged:
		if berr := r.beginRecovery(ctx, lt, mq, class, prop); berr != nil {
			return berr
		}
	case t.State == stateQualified:
		r.markEligible(lt, exact)
	}
	if aerr := r.announce(ctx, t, t.State, labels, &mq, totals); aerr != nil {
		return aerr
	}
	return r.afterComplete(ctx, lt, mq, class)
}

// settleQueues moves what the finished train carried out of the schedule's queues. A qualified train qualifies the
// features it exercised on (PIP-5) whose Acceptance still stands (PIP-14), and they leave the queue. The others stay:
// one that lost its Acceptance is read again at the next train, and one the exact manifest did not set on is carried,
// so it does not start a train of its own for nothing. A blocked train carries its features. Each feature that stays
// counts the train; at [maxCarried] it is parked, so a feature whose switch breaks a gate cannot block every later
// train that carries it (P6). exempt are the nodes the train does not count, the bystanders of a proposal (see
// [counted]): an entry of the train in it is left exactly as it was, neither carried nor counted. The proposal the
// train used is consumed.
func (r *reread) settleQueues(ctx context.Context, t *trainRow, exact string, qualified, lost map[string]bool, recovering bool, exempt map[string]bool) error {
	// Features of the train that still have their run: the same run that joined it.
	inTrain := func(e pendingEntry) bool {
		return slices.ContainsFunc(t.Features, func(f trainFeature) bool { return f.Node == e.Node && f.RunID == e.RunID })
	}
	switch t.State {
	case stateQualified:
		r.sched.Pending = nonNilOf(slices.DeleteFunc(r.sched.Pending, func(e pendingEntry) bool { return inTrain(e) && qualified[e.Node] }))
		for i := range r.sched.Pending {
			if e := &r.sched.Pending[i]; inTrain(*e) && !lost[e.Node] && !exempt[e.Node] {
				e.Train = t.ID
				e.Finished++
				r.carried[e.Node] = true
			}
		}
		if err := r.resolveExpand(ctx, t, exact); err != nil {
			return err
		}
		r.sched.capResolved()
		r.qualWrites = append(r.qualWrites, qualWrite{manifest: exact, seq: t.Seq})
	case stateBlocked:
		for i := range r.sched.Pending {
			// A train that began a recovery carries nothing yet: its features count it when the recovery ends in a stop.
			if e := &r.sched.Pending[i]; inTrain(*e) && !recovering && !exempt[e.Node] {
				e.Train = t.ID
				e.Finished++
				r.carried[e.Node] = true
			}
		}
	}
	if err := r.parkCarried(ctx, t.ID); err != nil {
		return err
	}
	if t.ProposalRef != "" {
		r.sched.Proposals = nonNilOf(slices.DeleteFunc(r.sched.Proposals, func(p proposalEntry) bool { return p.Ref == t.ProposalRef }))
	}
	return nil
}

// resolveExpand resolves the queued expand merges that the qualified train contains: the entry names the train and its
// exact manifest, and the merge's durable expand row is put with the re-read's other finish rows (PIP-9).
func (r *reread) resolveExpand(ctx context.Context, t *trainRow, exact string) error {
	for i := range r.sched.ExpandPending {
		e := &r.sched.ExpandPending[i]
		if e.Train != "" || t.Kind != "" {
			// A replacement is no evidence of an expand (see [Service.ExpandEvidence]): the merge stays queued for
			// the next train of the queue's own work.
			continue
		}
		ok, err := r.s.d.Ancestry.Contains(ctx, r.repo, e.ExpandMerge, t.Candidate.SHA)
		if err != nil {
			return fmt.Errorf("check the ancestry of an expand merge: %w", err)
		}
		if ok {
			e.Train, e.Manifest = t.ID, exact
			if !slices.ContainsFunc(r.expandWrites, func(w expandRow) bool { return w.Merge == e.ExpandMerge }) {
				r.expandWrites = append(r.expandWrites, expandRow{V: payloadVersion, Merge: e.ExpandMerge, Seq: t.Seq, Train: t.ID, Manifest: exact})
			}
		}
	}
	return nil
}

// maxCarried is the most finished trains one feature is carried through, under one run, without qualifying (P6).
const maxCarried = 2

// parkCarried removes from the queue each feature that reached [maxCarried], audits it and pages the owner once for
// it. Its feature row keeps the last verdict, so its qualification and label stay as they were. A new Acceptance run
// adds it again. The page is idempotent by key, so a re-read that runs again pages nothing new.
func (r *reread) parkCarried(ctx context.Context, trainID string) error {
	var parked []pendingEntry
	r.sched.Pending = nonNilOf(slices.DeleteFunc(r.sched.Pending, func(e pendingEntry) bool {
		if e.Finished < maxCarried {
			return false
		}
		parked = append(parked, e)
		return true
	}))
	for _, e := range parked {
		r.audits = append(r.audits, r.featureRecord("feature-parked", trainID, map[string]string{
			attrNode: e.Node, attrNumber: strconv.Itoa(e.Number), attrRun: e.RunID, attrTrain: trainID,
		}))
		sum := sha256.Sum256([]byte(e.Node))
		key := "union-page:feature-parked:" + repoHex(r.repo) + ":" + hex.EncodeToString(sum[:]) + ":" + e.RunID
		if err := r.s.page(ctx, Page{Key: key, Repo: r.repo, Reason: ReasonFeatureParked}); err != nil {
			return err
		}
	}
	return nil
}

// indexFinished adds the train to the schedule's index of finished trains, a cache, and queues the durable row of each
// of its features.
func (r *reread) indexFinished(t *trainRow, exact string, qualified map[string]bool) {
	fin := finishedEntry{ID: t.ID, Seq: t.Seq, Candidate: t.Candidate.SHA, Verdict: t.State, Exact: exact, Kind: t.Kind}
	for _, f := range t.Features {
		fin.Features = append(fin.Features, f.Node)
		r.featWrites = append(r.featWrites, featureRow{V: payloadVersion, Node: f.Node, Seq: t.Seq, Verdict: t.State, RunID: f.RunID, Qualified: qualified[f.Node]})
	}
	slices.Sort(fin.Features)
	fin.Features = nonNilOf(fin.Features)
	for k, node := range fin.Features {
		if qualified[node] {
			fin.Qualified = append(fin.Qualified, k)
		}
	}
	fin.Qualified = nonNilOf(fin.Qualified)
	r.sched.Finished = append(r.sched.Finished, fin)
	if n := len(r.sched.Finished) - MaxFinished; n > 0 {
		r.sched.Finished = slices.Clone(r.sched.Finished[n:])
	}
}

// qualifiedFeatures is the features a qualified train qualified (PIP-5, PIP-14): those whose switch the exact manifest sets to
// its on variant, and whose Acceptance is read fresh now and still passes, under the run that joined the train, for the
// issue whose node the feature has (SEC-10). lost are the features whose Acceptance no longer stands.
func (r *reread) qualifiedFeatures(ctx context.Context, lt *loadedTrain) (qualified, lost map[string]bool, err error) {
	qualified, lost = map[string]bool{}, map[string]bool{}
	for _, f := range lt.row.Features {
		if !setsOn(lt, f) {
			continue
		}
		q, qerr := r.s.d.Accepted.Qualification(ctx, r.repo, f.Number)
		if qerr != nil {
			return nil, nil, fmt.Errorf("read the qualification of a feature: %w", qerr)
		}
		if !q.Passed || q.RunID != f.RunID {
			lost[f.Node] = true
			continue
		}
		issue, gerr := r.s.d.Forge.GetIssue(ctx, r.repo, f.Number)
		switch {
		case errors.Is(gerr, forge.ErrNotFound):
			lost[f.Node] = true
			continue
		case gerr != nil:
			return nil, nil, fmt.Errorf("get a member issue: %w", gerr)
		case issue.IsPullRequest || issue.NodeID != f.Node:
			lost[f.Node] = true
			continue
		}
		qualified[f.Node] = true
	}
	return qualified, lost, nil
}

// setsOn reports whether the exact manifest of the train, which a qualified train has qualified, fixes the switch to
// its on variant, the one the train's matrix resolved for the feature. A feature without one (its switch was not
// resolved) is never set on. The exact manifest is the configuration the release will be (PIP-5): a feature qualifies
// only when that exact mix has its switch on, so SwitchQualification always names a manifest with the switch on.
func setsOn(lt *loadedTrain, f trainFeature) bool {
	return setsOnIn(lt.matrix.Exact(), f)
}

// setsOnIn reports whether the manifest fixes the feature's switch to its on variant.
func setsOnIn(m candidate.Manifest, f trainFeature) bool {
	if f.OnVariant == "" {
		return false
	}
	for _, fv := range m.Flags() {
		if fv.Key == f.SwitchKey && fv.Mode == candidate.ModeFixed && fv.Variant == f.OnVariant {
			return true
		}
	}
	return false
}

// counted reports whether the finished train counts for the feature, as one more train it waited through (P6). Every
// feature of a train that is no proposal counts it. On a proposal train a bystander, a feature the proposal does not
// turn on in the exact manifest, counts only when a leg that did turn its switch on (all-on, say) did not qualify:
// otherwise the proposal's own failure, or its success, says nothing about it, and it would be parked for trains that
// never ran it. A leg's verdict is read, not mq.Failing, which lists only definite failures and misses a timeout.
func counted(lt *loadedTrain, mq candidate.MatrixQualification, f trainFeature) bool {
	if lt.row.ProposalRef == "" || setsOn(lt, f) {
		return true
	}
	for i := range mq.Legs {
		l := &mq.Legs[i]
		if l.Manifest == "" || l.Q.Verdict == candidate.VerdictQualified {
			continue
		}
		if m, ok := lt.matrix.Leg(l.Leg); ok && setsOnIn(m, f) {
			return true
		}
	}
	return false
}

// bystandersOf are the nodes of the proposal train's features it does not count for, sorted.
func bystandersOf(lt *loadedTrain, mq candidate.MatrixQualification) []string {
	var out []string
	if lt.row.ProposalRef == "" {
		return out
	}
	for _, f := range lt.row.Features {
		if !counted(lt, mq, f) {
			out = append(out, f.Node)
		}
	}
	slices.Sort(out)
	return out
}

// exemptOf are the nodes a finished train does not count: the bystanders of a proposal train, and, on a replacement,
// those its recovery recorded for the failed proposal train.
func (r *reread) exemptOf(lt *loadedTrain, mq candidate.MatrixQualification) map[string]bool {
	exempt := map[string]bool{}
	switch {
	case lt.row.ProposalRef != "":
		for _, n := range bystandersOf(lt, mq) {
			exempt[n] = true
		}
	case lt.row.Kind == kindReplacement && r.rec != nil:
		for _, n := range r.rec.Bystanders {
			exempt[n] = true
		}
	}
	return exempt
}

// abortRunning ends a running train that cannot be judged: its policy moved, or its results do not qualify at all.
// The slot is given back, the inputs are remembered, the owner is paged once and the running label is removed.
func (r *reread) abortRunning(ctx context.Context, lt *loadedTrain, reason string) error {
	t := &lt.row
	if t.Kind != "" {
		return r.abortRecoveryTrain(ctx, lt, reason)
	}
	from := t.State
	t.State, t.Reason, t.Finished = stateAborted, reason, r.now
	r.sched.Current = ""
	r.sched.LastSlot = t.PrevSlot
	r.sched.LastAbort = &lastAbort{Fingerprint: t.Fingerprint, Train: t.ID}
	r.wait()
	r.record(t, from)
	if err := r.s.page(ctx, Page{Key: "union-page:aborted:" + t.Fingerprint, Repo: r.repo, Reason: ReasonAborted}); err != nil {
		return err
	}
	labels, err := r.previousLabels(ctx, t)
	if err != nil {
		return err
	}
	return r.announce(ctx, t, stateAborted, labels, nil, nil)
}

// previousLabels gives each feature of an aborted train the label of its last finished verdict: an abort changes no
// qualification, so it must not change a label (FLG-3). A feature no finished train carried has none.
func (r *reread) previousLabels(ctx context.Context, t *trainRow) (map[string]string, error) {
	labels := uniformLabel(t, labelClear)
	err := r.s.d.Store.Tx(ctx, func(ctx context.Context, tx store.Txn) error {
		for _, f := range t.Features {
			held, err := getRow(ctx, tx, featureRowID(r.repo, f.Node))
			if err != nil || !held.exists {
				if err != nil {
					return err
				}
				continue
			}
			var fr featureRow
			if derr := decodeStrict(held.row.Payload, &fr); derr != nil || fr.V != payloadVersion || fr.Node != f.Node {
				return fmt.Errorf("%w: row %s is damaged", ErrCorrupt, held.row.ID)
			}
			switch {
			case fr.Verdict == stateBlocked:
				labels[f.Node] = labelBlocked
			case fr.Verdict == stateQualified && fr.Qualified:
				labels[f.Node] = labelQualified
			}
		}
		return nil
	})
	if err != nil {
		return nil, fmt.Errorf("read the last verdict of a feature: %w", err)
	}
	return labels, nil
}

// mismatchRecord is the audit record of a result recorded as a mismatch (SEC-11): which job, and which field.
func (r *reread) mismatchRecord(t *trainRow, j *trainJob, why string) audit.Record {
	return audit.Record{
		Actor:           r.s.actor(),
		TemplateVersion: r.s.cfg.BuildVersion,
		Subject:         audit.Subject{Kind: audit.SubjectTrain, Repo: string(r.repo), ID: t.ID},
		Action:          audit.ActionStateTransition,
		Target:          "union-result-mismatch",
		Outcome:         "ok",
		Attrs: map[string]string{
			"manifest": j.Manifest, "gate_check": j.Gate.CheckID, "attempt": strconv.Itoa(j.Attempt), "field": why,
		},
	}
}
