// Copyright 2026 The Lightsout Authors
// SPDX-License-Identifier: Apache-2.0

package activation_test

import (
	"context"
	"errors"
	"os"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/elliott-davis/lightsout/internal/activation"
	"github.com/elliott-davis/lightsout/internal/forge"
	"github.com/elliott-davis/lightsout/internal/forge/gittree"
	"github.com/elliott-davis/lightsout/internal/store"
)

// approvedProposal bootstraps generation 1, then approves an edit of svc-a's contract. It returns the pull request,
// its head and the tree the approved merge would produce.
func approvedProposal(t *testing.T, r *rig) (pr int, head string, tree map[string]string) {
	t.Helper()
	r.bootstrap()
	tree = r.edit(map[string]*string{"svc-a/.factory.yaml": lint()})
	pr, head = r.pr(r.carol, tree)
	r.approveArea(pr, r.alice, "svc-a/.factory.yaml")
	if err := r.approve(pr, head); err != nil {
		t.Fatalf("Approve: %v", err)
	}
	return pr, head, tree
}

// Nothing is adopted for a merge of a head that was not approved, and nothing is written. CON-6.
func TestObserve_MergeOfUnapprovedHeadAdoptsNothing_CON6(t *testing.T) {
	t.Parallel()
	forEachStore(t, func(t *testing.T, mk storeMaker) {
		t.Helper()
		t.Run("head moved after approval", func(t *testing.T) {
			r := newRig(t, mk)
			pr, _, _ := approvedProposal(t, r)
			tree2 := r.edit(map[string]*string{"svc-a/.factory.yaml": s(contractYAML(withGates(verifyGate("lint", true))))})
			head2 := r.commit(r.mainSHA(), tree2)
			if err := r.fg.SetPullRequestHead(t.Context(), r.repo, pr, head2); err != nil {
				t.Fatal(err)
			}
			before, _ := r.repoRow()
			m := r.merge(pr, head2, tree2)
			err := r.observe(m)
			if blockedReason(err) != activation.ReasonUnapprovedHead {
				t.Fatalf("Observe = %v, want unapproved-head", err)
			}
			after, _ := r.repoRow()
			if after.Version != before.Version || after.CurrentRevision != before.CurrentRevision {
				t.Error("the repo row changed")
			}
			// An error is handled once: Observe returns it and the caller logs it.
			if strings.Contains(r.logs.String(), "merge_not_adopted") || strings.Contains(r.logs.String(), "svc-a") {
				t.Errorf("Observe logged a blocked outcome it also returned, or leaked repository text:\n%s", r.logs.String())
			}
		})
		t.Run("never approved", func(t *testing.T) {
			r := newRig(t, mk)
			r.bootstrap()
			tree := r.edit(map[string]*string{"svc-a/.factory.yaml": lint()})
			pr, head := r.pr(r.carol, tree)
			if err := r.observe(r.merge(pr, head, tree)); blockedReason(err) != activation.ReasonNotApproved {
				t.Fatalf("Observe with no change row = %v, want not-approved", err)
			}
		})
		t.Run("collecting only", func(t *testing.T) {
			// A proposal that only collects approvals is not approved either.
			r := newRig(t, mk)
			r.bootstrap()
			tree2 := r.edit(map[string]*string{"svc-a/.factory.yaml": s(contractYAML(withGates(verifyGate("lint", true))))})
			pr2, head2 := r.pr(r.carol, tree2)
			r.approveArea(pr2, r.alice, "svc-a/.factory.yaml")
			if err := r.observe(r.merge(pr2, head2, tree2)); blockedReason(err) != activation.ReasonNotApproved {
				t.Fatalf("Observe of a collecting proposal = %v, want not-approved", err)
			}
		})
	})
}

