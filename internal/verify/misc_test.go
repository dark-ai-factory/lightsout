// Copyright 2026 The Lightsout Authors
// SPDX-License-Identifier: Apache-2.0

package verify_test

import (
	"context"
	"errors"
	"slices"
	"strconv"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/elliott-davis/lightsout/internal/audit"
	"github.com/elliott-davis/lightsout/internal/forge"
	"github.com/elliott-davis/lightsout/internal/loop"
	"github.com/elliott-davis/lightsout/internal/store"
	"github.com/elliott-davis/lightsout/internal/verify"
)

// failingStore refuses every transaction, as a store that cannot append would.
type failingStore struct{ store.Store }

func (failingStore) Tx(context.Context, func(context.Context, store.Txn) error) error {
	return errors.New("the store is down")
}

type countingRules struct {
	n     atomic.Int32
	check func()
}

func (c *countingRules) BranchRules(context.Context, forge.RepoID, string) (forge.BranchRules, error) {
	c.n.Add(1)
	if c.check != nil {
		c.check()
	}
	return forge.BranchRules{Complete: true}, nil
}

func TestAuditedRules_AuditsEveryReadBeforeIt(t *testing.T) { // SEC-2, #25
	memOnly(t, func(t *testing.T, r *rig) {
		t.Helper()
		inner := &countingRules{}
		inner.check = func() {
			if r.auditCount("ruleset-auditor:branch-rules") != int(inner.n.Load()) {
				t.Errorf("read %d began with %d audit records", inner.n.Load(), r.auditCount("ruleset-auditor:branch-rules"))
			}
		}
		a := verify.NewAuditedRules(r.st, inner, "wl-factory", buildVer)
		for range 3 {
			if _, err := a.BranchRules(t.Context(), r.repo, "main"); err != nil {
				t.Fatal(err)
			}
		}
		if inner.n.Load() != 3 || r.auditCount("ruleset-auditor:branch-rules") != 3 {
			t.Fatalf("%d reads, %d records", inner.n.Load(), r.auditCount("ruleset-auditor:branch-rules"))
		}
		for _, e := range r.entries() {
			if e.Target == "ruleset-auditor:branch-rules" && (e.Subject.Kind != audit.SubjectRepo || e.Subject.ID != "main" || e.Action != audit.ActionPrivilegedRead) {
				t.Errorf("record = %+v, want a privileged read of the repo branch", e)
			}
		}
		// An append that fails means no read.
		down := verify.NewAuditedRules(failingStore{r.st}, inner, "wl-factory", buildVer)
		if _, err := down.BranchRules(t.Context(), r.repo, "main"); err == nil || inner.n.Load() != 3 {
			t.Errorf("a read was made without its audit record: err %v, reads %d", err, inner.n.Load())
		}
	})
}

func TestVerify_MergeObservationNotifiesIntake(t *testing.T) { // #96
	memOnly(t, func(t *testing.T, r *rig) {
		t.Helper()
		pr := r.addPR(r.alice, map[string]string{"svc/b/f.go": "package b\n"}, true)
		cand := r.queue(pr).Members[0].CandidateSHA
		r.tick() // the first repository pass: merges before it are baseline history
		r.clock.Advance(time.Second)
		head, _ := r.fg.GetPullRequest(t.Context(), r.repo, pr)
		if err := r.fg.RecordMerge(t.Context(), r.repo, forge.ObservedMerge{Repo: r.repo, PR: pr, HeadSHA: head.HeadSHA, MergedCommit: cand, MergedBy: r.carol}); err != nil {
			t.Fatal(err)
		}
		r.tick(pr)
		if len(r.rec.merges) != 1 || r.rec.merges[0].Feature != "I_node12" || r.rec.merges[0].FeatureNumber != 12 || r.rec.merges[0].PlanPR == "" {
			t.Fatalf("observed = %+v, want the feature of the merged pull request", r.rec.merges)
		}
		// The intake issue subject was woken.
		var wanted int64
		err := r.st.Tx(t.Context(), func(ctx context.Context, tx store.Txn) error {
			s, gerr := tx.GetSubject(ctx, loop.IssueSubject(forgeName, r.repo, 12))
			wanted = s.Wanted
			return gerr
		})
		if err != nil || wanted == 0 {
			t.Errorf("the feature issue subject: wanted %d, err %v", wanted, err)
		}
	})
}

