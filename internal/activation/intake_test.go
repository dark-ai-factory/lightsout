// Copyright 2026 The Lightsout Authors
// SPDX-License-Identifier: Apache-2.0

package activation_test

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"slices"
	"strings"
	"testing"

	"github.com/elliott-davis/lightsout/internal/activation"
	"github.com/elliott-davis/lightsout/internal/audit"
	"github.com/elliott-davis/lightsout/internal/authz"
	"github.com/elliott-davis/lightsout/internal/forge"
	"github.com/elliott-davis/lightsout/internal/loop"
	"github.com/elliott-davis/lightsout/internal/store"
)

// A proposal that rewrites ownership cannot approve itself: the approver must own the path under the TRUSTED
// CODEOWNERS, whatever the proposal's CODEOWNERS says. CON-2, SEC-10.
func TestIntake_SuccessorCodeownersCannotAuthorizeItself_CON2(t *testing.T) {
	t.Parallel()
	forEachScenario(t,
		scenario{"higher precedence file", successorHigherPrecedence},
		scenario{"edited file", successorEdited},
	)
}

func successorHigherPrecedence(t *testing.T, mk storeMaker) {
	t.Helper()
	r := newRig(t, mk)
	r.bootstrap()
	tree := r.edit(map[string]*string{".github/CODEOWNERS": s("* @dave\n")})
	pr, _ := r.pr(r.carol, tree)
	plan := r.prepare(pr)
	// The governing location changes, so the displaced and the incoming file both need approval.
	if len(plan.Areas()) != 1 || !slices.Equal(plan.Areas()[0].Paths, []string{".github/CODEOWNERS", "CODEOWNERS"}) {
		t.Fatalf("areas = %+v", plan.Areas())
	}
	rev := plan.Areas()[0].Revision
	grants := len(r.grants())
	if _, err := r.say(pr, r.dave, command(rev)); err == nil {
		t.Fatal("dave approved his own ownership")
	}
	if !slices.Contains(r.denialReasons(), "no-role") {
		t.Errorf("denial reasons = %v, want no-role", r.denialReasons())
	}
	if _, ok := r.changeRow(pr); ok {
		t.Error("a denied approval left a change row")
	}
	if len(r.grants()) != grants {
		t.Error("a denied approval granted")
	}
	// The trusted owner can approve.
	if _, err := r.say(pr, r.carol, command(rev)); err != nil {
		t.Fatalf("carol: %v", err)
	}
	row, ok := r.changeRow(pr)
	if !ok || len(decode[changePayload](t, row).Pending) != 1 {
		t.Errorf("change row = %+v, %v", row, ok)
	}
}

func successorEdited(t *testing.T, mk storeMaker) {
	t.Helper()
	r := newRig(t, mk)
	r.bootstrap()
	tree := r.edit(map[string]*string{
		"CODEOWNERS":          s("* @carol\n/svc-a/ @dave\n/svc-b/ @bob\n"),
		"svc-a/.factory.yaml": s(contractYAML(withGates(verifyGate("lint", false)))),
	})
	pr, _ := r.pr(r.carol, tree)
	rev := areaOf(t, r.prepare(pr), "svc-a/.factory.yaml").Revision
	if _, err := r.say(pr, r.dave, command(rev)); err == nil {
		t.Fatal("dave approved svc-a under his own CODEOWNERS")
	}
	if !slices.Contains(r.denialReasons(), "no-role") {
		t.Errorf("denial reasons = %v", r.denialReasons())
	}
	if _, ok := r.changeRow(pr); ok {
		t.Error("a denied approval left a change row")
	}
}

// A rename between two differently owned directories needs both owners. One person owning both areas still
// comments once per area. CON-2.
func TestApprove_TwoAreasNeedOneDecisionEach_CON2(t *testing.T) {
	t.Parallel()
	forEachScenario(t,
		scenario{"two owners", twoOwners},
		scenario{"one person owns both", onePersonOwnsBoth},
	)
}

// moveContract moves svc-a's contract to svc-b as a declared rename.
func moveContract(t *testing.T, r *rig) (int, string) {
	t.Helper()
	tree := r.edit(map[string]*string{"svc-a/.factory.yaml": nil, "svc-b/.factory.yaml": s(contractYAML(""))})
	pr, head := r.pr(r.carol, tree)
	if err := r.fg.DeclareRename(t.Context(), r.repo, head, "svc-a/.factory.yaml", "svc-b/.factory.yaml"); err != nil {
		t.Fatal(err)
	}
	return pr, head
}

func twoOwners(t *testing.T, mk storeMaker) {
	t.Helper()
	r := newRig(t, mk)
	r.bootstrap()
	pr, head := moveContract(t, r)
	if plan := r.prepare(pr); len(plan.Areas()) != 2 {
		t.Fatalf("areas = %+v", plan.Areas())
	}
	r.approveArea(pr, r.alice, "svc-a/.factory.yaml")
	grants := len(r.grants())
	if err := r.approve(pr, head); blockedReason(err) != activation.ReasonIncompleteApprovals {
		t.Fatalf("Approve with one area = %v", err)
	}
	if len(r.grants()) != grants {
		t.Error("a blocked Approve granted")
	}
	r.approveArea(pr, r.bob, "svc-b/.factory.yaml")
	if err := r.approve(pr, head); err != nil {
		t.Fatalf("Approve: %v", err)
	}
	got := r.grants()[grants:]
	if len(got) != 2 {
		t.Fatalf("grants = %d, want one per area", len(got))
	}
	want := map[string]bool{pathsDigest([]string{"svc-a/.factory.yaml"}): true, pathsDigest([]string{"svc-b/.factory.yaml"}): true}
	for i := range got {
		if d := got[i].Attrs["paths_digest"]; !want[d] || got[i].Attrs["paths_count"] != "1" {
			t.Errorf("grant attrs = %v", got[i].Attrs)
		}
		delete(want, got[i].Attrs["paths_digest"])
	}
}

