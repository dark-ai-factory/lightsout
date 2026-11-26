// Copyright 2026 The Lightsout Authors
// SPDX-License-Identifier: Apache-2.0

package halt_test

import (
	"context"
	"errors"
	"strconv"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/elliott-davis/lightsout/internal/audit"
	"github.com/elliott-davis/lightsout/internal/authz"
	"github.com/elliott-davis/lightsout/internal/forge"
	"github.com/elliott-davis/lightsout/internal/halt"
	"github.com/elliott-davis/lightsout/internal/install"
	"github.com/elliott-davis/lightsout/internal/loop"
	"github.com/elliott-davis/lightsout/internal/quota"
	"github.com/elliott-davis/lightsout/internal/store"
)

var (
	_ loop.Fence  = (*halt.Gate)(nil)
	_ quota.Fence = (*halt.Gate)(nil)
	_ halt.Fencer = (*quota.Scheduler)(nil)
)

func TestVerbs_AreControlVerbsOfHaltAndResume(t *testing.T) { // SEC-6
	t.Parallel()
	r := newRig(t, memStore)
	got := map[string]loop.IssueVerb{}
	for _, v := range r.svc.Verbs() {
		got[v.Name] = v
	}
	if len(got) != 2 || got["halt"].Operation != authz.OpHalt || got["resume"].Operation != authz.OpResume {
		t.Fatalf("verbs = %+v", got)
	}
	for name, v := range got {
		if !v.Control || v.Handler == nil {
			t.Errorf("%s: control %v, handler %v", name, v.Control, v.Handler)
		}
	}
}

func TestHalt_AdminHaltsAndResumes(t *testing.T) { // SEC-6
	t.Parallel()
	r := newRig(t, memStore)
	r0 := r.mustRevision(0)
	c1 := r.command(r.adminA, "halt", r0)
	r.wantState(true, 1)
	gs := r.grants()
	if len(gs) != 1 {
		t.Fatalf("after the halt: %d grants, want 1", len(gs))
	}
	if gs[0].Target != "halt" || gs[0].Subject != (audit.Subject{Kind: audit.SubjectInstall, ID: installID}) {
		t.Errorf("halt grant = target %q subject %+v", gs[0].Target, gs[0].Subject)
	}
	s, rev := r.state()
	if s.By != "fake:"+r.adminA.ID || s.Decision != "fake:issue-comment:"+c1.ID || s.InstallRevision != installRev1 {
		t.Errorf("state after halt = %+v", s)
	}
	if rev != r.mustRevision(1) {
		t.Errorf("current revision %s is not generation 1's", rev)
	}
	r.command(r.adminB, "resume", r.mustRevision(1))
	r.wantState(false, 2)
	gs = r.grants()
	if len(gs) != 2 || gs[1].Target != "resume" || gs[1].Subject.Kind != audit.SubjectInstall || gs[1].Subject.ID != installID {
		t.Fatalf("grants after the resume = %+v", gs)
	}
	if s, _ = r.state(); s.By != "fake:"+r.adminB.ID {
		t.Errorf("By after resume = %q", s.By)
	}
	if n := len(r.denials()); n != 0 {
		t.Errorf("%d denials in a clean halt and resume", n)
	}
}

func TestHalt_NonAdminDeniedAndLogged(t *testing.T) { // SEC-6, SEC-11
	t.Parallel()
	r := newRig(t, memStore)
	c := r.command(r.nobody, "halt", r.mustRevision(0))
	r.wantState(false, 0)
	if n := len(r.grants()); n != 0 {
		t.Errorf("%d grants for a non-admin", n)
	}
	r.wantDenial(0, c, authz.ReasonNoRole)
	s, _ := r.state()
	if s.Decision != "" || s.By != "" {
		t.Errorf("a denied command touched the decision: %+v", s)
	}
	if strings.Contains(r.logs.String(), "no-role") || strings.Contains(r.logs.String(), "/lightsout halt") {
		t.Errorf("the log leaks the denial reason or the comment text:\n%s", r.logs)
	}
}