// Delivering the same observation twice activates once. CON-6, CON-2.
func TestObserve_TwiceActivatesOnce_CON6(t *testing.T) {
	t.Parallel()
	forEachStore(t, func(t *testing.T, mk storeMaker) {
		t.Helper()
		r := newRig(t, mk)
		pr, head, tree := approvedProposal(t, r)
		m := r.merge(pr, head, tree)
		if err := r.observe(m); err != nil {
			t.Fatal(err)
		}
		row, _ := r.repoRow()
		if err := r.observe(m); err != nil {
			t.Fatalf("second delivery: %v", err)
		}
		again, _ := r.repoRow()
		if again.Version != row.Version || decode[policyPayload](t, again).Generation != 2 {
			t.Errorf("second delivery changed the repo row: %+v", again)
		}
		if n := len(r.transitions("activated")); n != 2 { // the bootstrap and this one
			t.Errorf("activation records = %d, want 2", n)
		}
	})
}

// Two deliveries of one observation, both built before either commits and run concurrently, activate once.
// CON-6, CON-2. The two run without forced overlap, so on PostgreSQL this passes most of the time even without the
// change-row lock; TestObserve_DuplicateDeliveryWaitsForWinner_CON6 is the test that reliably pins that race (#82).
func TestObserve_ConcurrentDeliveriesActivateOnce_CON6(t *testing.T) {
	t.Parallel()
	forEachStore(t, func(t *testing.T, mk storeMaker) {
		t.Helper()
		r := newRig(t, mk)
		pr, head, tree := approvedProposal(t, r)
		m := r.merge(pr, head, tree)
		activated := len(r.transitions("activated"))
		var fns [2]func() error
		for i := range fns {
			fn, err := r.act.Observe(t.Context(), r.repo, m)
			if err != nil {
				t.Fatal(err)
			}
			fns[i] = func() error { return r.st.Tx(t.Context(), fn) }
		}
		var (
			wg   sync.WaitGroup
			errs [2]error
		)
		for i := range fns {
			wg.Add(1)
			go func() {
				defer wg.Done()
				errs[i] = fns[i]()
			}()
		}
		wg.Wait()
		for i, err := range errs {
			if err != nil {
				t.Errorf("delivery %d: %v", i, err)
			}
		}
		if got := len(r.transitions("activated")) - activated; got != 1 {
			t.Errorf("activation records = %d, want 1", got)
		}
		if row, _ := r.repoRow(); row.CurrentRevision != m.MergedCommit || decode[policyPayload](t, row).Generation != 2 {
			t.Errorf("repo row = %+v", row)
		}
	})
}

// hookTxn runs hook once, after the first read of a row of kind.
type hookTxn struct {
	store.Txn
	kind store.Kind
	once sync.Once
	hook func()
}

func (h *hookTxn) after(k store.Kind) {
	if k == h.kind {
		h.once.Do(h.hook)
	}
}

func (h *hookTxn) Get(ctx context.Context, k store.Kind, id string) (store.Row, error) {
	row, err := h.Txn.Get(ctx, k, id)
	h.after(k)
	return row, err
}

func (h *hookTxn) GetForShare(ctx context.Context, k store.Kind, id string) (store.Row, error) {
	row, err := h.Txn.GetForShare(ctx, k, id)
	h.after(k)
	return row, err
}

func (h *hookTxn) GetForUpdate(ctx context.Context, k store.Kind, id string) (store.Row, error) {
	row, err := h.Txn.GetForUpdate(ctx, k, id)
	h.after(k)
	return row, err
}

// A second delivery that overlaps the first waits for the first and is then a no-op: never stale-base, never a
// conflict. PostgreSQL only, as the memory store runs transactions one at a time. CON-6, CON-2, NFR-5
//
// The change row is read FOR UPDATE, so under the fix delivery B blocks on that lock and returns a no-op without ever
// reading the repo row. In every subtest the wait therefore ends through awaitLockWaiter, and the hook fires, if at
// all, only after A commits. The two hook points pin the two failure modes of an unlocked change-row read and act as
// regression guards: B paused after reading the change row sees the repo row A moved (stale-base), and B paused
// after reading the repo row loses its compare-and-swap (a conflict). The generation 0 cases cover the first-ever
// activation, where there is no repo row yet and the winner inserts it.
func TestObserve_DuplicateDeliveryWaitsForWinner_CON6(t *testing.T) {
	t.Parallel()
	url := os.Getenv("LIGHTSOUT_TEST_POSTGRES_URL")
	if url == "" {
		t.Skip("LIGHTSOUT_TEST_POSTGRES_URL is not set: skipping the PostgreSQL activation tests")
	}
	for _, tc := range []struct {
		name string
		kind store.Kind
		gen0 bool
	}{
		{"hook after the change row read", store.KindChange, false},
		{"hook after the repo row read", store.KindRepo, false},
		{"generation 0, hook after the change row read", store.KindChange, true},
		{"generation 0, hook after the repo row read", store.KindRepo, true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			duplicateDelivery(t, url, tc.kind, tc.gen0)
		})
	}
}

