// Copyright 2026 The Lightsout Authors
// SPDX-License-Identifier: Apache-2.0

package verify_test

import (
	"log/slog"
	"maps"
	"strconv"
	"strings"
	"testing"
	"time"

	"github.com/elliott-davis/lightsout/internal/authz"
	"github.com/elliott-davis/lightsout/internal/forge"
	"github.com/elliott-davis/lightsout/internal/forge/gittree"
	"github.com/elliott-davis/lightsout/internal/specplan"
	"github.com/elliott-davis/lightsout/internal/verify"
)

// pendingCount is how many approvals the pull request's row holds as pending evidence.
func (r *rig) pendingCount(pr int) int {
	r.t.Helper()
	row, ok := r.prRow(pr)
	if !ok {
		return 0
	}
	var st struct {
		Pending []struct{} `json:"pending"`
	}
	if err := jsonUnmarshal(row.Payload, &st); err != nil {
		r.t.Fatal(err)
	}
	return len(st.Pending)
}

// pushed moves the pull request's head to a new commit with the same changes and a different message.
func (r *rig) pushed(pr int, msg string) string {
	r.t.Helper()
	tree := maps.Clone(r.main)
	maps.Copy(tree, r.changes[pr])
	head := r.commit([]string{r.mainSHA}, tree, msg)
	if err := r.fg.SetPullRequestHead(r.t.Context(), r.repo, pr, head); err != nil {
		r.t.Fatal(err)
	}
	return head
}

// refuseRules makes the rules of the default branch refused (a squash merge method), as an admin changing them would.
func (r *rig) refuseRules() {
	r.t.Helper()
	rules := goodRulesFor(r.fg.FactoryAppID())
	rules.RequiredChecks = append(rules.RequiredChecks, forge.RequiredCheck{Context: "ci", AppID: "15368"})
	rules.MergeMethod = forge.MergeMethodSquash
	if err := r.fg.SetBranchRules(r.t.Context(), r.repo, "main", rules); err != nil {
		r.t.Fatal(err)
	}
}

func (r *rig) commentCount(pr int) int {
	r.t.Helper()
	cs, err := r.fg.ListComments(r.t.Context(), r.repo, pr)
	if err != nil {
		r.t.Fatal(err)
	}
	return len(cs)
}

// ---- 1: had_pass comes from the forge ----

func TestVerify_LaggingMergeObservationIsNotABreach(t *testing.T) { // SEC-2, NFR-4
	memOnly(t, func(t *testing.T, r *rig) {
		t.Helper()
		pr, cand := ready(t, r)
		r.ticks(3, pr)
		if r.candidateState(pr, cand) != "published" || r.successes(cand) != 1 {
			t.Fatalf("setup: state %s, %+v", r.candidateState(pr, cand), r.runs(cand))
		}
		m := forge.ObservedMerge{Repo: r.repo, PR: pr, HeadSHA: r.headOf(pr), MergedCommit: cand, MergedBy: r.carol}
		if err := r.fg.RecordMerge(t.Context(), r.repo, m); err != nil {
			t.Fatal(err)
		}
		// One repository pass sees the group gone and the merge not yet reported: the member looks ejected.
		r.flaky.setHideMerges(true)
		r.clock.Advance(time.Second)
		if err := r.repoPass(); err != nil {
			t.Fatal(err)
		}
		if st := r.candidateState(pr, cand); st != "ejected" {
			t.Fatalf("setup: state %s, want the lagging pass to leave the candidate ejected", st)
		}
		r.flaky.setHideMerges(false)
		r.tick(pr)
		if n := r.auditCount("merge-without-verdict"); n != 0 {
			t.Errorf("a lagging merge observation was a breach: %d records", n)
		}
		if len(r.rec.merges) != 1 || !r.rec.merges[0].HadPass {
			t.Errorf("observer = %+v, want one merge with HadPass true", r.rec.merges)
		}
	})
}