func onePersonOwnsBoth(t *testing.T, mk storeMaker) {
	t.Helper()
	r := newRig(t, mk, func(o *rigOpts) { o.owners = "* @carol\n/svc-a/ @alice\n/svc-b/ @alice\n" })
	r.bootstrap()
	pr, head := moveContract(t, r)
	r.approveArea(pr, r.alice, "svc-a/.factory.yaml")
	if err := r.approve(pr, head); blockedReason(err) != activation.ReasonIncompleteApprovals {
		t.Fatalf("one comment for two areas = %v", err)
	}
	// The one comment does not cover the other area: its revision names the first area.
	r.approveArea(pr, r.alice, "svc-b/.factory.yaml")
	if err := r.approve(pr, head); err != nil {
		t.Fatalf("Approve: %v", err)
	}
}

// A head that moves after approval makes the approval stale: pending is cleared by the next intake, Approve
// blocks, and the old revision is denied as stale. SEC-10.
func TestIntake_HeadMovesAfterApproval_SEC10(t *testing.T) {
	t.Parallel()
	forEachStore(t, func(t *testing.T, mk storeMaker) {
		t.Helper()
		r := newRig(t, mk)
		r.bootstrap()
		tree := r.edit(map[string]*string{"svc-a/.factory.yaml": s(contractYAML(withGates(verifyGate("lint", false))))})
		pr, head := r.pr(r.carol, tree)
		oldRev := areaOf(t, r.prepare(pr), "svc-a/.factory.yaml").Revision
		r.approveArea(pr, r.alice, "svc-a/.factory.yaml")

		tree2 := r.edit(map[string]*string{"svc-a/.factory.yaml": s(contractYAML(withGates(verifyGate("lint", true))))})
		head2 := r.commit(r.mainSHA(), tree2)
		if err := r.fg.SetPullRequestHead(t.Context(), r.repo, pr, head2); err != nil {
			t.Fatal(err)
		}
		if err := r.approve(pr, head2); blockedReason(err) != activation.ReasonIncompleteApprovals {
			t.Errorf("Approve at the new head = %v, want incomplete approvals", err)
		}
		if err := r.approve(pr, head); blockedReason(err) != activation.ReasonHeadMismatch {
			t.Errorf("Approve of the old head = %v, want head mismatch", err)
		}
		if _, err := r.say(pr, r.alice, command(oldRev)); err == nil {
			t.Error("the old revision was accepted")
		}
		if !slices.Contains(r.denialReasons(), "stale") {
			t.Errorf("denial reasons = %v, want stale", r.denialReasons())
		}
		row, _ := r.changeRow(pr)
		if len(decode[changePayload](t, row).Pending) != 1 {
			t.Errorf("a denied intake changed the pending list: %+v", decode[changePayload](t, row))
		}
		// The next valid intake starts over: only its own comment is pending.
		r.approveArea(pr, r.alice, "svc-a/.factory.yaml")
		row, _ = r.changeRow(pr)
		cp := decode[changePayload](t, row)
		if len(cp.Pending) != 1 || cp.Plan != r.prepare(pr).Digest() {
			t.Errorf("after the reset: %+v", cp)
		}
		if err := r.approve(pr, head2); err != nil {
			t.Fatalf("Approve at the new head: %v", err)
		}
	})
}

// Approvals are authorized at execution, from what the forge says now. An edited or deleted comment, or an owner who
// left the team, yields no grant and no state change, and a fresh valid replacement then succeeds. SEC-10.
func TestApprove_AuthorizedAtExecution_SEC10(t *testing.T) {
	t.Parallel()
	forEachScenario(t,
		scenario{"edited", executionEdited},
		scenario{"deleted", executionDeleted},
		scenario{"owner left the team", executionOwnerLeft},
		scenario{"revoked between Approve and commit", executionRevokedInTx},
	)
}

// teamRig is a rig whose svc-a is owned by a team that alice and dave belong to, with a proposal editing svc-a's
// contract.
func teamRig(t *testing.T, mk storeMaker) (*rig, int, string) {
	t.Helper()
	r := newRig(t, mk, func(o *rigOpts) { o.owners = "* @carol\n/svc-a/ @acme/platform\n/svc-b/ @bob\n" })
	ctx := t.Context()
	if err := r.fg.SetTeam(ctx, "acme", "platform", forge.PrivacyVisible); err != nil {
		t.Fatal(err)
	}
	if err := r.fg.SetTeamRepoPermission(ctx, r.repo, "acme", "platform", forge.PermWrite); err != nil {
		t.Fatal(err)
	}
	for _, a := range []forge.Actor{r.alice, r.dave} {
		if err := r.fg.AddTeamMember(ctx, "acme", "platform", a.ID); err != nil {
			t.Fatal(err)
		}
	}
	r.bootstrap()
	tree := r.edit(map[string]*string{"svc-a/.factory.yaml": s(contractYAML(withGates(verifyGate("lint", false))))})
	pr, head := r.pr(r.carol, tree)
	return r, pr, head
}

// assertUntouched fails unless the proposal is still collecting and no grant was added since grants.
func assertUntouched(t *testing.T, r *rig, pr, grants int) {
	t.Helper()
	if len(r.grants()) != grants {
		t.Errorf("grants = %d, want %d", len(r.grants()), grants)
	}
	row, _ := r.changeRow(pr)
	if cp := decode[changePayload](t, row); cp.State != "collecting" || row.ApprovedRevision != "" {
		t.Errorf("change row = %+v, approved %q", cp, row.ApprovedRevision)
	}
}

