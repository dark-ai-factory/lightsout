// Copyright 2026 The Lightsout Authors
// SPDX-License-Identifier: Apache-2.0

package holdout

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"errors"
	"fmt"
	"log/slog"
	"maps"
	"strconv"
	"time"

	"github.com/elliott-davis/lightsout/internal/audit"
	"github.com/elliott-davis/lightsout/internal/store"
)

// DefaultGrantTTL is how long a grant can be opened after it is issued.
const DefaultGrantTTL = time.Hour

// Config holds a [Store]'s collaborators. All are injected; nothing is global.
type Config struct {
	Backend  Backend
	Verifier Verifier
	Intents  IntentSource
	// Issues is required. [Store.Propose] asks it for the suite's issue node ID, which becomes the ID of every issue
	// audit subject of the suite (NFR-4, AGT-6). No other call uses it.
	Issues IssueNodes
	Audit  Auditor
	Clock  func() time.Time
	// GrantTTL is the lifetime of a grant. Zero means [DefaultGrantTTL].
	GrantTTL time.Duration
	// MaxRunDuration bounds how long an opened attempt may take to report. It is required and must be positive.
	// An opened attempt blocks the approval of a successor revision until it records an outcome or this deadline
	// passes, so a dead runner cannot wedge a suite forever, and cannot report a pass after the deadline.
	MaxRunDuration time.Duration
	// AllowNonDurable lets New accept a backend that is not a DurableBackend. Only tests and development set it.
	// Production wiring never does, so a factory configured with the in-memory backend fails to start with
	// ErrNotDurable (INT-6, NFR-4).
	AllowNonDurable bool
	// Halt is required. It fences [Store.RecordOutcome], [Store.Open] and [Store.OpenPinned] on the installation's halt state (SEC-6).
	Halt HaltState
	// LayerCaps is required: the most scenarios a bundle may bind per layer. [New] validates it and keeps a copy,
	// so a caller changing its map later changes nothing (PIP-15).
	LayerCaps LayerCaps
	// Limits is required: it reports a suite's current revision limit once the suite holds [BaseRevisionLimit]
	// revisions (PIP-15, INT-9).
	Limits RevisionLimits
	// Logger is optional; nil discards. It receives only audit appends that failed for denials and refusals, as
	// static fields (op, reason, audit_error, field), never the error text.
	Logger *slog.Logger
}

// Store is the holdout store. It is safe for concurrent use if its backend is.
//
// A write with a transactional backend takes the audit decision chain's head lock in its own transaction, so a
// caller must never call it while holding a store transaction that has appended a decision: it would wait on
// itself until lock_timeout and fail with a retry error.
type Store struct {
	cfg Config
}

// New returns a store. Every collaborator except Logger is required.
func New(cfg Config) (*Store, error) {
	switch {
	case cfg.Backend == nil:
		return nil, errors.New("holdout: nil backend")
	case cfg.Verifier == nil:
		return nil, errors.New("holdout: nil verifier")
	case cfg.Intents == nil:
		return nil, errors.New("holdout: nil intent source")
	case cfg.Issues == nil:
		return nil, errors.New("holdout: nil issue resolver")
	case cfg.Audit == nil:
		return nil, errors.New("holdout: nil auditor")
	case cfg.Clock == nil:
		return nil, errors.New("holdout: nil clock")
	case cfg.Halt == nil:
		return nil, errors.New("holdout: nil halt")
	case cfg.Limits == nil:
		return nil, errors.New("holdout: nil revision limits")
	case cfg.GrantTTL < 0:
		return nil, errors.New("holdout: negative grant ttl")
	case cfg.MaxRunDuration <= 0:
		return nil, errors.New("holdout: max run duration must be positive")
	case cfg.GrantTTL%time.Microsecond != 0:
		return nil, errors.New("holdout: grant ttl must be a whole number of microseconds")
	case cfg.MaxRunDuration%time.Microsecond != 0:
		return nil, errors.New("holdout: max run duration must be a whole number of microseconds")
	}
	if err := cfg.LayerCaps.Validate(); err != nil {
		return nil, fmt.Errorf("holdout: layer caps: %w", err)
	}
	cfg.LayerCaps = maps.Clone(cfg.LayerCaps)
	if !cfg.AllowNonDurable {
		if _, ok := cfg.Backend.(DurableBackend); !ok {
			return nil, ErrNotDurable
		}
	}
	if cfg.GrantTTL == 0 {
		cfg.GrantTTL = DefaultGrantTTL
	}
	if cfg.Logger == nil {
		cfg.Logger = slog.New(slog.DiscardHandler)
	}
	// Every stored time is UTC at the microsecond precision PostgreSQL keeps, so a value round-trips unchanged
	// through any backend (CheckStorable refuses anything else).
	clock := cfg.Clock
	cfg.Clock = func() time.Time { return clock().UTC().Truncate(time.Microsecond) }
	return &Store{cfg: cfg}, nil
}

