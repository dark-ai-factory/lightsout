// Copyright 2026 The Lightsout Authors
// SPDX-License-Identifier: Apache-2.0

package verify_test

import (
	"context"
	"errors"
	"strings"
	"testing"
	"time"

	"github.com/elliott-davis/lightsout/internal/audit"
	"github.com/elliott-davis/lightsout/internal/authz"
	"github.com/elliott-davis/lightsout/internal/forge"
	"github.com/elliott-davis/lightsout/internal/loop"
	"github.com/elliott-davis/lightsout/internal/store"
	"github.com/elliott-davis/lightsout/internal/verify"
)

// ---- 1: an admission never writes a success on a candidate, whatever the listing says ----

// laggingPoC is the lagging-listing proof of concept: pull request A is queued while the group listing still shows
// nothing, and pull request B's head is A's candidate commit X. It returns B and X, with B not yet looked at.
func laggingPoC(t *testing.T, r *rig, before func()) (b int, x string) {
	t.Helper()
	if err := r.repoPass(); err != nil {
		t.Fatal(err)
	}
	r.noGate = true
	a := r.addPR(r.alice, map[string]string{"svc/b/new.go": "package b\n"}, false)
	r.flaky.freezeGroups(t, r.repo)
	g := r.queue(a)
	x = g.Members[0].CandidateSHA
	if before != nil {
		before()
	}
	r.setRef("refs/heads/work-b", x)
	pb, err := r.fg.AddPullRequest(t.Context(), r.repo, r.alice, r.repo, "refs/heads/work-b", "main")
	if err != nil {
		t.Fatal(err)
	}
	return pb.Number, x
}

func TestVerify_AdmissionRefusesCandidateOfFreshListing(t *testing.T) { // SEC-2, PIP-2
	memOnly(t, func(t *testing.T, r *rig) {
		t.Helper()
		b, x := laggingPoC(t, r, nil)
		// The look's own listing lags, and the fresh one the admission asks for shows the group.
		r.flaky.thawGroups()
		r.flaky.mu.Lock()
		r.flaky.staleCalls = 1
		r.flaky.mu.Unlock()
		if err := r.reread(b); err != nil {
			t.Fatal(err)
		}
		if n := r.successes(x); n != 0 {
			t.Fatalf("a success on the candidate: %+v", r.runs(x))
		}
	})
}

func TestVerify_AdmissionRefusesCandidateOfRow(t *testing.T) { // SEC-2, PIP-2
	memOnly(t, func(t *testing.T, r *rig) {
		t.Helper()
		b, x := laggingPoC(t, r, func() {
			// The repository row learns of the group while the listing the pull request's look uses still lags.
			r.flaky.thawGroups()
			if err := r.repoPass(); err != nil {
				t.Fatal(err)
			}
			r.flaky.freezeGroupsEmpty()
		})
		if err := r.reread(b); err != nil {
			t.Fatal(err)
		}
		if n := r.successes(x); n != 0 {
			t.Fatalf("a success on the candidate: %+v", r.runs(x))
		}
	})
}

func TestVerify_AdmissionRefusesCandidateWithMergeGroupExecution(t *testing.T) { // SEC-2, PIP-2
	memOnly(t, func(t *testing.T, r *rig) {
		t.Helper()
		b, x := laggingPoC(t, r, nil)
		r.addExec(x, "secret-scan", forge.ConclusionSuccess)
		if err := r.reread(b); err != nil {
			t.Fatal(err)
		}
		if n := r.successes(x); n != 0 {
			t.Fatalf("a success on the candidate: %+v", r.runs(x))
		}
	})
}

func TestVerify_AdmissionFailsClosedOnIncompleteExecutions(t *testing.T) { // SEC-2, PIP-2
	memOnly(t, func(t *testing.T, r *rig) {
		t.Helper()
		b, x := laggingPoC(t, r, nil)
		r.flaky.mu.Lock()
		r.flaky.execErr = forge.ErrIncomplete
		r.flaky.mu.Unlock()
		if err := r.reread(b); err != nil {
			t.Fatalf("an incomplete listing is not an error of the look: %v", err)
		}
		if n := r.successes(x); n != 0 {
			t.Fatalf("a success on the candidate: %+v", r.runs(x))
		}
		// Any other failure of the listing fails closed too, and is the look's error.
		r.flaky.mu.Lock()
		r.flaky.execErr = forge.ErrRateLimited
		r.flaky.mu.Unlock()
		if err := r.reread(b); err == nil {
			t.Error("a failed listing of the executions was not an error")
		}
		if n := r.successes(x); n != 0 {
			t.Fatalf("a success on the candidate: %+v", r.runs(x))
		}
	})
}

