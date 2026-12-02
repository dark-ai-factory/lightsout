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
	issue, ok, err := s.liveIssue(ctx, suite)
	if err != nil {
		return holdout.IntentState{}, err
	}
	if !ok {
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

// liveIssue reads the issue a suite names from the forge. It is not ok when the issue is gone, is a pull request, or
// is not the issue as it lives now at that repo and number (a transfer).
func (s *Service) liveIssue(ctx context.Context, suite holdout.SuiteID) (forge.Issue, bool, error) {
	issue, err := s.d.Forge.GetIssue(ctx, suite.Repo, suite.Issue)
	if errors.Is(err, forge.ErrNotFound) {
		return forge.Issue{}, false, nil
	}
	if err != nil {
		return forge.Issue{}, false, fmt.Errorf("get issue: %w", err)
	}
	if issue.IsPullRequest || issue.Repo != suite.Repo || issue.Number != suite.Issue {
		return forge.Issue{}, false, nil
	}
	return issue, true, nil
}

// IssueNode implements [holdout.IssueNodes] (NFR-4, AGT-6): the forge node ID of the issue a suite names, which is
// the ID of every issue audit subject, so the holdout store and intake name one issue the same way. A closed issue
// resolves, because the node names the issue and not its state. A number that was transferred, a pull request and a
// missing issue do not resolve (ok is false).
func (s *Service) IssueNode(ctx context.Context, suite holdout.SuiteID) (string, bool, error) {
	issue, ok, err := s.liveIssue(ctx, suite)
	if err != nil || !ok {
		return "", false, err
	}
	return issue.NodeID, true, nil
}

// liveMatches reports whether the issue as the forge shows it now is the one the row was derived from: open, with a
// content version, and with the title and body the row digested. A live issue that differs has an edit or a close that
// was not processed, and nothing may rely on the row until it is (INT-9, SEC-10).
func liveMatches(issue forge.Issue, st *issueState) bool {
	return issue.State == forge.IssueOpen && issue.ContentVersion != "" && titleBodyDigest(issue) == st.TitleBodyDigest
}
