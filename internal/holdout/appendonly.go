// Copyright 2026 The Lightsout Authors
// SPDX-License-Identifier: Apache-2.0

package holdout

import (
	"fmt"
	"maps"
	"reflect"
	"slices"
)

// CheckAppendOnly reports whether replacing before with after only appends to what a suite recorded (NFR-4, INT-9).
// Every backend runs it before it commits, so the rules hold whatever code produced the new state. A violation wraps
// [ErrConflict] and names only the kind of record, never a value.
//
// Free to change: the suite's Head and LastReject. The suite's IssueNode is write-once: it may go from empty to a
// value, and never changes or clears after that (NFR-4, AGT-6). A revision's Status moves only along proposed -> active (with an
// approving review) or rejected (with a rejecting review), active -> stale, frozen-after-failure or superseded, and
// stale or frozen-after-failure -> superseded; rejected and superseded are terminal. Fixed once set: a revision's Revision,
// Bundle, Files, Author and ProposedAt, its Review, a run's Record, and each attempt's Number, Assignment and
// ExpiresAt. Grow-only: revisions, runs, attempts, the suite's Disclosed set. An attestation may be replaced but
// never cleared. A record is born in its initial state: a new revision is proposed with no Review and no
// Attestation, and a new attempt is unopened, not abandoned and has no outcome, release, Session or ReportBy, so a record
// cannot skip the transitions above by being created already advanced. An attempt may go from unopened to opened (and then keeps its Session and ReportBy), from not
// abandoned to abandoned, from no outcome to an outcome that is then fixed, and from not released to released (a
// release is fixed once set, never comes with an outcome or an abandonment in the same write, and is born only
// after the attempt). An outcome that appears in a write is a pass only on the run's last attempt in the new state
// (a fenced attempt may still report a failure) and only when it names no failed scenario.
func CheckAppendOnly(before, after *State) error {
	if before.IssueNode != "" && after.IssueNode != before.IssueNode {
		return appendOnlyf("issue node")
	}
	for id, old := range before.Revisions {
		cur, ok := after.Revisions[id]
		if !ok || cur == nil {
			return appendOnlyf("revision removed")
		}
		if err := checkRevisionAppendOnly(old, cur); err != nil {
			return err
		}
	}
	for id := range before.Disclosed {
		if !after.Disclosed[id] {
			return appendOnlyf("disclosed case removed")
		}
	}
	for id, old := range before.Runs {
		cur, ok := after.Runs[id]
		if !ok || cur == nil {
			return appendOnlyf("run removed")
		}
		if err := checkRunAppendOnly(old, cur); err != nil {
			return err
		}
	}
	return checkNewRecords(before, after)
}

// checkNewRecords requires every record born in after to start in its initial state, so it cannot skip the
// transitions checked for existing records.
func checkNewRecords(before, after *State) error {
	for id, cur := range after.Revisions {
		if _, ok := before.Revisions[id]; ok {
			continue
		}
		if cur == nil || cur.Status != StatusProposed || cur.Review != nil || cur.Attestation != nil {
			return appendOnlyf("new revision not proposed")
		}
	}
	for id, cur := range after.Runs {
		if cur == nil {
			continue
		}
		first := 0
		if old, ok := before.Runs[id]; ok {
			first = len(old.Attempts)
		}
		for i := first; i < len(cur.Attempts); i++ {
			if a := &cur.Attempts[i]; a.Opened || a.Abandoned || a.Outcome != nil || a.Session != "" || !a.ReportBy.IsZero() ||
				a.Released != "" || !a.ReleasedAt.IsZero() {
				return appendOnlyf("new attempt not fresh")
			}
		}
	}
	return nil
}

func appendOnlyf(kind string) error { return fmt.Errorf("%w: append-only: %s", ErrConflict, kind) }

