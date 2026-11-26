// Copyright 2026 The Lightsout Authors
// SPDX-License-Identifier: Apache-2.0

package verify_test

import (
	"strings"
	"testing"

	"github.com/elliott-davis/lightsout/internal/audit"
	"github.com/elliott-davis/lightsout/internal/authz"
	"github.com/elliott-davis/lightsout/internal/forge"
	"github.com/elliott-davis/lightsout/internal/loop"
)

const (
	flagOff = `{"$schema":"https://flagd.dev/schema/v0/flags.json","flags":{"old-key":{"state":"ENABLED","variants":{"on":true,"off":false},"defaultVariant":"off"}}}`
	flagOn  = `{"$schema":"https://flagd.dev/schema/v0/flags.json","flags":{"old-key":{"state":"ENABLED","variants":{"on":true,"off":false},"defaultVariant":"on"}}}`
)

func (r *rig) grants() int {
	n := 0
	es := r.entries()
	for i := range es {
		if es[i].Decision != nil && es[i].Decision.Verdict == audit.VerdictGranted {
			n++
		}
	}
	return n
}

// lightsOnRig is a rig whose rules hide the bypass list, so every merge needs the owner's approval.
func lightsOnRig(t *testing.T, mod ...func(*rigOpts)) *rig {
	t.Helper()
	return lightsOnRigOn(t, memStore, mod...)
}

// lightsOnRigOn is lightsOnRig over any store.
func lightsOnRigOn(t *testing.T, mk storeMaker, mod ...func(*rigOpts)) *rig {
	t.Helper()
	return newRig(t, mk, append([]func(*rigOpts){func(o *rigOpts) { o.unaudited, o.rules = true, lightsOnRules }}, mod...)...)
}

func TestVerify_PRHeadMirrorsBlockedVerdict(t *testing.T) { // PIP-1
	memOnly(t, func(t *testing.T, r *rig) {
		t.Helper()
		r.noGate = true
		pr := r.addPR(r.alice, map[string]string{"svc/b/new.go": "package b\n"}, false)
		g := r.queue(pr)
		cand := g.Members[0].CandidateSHA
		r.passCI(cand)
		r.addExec(cand, "secret-scan", forge.ConclusionFailure)
		r.ticks(2, pr)
		head := g.Members[0].HeadSHA
		got := r.latest(head)
		if got.Conclusion != forge.ConclusionFailure || !strings.Contains(got.Output.Summary, "gate-not-passed") {
			t.Fatalf("the head's check = %+v, want the blocked verdict", got)
		}
		if r.successes(head) != 0 {
			t.Errorf("a success on a blocked head: %+v", r.runs(head))
		}
	})
}

func TestVerify_CheckAndLabelShowDisposition(t *testing.T) { // PIP-1
	memOnly(t, func(t *testing.T, r *rig) {
		t.Helper()
		r.noGate = true
		pr := r.addPR(r.alice, map[string]string{"svc/b/new.go": "package b\n"}, false)
		r.tick(pr)
		if l := r.labels(pr); len(l) != 1 || l[0] != "admitted" {
			t.Fatalf("labels = %v, want admitted", l)
		}
		g := r.queue(pr)
		cand := g.Members[0].CandidateSHA
		r.addExecAttempt(cand, "secret-scan", "1", forge.ConclusionNone) // still running
		r.ticks(2, pr)
		if l := r.labels(pr); len(l) != 1 || l[0] != "pending" {
			t.Fatalf("labels = %v, want pending", l)
		}
		if got := r.latest(cand); got.Status != forge.CheckInProgress || !strings.Contains(got.Output.Summary, "pending") {
			t.Errorf("the candidate's check = %+v, want in progress with the stage", got)
		}
		r.addExecAttempt(cand, "secret-scan", "2", forge.ConclusionSuccess)
		r.passCI(cand)
		r.ticks(3, pr)
		if l := r.labels(pr); len(l) != 1 || l[0] != "passed" {
			t.Fatalf("labels = %v, want passed", l)
		}
		head, _ := r.fg.GetPullRequest(t.Context(), r.repo, pr)
		if err := r.fg.RecordMerge(t.Context(), r.repo, forge.ObservedMerge{Repo: r.repo, PR: pr, HeadSHA: head.HeadSHA, MergedCommit: cand, MergedBy: r.carol}); err != nil {
			t.Fatal(err)
		}
		r.ticks(2, pr)
		if l := r.labels(pr); len(l) != 1 || l[0] != "merged" {
			t.Errorf("labels = %v, want merged", l)
		}
	})
}