func TestVerify_MergeOfRevokedCandidateIsBreach(t *testing.T) { // SEC-2
	memOnly(t, func(t *testing.T, r *rig) {
		t.Helper()
		pr, cand := ready(t, r)
		r.ticks(3, pr)
		r.advancePolicy()
		r.tick(pr)
		if r.candidateState(pr, cand) != "revoked" || r.latest(cand).Conclusion != forge.ConclusionFailure {
			t.Fatalf("setup: state %s, %+v", r.candidateState(pr, cand), r.runs(cand))
		}
		m := forge.ObservedMerge{Repo: r.repo, PR: pr, HeadSHA: r.headOf(pr), MergedCommit: cand, MergedBy: r.carol}
		if err := r.fg.RecordMerge(t.Context(), r.repo, m); err != nil {
			t.Fatal(err)
		}
		r.tick(pr)
		if n := r.auditCount("merge-without-verdict"); n != 1 {
			t.Errorf("merge-without-verdict records = %d, want 1", n)
		}
		if len(r.rec.merges) != 1 || r.rec.merges[0].HadPass {
			t.Errorf("observer = %+v, want one merge with no pass", r.rec.merges)
		}
	})
}

// ---- 2: an incomplete look prunes nothing ----

func TestVerify_NoReviewsLookKeepsPendingApprovals(t *testing.T) { // CON-8, SEC-10
	t.Parallel()
	r := lightsOnRig(t)
	pr, cand := approvedChange(t, r)
	if r.pendingCount(pr) == 0 {
		t.Fatal("setup: no pending approval")
	}
	comments := r.commentCount(pr)
	// The review source has nothing for one look: the lights-on targets are not known, so no approval is stale.
	r.reviews.mu.Lock()
	r.reviews.none = true
	r.reviews.mu.Unlock()
	r.tick(pr)
	if r.pendingCount(pr) == 0 {
		t.Fatal("a look with no reviews pruned the owner's approvals")
	}
	r.reviews.mu.Lock()
	r.reviews.none = false
	r.reviews.mu.Unlock()
	r.ticks(3, pr)
	if r.successes(cand) != 1 {
		t.Fatalf("the approved change did not pass once the reviews came back: %+v", r.runs(cand))
	}
	if n := r.commentCount(pr); n != comments {
		t.Errorf("comments = %d, was %d: the owner was asked to approve again", n, comments)
	}
}

func TestVerify_NewHeadStillPrunesApprovals(t *testing.T) { // CON-8, SEC-10
	t.Parallel()
	r := lightsOnRig(t)
	pr, _ := approvedChange(t, r)
	if r.pendingCount(pr) == 0 {
		t.Fatal("setup: no pending approval")
	}
	r.pushed(pr, "a push")
	g := r.queue(pr)
	r.passCI(g.Members[0].CandidateSHA)
	r.ticks(2, pr)
	if n := r.pendingCount(pr); n != 0 {
		t.Errorf("pending approvals = %d after a push: an approval of the old head was kept", n)
	}
}

// ---- 3: superseded candidates are retired ----

func TestVerify_RebuildRetiresOldCandidate(t *testing.T) { // PIP-2
	memOnly(t, func(t *testing.T, r *rig) {
		t.Helper()
		p0 := r.addPR(r.alice, map[string]string{"svc/b/one.go": "package b\n"}, false)
		p1 := r.addPR(r.alice, map[string]string{"svc/b/two.go": "package b\n"}, false)
		g := r.queue(p0, p1)
		for _, m := range g.Members {
			r.passCI(m.CandidateSHA)
		}
		r.ticks(6, p0, p1)
		old := g.Members[1].CandidateSHA
		if r.candidateState(p1, old) != "published" {
			t.Fatalf("setup: p1 is %s", r.candidateState(p1, old))
		}
		tree := maps.Clone(r.main)
		maps.Copy(tree, r.changes[p1])
		var es []gittree.Entry
		for p, d := range tree {
			es = append(es, gittree.Entry{Path: p, Mode: gittree.ModeBlob, Data: []byte(d)})
		}
		ng, err := r.fg.EjectMember(t.Context(), r.repo, g.CandidateSHA, p0, [][]gittree.Entry{es})
		if err != nil {
			t.Fatal(err)
		}
		r.tick(p1)
		if st := r.candidateState(p1, old); st == "published" || st == "intent" {
			t.Errorf("the superseded candidate is still %s", st)
		}
		if ng.Members[0].CandidateSHA == old {
			t.Fatal("setup: the candidate was not rebuilt")
		}
	})
}