// Audit attribute keys.
const (
	attrRole     = "role"
	attrSession  = "session"
	attrRevision = "revision"
	attrCause    = "cause"
	attrRunID    = "run_id"
	attrAttempt  = "attempt"
	attrSuite    = "suite"
)

// Reason codes written to the audit log for denials. They never reveal whether a suite, revision or grant exists.
const (
	reasonUnverified = "unverified"
	reasonRole       = "role"
	reasonRepo       = "repo"
	reasonAssignment = "assignment"
)

// checkSuite refuses a malformed suite ID from an authorized caller, and audits the refusal.
func (s *Store) checkSuite(ctx context.Context, w Workload, op string, suite SuiteID) error {
	if suite.valid() {
		return nil
	}
	err := invalidf("suite")
	s.refused(ctx, w, op, suiteRef(suite), err)
	return err
}

// authorize verifies the credential and checks role and repo scope. It touches no backend. A denial is audited and
// returned as [ErrDenied] with no further detail.
func (s *Store) authorize(ctx context.Context, cred Credential, op string, suite *SuiteID, roles ...Role) (Workload, error) {
	// A denied caller drives no read and no forge call, and its claim is untrusted: the entry names the claimed suite
	// in an attribute and never an issue subject (SEC-11, NFR-4).
	var rf ref
	if suite != nil {
		rf = suiteRef(*suite)
	}
	w, err := s.cfg.Verifier.Verify(ctx, cred)
	if err != nil || !w.valid() {
		s.deny(ctx, nil, op, rf, reasonUnverified)
		return Workload{}, ErrDenied
	}
	if !hasRole(roles, w.Role) {
		s.deny(ctx, &w, op, rf, reasonRole)
		return Workload{}, ErrDenied
	}
	if suite != nil && w.Repo != suite.Repo {
		s.deny(ctx, &w, op, rf, reasonRepo)
		return Workload{}, ErrDenied
	}
	// QE and the scenario reviewer work on one suite: repo scope alone is not enough (INT-6).
	if suite != nil && (w.Role == RoleQE || w.Role == RoleScenarioReviewer) && w.Assignment != suite.Assignment() {
		s.deny(ctx, &w, op, rf, reasonAssignment)
		return Workload{}, ErrDenied
	}
	return w, nil
}

func hasRole(roles []Role, r Role) bool {
	for _, x := range roles {
		if x == r {
			return true
		}
	}
	return false
}

// valid reports whether a verified workload carries what the store needs. A workload that does not is unverified.
func (w Workload) valid() bool {
	// Every field the store copies into an audit record must be auditable, or a denial could not be recorded.
	if !validText(string(w.Role), maxFieldBytes) || !validRepo(w.Repo) {
		return false
	}
	if w.TemplateVersion != "" && !validText(w.TemplateVersion, maxFieldBytes) {
		return false
	}
	if !validText(w.Principal, maxFieldBytes) || !validText(w.Session, maxFieldBytes) {
		return false
	}
	return w.Role != RoleAcceptanceRunner || validText(w.Assignment, maxFieldBytes)
}

func (w Workload) author() Author { return Author{Principal: w.Principal, Session: w.Session} }

func (w Workload) actor() audit.Actor { return audit.Actor{Kind: audit.ActorAgent, ID: w.Principal} }

func (w Workload) templateVersion() string {
	if w.TemplateVersion == "" {
		return "unknown"
	}
	return w.TemplateVersion
}

