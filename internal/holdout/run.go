// Copyright 2026 The Lightsout Authors
// SPDX-License-Identifier: Apache-2.0

package holdout

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"slices"
	"strconv"
	"time"
)

// IssueGrant records an Acceptance run attempt and returns its grant. Only the acceptance scheduler may call it
// (WI-24). The run record must name an active (or frozen) suite revision whose bundle intent equals the record's
// and the current approved intent. When the suite has disclosed private cases (INT-7), the revision must carry an
// attestation covering all of them.
//
// Run IDs and assignments are globally unique: an assignment is bound to exactly one attempt, ever, so a fenced
// runner credential cannot open a later attempt and one credential cannot open two runs. A second call for the
// same run ID with the same pinned inputs issues a replacement attempt that fences every earlier one, but only
// while no attempt of the run has recorded an outcome (pass or fail); a rerun after an outcome needs a new run ID.
//
// A revision whose proposed successor is the suite head takes no grant: [ErrSuccessorPending], which wraps
// [ErrState]. So a live scheduler cannot keep restarting report windows and starve the successor's approval. [Store.Open]
// is unchanged, so an attempt granted before the proposal can still open, and approval then waits at most GrantTTL +
// MaxRunDuration.
func (s *Store) IssueGrant(ctx context.Context, cred Credential, rr RunRecord) (Grant, error) { // INT-7
	const op = "issue-grant"
	w, err := s.authorize(ctx, cred, op, &rr.Suite, RoleAcceptanceScheduler)
	if err != nil {
		return Grant{}, err
	}
	if cerr := s.checkSuite(ctx, w, op, rr.Suite); cerr != nil {
		return Grant{}, cerr
	}
	if err = rr.validate(); err != nil {
		s.refused(ctx, w, op, suiteRef(rr.Suite), err)
		return Grant{}, err
	}
	var g Grant
	err = s.run(ctx, w, op, suiteRef(rr.Suite), func(st *State, tx WriteTx, buf *auditBuf, rf ref) error {
		rec := st.Revisions[rr.SuiteRevision]
		switch {
		case rec == nil:
			return ErrNotFound
		case !rec.Status.usable():
			return ErrState
		case st.Head != rec.Revision:
			// Propose requires Parent == Head and refuses a child of a proposed head; Reject resets Head to the
			// parent; approval supersedes the parent. So a usable non-head revision always has a proposed successor
			// as the head, and refusing in any other case fails closed.
			return ErrSuccessorPending
		case rec.Bundle.IntentRevision != rr.IntentRevision:
			return ErrIntentMismatch
		}
		if _, ierr := s.intentCheck(ctx, rr.Suite, rec); ierr != nil {
			return ierr
		}
		if !attestationCovers(st, rec) {
			return ErrNotAttested
		}
		run := st.Runs[rr.RunID]
		if owner, taken := tx.RunSuite(rr.RunID); taken && (run == nil || owner != rr.Suite) {
			return ErrConflict
		}
		if run != nil && (!run.Record.samePin(rr) || slices.ContainsFunc(run.Attempts, hasOutcome)) {
			return ErrConflict
		}
		if tx.AssignmentBound(rr.Assignment) {
			return ErrConflict
		}
		attempt := 1
		if run != nil {
			attempt = len(run.Attempts) + 1
		}
		attrs := map[string]string{
			attrRevision: string(rr.SuiteRevision), attrRunID: clean(rr.RunID), attrAttempt: strconv.Itoa(attempt),
			"candidate": rr.CandidateSHA, "artifact": rr.ArtifactDigest, "switch_config": rr.SwitchConfigDigest,
			"switch_key":      clean(rr.SwitchKey),
			"intent_revision": clean(rr.IntentRevision), "assignment": clean(rr.Assignment),
		}
		s.commitTx(buf, w, op, rf, attrs)
		if run == nil {
			run = &RunState{Record: rr}
			st.Runs[rr.RunID] = run
		}
		run.Attempts = append(run.Attempts, AttemptState{
			Number: attempt, Assignment: rr.Assignment, ExpiresAt: s.cfg.Clock().Add(s.cfg.GrantTTL),
		})
		g = Grant{RunID: rr.RunID, Attempt: attempt, ExpiresAt: run.Attempts[len(run.Attempts)-1].ExpiresAt}
		return nil
	})
	if err != nil {
		return Grant{}, err
	}
	return g, nil
}