func executionEdited(t *testing.T, mk storeMaker) {
	t.Helper()
	r, pr, head := teamRig(t, mk)
	rev := areaOf(t, r.prepare(pr), "svc-a/.factory.yaml").Revision
	c := r.comment(pr, r.alice, command(rev))
	if _, err := r.route(c); err != nil {
		t.Fatal(err)
	}
	grants := len(r.grants())
	if err := r.fg.EditComment(t.Context(), r.repo, c.ID, command(rev)); err != nil {
		t.Fatal(err)
	}
	if err := r.approve(pr, head); blockedReason(err) != activation.ReasonIncompleteApprovals {
		t.Fatalf("Approve with an edited approval = %v", err)
	}
	assertUntouched(t, r, pr, grants)
	if !slices.Contains(r.denialReasons(), "edited") {
		t.Errorf("denial reasons = %v, want edited", r.denialReasons())
	}
	r.approveArea(pr, r.alice, "svc-a/.factory.yaml")
	if err := r.approve(pr, head); err != nil {
		t.Fatalf("replacement: %v", err)
	}
}

func executionDeleted(t *testing.T, mk storeMaker) {
	t.Helper()
	r, pr, head := teamRig(t, mk)
	c := r.comment(pr, r.alice, command(areaOf(t, r.prepare(pr), "svc-a/.factory.yaml").Revision))
	if _, err := r.route(c); err != nil {
		t.Fatal(err)
	}
	grants := len(r.grants())
	if err := r.fg.DeleteComment(t.Context(), r.repo, c.ID); err != nil {
		t.Fatal(err)
	}
	if err := r.approve(pr, head); blockedReason(err) != activation.ReasonIncompleteApprovals {
		t.Fatalf("Approve with a deleted approval = %v", err)
	}
	assertUntouched(t, r, pr, grants)
	r.approveArea(pr, r.alice, "svc-a/.factory.yaml")
	if err := r.approve(pr, head); err != nil {
		t.Fatalf("replacement: %v", err)
	}
}

func executionOwnerLeft(t *testing.T, mk storeMaker) {
	t.Helper()
	r, pr, head := teamRig(t, mk)
	r.approveArea(pr, r.alice, "svc-a/.factory.yaml")
	grants := len(r.grants())
	if err := r.fg.RemoveTeamMember(t.Context(), "acme", "platform", r.alice.ID); err != nil {
		t.Fatal(err)
	}
	if err := r.approve(pr, head); blockedReason(err) != activation.ReasonIncompleteApprovals {
		t.Fatalf("Approve after the owner left = %v", err)
	}
	assertUntouched(t, r, pr, grants)
	if !slices.Contains(r.denialReasons(), "no-role") {
		t.Errorf("denial reasons = %v, want no-role", r.denialReasons())
	}
	// Another member of the team replaces her, and the stale comment no longer matters.
	r.approveArea(pr, r.dave, "svc-a/.factory.yaml")
	if err := r.approve(pr, head); err != nil {
		t.Fatalf("replacement: %v", err)
	}
}

func executionRevokedInTx(t *testing.T, mk storeMaker) {
	t.Helper()
	r, pr, head := teamRig(t, mk)
	r.approveArea(pr, r.alice, "svc-a/.factory.yaml")
	grants := len(r.grants())
	fn, err := r.act.Approve(t.Context(), r.repo, pr, head)
	if err != nil {
		t.Fatal(err)
	}
	if err = r.fg.RemoveTeamMember(t.Context(), "acme", "platform", r.alice.ID); err != nil {
		t.Fatal(err)
	}
	if err = r.st.Tx(t.Context(), fn); err == nil {
		t.Fatal("the transaction committed an approval of a revoked owner")
	}
	assertUntouched(t, r, pr, grants)
}

// A command copied to another pull request at the same head is denied, because the revision binds the change node
// ID. An approval in repository A never counts in repository B. SEC-10, NFR-5.
func TestIntake_ReplayAcrossPullRequestsAndRepos_SEC10(t *testing.T) {
	t.Parallel()
	forEachScenario(t,
		scenario{"another pull request at the same head", replayOtherPR},
		scenario{"another repository", replayOtherRepo},
	)
}

func replayOtherPR(t *testing.T, mk storeMaker) {
	t.Helper()
	r := newRig(t, mk)
	r.bootstrap()
	tree := r.edit(map[string]*string{"svc-a/.factory.yaml": s(contractYAML(withGates(verifyGate("lint", false))))})
	pr1, head := r.pr(r.carol, tree)
	rev := areaOf(t, r.prepare(pr1), "svc-a/.factory.yaml").Revision
	if err := r.fg.SetRef(t.Context(), r.repo, "refs/heads/twin", head); err != nil {
		t.Fatal(err)
	}
	twin, err := r.fg.AddPullRequest(t.Context(), r.repo, r.carol, r.repo, "twin", "main")
	if err != nil {
		t.Fatal(err)
	}
	if twin.HeadSHA != head {
		t.Fatal("the twin pull request is not at the same head")
	}
	if rev2 := areaOf(t, r.prepare(twin.Number), "svc-a/.factory.yaml").Revision; rev2 == rev {
		t.Fatal("two pull requests at one head share an area revision")
	}
	if _, err = r.say(pr1, r.alice, command(rev)); err != nil {
		t.Fatalf("approval on the original: %v", err)
	}
	if _, err = r.say(twin.Number, r.alice, command(rev)); err == nil {
		t.Fatal("the copied command was accepted")
	}
	if !slices.Contains(r.denialReasons(), "stale") {
		t.Errorf("denial reasons = %v, want stale", r.denialReasons())
	}
	if _, ok := r.changeRow(twin.Number); ok {
		t.Error("the copied command left a change row")
	}
}

