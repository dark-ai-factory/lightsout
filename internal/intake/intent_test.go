// Copyright 2026 The Lightsout Authors
// SPDX-License-Identifier: Apache-2.0

package intake_test

import (
	"context"
	"errors"
	"testing"
	"time"

	"github.com/google/go-cmp/cmp"

	"github.com/elliott-davis/lightsout/internal/audit"
	"github.com/elliott-davis/lightsout/internal/forge"
	"github.com/elliott-davis/lightsout/internal/forge/fake"
	"github.com/elliott-davis/lightsout/internal/forge/gittree"
	"github.com/elliott-davis/lightsout/internal/holdout"
	"github.com/elliott-davis/lightsout/internal/holdout/holdouttest"
	"github.com/elliott-davis/lightsout/internal/holdout/memholdout"
	"github.com/elliott-davis/lightsout/internal/intake"
	lostore "github.com/elliott-davis/lightsout/internal/store"
)

func (r *rig) intent(i forge.Issue) holdout.IntentState {
	r.t.Helper()
	st, err := r.svc.Current(r.t.Context(), r.suite(i))
	if err != nil {
		r.t.Fatal(err)
	}
	return st
}

func TestIntentSource_ApprovedPendingAndTransferred(t *testing.T) { //nolint:gocognit // one subtest per case // INT-4, INT-9
	t.Parallel()
	t.Run("approved", func(t *testing.T) {
		t.Parallel()
		r := newRig(t)
		i, rev := r.featurePlanning()
		want := holdout.IntentState{Approved: rev, ScenarioIDs: []string{"toggle", "persist"}}
		if diff := cmp.Diff(want, r.intent(i)); diff != "" {
			t.Errorf("intent (-want +got):\n%s", diff)
		}
	})
	t.Run("pending while the scenarios are proposed", func(t *testing.T) {
		t.Parallel()
		r := newRig(t)
		i, _ := r.featureProposed()
		if diff := cmp.Diff(holdout.IntentState{Pending: true}, r.intent(i)); diff != "" {
			t.Errorf("intent (-want +got):\n%s", diff)
		}
	})
	t.Run("pending after an edit", func(t *testing.T) {
		t.Parallel()
		r := newRig(t)
		i, _ := r.featurePlanning()
		if err := r.fg.EditIssueTitle(t.Context(), i.Repo, i.Number, "Another idea"); err != nil {
			t.Fatal(err)
		}
		r.settleAll(i)
		if diff := cmp.Diff(holdout.IntentState{Pending: true}, r.intent(i)); diff != "" {
			t.Errorf("intent (-want +got):\n%s", diff)
		}
	})
	t.Run("proposed again after an earlier approval", func(t *testing.T) {
		t.Parallel()
		r := newRig(t)
		i, rev1 := r.featurePlanning()
		j := r.reclassify(i, intake.TypeFeature, "Another idea")
		rev2 := r.proposeScenarios(j)
		if rev2 == rev1 {
			t.Fatal("the revision did not change")
		}
		if diff := cmp.Diff(holdout.IntentState{Pending: true}, r.intent(j)); diff != "" {
			t.Errorf("intent (-want +got):\n%s", diff)
		}
		r.approveAs(j, r.alice, rev2)
		if got := r.intent(j); got.Approved != rev2 || got.Pending {
			t.Errorf("intent = %+v", got)
		}
	})
	t.Run("a rejection leaves it pending", func(t *testing.T) {
		t.Parallel()
		r := newRig(t)
		i, rev := r.featurePlanning()
		j := r.reclassify(i, intake.TypeFeature, "Another idea")
		rev2 := r.proposeScenarios(j)
		r.say(j, r.alice, verbReject+rev2)
		if got := r.intent(j); got.Approved != "" || !got.Pending {
			t.Errorf("intent = %+v (first approval %s)", got, rev)
		}
	})
	t.Run("transferred", func(t *testing.T) {
		t.Parallel()
		r := newRig(t)
		i, _ := r.featurePlanning()
		moved, err := r.fg.TransferIssue(t.Context(), r.repo, i.Number, r.repo2)
		if err != nil {
			t.Fatal(err)
		}
		r.deliver(moved)
		r.deliver(moved)
		if got := r.intent(i); got.Approved != "" || got.Pending {
			t.Errorf("the old place: %+v", got)
		}
		if got := r.intent(moved); got.Approved != "" || got.Pending {
			t.Errorf("the new place: %+v: the approval does not follow the issue", got)
		}
	})
	t.Run("a pull request and an issue that is gone", func(t *testing.T) {
		t.Parallel()
		r := newRig(t)
		ctx := t.Context()
		base, err := r.fg.CommitTree(ctx, r.repo, nil, "base", []gittree.Entry{{Path: "a.txt", Mode: gittree.ModeBlob, Data: []byte("a")}})
		if err != nil {
			t.Fatal(err)
		}
		head, err := r.fg.CommitTree(ctx, r.repo, []string{base}, "head", []gittree.Entry{{Path: "a.txt", Mode: gittree.ModeBlob, Data: []byte("b")}})
		if err != nil {
			t.Fatal(err)
		}
		for ref, sha := range map[string]string{"refs/heads/main": base, "refs/heads/feature": head} {
			if err = r.fg.SetRef(ctx, r.repo, ref, sha); err != nil {
				t.Fatal(err)
			}
		}
		pr, err := r.fg.AddPullRequest(ctx, r.repo, r.alice, r.repo, "refs/heads/feature", "refs/heads/main")
		if err != nil {
			t.Fatal(err)
		}
		if got, err := r.svc.Current(t.Context(), holdout.SuiteID{Repo: r.repo, Issue: pr.Number}); err != nil || got.Approved != "" || got.Pending {
			t.Errorf("a pull request: %+v, %v", got, err)
		}
		if got, err := r.svc.Current(t.Context(), holdout.SuiteID{Repo: r.repo, Issue: 999}); err != nil || got.Approved != "" || got.Pending {
			t.Errorf("a missing issue: %+v, %v", got, err)
		}
	})
	t.Run("an issue with no scenarios", func(t *testing.T) {
		t.Parallel()
		r := newRig(t)
		i := r.unflaggedPlanning(intake.TypeTask)
		if got := r.intent(i); got.Approved != "" || got.Pending {
			t.Errorf("a task: %+v", got)
		}
	})
	t.Run("a forge failure is returned", func(t *testing.T) {
		t.Parallel()
		boom := errors.New("forge down")
		r := newRig(t, func(o *rigOpts) {
			o.wrapForge = func(f *fake.Forge) intake.Forge { return failingGet{Forge: f, err: boom} }
		})
		if _, err := r.svc.Current(t.Context(), holdout.SuiteID{Repo: r.repo, Issue: 1}); !errors.Is(err, boom) {
			t.Errorf("err = %v", err)
		}
	})
}