func TestVerify_ApprovalExactHeadMovesItOn(t *testing.T) { // CON-8, SEC-10
	memOnly(t, func(t *testing.T, r *rig) {
		t.Helper()
		r2 := lightsOnRig(t)
		_ = r
		pr, cand := ready(t, r2)
		r2.setBody(pr, declaration)
		r2.tick(pr)
		old := r2.targetsOf(pr)
		for _, tg := range old {
			if err := r2.approve(pr, r2.carol, "approve-lights-on", tg.Revision); err != nil {
				t.Fatal(err)
			}
		}
		// The branch moves: the pull request leaves the queue and is queued again at the new head.
		tree := map[string]string{}
		for k, v := range r2.main {
			tree[k] = v
		}
		for k, v := range r2.changes[pr] {
			tree[k] = v
		}
		newHead := r2.commit([]string{r2.mainSHA}, tree, "a push")
		if err := r2.fg.SetPullRequestHead(t.Context(), r2.repo, pr, newHead); err != nil {
			t.Fatal(err)
		}
		g := r2.queue(pr)
		fresh := g.Members[0].CandidateSHA
		r2.passCI(fresh)
		r2.ticks(3, pr)
		if r2.successes(fresh) != 0 || r2.successes(cand) != 0 {
			t.Fatalf("an approval of the old head moved on: %+v", r2.runs(fresh))
		}
		for _, tg := range r2.targetsOf(pr) {
			if err := r2.approve(pr, r2.carol, "approve-lights-on", tg.Revision); err != nil {
				t.Fatal(err)
			}
		}
		r2.ticks(3, pr)
		if r2.successes(fresh) != 1 {
			t.Errorf("the approval of the exact head did not pass it: %+v", r2.runs(fresh))
		}
	})
}

func TestVerify_LightsOnAndPathExceptionThroughRouter(t *testing.T) { // CON-7, CON-8
	r := lightsOnRig(t, func(o *rigOpts) {
		o.files = map[string]string{
			".factory.yaml": contractHd + "paths:\n  writable: ['**']\n  readOnly: ['api/**']\n", "CODEOWNERS": "* @carol\n/api/ @bob\n", "api/spec.yml": "v1\n",
		}
	})
	t.Parallel()
	pr := r.addPR(r.alice, map[string]string{"api/spec.yml": "v2\n"}, false)
	cand := r.queue(pr).Members[0].CandidateSHA
	r.passCI(cand)
	r.setBody(pr, declaration)
	r.tick(pr)
	ts := r.targetsOf(pr)
	if len(ts) != 2 {
		t.Fatalf("targets = %+v, want a lights-on and a path-exception approval", ts)
	}
	for _, tg := range ts {
		if err := r.approve(pr, r.bob, string(tg.Operation), tg.Revision); err != nil {
			t.Fatalf("%s: %v", tg.Operation, err)
		}
	}
	r.ticks(3, pr)
	if r.successes(cand) != 1 {
		t.Fatalf("did not pass with both approvals: %+v", r.runs(cand))
	}
	if g := r.grants(); g != 2 {
		t.Errorf("grants = %d, want 2", g)
	}
	for _, d := range r.denialReasons() {
		if d == "wrong-place" {
			t.Errorf("a wrong-place denial: %v", r.denialReasons())
		}
	}
}