// secondRepo builds repository B with the same files and owners as the rig's, and a pull request with tree.
func secondRepo(t *testing.T, r *rig, tree map[string]string) (forge.RepoID, int) {
	t.Helper()
	return repoWith(t, r, r.main, tree)
}

// repoWith builds repository B whose default branch holds mainFiles, with a pull request holding tree. Alice and
// carol can write to it.
func repoWith(t *testing.T, r *rig, mainFiles, tree map[string]string) (forge.RepoID, int) {
	t.Helper()
	ctx := t.Context()
	repoB, err := r.fg.AddRepo(ctx, "other", false)
	if err != nil {
		t.Fatal(err)
	}
	for _, a := range []forge.Actor{r.alice, r.carol} {
		if err = r.fg.SetRepoPermission(ctx, repoB, a.ID, forge.PermWrite); err != nil {
			t.Fatal(err)
		}
	}
	baseB, err := r.fg.ResolveRef(ctx, repoB, "main")
	if err != nil {
		t.Fatal(err)
	}
	mainB, err := r.fg.CommitTree(ctx, repoB, []string{baseB}, "c", entries(mainFiles))
	if err != nil {
		t.Fatal(err)
	}
	if err = r.fg.SetRef(ctx, repoB, "refs/heads/main", mainB); err != nil {
		t.Fatal(err)
	}
	headB, err := r.fg.CommitTree(ctx, repoB, []string{mainB}, "c", entries(tree))
	if err != nil {
		t.Fatal(err)
	}
	if err = r.fg.SetRef(ctx, repoB, "refs/heads/feat", headB); err != nil {
		t.Fatal(err)
	}
	prB, err := r.fg.AddPullRequest(ctx, repoB, r.carol, repoB, "feat", "main")
	if err != nil {
		t.Fatal(err)
	}
	return repoB, prB.Number
}

func replayOtherRepo(t *testing.T, mk storeMaker) {
	t.Helper()
	r := newRig(t, mk)
	r.bootstrap()
	tree := r.edit(map[string]*string{"svc-a/.factory.yaml": s(contractYAML(withGates(verifyGate("lint", false))))})
	pr, _ := r.pr(r.carol, tree)
	rev := areaOf(t, r.prepare(pr), "svc-a/.factory.yaml").Revision
	ctx := t.Context()
	repoB, prB := secondRepo(t, r, tree)
	c, err := r.fg.AddComment(ctx, repoB, prB, r.alice, command(rev))
	if err != nil {
		t.Fatal(err)
	}
	fn, code, err := r.router.Route(ctx, c, string(repoB), "work-b")
	if err != nil {
		t.Fatal(err)
	}
	if fn == nil {
		t.Logf("refused before the transaction: %s", code)
	} else if err = r.st.Tx(ctx, fn); err == nil {
		t.Fatal("repository A's approval was accepted in repository B")
	}
	issueB, err := r.fg.GetIssue(ctx, repoB, prB)
	if err != nil {
		t.Fatal(err)
	}
	err = r.st.Tx(ctx, func(ctx context.Context, tx store.Txn) error {
		_, gerr := tx.Get(ctx, store.KindChange, issueB.NodeID)
		return gerr
	})
	if !errors.Is(err, store.ErrNotFound) {
		t.Errorf("repository B has a change row after A's approval: %v", err)
	}
	if !slices.Contains(r.denialReasons(), "stale") {
		t.Errorf("denial reasons = %v, want stale", r.denialReasons())
	}
}

// A bot, and a user's comment posted through an app, are not a person's word. They are denied, audited and leave
// nothing pending. SEC-10, #27.
func TestIntake_BotAndViaAppDenied_SEC10(t *testing.T) {
	t.Parallel()
	forEachStore(t, func(t *testing.T, mk storeMaker) {
		t.Helper()
		r := newRig(t, mk)
		r.bootstrap()
		tree := r.edit(map[string]*string{"svc-a/.factory.yaml": s(contractYAML(withGates(verifyGate("lint", false))))})
		pr, _ := r.pr(r.carol, tree)
		rev := areaOf(t, r.prepare(pr), "svc-a/.factory.yaml").Revision

		if _, err := r.say(pr, r.bot, command(rev)); err == nil {
			t.Error("a bot's approval was accepted")
		}
		c := r.comment(pr, r.alice, command(rev))
		if err := r.fg.SetCommentViaApp(t.Context(), r.repo, c.ID, "app-1"); err != nil {
			t.Fatal(err)
		}
		c, err := r.fg.GetComment(t.Context(), r.repo, c.ID) // the router is handed a re-read comment
		if err != nil {
			t.Fatal(err)
		}
		if _, err = r.route(c); err == nil {
			t.Error("an app-mediated approval was accepted")
		}
		if reasons := r.denialReasons(); countOf(reasons, "not-a-person") != 2 {
			t.Errorf("denial reasons = %v, want two not-a-person", reasons)
		}
		if _, ok := r.changeRow(pr); ok {
			t.Error("a denied approval left a change row")
		}
	})
}

func countOf(s []string, v string) int {
	n := 0
	for _, x := range s {
		if x == v {
			n++
		}
	}
	return n
}