func TestVerify_ManyRebuildsNeverHitCandidateLimit(t *testing.T) { // PIP-2
	memOnly(t, func(t *testing.T, r *rig) {
		t.Helper()
		pr, cand := ready(t, r)
		for i := range 20 {
			r.ticks(3, pr)
			if r.candidateState(pr, cand) != "published" {
				t.Fatalf("round %d: state %s, %+v", i, r.candidateState(pr, cand), r.runs(cand))
			}
			// The pass is revoked (a revoked candidate is kept), then a push has the queue build a new candidate.
			r.advancePolicy()
			r.tick(pr)
			if r.candidateState(pr, cand) != "revoked" {
				t.Fatalf("round %d: state %s, want revoked", i, r.candidateState(pr, cand))
			}
			r.changes[pr] = map[string]string{"svc/b/new.go": "package b\n// " + strconv.Itoa(i) + "\n"}
			r.pushed(pr, "push "+strconv.Itoa(i))
			cand = r.queue(pr).Members[0].CandidateSHA
			r.passCI(cand)
		}
		r.ticks(3, pr)
		if r.candidateState(pr, cand) != "published" || r.auditCount("verify-blocked") != 0 {
			t.Errorf("after 20 rebuilds: state %s, %d blocks (%+v)", r.candidateState(pr, cand), r.auditCount("verify-blocked"), r.runs(cand))
		}
	})
}

// ---- 4: refused rules revoke ----

func TestVerify_RulesRefusedRevokesPublishedPass(t *testing.T) { // SEC-2
	memOnly(t, func(t *testing.T, r *rig) {
		t.Helper()
		p0 := r.addPR(r.alice, map[string]string{"svc/b/one.go": "package b\n"}, false)
		p1 := r.addPR(r.alice, map[string]string{"svc/b/two.go": "package b\n"}, false)
		g := r.queue(p0, p1)
		c0, c1 := g.Members[0].CandidateSHA, g.Members[1].CandidateSHA
		r.passCI(c0)
		r.passCI(c1)
		r.ticks(6, p0, p1)
		if r.candidateState(p0, c0) != "published" || r.candidateState(p1, c1) != "published" {
			t.Fatalf("setup: %s and %s", r.candidateState(p0, c0), r.candidateState(p1, c1))
		}
		r.refuseRules()
		r.clock.Advance(time.Second)
		if err := r.repoPass(); err != nil {
			t.Fatal(err)
		}
		woken := r.wanted(verify.PRSubject(forgeName, r.repo, p1))
		r.clock.Advance(time.Second)
		if err := r.reread(p0); err != nil {
			t.Fatal(err)
		}
		if r.candidateState(p0, c0) != "revoked" || r.auditCount("verify-pass-revoked") != 1 {
			t.Fatalf("state %s, %d revocation records", r.candidateState(p0, c0), r.auditCount("verify-pass-revoked"))
		}
		if got := r.latest(c0); got.Conclusion != forge.ConclusionFailure || !strings.Contains(got.Output.Summary, "rules-refused") {
			t.Errorf("latest = %+v, want a failure that names rules-refused", got)
		}
		if r.wanted(verify.PRSubject(forgeName, r.repo, p1)) <= woken {
			t.Error("the later member was not woken")
		}
		r.clock.Advance(time.Second)
		if err := r.reread(p1); err != nil {
			t.Fatal(err)
		}
		if r.candidateState(p1, c1) != "revoked" || r.latest(c1).Conclusion != forge.ConclusionFailure {
			t.Errorf("the later member: state %s, latest %+v", r.candidateState(p1, c1), r.latest(c1))
		}
		// A merge of the revoked candidate is a breach: nothing stands behind it.
		m := forge.ObservedMerge{Repo: r.repo, PR: p0, HeadSHA: g.Members[0].HeadSHA, MergedCommit: c0, MergedBy: r.carol}
		if err := r.fg.RecordMerge(t.Context(), r.repo, m); err != nil {
			t.Fatal(err)
		}
		r.tick(p0)
		if n := r.auditCount("merge-without-verdict"); n != 1 {
			t.Errorf("merge-without-verdict records = %d, want 1", n)
		}
	})
}

func TestVerify_LateSuccessAfterRefusalIsSuperseded(t *testing.T) { // SEC-2
	memOnly(t, func(t *testing.T, r *rig) {
		t.Helper()
		r.refuseRules()
		pr, cand := ready(t, r)
		r.ticks(3, pr)
		if r.latest(cand).Conclusion != forge.ConclusionFailure {
			t.Fatalf("setup: %+v", r.runs(cand))
		}
		for range 2 {
			r.injectSuccess(cand)
			r.tick(pr)
			if got := r.latest(cand); got.Conclusion != forge.ConclusionFailure {
				t.Fatalf("a success after the refusal stands: %+v", r.runs(cand))
			}
		}
		n := len(r.runs(cand))
		r.ticks(3, pr)
		if len(r.runs(cand)) != n {
			t.Errorf("a failure that stands was written again: %d runs, was %d", len(r.runs(cand)), n)
		}
	})
}