func TestVerify_ApprovalDenials(t *testing.T) { // SEC-10, CON-8
	t.Parallel()
	cases := []struct {
		name string
		act  func(r *rig, pr int, rev string)
	}{
		{"via an app", func(r *rig, pr int, rev string) {
			c, _ := r.fg.AddComment(r.t.Context(), r.repo, pr, r.carol, "/lightsout approve-lights-on "+rev)
			if err := r.fg.SetCommentViaApp(r.t.Context(), r.repo, c.ID, "999"); err != nil {
				r.t.Fatal(err)
			}
			_, _ = r.route(c)
		}},
		{"stale revision", func(r *rig, pr int, _ string) {
			_ = r.approve(pr, r.carol, "approve-lights-on", strings.Repeat("a", 64))
		}},
		{"edited", func(r *rig, pr int, rev string) {
			c, _ := r.fg.AddComment(r.t.Context(), r.repo, pr, r.carol, "/lightsout approve-lights-on "+rev)
			if _, err := r.route(c); err != nil {
				r.t.Fatal(err)
			}
			if err := r.fg.EditComment(r.t.Context(), r.repo, c.ID, "/lightsout approve-lights-on "+rev+" "); err != nil {
				r.t.Fatal(err)
			}
		}},
		{"revoked owner", func(r *rig, pr int, rev string) {
			if err := r.approve(pr, r.carol, "approve-lights-on", rev); err != nil {
				r.t.Fatal(err)
			}
			if err := r.fg.RevokeActor(r.t.Context(), r.carol.ID); err != nil {
				r.t.Fatal(err)
			}
		}},
		{"non-owner", func(r *rig, pr int, rev string) { _ = r.approve(pr, r.alice, "approve-lights-on", rev) }},
		{"copied to another pull request", func(r *rig, _ int, rev string) {
			other := r.addPR(r.alice, map[string]string{"svc/b/other.go": "package b\n"}, false)
			_ = r.approve(other, r.carol, "approve-lights-on", rev)
		}},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			r := lightsOnRig(t)
			pr, cand := ready(t, r)
			r.setBody(pr, declaration)
			r.tick(pr)
			ts := r.targetsOf(pr)
			if len(ts) == 0 {
				t.Fatal("no target")
			}
			tc.act(r, pr, ts[0].Revision)
			r.ticks(3, pr)
			if r.successes(cand) != 0 || r.grants() != 0 {
				t.Fatalf("a denied approval passed or granted: %d successes, %d grants (%+v)", r.successes(cand), r.grants(), r.denialReasons())
			}
			if r.candidateState(pr, cand) == "intent" || r.candidateState(pr, cand) == "published" {
				t.Errorf("state %s", r.candidateState(pr, cand))
			}
		})
	}
}

func TestVerify_ReplayedApprovalCannotPassAgain(t *testing.T) { // SEC-10
	r := lightsOnRig(t)
	t.Parallel()
	pr, cand := ready(t, r)
	r.setBody(pr, declaration)
	r.tick(pr)
	for _, tg := range r.targetsOf(pr) {
		if err := r.approve(pr, r.carol, "approve-lights-on", tg.Revision); err != nil {
			t.Fatal(err)
		}
	}
	r.tick(pr) // the intent consumes the approvals
	if r.grants() == 0 {
		t.Fatal("setup: nothing was granted")
	}
	granted := r.grants()
	r.advancePolicy() // the pass is withdrawn before it is published
	r.tick(pr)
	if r.candidateState(pr, cand) != "withdrawn" {
		t.Fatalf("state = %s, want withdrawn", r.candidateState(pr, cand))
	}
	// The consumed comments are not evidence any more: the same pull request needs fresh approvals.
	r.ticks(3, pr)
	if r.successes(cand) != 0 || r.grants() != granted {
		t.Errorf("a consumed approval passed again: %d successes, %d grants (was %d)", r.successes(cand), r.grants(), granted)
	}
}