func TestHalt_RevokedAdminDenied(t *testing.T) { // SEC-6
	t.Parallel()
	r := newRig(t, memStore)
	r.command(r.adminA, "halt", r.mustRevision(0))
	r.wantState(true, 1)
	// Install revision 2 drops adminA and adds adminC.
	r.src.set(r.config(installRev2, r.adminB, r.adminC), nil)
	r1 := r.mustRevision(1)
	before := len(r.denials())
	c := r.command(r.adminA, "resume", r1)
	r.wantDenial(before, c, authz.ReasonNoRole)
	r.wantState(true, 1)
	before = len(r.denials())
	c = r.command(r.adminA, "halt", r1)
	r.wantDenial(before, c, authz.ReasonStale) // a halt while halted: out of state, whoever sends it
	r.wantState(true, 1)
	if n := len(r.grants()); n != 1 {
		t.Fatalf("%d grants, want only the first halt's", n)
	}
	r.command(r.adminC, "resume", r1)
	r.wantState(false, 2)
	if s, _ := r.state(); s.InstallRevision != installRev2 {
		t.Errorf("resume authorized against install revision %q, want %q", s.InstallRevision, installRev2)
	}
}

func TestHalt_ReplayedResumeDeniedAndLogged(t *testing.T) { // SEC-6
	t.Parallel()
	r := newRig(t, memStore)
	r.command(r.adminA, "halt", r.mustRevision(0))
	resume := r.command(r.adminA, "resume", r.mustRevision(1))
	r.wantState(false, 2)
	// A replay after the resume committed: the same comment delivered again.
	before := len(r.denials())
	r.deliver("redelivery", resume)
	r.drain()
	r.wantDenial(before, resume, authz.ReasonStale)
	r.wantState(false, 2)
	// A same-state replay: halted again at generation 3 and the resume's decision ID was already used. The command
	// fits the state and names the right revision, so only Consume stops it.
	r.command(r.adminA, "halt", r.mustRevision(2))
	r.wantState(true, 3)
	grants := len(r.grants())
	c := r.sayOnControl(r.adminB, "/lightsout resume "+r.mustRevision(3))
	r.consume("fake:issue-comment:" + c.ID)
	before = len(r.denials())
	r.deliver("replayed", c)
	r.drain()
	r.wantDenial(before, c, authz.ReasonReplayed)
	r.wantState(true, 3)
	if n := len(r.grants()); n != grants {
		t.Errorf("a replay was granted: %d grants, want %d", n, grants)
	}
}

func TestHalt_ResumeForEarlierHaltIsStale(t *testing.T) { // SEC-6
	t.Parallel()
	r := newRig(t, memStore)
	r.command(r.adminA, "halt", r.mustRevision(0))
	r1 := r.mustRevision(1)
	r.command(r.adminA, "resume", r1)
	r.command(r.adminA, "halt", r.mustRevision(2))
	r.wantState(true, 3)
	before := len(r.denials())
	c := r.command(r.adminB, "resume", r1) // names the first halt
	r.wantDenial(before, c, authz.ReasonStale)
	r.wantState(true, 3)
	r.command(r.adminB, "resume", r.mustRevision(3))
	r.wantState(false, 4)
}

func TestHalt_OutOfStateAuditsAdminAndNonAdmin(t *testing.T) { // SEC-6
	t.Parallel()
	r := newRig(t, memStore)
	r0 := r.mustRevision(0)
	for _, who := range []forge.Actor{r.adminA, r.nobody} {
		before := len(r.denials())
		c := r.command(who, "resume", r0) // running: nothing to resume
		r.wantDenial(before, c, authz.ReasonStale)
		r.wantState(false, 0)
	}
	if n := len(r.grants()); n != 0 {
		t.Fatalf("%d grants while running", n)
	}
	r.command(r.adminA, "halt", r0)
	r1 := r.mustRevision(1)
	grants := len(r.grants())
	for _, who := range []forge.Actor{r.adminA, r.nobody} {
		before := len(r.denials())
		c := r.command(who, "halt", r1) // halted: nothing to halt
		r.wantDenial(before, c, authz.ReasonStale)
		r.wantState(true, 1)
	}
	if n := len(r.grants()); n != grants {
		t.Errorf("a command out of state was granted: %d grants, want %d", n, grants)
	}
}

