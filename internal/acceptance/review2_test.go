// Copyright 2026 The Lightsout Authors
// SPDX-License-Identifier: Apache-2.0

package acceptance_test

import (
	"context"
	"encoding/json"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/elliott-davis/lightsout/internal/acceptance"
	"github.com/elliott-davis/lightsout/internal/forge"
	"github.com/elliott-davis/lightsout/internal/holdout"
	"github.com/elliott-davis/lightsout/internal/intake"
	"github.com/elliott-davis/lightsout/internal/store"
	"github.com/elliott-davis/lightsout/internal/verify"
)

// supersededWhileDead opens attempt 1, lets it lapse, and proposes and approves a successor suite: the next re-read
// finds a dead attempt whose pinned suite revision is superseded.
func (r *rig) supersededWhileDead() (first rowView, rev2 holdout.Revision) {
	r.t.Helper()
	first = r.startedRun()
	job := r.disp.all()[0]
	if _, err := r.ho.Open(r.t.Context(), holdout.Credential("runner:"+job.Assignment), job.RunID, 1); err != nil {
		r.t.Fatal(err)
	}
	r.clock.Advance(31 * time.Minute)
	b := r.bundle(r.rev, intentV1, nil)
	b.Files[0].Bytes = append(b.Files[0].Bytes, " successor"...)
	rev2, err := r.ho.Propose(r.t.Context(), "qe", b)
	if err != nil {
		r.t.Fatal(err)
	}
	r.review(rev2, intentV1)
	return first, rev2
}

func TestAcceptance_SupersededRetryWaitsForReadiness(t *testing.T) { // PIP-3, PIP-15
	t.Parallel()
	t.Run("a plan that is not handed off waits and later starts the new run", func(t *testing.T) {
		t.Parallel()
		r := newRig(t)
		first, rev2 := r.supersededWhileDead()
		r.plans.edit(func(v *intake.PlanView) { v.Revision = "plan-r2" }) // Committed still names the old revision
		grants, jobs := r.hc.grants.Load(), len(r.disp.all())
		r.mustReread()
		v := r.wantState("waiting")
		if v.Current.Verdict != "abandoned" || v.Current.RunID != first.Current.RunID {
			t.Fatalf("current = %+v, want the abandoned run", v.Current)
		}
		// The one grant call is the refused attempt on the superseded suite; no new run is granted or dispatched.
		if n := r.hc.grants.Load() - grants; n > 1 || len(r.disp.all()) != jobs || v.Seq != first.Seq {
			t.Errorf("a run started on a plan that is not handed off: %d grant calls, %d jobs, seq %d", n, len(r.disp.all())-jobs, v.Seq)
		}
		r.plans.edit(func(v *intake.PlanView) { v.Committed.PlanRevision = "plan-r2" })
		r.mustReread()
		nv := r.wantState("running")
		if nv.Current.Basis != "suite-superseded" || nv.Current.Record.SuiteRevision != string(rev2) || nv.Current.RunID == first.Current.RunID {
			t.Fatalf("run = %+v, want a new suite-superseded run on %s", nv.Current, rev2)
		}
	})
	t.Run("a plan with no intent neither panics nor starts", func(t *testing.T) {
		t.Parallel()
		r := newRig(t)
		r.supersededWhileDead()
		r.plans.edit(func(v *intake.PlanView) { v.Standing, v.Intent = false, nil })
		grants, jobs := r.hc.grants.Load(), len(r.disp.all())
		func() {
			defer func() {
				if p := recover(); p != nil {
					t.Fatalf("the re-read panicked: %v", p)
				}
			}()
			r.mustReread()
		}()
		// The one grant call is the refused attempt on the superseded suite.
		if n := r.hc.grants.Load() - grants; n > 1 || len(r.disp.all()) != jobs || r.row().Seq != 1 {
			t.Errorf("a run started with no approved intent: %d grant calls, %d jobs", n, len(r.disp.all())-jobs)
		}
	})
}

func TestAcceptance_PassWithUnrunRepairStaysOpen(t *testing.T) { // PIP-3, PIP-15
	t.Parallel()
	r := newRig(t)
	r.startedRun()
	r.repairMerge(103, sha4)
	r.mustReread()
	r.wantState("running")
	r.finishRun(allPass())
	if !slices.Contains(r.openSet(), r.issue.Number) {
		t.Fatalf("open set = %v, want the feature kept for the repair no run covers", r.openSet())
	}
	if q := r.qualReason(); q.Passed || q.Reason != acceptance.QualStaleCandidate {
		t.Fatalf("qualification = %+v", q)
	}
	r.cands.set(candidateOf(sha4), nil)
	r.clock.Advance(2 * time.Minute)
	if err := r.svc.Task().Run(t.Context()); err != nil {
		t.Fatal(err)
	}
	r.mustReread()
	v := r.wantState("running")
	if v.Current.Basis != "feature-merge" || !slices.Contains(v.Current.Contains, sha4) {
		t.Fatalf("run = %+v", v.Current)
	}
}

