// Copyright 2026 The Lightsout Authors
// SPDX-License-Identifier: Apache-2.0

package verify_test

import (
	"context"
	"errors"
	"maps"
	"slices"
	"strconv"
	"strings"
	"testing"
	"time"

	"github.com/elliott-davis/lightsout/internal/forge"
	"github.com/elliott-davis/lightsout/internal/loop"
	"github.com/elliott-davis/lightsout/internal/specplan"
	"github.com/elliott-davis/lightsout/internal/store"
	"github.com/elliott-davis/lightsout/internal/verify"
)

// wanted is how many times the subject was asked for a re-read.
func (r *rig) wanted(key store.SubjectKey) int64 {
	r.t.Helper()
	var n int64
	err := r.st.Tx(r.t.Context(), func(ctx context.Context, tx store.Txn) error {
		s, gerr := tx.GetSubject(ctx, key)
		if errors.Is(gerr, store.ErrNotFound) {
			return nil
		}
		n = s.Wanted
		return gerr
	})
	if err != nil {
		r.t.Fatal(err)
	}
	return n
}

func (r *rig) headOf(pr int) string {
	r.t.Helper()
	p, err := r.fg.GetPullRequest(r.t.Context(), r.repo, pr)
	if err != nil {
		r.t.Fatal(err)
	}
	return p.HeadSHA
}

func (r *rig) setPolicyError(err error) {
	r.pol.mu.Lock()
	defer r.pol.mu.Unlock()
	r.pol.err = err
}

// injectSuccess writes a success of the factory's App on the sha, as a publish that raced would.
func (r *rig) injectSuccess(sha string) {
	r.t.Helper()
	_, err := r.fg.CreateCheckRun(r.t.Context(), r.repo, forge.CheckRunInput{
		HeadSHA: sha, Name: verify.CheckName, Status: forge.CheckCompleted, Conclusion: forge.ConclusionSuccess,
	})
	if err != nil {
		r.t.Fatal(err)
	}
}

// failedGate is a dark change whose secret scan failed on the candidate, so the verdict is blocked.
func failedGate(t *testing.T, r *rig) (pr int, g forge.MergeGroup) {
	t.Helper()
	r.noGate = true
	pr = r.addPR(r.alice, map[string]string{"svc/b/new.go": "package b\n"}, false)
	g = r.queue(pr)
	cand := g.Members[0].CandidateSHA
	r.passCI(cand)
	r.addExec(cand, "secret-scan", forge.ConclusionFailure)
	return pr, g
}

// ---- 1: success on a candidate ----

func TestVerify_AdmissionNeverWritesSuccessOnCandidate(t *testing.T) { // SEC-2, PIP-2
	memOnly(t, func(t *testing.T, r *rig) {
		t.Helper()
		a, g := failedGate(t, r)
		cand := g.Members[0].CandidateSHA
		r.ticks(2, a)
		if r.latest(cand).Conclusion != forge.ConclusionFailure {
			t.Fatalf("setup: %+v", r.runs(cand))
		}
		// Pull request B's head is the blocked member's candidate commit.
		r.setRef("refs/heads/work-b", cand)
		b, err := r.fg.AddPullRequest(t.Context(), r.repo, r.alice, r.repo, "refs/heads/work-b", "main")
		if err != nil {
			t.Fatal(err)
		}
		r.ticks(3, b.Number, a)
		if got := r.latest(cand); got.Conclusion != forge.ConclusionFailure || r.successes(cand) != 0 {
			t.Fatalf("the admission of B put %+v on the candidate: %+v", got, r.runs(cand))
		}
	})
}

func TestVerify_AdmissionWritesNoSuccessWhileHalted(t *testing.T) { // SEC-6
	memOnly(t, func(t *testing.T, r *rig) {
		t.Helper()
		r.halt.set(true)
		pr := r.addPR(r.alice, map[string]string{"svc/b/new.go": "package b\n"}, false)
		head := r.headOf(pr)
		r.ticks(2, pr)
		if r.successes(head) != 0 {
			t.Fatalf("an admission success while halted: %+v", r.runs(head))
		}
		r.halt.set(false)
		r.ticks(2, pr)
		if r.successes(head) != 1 {
			t.Errorf("the admission after the resume: %+v", r.runs(head))
		}
	})
}