func hasOutcome(a AttemptState) bool { return a.Outcome != nil }

// attestationCovers reports whether the suite has no disclosures, or rec carries an attestation that includes all of
// them (INT-7 requalification).
func attestationCovers(st *State, rec *RevisionRecord) bool {
	if len(st.Disclosed) == 0 {
		return true
	}
	if rec.Attestation == nil {
		return false
	}
	for id := range st.Disclosed {
		if !rec.Attestation.Disclosed[id] {
			return false
		}
	}
	return true
}

// Reader is a read-only view of one revision's private files, handed to the acceptance runner. It holds private
// bytes and must stay outside the candidate's sandbox (WI-24).
type Reader struct {
	suite    SuiteID
	rev      Revision
	files    map[string]File
	paths    []string
	bindings []Binding
	pins     RunPins
	reportBy time.Time
}

// Pins returns the public inputs the run was granted for. The runner checks its job against them.
func (r *Reader) Pins() RunPins { return r.pins }

// ReportBy is the deadline for recording this attempt's outcome: when it opened plus the maximum run duration.
func (r *Reader) ReportBy() time.Time { return r.reportBy }

// Bindings returns a deep copy of the revision's scenario bindings. The result is private: it holds private entry
// and case IDs and must never be logged, rendered or sent anywhere the candidate can read.
func (r *Reader) Bindings() []Binding {
	out := make([]Binding, len(r.bindings))
	for i, b := range r.bindings {
		b.Private = slices.Clone(b.Private)
		out[i] = b
	}
	return out
}

// Suite returns the suite the reader belongs to.
func (r *Reader) Suite() SuiteID { return r.suite }

// Revision returns the revision the reader is scoped to.
func (r *Reader) Revision() Revision { return r.rev }

// Paths returns the file paths in order.
func (r *Reader) Paths() []string { return slices.Clone(r.paths) }

// File returns a copy of the file at path.
func (r *Reader) File(path string) (File, bool) {
	f, ok := r.files[path]
	f.Bytes = bytes.Clone(f.Bytes)
	return f, ok
}

// Runner denial reasons for the audit log. The caller always sees the bare [ErrDenied].
const (
	reasonUnknown      = "unknown"
	reasonFenced       = "fenced"
	reasonExpired      = "expired"
	reasonReused       = "reused"
	reasonUnusable     = "unusable"
	reasonStale        = "stale"
	reasonPending      = "pending"
	reasonIntentFailed = "intent-unavailable"
	reasonSession      = "session"
	reasonNotOpened    = "not-opened"
	reasonRecorded     = "recorded"
	reasonOutcome      = "bad-outcome"
	reasonLate         = "late"
	reasonFencedPass   = "fenced-pass"
	reasonPins         = "pins"
	reasonHalted       = "halted"
	reasonReleased     = "released"
)

// reasonError is a runner refusal: it becomes a denial with this audit reason.
type reasonError string

func (r reasonError) Error() string { return string(r) }

// Open lets the acceptance runner bound to a run's current attempt read that run's suite revision, once. Every
// failure is [ErrDenied] with no detail: an unknown run, another run's or assignment's credential, another repo,
// an expired, reused or fenced attempt, a revision no longer usable and stale or pending intent. A specific reason
// code goes to the audit log only. A backend failure is returned as an error, never as a denial. The attempt is
// bound to the runner's session on first open, and a session that opened an earlier attempt of the run cannot open
// a later one. A runner that has its job's pins calls [Store.OpenPinned], which adds the `pins` reason.
//
// A call while the installation is halted, or while the halt state cannot be read, is refused with [ErrHalted] (which
// does not wrap [ErrDenied]; the audit reason is `halted` or `halt-unknown`) as the last check. The refusal opens
// nothing, returns no Reader, and leaves the attempt unopened and unreleased, so the same attempt can be opened after
// the resume. On a durable backend the halt row is read share-locked in the write's own transaction. Open must not be
// called while the caller holds the halt row's update lock in another transaction (SEC-6, NFR-5).
func (s *Store) Open(ctx context.Context, cred Credential, runID string, attempt int) (*Reader, error) { // INT-6
	return s.open(ctx, cred, runID, attempt, nil)
}