type failingGet struct {
	intake.Forge
	err error
}

func (f failingGet) GetIssue(context.Context, forge.RepoID, int) (forge.Issue, error) {
	return forge.Issue{}, f.err
}

// holdoutOver returns a holdout store whose intents and issue nodes both come from the rig's intake service, the
// log it audits to and a bundle for the suite.
func holdoutOver(t *testing.T, r *rig, i forge.Issue, rev string) (*holdout.Store, *audit.Log, holdout.Bundle) {
	t.Helper()
	return holdoutOverWith(t, r, i, rev, r.svc)
}

// holdoutOverWith is holdoutOver with the intent source given, so a test can fail it.
func holdoutOverWith(t *testing.T, r *rig, i forge.Issue, rev string, intents holdout.IntentSource) (*holdout.Store, *audit.Log, holdout.Bundle) {
	t.Helper()
	suite := r.suite(i)
	now := time.Date(2026, 11, 24, 12, 0, 0, 0, time.UTC)
	log, err := audit.New(audit.NewMemory(), func() time.Time { return now })
	if err != nil {
		t.Fatal(err)
	}
	ws := map[holdout.Credential]holdout.Workload{
		"qe":        {Role: holdout.RoleQE, Repo: i.Repo, Assignment: suite.Assignment(), Principal: "qe-agent", Session: "s-qe"},
		"reviewer":  {Role: holdout.RoleScenarioReviewer, Repo: i.Repo, Assignment: suite.Assignment(), Principal: "rev-agent", Session: "s-rev"},
		"scheduler": {Role: holdout.RoleAcceptanceScheduler, Repo: i.Repo, Principal: "sched", Session: "s-sch"},
	}
	store, err := holdout.New(holdout.Config{
		AllowNonDurable: true,
		LayerCaps:       holdout.LayerCaps{"go": holdout.MaxScenarios, "go-integration": holdout.MaxScenarios, "cypress": holdout.MaxScenarios},
		Limits:          holdouttest.FixedLimits(holdout.BaseRevisionLimit),
		Halt:            running{}, Backend: memholdout.New(), Verifier: mapVerifier(ws), Intents: intents, Issues: r.svc, Audit: log, Clock: func() time.Time { return now },
		GrantTTL: time.Hour, MaxRunDuration: 30 * time.Minute,
	})
	if err != nil {
		t.Fatal(err)
	}
	bundle := holdout.Bundle{
		Suite: suite, IntentRevision: rev,
		Scenarios: []holdout.Binding{
			{ScenarioID: "toggle", Layer: "go-integration", Entry: "case-a", Private: []string{"case-a2"}},
			{ScenarioID: "persist", Layer: "cypress", Entry: "case-b", Private: []string{"case-b2"}},
		},
		Files: []holdout.File{{Path: "tests/a_test.go", Mode: 0o644, Kind: holdout.KindTest, Bytes: []byte("package a")}},
	}
	return store, log, bundle
}