// duplicateDelivery overlaps two deliveries of one merge and checks that exactly one activates and neither fails.
// Delivery A is held open before its commit until B is waiting for a lock (or, if B were to read freely, has reached
// its hook after the first read of kind). With gen0 the merge is the bootstrap proposal, so no repo row exists yet;
// otherwise it is an edit on top of generation 1.
func duplicateDelivery(t *testing.T, url string, kind store.Kind, gen0 bool) {
	t.Helper()
	var db string
	r := newRig(t, func(t *testing.T, clock func() time.Time) store.Store {
		t.Helper()
		st, name := openPGNamed(t, url, clock)
		db = name
		return st
	})
	ctx := t.Context()
	var (
		m       forge.ObservedMerge
		wantGen = 2
		pr      int
	)
	if gen0 {
		m, wantGen = r.bootstrapMerge(), 1
		pr = m.PR
	} else {
		var head string
		var tree map[string]string
		pr, head, tree = approvedProposal(t, r)
		m = r.merge(pr, head, tree)
	}
	base := len(r.transitions("activated"))
	fnA, err := r.act.Observe(ctx, r.repo, m)
	if err != nil {
		t.Fatal(err)
	}
	fnB, err := r.act.Observe(ctx, r.repo, m)
	if err != nil {
		t.Fatal(err)
	}
	var (
		aReady, aCommitted = make(chan struct{}), make(chan struct{})
		releaseA, bHooked  = make(chan struct{}), make(chan struct{})
		readyOnce          sync.Once
		wg                 sync.WaitGroup
		errA, errB         error
	)
	// Every exit path, including a t.Fatalf on a failed connect, releases A and waits for both goroutines before
	// t.Cleanup closes the store: A holds a pool connection, so a blocked A would hang st.Close.
	release := sync.OnceFunc(func() { close(releaseA) })
	defer wg.Wait()
	defer release()
	lockWaiter := awaitLockWaiter(ctx, t, url, db)
	wg.Add(1)
	go func() {
		defer wg.Done()
		defer close(aCommitted)
		errA = r.st.Tx(ctx, func(ctx context.Context, tx store.Txn) error {
			if err := fnA(ctx, tx); err != nil {
				readyOnce.Do(func() { close(aReady) })
				return err
			}
			readyOnce.Do(func() { close(aReady) })
			select {
			case <-releaseA:
			case <-ctx.Done():
			}
			return nil
		})
		readyOnce.Do(func() { close(aReady) })
	}()
	<-aReady
	wg.Add(1)
	go func() {
		defer wg.Done()
		errB = r.st.Tx(ctx, func(ctx context.Context, tx store.Txn) error {
			return fnB(ctx, &hookTxn{Txn: tx, kind: kind, hook: func() {
				close(bHooked)
				select {
				case <-aCommitted:
				case <-ctx.Done():
				}
			}})
		})
	}()
	select {
	case <-bHooked:
	case <-lockWaiter:
	}
	release()
	wg.Wait()
	if errA != nil {
		t.Errorf("delivery A: %v (reason %q)", errA, blockedReason(errA))
	}
	if errB != nil {
		t.Errorf("delivery B: %v (reason %q)", errB, blockedReason(errB))
	}
	if got := len(r.transitions("activated")) - base; got != 1 {
		t.Errorf("activation records = %d, want 1", got)
	}
	row, _ := r.repoRow()
	if row.CurrentRevision != m.MergedCommit || decode[policyPayload](t, row).Generation != wantGen {
		t.Errorf("repo row = %+v, want generation %d", row, wantGen)
	}
	if cr, _ := r.changeRow(pr); decode[changePayload](t, cr).State != "activated" {
		t.Errorf("change row = %+v", cr)
	}
}

