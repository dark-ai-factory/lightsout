// Copyright 2026 The Lightsout Authors
// SPDX-License-Identifier: Apache-2.0

package holdout

import (
	"context"
	"maps"
	"slices"
	"time"

	"github.com/elliott-davis/lightsout/internal/audit"
	"github.com/elliott-davis/lightsout/internal/store"
)

// Verifier turns a credential into the workload it authenticates (WI-30 supplies the implementation). Any error
// means the credential is not verified. Service access is separate from internal/authz, which serves human
// decisions.
type Verifier interface {
	Verify(ctx context.Context, cred Credential) (Workload, error)
}

// IntentState is the current approval state of a suite's public scenario intent.
type IntentState struct {
	// Approved is the ideator-approved intent revision, or "" if none is approved.
	Approved string
	// Pending is true while an edit to the intent awaits approval. A pending edit blocks use of the previous
	// approval.
	Pending bool
	// ScenarioIDs are the public scenario IDs of the approved revision.
	ScenarioIDs []string
}

// IntentSource reports the intent state of a suite from the system of record (WI-19, WI-20). The store never takes
// the intent from a caller.
type IntentSource interface {
	Current(ctx context.Context, suite SuiteID) (IntentState, error)
}

// IssueNodes resolves a suite's issue to its forge node ID, the canonical ID of an issue audit subject (NFR-4, AGT-6).
// The store calls it only from Propose, which binds the node to the suite once; every other call reads the bound node.
type IssueNodes interface {
	// IssueNode returns the node ID of the issue numbered suite.Issue in suite.Repo. An issue that is gone, is a pull
	// request, or now lives at another repo or number (a transfer) is ok=false with a nil error; any other failure is an
	// error. A closed issue resolves.
	IssueNode(ctx context.Context, suite SuiteID) (node string, ok bool, err error)
}

// RevisionLimits reports how many revisions a suite may hold (PIP-15, INT-9).
//
// Limit returns [BaseRevisionLimit] plus the owner's raises, never more than [MaxRevisions]. It is read without a
// lock, in a transaction of its own. A stale value is never higher than the current one, because raises only
// increase it, so a stale read can only refuse a revision, never admit one too many.
type RevisionLimits interface {
	Limit(ctx context.Context, suite SuiteID) (int, error)
}

// Auditor appends to the audit log. *audit.Log implements it.
type Auditor interface {
	Append(ctx context.Context, r audit.Record) (audit.Entry, error)
}

// ReadTx is what a backend exposes inside a [Backend.View] or [Backend.Update] call besides the suite state. The
// indexes are global (across suites). A lookup is a check made in the function, not a reservation: another suite's
// commit can take the same run ID or assignment before this function's changes commit, which the backend refuses at
// commit time with [ErrConflict] (see [Backend]). A lookup of text no record could hold (invalid UTF-8 or NUL) is
// not-found. A durable backend that fails to read answers "taken" and fails the whole call.
type ReadTx interface {
	// RunSuite returns the suite that owns a run ID anywhere in the store.
	RunSuite(runID string) (SuiteID, bool)
	// AssignmentBound reports whether an assignment is bound to an attempt anywhere in the store. An assignment is
	// bound to exactly one attempt, ever.
	AssignmentBound(assignment string) bool
	// Files returns the immutable file blobs stored for a revision of this suite. The caller must not modify them.
	Files(rev Revision) ([]File, bool)
}

// WriteTx adds blob writes to [ReadTx].
type WriteTx interface {
	ReadTx
	// PutFiles stores a revision's file blobs. Blobs are written once: a second write for the same revision is
	// [ErrConflict]. Anything [CheckStorableFiles] refuses (more than [MaxFiles] files, a file over [MaxFileBytes],
	// more than [MaxBundleBytes] in all, a path over [MaxPathBytes], a kind that is not [KindTest], [KindFixture] or
	// [KindAssertion], or text a backend cannot store) is [ErrInvalid], refused before any write so the transaction
	// can still commit. The blobs commit or roll back with the state.
	PutFiles(rev Revision, files []File) error
}