func TestVerify_SuccessOnBlockedCandidateIsSupersededAndMergeIsBreach(t *testing.T) { // SEC-2, PIP-2
	memOnly(t, func(t *testing.T, r *rig) {
		t.Helper()
		a, g := failedGate(t, r)
		cand := g.Members[0].CandidateSHA
		r.ticks(2, a)
		r.injectSuccess(cand)
		if r.latest(cand).Conclusion != forge.ConclusionSuccess {
			t.Fatal("setup: the success did not land")
		}
		r.tick(a)
		if got := r.latest(cand); got.Conclusion != forge.ConclusionFailure {
			t.Fatalf("a success on a blocked candidate stands: %+v", r.runs(cand))
		}
		// A success that lands again is superseded again.
		r.injectSuccess(cand)
		r.tick(a)
		if got := r.latest(cand); got.Conclusion != forge.ConclusionFailure {
			t.Fatalf("a second success stands: %+v", r.runs(cand))
		}
		// A merge of the candidate is a breach: the row never published it.
		m := forge.ObservedMerge{Repo: r.repo, PR: a, HeadSHA: g.Members[0].HeadSHA, MergedCommit: cand, MergedBy: r.carol}
		if err := r.fg.RecordMerge(t.Context(), r.repo, m); err != nil {
			t.Fatal(err)
		}
		r.tick(a)
		if n := r.auditCount("merge-without-verdict"); n != 1 {
			t.Errorf("merge-without-verdict records = %d, want 1", n)
		}
		if len(r.rec.merges) != 1 || r.rec.merges[0].HadPass {
			t.Errorf("observer = %+v, want one merge with no pass", r.rec.merges)
		}
	})
}

func TestVerify_PublishedPassIsPublishedAgainWhenSuperseded(t *testing.T) { // PIP-2
	memOnly(t, func(t *testing.T, r *rig) {
		t.Helper()
		pr, cand := ready(t, r)
		r.ticks(3, pr)
		if r.candidateState(pr, cand) != "published" || r.successes(cand) != 1 {
			t.Fatalf("setup: %s %+v", r.candidateState(pr, cand), r.runs(cand))
		}
		// Something wrote after the pass, as a retrying check or a racing publish would.
		_, err := r.fg.CreateCheckRun(t.Context(), r.repo, forge.CheckRunInput{
			HeadSHA: cand, Name: verify.CheckName, Status: forge.CheckInProgress, Output: verify.AdmissionOutput("Retrying", nil),
		})
		if err != nil {
			t.Fatal(err)
		}
		r.tick(pr)
		if got := r.latest(cand); got.Conclusion != forge.ConclusionSuccess || r.successes(cand) != 2 {
			t.Fatalf("the pass was not published again: %+v", r.runs(cand))
		}
		r.ticks(2, pr)
		if r.successes(cand) != 2 {
			t.Errorf("a pass that stands again is published once more: %d successes", r.successes(cand))
		}
	})
}

// ---- 3 and 4: owner areas ----

const (
	flagOff2 = `{"$schema":"https://flagd.dev/schema/v0/flags.json","flags":{"other-key":{"state":"ENABLED","variants":{"on":true,"off":false},"defaultVariant":"off"}}}`
	flagOn2  = `{"$schema":"https://flagd.dev/schema/v0/flags.json","flags":{"other-key":{"state":"ENABLED","variants":{"on":true,"off":false},"defaultVariant":"on"}}}`
)

// twoAreaPR is a lights-on pull request that changes svc/a (alice's) and svc/b (carol's) files.
func twoAreaPR(t *testing.T, r *rig) (pr int, cand string) {
	t.Helper()
	pr = r.addPR(r.dave, map[string]string{"svc/a/x.go": "package a\n// x\n", "svc/b/y.go": "package b\n// y\n"}, false)
	r.setBody(pr, declaration)
	cand = r.queue(pr).Members[0].CandidateSHA
	r.passCI(cand)
	r.ticks(2, pr)
	return pr, cand
}

func revisionsOfTargets(ts []tgt) []string {
	var out []string
	for _, tg := range ts {
		out = append(out, tg.Revision)
	}
	slices.Sort(out)
	return slices.Compact(out)
}