// The landed tree must be what was approved: an extra protected change, a different mode, a dropped change or a
// changed CODEOWNERS adopts nothing. CON-6, CON-2.
func TestObserve_LandedTreeMismatchAdoptsNothing_CON6(t *testing.T) {
	t.Parallel()
	tweaks := map[string]func(map[string]string){
		"extra protected change":  func(m map[string]string) { m["svc-b/.factory.yaml"] = contractYAML("") },
		"extra codeowners change": func(m map[string]string) { m["CODEOWNERS"] = "* @dave\n" },
		"approved change dropped": func(m map[string]string) { m["svc-a/.factory.yaml"] = contractYAML("") },
		"different bytes":         func(m map[string]string) { m["svc-a/.factory.yaml"] += "# slipped in\n" },
	}
	var list []scenario
	for name, tweak := range tweaks {
		list = append(list, scenario{name, func(t *testing.T, mk storeMaker) {
			t.Helper()
			r := newRig(t, mk)
			pr, head, tree := approvedProposal(t, r)
			before, _ := r.repoRow()
			landed := clone(tree)
			tweak(landed)
			if err := r.observe(r.merge(pr, head, landed)); blockedReason(err) != activation.ReasonLandedMismatch {
				t.Fatalf("Observe = %v, want landed-mismatch", err)
			}
			if after, _ := r.repoRow(); after.Version != before.Version {
				t.Error("the repo row changed")
			}
			cr, _ := r.changeRow(pr)
			if got := decode[changePayload](t, cr).State; got != "approved" {
				t.Errorf("change state = %q, want approved", got)
			}
		}})
	}
	list = append(list, scenario{"different mode", landedDifferentMode}, scenario{"an unprotected change is fine", landedUnprotectedChange})
	forEachScenario(t, list...)
}

func landedDifferentMode(t *testing.T, mk storeMaker) {
	t.Helper()
	r := newRig(t, mk)
	pr, head, tree := approvedProposal(t, r)
	merged := entries(tree)
	for i := range merged {
		if merged[i].Path == "svc-a/.factory.yaml" {
			merged[i].Mode = gittree.ModeExecutable
		}
	}
	sha, err := r.fg.CommitTree(t.Context(), r.repo, []string{r.mainSHA(), head}, "merge", merged)
	if err != nil {
		t.Fatal(err)
	}
	m := forge.ObservedMerge{Repo: r.repo, PR: pr, HeadSHA: head, MergedCommit: sha, MergedBy: r.carol}
	if err = r.fg.RecordMerge(t.Context(), r.repo, m); err != nil {
		t.Fatal(err)
	}
	if err = r.observe(m); blockedReason(err) != activation.ReasonLandedMismatch {
		t.Fatalf("Observe = %v, want landed-mismatch", err)
	}
}

func landedUnprotectedChange(t *testing.T, mk storeMaker) {
	t.Helper()
	r := newRig(t, mk)
	pr, head, tree := approvedProposal(t, r)
	landed := clone(tree)
	landed["README.md"] = "more\n"
	if err := r.observe(r.merge(pr, head, landed)); err != nil {
		t.Fatalf("Observe: %v", err)
	}
}

