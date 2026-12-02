// Copyright 2026 The Lightsout Authors
// SPDX-License-Identifier: Apache-2.0

package holdout

import (
	"errors"
	"fmt"
	"strings"
)

// Errors. A denied caller only ever sees [ErrDenied]; the others go to callers already authorized for the call.
var (
	// ErrDenied is returned to every caller that is not allowed to make the call, whatever the reason. It carries
	// no detail: the reason code goes to the audit log only, and never depends on whether anything exists.
	ErrDenied = errors.New("holdout: access denied")
	// ErrInvalid wraps every malformed request or bundle.
	ErrInvalid = errors.New("holdout: invalid request")
	// ErrNotFound means an authorized caller named a revision that does not exist.
	ErrNotFound = errors.New("holdout: not found")
	// ErrConflict means a compare-and-swap failed: the parent is not the suite's head, or the revision or run exists.
	ErrConflict = errors.New("holdout: conflict")
	// ErrState means the revision is not in a state that allows the call.
	ErrState = errors.New("holdout: revision state does not allow this call")
	// ErrFrozen means the parent revision recorded an Acceptance failure, so only a correction may replace it
	// (INT-9, PIP-15).
	ErrFrozen = errors.New("holdout: revision is frozen after a failure; only a correction may replace it")
	// ErrBadCorrection means a correction does not replace the frozen head or does not cite a failed run recorded
	// for the same suite and revision.
	ErrBadCorrection = errors.New("holdout: invalid correction")
	// ErrNotIndependent means the reviewer shares a principal or session with the author.
	ErrNotIndependent = errors.New("holdout: reviewer is not independent of the author")
	// ErrIntentMismatch means the intent revision the reviewer named differs from the bundle's.
	ErrIntentMismatch = errors.New("holdout: intent revision does not match the bundle")
	// ErrStaleIntent means the approved intent is not the revision the bundle was written for.
	ErrStaleIntent = errors.New("holdout: bundle intent revision is not the current approved intent")
	// ErrIntentPending means an unapproved intent edit is pending, which blocks the previous approval.
	ErrIntentPending = errors.New("holdout: an unapproved intent edit is pending")
	// ErrIntentUnavailable means the intent source failed; the store fails closed.
	ErrIntentUnavailable = errors.New("holdout: intent source unavailable")
	// ErrIssueUnavailable means the suite's issue could not be resolved to its node ID (the forge failed, the issue is
	// gone, is a pull request, moved to another repo or number, or the node is not storable text), or the node the
	// forge now reports differs from the one bound to the suite (NFR-4, AGT-6). The resolve failures are refused
	// before any backend work; a node that differs from the bound one is refused inside the transaction and audited
	// under the bound node. Only [Store.Propose] returns it.
	ErrIssueUnavailable = errors.New("holdout: issue node unavailable")
	// ErrNotDurable means [Config.AllowNonDurable] is not set and the backend does not store state durably.
	ErrNotDurable = errors.New("holdout: backend is not durable")
	// ErrHalted means the installation is halted, or its halt state could not be read, so [Store.RecordOutcome]
	// recorded nothing, by this call or an earlier one, or [Store.Open] and [Store.OpenPinned] opened nothing, because
	// every other refusal is checked first. It does not
	// wrap [ErrDenied], but the refusal is recorded on the denial chain with reason "halted" (read as halted) or
	// "halt-unknown" (could not be read, fail closed) (SEC-6).
	ErrHalted = errors.New("holdout: installation halted")
	// ErrLimit means the suite already holds its current revision limit, so Propose stored nothing (INT-6, SEC-1).
	// The limit is [BaseRevisionLimit] plus the owner's raises (`/lightsout raise-suite-cap`, acceptance.Raiser),
	// at most [MaxRevisions]. A Correction of a frozen head is refused too. At [MaxRevisions] it is terminal for
	// the suite: the holdout tables are append-only and no reset exists. The caller must escalate it (block the
	// feature and page the owner, P6).
	ErrLimit = errors.New("holdout: the suite holds the most revisions it may")
	// ErrAudit means the audit append failed, so nothing was released or changed.
	ErrAudit = errors.New("holdout: audit append failed")
)

// ErrSuccessorPending means a proposed successor of the revision is the suite's head, so the revision takes no new grant (first or replacement attempt) until the successor is reviewed (PIP-15, INT-9). It wraps ErrState.
var ErrSuccessorPending = fmt.Errorf("%w: a proposed successor is the suite head", ErrState)

// ErrNotAttested means disclosed private cases exist for the suite and the revision has no attestation that
// covers all of them (INT-7).
var ErrNotAttested = errors.New("holdout: revision lacks an attestation covering the disclosed cases")

// ErrDisclosureRegression means an attestation omits a case an earlier attestation disclosed. Disclosures only grow.
var ErrDisclosureRegression = errors.New("holdout: attestation must include every earlier disclosure")

// MismatchError lists the approved public scenario IDs the bundle does not bind (INT-9), and how many bound
// scenarios are not approved. Bundle-only IDs are private information, so they are only counted.
type MismatchError struct {
	ScenarioIDs []string
	Extra       int
}

func (e *MismatchError) Error() string {
	return fmt.Sprintf("holdout: bundle does not match approved scenarios: unbound [%s], %d extra",
		strings.Join(e.ScenarioIDs, ", "), e.Extra)
}

// CoverageError lists public scenario IDs that keep no undisclosed private case.
type CoverageError struct{ ScenarioIDs []string }

func (e *CoverageError) Error() string {
	return "holdout: no undisclosed private case retained for: " + strings.Join(e.ScenarioIDs, ", ")
}

func invalidf(format string, args ...any) error {
	return fmt.Errorf("%w: %s", ErrInvalid, fmt.Sprintf(format, args...))
}