// OpenPinned is Open for a job that claims the run's public pins. A job whose pins differ is refused in the same
// transaction, after the unknown-run, fence, assignment, reuse, released, expiry, usability and session checks and
// before the intent check and any file read, as a bare [ErrDenied] with audit reason `pins`. The refusal ends the
// attempt early: it is released with cause pins (and a `released` audit entry), so the scheduler moves on and pages
// within its backoff, not after GrantTTL. It still opens nothing (no session, no report deadline, no file read) and
// never blocks a successor approval (PIP-15, SEC-10, P6). An expired, fenced or reused attempt with bad pins keeps
// its own reason and is not released. A pins mismatch is decided before the halt check, so it still releases with
// cause pins while halted. A call while halted, or while the halt state cannot be read, is refused with [ErrHalted]
// as the last check, opens nothing and leaves the attempt unopened and unreleased, as for Open (SEC-6, NFR-5).
// Every other failure is as for Open.
func (s *Store) OpenPinned(ctx context.Context, cred Credential, runID string, attempt int, want JobPins) (*Reader, error) {
	return s.open(ctx, cred, runID, attempt, &want)
}

func (s *Store) open(ctx context.Context, cred Credential, runID string, attempt int, want *JobPins) (*Reader, error) {
	const op = "open"
	w, err := s.authorize(ctx, cred, op, nil, RoleAcceptanceRunner)
	if err != nil {
		return nil, err
	}
	suite, ok, err := s.runSuite(ctx, w, op, runID)
	if !ok {
		return nil, err
	}
	var rd *Reader
	err = s.runnerStep(ctx, w, op, suite, runID, attempt, true, func(run *RunState, tx WriteTx, rec *RevisionRecord, at *AttemptState, buf *auditBuf, rf ref) error {
		switch {
		case at.Opened:
			return reasonError(reasonReused)
		case at.Released != "":
			return reasonError(reasonReleased)
		case !s.cfg.Clock().Before(at.ExpiresAt):
			return reasonError(reasonExpired)
		case !rec.Status.usable():
			return reasonError(reasonUnusable)
		case slices.ContainsFunc(run.Attempts, func(a AttemptState) bool { return a.Session == w.Session }):
			return reasonError(reasonSession)
		case want != nil && !want.matches(run.Record):
			// After the checks above so a replay or an expired attempt keeps its own audit reason, but before the
			// intent check and any file read. The attempt ends here, unopened, so the scheduler need not wait for
			// the grant to expire (PIP-15, P6).
			at.Released = ReleasePins
			at.ReleasedAt = s.cfg.Clock()
			attrs := map[string]string{
				attrRevision: string(rec.Revision), attrRunID: clean(runID), attrAttempt: strconv.Itoa(attempt), attrCause: string(ReleasePins),
			}
			s.appendOK(buf, w, "released", rf, attrs)
			return reasonError(reasonPins)
		}
		if _, ierr := s.intentCheck(ctx, suite, rec); ierr != nil {
			if errors.Is(ierr, ErrConflict) { // a record bound to another suite is a corrupt backend: refuse, open nothing
				return abort(ierr)
			}
			return reasonError(intentReason(ierr))
		}
		files, ierr := loadFiles(tx, rec)
		if ierr != nil {
			return abort(ierr)
		}
		// Last check, right before the attempt is opened, so every other refusal is decided first and ErrHalted proves
		// nothing was opened (SEC-6, NFR-5). The attempt stays unopened and unreleased: it holds nothing, and the scheduler
		// sends it again after the resume.
		halted, herr := s.haltedIn(ctx, tx)
		if herr != nil {
			return abort(fmt.Errorf("%w: %w", ErrHalted, herr))
		}
		if halted {
			return reasonError(reasonHalted)
		}
		attrs := map[string]string{attrRevision: string(rec.Revision), attrRunID: clean(runID), attrAttempt: strconv.Itoa(attempt)}
		s.commitTx(buf, w, op, rf, attrs)
		at.Opened = true
		at.Session = w.Session
		at.ReportBy = s.cfg.Clock().Add(s.cfg.MaxRunDuration)
		rd = newReader(suite, rec.Revision, files, rec.Bundle.Scenarios, pinsOf(run.Record), at.ReportBy)
		return nil
	})
	if err != nil {
		return nil, err
	}
	return rd, nil
}

func intentReason(err error) string {
	switch {
	case errors.Is(err, ErrIntentPending):
		return reasonPending
	case errors.Is(err, ErrStaleIntent):
		return reasonStale
	}
	return reasonIntentFailed
}