// ref names what an audit entry is about: the suite a call claims, if any, and the issue node bound to the suite in
// its stored state. A call that has not read the suite's state has no node, so its entry uses the install subject and
// carries the claimed suite as an attribute. An issue subject is never built without a node, and never from the
// issue number (NFR-4, AGT-6).
type ref struct {
	suite    SuiteID
	hasSuite bool
	node     string
}

// suiteRef claims a suite with no node.
func suiteRef(suite SuiteID) ref { return ref{suite: suite, hasSuite: true} }

// at returns r with the node of st, when st has one bound. Callers use it inside a transaction.
func (r ref) at(st *State) ref {
	if st.IssueNode != "" {
		r.node = st.IssueNode
	}
	return r
}

func (r ref) subject() audit.Subject {
	if r.node != "" && r.hasSuite && r.suite.valid() {
		return audit.Subject{Kind: audit.SubjectIssue, Repo: string(r.suite.Repo), ID: r.node}
	}
	return audit.Subject{Kind: audit.SubjectInstall, ID: "holdout"}
}

// successSubject is the subject of an entry for a call that succeeded. The audit log accepts a tool call only on a
// change, issue or repo subject, so a suite with no bound node (never proposed) falls back to its repo as a whole
// (ID equals Repo, see [audit.SubjectRepo]), not to an issue named by number (NFR-4, AGT-6).
func (r ref) successSubject() audit.Subject {
	if s := r.subject(); s.Kind == audit.SubjectIssue || !r.hasSuite || !r.suite.valid() {
		return s
	}
	return audit.Subject{Kind: audit.SubjectRepo, Repo: string(r.suite.Repo), ID: string(r.suite.Repo)}
}

// addSuiteAttr names the claimed suite on an entry that does not name the issue, so an investigator can still find
// claims and calls on a suite that has no bound node. It runs only for a suite that passes valid(), so the text is
// bounded and has no control characters; it is quoted whole, never truncated, so suites that differ only in a long
// repo ID's tail stay distinct.
func (r ref) addSuiteAttr(rec *audit.Record) {
	if rec.Subject.Kind == audit.SubjectIssue || !r.hasSuite || !r.suite.valid() {
		return
	}
	if rec.Attrs == nil {
		rec.Attrs = map[string]string{}
	}
	rec.Attrs[attrSuite] = strconv.QuoteToASCII(r.suite.String())
}

// auditDetachTimeout bounds a denial or refusal append. The append is detached from the caller's cancellation so a
// client that disconnects, or a call that timed out waiting on a gate, cannot erase its entry (NFR-4).
const auditDetachTimeout = 5 * time.Second

// deny appends a denial entry. It is best effort: the caller is denied whether or not the append works, and the
// denial itself must not depend on the log. A failed append is logged (see [Store.unaudited]).
func (s *Store) deny(ctx context.Context, w *Workload, op string, rf ref, reason string) {
	rec := audit.Record{
		Actor:   audit.Actor{Kind: audit.ActorExternal, ID: "unverified"},
		Subject: rf.subject(),
		Action:  audit.ActionDecision,
		Target:  "holdout." + op,
		Outcome: string(audit.VerdictDenied),
		Decision: &audit.Decision{
			Operation: "holdout." + op,
			Verdict:   audit.VerdictDenied,
			Reason:    reason,
		},
	}
	if w != nil {
		rec.Actor = w.actor()
		rec.TemplateVersion = w.templateVersion()
		rec.Decision.Role = string(w.Role)
		rec.Attrs = map[string]string{attrSession: clean(w.Session)}
	}
	rf.addSuiteAttr(&rec)
	actx, cancel := context.WithTimeout(context.WithoutCancel(ctx), auditDetachTimeout)
	defer cancel()
	if _, err := s.cfg.Audit.Append(actx, rec); err != nil {
		s.unaudited(actx, op, reason, err)
	}
}

// unaudited logs a denial or refusal whose audit append failed. It logs the failure's kind and field only: database
// errors can carry row values, so the error text, credential, repo, session and suite never reach the log (SEC-1).
func (s *Store) unaudited(ctx context.Context, op, reason string, err error) {
	kind := "store"
	switch {
	case errors.Is(err, audit.ErrInvalidRecord):
		kind = "invalid-record"
	case errors.Is(err, context.Canceled), errors.Is(err, context.DeadlineExceeded):
		kind = "context"
	}
	attrs := []slog.Attr{
		slog.String("op", "holdout."+op),
		slog.String("reason", reason),
		slog.String("audit_error", kind),
	}
	var re *audit.RecordError
	if errors.As(err, &re) {
		attrs = append(attrs, slog.String("field", re.Field))
	}
	s.cfg.Logger.LogAttrs(ctx, slog.LevelError, "holdout_audit_append_failed", attrs...)
}

