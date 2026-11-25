// Copyright 2026 The Lightsout Authors
// SPDX-License-Identifier: Apache-2.0

package intake

import (
	"context"
	"errors"
	"fmt"
	"slices"

	"github.com/elliott-davis/lightsout/internal/forge"
	"github.com/elliott-davis/lightsout/internal/holdout"
)

// Current implements [holdout.IntentSource] (INT-4, INT-9): the scenario intent of an issue's suite, read from the
// forge and the issue row, never from the caller.
//
// An issue that is gone, a pull request, and a row that is not for the issue as it lives now (a transfer) have no
// intent. The approved revision is reported only while the issue is in planning: an edit, a close or a new
// proposal takes the approval away. A scenario proposal that is open, and a feature that was approved once and is not
// planning now, are pending, which blocks the use of an earlier approval.
func (s *Service) Current(ctx context.Context, suite holdout.SuiteID) (holdout.IntentState, error) {
	issue, err := s.d.Forge.GetIssue(ctx, suite.Repo, suite.Issue)
	if errors.Is(err, forge.ErrNotFound) {
		return holdout.IntentState{}, nil
	}
	if err != nil {
		return holdout.IntentState{}, fmt.Errorf("get issue: %w", err)
	}
	if issue.IsPullRequest || issue.Repo != suite.Repo || issue.Number != suite.Issue {
		return holdout.IntentState{}, nil
	}
	cur, found, err := s.readStored(ctx, issue.NodeID)
	if err != nil {
		return holdout.IntentState{}, fmt.Errorf("read issue row: %w", err)
	}
	if !found || cur.st.Ident != identOf(issue) || cur.st.Scenarios == nil {
		return holdout.IntentState{}, nil
	}
	if cl := cur.st.Classification; cl != nil && cl.Type != TypeFeature {
		// A fix or a task has no scenario intent, and no holdout suite waits on it (INT-17). An issue that is being
		// refined has no classification, and an earlier approval of its scenarios still holds the suite pending.
		return holdout.IntentState{}, nil
	}
	if !liveMatches(issue, &cur.st) {
		// An edit or a close the factory has not processed yet takes the approval away (INT-9, SEC-10).
		return holdout.IntentState{Pending: true}, nil
	}
	sc := cur.st.Scenarios
	out := holdout.IntentState{
		Pending: cur.st.State == stateScenariosProposed || (sc.EverApproved && cur.st.State != statePlanning),
	}
	if cur.st.State == statePlanning && sc.Approved != nil {
		out.Approved = sc.Approved.Revision
		out.ScenarioIDs = slices.Clone(sc.Approved.IDs)
	}
	return out, nil
}

// liveMatches reports whether the issue as the forge shows it now is the one the row was derived from: open, with a
// content version, and with the title and body the row digested. A live issue that differs has an edit or a close that
// was not processed, and nothing may rely on the row until it is (INT-9, SEC-10).
func liveMatches(issue forge.Issue, st *issueState) bool {
	return issue.State == forge.IssueOpen && issue.ContentVersion != "" && titleBodyDigest(issue) == st.TitleBodyDigest
}