// cappedRig is a feature blocked at the repair cap.
func cappedRig(t *testing.T) *rig {
	t.Helper()
	r := newRig(t)
	r.startedRun()
	r.failAndRepair()
	r.repairMerge(103, sha4)
	r.mustReread()
	r.wantState("running")
	r.failAndRepair()
	r.repairMerge(104, strings.Repeat("9", 40))
	r.mustReread()
	r.finishRun(failing("toggle", "persist"))
	if v := r.wantState("blocked"); v.WaitReason != "repair-cap" {
		t.Fatalf("row = %+v", v)
	}
	return r
}

func TestAcceptance_BlockedReasonSurvives(t *testing.T) { // PIP-15
	t.Parallel()
	t.Run("closing and reopening a capped feature keeps the reason", func(t *testing.T) {
		t.Parallel()
		r := cappedRig(t)
		if err := r.fg.SetIssueState(t.Context(), r.repo, r.issue.Number, forge.IssueClosed); err != nil {
			t.Fatal(err)
		}
		r.mustReread()
		if v := r.wantState("blocked"); v.WaitReason != "repair-cap" {
			t.Errorf("wait reason after the close = %q", v.WaitReason)
		}
		if err := r.fg.SetIssueState(t.Context(), r.repo, r.issue.Number, forge.IssueOpen); err != nil {
			t.Fatal(err)
		}
		r.mustReread()
		if v := r.wantState("blocked"); v.WaitReason != "repair-cap" {
			t.Errorf("wait reason after the reopen = %q", v.WaitReason)
		}
	})
	t.Run("a correction with no candidate keeps the reason", func(t *testing.T) {
		t.Parallel()
		r := cappedRig(t)
		failed := r.row().Current.RunID
		b := r.bundle(r.rev, intentV1, &holdout.Correction{Replaces: r.rev, FailedRun: failed, Reason: "the test was wrong"})
		b.Files[0].Bytes = append(b.Files[0].Bytes, " corrected"...)
		rev2, err := r.ho.Propose(t.Context(), "qe", b)
		if err != nil {
			t.Fatal(err)
		}
		r.review(rev2, intentV1)
		r.cands.set(acceptance.Candidate{}, acceptance.ErrCandidateUnavailable)
		r.mustReread()
		if v := r.wantState("blocked"); v.WaitReason != "repair-cap" {
			t.Errorf("wait reason = %q, want the terminal reason kept", v.WaitReason)
		}
	})
}

func TestAcceptance_BlockedFeatureNotReadyStaysOutOfOpenSet(t *testing.T) { // PIP-15
	t.Parallel()
	r := cappedRig(t)
	if got := r.openSet(); len(got) != 0 {
		t.Fatalf("open set = %v, want empty", got)
	}
	r.plans.edit(func(v *intake.PlanView) { v.Revision = "plan-r3" })
	r.mustReread()
	if got := r.openSet(); len(got) != 0 {
		t.Errorf("open set = %v, want a blocked feature to stay out", got)
	}
	if v := r.wantState("blocked"); v.WaitReason != "repair-cap" {
		t.Errorf("wait reason = %q", v.WaitReason)
	}
}

func TestAcceptance_MergeBlockSurvivesRebind(t *testing.T) { // PIP-3, SEC-10
	t.Parallel()
	r := newRig(t)
	r.merges.mu.Lock()
	r.merges.by[101] = verify.MergeRecord{Commit: sha1, At: r.now(), HadPass: false}
	r.merges.mu.Unlock()
	r.mustReread()
	if v := r.wantState("blocked"); v.WaitReason != "merged-without-pass" {
		t.Fatalf("row = %+v", v)
	}
	r.plans.edit(func(v *intake.PlanView) {
		v.Revision = "plan-r2"
		v.Committed.PlanRevision = "plan-r2"
		v.Bindings = []intake.Binding{{PR: "a", Change: "chg-a", Number: 201}, {PR: "b", Change: "chg-b", Number: 102}}
	})
	r.mergePR(201, "a", sha1, true)
	r.mergePR(102, "b", sha2, true)
	r.mustReread()
	if v := r.wantState("blocked"); v.WaitReason != "merged-without-pass" {
		t.Errorf("row = %+v, want the block kept after the rebind", v)
	}
	r.wantNoRun("a rebound plan pull request")
	if q := r.qualReason(); q.Passed {
		t.Errorf("qualification = %+v", q)
	}
}