// refused appends an entry for an authorized call that was refused. Best effort, like [Store.deny]: the caller's
// result never depends on the log, but a failed append is logged. An entry that
// has no valid suite to name uses the decision form with the install-level subject, which the audit log accepts.
func (s *Store) refused(ctx context.Context, w Workload, op string, rf ref, err error) {
	rec := audit.Record{
		Actor:           w.actor(),
		TemplateVersion: w.templateVersion(),
		Subject:         rf.subject(),
		Action:          audit.ActionToolCall,
		Target:          "holdout." + op,
		Outcome:         "refused",
		Attrs:           map[string]string{attrSession: clean(w.Session), "reason": refusalCode(err)},
	}
	if rec.Subject.Kind == audit.SubjectInstall {
		rec.Action = audit.ActionDecision
		rec.Outcome = string(audit.VerdictDenied)
		rec.Decision = &audit.Decision{
			Operation: "holdout." + op, Role: string(w.Role), Verdict: audit.VerdictDenied, Reason: refusalCode(err),
		}
		rf.addSuiteAttr(&rec)
	}
	actx, cancel := context.WithTimeout(context.WithoutCancel(ctx), auditDetachTimeout)
	defer cancel()
	if _, aerr := s.cfg.Audit.Append(actx, rec); aerr != nil {
		s.unaudited(actx, op, refusalCode(err), aerr)
	}
}

func refusalCode(err error) string {
	for _, c := range []struct {
		err  error
		code string
	}{
		// First: a halt read error can wrap store.ErrRetry or others, and the audit code must match what the caller sees.
		{ErrHalted, "halt-unknown"},
		{ErrInvalid, "invalid"},
		{ErrNotFound, "not-found"},
		{ErrConflict, "conflict"},
		{ErrSuccessorPending, "successor-pending"},
		{ErrState, "state"},
		{ErrLimit, "limit"},
		{ErrFrozen, "frozen"},
		{ErrBadCorrection, "bad-correction"},
		{ErrNotIndependent, "not-independent"},
		{ErrIntentMismatch, "intent-mismatch"},
		{ErrStaleIntent, "stale-intent"},
		{ErrIntentPending, "intent-pending"},
		{ErrIntentUnavailable, "intent-unavailable"},
		{ErrIssueUnavailable, "issue-unavailable"},
		{ErrDenied, "denied"},
		{store.ErrRetry, "retry"},
		{ErrAudit, "audit"},
	} {
		if errors.Is(err, c.err) {
			return c.code
		}
	}
	var mm *MismatchError
	if errors.As(err, &mm) {
		return "scenario-mismatch"
	}
	var cv *CoverageError
	if errors.As(err, &cv) {
		return "coverage"
	}
	return "error"
}

// auditBuf holds the success entries of one backend transaction. They are appended only after the function's own
// I/O (the intent lookups) is done and in the same transaction as the state when the backend supports it, so a
// commit that fails leaves no success entry behind (NFR-4).
type auditBuf struct{ recs []audit.Record }

// commitAudit appends the success entry of a read path directly. Callers do it before returning private bytes, and
// release nothing when it fails. Update paths use [Store.commitTx]. Inside a View callback it must be the last
// fallible step, after every ReadTx read, because pgstore's View returns a sticky ReadTx error after fn.
func (s *Store) commitAudit(ctx context.Context, w Workload, op string, rf ref, attrs map[string]string) error {
	_, err := s.cfg.Audit.Append(ctx, s.outcomeRecord(w, op, "ok", rf, attrs))
	if err != nil {
		return fmt.Errorf("%w: %w", ErrAudit, err)
	}
	return nil
}

// commitTx buffers the success entry of an update path; see [auditBuf].
func (s *Store) commitTx(buf *auditBuf, w Workload, op string, rf ref, attrs map[string]string) {
	buf.recs = append(buf.recs, s.outcomeRecord(w, op, "ok", rf, attrs))
}