// A comment delivered twice is one pending approval, and a principal keeps one entry per area: a newer comment of the
// same owner supersedes the older. SEC-10.
func TestIntake_PendingIsDedupedPerPrincipalAndArea_SEC10(t *testing.T) {
	t.Parallel()
	forEachStore(t, func(t *testing.T, mk storeMaker) {
		t.Helper()
		r := newRig(t, mk)
		r.bootstrap()
		pr, _ := r.pr(r.carol, r.edit(map[string]*string{"svc-a/.factory.yaml": lint()}))
		rev := areaOf(t, r.prepare(pr), "svc-a/.factory.yaml").Revision
		c := r.comment(pr, r.alice, command(rev))
		for range 2 {
			if _, err := r.route(c); err != nil {
				t.Fatal(err)
			}
		}
		row, _ := r.changeRow(pr)
		if n := len(decode[changePayload](t, row).Pending); n != 1 {
			t.Fatalf("pending after a repeated delivery = %d, want 1", n)
		}
		for range 70 {
			if _, err := r.say(pr, r.alice, command(rev)); err != nil {
				t.Fatal(err)
			}
		}
		row, _ = r.changeRow(pr)
		if n := len(decode[changePayload](t, row).Pending); n != 1 {
			t.Errorf("pending after 71 comments of one owner = %d, want 1", n)
		}
	})
}

// One owner cannot fill the pending list so that another area's owner cannot approve. SEC-10.
func TestIntake_OneOwnerCannotExhaustPending_SEC10(t *testing.T) {
	t.Parallel()
	forEachStore(t, func(t *testing.T, mk storeMaker) {
		t.Helper()
		r := newRig(t, mk)
		tree := r.edit(map[string]*string{".factory.yaml": s(contractYAML("")), "svc-a/.factory.yaml": s(contractYAML(""))})
		pr, _ := r.pr(r.onboarder, tree)
		p := r.prepare(pr)
		rev := areaOf(t, p, ".factory.yaml").Revision
		for i := range 64 {
			if code, err := r.say(pr, r.carol, command(rev)); err != nil || code != "" {
				t.Fatalf("approval %d: %q %v", i, code, err)
			}
		}
		if code, err := r.say(pr, r.alice, command(areaOf(t, p, "svc-a/.factory.yaml").Revision)); err != nil || code != "" {
			t.Fatalf("alice after 64 comments of carol: %q %v", code, err)
		}
		row, _ := r.changeRow(pr)
		if n := len(decode[changePayload](t, row).Pending); n != 2 {
			t.Errorf("pending = %d, want one entry per principal and area", n)
		}
	})
}

// addTeamMembers adds n users to the acme/platform team. GitHub's effective permission includes what a team grants,
// which the fake does not model, so each also gets the direct write access the pre-authorization gate reads.
func addTeamMembers(t *testing.T, r *rig, n int) []forge.Actor {
	t.Helper()
	ctx := t.Context()
	var members []forge.Actor
	for i := range n {
		a, err := r.fg.AddActor(ctx, fmt.Sprintf("member%d", i), forge.ActorUser)
		if err != nil {
			t.Fatal(err)
		}
		if err = r.fg.AddTeamMember(ctx, "acme", "platform", a.ID); err != nil {
			t.Fatal(err)
		}
		if err = r.fg.SetRepoPermission(ctx, r.repo, a.ID, forge.PermWrite); err != nil {
			t.Fatal(err)
		}
		members = append(members, a)
	}
	return members
}

// Each area holds at most eight pending approvals, and a full area refuses only itself. SEC-10.
func TestIntake_FullAreaRefusesOnlyItself_SEC10(t *testing.T) {
	t.Parallel()
	forEachStore(t, func(t *testing.T, mk storeMaker) {
		t.Helper()
		r := newRig(t, mk, func(o *rigOpts) { o.owners = "* @carol\n/svc-a/ @acme/platform\n/svc-b/ @bob\n" })
		ctx := t.Context()
		if err := r.fg.SetTeam(ctx, "acme", "platform", forge.PrivacyVisible); err != nil {
			t.Fatal(err)
		}
		if err := r.fg.SetTeamRepoPermission(ctx, r.repo, "acme", "platform", forge.PermWrite); err != nil {
			t.Fatal(err)
		}
		if err := r.fg.AddTeamMember(ctx, "acme", "platform", r.alice.ID); err != nil { // approves the bootstrap
			t.Fatal(err)
		}
		members := addTeamMembers(t, r, 9)
		r.bootstrap()
		pr, _ := r.pr(r.carol, r.edit(map[string]*string{"svc-a/.factory.yaml": lint(), "svc-b/.factory.yaml": s(contractYAML(""))}))
		p := r.prepare(pr)
		revA, revB := areaOf(t, p, "svc-a/.factory.yaml").Revision, areaOf(t, p, "svc-b/.factory.yaml").Revision
		for i, m := range members[:8] {
			if code, err := r.say(pr, m, command(revA)); err != nil || code != "" {
				t.Fatalf("approval %d: %q %v", i, code, err)
			}
		}
		if _, err := r.say(pr, members[8], command(revA)); !errors.Is(err, loop.ErrRefused) {
			t.Fatalf("a ninth approval of a full area = %v, want a refusal", err)
		}
		if _, err := r.say(pr, members[0], command(revA)); err != nil { // supersedes its own entry
			t.Fatalf("a member's newer comment in a full area: %v", err)
		}
		if code, err := r.say(pr, r.bob, command(revB)); err != nil || code != "" {
			t.Fatalf("the other area's owner: %q %v", code, err)
		}
		row, _ := r.changeRow(pr)
		if n := len(decode[changePayload](t, row).Pending); n != 9 {
			t.Errorf("pending = %d, want 8 for the full area and 1 for the other", n)
		}
	})
}