// Gate evidence is required, and a false or failing answer blocks Approve without a write. CON-6.
func TestApprove_GateEvidenceRequired_CON6(t *testing.T) {
	t.Parallel()
	forEachStore(t, func(t *testing.T, mk storeMaker) {
		t.Helper()
		for _, tc := range []struct {
			name   string
			ok     bool
			err    error
			reason activation.Reason
		}{
			{"gates failed", false, nil, activation.ReasonGatesNotPassed},
			{"evidence unavailable", true, errors.New("checks are unavailable"), ""},
		} {
			t.Run(tc.name, func(t *testing.T) {
				r := newRig(t, mk)
				r.bootstrap()
				tree := r.edit(map[string]*string{"svc-a/.factory.yaml": lint()})
				pr, head := r.pr(r.carol, tree)
				r.approveArea(pr, r.alice, "svc-a/.factory.yaml")
				grants := len(r.grants())
				r.gates.set(tc.ok, tc.err)
				fn, err := r.act.Approve(t.Context(), r.repo, pr, head)
				if err == nil || fn != nil {
					t.Fatalf("Approve = (%v, %v), want an error", fn != nil, err)
				}
				if blockedReason(err) != tc.reason {
					t.Errorf("reason = %q, want %q", blockedReason(err), tc.reason)
				}
				if len(r.grants()) != grants {
					t.Error("grants were written")
				}
				cr, _ := r.changeRow(pr)
				if decode[changePayload](t, cr).State != "collecting" {
					t.Errorf("change state = %q", decode[changePayload](t, cr).State)
				}
				if r.gates.calls == 0 || len(r.gates.paths) != 1 || r.gates.paths[0] != "svc-a/.factory.yaml" {
					t.Errorf("gate evidence asked %d times about %v", r.gates.calls, r.gates.paths)
				}
			})
		}
	})
}

// Two Approve transactions for one plan: exactly one commits, and the other commits nothing. SEC-10.
func TestApprove_ConcurrentTransactionsCommitOnce_SEC10(t *testing.T) {
	t.Parallel()
	forEachStore(t, func(t *testing.T, mk storeMaker) {
		t.Helper()
		r := newRig(t, mk)
		r.bootstrap()
		tree := r.edit(map[string]*string{"svc-a/.factory.yaml": lint()})
		pr, head := r.pr(r.carol, tree)
		r.approveArea(pr, r.alice, "svc-a/.factory.yaml")
		grants, transitions := len(r.grants()), len(r.transitions("approved"))
		var fns [2]func() error
		for i := range fns {
			fn, err := r.act.Approve(t.Context(), r.repo, pr, head)
			if err != nil {
				t.Fatal(err)
			}
			fns[i] = func() error { return r.st.Tx(t.Context(), fn) }
		}
		var (
			wg   sync.WaitGroup
			errs [2]error
		)
		for i := range fns {
			wg.Add(1)
			go func() {
				defer wg.Done()
				errs[i] = fns[i]()
			}()
		}
		wg.Wait()
		if (errs[0] == nil) == (errs[1] == nil) {
			t.Fatalf("errors = %v, %v: want exactly one to commit", errs[0], errs[1])
		}
		if got := len(r.grants()) - grants; got != 1 {
			t.Errorf("grants = %d, want 1", got)
		}
		if got := len(r.transitions("approved")) - transitions; got != 1 {
			t.Errorf("approval records = %d, want 1", got)
		}
		cr, _ := r.changeRow(pr)
		if decode[changePayload](t, cr).State != "approved" {
			t.Errorf("state = %q", decode[changePayload](t, cr).State)
		}
	})
}

// An approval already written cannot be written again. SEC-10.
func TestApprove_SecondApprovalOfApprovedPlanFails_SEC10(t *testing.T) {
	t.Parallel()
	forEachStore(t, func(t *testing.T, mk storeMaker) {
		t.Helper()
		r := newRig(t, mk)
		pr, head, _ := approvedProposal(t, r)
		if err := r.approve(pr, head); blockedReason(err) != activation.ReasonNotCollecting {
			t.Fatalf("second Approve = %v, want not-collecting", err)
		}
	})
}

// assertNothingAdopted fails unless Observe adopted nothing for the reason: the repo row, the change state and the
// activation records are exactly what they were.
func assertNothingAdopted(t *testing.T, r *rig, pr int, err error, reason activation.Reason, activated int, before store.Row) {
	t.Helper()
	if got := blockedReason(err); got != reason {
		t.Fatalf("Observe = %v, want blocked %q", err, reason)
	}
	after, _ := r.repoRow()
	if after.Version != before.Version || after.CurrentRevision != before.CurrentRevision {
		t.Errorf("the repo row changed: %+v -> %+v", before, after)
	}
	cr, _ := r.changeRow(pr)
	if got := decode[changePayload](t, cr).State; got != "approved" {
		t.Errorf("change state = %q, want approved", got)
	}
	if got := len(r.transitions("activated")); got != activated {
		t.Errorf("activation records = %d, want %d", got, activated)
	}
}

