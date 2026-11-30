// Copyright 2026 The Lightsout Authors
// SPDX-License-Identifier: Apache-2.0

package union_test

import (
	"bytes"
	"context"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/elliott-davis/lightsout/internal/acceptance"
	"github.com/elliott-davis/lightsout/internal/forge"
	"github.com/elliott-davis/lightsout/internal/store"
)

func TestUnion_TransferredFeatureNotEligibleInOldRepo(t *testing.T) { // PIP-15, SEC-10, PIP-3
	t.Parallel()
	const repoB forge.RepoID = "other/app"
	cases := []struct {
		name string
		want acceptance.Qualification
	}{
		{"the old place answers no-plan", acceptance.Qualification{Reason: acceptance.QualNoPlan}},
		{"the old place answers not-passed", acceptance.Qualification{Reason: acceptance.QualNotPassed}},
		{"a lookup keyed by node would answer the new place's pass", acceptance.Qualification{
			Passed: true, Reason: acceptance.QualQualified, RunID: "run-b", PlanRevision: "plan-1", IntentRevision: "intent-1",
		}},
	}
	for i, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			r := newRig(t)
			f := r.newFeature("f", "featA")
			g := r.newFeature("g", "featB")
			r.pass(f, "run-f")
			r.pass(g, "run-g")

			// The feature is transferred to B: intake's plan names B and the same number.
			r.plans.mu.Lock()
			r.plans.repos[f.issue.NodeID] = repoB
			r.plans.mu.Unlock()
			q := tc.want
			if q.Passed {
				q.CandidateSHA = f.sha
			}
			r.accepted.setAt(r.repo, f.issue.Number, q)

			r.passAtNewPlace(f, repoB)

			r.clock.Advance(3 * time.Hour)
			v := r.startTrain()
			var nodes []string
			for _, x := range v.Features {
				nodes = append(nodes, x.Node)
			}
			if !slices.Contains(nodes, g.issue.NodeID) || slices.Contains(nodes, f.issue.NodeID) {
				t.Errorf("train features = %v, want g and not f", nodes)
			}
			if i == 0 && slices.Contains(r.pendingNodes(), f.issue.NodeID) {
				t.Errorf("pending = %v, want f gone from A's queue", r.pendingNodes())
			}
			for _, req := range r.cands.requests() {
				if slices.Contains(req.Contains, f.sha) {
					t.Errorf("a candidate request from A contains f's commit: %+v", req)
				}
			}
		})
	}
}

// passAtNewPlace is the pass of a transferred feature observed at its new repository: it lands in that repository's
// schedule row and leaves the old one's bytes and version alone.
func (r *rig) passAtNewPlace(f *feature, repoB forge.RepoID) {
	t := r.t
	t.Helper()
	schedA, _ := r.rowRaw("sched:" + repoHex(r.repo))
	err := r.st.Tx(t.Context(), func(ctx context.Context, tx store.Txn) error {
		return r.svc.FeaturePassed(ctx, tx, acceptance.PassObservation{
			Repo: repoB, Node: f.issue.NodeID, Number: f.issue.Number, RunID: "run-b", CandidateSHA: f.sha,
			PlanRevision: "plan-1", IntentRevision: "intent-1",
		})
	})
	if err != nil {
		t.Fatalf("FeaturePassed at B: %v", err)
	}
	afterA, _ := r.rowRaw("sched:" + repoHex(r.repo))
	if !bytes.Equal(afterA.Payload, schedA.Payload) || afterA.Version != schedA.Version {
		t.Fatalf("a pass at B changed A's schedule row:\n%s\n%s", schedA.Payload, afterA.Payload)
	}
	schedB, ok := r.rowRaw("sched:" + repoHex(repoB))
	if !ok || !strings.Contains(string(schedB.Payload), f.issue.NodeID) || !strings.Contains(string(schedB.Payload), "run-b") {
		t.Fatalf("B's schedule row = %s, want f's node with run-b", schedB.Payload)
	}
}