func TestHalt_CommandOffControlIssueDenied(t *testing.T) { // SEC-6
	t.Parallel()
	r := newRig(t, memStore)
	r0 := r.mustRevision(0)
	other, err := r.fg.AddIssue(t.Context(), r.ctlRepo, r.nobody, "another", "body")
	if err != nil {
		t.Fatal(err)
	}
	moved, err := r.fg.AddIssue(t.Context(), r.appRepo, r.nobody, "moves", "body")
	if err != nil {
		t.Fatal(err)
	}
	if moved, err = r.fg.TransferIssue(t.Context(), r.appRepo, moved.Number, r.ctlRepo); err != nil {
		t.Fatal(err)
	}
	prOps := r.pullRequest(r.ctlRepo)
	prApp := r.pullRequest(r.appRepo)
	for name, at := range map[string]struct {
		repo   forge.RepoID
		number int
	}{
		"another issue in the control repo":  {r.ctlRepo, other.Number},
		"another repo":                       {r.appRepo, r.app.Number},
		"a transferred issue":                {moved.Repo, moved.Number},
		"a pull request on the control repo": {r.ctlRepo, prOps},
		"a pull request on another repo":     {r.appRepo, prApp},
	} {
		before := len(r.denials())
		c := r.say(r.adminA, at.repo, at.number, "/lightsout halt "+r0)
		r.deliver("off-"+c.ID, c)
		r.drain()
		t.Logf("command on %s", name)
		r.wantDenial(before, c, authz.ReasonWrongPlace)
		r.wantState(false, 0)
	}
	if n := len(r.grants()); n != 0 {
		t.Fatalf("%d grants for commands off the control issue", n)
	}
	r.command(r.adminA, "halt", r0) // the control issue itself works
	r.wantState(true, 1)
}

func TestHalt_EditedOrAppCommandDenied(t *testing.T) { // SEC-6, SEC-11
	t.Parallel()
	r := newRig(t, memStore)
	r0 := r.mustRevision(0)
	// Edited after it was posted: the forge says so at execution time.
	edited := r.sayOnControl(r.adminA, "/lightsout halt "+r0)
	if err := r.fg.EditComment(t.Context(), r.ctlRepo, edited.ID, "/lightsout halt "+r0); err != nil {
		t.Fatal(err)
	}
	before := len(r.denials())
	r.deliver("edited", edited)
	r.drain()
	r.wantDenial(before, edited, authz.ReasonEdited)
	// Posted through an app on the admin's behalf.
	viaApp := r.sayOnControl(r.adminA, "/lightsout halt "+r0)
	if err := r.fg.SetCommentViaApp(t.Context(), r.ctlRepo, viaApp.ID, "app-1"); err != nil {
		t.Fatal(err)
	}
	before = len(r.denials())
	r.deliver("via-app", viaApp)
	r.drain()
	r.wantDenial(before, viaApp, authz.ReasonNotAPerson)
	// Authored by an app account.
	appActor, err := r.fg.AddActor(t.Context(), "some-app[bot]", forge.ActorApp)
	if err != nil {
		t.Fatal(err)
	}
	byApp := r.sayOnControl(appActor, "/lightsout halt "+r0)
	before = len(r.denials())
	r.deliver("by-app", byApp)
	r.drain()
	r.wantDenial(before, byApp, authz.ReasonNotAPerson)
	// Authored by a bot account.
	botActor, err := r.fg.AddActor(t.Context(), "some-bot", forge.ActorBot)
	if err != nil {
		t.Fatal(err)
	}
	byBot := r.sayOnControl(botActor, "/lightsout halt "+r0)
	before = len(r.denials())
	r.deliver("by-bot", byBot)
	r.drain()
	r.wantDenial(before, byBot, authz.ReasonNotAPerson)
	r.wantState(false, 0)
	if n := len(r.grants()); n != 0 {
		t.Errorf("%d grants for edited, app or bot commands", n)
	}
}