func TestVerify_TwoOwnerAreasNeedTwoOwners(t *testing.T) { // CON-8, SEC-10
	t.Parallel()
	r := lightsOnRig(t)
	pr, cand := twoAreaPR(t, r)
	ts := r.targetsOf(pr)
	if len(ts) != 2 || ts[0].Revision != ts[1].Revision || slices.Equal(ts[0].Paths, ts[1].Paths) {
		t.Fatalf("targets = %+v, want one per owner area over one revision", ts)
	}
	rev := ts[0].Revision
	if err := r.approve(pr, r.alice, "approve-lights-on", rev); err != nil {
		t.Fatal(err)
	}
	denied := len(r.denialReasons())
	r.ticks(4, pr)
	if r.successes(cand) != 0 || r.labels(pr)[0] != "needs-authorization" {
		t.Fatalf("alice's approval alone passed or mislabeled: labels %v, %+v", r.labels(pr), r.runs(cand))
	}
	if got := len(r.denialReasons()); got != denied {
		t.Errorf("denials went from %d to %d over several re-reads: a denial loop (%v)", denied, got, r.denialReasons())
	}
	// Negative: alice cannot approve carol's area by commenting again.
	_ = r.approve(pr, r.alice, "approve-lights-on", rev)
	r.ticks(3, pr)
	if r.successes(cand) != 0 {
		t.Fatalf("alice's approval stood for carol's area: %+v", r.runs(cand))
	}
	if err := r.approve(pr, r.carol, "approve-lights-on", rev); err != nil {
		t.Fatal(err)
	}
	r.ticks(4, pr)
	if r.successes(cand) != 1 || r.candidateState(pr, cand) != "published" {
		t.Errorf("both owners approved: state %s, %+v (%v)", r.candidateState(pr, cand), r.runs(cand), r.denialReasons())
	}
}

func TestVerify_OwnerOfTwoAreasApprovesEachByCommenting(t *testing.T) { // CON-8, SEC-10
	t.Parallel()
	r := lightsOnRig(t, func(o *rigOpts) { o.files = map[string]string{"CODEOWNERS": "* @carol\n/svc/a/ @carol\n"} })
	pr, cand := twoAreaPR(t, r)
	ts := r.targetsOf(pr)
	if len(ts) != 2 {
		t.Fatalf("targets = %+v, want two areas", ts)
	}
	rev := ts[0].Revision
	if err := r.approve(pr, r.carol, "approve-lights-on", rev); err != nil {
		t.Fatal(err)
	}
	r.ticks(3, pr)
	if r.successes(cand) != 0 {
		t.Fatalf("one comment satisfied two areas: %+v", r.runs(cand))
	}
	if err := r.approve(pr, r.carol, "approve-lights-on", rev); err != nil {
		t.Fatal(err)
	}
	r.ticks(4, pr)
	if r.successes(cand) != 1 {
		t.Errorf("two comments of the owner of both areas did not pass: %+v (%v)", r.runs(cand), r.denialReasons())
	}
}

func TestVerify_SwitchFilesOfSeveralOwnersNeedEachOwner(t *testing.T) { // FLG-2, CON-8
	t.Parallel()
	r := newRig(t, memStore, func(o *rigOpts) {
		o.unaudited, o.rules = false, nil
		o.files = map[string]string{
			"flags/demo.flagd.json": flagOff, "flags2/b.flagd.json": flagOff2, "CODEOWNERS": "* @carol\n/flags/ @alice\n/flags2/ @bob\n",
		}
	})
	pr := r.addPR(r.dave, map[string]string{"flags/demo.flagd.json": flagOn, "flags2/b.flagd.json": flagOn2}, false)
	r.setBody(pr, declaration)
	cand := r.queue(pr).Members[0].CandidateSHA
	r.passCI(cand)
	r.ticks(3, pr)
	ts := r.targetsOf(pr)
	var switchAreas int
	for _, tg := range ts {
		if len(tg.Paths) == 1 && strings.HasSuffix(tg.Paths[0], ".flagd.json") {
			switchAreas++
		}
	}
	if switchAreas < 2 {
		t.Fatalf("targets = %+v, want one switch target per owner", ts)
	}
	revs := revisionsOfTargets(ts)
	for _, rev := range revs {
		if err := r.approve(pr, r.alice, "approve-lights-on", rev); err != nil {
			t.Fatal(err)
		}
	}
	r.ticks(4, pr)
	if r.successes(cand) != 0 {
		t.Fatalf("alice alone passed a change of bob's switch: %+v", r.runs(cand))
	}
	for _, rev := range revs {
		if err := r.approve(pr, r.bob, "approve-lights-on", rev); err != nil {
			t.Fatal(err)
		}
	}
	r.ticks(4, pr)
	if r.successes(cand) != 1 {
		t.Errorf("each owner approved their own: %+v (%v)", r.runs(cand), r.denialReasons())
	}
}

// ---- 5: revoking a group the repository pass has not seen ----