// ---- 5: halt and dependencies ----

func TestNew_RequiresHaltAndRepos(t *testing.T) { // SEC-6
	t.Parallel()
	r := newRig(t, memStore)
	build := func(mod func(*verify.Deps)) error {
		d := verify.Deps{
			Store: r.st, Forge: r.flaky, Rules: r.fg, Policy: r.pol, Install: r.inst, Plans: r.plans, Proposals: r.props, Reviews: r.reviews,
			Identities: r.fg, Denials: r.denials, Halt: r.halt, Repos: repos{string(r.repo)},
			Clock: func() time.Time { return r.clock.Now().UTC() }, Logger: slog.New(slog.DiscardHandler),
		}
		mod(&d)
		_, err := verify.New(d, verify.Config{
			Forge: forgeName, FactoryAppID: r.fg.FactoryAppID(), FactoryActorID: "wl-factory", TemplateVersion: buildVer,
			Authz: authz.Config{Forge: forgeName, InstallID: installID},
		})
		return err
	}
	if err := build(func(*verify.Deps) {}); err != nil {
		t.Fatalf("a complete set of dependencies: %v", err)
	}
	if err := build(func(d *verify.Deps) { d.Halt = nil }); err == nil {
		t.Error("New accepted a nil halt state: nothing would stop a publish while halted")
	}
	if err := build(func(d *verify.Deps) { d.Repos = nil }); err == nil {
		t.Error("New accepted a nil repository source: RevokeHalted would revoke nothing")
	}
}

func TestVerify_HaltDuringCollectPublishesNothing(t *testing.T) { // SEC-6
	t.Parallel()
	t.Run("publish", func(t *testing.T) {
		memOnly(t, func(t *testing.T, r *rig) {
			t.Helper()
			pr, cand := ready(t, r)
			r.tick(pr) // the intent
			if r.candidateState(pr, cand) != "intent" {
				t.Fatalf("setup: state %s", r.candidateState(pr, cand))
			}
			// The halt comes after the look read the halt state and before it publishes.
			r.halt.armFlip()
			r.tick(pr)
			if r.successes(cand) != 0 || r.candidateState(pr, cand) != "intent" {
				t.Fatalf("a success while halting: state %s, %+v", r.candidateState(pr, cand), r.runs(cand))
			}
			// Control: with no halt the same look publishes.
			r.halt.set(false)
			r.ticks(2, pr)
			if r.successes(cand) != 1 {
				t.Errorf("control: the pass was not published without a halt: %+v", r.runs(cand))
			}
		})
	})
	t.Run("keep a published pass", func(t *testing.T) {
		memOnly(t, func(t *testing.T, r *rig) {
			t.Helper()
			pr, cand := ready(t, r)
			r.ticks(2, pr)
			if r.successes(cand) != 1 {
				t.Fatalf("setup: %+v", r.runs(cand))
			}
			r.injectFailure(cand) // something supersedes the pass; the keep would publish it again
			r.halt.armFlip()
			r.tick(pr)
			if r.successes(cand) != 1 {
				t.Errorf("the pass was published again while halting: %+v", r.runs(cand))
			}
		})
	})
	t.Run("enqueue and admission", func(t *testing.T) {
		memOnly(t, func(t *testing.T, r *rig) {
			t.Helper()
			factory := r.addPR(r.alice, map[string]string{"svc/b/f.go": "package b\n"}, true)
			head := r.headOf(factory)
			r.halt.armFlip()
			r.tick(factory)
			if r.flaky.enqueues != 0 {
				t.Errorf("Enqueue was called %d times while halting", r.flaky.enqueues)
			}
			if r.successes(head) != 0 {
				t.Errorf("the admission wrote a success while halting: %+v", r.runs(head))
			}
			r.halt.set(false)
			r.tick(factory)
			if r.flaky.enqueues != 1 || r.successes(head) != 1 {
				t.Errorf("control: %d enqueues, %d admissions after the resume", r.flaky.enqueues, r.successes(head))
			}
		})
	})
}