// HaltState answers whether the installation is halted. *halt.Gate is one (SEC-6).
type HaltState interface {
	// HaltedShared reads the halt state through r and keeps it share-locked until r's transaction ends.
	// An error from reading through r must be returned wrapped with %w, never replaced or formatted with %v: a
	// backend whose shared reader fails (pgstore's sticky transaction error) has to tell a failed halt read apart
	// from other failures, and pgstore returns a runner call's ErrHalted (RecordOutcome, Open, OpenPinned) only when the error wraps the reader's.
	// pgstore reports a wrapper that adds ErrAudit (and not ErrHalted) to a plain read error as the read error.
	HaltedShared(ctx context.Context, r store.SharedReader) (bool, error)
	// HaltedNow reads the halt state in a transaction of its own.
	HaltedNow(ctx context.Context) (bool, error)
}

// RowsTx is a [WriteTx] that can read control-plane rows in the write's own transaction. A GetForShare through Rows
// holds its lock until the write commits or rolls back, so a halt transition (FOR UPDATE) waits for the write. A
// backend may serve only the halt row (SEC-6).
type RowsTx interface {
	WriteTx
	// Rows returns the reader. It is valid only until the write ends.
	Rows() store.SharedReader
}

// Backend stores suites. The memory implementation (package memholdout) is for tests and development only; a
// durable one must pass the conformance suite in package backendtest.
//
// Contract:
//   - [Backend.Update] is atomic and serialized per suite: if fn returns an error nothing it changed (state or
//     blobs) is stored.
//   - Run IDs and assignments are globally unique, enforced at commit: a run ID belongs to the first suite that
//     stored it, and each assignment is bound to exactly one attempt. A commit that would break either returns
//     [ErrConflict] and stores nothing. Callers still check through [ReadTx] first so the refusal is the common
//     path and not a commit failure.
//   - A [WriteTx] that also implements [Auditor] appends audit records in the same transaction as the state, so a
//     commit failure leaves no success entry. The store buffers its success entries and flushes them through it
//     after fn's own I/O is done. The backend may stage the records and append them just before commit, after its
//     own checks, so the audit chain's lock covers only the commit; Append then returns the zero Entry. A staging
//     Append still validates the record and fails the write on an invalid one, so a nil error means the record commits
//     with the state or the whole write fails. Callers must not use the Entry's Seq or Hash. The flush is the last step
//     of the function: no I/O (backend, intent source, limits, halt, verifier) and no state change after it. A backend
//     whose WriteTx does not must serialize every writer, because the entries then go to the configured auditor
//     before the commit.
//   - Records are append-only per [CheckAppendOnly] ([ErrConflict]), and state a backend cannot store faithfully is
//     [ErrInvalid] per [CheckStorable] ([CheckStorableFiles] for blobs).
//   - [ReadTx] lookups for text no record could hold return not-found.
//   - A durable backend fails the whole call when a read inside fn fails, and its index lookups then report
//     "taken" (fail closed).
//   - fn may call the audit log and the intent source but must not call back into the backend.
type Backend interface {
	// View calls fn with the suite's state, or an empty state if the suite has none. fn must not modify or retain it.
	View(ctx context.Context, suite SuiteID, fn func(*State, ReadTx) error) error
	// Update calls fn with a mutable copy of the suite's state and stores it if fn returns nil.
	Update(ctx context.Context, suite SuiteID, fn func(*State, WriteTx) error) error
	// SuiteOfRun returns the suite that owns a run ID. A missing run is ok=false with a nil error, at the same cost
	// as a present one; any other failure is an error.
	SuiteOfRun(ctx context.Context, runID string) (suite SuiteID, ok bool, err error)
}

// DurableBackend marks a [Backend] that keeps suites, reviews, redemptions, outcomes and blobs across restarts.
// [New] refuses any other unless [Config.AllowNonDurable] is set. A DurableBackend's [WriteTx] implements [RowsTx], and a Rows read
// failure is a read failure like any other (sticky, fail closed).
type DurableBackend interface {
	Backend
	// Durable is a marker; it does nothing.
	Durable()
}

// Author identifies who proposed a revision. It comes from the verified workload.
type Author struct{ Principal, Session string }

// ReviewRecord is the scenario reviewer's decision on a revision.
type ReviewRecord struct {
	Reviewer       Author
	Verdict        Verdict
	IntentRevision string
	Mismatched     []string
	Reason         string // reviewer's free-text evidence; never shown to coders (P4)
	At             time.Time
}