func TestIntentSource_WithHoldoutStore(t *testing.T) { // INT-4, INT-9
	t.Parallel()
	r := newRig(t)
	i, rev := r.featurePlanning()
	suite := r.suite(i)
	store, _, bundle := holdoutOver(t, r, i, rev)
	head, err := store.Propose(t.Context(), "qe", bundle)
	if err != nil {
		t.Fatalf("propose: %v", err)
	}
	if _, err = store.Review(t.Context(), "reviewer", holdout.ReviewRequest{Suite: suite, Revision: head, IntentRevision: rev, Verdict: holdout.VerdictApprove}); err != nil {
		t.Fatalf("review: %v", err)
	}
	st, err := store.Status(t.Context(), "scheduler", suite)
	if err != nil || !st.Eligible || st.Head != head {
		t.Fatalf("status = %+v, %v", st, err)
	}
	// An edit of the title takes the approval away: the same suite is no longer eligible.
	if err = r.fg.EditIssueTitle(t.Context(), i.Repo, i.Number, "A different idea"); err != nil {
		t.Fatal(err)
	}
	r.settleAll(i)
	st, err = store.Status(t.Context(), "scheduler", suite)
	if err != nil || st.Eligible || st.Status == holdout.StatusActive {
		t.Errorf("status after an edit = %+v, %v", st, err)
	}
}

