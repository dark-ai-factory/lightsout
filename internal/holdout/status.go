// Copyright 2026 The Lightsout Authors
// SPDX-License-Identifier: Apache-2.0

package holdout

import (
	"context"
	"slices"
)

// SuiteStatus is the hand-off view of a suite (INT-9). It holds no private bundle data, but its revisions are
// factory-internal identifiers.
type SuiteStatus struct {
	// Head is the suite's head revision, or "" if the suite has none. It is the content address of the private
	// bundle, which is factory-internal: no caller may publish it to the forge, an issue, a coder or a prompt
	// (SEC-11). Use HeadNumber for anything public.
	Head Revision
	// HeadNumber is the head's 1-based depth in its Parent chain, 0 with no head. It is a position, so it is public
	// and no oracle for the private bytes (SEC-11, INT-9). It is stable for a revision: Propose requires
	// Parent == Head and refuses a proposed parent, and the head moves back only on Reject, so a rejected revision is
	// a leaf, the other revisions form one chain, and no two revisions that can be granted a run share a depth.
	// A rejected proposal is not counted, and the next proposal reuses its number, which is harmless because a
	// rejected revision never runs.
	HeadNumber int
	// Parent is the head's parent revision, or "" if the head has none. Like Head it is a content address and
	// factory-internal (SEC-11).
	Parent Revision
	// Status is the head's effective state: an active revision whose intent was superseded is reported stale.
	Status Status
	// Eligible is true when the head may be used for a run now: it is usable, the current approved intent, with
	// no pending edit, equals the bundle's, and any attestation the suite's disclosures require is present.
	Eligible bool
	// Blocking lists the approved public scenario IDs of the latest rejection while the head is not eligible. It is
	// empty once the head is eligible, because a rejected proposal no longer blocks anything then.
	Blocking []string
	// NeedsSuccessor is true when the head cannot become eligible without a new revision: there is no head, or it
	// is rejected, superseded or stale, or it is usable, no edit is pending and the current approved intent differs
	// from the bundle's, or it is usable and unattestable whatever the intent state (its scenarios bind only
	// cases already disclosed), which holds during a pending edit too.
	// Otherwise it is false while an edit is pending (the production source reports an empty approved intent
	// then), and when only an attestable attestation is missing, because those clear without a new revision.
	NeedsSuccessor bool
	// Limit is the suite's revision limit: [BaseRevisionLimit] plus the owner's raises. It is read after the
	// snapshot of the suite, so AtLimit may lag a raise but never reports a limit older than the revisions it
	// was compared with. Below the base it is read from nowhere and is the base.
	Limit int
	// AtLimit is true when the suite holds Limit revisions, so Propose refuses every revision, a Correction
	// included, until the owner raises the limit (PIP-15, INT-9).
	AtLimit bool
}

// Stuck reports whether no revision can be added, none is awaiting review and the head needs a successor, so only
// an owner raise moves the suite (PIP-15, P6). A head that is ineligible for a transient reason (an intent edit is
// pending, an attestation is missing) is not stuck: it needs no new revision.
func (s SuiteStatus) Stuck() bool { return s.AtLimit && s.NeedsSuccessor && s.Status != StatusProposed }

// Status reports the hand-off state of a suite to the acceptance scheduler, QE and the scenario reviewer (INT-9).
// It returns public data only. Everyone else is denied before any backend read. When the suite has a head and the
// intent source fails, Status returns an error wrapping [ErrIntentUnavailable] and writes no ok entry.
func (s *Store) Status(ctx context.Context, cred Credential, suite SuiteID) (SuiteStatus, error) { // INT-9
	const op = "status"
	w, err := s.authorize(ctx, cred, op, &suite, RoleAcceptanceScheduler, RoleQE, RoleScenarioReviewer)
	if err != nil {
		return SuiteStatus{}, err
	}
	if cerr := s.checkSuite(ctx, w, op, suite); cerr != nil {
		return SuiteStatus{}, cerr
	}
	var out SuiteStatus
	rf := suiteRef(suite)
	err = s.cfg.Backend.View(ctx, suite, func(st *State, _ ReadTx) error {
		rf = rf.at(st)
		limit, lerr := s.revisionLimit(ctx, suite, len(st.Revisions))
		if lerr != nil {
			return lerr
		}
		// The lookup precedes the ok entry, so a failed lookup leaves only the refusal. An empty suite has no intent.
		rec := st.Revisions[st.Head]
		headNumber := 0
		if st.Head != "" {
			// Depth in the Parent chain, not len(st.Revisions): a rejected proposal stays in the map and the head
			// returns to its parent, so a count would give the same revision a new number. A missing parent record
			// or a walk past MaxRevisions means a corrupt backend: fail closed (as proposeChecks does), before any
			// intent lookup or ok entry.
			for rev := st.Head; rev != ""; {
				step := st.Revisions[rev]
				headNumber++
				if step == nil || headNumber > MaxRevisions {
					return ErrConflict
				}
				rev = step.Bundle.Parent
			}
		}
		var in IntentState
		if rec != nil {
			if ierr := checkBound(suite, rec); ierr != nil {
				return ierr
			}
			var ierr error
			if in, ierr = s.currentIntent(ctx, suite); ierr != nil {
				return ierr
			}
		}
		if ierr := s.commitAudit(ctx, w, op, rf, nil); ierr != nil {
			return ierr
		}
		out = SuiteStatus{
			Head: st.Head, Blocking: slices.Clone(st.LastReject), Limit: limit, AtLimit: len(st.Revisions) >= limit,
		}
		out.HeadNumber = headNumber
		if rec != nil {
			out.Parent = rec.Bundle.Parent
			out.Status, out.Eligible, out.NeedsSuccessor = effective(st, rec, in)
		} else {
			out.NeedsSuccessor = true
		}
		if out.Eligible {
			out.Blocking = nil // a usable head means hand-off is not blocked, whatever an earlier proposal's rejection said
		}
		return nil
	})
	if err != nil {
		s.refused(ctx, w, op, rf, err)
		return SuiteStatus{}, wrapOp(op, err)
	}
	return out, nil
}
