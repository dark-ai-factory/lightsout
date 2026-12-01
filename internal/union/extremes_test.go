// Copyright 2026 The Lightsout Authors
// SPDX-License-Identifier: Apache-2.0

package union_test

import (
	"slices"
	"strings"
	"testing"

	"github.com/elliott-davis/lightsout/internal/candidate"
)

// wantExtremeRejected checks that the train dropped the proposal at its start as an unsatisfiable all-on extreme, with
// the whole path of a rejected proposal: the audit, the page and the consumed queue entry.
func wantExtremeRejected(t *testing.T, r *rig, v trainView) {
	t.Helper()
	if len(v.Unsatisfiable) != 0 || v.ProposalRef != "" {
		t.Fatalf("unsatisfiable = %v, proposal = %q: the proposal must be dropped, not run with a missing leg", v.Unsatisfiable, v.ProposalRef)
	}
	if !slices.Contains(v.Reasons, "proposal-rejected") {
		t.Errorf("reasons = %v, want proposal-rejected", v.Reasons)
	}
	found := false
	for _, rj := range v.Rejections {
		found = found || (rj.Leg == "all-on" && rj.Code == string(candidate.CodeUnsatisfiableExtreme))
	}
	if !found {
		t.Errorf("rejections = %+v, want all-on %s", v.Rejections, candidate.CodeUnsatisfiableExtreme)
	}
	if got := r.audits("proposal-rejected"); len(got) != 1 {
		t.Errorf("proposal-rejected audits = %d, want 1", len(got))
	}
	if got := r.pagesWithPrefix("union-page:proposal-rejected:"); len(got) != 1 {
		t.Errorf("proposal-rejected pages = %v, want 1", got)
	}
	if len(r.sched().Proposals) != 0 {
		t.Errorf("the rejected proposal is still queued: %+v", r.sched().Proposals)
	}
}

// wantProposalNotQualified checks that the exact manifest of the proposal, with its dependencies, never qualified.
func wantProposalNotQualified(t *testing.T, r *rig, deps []candidate.Dependency, values map[string]string) {
	t.Helper()
	m, err := candidate.Build(t.Context(), r.trees, r.ver, candidate.Input{
		Forge: forgeName, Repo: r.repo, Source: sha(3), ArtifactDigest: digest(1), Policy: r.pol.view.Effective,
		Proposal: values, Dependencies: deps,
	})
	if err != nil {
		t.Fatalf("Build: %v", err)
	}
	if ok, qerr := r.svc.Qualified(t.Context(), r.repo, m.ID()); qerr != nil || ok {
		t.Errorf("Qualified(proposal manifest) = %v, %v", ok, qerr)
	}
}

// wantRejectionDetail checks that the all-on unsatisfiable-extreme rejection carries the closure code as its detail.
func wantRejectionDetail(t *testing.T, v trainView, detail string) {
	t.Helper()
	for _, rj := range v.Rejections {
		if rj.Leg == "all-on" && rj.Code == string(candidate.CodeUnsatisfiableExtreme) {
			if rj.Detail != detail {
				t.Errorf("rejection detail = %q, want %q", rj.Detail, detail)
			}
			return
		}
	}
	t.Errorf("rejections = %+v, want all-on %s", v.Rejections, candidate.CodeUnsatisfiableExtreme)
}

// wantReceiptRejection checks that the last receipt on the feature lists the rejected extreme.
func wantReceiptRejection(t *testing.T, r *rig, f *feature, detail string) {
	t.Helper()
	cs := r.comments(f)
	if body := cs[len(cs)-1].Body; !strings.Contains(body, "all-on: unsatisfiable-extreme ("+detail+")") {
		t.Errorf("the receipt does not list the rejection:\n%s", body)
	}
}

// A proposal's own dependencies must never let a train skip the all-on or all-off leg and still qualify: in v1 every
// dependency is caller-supplied, so the proposal is rejected and consumed and the train runs without it.
func TestTrain_ProposalDependencyDroppingExtremeDoesNotQualify(t *testing.T) { // PIP-5, SEC-11 (caller-dependency-skips-extreme)
	t.Parallel()
	t.Run("unaccepted prerequisite", func(t *testing.T) {
		t.Parallel()
		r := newRig(t)
		a := r.newFeature("a", "featA")
		c := r.newFeature("c", "prereq") // featB is in the tree, but no feature owns it
		r.pass(a, "run-a")
		r.pass(c, "run-c")
		deps := []candidate.Dependency{{Switch: "prereq", When: "on", Requires: "featB", Is: "on"}}
		req := r.aloneRequest("a-alone", a, map[string]string{"featA": "on"})
		req.Dependencies = deps
		if err := r.svc.Propose(t.Context(), r.repo, req); err != nil {
			t.Fatal(err)
		}
		v := r.startTrain()
		wantExtremeRejected(t, r, v)
		wantRejectionDetail(t, v, candidate.UnsatUnacceptedPrerequisite)
		r.ci(allSuccess)
		done := r.finishTrain()
		for _, j := range r.disp.unique() {
			if flagVariant(j, "featB") == "on" {
				t.Errorf("a %s job ran featB on, which no accepted feature owns", j.Gate.CheckID)
			}
		}
		for _, m := range done.Manifests {
			for _, fv := range r.manifest(m.ID).Flags() {
				if fv.Key == "featB" && fv.Mode == candidate.ModeFixed && fv.Variant == "on" {
					t.Errorf("manifest %s fixes featB on", m.ID)
				}
			}
		}
		wantProposalNotQualified(t, r, deps, map[string]string{"featA": "on"})
		wantReceiptRejection(t, r, a, candidate.UnsatUnacceptedPrerequisite)
	})
	t.Run("conflict with an accepted switch", func(t *testing.T) {
		t.Parallel()
		r := newRig(t)
		a := r.newFeature("a", "featA")
		b := r.newFeature("b", "featB")
		r.pass(a, "run-a")
		r.pass(b, "run-b")
		deps := []candidate.Dependency{{Switch: "featA", When: "on", Requires: "featB", Is: "off"}}
		req := r.aloneRequest("a-alone", a, map[string]string{"featA": "on"})
		req.Dependencies = deps
		if err := r.svc.Propose(t.Context(), r.repo, req); err != nil {
			t.Fatal(err)
		}
		v := r.startTrain()
		wantExtremeRejected(t, r, v)
		wantRejectionDetail(t, v, candidate.UnsatConflictsAccepted)
		r.ci(allSuccess)
		r.finishTrain()
		for _, j := range r.disp.unique() {
			if flagVariant(j, "featA") == "on" && flagVariant(j, "featB") != "on" {
				t.Errorf("a %s job ran the mix the proposal's dependency asked for", j.Gate.CheckID)
			}
		}
		wantProposalNotQualified(t, r, deps, map[string]string{"featA": "on", "featB": "off"})
		wantReceiptRejection(t, r, a, candidate.UnsatConflictsAccepted)
	})
}