// appendOK buffers an "abandoned"-style state entry.
func (s *Store) appendOK(buf *auditBuf, w Workload, op string, rf ref, attrs map[string]string) {
	buf.recs = append(buf.recs, s.outcomeRecord(w, op, op, rf, attrs))
}

func (s *Store) outcomeRecord(w Workload, op, outcome string, rf ref, attrs map[string]string) audit.Record {
	a := map[string]string{attrRole: string(w.Role), attrSession: clean(w.Session)}
	for k, v := range attrs {
		a[k] = v
	}
	rec := audit.Record{
		Actor:           w.actor(),
		TemplateVersion: w.templateVersion(),
		Subject:         rf.successSubject(),
		Action:          audit.ActionToolCall,
		Target:          "holdout." + op,
		Outcome:         outcome,
		Attrs:           a,
	}
	rf.addSuiteAttr(&rec) // an unbound suite's success entry is still findable by suite
	return rec
}

// flush appends the buffered entries, through the transaction's own auditor when the backend provides one (so they
// commit or roll back with the state) and through the configured auditor otherwise. The caller returns a flush
// error from the backend function, which aborts the transaction.
func (s *Store) flush(ctx context.Context, tx WriteTx, buf *auditBuf) error {
	a := s.cfg.Audit
	if ta, ok := tx.(Auditor); ok {
		a = ta
	}
	for i := range buf.recs {
		if _, err := a.Append(ctx, buf.recs[i]); err != nil {
			return fmt.Errorf("%w: %w", ErrAudit, err)
		}
	}
	buf.recs = nil
	return nil
}

// checkLimit refuses a limit outside [BaseRevisionLimit, MaxRevisions], so a corrupt or lying source fails closed.
func checkLimit(n int) error {
	if n < BaseRevisionLimit || n > MaxRevisions {
		return fmt.Errorf("holdout: revision limit %d is outside [%d, %d]", n, BaseRevisionLimit, MaxRevisions)
	}
	return nil
}

// revisionLimit returns the suite's current limit for a suite holding n revisions. Below the base it reads
// nothing: the limit is never lower than the base.
func (s *Store) revisionLimit(ctx context.Context, suite SuiteID, n int) (int, error) {
	if n < BaseRevisionLimit {
		return BaseRevisionLimit, nil
	}
	limit, err := s.cfg.Limits.Limit(ctx, suite)
	if err != nil {
		return 0, fmt.Errorf("holdout: read revision limit: %w", err)
	}
	if cerr := checkLimit(limit); cerr != nil {
		return 0, cerr
	}
	return limit, nil
}

// clean makes caller-supplied text safe and short for the audit log.
func clean(s string) string {
	const limit = 128
	if len(s) > limit {
		s = s[:limit]
	}
	return strconv.QuoteToASCII(s)
}

// checkBound refuses a stored record whose bundle names a different suite than the one the call was authorized for.
// Propose stores a bundle under its own suite, so a mismatch means a corrupt or tampered backend: it fails closed
// before any intent lookup, file read or state change (INT-9, SEC-1).
func checkBound(suite SuiteID, rec *RevisionRecord) error {
	if rec.Bundle.Suite != suite {
		return ErrConflict
	}
	return nil
}

// intentCheck confirms, inside a backend transaction, that the current intent is approved, has no pending edit
// and equals the bundle's. If the approved intent has moved on it marks an active revision stale, which the
// caller commits by returning nil from the transaction.
func (s *Store) intentCheck(ctx context.Context, suite SuiteID, rec *RevisionRecord) (IntentState, error) {
	if err := checkBound(suite, rec); err != nil {
		return IntentState{}, err
	}
	st, err := s.cfg.Intents.Current(ctx, suite)
	if err != nil {
		return IntentState{}, wrapUnavailable(err)
	}
	switch {
	case st.Pending:
		return st, ErrIntentPending
	case st.Approved == "" || st.Approved != rec.Bundle.IntentRevision:
		if rec.Status == StatusActive {
			rec.Status = StatusStale
		}
		return st, ErrStaleIntent
	}
	return st, nil
}

// abortError marks a real failure (an audit or backend error) inside a transaction step, as opposed to a refusal.
type abortError struct{ err error }

func (e *abortError) Error() string { return e.err.Error() }

