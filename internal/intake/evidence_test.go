// Copyright 2026 The Lightsout Authors
// SPDX-License-Identifier: Apache-2.0

package intake_test

import (
	"context"
	"sync"
	"testing"

	"github.com/elliott-davis/lightsout/internal/forge"
	"github.com/elliott-davis/lightsout/internal/forge/fake"
	"github.com/elliott-davis/lightsout/internal/intake"
)

// A forge that gives no content version is no evidence that nothing was edited and restored: nothing is granted.
func TestIntake_NoContentVersionGrantsNothing(t *testing.T) { // SEC-10, INT-1
	t.Parallel()
	r := newRig(t)
	i := r.open(r.alice, "Add a widget", "please")
	if err := r.fg.SetIssueContentVersion(t.Context(), i.Repo, i.Number, ""); err != nil {
		t.Fatal(err)
	}
	r.deliver(i)
	rev := r.propose(i)
	if got := r.issue(i); got.ContentVersion != "" || got.Edit != forge.EditOriginal {
		t.Fatalf("issue = %+v, want an unedited issue with no content version", got)
	}
	denials := len(r.denialReasons())
	r.say(i, r.alice, confirmText(rev))
	r.wantDenied("confirm with no content version", denials, "stale")
	if got := r.stateOf(i); got != "proposed" {
		t.Errorf("state = %s, want proposed", got)
	}
}

func TestIntake_NoCommentContentVersionGrantsNothing(t *testing.T) { // SEC-10, INT-1
	t.Parallel()
	r := newRig(t)
	i := r.opened(r.alice, "Add a widget", "please")
	c := r.say(i, r.alice, "some detail")
	if err := r.fg.SetCommentContentVersion(t.Context(), c.Repo, c.ID, ""); err != nil {
		t.Fatal(err)
	}
	r.deliver(i)
	rev := r.propose(i)
	denials := len(r.denialReasons())
	r.say(i, r.alice, confirmText(rev))
	r.wantDenied("confirm with a counted comment with no content version", denials, "stale")
}

// A reply that is edited and restored before the next re-read changed all the same (INT-1).
func TestIntake_RevertedReplyEditWithdrawsTheProposal(t *testing.T) { // INT-1, SEC-10
	t.Parallel()
	r := newRig(t)
	i := r.opened(r.alice, "Add a widget", "please")
	c := r.say(i, r.alice, "some detail")
	// Edited once before the proposal, so its edit state is the same after the edit and the revert below.
	if err := r.fg.EditComment(t.Context(), c.Repo, c.ID, "more detail"); err != nil {
		t.Fatal(err)
	}
	r.deliver(i)
	rev := r.propose(i)
	if r.stateOf(i) != "proposed" {
		t.Fatalf("state = %s", r.stateOf(i))
	}
	for _, body := range []string{"something else", "more detail"} {
		if err := r.fg.EditComment(t.Context(), c.Repo, c.ID, body); err != nil {
			t.Fatal(err)
		}
	}
	denials := len(r.denialReasons())
	r.say(i, r.alice, confirmText(rev)) // no re-read between the edits and the command
	r.wantDenied("confirm after the reply was edited and restored", denials, "stale")
	if got := r.stateOf(i); got != "refining" {
		t.Errorf("state = %s, want refining (the proposal is withdrawn)", got)
	}
}