// Observe adopts only a merge the forge confirms: the pull request is merged into the default branch at the approved
// head, and the merged commit is on that branch. A claim about a merge that did not happen adopts nothing. CON-6,
// CON-2.
func TestObserve_OnlyAForgeConfirmedMergeIsAdopted_CON6(t *testing.T) {
	t.Parallel()
	forEachScenario(t,
		scenario{"open pull request", func(t *testing.T, mk storeMaker) {
			t.Helper()
			r := newRig(t, mk)
			pr, head, _ := approvedProposal(t, r)
			before, _ := r.repoRow()
			activated := len(r.transitions("activated"))
			err := r.observe(forge.ObservedMerge{Repo: r.repo, PR: pr, HeadSHA: head, MergedCommit: head})
			assertNothingAdopted(t, r, pr, err, activation.ReasonNotMerged, activated, before)
		}},
		scenario{"closed without merging", func(t *testing.T, mk storeMaker) {
			t.Helper()
			r := newRig(t, mk)
			pr, head, _ := approvedProposal(t, r)
			if err := r.fg.ClosePullRequest(t.Context(), r.repo, pr); err != nil {
				t.Fatal(err)
			}
			before, _ := r.repoRow()
			activated := len(r.transitions("activated"))
			err := r.observe(forge.ObservedMerge{Repo: r.repo, PR: pr, HeadSHA: head, MergedCommit: head})
			assertNothingAdopted(t, r, pr, err, activation.ReasonNotMerged, activated, before)
		}},
		scenario{"merged commit is not on the default branch", func(t *testing.T, mk storeMaker) {
			t.Helper()
			r := newRig(t, mk)
			pr, head, tree := approvedProposal(t, r)
			m := r.merge(pr, head, tree)
			// A commit that holds the approved tree but never reached main.
			m.MergedCommit = r.commit(m.MergedCommit, tree)
			before, _ := r.repoRow()
			activated := len(r.transitions("activated"))
			err := r.observe(m)
			assertNothingAdopted(t, r, pr, err, activation.ReasonNotOnDefaultBranch, activated, before)
		}},
		scenario{"merged into another branch", func(t *testing.T, mk storeMaker) {
			t.Helper()
			r := newRig(t, mk)
			pr, head, tree := approvedProposal(t, r)
			base := r.mainSHA()
			if err := r.fg.SetRef(t.Context(), r.repo, "refs/heads/release", base); err != nil {
				t.Fatal(err)
			}
			// The approved pull request is retargeted, then merged into release: main never gets it.
			if err := r.fg.RetargetPullRequest(t.Context(), r.repo, pr, "release"); err != nil {
				t.Fatal(err)
			}
			merged, err := r.fg.CommitTree(t.Context(), r.repo, []string{base, head}, "merge", entries(tree))
			if err != nil {
				t.Fatal(err)
			}
			m := forge.ObservedMerge{Repo: r.repo, PR: pr, HeadSHA: head, MergedCommit: merged, MergedBy: r.carol}
			if err = r.fg.RecordMerge(t.Context(), r.repo, m); err != nil {
				t.Fatal(err)
			}
			before, _ := r.repoRow()
			activated := len(r.transitions("activated"))
			err = r.observe(m)
			assertNothingAdopted(t, r, pr, err, activation.ReasonWrongBase, activated, before)
		}},
	)
}