// A signed hint that names another repository than the comment's own never runs the command (SEC-6, SEC-11): the
// comment is looked up in the hint's repository, is not found there, and nothing acts or is granted.
func TestHalt_HintRepoDisagreesWithCommentDenied(t *testing.T) { // SEC-6 SEC-11
	t.Parallel()
	r := newRig(t, memStore)
	r0 := r.mustRevision(0)
	hintFor := func(c forge.Comment, repo forge.RepoID) forge.EventHint {
		return forge.EventHint{
			Event: "issue_comment", Action: "created", InstallationID: hintInstall, RepositoryID: string(repo),
			Subject: forge.EventSubject{ID: c.ID, Number: strconv.Itoa(c.Issue)},
		}
	}
	// A halt on the control issue whose hint names the app repo, and a halt on the app issue whose hint names the
	// control repo.
	onCtl := r.sayOnControl(r.adminA, "/lightsout halt "+r0)
	onApp := r.say(r.adminA, r.appRepo, r.app.Number, "/lightsout halt "+r0)
	for name, tt := range map[string]struct {
		c    forge.Comment
		repo forge.RepoID
	}{
		"control comment, hint names another repo": {onCtl, r.appRepo},
		"other comment, hint names the control":    {onApp, r.ctlRepo},
	} {
		before := len(r.denials())
		r.deliverHint("hint-"+tt.c.ID, hintFor(tt.c, tt.repo))
		r.drain()
		// The comment is looked up where the hint says, so it is not found: nothing acts and nothing is granted.
		if !strings.Contains(r.logs.String(), "comment_gone") {
			t.Errorf("%s: no comment_gone in the log:\n%s", name, r.logs)
		}
		if n := len(r.denials()); n != before {
			t.Errorf("%s: %d new denials, want none for a comment that was not found", name, n-before)
		}
		r.wantState(false, 0)
	}
	if n := len(r.grants()); n != 0 {
		t.Fatalf("%d grants for commands whose hint disagrees with the comment", n)
	}
}

func TestHalt_InstallMismatchFailsClosed(t *testing.T) { // SEC-6
	t.Parallel()
	r := newRig(t, memStore)
	good := r.src.cfg
	cases := map[string]func(){
		"another install ID": func() {
			r.src.set(installConfigFor(t, "other-inst", installRev1, []string{r.adminA.ID}, string(r.ctlRepo), r.ctl.Number), nil)
		},
		"no config":      func() { r.src.set(nil, nil) },
		"source failure": func() { r.src.set(nil, errors.New("config store down")) },
	}
	gen := uint64(0)
	for _, name := range []string{"another install ID", "no config", "source failure"} {
		cases[name]()
		c := r.sayOnControl(r.adminA, "/lightsout halt "+r.mustRevision(gen))
		r.deliver("m-"+c.ID, c)
		r.drain()
		r.wantState(false, gen)
		if n := len(r.grants()); n != int(gen) {
			t.Fatalf("%s: %d grants, want %d", name, n, gen)
		}
		r.src.set(good, nil)
		r.clock.Advance(time.Hour) // the item was retried, not dead-lettered
		r.drain()
		r.wantState(true, gen+1)
		r.command(r.adminA, "resume", r.mustRevision(gen+1)) // back to running for the next case
		gen += 2
		r.wantState(false, gen)
	}
}

func TestHalt_ConcurrentHalts(t *testing.T) { // SEC-6
	t.Parallel()
	r := newRig(t, memStore)
	r.concurrentHalts()
}

func TestHalt_ConcurrentHalts_PG(t *testing.T) { // SEC-6
	t.Parallel()
	base := needPG(t)
	r := newRig(t, func(t *testing.T, clock func() time.Time) store.Store {
		t.Helper()
		st, _ := openPG(t, base, clock)
		return st
	})
	r.concurrentHalts()
}