func TestHoldoutAndIntakeShareIssueSubject(t *testing.T) { // NFR-4, AGT-6
	t.Parallel()
	r := newRig(t)
	i, rev := r.featurePlanning()
	suite := r.suite(i)
	store, log, bundle := holdoutOver(t, r, i, rev)
	head, err := store.Propose(t.Context(), "qe", bundle)
	if err != nil {
		t.Fatalf("propose: %v", err)
	}
	if _, err = store.Review(t.Context(), "reviewer", holdout.ReviewRequest{Suite: suite, Revision: head, IntentRevision: rev, Verdict: holdout.VerdictApprove}); err != nil {
		t.Fatalf("review: %v", err)
	}
	// Intake appended issue entries while it moved the issue to planning.
	intakeEntries := r.transitions(i.NodeID)
	if len(intakeEntries) == 0 {
		t.Fatal("intake appended no issue entry")
	}
	want := intakeEntries[0].Subject
	if want.ID != i.NodeID {
		t.Fatalf("intake subject = %+v, want the issue node %q", want, i.NodeID)
	}
	entries, err := log.Read(t.Context(), 1, audit.MaxReadLimit)
	if err != nil {
		t.Fatal(err)
	}
	seen := 0
	for k := range entries {
		e := &entries[k]
		if e.Target != "holdout.propose" && e.Target != "holdout.review" || e.Outcome != "ok" {
			continue
		}
		seen++
		if diff := cmp.Diff(want, e.Subject); diff != "" {
			t.Errorf("%s subject, intake vs holdout (-intake +holdout):\n%s", e.Target, diff)
		}
	}
	if seen != 2 {
		t.Errorf("holdout ok entries for propose and review = %d, want 2", seen)
	}
}

func TestIssueNode(t *testing.T) { //nolint:gocognit // one subtest per case // NFR-4, AGT-6
	t.Parallel()
	t.Run("open", func(t *testing.T) {
		t.Parallel()
		r := newRig(t)
		i, _ := r.featurePlanning()
		got, ok, err := r.svc.IssueNode(t.Context(), r.suite(i))
		if err != nil || !ok || got != i.NodeID || got == "" {
			t.Errorf("IssueNode = %q, %v, %v; want %q", got, ok, err, i.NodeID)
		}
	})
	t.Run("closed", func(t *testing.T) {
		t.Parallel()
		r := newRig(t)
		i, _ := r.featurePlanning()
		if err := r.fg.SetIssueState(t.Context(), i.Repo, i.Number, forge.IssueClosed); err != nil {
			t.Fatal(err)
		}
		got, ok, err := r.svc.IssueNode(t.Context(), r.suite(i))
		if err != nil || !ok || got != i.NodeID {
			t.Errorf("IssueNode of a closed issue = %q, %v, %v; want %q", got, ok, err, i.NodeID)
		}
	})
	t.Run("missing", func(t *testing.T) {
		t.Parallel()
		r := newRig(t)
		got, ok, err := r.svc.IssueNode(t.Context(), holdout.SuiteID{Repo: r.repo, Issue: 999})
		if err != nil || ok || got != "" {
			t.Errorf("IssueNode = %q, %v, %v; want not ok", got, ok, err)
		}
	})
	t.Run("pull request", func(t *testing.T) {
		t.Parallel()
		r := newRig(t)
		ctx := t.Context()
		base, err := r.fg.CommitTree(ctx, r.repo, nil, "base", []gittree.Entry{{Path: "a.txt", Mode: gittree.ModeBlob, Data: []byte("a")}})
		if err != nil {
			t.Fatal(err)
		}
		head, err := r.fg.CommitTree(ctx, r.repo, []string{base}, "head", []gittree.Entry{{Path: "a.txt", Mode: gittree.ModeBlob, Data: []byte("b")}})
		if err != nil {
			t.Fatal(err)
		}
		for ref, sha := range map[string]string{"refs/heads/main": base, "refs/heads/feature": head} {
			if err = r.fg.SetRef(ctx, r.repo, ref, sha); err != nil {
				t.Fatal(err)
			}
		}
		pr, err := r.fg.AddPullRequest(ctx, r.repo, r.alice, r.repo, "refs/heads/feature", "refs/heads/main")
		if err != nil {
			t.Fatal(err)
		}
		if got, ok, err := r.svc.IssueNode(ctx, holdout.SuiteID{Repo: r.repo, Issue: pr.Number}); err != nil || ok || got != "" {
			t.Errorf("IssueNode of a pull request = %q, %v, %v; want not ok", got, ok, err)
		}
	})
	t.Run("transferred", func(t *testing.T) {
		t.Parallel()
		r := newRig(t)
		i, _ := r.featurePlanning()
		moved, err := r.fg.TransferIssue(t.Context(), r.repo, i.Number, r.repo2)
		if err != nil {
			t.Fatal(err)
		}
		if got, ok, err := r.svc.IssueNode(t.Context(), r.suite(i)); err != nil || ok || got != "" {
			t.Errorf("the old place = %q, %v, %v; want not ok", got, ok, err)
		}
		if got, ok, err := r.svc.IssueNode(t.Context(), r.suite(moved)); err != nil || !ok || got != moved.NodeID {
			t.Errorf("the new place = %q, %v, %v; want %q", got, ok, err, moved.NodeID)
		}
	})
	t.Run("forge error", func(t *testing.T) {
		t.Parallel()
		boom := errors.New("forge down")
		r := newRig(t, func(o *rigOpts) {
			o.wrapForge = func(f *fake.Forge) intake.Forge { return failingGet{Forge: f, err: boom} }
		})
		if got, ok, err := r.svc.IssueNode(t.Context(), holdout.SuiteID{Repo: r.repo, Issue: 1}); !errors.Is(err, boom) || ok || got != "" {
			t.Errorf("IssueNode = %q, %v, %v; want the forge error", got, ok, err)
		}
	})
}