func TestRevokeHalted_GroupTheRepoPassNeverSaw(t *testing.T) { // SEC-6
	memOnly(t, func(t *testing.T, r *rig) {
		t.Helper()
		if err := r.repoPass(); err != nil { // the row says: no groups
			t.Fatal(err)
		}
		pr, cand := ready(t, r)
		for range 4 {
			r.clock.Advance(time.Second)
			if err := r.reread(pr); err != nil {
				t.Fatal(err)
			}
		}
		if r.candidateState(pr, cand) != "published" {
			t.Fatalf("setup: state %s", r.candidateState(pr, cand))
		}
		r.halt.set(true)
		if err := r.v.RevokeHalted(t.Context()); err != nil {
			t.Fatal(err)
		}
		got := r.latest(cand)
		if got.Conclusion != forge.ConclusionFailure || !strings.Contains(got.Output.Summary, "halted") || r.candidateState(pr, cand) != "revoked" {
			t.Errorf("latest %+v, state %s: want a halted failure and a revoked candidate", got, r.candidateState(pr, cand))
		}
	})
}

// ---- 6: a transient error ----

func TestVerify_TransientErrorKeepsPublishedPass(t *testing.T) { // PIP-1
	memOnly(t, func(t *testing.T, r *rig) {
		t.Helper()
		pr, cand := ready(t, r)
		r.ticks(3, pr)
		if r.candidateState(pr, cand) != "published" {
			t.Fatalf("setup: %s", r.candidateState(pr, cand))
		}
		r.setPolicyError(errors.New("the policy store is down"))
		if err := r.reread(pr); err == nil {
			t.Fatal("setup: the re-read did not fail")
		}
		if r.latest(cand).Conclusion != forge.ConclusionSuccess {
			t.Fatalf("a transient error overwrote the published pass: %+v", r.runs(cand))
		}
		r.setPolicyError(nil)
		r.ticks(3, pr)
		if got := r.latest(cand); got.Conclusion != forge.ConclusionSuccess {
			t.Errorf("latest = %+v, want the success", got)
		}
		if l := r.labels(pr); len(l) != 1 || l[0] != "passed" {
			t.Errorf("labels = %v, want passed", l)
		}
	})
}

func TestVerify_TransientErrorKeepsBlock(t *testing.T) { // PIP-1
	memOnly(t, func(t *testing.T, r *rig) {
		t.Helper()
		pr, g := failedGate(t, r)
		cand := g.Members[0].CandidateSHA
		r.ticks(2, pr)
		r.setPolicyError(errors.New("the policy store is down"))
		if err := r.reread(pr); err == nil {
			t.Fatal("setup: the re-read did not fail")
		}
		if got := r.latest(cand); got.Conclusion != forge.ConclusionFailure {
			t.Fatalf("a transient error overwrote the block: %+v", r.runs(cand))
		}
		r.setPolicyError(nil)
		r.ticks(3, pr)
		if got := r.latest(cand); got.Conclusion != forge.ConclusionFailure || r.successes(cand) != 0 {
			t.Errorf("latest = %+v, want the failure", got)
		}
		if l := r.labels(pr); len(l) != 1 || l[0] != "blocked" {
			t.Errorf("labels = %v, want blocked", l)
		}
	})
}

func TestVerify_TransientErrorBeforeAVerdictShowsRetrying(t *testing.T) { // PIP-1
	memOnly(t, func(t *testing.T, r *rig) {
		t.Helper()
		pr, cand := ready(t, r)
		if err := r.repoPass(); err != nil {
			t.Fatal(err)
		}
		r.setPolicyError(errors.New("the policy store is down"))
		if err := r.reread(pr); err == nil {
			t.Fatal("setup: the re-read did not fail")
		}
		got := r.latest(cand)
		if got.Status != forge.CheckInProgress || !strings.Contains(got.Output.Summary, "retrying") {
			t.Fatalf("the candidate's check = %+v, want in progress and retrying", got)
		}
		if l := r.labels(pr); len(l) != 1 || l[0] != "retrying" {
			t.Fatalf("labels = %v, want retrying", l)
		}
		r.setPolicyError(nil)
		r.ticks(3, pr)
		if r.successes(cand) != 1 || r.labels(pr)[0] != "passed" {
			t.Errorf("no recovery: labels %v, %+v", r.labels(pr), r.runs(cand))
		}
	})
}

// ---- 7: ejection ----