// The proposal comment is visible but its receipt is not yet marked done: the command stands (INT-1).
func TestIntake_ConfirmWhileTheProposalReceiptIsPending(t *testing.T) { // INT-3, NFR-5
	t.Parallel()
	t.Run("the factory's own comment", func(t *testing.T) {
		t.Parallel()
		cf := &countingForge{ambiguous: 1}
		r := newRig(t, withCounting(cf))
		i := r.opened(r.alice, "Add a widget", "please")
		rev := r.propose(i)
		if _, st := r.mustRow(i); len(st.Receipts) == 0 || st.Receipts[len(st.Receipts)-1].Done {
			t.Fatalf("receipts = %+v, want the proposal's not done", st.Receipts)
		}
		r.say(i, r.alice, confirmText(rev))
		if r.grants() != 1 || !confirmedState(r.stateOf(i)) {
			t.Errorf("grants %d, state %s, want the confirmation granted", r.grants(), r.stateOf(i))
		}
	})
	t.Run("someone else's comment with the same body", func(t *testing.T) {
		t.Parallel()
		cf := &countingForge{failing: 1}
		r := newRig(t, withCounting(cf))
		i := r.opened(r.alice, "Add a widget", "please")
		rev := r.propose(i)
		_, st := r.mustRow(i)
		rc := st.Receipts[len(st.Receipts)-1]
		if rc.Done || len(r.factoryComments(i)) != 0 {
			t.Fatalf("receipt done %v, %d factory comments: want the post not accepted", rc.Done, len(r.factoryComments(i)))
		}
		if _, err := r.fg.AddComment(t.Context(), i.Repo, i.Number, r.bob, rc.Body); err != nil {
			t.Fatal(err)
		}
		denials := len(r.denialReasons())
		r.say(i, r.alice, confirmText(rev))
		r.wantDenied("confirm with a forged proposal comment", denials, "stale")
	})
}

// A writer deletes the factory's proposal and posts a copy of it (SEC-11).
func TestIntake_ForgedProposalCopyIsNotTheProposal(t *testing.T) { // SEC-11, INT-1
	t.Parallel()
	r := newRig(t)
	i := r.opened(r.alice, "Add a widget", "please")
	rev := r.propose(i)
	var body string
	for _, c := range r.factoryComments(i) {
		if err := r.fg.DeleteComment(t.Context(), c.Repo, c.ID); err != nil {
			t.Fatal(err)
		}
		body = c.Body
	}
	if _, err := r.fg.AddComment(t.Context(), i.Repo, i.Number, r.bob, body); err != nil {
		t.Fatal(err)
	}
	denials := len(r.denialReasons())
	r.say(i, r.alice, confirmText(rev))
	r.wantDenied("confirm against a copy of the proposal", denials, "stale")
	if got := r.stateOf(i); got != "refining" {
		t.Errorf("state = %s, want refining", got)
	}
}

// foreignForge answers GetIssue for the issues of one repository with an issue of another.
type foreignForge struct {
	intake.Forge
	mu    sync.Mutex
	other forge.RepoID
	on    bool
}

func (f *foreignForge) GetIssue(ctx context.Context, repo forge.RepoID, number int) (forge.Issue, error) {
	is, err := f.Forge.GetIssue(ctx, repo, number)
	f.mu.Lock()
	defer f.mu.Unlock()
	if err == nil && f.on {
		is.Repo = f.other
	}
	return is, err
}

func (f *foreignForge) set(on bool) {
	f.mu.Lock()
	f.on = on
	f.mu.Unlock()
}

// An issue the forge returns for another place than asked for is never acted on (SEC-1, INT-1).
func TestIntake_RereadIgnoresAnIssueFromAnotherRepo(t *testing.T) { // SEC-1, INT-1
	t.Parallel()
	ff := &foreignForge{}
	r := newRig(t, func(o *rigOpts) {
		o.wrapForge = func(f *fake.Forge) intake.Forge { ff.Forge = f; return ff }
	})
	ff.other = r.repo2
	i := r.open(r.alice, "Add a widget", "please")
	ff.set(true)
	r.deliver(i)
	if _, _, ok := r.rowOf(i.NodeID); ok {
		t.Error("a row was written")
	}
	if got := r.issue(i); len(got.Labels) != 0 || len(r.factoryComments(i)) != 0 {
		t.Errorf("labels %v, %d factory comments: want none", got.Labels, len(r.factoryComments(i)))
	}
	ff.set(false)
	r.deliver(i)
	if r.stateOf(i) != "refining" {
		t.Errorf("state = %s once the forge answers correctly", r.stateOf(i))
	}
}