func TestVerify_ApprovalAuthorizedInIntentTransaction(t *testing.T) { // SEC-10
	t.Parallel()
	forEachStore(t, func(t *testing.T, mk storeMaker) {
		t.Helper()
		r := lightsOnRigOn(t, mk)
		pr, cand := ready(t, r)
		r.setBody(pr, declaration)
		r.tick(pr)
		for _, tg := range r.targetsOf(pr) {
			if err := r.approve(pr, r.carol, "approve-lights-on", tg.Revision); err != nil {
				t.Fatal(err)
			}
		}
		if err := r.repoPass(); err != nil {
			t.Fatal(err)
		}
		fn, err := r.v.RereadPullRequest(t.Context(), r.repo, pr)
		if err != nil {
			t.Fatal(err)
		}
		// Another write to the pull request's row lands first: the intent transaction fails and is rolled back.
		if err := r.reread(pr); err != nil {
			t.Fatal(err)
		}
		granted := r.grants()
		if r.candidateState(pr, cand) != "intent" || granted == 0 {
			t.Fatalf("setup: state %s, %d grants", r.candidateState(pr, cand), granted)
		}
		if err := r.st.Tx(t.Context(), fn); err == nil {
			t.Fatal("the stale intent transaction committed")
		}
		if r.grants() != granted {
			t.Errorf("a rolled-back intent granted: %d grants, was %d", r.grants(), granted)
		}
	})
}

func TestVerify_ChangedSwitchRoutesLightsOn(t *testing.T) { // FLG-2, #11
	r := newRig(t, memStore, func(o *rigOpts) {
		o.files = map[string]string{"flags/demo.flagd.json": flagOff, "CODEOWNERS": "* @carol\n/flags/ @alice\n"}
	})
	t.Parallel()
	pr := r.addPR(r.dave, map[string]string{"flags/demo.flagd.json": flagOn}, false)
	r.setBody(pr, declaration)
	cand := r.queue(pr).Members[0].CandidateSHA
	r.passCI(cand)
	r.ticks(3, pr)
	if r.successes(cand) != 0 {
		t.Fatalf("a changed switch merged with no approval: %+v", r.runs(cand))
	}
	ts := r.targetsOf(pr)
	switchTargets := 0
	for _, tg := range ts {
		if len(tg.Paths) == 1 && tg.Paths[0] == "flags/demo.flagd.json" {
			switchTargets++
		}
	}
	if switchTargets == 0 {
		t.Fatalf("no target over the switch file: %+v", ts)
	}
	// carol owns everything else, not the switch file: her approval is denied.
	for _, tg := range ts {
		_ = r.approve(pr, r.carol, string(tg.Operation), tg.Revision)
	}
	r.ticks(2, pr)
	if r.successes(cand) != 0 {
		t.Fatalf("a non-owner's approval passed: %+v", r.runs(cand))
	}
	for _, tg := range ts {
		if err := r.approve(pr, r.alice, string(tg.Operation), tg.Revision); err != nil {
			t.Fatal(err)
		}
	}
	r.ticks(3, pr)
	if r.successes(cand) != 1 {
		t.Errorf("did not pass with the switch file's owner approving: %+v (%v)", r.runs(cand), r.denialReasons())
	}
}

// ---- SEC-11: denial tests ----