// A command on a plan that cannot be made is refused through an audited denial: a non-owner probing a blocked
// proposal leaves exactly one record on the denial chain. SEC-10, NFR-5.
func TestIntake_RefusedCommandIsAudited_SEC10(t *testing.T) {
	t.Parallel()
	forEachScenario(t,
		scenario{"blocked plan", func(t *testing.T, mk storeMaker) {
			t.Helper()
			r := newRig(t, mk)
			tree := r.edit(map[string]*string{".factory.yaml": s(contractYAML("")), "README.md": s("changed\n")})
			pr, _ := r.pr(r.dave, tree) // a mixed change
			if _, err := r.act.Prepare(t.Context(), r.repo, pr); blockedReason(err) != activation.ReasonMixed {
				t.Fatalf("Prepare = %v, want mixed", err)
			}
			before := len(r.denialReasons())
			code, err := r.say(pr, r.dave, command(strings.Repeat("0123456789abcdef", 4)))
			if code != "" || !errors.Is(err, loop.ErrRefused) {
				t.Fatalf("say = (%q, %v), want a refusal", code, err)
			}
			if got := len(r.denialReasons()) - before; got != 1 {
				t.Errorf("denial records = %d, want exactly 1", got)
			}
			if _, ok := r.changeRow(pr); ok {
				t.Error("a refused command left a change row")
			}
			if strings.Contains(r.logs.String(), "activation_command_blocked") {
				t.Error("the handler logged the refusal the router logs")
			}
		}},
		scenario{"the pull request changed identity", func(t *testing.T, mk storeMaker) {
			t.Helper()
			r := newRig(t, mk)
			r.bootstrap()
			pr, _ := r.pr(r.carol, r.edit(map[string]*string{"svc-a/.factory.yaml": lint()}))
			rev := areaOf(t, r.prepare(pr), "svc-a/.factory.yaml").Revision
			c := r.comment(pr, r.alice, command(rev))
			issue, err := r.fg.GetIssue(t.Context(), r.repo, pr)
			if err != nil {
				t.Fatal(err)
			}
			issue.NodeID = "PR_other"
			cmd := loop.Command{Verb: activation.VerbName, Revision: rev}
			loc := authz.Location{
				Scope:   authz.Scope{Kind: authz.ScopeRepo, ID: string(r.repo)},
				Subject: audit.Subject{Kind: audit.SubjectChange, Repo: string(r.repo), ID: issue.NodeID},
			}
			fn, err := r.act.HandleChangeCommand(t.Context(), loop.ChangeCommand{
				Comment: c, PR: issue, Command: cmd,
				Decision: loop.CommentDecision(forgeName, c, loc, authz.OpActivateContract, cmd),
			})
			if err != nil || fn == nil {
				t.Fatalf("HandleChangeCommand = (%v, %v)", fn != nil, err)
			}
			before := len(r.denialReasons())
			if err = r.st.Tx(t.Context(), fn); !errors.Is(err, authz.ErrDenied) {
				t.Fatalf("transaction = %v, want a denial", err)
			}
			if got := len(r.denialReasons()) - before; got != 1 {
				t.Errorf("denial records = %d, want exactly 1", got)
			}
			if _, ok := r.changeRow(pr); ok {
				t.Error("a refused command left a change row")
			}
		}},
	)
}

// A consumed approval is remembered. A head that returns to an approved commit, and a redelivery of the consumed
// comment, must not make Approve replay a decision the store already consumed. SEC-10.
func TestApprove_ConsumedDecisionDoesNotPoisonLaterApprove_SEC10(t *testing.T) {
	t.Parallel()
	forEachStore(t, func(t *testing.T, mk storeMaker) {
		t.Helper()
		r := newRig(t, mk)
		r.bootstrap()
		tree := r.edit(map[string]*string{"svc-a/.factory.yaml": lint()})
		pr, head := r.pr(r.carol, tree)
		rev1 := areaOf(t, r.prepare(pr), "svc-a/.factory.yaml").Revision
		c1 := r.comment(pr, r.alice, command(rev1))
		if code, err := r.route(c1); err != nil || code != "" {
			t.Fatal(code, err)
		}
		if err := r.approve(pr, head); err != nil {
			t.Fatal(err)
		}
		// The head moves, and alice approves the new plan (which resets the row to collecting).
		r.advance(pr, "other")
		r.approveArea(pr, r.alice, "svc-a/.factory.yaml")
		// The head returns to the first commit: the plan digest and the area revision are what they were.
		if err := r.fg.SetPullRequestHead(t.Context(), r.repo, pr, head); err != nil {
			t.Fatal(err)
		}
		if got := areaOf(t, r.prepare(pr), "svc-a/.factory.yaml").Revision; got != rev1 {
			t.Fatalf("the area revision changed: %s", got)
		}
		// Alice approves afresh, then a redelivery routes the consumed comment again.
		c3 := r.comment(pr, r.alice, command(rev1))
		if code, err := r.route(c3); err != nil || code != "" {
			t.Fatal(code, err)
		}
		before, _ := r.changeRow(pr)
		if code, err := r.route(c1); err != nil || code != "" {
			t.Fatalf("redelivery of the consumed comment = %q, %v", code, err)
		}
		if after, _ := r.changeRow(pr); after.Version != before.Version {
			t.Errorf("a consumed comment changed the change row: %s -> %s", before.Payload, after.Payload)
		}
		if err := r.approve(pr, head); err != nil {
			t.Fatalf("Approve with the fresh comment: %v", err)
		}
		cr, _ := r.changeRow(pr)
		if got := decode[changePayload](t, cr); got.State != "approved" || !slices.Equal(got.Used, []string{c1.ID, c3.ID}) {
			t.Errorf("change row = %+v, want approved with both consumed comments remembered", got)
		}
	})
}