func TestVerify_RunCompletionObserved(t *testing.T) { // #115
	memOnly(t, func(t *testing.T, r *rig) {
		t.Helper()
		r.noGate = true
		pr := r.addPR(r.alice, map[string]string{"svc/b/new.go": "package b\n"}, false)
		cand := r.queue(pr).Members[0].CandidateSHA
		r.addExecAttempt(cand, "secret-scan", "1", forge.ConclusionNone)
		r.ticks(2, pr)
		if len(r.rec.runs) != 0 {
			t.Fatalf("a run reported while the gate is pending: %+v", r.rec.runs)
		}
		r.addExecAttempt(cand, "secret-scan", "2", forge.ConclusionSuccess)
		r.ticks(3, pr)
		if len(r.rec.runs) != 1 || r.rec.runs[0].CandidateSHA != cand || r.rec.runs[0].RunAttempt != "2" {
			t.Fatalf("runs = %+v, want one completion of attempt 2", r.rec.runs)
		}
	})
}

func TestVerify_CandidateFeatureSet(t *testing.T) { // #120
	memOnly(t, func(t *testing.T, r *rig) {
		t.Helper()
		p0 := r.addPR(r.alice, map[string]string{"svc/b/one.go": "package b\n"}, true)
		p1 := r.addPR(r.alice, map[string]string{"svc/b/two.go": "package b\n"}, true)
		p2 := r.addPR(r.alice, map[string]string{"svc/b/three.go": "package b\n"}, false)
		r.plans.mu.Lock()
		v := r.plans.by[p1]
		v.view.Node, v.view.Number = "I_node13", 13
		r.plans.by[p1] = v
		r.plans.mu.Unlock()
		g := r.queue(p0, p1, p2)
		want := map[int][]string{0: {"I_node12"}, 1: {"I_node12", "I_node13"}, 2: {"I_node12", "I_node13"}}
		for i, m := range g.Members {
			got, err := r.v.CandidateFeatures(t.Context(), r.repo, m.PR, m.CandidateSHA)
			if err != nil {
				t.Fatal(err)
			}
			if !slices.Equal(got, want[i]) {
				t.Errorf("member %d features = %v, want %v", i, got, want[i])
			}
		}
		if got, _ := r.v.CandidateFeatures(t.Context(), r.repo, p0, "0000000000000000000000000000000000000000"); len(got) != 0 {
			t.Errorf("an unknown candidate has features %v", got)
		}
	})
}

func TestVerify_GatePendingTimeoutBlocksAndAudits(t *testing.T) { // PIP-2
	memOnly(t, func(t *testing.T, r *rig) {
		t.Helper()
		r.noGate = true
		pr := r.addPR(r.alice, map[string]string{"svc/b/new.go": "package b\n"}, false)
		cand := r.queue(pr).Members[0].CandidateSHA
		r.passCI(cand)
		r.addExecAttempt(cand, "secret-scan", "1", forge.ConclusionNone)
		r.ticks(2, pr)
		if r.latest(cand).Conclusion == forge.ConclusionFailure {
			t.Fatalf("blocked before the timeout: %+v", r.latest(cand))
		}
		r.clock.Advance(3 * time.Hour)
		r.ticks(2, pr)
		blocked(t, r, cand, "gate-pending-timeout")
		if n := r.auditCount("gate-pending-timeout"); n != 1 {
			t.Errorf("gate-pending-timeout records = %d, want 1", n)
		}
	})
}

func TestVerify_RepoPassFansOutAllMembers(t *testing.T) { // PIP-1
	memOnly(t, func(t *testing.T, r *rig) {
		t.Helper()
		var all []int
		for i := range 10 {
			all = append(all, r.addPR(r.alice, map[string]string{"svc/b/f" + strconv.Itoa(i) + ".go": "package b\n"}, false))
		}
		r.queue(all[:5]...)
		r.queue(all[5:]...)
		if err := r.repoPass(); err != nil {
			t.Fatal(err)
		}
		err := r.st.Tx(t.Context(), func(ctx context.Context, tx store.Txn) error {
			for _, n := range all {
				s, gerr := tx.GetSubject(ctx, verify.PRSubject(forgeName, r.repo, n))
				if gerr != nil || s.Wanted == 0 {
					t.Errorf("pull request %d was not woken: %v", n, gerr)
				}
			}
			return nil
		})
		if err != nil {
			t.Fatal(err)
		}
	})
}

func TestVerifyPG_ConcurrentRepoAndPRPassesComplete(t *testing.T) { // PIP-2, NFR-5
	t.Parallel()
	forEachStore(t, func(t *testing.T, mk storeMaker) {
		t.Helper()
		r, pr, cand := runConcurrentPasses(t, mk)
		if r.successes(cand) != 1 {
			t.Errorf("did not converge to one pass: %+v", r.runs(cand))
		}
		requirePublishedSuccessLatest(t, r, pr, cand)
	})
}