// A squash commit on a branch forked before the active revision can revert approved CODEOWNERS and still look clean
// to a three-dot comparison. Observe requires the merged commit to contain the trusted base. CON-6, CON-2.
func TestObserve_MergedCommitMustContainTheTrustedBase_CON6(t *testing.T) {
	t.Parallel()
	forEachScenario(t,
		scenario{"squash of an older branch reverts approved CODEOWNERS", func(t *testing.T, mk storeMaker) {
			t.Helper()
			r := newRig(t, mk)
			r.bootstrap()
			b1 := r.mainSHA()
			v1 := r.main["CODEOWNERS"]
			// Generation 2 changes CODEOWNERS.
			tree2 := r.edit(map[string]*string{"CODEOWNERS": s("* @carol\n/svc-a/ @alice\n/svc-b/ @dave\n")})
			pr2, head2 := r.pr(r.carol, tree2)
			r.approveArea(pr2, r.carol, "CODEOWNERS")
			if err := r.approve(pr2, head2); err != nil {
				t.Fatal(err)
			}
			if err := r.observe(r.merge(pr2, head2, tree2)); err != nil {
				t.Fatal(err)
			}
			// An approved svc-a edit is then squashed onto B1's lineage, which still holds the old CODEOWNERS.
			tree3 := r.edit(map[string]*string{"svc-a/.factory.yaml": lint()})
			pr3, head3 := r.pr(r.carol, tree3)
			r.approveArea(pr3, r.alice, "svc-a/.factory.yaml")
			if err := r.approve(pr3, head3); err != nil {
				t.Fatal(err)
			}
			reverted := clone(tree3)
			reverted["CODEOWNERS"] = v1
			squash := r.commit(b1, reverted)
			m := r.merge(pr3, head3, tree3) // the pull request is merged, then main is forced onto the squash
			m.MergedCommit = squash
			r.setMain(squash)
			before, _ := r.repoRow()
			activated := len(r.transitions("activated"))
			err := r.observe(m)
			assertNothingAdopted(t, r, pr3, err, activation.ReasonNotDescendant, activated, before)
		}},
		scenario{"merged commit unrelated to the trusted base", func(t *testing.T, mk storeMaker) {
			t.Helper()
			r := newRig(t, mk)
			pr, head, tree := approvedProposal(t, r)
			orphan, err := r.fg.CommitTree(t.Context(), r.repo, nil, "orphan", entries(tree))
			if err != nil {
				t.Fatal(err)
			}
			m := r.merge(pr, head, tree)
			m.MergedCommit = orphan
			r.setMain(orphan)
			before, _ := r.repoRow()
			activated := len(r.transitions("activated"))
			err = r.observe(m)
			// Main now holds an unrelated history: the merged commit is on it but does not contain the trusted base.
			assertNothingAdopted(t, r, pr, err, activation.ReasonNotDescendant, activated, before)
		}},
	)
}

// An approval is bound to the generation, install trust digest and install revision it was planned under. B approved
// at generation 0 cannot activate on top of A, whatever the order of observation. CON-6, CON-2.
func TestObserve_NoGenerationMixing_CON6(t *testing.T) {
	t.Parallel()
	forEachStore(t, func(t *testing.T, mk storeMaker) {
		t.Helper()
		r := newRig(t, mk)
		// A: a root contract with a mandatory gate.
		treeA := r.edit(map[string]*string{".factory.yaml": s(contractYAML(withGates(verifyGate("build", true))))})
		prA, headA := r.pr(r.onboarder, treeA)
		r.approveArea(prA, r.carol, ".factory.yaml")
		if err := r.approve(prA, headA); err != nil {
			t.Fatalf("approve A: %v", err)
		}
		mA := r.merge(prA, headA, treeA) // merged but not yet observed
		// B: planned at generation 0 on A's merged commit, and drops the gate A introduced.
		treeB := r.edit(map[string]*string{".factory.yaml": s(contractYAML(""))})
		prB, headB := r.pr(r.onboarder, treeB)
		if p := r.prepare(prB); p.Generation() != 0 || p.TrustedBase() != mA.MergedCommit {
			t.Fatalf("B plan: generation %d, base %s", p.Generation(), p.TrustedBase())
		}
		r.approveArea(prB, r.carol, ".factory.yaml")
		if err := r.approve(prB, headB); err != nil {
			t.Fatalf("approve B: %v", err)
		}
		if err := r.observe(mA); err != nil {
			t.Fatalf("observe A: %v", err)
		}
		mB := r.merge(prB, headB, treeB)
		before, _ := r.repoRow()
		activated := len(r.transitions("activated"))
		err := r.observe(mB)
		assertNothingAdopted(t, r, prB, err, activation.ReasonStaleBase, activated, before)
		if got := decode[policyPayload](t, before).Generation; got != 1 || before.CurrentRevision != mA.MergedCommit {
			t.Errorf("the active policy is generation %d at %s, want A's", got, before.CurrentRevision)
		}
	})
}