func TestVerify_AdmissionRefusesCandidateWithVerdictRun(t *testing.T) { // SEC-2, PIP-2
	memOnly(t, func(t *testing.T, r *rig) {
		t.Helper()
		b, x := laggingPoC(t, r, func() {})
		// The verifier wrote a verdict on the commit (it is a candidate), whatever the listings say.
		_, err := r.fg.CreateCheckRun(t.Context(), r.repo, forge.CheckRunInput{
			HeadSHA: x, Name: verify.CheckName, Status: forge.CheckInProgress, Output: verify.Render(verify.Verdict{Disposition: verify.Pending}),
		})
		if err != nil {
			t.Fatal(err)
		}
		if err = r.reread(b); err != nil {
			t.Fatal(err)
		}
		if n := r.successes(x); n != 0 {
			t.Fatalf("a success on the candidate: %+v", r.runs(x))
		}
	})
}

// ---- 2: a comment routed again keeps its area ----

func TestVerify_RedeliveredAreaApprovalDoesNotWedge(t *testing.T) { // SEC-10, CON-8
	t.Parallel()
	r := lightsOnRig(t, func(o *rigOpts) { o.files = map[string]string{"CODEOWNERS": "* @carol\n/svc/a/ @carol\n"} })
	pr, cand := twoAreaPR(t, r)
	ts := r.targetsOf(pr)
	if len(ts) != 2 {
		t.Fatalf("targets = %+v, want two areas", ts)
	}
	rev := ts[0].Revision
	if err := r.approve(pr, r.carol, "approve-lights-on", rev); err != nil { // C1: the first area
		t.Fatal(err)
	}
	c2, err := r.fg.AddComment(t.Context(), r.repo, pr, r.carol, "/lightsout approve-lights-on "+rev)
	if err != nil {
		t.Fatal(err)
	}
	for range 2 { // the same comment is delivered twice
		if _, err = r.route(c2); err != nil {
			t.Fatal(err)
		}
	}
	r.ticks(4, pr)
	if r.successes(cand) != 1 {
		t.Fatalf("both areas approved by two comments, one delivered twice: %+v (%v)", r.runs(cand), r.denialReasons())
	}
	for _, reason := range r.denialReasons() {
		if strings.Contains(reason, "replayed") {
			t.Errorf("a replay was denied: %v", r.denialReasons())
		}
	}
}

// ---- 9: the head is admitted before it is queued ----

func TestVerify_FactoryPullRequestIsAdmittedBeforeItIsEnqueued(t *testing.T) { // PIP-1, INT-14
	memOnly(t, func(t *testing.T, r *rig) {
		t.Helper()
		// A forge that queues a head only when the required check is already green on it.
		r.flaky.mu.Lock()
		r.flaky.enqueueNeedsPass = true
		r.flaky.mu.Unlock()
		pr := r.addPR(r.alice, map[string]string{"svc/b/new.go": "package b\n"}, true)
		r.ticks(2, pr)
		entries, err := r.fg.QueueEntries(t.Context(), r.repo)
		if err != nil {
			t.Fatal(err)
		}
		if len(entries) != 1 || entries[0].PR != pr {
			t.Errorf("queue entries = %+v, want the pull request after its admission", entries)
		}
	})
}

// ---- 3: the rules are read again at the publish ----