func TestVerify_EjectedBlockedFactoryPRStaysBlocked(t *testing.T) { // PIP-1, PIP-2
	memOnly(t, func(t *testing.T, r *rig) {
		t.Helper()
		f := r.addPR(r.alice, map[string]string{"svc/b/f.go": "package b\n"}, true)
		g := r.queue(f) // a factory pull request whose evidence is incomplete is blocked: no oracle source is configured
		cand := g.Members[0].CandidateSHA
		r.passCI(cand)
		r.ticks(3, f)
		if r.candidateState(f, cand) != "blocked" {
			t.Fatalf("setup: state %s, %+v", r.candidateState(f, cand), r.runs(cand))
		}
		head := g.Members[0].HeadSHA
		if _, err := r.fg.EjectMember(t.Context(), r.repo, g.CandidateSHA, f, nil); err != nil {
			t.Fatal(err)
		}
		enq := r.flaky.enqueues
		r.ticks(3, f)
		if r.flaky.enqueues != enq {
			t.Errorf("a blocked head was enqueued again: %d calls", r.flaky.enqueues-enq)
		}
		if got := r.latest(head); got.Conclusion != forge.ConclusionFailure {
			t.Errorf("the head's check = %+v, want the failure kept", got)
		}
		if l := r.labels(f); len(l) != 1 || l[0] != "blocked" || r.candidateState(f, cand) != "blocked" {
			t.Errorf("labels %v, state %s: want blocked", l, r.candidateState(f, cand))
		}
		// A push clears it: the new head is queued.
		tree := maps.Clone(r.main)
		maps.Copy(tree, r.changes[f])
		newHead := r.commit([]string{r.mainSHA}, tree, "change\n\nAssisted-by: test-agent\n\nand more")
		if err := r.fg.SetPullRequestHead(t.Context(), r.repo, f, newHead); err != nil {
			t.Fatal(err)
		}
		r.ticks(2, f)
		if r.flaky.enqueues == enq {
			t.Error("a push did not clear the block: the new head was not enqueued")
		}
		if l := r.labels(f); len(l) != 1 || l[0] == "blocked" {
			t.Errorf("labels = %v after the push", l)
		}
	})
}

func TestVerify_EjectedPendingMemberIsLabeledEjected(t *testing.T) { // PIP-1
	memOnly(t, func(t *testing.T, r *rig) {
		t.Helper()
		r.noGate = true
		pr := r.addPR(r.alice, map[string]string{"svc/b/new.go": "package b\n"}, false)
		g := r.queue(pr)
		cand := g.Members[0].CandidateSHA
		r.addExecAttempt(cand, "secret-scan", "1", forge.ConclusionNone) // still running
		r.passCI(cand)
		r.ticks(2, pr)
		if l := r.labels(pr); len(l) != 1 || l[0] != "pending" {
			t.Fatalf("setup: labels %v", l)
		}
		if _, err := r.fg.EjectMember(t.Context(), r.repo, g.CandidateSHA, pr, nil); err != nil {
			t.Fatal(err)
		}
		r.ticks(2, pr)
		if l := r.labels(pr); len(l) != 1 || l[0] != "ejected" || r.candidateState(pr, cand) != "ejected" {
			t.Errorf("labels %v, state %s: want ejected", r.labels(pr), r.candidateState(pr, cand))
		}
	})
}

// ---- 9: an admission success is no pass ----

func TestVerify_AdmissionSuccessIsNotAPassOnMerge(t *testing.T) { // SEC-2
	memOnly(t, func(t *testing.T, r *rig) {
		t.Helper()
		pr := r.addPR(r.alice, map[string]string{"svc/b/new.go": "package b\n"}, false)
		head := r.headOf(pr)
		r.ticks(2, pr)
		if r.successes(head) != 1 {
			t.Fatalf("setup: the admission success is missing: %+v", r.runs(head))
		}
		m := forge.ObservedMerge{Repo: r.repo, PR: pr, HeadSHA: head, MergedCommit: head, MergedBy: r.carol}
		if err := r.fg.RecordMerge(t.Context(), r.repo, m); err != nil {
			t.Fatal(err)
		}
		r.ticks(2, pr)
		if n := r.auditCount("merge-without-verdict"); n != 1 {
			t.Errorf("merge-without-verdict records = %d, want 1", n)
		}
		if len(r.rec.merges) != 1 || r.rec.merges[0].HadPass {
			t.Errorf("observer = %+v, want one merge with HadPass false", r.rec.merges)
		}
	})
}