// Two proposals approved on the same base: the first to be observed activates, and the second adopts nothing,
// whether it is observed afterwards or built at the same time. CON-6, CON-2.
func TestObserve_StaleBaseAdoptsNothing_CON6(t *testing.T) {
	t.Parallel()
	twoProposals := func(t *testing.T, r *rig) (m1, m2 forge.ObservedMerge, pr2 int) {
		t.Helper()
		r.bootstrap()
		t1 := r.edit(map[string]*string{"svc-a/.factory.yaml": lint()})
		p1, h1 := r.pr(r.carol, t1)
		t2 := r.edit(map[string]*string{"svc-a/.factory.yaml": s(contractYAML(withGates(verifyGate("other", false))))})
		p2, h2 := r.pr(r.carol, t2)
		r.approveArea(p1, r.alice, "svc-a/.factory.yaml")
		r.approveArea(p2, r.alice, "svc-a/.factory.yaml")
		for pr, head := range map[int]string{p1: h1, p2: h2} {
			if err := r.approve(pr, head); err != nil {
				t.Fatal(err)
			}
		}
		m1 = r.merge(p1, h1, t1)
		return m1, r.merge(p2, h2, t2), p2
	}
	forEachScenario(t,
		scenario{"observed one after the other", func(t *testing.T, mk storeMaker) {
			t.Helper()
			r := newRig(t, mk)
			m1, m2, pr2 := twoProposals(t, r)
			if err := r.observe(m1); err != nil {
				t.Fatal(err)
			}
			before, _ := r.repoRow()
			activated := len(r.transitions("activated"))
			err := r.observe(m2)
			assertNothingAdopted(t, r, pr2, err, activation.ReasonStaleBase, activated, before)
		}},
		scenario{"both built before either commits", func(t *testing.T, mk storeMaker) {
			t.Helper()
			r := newRig(t, mk)
			m1, m2, _ := twoProposals(t, r)
			activated := len(r.transitions("activated"))
			var fns [2]func() error
			for i, m := range []forge.ObservedMerge{m1, m2} {
				fn, err := r.act.Observe(t.Context(), r.repo, m)
				if err != nil {
					t.Fatalf("Observe %d: %v", i+1, err)
				}
				fns[i] = func() error { return r.st.Tx(t.Context(), fn) }
			}
			var (
				wg   sync.WaitGroup
				errs [2]error
			)
			for i := range fns {
				wg.Add(1)
				go func() {
					defer wg.Done()
					errs[i] = fns[i]()
				}()
			}
			wg.Wait()
			if (errs[0] == nil) == (errs[1] == nil) {
				t.Fatalf("errors = %v, %v: want exactly one to commit", errs[0], errs[1])
			}
			if got := len(r.transitions("activated")) - activated; got != 1 {
				t.Errorf("activation records = %d, want 1", got)
			}
			if row, _ := r.repoRow(); decode[policyPayload](t, row).Generation != 2 {
				t.Errorf("generation = %d, want 2", decode[policyPayload](t, row).Generation)
			}
		}},
	)
}

// An approval made under another install revision adopts nothing: the install changed what the baseline requires.
// CON-6, CON-4.
func TestObserve_InstallChangedAdoptsNothing_CON6(t *testing.T) {
	t.Parallel()
	forEachStore(t, func(t *testing.T, mk storeMaker) {
		t.Helper()
		r := newRig(t, mk)
		pr, head, tree := approvedProposal(t, r)
		m := r.merge(pr, head, tree)
		newer := r.activator(func(c *activation.Config) { c.InstallRevision = strings.Repeat("d", 40) })
		before, _ := r.repoRow()
		activated := len(r.transitions("activated"))
		_, err := newer.Observe(t.Context(), r.repo, m)
		assertNothingAdopted(t, r, pr, err, activation.ReasonInstallChanged, activated, before)
	})
}