func TestVerify_RulesChangedBeforePublishWithdrawsTheIntent(t *testing.T) { // SEC-2, PIP-2
	t.Parallel()
	for name, change := range map[string]func(r *rig){
		"refused": func(r *rig) { r.refuseRules() },
		"same mode, another required check": func(r *rig) {
			rules := goodRulesFor(r.fg.FactoryAppID())
			rules.RequiredChecks = append(rules.RequiredChecks,
				forge.RequiredCheck{Context: "ci", AppID: "15368"}, forge.RequiredCheck{Context: "extra", AppID: "15368"})
			if err := r.fg.SetBranchRules(t.Context(), r.repo, "main", rules); err != nil {
				t.Fatal(err)
			}
		},
	} {
		t.Run(name, func(t *testing.T) {
			memOnly(t, func(t *testing.T, r *rig) {
				t.Helper()
				pr, cand := ready(t, r)
				r.tick(pr) // the intent
				if r.candidateState(pr, cand) != "intent" {
					t.Fatalf("setup: state %s", r.candidateState(pr, cand))
				}
				change(r) // no repository pass runs before the publish
				before := r.wanted(loop.VerifySubject(forgeName, r.repo))
				r.clock.Advance(time.Second)
				if err := r.reread(pr); err != nil {
					t.Fatal(err)
				}
				if n := r.successes(cand); n != 0 {
					t.Fatalf("a success under rules that moved: %+v", r.runs(cand))
				}
				if n := r.auditCount("verify-pass-withdrawn"); n != 1 {
					t.Errorf("verify-pass-withdrawn records = %d, want 1", n)
				}
				if r.wanted(loop.VerifySubject(forgeName, r.repo)) <= before {
					t.Error("the repository pass was not woken")
				}
				if st := r.candidateState(pr, cand); st != "withdrawn" {
					t.Errorf("state = %s, want withdrawn", st)
				}
			})
		})
	}
}

func TestVerify_RulesChangedRevokesAPublishedPass(t *testing.T) { // SEC-2, PIP-2
	memOnly(t, func(t *testing.T, r *rig) {
		t.Helper()
		pr, cand := ready(t, r)
		r.ticks(2, pr)
		if r.candidateState(pr, cand) != "published" || r.successes(cand) != 1 {
			t.Fatalf("setup: state %s, %+v", r.candidateState(pr, cand), r.runs(cand))
		}
		r.refuseRules()
		r.clock.Advance(time.Second)
		if err := r.reread(pr); err != nil {
			t.Fatal(err)
		}
		if r.candidateState(pr, cand) != "revoked" || r.latest(cand).Conclusion != forge.ConclusionFailure {
			t.Errorf("state %s, latest %+v, want the pass revoked", r.candidateState(pr, cand), r.latest(cand))
		}
	})
}

// ---- 6: a block stays a block of the head, whatever path recorded it ----

// readyGroup is a ready change in its merge group of one, with the group and the pull request's head.
func readyGroup(t *testing.T, r *rig) (pr int, cand, head string, g forge.MergeGroup) {
	t.Helper()
	pr, cand = ready(t, r)
	gs, err := r.fg.MergeGroups(t.Context(), r.repo)
	if err != nil || len(gs) != 1 {
		t.Fatalf("setup: %v %v", gs, err)
	}
	return pr, cand, r.headOf(pr), gs[0]
}

func (r *rig) eject(pr int, g forge.MergeGroup) {
	r.t.Helper()
	if _, err := r.fg.EjectMember(r.t.Context(), r.repo, g.CandidateSHA, pr, nil); err != nil {
		r.t.Fatal(err)
	}
}

func TestVerify_BlockAfterIntentStaysBlockedAfterEjection(t *testing.T) { // PIP-1
	memOnly(t, func(t *testing.T, r *rig) {
		t.Helper()
		pr, cand, head, g := readyGroup(t, r)
		r.tick(pr) // the intent
		r.addExecAttempt(cand, "secret-scan", "2", forge.ConclusionFailure)
		r.tick(pr) // the withdraw, with a blocked verdict
		if st := r.candidateState(pr, cand); st != "blocked" {
			t.Fatalf("state = %s, want blocked", st)
		}
		r.eject(pr, g)
		enq := r.flaky.enqueues
		r.ticks(3, pr)
		if got := r.latest(head); got.Conclusion != forge.ConclusionFailure {
			t.Errorf("the head's check = %+v (%+v), want the failure kept", got, r.runs(head))
		}
		if l := r.labels(pr); len(l) != 1 || l[0] != "blocked" {
			t.Errorf("labels = %v, want blocked", l)
		}
		if r.flaky.enqueues != enq {
			t.Errorf("a blocked head was enqueued again: %d calls", r.flaky.enqueues-enq)
		}
	})
}