// TestVerifyPG_OverlappingRereadsOfOnePRConvergeOnThePublishedPass keeps the overlap deterministic. The loop does
// not schedule overlapping re-reads of one subject in normal operation, but one can remain (a lease taken over while
// a forge write is in flight). Here a stale re-read's in-progress verdict lands on the candidate right after the
// success is written, as that overlap would. The next looks must publish the pass again, once and no more, because a
// later run never stands (docs/design/verify.md). It covers only the direction where the verdict is still a pass;
// the worsening direction (a stale success after a withdraw or revoke) is WI-18ab
// (https://github.com/elliott-davis/lightsout/issues/152). Related: TestVerify_PublishedPassIsPublishedAgainWhenSuperseded.
func TestVerifyPG_OverlappingRereadsOfOnePRConvergeOnThePublishedPass(t *testing.T) { // PIP-2, NFR-5
	t.Parallel()
	forEachStore(t, func(t *testing.T, mk storeMaker) {
		t.Helper()
		r := newRig(t, mk)
		pr, cand := ready(t, r)
		var once sync.Once
		r.flaky.setAfterCreate(func(in forge.CheckRunInput) {
			if in.HeadSHA != cand || in.Conclusion != forge.ConclusionSuccess {
				return
			}
			// The hook runs outside the wrapper's lock; write through the underlying forge, as a stale re-read would.
			once.Do(func() {
				_, err := r.fg.CreateCheckRun(t.Context(), r.repo, forge.CheckRunInput{
					HeadSHA: cand, Name: verify.CheckName, Status: forge.CheckInProgress, Output: verify.AdmissionOutput("Stale verdict", nil),
				})
				if err != nil {
					t.Errorf("write the overlapping verdict: %v", err)
				}
			})
		})
		r.ticks(2, pr) // the intent, then the publish
		if l := r.latest(cand); l.Status != forge.CheckInProgress || r.successes(cand) != 1 {
			t.Fatalf("the overlap did not happen: %+v", r.runs(cand))
		}
		r.ticks(3, pr)
		requirePublishedSuccessLatest(t, r, pr, cand)
		if n := r.successes(cand); n != 2 {
			t.Errorf("successes = %d, want exactly one republish: %+v", n, r.runs(cand))
		}
	})
}

// runConcurrentPasses sets up a ready candidate with a declaration, then runs three repository passes and three
// re-reads of its pull request concurrently with the approvals, and ticks the loop until it settles. It fails the
// test on any pass error.
func runConcurrentPasses(t *testing.T, mk storeMaker) (r *rig, pr int, cand string) {
	t.Helper()
	r = newRig(t, mk, func(o *rigOpts) { o.unaudited, o.rules = true, lightsOnRules })
	pr, cand = ready(t, r)
	r.setBody(pr, declaration)
	r.tick(pr)
	var wg sync.WaitGroup
	errs := make(chan error, 64)
	retry := func(fn func() error) {
		defer wg.Done()
		for range 40 {
			err := fn()
			if err == nil || (!errors.Is(err, store.ErrConflict) && !errors.Is(err, store.ErrRetry)) {
				if err != nil {
					errs <- err
				}
				return
			}
		}
		errs <- errors.New("never committed")
	}
	for _, tg := range r.targetsOf(pr) {
		wg.Add(1)
		go retry(func() error { return r.approve(pr, r.carol, "approve-lights-on", tg.Revision) })
	}
	for range 3 {
		wg.Add(2)
		go retry(r.loopRepoPass)
		go retry(func() error { return r.loopReread(pr) })
	}
	wg.Wait()
	close(errs)
	for err := range errs {
		t.Errorf("a concurrent pass failed: %v", err)
	}
	r.ticks(3, pr)
	return r, pr, cand
}

// requirePublishedSuccessLatest asserts that the latest run of the candidate is the completed success and that the
// candidate is published.
func requirePublishedSuccessLatest(t *testing.T, r *rig, pr int, cand string) {
	t.Helper()
	if l := r.latest(cand); l.Status != forge.CheckCompleted || l.Conclusion != forge.ConclusionSuccess {
		t.Errorf("latest run is not the published success: %+v", r.runs(cand))
	}
	if st := r.candidateState(pr, cand); st != "published" {
		t.Errorf("candidate state = %q, want published; runs %+v", st, r.runs(cand))
	}
}