// The memory of consumed comments is bounded: past 512 an approval is refused with a fixed reason. SEC-10.
func TestApprove_UsedListIsBounded_SEC10(t *testing.T) {
	t.Parallel()
	forEachStore(t, func(t *testing.T, mk storeMaker) {
		t.Helper()
		r := newRig(t, mk)
		r.bootstrap()
		pr, head := r.pr(r.carol, r.edit(map[string]*string{"svc-a/.factory.yaml": lint()}))
		r.approveArea(pr, r.alice, "svc-a/.factory.yaml")
		row, _ := r.changeRow(pr)
		var payload map[string]any
		if err := json.Unmarshal(row.Payload, &payload); err != nil {
			t.Fatal(err)
		}
		used := make([]string, 512)
		for i := range used {
			used[i] = fmt.Sprintf("old-%d", i)
		}
		payload["used"] = used
		raw, err := json.Marshal(payload)
		if err != nil {
			t.Fatal(err)
		}
		row.Payload = raw
		if err = r.st.Tx(t.Context(), func(ctx context.Context, tx store.Txn) error {
			_, perr := tx.Put(ctx, row, row.Version, row.CurrentRevision)
			return perr
		}); err != nil {
			t.Fatal(err)
		}
		if err = r.approve(pr, head); blockedReason(err) != activation.ReasonApprovalLimit {
			t.Fatalf("Approve = %v, want approval-limit", err)
		}
		if cr, _ := r.changeRow(pr); decode[changePayload](t, cr).State != "collecting" {
			t.Error("a refused approval changed the state")
		}
	})
}

// A plan computed against an older row never resets a newer one: the intake transaction is a conflict and writes
// nothing. SEC-10.
func TestIntake_PlanFromAnOlderRowConflicts_SEC10(t *testing.T) {
	t.Parallel()
	intakeFn := func(t *testing.T, r *rig, pr int, author forge.Actor) func(context.Context, store.Txn) error {
		t.Helper()
		c := r.comment(pr, author, command(areaOf(t, r.prepare(pr), "svc-a/.factory.yaml").Revision))
		fn, code, err := r.router.Route(t.Context(), c, string(r.repo), "work-"+c.ID)
		if err != nil || fn == nil {
			t.Fatalf("Route = (%v, %q, %v)", fn != nil, code, err)
		}
		return fn
	}
	forEachScenario(t,
		scenario{"the row was created meanwhile", func(t *testing.T, mk storeMaker) {
			t.Helper()
			r := newRig(t, mk)
			r.bootstrap()
			pr, _ := r.pr(r.carol, r.edit(map[string]*string{"svc-a/.factory.yaml": lint()}))
			stale := intakeFn(t, r, pr, r.alice) // planned with no row
			r.advance(pr, "other")
			r.approveArea(pr, r.alice, "svc-a/.factory.yaml") // a newer plan creates the row
			before, _ := r.changeRow(pr)
			if err := r.st.Tx(t.Context(), stale); !errors.Is(err, store.ErrConflict) {
				t.Fatalf("stale intake = %v, want a conflict", err)
			}
			if after, _ := r.changeRow(pr); after.Version != before.Version || after.CurrentRevision != before.CurrentRevision {
				t.Error("the stale intake reset a newer row")
			}
		}},
		scenario{"the row was reset meanwhile", func(t *testing.T, mk storeMaker) {
			t.Helper()
			r := newRig(t, mk)
			r.bootstrap()
			pr, _ := r.pr(r.carol, r.edit(map[string]*string{"svc-a/.factory.yaml": lint()}))
			r.approveArea(pr, r.alice, "svc-a/.factory.yaml") // a row at the first plan
			r.advance(pr, "other")
			stale := intakeFn(t, r, pr, r.alice) // planned against the first row
			r.advance(pr, "third")
			r.approveArea(pr, r.alice, "svc-a/.factory.yaml") // a newer plan resets the row
			before, _ := r.changeRow(pr)
			if err := r.st.Tx(t.Context(), stale); !errors.Is(err, store.ErrConflict) {
				t.Fatalf("stale intake = %v, want a conflict", err)
			}
			if after, _ := r.changeRow(pr); after.Version != before.Version || after.CurrentRevision != before.CurrentRevision {
				t.Error("the stale intake reset a newer row")
			}
		}},
	)
}

// The active policy moving between planning and the transaction makes the plan stale: the transaction is a conflict
// and writes nothing, for an intake and for an approval alike. SEC-10, CON-2.
func TestActivation_ActivePolicyMovesBeforeTheTransaction_SEC10(t *testing.T) {
	t.Parallel()
	// activateOther activates a proposal editing svc-b, moving the active policy.
	activateOther := func(t *testing.T, r *rig) {
		t.Helper()
		tree := r.edit(map[string]*string{"svc-b/.factory.yaml": s(contractYAML(""))})
		pr, head := r.pr(r.carol, tree)
		r.approveArea(pr, r.bob, "svc-b/.factory.yaml")
		if err := r.approve(pr, head); err != nil {
			t.Fatal(err)
		}
		if err := r.observe(r.merge(pr, head, tree)); err != nil {
			t.Fatal(err)
		}
	}
	forEachScenario(t,
		scenario{"intake", func(t *testing.T, mk storeMaker) {
			t.Helper()
			r := newRig(t, mk)
			r.bootstrap()
			pr, _ := r.pr(r.carol, r.edit(map[string]*string{"svc-a/.factory.yaml": lint()}))
			c := r.comment(pr, r.alice, command(areaOf(t, r.prepare(pr), "svc-a/.factory.yaml").Revision))
			fn, code, err := r.router.Route(t.Context(), c, string(r.repo), "work-"+c.ID)
			if err != nil || fn == nil {
				t.Fatalf("Route = (%v, %q, %v)", fn != nil, code, err)
			}
			activateOther(t, r)
			if err = r.st.Tx(t.Context(), fn); !errors.Is(err, store.ErrConflict) {
				t.Fatalf("intake after the active policy moved = %v, want a conflict", err)
			}
			if _, ok := r.changeRow(pr); ok {
				t.Error("the intake wrote a change row")
			}
		}},
		scenario{"approve", func(t *testing.T, mk storeMaker) {
			t.Helper()
			r := newRig(t, mk)
			r.bootstrap()
			pr, head := r.pr(r.carol, r.edit(map[string]*string{"svc-a/.factory.yaml": lint()}))
			r.approveArea(pr, r.alice, "svc-a/.factory.yaml")
			fn, err := r.act.Approve(t.Context(), r.repo, pr, head)
			if err != nil {
				t.Fatal(err)
			}
			activateOther(t, r)
			grants := len(r.grants())
			if err = r.st.Tx(t.Context(), fn); !errors.Is(err, store.ErrConflict) {
				t.Fatalf("approve after the active policy moved = %v, want a conflict", err)
			}
			assertUntouched(t, r, pr, grants)
		}},
	)
}