func TestVerify_PublishedPassRevokedByABlockStaysBlockedAfterEjection(t *testing.T) { // PIP-1
	memOnly(t, func(t *testing.T, r *rig) {
		t.Helper()
		pr, cand, head, g := readyGroup(t, r)
		r.ticks(2, pr)
		if st := r.candidateState(pr, cand); st != "published" {
			t.Fatalf("setup: state = %s", st)
		}
		r.addExecAttempt(cand, "secret-scan", "2", forge.ConclusionFailure)
		r.tick(pr)
		if st := r.candidateState(pr, cand); st != "revoked" {
			t.Fatalf("state = %s, want revoked", st)
		}
		r.eject(pr, g)
		r.ticks(3, pr)
		if got := r.latest(head); got.Conclusion != forge.ConclusionFailure {
			t.Errorf("the head's check = %+v (%+v), want the failure kept", got, r.runs(head))
		}
		if l := r.labels(pr); len(l) != 1 || l[0] != "blocked" {
			t.Errorf("labels = %v, want blocked", l)
		}
	})
}

func TestVerify_RevocationThatIsNotABlockDoesNotBlockTheHead(t *testing.T) { // PIP-1
	memOnly(t, func(t *testing.T, r *rig) {
		t.Helper()
		pr, cand, head, g := readyGroup(t, r)
		r.ticks(2, pr)
		r.advancePolicy() // the verdict is a pass again, under another policy: a revocation, not a block
		r.tick(pr)
		if st := r.candidateState(pr, cand); st != "revoked" {
			t.Fatalf("state = %s, want revoked", st)
		}
		r.eject(pr, g)
		r.ticks(3, pr)
		if l := r.labels(pr); len(l) != 1 || l[0] == "blocked" {
			t.Errorf("labels = %v, the head must not be blocked by a revocation alone", l)
		}
		if r.successes(head) == 0 {
			t.Errorf("the head was not admitted again: %+v", r.runs(head))
		}
	})
}

// ---- 7: a block that rests on the body ends with a body edit ----

func TestVerify_BodyBlockEndsWithABodyEdit(t *testing.T) { // PIP-1
	t.Parallel()
	t.Run("a declaration clears a missing declaration", func(t *testing.T) {
		t.Parallel()
		r := lightsOnRig(t)
		pr := r.addPR(r.dave, map[string]string{"svc/b/new.go": "package b\n"}, false)
		g := r.queue(pr)
		cand := g.Members[0].CandidateSHA
		r.passCI(cand)
		r.ticks(2, pr)
		head := r.headOf(pr)
		if st := r.candidateState(pr, cand); st != "blocked" {
			t.Fatalf("setup: state %s, %+v", st, r.runs(cand))
		}
		if _, err := r.fg.EjectMember(t.Context(), r.repo, g.CandidateSHA, pr, nil); err != nil {
			t.Fatal(err)
		}
		r.ticks(2, pr)
		if got := r.latest(head); got.Conclusion != forge.ConclusionFailure {
			t.Fatalf("setup: the head's check = %+v, want the block kept until the body changes", got)
		}
		r.setBody(pr, declaration)
		r.ticks(3, pr)
		if got := r.latest(head); got.Conclusion == forge.ConclusionFailure {
			t.Errorf("the head's check = %+v, want the block ended by the body edit", got)
		}
		if l := r.labels(pr); len(l) != 1 || l[0] != "admitted" {
			t.Errorf("labels = %v, want admitted", l)
		}
	})
	t.Run("a gate block needs a push", func(t *testing.T) {
		memOnly(t, func(t *testing.T, r *rig) {
			t.Helper()
			r.noGate = true
			pr := r.addPR(r.alice, map[string]string{"svc/b/new.go": "package b\n"}, false)
			g := r.queue(pr)
			cand := g.Members[0].CandidateSHA
			r.passCI(cand)
			r.addExec(cand, "secret-scan", forge.ConclusionFailure)
			r.ticks(2, pr)
			head := r.headOf(pr)
			if st := r.candidateState(pr, cand); st != "blocked" {
				t.Fatalf("setup: state %s", st)
			}
			if _, err := r.fg.EjectMember(t.Context(), r.repo, g.CandidateSHA, pr, nil); err != nil {
				t.Fatal(err)
			}
			r.setBody(pr, declaration)
			r.ticks(3, pr)
			if got := r.latest(head); got.Conclusion != forge.ConclusionFailure {
				t.Errorf("the head's check = %+v, want the gate block kept after a body edit", got)
			}
			if l := r.labels(pr); len(l) != 1 || l[0] != "blocked" {
				t.Errorf("labels = %v, want blocked", l)
			}
		})
	})
}