// injectFailure writes a failure of the factory's App on the sha, as a later check would.
func (r *rig) injectFailure(sha string) {
	r.t.Helper()
	_, err := r.fg.CreateCheckRun(r.t.Context(), r.repo, forge.CheckRunInput{
		HeadSHA: sha, Name: verify.CheckName, Status: forge.CheckCompleted, Conclusion: forge.ConclusionFailure,
	})
	if err != nil {
		r.t.Fatal(err)
	}
}

// ---- 6: the generation is persisted with the approval ----

func TestVerify_EditAndRestoreAfterUnpersistedApprovalIsStale(t *testing.T) { // CON-8, SEC-10
	t.Parallel()
	r := lightsOnRig(t)
	pr, cand := ready(t, r)
	r.setBody(pr, declaration)
	r.tick(pr) // the row learns this version of the body
	// An edit no look has seen, and the owner approves the revision that edit makes.
	r.setBody(pr, "intro, edited\n\n## Impact\nwhat changes\n\n## Recovery\nrevert it\n")
	targets := r.targetsOf(pr)
	if len(targets) == 0 {
		t.Fatal("no target")
	}
	for _, tg := range targets {
		if err := r.approve(pr, r.carol, "approve-lights-on", tg.Revision); err != nil {
			t.Fatal(err)
		}
	}
	// Two more edits, the last one restoring the text, before any look: the body is not the one the owner approved.
	r.setBody(pr, "intro, edited again\n\n## Impact\nwhat changes\n\n## Recovery\nrevert it\n")
	r.setBody(pr, "intro, edited\n\n## Impact\nwhat changes\n\n## Recovery\nrevert it\n")
	r.ticks(4, pr)
	if r.successes(cand) != 0 || r.grants() != 0 || r.candidateState(pr, cand) == "intent" || r.candidateState(pr, cand) == "published" {
		t.Fatalf("an approval of an earlier edit passed: state %s, %d grants, %+v", r.candidateState(pr, cand), r.grants(), r.runs(cand))
	}
	if l := r.labels(pr); len(l) != 1 || l[0] != "needs-authorization" {
		t.Errorf("labels = %v, want needs-authorization", l)
	}
}

// ---- 7: an invalid plan item is deterministic ----

func TestVerify_InvalidPlanItemBlocks(t *testing.T) { // PIP-1
	memOnly(t, func(t *testing.T, r *rig) {
		t.Helper()
		pr := r.addPR(r.alice, map[string]string{"svc/b/f.go": "package b\n"}, true)
		r.plans.mu.Lock()
		p := r.plans.by[pr]
		p.view.Plan.PRs[0].NonSwitchable = &specplan.Declared{Category: "no-such-category"}
		r.plans.by[pr] = p
		r.plans.mu.Unlock()
		cand := r.queue(pr).Members[0].CandidateSHA
		r.passCI(cand)
		r.ticks(3, pr)
		blocked(t, r, cand, "plan-item-invalid")
		if l := r.labels(pr); len(l) != 1 || l[0] != "blocked" {
			t.Errorf("labels = %v, want blocked", l)
		}
	})
}

// ---- 11: a lagging group listing is not the head's verdict ----

func TestVerify_StaleGroupVerdictNotMirroredOnNewHead(t *testing.T) { // PIP-1
	memOnly(t, func(t *testing.T, r *rig) {
		t.Helper()
		a, g := failedGate(t, r)
		oldHead := g.Members[0].HeadSHA
		r.ticks(2, a)
		if r.latest(oldHead).Conclusion != forge.ConclusionFailure {
			t.Fatalf("setup: the blocked verdict is not on the old head: %+v", r.runs(oldHead))
		}
		// A push, while the group listing still shows the old head.
		r.flaky.freezeGroups(t, r.repo)
		newHead := r.pushed(a, "a push")
		r.tick(a)
		if got := r.latest(newHead); got.Conclusion == forge.ConclusionFailure {
			t.Errorf("the stale group's verdict was mirrored onto the new head: %+v", got)
		}
		r.flaky.thawGroups()
		r.ticks(2, a)
		if got := r.latest(newHead); got.Conclusion != forge.ConclusionSuccess || !strings.Contains(got.Output.Title, "Admitted") {
			t.Errorf("the new head's check = %+v, want the admission", got)
		}
	})
}