// Attestation records that a reviewer confirmed retained private coverage (INT-7).
type Attestation struct {
	Reviewer  Author
	Disclosed map[string]bool // every case disclosed so far, a superset of earlier attestations
	At        time.Time
}

// RevisionRecord is everything stored for one revision.
type RevisionRecord struct {
	Revision    Revision
	Bundle      Bundle     // without file bytes: see Files and [ReadTx.Files]
	Files       []FileMeta // sorted by path
	Status      Status
	Author      Author
	ProposedAt  time.Time
	Review      *ReviewRecord
	Attestation *Attestation
}

// AttemptState is one attempt of a run.
type AttemptState struct {
	Number     int
	Assignment string
	Session    string // the runner session that opened the attempt
	ExpiresAt  time.Time
	Opened     bool
	// ReportBy is the report deadline of an opened attempt: OpenedAt + MaxRunDuration. Until then the attempt may
	// record a failure even if a replacement fenced it. After it the attempt is abandoned.
	ReportBy time.Time
	// Abandoned is set the first time a call observes an opened attempt past ReportBy with no outcome.
	Abandoned bool
	Outcome   *Outcome
	// Released is why the attempt ended early without an outcome, or "" if it did not (PIP-15, P6). It is set once,
	// together with ReleasedAt, and is exclusive with Abandoned and Outcome. Only a pins release is set on an
	// unopened attempt.
	Released ReleaseCause
	// ReleasedAt is the store clock when Released was set.
	ReleasedAt time.Time
}

// RunState is a run and its attempts, oldest first. The last attempt is the only current one.
type RunState struct {
	Record   RunRecord
	Attempts []AttemptState
}

// State is the whole state of one suite.
type State struct {
	Head      Revision
	Revisions map[Revision]*RevisionRecord
	Runs      map[string]*RunState
	// Disclosed is the append-only set of private case IDs published as public regression tests (INT-7). It
	// carries forward to every successor revision.
	Disclosed map[string]bool
	// LastReject holds the public scenario IDs of the latest rejection, cleared on approval, for the hand-off gate.
	LastReject []string
	// IssueNode is the suite's issue node ID. The first Propose that stores a revision binds it; it is write-once and
	// empty only for a suite that was never proposed (or was stored before WI-21h). It is outside [SuiteID] and every
	// revision digest (NFR-4, AGT-6).
	IssueNode string
}

// Clone returns a deep copy of s.
func (s State) Clone() State {
	c := State{Head: s.Head, IssueNode: s.IssueNode, Disclosed: maps.Clone(s.Disclosed), LastReject: slices.Clone(s.LastReject)}
	if s.Revisions != nil {
		c.Revisions = make(map[Revision]*RevisionRecord, len(s.Revisions))
		for k, r := range s.Revisions {
			rc := *r
			rc.Bundle = r.Bundle.normalized()
			rc.Files = slices.Clone(r.Files)
			if r.Review != nil {
				v := *r.Review
				v.Mismatched = slices.Clone(v.Mismatched)
				rc.Review = &v
			}
			if r.Attestation != nil {
				v := *r.Attestation
				v.Disclosed = maps.Clone(v.Disclosed)
				rc.Attestation = &v
			}
			c.Revisions[k] = &rc
		}
	}
	if s.Runs != nil {
		c.Runs = make(map[string]*RunState, len(s.Runs))
		for k, r := range s.Runs {
			rc := RunState{Record: r.Record, Attempts: make([]AttemptState, len(r.Attempts))}
			copy(rc.Attempts, r.Attempts)
			for i := range rc.Attempts {
				if a := &rc.Attempts[i]; a.Outcome != nil {
					o := *a.Outcome
					o.FailedScenarios = slices.Clone(o.FailedScenarios)
					o.Symptoms = maps.Clone(o.Symptoms)
					a.Outcome = &o
				}
			}
			c.Runs[k] = &rc
		}
	}
	return c
}

// initState makes the maps non-nil.
func initState(s *State) {
	if s.Revisions == nil {
		s.Revisions = map[Revision]*RevisionRecord{}
	}
	if s.Runs == nil {
		s.Runs = map[string]*RunState{}
	}
	if s.Disclosed == nil {
		s.Disclosed = map[string]bool{}
	}
}