func TestQualification_UnforgedPassQualifies(t *testing.T) { // SEC-11, PIP-3
	t.Parallel()
	r := newRig(t)
	r.startedRun()
	r.finishRun(allPass())
	if q := r.qualReason(); !q.Passed || q.Reason != acceptance.QualQualified {
		t.Errorf("qualification = %+v, want it qualified", q)
	}
}

func TestQualification_RunNotFinalDenied(t *testing.T) { // SEC-11, PIP-3
	t.Parallel()
	// forge rewrites the feature row to say passed, over whatever the holdout store holds.
	forgeRow := func(r *rig, edit func(cur map[string]any)) {
		raw, ok := r.rowRaw("f:" + r.issue.NodeID)
		if !ok {
			t.Fatal("no feature row")
		}
		var m map[string]any
		if err := json.Unmarshal(raw.Payload, &m); err != nil {
			t.Fatal(err)
		}
		cur := objectOf(t, m, "current")
		m["state"], m["passed_plan_revision"] = "passed", planR1
		cur["verdict"], cur["plan_revision"] = "passed", planR1
		edit(cur)
		out, err := json.Marshal(m)
		if err != nil {
			t.Fatal(err)
		}
		raw.Payload = out
		if err := r.st.Tx(t.Context(), func(ctx context.Context, tx store.Txn) error {
			_, perr := tx.Put(ctx, raw, raw.Version, "")
			return perr
		}); err != nil {
			t.Fatal(err)
		}
	}
	cases := []struct {
		name  string
		setup func(r *rig)
		edit  func(cur map[string]any)
	}{
		{"the run failed", func(r *rig) { r.startedRun(); r.finishRun(failing("toggle")) }, func(map[string]any) {}},
		{"the run is not final", func(r *rig) { r.startedRun() }, func(map[string]any) {}},
		{"the candidate differs", func(r *rig) { r.startedRun(); r.finishRun(allPass()) }, func(cur map[string]any) {
			objectOf(t, cur, "record")["candidate_sha"] = sha4
		}},
		{"the suite revision differs", func(r *rig) { r.startedRun(); r.finishRun(allPass()) }, func(cur map[string]any) {
			objectOf(t, cur, "record")["suite_revision"] = "rev-other"
		}},
		{"the artifact digest differs", func(r *rig) { r.startedRun(); r.finishRun(allPass()) }, func(cur map[string]any) {
			objectOf(t, cur, "record")["artifact_digest"] = "sha256:" + strings.Repeat("0", 64)
		}},
		{"the stored run is another issue's", func(r *rig) {
			r.startedRun()
			r.finishRun(allPass())
			// The store answers for a run of another suite of the same repository.
			r.hc.tamper = func(res *holdout.RunResult) {
				res.Suite = holdout.SuiteID{Repo: r.repo, Issue: r.issue.Number + 1}
				res.Record.RunID = "run-of-another-issue"
			}
		}, func(map[string]any) {}},
		{"the run was recorded under another intent", func(r *rig) {
			r.startedRun()
			r.finishRun(allPass())
			r.intents.set(holdout.IntentState{Approved: "intent-2", ScenarioIDs: []string{"persist", "toggle"}})
			r.plans.edit(func(v *intake.PlanView) { v.Intent.Revision = "intent-2" })
		}, func(cur map[string]any) {
			objectOf(t, cur, "record")["intent_revision"] = "intent-2"
		}},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			r := newRig(t)
			tc.setup(r)
			forgeRow(r, tc.edit)
			if q := r.qualReason(); q.Passed || q.Reason != acceptance.QualRunNotFinal {
				t.Errorf("qualification = %+v, want it denied with %s", q, acceptance.QualRunNotFinal)
			}
		})
	}
}

func TestState_CurrentFixtureDecodes(t *testing.T) { // PIP-3
	t.Parallel()
	r := newRig(t)
	row := store.Row{Kind: store.KindAcceptance, ID: "f:" + r.issue.NodeID, Repo: string(r.repo), SchemaVersion: 1, Payload: json.RawMessage(featureJSON(r, ``, 1))}
	if err := r.st.Tx(t.Context(), func(ctx context.Context, tx store.Txn) error {
		_, err := tx.Put(ctx, row, 0, "")
		return err
	}); err != nil {
		t.Fatal(err)
	}
	r.mustReread()
}

// objectOf is the JSON object under a key of a decoded row.
func objectOf(t *testing.T, m map[string]any, key string) map[string]any {
	t.Helper()
	o, ok := m[key].(map[string]any)
	if !ok {
		t.Fatalf("%s is not an object", key)
	}
	return o
}