func pinsOf(r RunRecord) RunPins {
	return RunPins{
		RunID: r.RunID, Suite: r.Suite, SuiteRevision: r.SuiteRevision, IntentRevision: r.IntentRevision,
		CandidateSHA: r.CandidateSHA, ArtifactDigest: r.ArtifactDigest, SwitchConfigDigest: r.SwitchConfigDigest,
		SwitchKey: r.SwitchKey, SwitchConfig: r.SwitchConfig,
	}
}

func newReader(suite SuiteID, rev Revision, files []File, bindings []Binding, pins RunPins, reportBy time.Time) *Reader {
	rd := &Reader{suite: suite, rev: rev, files: make(map[string]File, len(files)), bindings: make([]Binding, len(bindings)), pins: pins, reportBy: reportBy}
	for i, b := range bindings {
		b.Private = slices.Clone(b.Private)
		rd.bindings[i] = b
	}
	for _, f := range files {
		rd.files[f.Path] = f
		rd.paths = append(rd.paths, f.Path)
	}
	return rd
}

// RecordOutcome stores the result of an attempt, which must have been opened by the calling session and not yet
// recorded, before its report deadline (MaxRunDuration after it opened). A fenced (older) attempt may still record a
// failure until its deadline, and that failure freezes the revision like any other, but it can never record a pass. A failure freezes the suite revision (PIP-15): a plain successor is refused afterwards, and only
// a correction citing this run may replace it (INT-9). An outcome is recorded
// even if the revision was superseded or went stale meanwhile, because the failure is evidence; approval of a
// successor waits for opened attempts to record, so a recorded failure always lands on the head of the lineage.
//
// A record while the installation is halted, or while the halt state cannot be read, is refused with [ErrHalted]
// (which does not wrap [ErrDenied]; the refusal is recorded on the denial chain with reason "halted" when the state
// read as halted and "halt-unknown" when it could not be read) and records no outcome. A halted refusal ends the
// attempt: it is released with cause fenced and a `released` audit entry, so it no longer leaves the slot open until
// ReportBy, and the scheduler does not charge it (PIP-15, P6). A halt-unknown refusal leaves the attempt opened,
// and the runner releases it with [Store.ReleaseAttempt]. ErrHalted still proves nothing was recorded. An attempt
// that was released, before or by this call, refuses every later record with reason `released`. Every other refusal
// is decided first. On a durable backend the halt
// row is read in the write's own transaction under a shared lock, so a halt commits either before the read (and the
// record is refused) or after the record commits. RecordOutcome must not be called while the caller holds the halt
// row's update lock in another transaction (SEC-6, NFR-5).
func (s *Store) RecordOutcome(ctx context.Context, cred Credential, runID string, attempt int, out Outcome) error { // PIP-15, INT-9
	const op = "record-outcome"
	w, err := s.authorize(ctx, cred, op, nil, RoleAcceptanceRunner)
	if err != nil {
		return err
	}
	suite, ok, err := s.runSuite(ctx, w, op, runID)
	if !ok {
		return err
	}
	return s.runnerStep(ctx, w, op, suite, runID, attempt, false, func(run *RunState, tx WriteTx, rec *RevisionRecord, at *AttemptState, buf *auditBuf, rf ref) error {
		switch {
		case !at.Opened:
			return reasonError(reasonNotOpened)
		case at.Session != w.Session:
			return reasonError(reasonSession)
		case at.Outcome != nil:
			return reasonError(reasonRecorded)
		case at.Released != "":
			return reasonError(reasonReleased)
		case at.Abandoned, !s.cfg.Clock().Before(at.ReportBy):
			// Once an approval has treated the attempt as abandoned it can never record, whatever this caller's
			// clock says: a stepped-back clock or a slower replica must not land a failure on a superseded revision.
			return reasonError(reasonLate)
		case at.Number != len(run.Attempts) && out.Passed:
			return reasonError(reasonFencedPass) // a fenced attempt may still report a failure, never a pass
		}
		failed, symptoms, valid := cleanOutcome(out, rec.Bundle)
		if !valid {
			return reasonError(reasonOutcome)
		}
		// Last check, right before the commit, so every other refusal (including a replay) is decided first and
		// ErrHalted proves nothing was recorded (SEC-6, NFR-5).
		halted, herr := s.haltedIn(ctx, tx)
		if herr != nil {
			return abort(fmt.Errorf("%w: %w", ErrHalted, herr))
		}
		if halted {
			// Nothing was recorded: end the attempt so it stops holding the run, a successor's approval and the
			// time to page (PIP-15, P6). The state change commits with the refusal.
			at.Released = ReleaseFenced
			at.ReleasedAt = s.cfg.Clock()
			attrs := map[string]string{
				attrRevision: string(rec.Revision), attrRunID: clean(runID), attrAttempt: strconv.Itoa(attempt), attrCause: string(ReleaseFenced),
			}
			s.appendOK(buf, w, "released", rf, attrs)
			return reasonError(reasonHalted)
		}
		attrs := map[string]string{
			attrRevision: string(rec.Revision), attrRunID: clean(runID), attrAttempt: strconv.Itoa(attempt),
			"passed": strconv.FormatBool(out.Passed),
		}
		s.commitTx(buf, w, op, rf, attrs)
		at.Outcome = &Outcome{Passed: out.Passed, FailedScenarios: failed, Symptoms: symptoms}
		if !out.Passed && rec.Status == StatusActive {
			rec.Status = StatusFrozen
		}
		return nil
	})
}