// ---- 10: an approval is not lost to a look that rewrote the row ----

// approvalHandlerFn plans carol's approval of the pull request's lights-on target and returns the function the loop
// would run in its transaction.
func approvalHandlerFn(t *testing.T, r *rig, pr int) func(context.Context, store.Txn) error {
	t.Helper()
	ts := r.targetsOf(pr)
	if len(ts) != 1 {
		t.Fatalf("targets = %+v, want one", ts)
	}
	body := "/lightsout approve-lights-on " + ts[0].Revision
	c, err := r.fg.AddComment(t.Context(), r.repo, pr, r.carol, body)
	if err != nil {
		t.Fatal(err)
	}
	issue, err := r.fg.GetIssue(t.Context(), r.repo, pr)
	if err != nil {
		t.Fatal(err)
	}
	cmd := loop.Command{Verb: "approve-lights-on", Revision: ts[0].Revision}
	loc := authz.Location{
		Scope:   authz.Scope{Kind: authz.ScopeRepo, ID: string(r.repo)},
		Subject: audit.Subject{Kind: audit.SubjectChange, Repo: string(r.repo), ID: issue.NodeID},
	}
	verbs := r.v.Verbs()
	fn, err := verbs[0].Handler.HandleChangeCommand(t.Context(), loop.ChangeCommand{
		Comment: c, PR: issue, Command: cmd, Decision: loop.CommentDecision(forgeName, c, loc, authz.OpApproveLightsOn, cmd),
	})
	if err != nil {
		t.Fatal(err)
	}
	return fn
}

func lightsOnChange(t *testing.T, r *rig) (pr int, cand string) {
	t.Helper()
	pr = r.addPR(r.dave, map[string]string{"svc/b/new.go": "package b\n"}, false)
	r.setBody(pr, declaration)
	cand = r.queue(pr).Members[0].CandidateSHA
	r.ticks(2, pr) // the required check has not run: the verdict is pending
	return pr, cand
}

func TestVerify_ApprovalSurvivesALookThatRewroteTheRow(t *testing.T) { // CON-8
	t.Parallel()
	r := lightsOnRig(t)
	pr, cand := lightsOnChange(t, r)
	fn := approvalHandlerFn(t, r, pr)
	r.passCI(cand) // the next look moves the verdict, and so the row
	r.clock.Advance(time.Second)
	if err := r.reread(pr); err != nil {
		t.Fatal(err)
	}
	if err := r.st.Tx(t.Context(), fn); err != nil {
		t.Fatalf("the approval was lost to a look of the same content: %v", err)
	}
	if n := r.pendingCount(pr); n != 1 {
		t.Errorf("pending approvals = %d, want 1", n)
	}
}

func TestVerify_ApprovalConflictsWithABodyEdit(t *testing.T) { // CON-8, SEC-10
	t.Parallel()
	r := lightsOnRig(t)
	pr, _ := lightsOnChange(t, r)
	fn := approvalHandlerFn(t, r, pr)
	r.setBody(pr, declaration+"\nmore\n") // the approval was for the old content
	r.clock.Advance(time.Second)
	if err := r.reread(pr); err != nil {
		t.Fatal(err)
	}
	if err := r.st.Tx(t.Context(), fn); !errors.Is(err, store.ErrConflict) {
		t.Fatalf("err = %v, want a conflict: the approval was for another version of the body", err)
	}
	if n := r.pendingCount(pr); n != 0 {
		t.Errorf("pending approvals = %d, want 0", n)
	}
}