// A role source built from one repository's CODEOWNERS never authorizes in another: alice owns svc-a in repository A
// only, and her comment naming repository B's own correct area is denied there. SEC-10, NFR-5.
func TestIntake_RoleOfAnotherRepositoryNeverAuthorizes_SEC10(t *testing.T) {
	t.Parallel()
	forEachStore(t, func(t *testing.T, mk storeMaker) {
		t.Helper()
		r := newRig(t, mk) // in repository A, alice owns svc-a
		ownersB := "* @carol\n/svc-a/ @bob\n/svc-b/ @bob\n"
		mainB := clone(r.main)
		mainB["CODEOWNERS"] = ownersB
		treeB := clone(mainB)
		treeB["svc-a/.factory.yaml"] = contractYAML("")
		repoB, prB := repoWith(t, r, mainB, treeB)
		if err := r.fg.SetRepoPermission(t.Context(), repoB, r.bob.ID, forge.PermWrite); err != nil {
			t.Fatal(err)
		}
		planB, err := r.act.Prepare(t.Context(), repoB, prB)
		if err != nil {
			t.Fatalf("Prepare in repository B: %v", err)
		}
		rev := areaOf(t, planB, "svc-a/.factory.yaml").Revision
		issueB, err := r.fg.GetIssue(t.Context(), repoB, prB)
		if err != nil {
			t.Fatal(err)
		}
		hasRow := func() bool {
			rerr := r.st.Tx(t.Context(), func(ctx context.Context, tx store.Txn) error {
				_, gerr := tx.Get(ctx, store.KindChange, issueB.NodeID)
				return gerr
			})
			return !errors.Is(rerr, store.ErrNotFound)
		}
		say := func(a forge.Actor) error {
			c, cerr := r.fg.AddComment(t.Context(), repoB, prB, a, command(rev))
			if cerr != nil {
				t.Fatal(cerr)
			}
			fn, _, rerr := r.router.Route(t.Context(), c, string(repoB), "work-b-"+c.ID)
			if rerr != nil || fn == nil {
				t.Fatalf("Route: %v", rerr)
			}
			return r.st.Tx(t.Context(), fn)
		}
		if err = say(r.alice); err == nil {
			t.Fatal("alice, an owner in repository A, approved in repository B")
		}
		if !slices.Contains(r.denialReasons(), "no-role") {
			t.Errorf("denial reasons = %v, want no-role", r.denialReasons())
		}
		if hasRow() {
			t.Error("a denied approval left a change row in repository B")
		}
		if err = say(r.bob); err != nil { // repository B's own owner can
			t.Fatalf("bob in repository B: %v", err)
		}
		if !hasRow() {
			t.Error("the owner's approval left no change row")
		}
	})
}

func TestIsProposal_OnlyAfterAnApprovalIsRecorded(t *testing.T) { // CON-6
	t.Parallel()
	forEachScenario(t, scenario{"is proposal", func(t *testing.T, mk storeMaker) {
		t.Helper()
		r := newRig(t, mk)
		r.bootstrap()
		tree := r.edit(map[string]*string{".github/CODEOWNERS": s("* @dave\n")})
		pr, _ := r.pr(r.carol, tree)
		issue, err := r.fg.GetIssue(t.Context(), r.repo, pr)
		if err != nil {
			t.Fatal(err)
		}
		act := r.activator(func(*activation.Config) {})
		if is, err := act.IsProposal(t.Context(), r.repo, issue.NodeID); err != nil || is {
			t.Fatalf("before an approval: IsProposal = %t, %v, want false", is, err)
		}
		plan := r.prepare(pr)
		if _, err := r.say(pr, r.carol, command(plan.Areas()[0].Revision)); err != nil {
			t.Fatalf("carol: %v", err)
		}
		if is, err := act.IsProposal(t.Context(), r.repo, issue.NodeID); err != nil || !is {
			t.Errorf("after an approval: IsProposal = %t, %v, want true", is, err)
		}
		if is, err := act.IsProposal(t.Context(), "other/repo", issue.NodeID); err != nil || is {
			t.Errorf("another repository: IsProposal = %t, %v, want false", is, err)
		}
		if is, err := act.IsProposal(t.Context(), r.repo, "PR_unknown"); err != nil || is {
			t.Errorf("an unknown node: IsProposal = %t, %v, want false", is, err)
		}
	}})
}