// ---- 10: a revoked member wakes the later ones ----

func TestVerify_RevokeWakesLaterMembers(t *testing.T) { // SEC-2
	memOnly(t, func(t *testing.T, r *rig) {
		t.Helper()
		var prs []int
		var cands []string
		for _, name := range []string{"one", "two", "three"} {
			prs = append(prs, r.addPR(r.alice, map[string]string{"svc/b/" + name + ".go": "package b\n"}, false))
		}
		g := r.queue(prs...)
		for _, m := range g.Members {
			r.passCI(m.CandidateSHA)
			cands = append(cands, m.CandidateSHA)
		}
		r.ticks(8, prs...)
		for i := range prs {
			if r.candidateState(prs[i], cands[i]) != "published" {
				t.Fatalf("setup: member %d is %s", i, r.candidateState(prs[i], cands[i]))
			}
		}
		w1, w2 := r.wanted(verify.PRSubject(forgeName, r.repo, prs[1])), r.wanted(verify.PRSubject(forgeName, r.repo, prs[2]))
		r.setBody(prs[0], "a changed description")
		r.clock.Advance(time.Second)
		if err := r.reread(prs[0]); err != nil {
			t.Fatal(err)
		}
		if r.candidateState(prs[0], cands[0]) != "revoked" {
			t.Fatalf("member 0 is %s, want revoked", r.candidateState(prs[0], cands[0]))
		}
		if r.wanted(verify.PRSubject(forgeName, r.repo, prs[1])) <= w1 || r.wanted(verify.PRSubject(forgeName, r.repo, prs[2])) <= w2 {
			t.Fatal("the later members were not woken")
		}
		for _, i := range []int{1, 2} {
			if err := r.reread(prs[i]); err != nil {
				t.Fatal(err)
			}
			if r.candidateState(prs[i], cands[i]) != "revoked" || r.latest(cands[i]).Conclusion != forge.ConclusionFailure {
				t.Errorf("member %d: state %s, latest %+v", i, r.candidateState(prs[i], cands[i]), r.latest(cands[i]))
			}
		}
	})
}

// ---- 11: provenance on a factory branch ----

func TestVerify_AgentBranchWithoutBindingNeedsTrailers(t *testing.T) { // NFR-6
	memOnly(t, func(t *testing.T, r *rig) {
		t.Helper()
		tree := maps.Clone(r.main)
		tree["svc/b/new.go"] = "package b\n"
		sha := r.commit([]string{r.mainSHA}, tree, "a change with no trailer")
		r.setRef("refs/heads/lightsout/k/pr/p1", sha)
		p, err := r.fg.AddPullRequest(t.Context(), r.repo, r.alice, r.repo, "refs/heads/lightsout/k/pr/p1", "main")
		if err != nil {
			t.Fatal(err)
		}
		r.changes[p.Number] = map[string]string{"svc/b/new.go": "package b\n"}
		cand := r.queue(p.Number).Members[0].CandidateSHA // a human enqueues it; no plan binding claims it
		r.passCI(cand)
		r.ticks(3, p.Number)
		blocked(t, r, cand, "provenance-trailer-missing")
		blocked(t, r, cand, "agent-branch-unbound")
	})
}

// A branch of the factory's namespace that no plan binding claims never takes the human route, even with a trailer on
// every commit: nothing says an agent did not write it unbound (P2, INT-5, INT-18, NFR-6).
func TestVerify_AgentBranchWithTrailerButNoBindingIsBlocked(t *testing.T) { // P2, INT-5, INT-18, NFR-6
	memOnly(t, func(t *testing.T, r *rig) {
		t.Helper()
		tree := maps.Clone(r.main)
		tree["svc/b/new.go"] = "package b\n"
		sha := r.commit([]string{r.mainSHA}, tree, "change\n\nAssisted-by: test-agent")
		ref := "refs/heads/" + specplan.BranchName("issue-12", "t1")
		r.setRef(ref, sha)
		p, err := r.fg.AddPullRequest(t.Context(), r.repo, r.alice, r.repo, ref, "main")
		if err != nil {
			t.Fatal(err)
		}
		r.changes[p.Number] = map[string]string{"svc/b/new.go": "package b\n"}
		cand := r.queue(p.Number).Members[0].CandidateSHA
		r.passCI(cand)
		r.ticks(3, p.Number)
		blocked(t, r, cand, "agent-branch-unbound")
	})
}

// ---- 12: the rules or the install move ----