// ReleaseAttempt ends an opened attempt that will record nothing, so it stops holding the run, the successor's
// approval (INT-9) and the time to page (PIP-15, P6). Only the acceptance runner bound to the attempt, in the session
// that opened it, may call it, with cause [ReleaseFenced] or [ReleaseUnavailable]; any other cause is [ErrInvalid]
// ([ReleasePins] is set only by [Store.OpenPinned]). Refusals are the bare [ErrDenied] with an audit reason: not
// opened, session, recorded (an outcome exists), released (another cause), late (abandoned or at or past ReportBy).
// A repeat with the same session and cause succeeds without a state change (audited with repeat=true).
//
// It does not read the halt state: it records no outcome, grants nothing, cannot make a run pass and only removes
// the attempt's ability to record, so it is allowed while halted, like [Store.SettleRun] (SEC-6).
func (s *Store) ReleaseAttempt(ctx context.Context, cred Credential, runID string, attempt int, cause ReleaseCause) error { // PIP-15, P6, SEC-6
	const op = "release-attempt"
	w, err := s.authorize(ctx, cred, op, nil, RoleAcceptanceRunner)
	if err != nil {
		return err
	}
	if cause != ReleaseFenced && cause != ReleaseUnavailable {
		err = invalidf("release cause")
		s.refused(ctx, w, op, ref{}, err)
		return err
	}
	suite, ok, err := s.runSuite(ctx, w, op, runID)
	if !ok {
		return err
	}
	return s.runnerStep(ctx, w, op, suite, runID, attempt, false, func(_ *RunState, _ WriteTx, rec *RevisionRecord, at *AttemptState, buf *auditBuf, rf ref) error {
		attrs := map[string]string{
			attrRevision: string(rec.Revision), attrRunID: clean(runID), attrAttempt: strconv.Itoa(attempt), attrCause: string(cause),
		}
		switch {
		case !at.Opened:
			return reasonError(reasonNotOpened)
		case at.Session != w.Session:
			return reasonError(reasonSession)
		case at.Outcome != nil:
			return reasonError(reasonRecorded)
		case at.Released == cause:
			attrs["repeat"] = "true"
			s.commitTx(buf, w, op, rf, attrs)
			return nil
		case at.Released != "":
			return reasonError(reasonReleased)
		case at.Abandoned, !s.cfg.Clock().Before(at.ReportBy):
			return reasonError(reasonLate)
		}
		s.commitTx(buf, w, op, rf, attrs)
		at.Released = cause
		at.ReleasedAt = s.cfg.Clock()
		return nil
	})
}

// cleanOutcome validates an outcome against the bundle's public scenario IDs and returns the sorted, de-duplicated
// failed IDs and a copy of the symptoms. A pass has no failed IDs and no symptoms. A failure names at least one
// failed scenario and exactly one defined symptom for each, and no symptom for any other ID (PIP-15).
func cleanOutcome(o Outcome, b Bundle) (failed []string, symptoms map[string]Symptom, ok bool) {
	if o.Passed && (len(o.FailedScenarios) > 0 || len(o.Symptoms) > 0) || len(o.FailedScenarios) > MaxScenarios {
		return nil, nil, false
	}
	failed = slices.Compact(slices.Sorted(slices.Values(o.FailedScenarios)))
	ids := b.ScenarioIDs()
	for _, id := range failed {
		if !slices.Contains(ids, id) {
			return nil, nil, false
		}
	}
	if o.Passed {
		return failed, nil, true
	}
	if len(failed) == 0 || len(o.Symptoms) != len(failed) {
		return nil, nil, false
	}
	symptoms = make(map[string]Symptom, len(failed))
	for _, id := range failed {
		sy, present := o.Symptoms[id]
		if !present || !sy.Valid() {
			return nil, nil, false
		}
		symptoms[id] = sy
	}
	return failed, symptoms, true
}