// concurrentHalts has three admins post the same halt at once: exactly one grant wins, the others are denied stale.
func (r *rig) concurrentHalts() {
	r.t.Helper()
	r.src.set(r.config(installRev1, r.adminA, r.adminB, r.adminC), nil)
	r0 := r.mustRevision(0)
	for i, who := range []forge.Actor{r.adminA, r.adminB, r.adminC} {
		c := r.sayOnControl(who, "/lightsout halt "+r0)
		r.deliver("c"+string(rune('a'+i)), c)
	}
	var wg sync.WaitGroup
	for range 3 { // several steps race on the three items
		wg.Go(func() {
			if _, err := r.lp.Step(r.t.Context()); err != nil {
				r.t.Error(err)
			}
		})
	}
	wg.Wait()
	for range 5 {
		r.clock.Advance(time.Minute)
		r.drain()
	}
	r.wantState(true, 1)
	if n := len(r.grants()); n != 1 {
		r.t.Fatalf("%d grants for three concurrent halts, want exactly 1", n)
	}
	stale := 0
	denials := r.denials()
	for i := range denials {
		if denials[i].Attrs["denial_reason"] == string(authz.ReasonStale) {
			stale++
		}
	}
	if stale != 2 {
		r.t.Errorf("%d stale denials, want 2", stale)
	}
}

func (r *rig) pullRequest(repo forge.RepoID) int {
	r.t.Helper()
	ctx := r.t.Context()
	base, err := r.fg.ResolveRef(ctx, repo, "refs/heads/main")
	if err != nil {
		r.t.Fatal(err)
	}
	if err = r.fg.SetRef(ctx, repo, "refs/heads/feature", base); err != nil {
		r.t.Fatal(err)
	}
	pr, err := r.fg.AddPullRequest(ctx, repo, r.nobody, repo, "feature", "main")
	if err != nil {
		r.t.Fatal(err)
	}
	return pr.Number
}

func (r *rig) mustRevision(generation uint64) string {
	r.t.Helper()
	// The epoch is the row's own; recompute the revision from it.
	s, _ := r.state()
	rev, err := halt.Revision(installID, s.Epoch, generation)
	if err != nil {
		r.t.Fatal(err)
	}
	return rev
}

func TestHalt_RevokedAdminHaltWhileRunningDenied(t *testing.T) { // SEC-6
	t.Parallel()
	r := newRig(t, memStore)
	r0 := r.mustRevision(0)
	// Install revision 2 drops adminA.
	r.src.set(r.config(installRev2, r.adminB, r.adminC), nil)
	before := len(r.denials())
	c := r.command(r.adminA, "halt", r0)
	r.wantDenial(before, c, authz.ReasonNoRole)
	r.wantState(false, 0)
	if n := len(r.grants()); n != 0 {
		t.Errorf("%d grants for a revoked admin's halt", n)
	}
}

func TestHalt_NonAdminResumeWhileHaltedDenied(t *testing.T) { // SEC-6
	t.Parallel()
	r := newRig(t, memStore)
	r.command(r.adminA, "halt", r.mustRevision(0))
	r.wantState(true, 1)
	before := len(r.denials())
	c := r.command(r.nobody, "resume", r.mustRevision(1))
	r.wantDenial(before, c, authz.ReasonNoRole)
	r.wantState(true, 1)
	if n := len(r.grants()); n != 1 {
		t.Errorf("%d grants, want only the halt's", n)
	}
}