func checkRevisionAppendOnly(old, cur *RevisionRecord) error {
	switch {
	case old.Revision != cur.Revision:
		return appendOnlyf("revision identity changed")
	case !reflect.DeepEqual(old.Bundle.normalized(), cur.Bundle.normalized()):
		return appendOnlyf("revision bundle changed")
	case !slices.Equal(old.Files, cur.Files):
		return appendOnlyf("revision file list changed")
	case old.Author != cur.Author:
		return appendOnlyf("revision author changed")
	case !old.ProposedAt.Equal(cur.ProposedAt):
		return appendOnlyf("revision proposal time changed")
	}
	if old.Status != cur.Status && !legalTransition(old.Status, cur) {
		return appendOnlyf("revision status transition")
	}
	if old.Review != nil && (cur.Review == nil || !sameReview(old.Review, cur.Review)) {
		return appendOnlyf("review changed or cleared")
	}
	if old.Attestation != nil && cur.Attestation == nil {
		return appendOnlyf("attestation cleared")
	}
	return nil
}

func sameReview(a, b *ReviewRecord) bool {
	return a.Reviewer == b.Reviewer && a.Verdict == b.Verdict && a.IntentRevision == b.IntentRevision &&
		slices.Equal(a.Mismatched, b.Mismatched) && a.Reason == b.Reason && a.At.Equal(b.At)
}

func checkRunAppendOnly(old, cur *RunState) error {
	if old.Record != cur.Record {
		return appendOnlyf("run record changed")
	}
	if len(cur.Attempts) < len(old.Attempts) {
		return appendOnlyf("attempt removed")
	}
	for i := range old.Attempts {
		o, c := &old.Attempts[i], &cur.Attempts[i]
		switch {
		case o.Number != c.Number || o.Assignment != c.Assignment || !o.ExpiresAt.Equal(c.ExpiresAt):
			return appendOnlyf("attempt identity changed")
		case o.Opened && !c.Opened:
			return appendOnlyf("attempt reopened")
		case !o.Opened && c.Opened && c.Released != "":
			return appendOnlyf("attempt opened and released in one write")
		case o.Opened && (o.Session != c.Session || !o.ReportBy.Equal(c.ReportBy)):
			return appendOnlyf("attempt redemption changed")
		case o.Abandoned && !c.Abandoned:
			return appendOnlyf("attempt abandonment cleared")
		case o.Released != "" && (c.Released != o.Released || !c.ReleasedAt.Equal(o.ReleasedAt)):
			return appendOnlyf("attempt release changed or cleared")
		case o.Released == "" && c.Released != "" && (c.Abandoned && !o.Abandoned || c.Outcome != nil && o.Outcome == nil):
			return appendOnlyf("attempt released and settled in one write")
		case o.Outcome == nil && c.Outcome != nil && c.Outcome.Passed && i != len(cur.Attempts)-1:
			return appendOnlyf("pass on a fenced attempt")
		case o.Outcome == nil && c.Outcome != nil && c.Outcome.Passed && len(c.Outcome.FailedScenarios) > 0:
			return appendOnlyf("pass names a failed scenario")
		case o.Outcome != nil && (c.Outcome == nil || o.Outcome.Passed != c.Outcome.Passed ||
			!slices.Equal(o.Outcome.FailedScenarios, c.Outcome.FailedScenarios) ||
			!maps.Equal(o.Outcome.Symptoms, c.Outcome.Symptoms)):
			return appendOnlyf("attempt outcome changed or cleared")
		}
	}
	return nil
}

// legalTransition reports whether a revision may move from the old status to cur.Status (INT-6, INT-9). Leaving
// proposed needs the review that justifies it, so a bare status write cannot activate a revision.
func legalTransition(from Status, cur *RevisionRecord) bool {
	switch from {
	case StatusProposed:
		switch cur.Status {
		case StatusActive:
			return cur.Review != nil && cur.Review.Verdict == VerdictApprove
		case StatusRejected:
			return cur.Review != nil && cur.Review.Verdict == VerdictReject
		case StatusProposed, StatusStale, StatusFrozen, StatusSuperseded:
			return false
		}
	case StatusActive:
		return cur.Status == StatusStale || cur.Status == StatusFrozen || cur.Status == StatusSuperseded
	case StatusStale, StatusFrozen:
		return cur.Status == StatusSuperseded
	case StatusRejected, StatusSuperseded:
		return false // terminal
	}
	return false
}