func TestVerify_InstallOrPolicyMovingDuringPublishWithdraws(t *testing.T) { // SEC-10, CON-2
	t.Parallel()
	for name, move := range map[string]func(r *rig){
		"policy":  func(r *rig) { r.advancePolicy() },
		"install": func(r *rig) { r.inst.rev = strings.Repeat("a", 40) },
	} {
		t.Run(name, func(t *testing.T) {
			memOnly(t, func(t *testing.T, r *rig) {
				t.Helper()
				pr, cand := ready(t, r)
				r.tick(pr) // the intent
				if r.candidateState(pr, cand) != "intent" {
					t.Fatalf("setup: %s", r.candidateState(pr, cand))
				}
				// The success is written on the forge, then the world moves before the transaction runs.
				r.flaky.setAfterCreate(func(in forge.CheckRunInput) {
					if in.Conclusion == forge.ConclusionSuccess {
						move(r)
					}
				})
				r.clock.Advance(time.Second)
				err := r.reread(pr)
				r.flaky.setAfterCreate(nil)
				if !errors.Is(err, store.ErrConflict) {
					t.Fatalf("the transaction = %v, want a conflict", err)
				}
				if r.candidateState(pr, cand) == "published" {
					t.Fatal("the row says published after a failed transaction")
				}
				r.tick(pr)
				if got := r.latest(cand); got.Conclusion == forge.ConclusionSuccess || r.candidateState(pr, cand) == "published" {
					t.Errorf("the success stands: latest %+v, state %s", got, r.candidateState(pr, cand))
				}
			})
		})
	}
}

func TestVerify_InstallMovedBetweenIntentAndPublishWithdraws(t *testing.T) { // SEC-10
	memOnly(t, func(t *testing.T, r *rig) {
		t.Helper()
		pr, cand := ready(t, r)
		r.tick(pr)
		r.inst.rev = strings.Repeat("a", 40)
		r.tick(pr)
		if r.successes(cand) != 0 || r.candidateState(pr, cand) == "published" {
			t.Fatalf("published after the install moved: state %s, %+v", r.candidateState(pr, cand), r.runs(cand))
		}
		if n := r.auditCount("verify-pass-withdrawn"); n != 1 {
			t.Errorf("withdrawn records = %d, want 1", n)
		}
	})
}

func TestVerify_RulesChangeWithModeUnchangedGivesNoIntent(t *testing.T) { // SEC-2
	memOnly(t, func(t *testing.T, r *rig) {
		t.Helper()
		pr, cand := ready(t, r)
		if err := r.repoPass(); err != nil {
			t.Fatal(err)
		}
		// Another required check is added: the mode stays dark, the digest moves.
		rules := goodRulesFor(r.fg.FactoryAppID())
		rules.RequiredChecks = append(rules.RequiredChecks,
			forge.RequiredCheck{Context: "ci", AppID: "15368"}, forge.RequiredCheck{Context: "extra", AppID: "15368"})
		if err := r.fg.SetBranchRules(t.Context(), r.repo, "main", rules); err != nil {
			t.Fatal(err)
		}
		before := r.wanted(loop.VerifySubject(forgeName, r.repo))
		r.clock.Advance(time.Second)
		if err := r.reread(pr); err != nil {
			t.Fatal(err)
		}
		if r.candidateState(pr, cand) == "intent" || r.candidateState(pr, cand) == "published" {
			t.Fatalf("an intent was recorded under rules that moved: %s", r.candidateState(pr, cand))
		}
		if r.wanted(loop.VerifySubject(forgeName, r.repo)) <= before {
			t.Error("the repository pass was not woken")
		}
	})
}

// ---- 13: a revoked candidate stays revoked ----