// runSuite resolves a run's suite after authorization with one index lookup that costs the same whether or not
// the run exists, and checks the runner's repo before any suite is read. An unknown run and another repo's run are
// the same denial, audited with the same subject. A backend failure is returned as a wrapped error (not ErrDenied) and audited on the denial chain with the
// install-level subject.
func (s *Store) runSuite(ctx context.Context, w Workload, op, runID string) (suite SuiteID, ok bool, err error) {
	suite, found, err := s.cfg.Backend.SuiteOfRun(ctx, runID)
	if err != nil {
		s.deny(ctx, &w, op, ref{}, refusalCode(err))
		return SuiteID{}, false, wrapOp(op, err)
	}
	if !found || suite.Repo != w.Repo {
		s.deny(ctx, &w, op, ref{}, reasonUnknown)
		return SuiteID{}, false, ErrDenied
	}
	return suite, true, nil
}

// runnerStep loads the run, revision and attempt for a runner call and checks the run's current attempt and the
// runner's assignment before calling fn. With currentOnly false an older, fenced attempt is selected too. fn returns a reasonError for a refusal (committed as a no-op apart from
// stale marking), an [abort] error for a real failure, or nil. A refusal is a denial.
func (s *Store) runnerStep(ctx context.Context, w Workload, op string, suite SuiteID, runID string, attempt int, currentOnly bool,
	fn func(*RunState, WriteTx, *RevisionRecord, *AttemptState, *auditBuf, ref) error,
) error {
	var reason string
	rf := suiteRef(suite)
	err := s.cfg.Backend.Update(ctx, suite, func(st *State, tx WriteTx) error {
		initState(st)
		rf = rf.at(st)
		run := st.Runs[runID]
		if run == nil || run.Record.Suite != suite || len(run.Attempts) == 0 {
			reason = reasonUnknown
			return nil
		}
		if attempt < 1 || attempt > len(run.Attempts) {
			reason = reasonUnknown
			return nil
		}
		at := &run.Attempts[attempt-1]
		rec := st.Revisions[run.Record.SuiteRevision]
		switch {
		case rec == nil:
			reason = reasonUnknown
		case currentOnly && attempt != len(run.Attempts):
			reason = reasonFenced
		case at.Assignment != w.Assignment:
			reason = reasonAssignment
		}
		if reason != "" {
			return nil
		}
		buf := &auditBuf{}
		r := fn(run, tx, rec, at, buf, rf)
		var a *abortError
		var rr reasonError
		if errors.As(r, &a) {
			return a.err
		}
		if ferr := s.flush(ctx, tx, buf); ferr != nil {
			return ferr
		}
		switch {
		case errors.As(r, &rr):
			reason = string(rr)
		case r != nil:
			reason = reasonUnknown
		}
		return nil
	})
	if err != nil {
		// The success entry rolled back with the transaction, so the denial chain records the call whatever failed (NFR-4).
		s.deny(ctx, &w, op, rf, refusalCode(err))
		return wrapOp(op, err)
	}
	if reason != "" {
		s.deny(ctx, &w, op, rf, reason)
		if reason == reasonHalted {
			return ErrHalted
		}
		return ErrDenied
	}
	return nil
}

// haltedIn reads the halt state for a write. On a backend whose write transaction serves rows it reads in that
// transaction under a shared lock; otherwise a durable backend (one that is a [DurableBackend], or any backend unless
// [Config.AllowNonDurable] is set) cannot fence and the call fails closed, and only a non-durable backend falls back to a
// transaction of its own (SEC-6).
func (s *Store) haltedIn(ctx context.Context, tx WriteTx) (bool, error) {
	if rt, ok := tx.(RowsTx); ok {
		return s.cfg.Halt.HaltedShared(ctx, rt.Rows())
	}
	if _, durable := s.cfg.Backend.(DurableBackend); durable || !s.cfg.AllowNonDurable {
		return false, errors.New("holdout: backend cannot fence on halt")
	}
	return s.cfg.Halt.HaltedNow(ctx)
}