type mapVerifier map[holdout.Credential]holdout.Workload

func (m mapVerifier) Verify(_ context.Context, c holdout.Credential) (holdout.Workload, error) {
	w, ok := m[c]
	if !ok {
		return holdout.Workload{}, errors.New("unverified")
	}
	return w, nil
}

// unprocessed is the edits and closes of an issue that the factory has not processed yet.
func unprocessed() map[string]func(r *rig, i forge.Issue) {
	return map[string]func(r *rig, i forge.Issue){
		"title edit": func(r *rig, i forge.Issue) {
			if err := r.fg.EditIssueTitle(r.t.Context(), i.Repo, i.Number, "Quietly edited"); err != nil {
				r.t.Fatal(err)
			}
		},
		"body edit": func(r *rig, i forge.Issue) {
			if err := r.fg.EditIssue(r.t.Context(), i.Repo, i.Number, "quietly edited body"); err != nil {
				r.t.Fatal(err)
			}
		},
		"close": func(r *rig, i forge.Issue) {
			if err := r.fg.SetIssueState(r.t.Context(), i.Repo, i.Number, forge.IssueClosed); err != nil {
				r.t.Fatal(err)
			}
		},
		"empty content version": func(r *rig, i forge.Issue) {
			if err := r.fg.SetIssueContentVersion(r.t.Context(), i.Repo, i.Number, ""); err != nil {
				r.t.Fatal(err)
			}
		},
	}
}

func TestIntent_UnprocessedEditOrCloseIsPending(t *testing.T) { // INT-9, SEC-10
	t.Parallel()
	for name, act := range unprocessed() {
		t.Run(name, func(t *testing.T) {
			t.Parallel()
			r := newRig(t)
			i, _ := r.featurePlanned()
			r.eligible(i, head('a'))
			act(r, i)
			if diff := cmp.Diff(holdout.IntentState{Pending: true}, r.intent(i)); diff != "" {
				t.Errorf("intent (-want +got):\n%s", diff)
			}
		})
	}
}

// running is a halt state that is never halted.
type running struct{}

func (running) HaltedShared(context.Context, lostore.SharedReader) (bool, error) { return false, nil }

func (running) HaltedNow(context.Context) (bool, error) { return false, nil }