func TestVerify_RevokedCandidateIsNeverPassedAgain(t *testing.T) { // SEC-2, SEC-6
	t.Parallel()
	t.Run("a drift revokes and the cause is restored", func(t *testing.T) {
		memOnly(t, func(t *testing.T, r *rig) {
			t.Helper()
			pr, cand := ready(t, r)
			r.ticks(3, pr)
			if r.successes(cand) != 1 {
				t.Fatalf("setup: %+v", r.runs(cand))
			}
			if _, err := r.fg.AddCheckRun(t.Context(), forge.CheckRun{
				Repo: r.repo, HeadSHA: cand, Name: "ci", ProducerAppID: "15368", Status: forge.CheckInProgress, Started: r.clock.Now().Add(time.Minute),
			}); err != nil {
				t.Fatal(err)
			}
			r.tick(pr)
			if r.candidateState(pr, cand) != "revoked" {
				t.Fatalf("setup: state %s", r.candidateState(pr, cand))
			}
			r.clock.Advance(5 * time.Minute)
			r.passCI(cand) // the cause is gone
			r.ticks(4, pr)
			if r.successes(cand) != 1 || r.latest(cand).Conclusion != forge.ConclusionFailure || r.candidateState(pr, cand) != "revoked" {
				t.Errorf("a revoked candidate passed again: state %s, %+v", r.candidateState(pr, cand), r.runs(cand))
			}
		})
	})
	t.Run("a halt revokes and the installation resumes", func(t *testing.T) {
		memOnly(t, func(t *testing.T, r *rig) {
			t.Helper()
			pr, cand := ready(t, r)
			r.ticks(3, pr)
			r.halt.set(true)
			if err := r.v.RevokeHalted(t.Context()); err != nil {
				t.Fatal(err)
			}
			r.halt.set(false)
			r.ticks(4, pr)
			if r.successes(cand) != 1 || r.latest(cand).Conclusion != forge.ConclusionFailure || r.candidateState(pr, cand) != "revoked" {
				t.Errorf("a revoked candidate passed after the resume: state %s, %+v", r.candidateState(pr, cand), r.runs(cand))
			}
		})
	})
}

// ---- 15: one read of the job executions ----

func TestVerify_JobExecutionsReadOncePerCollection(t *testing.T) { // PIP-2
	memOnly(t, func(t *testing.T, r *rig) {
		t.Helper()
		f := r.addPR(r.alice, map[string]string{"svc/b/f.go": "package b\n"}, true)
		r.queue(f)
		r.flaky.mu.Lock()
		r.flaky.execCalls = 0
		r.flaky.mu.Unlock()
		r.targetsOf(f)
		r.flaky.mu.Lock()
		n := r.flaky.execCalls
		r.flaky.mu.Unlock()
		if n != 1 {
			t.Errorf("ListJobExecutions calls per collection = %d, want 1", n)
		}
	})
}

// ---- 17: the candidate limit ----

func TestVerify_CandidateLimitWritesAndAuditsOnce(t *testing.T) { // PIP-2
	memOnly(t, func(t *testing.T, r *rig) {
		t.Helper()
		// Seventeen members of one group. The last one's row already holds sixteen revoked candidates, and every one of
		// them is a live candidate of the group, so none may be evicted.
		var prs []int
		for i := range 17 {
			prs = append(prs, r.addPR(r.alice, map[string]string{"svc/b/f" + strconv.Itoa(i) + ".go": "package b\n"}, false))
		}
		g := r.queue(prs...)
		pr, cand := prs[16], g.Members[16].CandidateSHA
		r.passCI(cand)
		var cs []string
		for _, m := range g.Members[:16] {
			cs = append(cs, `{"sha":"`+m.CandidateSHA+`","state":"revoked"}`)
		}
		issue, err := r.fg.GetIssue(t.Context(), r.repo, pr)
		if err != nil {
			t.Fatal(err)
		}
		head := r.headOf(pr)
		payload := `{"v":1,"pr":` + strconv.Itoa(pr) + `,"node":"` + issue.NodeID + `","head":"` + head + `","candidates":[` + strings.Join(cs, ",") + `]}`
		err = r.st.Tx(t.Context(), func(ctx context.Context, tx store.Txn) error {
			_, perr := tx.Put(ctx, store.Row{
				Kind: store.KindVerify, ID: string(r.repo) + "/n" + strconv.Itoa(pr), Repo: string(r.repo), CurrentRevision: head,
				SchemaVersion: 1, Payload: []byte(payload),
			}, 0, "")
			return perr
		})
		if err != nil {
			t.Fatal(err)
		}
		if err = r.repoPass(); err != nil {
			t.Fatal(err)
		}
		for range 2 {
			r.clock.Advance(time.Second)
			if err = r.reread(pr); err != nil {
				t.Fatal(err)
			}
		}
		failures := 0
		for _, run := range r.runs(cand) {
			if run.Conclusion == forge.ConclusionFailure {
				failures++
			}
		}
		if failures != 1 || r.successes(cand) != 0 {
			t.Errorf("failures on the 17th candidate = %d, want 1 (%+v)", failures, r.runs(cand))
		}
		if n := r.auditCount("verify-blocked"); n != 1 {
			t.Errorf("verify-blocked records = %d, want 1", n)
		}
	})
}