// The repository bucket is skipped only on the control issue: control verbs from many principals elsewhere drain it
// and are then deferred or refused, not audited (SEC-6, SEC-11).
func TestHalt_ControlVerbsOffControlIssueAreRateLimited(t *testing.T) { // SEC-6 SEC-11
	t.Parallel()
	const burst = 3
	r := newRig(t, memStore, func(o *rigOpts) { o.repoBurst = burst })
	var flooders []forge.Actor
	for i := range 3 * burst {
		a, err := r.fg.AddActor(t.Context(), "flooder-"+strconv.Itoa(i), forge.ActorUser)
		if err != nil {
			t.Fatal(err)
		}
		flooders = append(flooders, a)
	}
	rev := r.mustRevision(0)
	for i, a := range flooders {
		c := r.say(a, r.appRepo, r.app.Number, "/lightsout halt "+rev)
		r.deliverHint("off-"+strconv.Itoa(i), forge.EventHint{
			Event: "issue_comment", Action: "created", InstallationID: hintInstall, RepositoryID: string(c.Repo),
			Subject: forge.EventSubject{ID: c.ID, Number: strconv.Itoa(c.Issue)},
		})
	}
	r.drain()
	if n := len(r.denials()); n != burst {
		t.Fatalf("%d audited denials for %d commands off the control issue with a repo burst of %d, want %d", n, len(flooders), burst, burst)
	}
	r.wantState(false, 0)
	if !strings.Contains(r.logs.String(), "command_deferred") {
		t.Errorf("no command_deferred in the log:\n%s", r.logs)
	}
	// On the control issue the same flood is not limited by the control repository's bucket (also a burst of three,
	// and untouched so far), so every command reaches authz and is audited.
	before := len(r.denials())
	for i, a := range flooders {
		c := r.sayOnControl(a, "/lightsout halt "+rev)
		r.deliver("on-"+strconv.Itoa(i), c)
	}
	r.drain()
	if n := len(r.denials()) - before; n != len(flooders) {
		t.Errorf("%d audited denials on the control issue, want %d: the exemption did not apply", n, len(flooders))
	}
}

func TestHalt_ExemptOnlyOnControlIssue(t *testing.T) { // SEC-6 SEC-11
	t.Parallel()
	r := newRig(t, memStore)
	var exempt func(context.Context, forge.Comment) (bool, error)
	for _, v := range r.svc.Verbs() {
		if v.Exempt == nil {
			t.Fatalf("verb %s has no Exempt", v.Name)
		}
		exempt = v.Exempt
	}
	other, err := r.fg.AddIssue(t.Context(), r.ctlRepo, r.nobody, "other", "body")
	if err != nil {
		t.Fatal(err)
	}
	tests := []struct {
		name string
		c    forge.Comment
		want bool
	}{
		{"control issue", forge.Comment{Repo: r.ctlRepo, Issue: r.ctl.Number}, true},
		{"another issue in the control repo", forge.Comment{Repo: r.ctlRepo, Issue: other.Number}, false},
		{"the control number in another repo", forge.Comment{Repo: r.appRepo, Issue: r.ctl.Number}, false},
	}
	for _, tt := range tests {
		got, err := exempt(t.Context(), tt.c)
		if err != nil || got != tt.want {
			t.Errorf("%s: exempt = %v, %v, want %v, nil", tt.name, got, err, tt.want)
		}
	}
	// A valid config with no control issue is not an error: nothing is exempt.
	r.src.set(installConfigNoHalt(t, []string{r.adminA.ID}), nil)
	if got, err := exempt(t.Context(), forge.Comment{Repo: r.ctlRepo, Issue: r.ctl.Number}); err != nil || got {
		t.Errorf("no control issue: exempt = %v, %v, want false, nil", got, err)
	}
	for name, cfg := range map[string]*install.Config{"no config": nil, "another install": installConfigFor(t, "other-inst", installRev1, []string{r.adminA.ID}, string(r.ctlRepo), r.ctl.Number)} {
		r.src.set(cfg, nil)
		if got, err := exempt(t.Context(), forge.Comment{Repo: r.ctlRepo, Issue: r.ctl.Number}); err == nil || got {
			t.Errorf("%s: exempt = %v, %v, want false and an error (fail closed)", name, got, err)
		}
	}
	r.src.set(nil, errors.New("config store down"))
	if got, err := exempt(t.Context(), forge.Comment{Repo: r.ctlRepo, Issue: r.ctl.Number}); err == nil || got {
		t.Errorf("unreadable config: exempt = %v, %v, want false and an error", got, err)
	}
}