func TestVerify_ApprovalCommentOfAnotherRepositoryIsWrongPlace(t *testing.T) { // SEC-10, SEC-11
	t.Parallel()
	r := lightsOnRig(t)
	pr, cand := ready(t, r)
	r.setBody(pr, declaration)
	r.tick(pr)
	ts := r.targetsOf(pr)
	if len(ts) == 0 {
		t.Fatal("no target")
	}
	// The owner's approval of the right revision, made on an issue of another repository.
	other, err := r.fg.AddRepo(t.Context(), "elsewhere", false)
	if err != nil {
		t.Fatal(err)
	}
	if err = r.fg.SetRepoPermission(t.Context(), other, r.carol.ID, forge.PermWrite); err != nil {
		t.Fatal(err)
	}
	is, err := r.fg.AddIssue(t.Context(), other, r.alice, "t", "b")
	if err != nil {
		t.Fatal(err)
	}
	cmd := loop.Command{Verb: "approve-lights-on", Revision: ts[0].Revision}
	c, err := r.fg.AddComment(t.Context(), other, is.Number, r.carol, "/lightsout approve-lights-on "+ts[0].Revision)
	if err != nil {
		t.Fatal(err)
	}
	loc := authz.Location{
		Scope:   authz.Scope{Kind: authz.ScopeRepo, ID: string(other)},
		Subject: audit.Subject{Kind: audit.SubjectChange, Repo: string(other), ID: is.NodeID},
	}
	issue, err := r.fg.GetIssue(t.Context(), r.repo, pr)
	if err != nil {
		t.Fatal(err)
	}
	var handler loop.ChangeHandler
	for _, v := range r.v.Verbs() {
		if v.Name == "approve-lights-on" {
			handler = v.Handler
		}
	}
	fn, err := handler.HandleChangeCommand(t.Context(), loop.ChangeCommand{
		Comment: c, PR: issue, Command: cmd, Decision: loop.CommentDecision(forgeName, c, loc, authz.OpApproveLightsOn, cmd),
	})
	if err == nil {
		err = r.st.Tx(t.Context(), fn)
	}
	if err == nil {
		t.Fatal("an approval made in another repository was kept")
	}
	if got := r.denialReasons(); len(got) == 0 || got[len(got)-1] != "wrong-place" {
		t.Errorf("denials = %v, want wrong-place", got)
	}
	if r.pendingCount(pr) != 0 {
		t.Error("the approval of another repository is pending evidence")
	}
	r.ticks(3, pr)
	if r.successes(cand) != 0 || r.grants() != 0 {
		t.Errorf("passed on an approval of another repository: %d successes, %d grants", r.successes(cand), r.grants())
	}
}

func TestVerify_DeclarationEditedAfterApprovalNeedsApprovalAgain(t *testing.T) { // CON-8, SEC-10, SEC-11
	t.Parallel()
	for name, edit := range map[string]func(string) string{
		"impact":   func(b string) string { return strings.Replace(b, "what changes", "everything changes", 1) },
		"recovery": func(b string) string { return strings.Replace(b, "revert it", "do nothing", 1) },
	} {
		t.Run(name, func(t *testing.T) {
			t.Parallel()
			r := lightsOnRig(t)
			pr, cand := approvedChange(t, r)
			before := r.targetsOf(pr)
			r.setBody(pr, edit(declaration))
			r.ticks(3, pr)
			if r.successes(cand) != 0 || r.grants() != 0 || r.candidateState(pr, cand) == "intent" || r.candidateState(pr, cand) == "published" {
				t.Fatalf("an edited declaration passed on the earlier approval: state %s, %d grants", r.candidateState(pr, cand), r.grants())
			}
			after := r.targetsOf(pr)
			if len(after) == 0 || len(before) == 0 || after[0].Revision == before[0].Revision {
				t.Errorf("the target's revision did not move with the %s section: %+v then %+v", name, before, after)
			}
			if l := r.labels(pr); len(l) != 1 || l[0] != "needs-authorization" {
				t.Errorf("labels = %v, want needs-authorization", l)
			}
		})
	}
}

func TestVerify_BotApprovalIsDenied(t *testing.T) { // SEC-10, SEC-11
	t.Parallel()
	r := lightsOnRig(t, func(o *rigOpts) { o.files = map[string]string{"CODEOWNERS": "* @botty\n"} })
	bot, err := r.fg.AddActor(t.Context(), "botty", forge.ActorBot)
	if err != nil {
		t.Fatal(err)
	}
	if err = r.fg.SetRepoPermission(t.Context(), r.repo, bot.ID, forge.PermWrite); err != nil {
		t.Fatal(err)
	}
	pr, cand := ready(t, r)
	r.setBody(pr, declaration)
	r.tick(pr)
	ts := r.targetsOf(pr)
	if len(ts) == 0 {
		t.Fatal("no target")
	}
	for _, tg := range ts {
		_ = r.approve(pr, bot, string(tg.Operation), tg.Revision) // a bot that owns the files is still not a person
	}
	r.ticks(3, pr)
	if r.successes(cand) != 0 || r.grants() != 0 || r.pendingCount(pr) != 0 {
		t.Fatalf("a bot's approval counted: %d successes, %d grants, %d pending", r.successes(cand), r.grants(), r.pendingCount(pr))
	}
	if len(r.denialReasons()) == 0 {
		t.Error("the bot's approval was not denied and audited")
	}
}