func abort(err error) error { return &abortError{err: err} }

// run executes a transactional step. A plain error returned by fn is a refusal: it commits whatever fn changed so
// far (only stale marking) and is returned after the refusal is audited. An [abort] error aborts the transaction.
func (s *Store) run(ctx context.Context, w Workload, op string, rf ref, fn func(*State, WriteTx, *auditBuf, ref) error) error {
	var refusal error
	err := s.cfg.Backend.Update(ctx, rf.suite, func(st *State, tx WriteTx) error {
		initState(st)
		rf = rf.at(st)
		buf := &auditBuf{}
		r := fn(st, tx, buf, rf)
		var a *abortError
		if errors.As(r, &a) {
			return a.err
		}
		if ferr := s.flush(ctx, tx, buf); ferr != nil {
			return ferr
		}
		refusal = r
		return nil
	})
	if err != nil {
		// Whatever failed (a conflict only the commit can see, a busy suite, a database error), the success entry
		// rolled back with the transaction, so the denial chain must still record the call (NFR-4). Best effort:
		// it goes to the reserved pool, so it is attempted even when the decision chain's append was what failed.
		s.refused(ctx, w, op, rf, err)
		return wrapOp(op, err)
	}
	if refusal != nil {
		s.refused(ctx, w, op, rf, refusal)
	}
	return refusal
}

// currentIntent reads the suite's intent state. A failing source fails the call closed with [ErrIntentUnavailable]
// and never reads as a stored status or as not-eligible (INT-9).
func (s *Store) currentIntent(ctx context.Context, suite SuiteID) (IntentState, error) {
	in, err := s.cfg.Intents.Current(ctx, suite)
	if err != nil {
		return IntentState{}, wrapUnavailable(err)
	}
	return in, nil
}

// effective returns what a reader should see: an active revision whose intent was superseded is reported stale
// even if no call has marked it yet, and eligible says whether the revision may be used for a run right now: it is
// usable, the current approved intent equals its own with no pending edit, and it carries the attestation that
// the suite's disclosures require.
// needsSuccessor says the revision can never become eligible, so only a new revision helps: it is rejected,
// superseded or stale; or it is usable, the intent has no pending edit and the approved intent differs from its
// own; or it is usable and unattestable whatever the intent state (its scenarios bind only cases the suite already
// disclosed, so every attestation fails coverage; judged from the stored status, so a pending edit does not hide
// it). A pending edit (whatever the approved intent shows, since the production source reports none while an edit
// or close is unprocessed) and a missing but attestable attestation do not otherwise need one, because reverting
// the edit or attesting clears them.
// A proposed revision awaits review, so it needs none.
// It is pure: the caller looks up the intent and fails the call when the lookup fails.
func effective(st *State, rec *RevisionRecord, in IntentState) (status Status, eligible, needsSuccessor bool) {
	// st.Disclosed is the smallest set an attestation may disclose, so if it fails coverage every one does.
	var cv *CoverageError
	unattestable := rec.Status.usable() && !attestationCovers(st, rec) &&
		errors.As(checkDisclosure(st, rec.Bundle, st.Disclosed), &cv)
	status = rec.Status
	if status == StatusActive && in.Approved != rec.Bundle.IntentRevision {
		status = StatusStale
	}
	moved := in.Approved != rec.Bundle.IntentRevision
	current := !in.Pending && !moved
	if in.Pending {
		// The displayed status may read stale only because the source reports no approved intent during an edit;
		// reverting the edit makes the head eligible, so only the stored status counts.
		needsSuccessor = unattestable || rec.Status == StatusRejected || rec.Status == StatusStale || rec.Status == StatusSuperseded
	} else {
		needsSuccessor = unattestable || status == StatusRejected || status == StatusStale || status == StatusSuperseded ||
			(status.usable() && moved)
	}
	return status, status.usable() && current && attestationCovers(st, rec), needsSuccessor
}

func wrapUnavailable(err error) error { return fmt.Errorf("%w: %w", ErrIntentUnavailable, err) }

func wrapOp(op string, err error) error { return fmt.Errorf("holdout %s: %w", op, err) }

func sha256Hex(s string) string {
	sum := sha256.Sum256([]byte(s))
	return hex.EncodeToString(sum[:])
}
