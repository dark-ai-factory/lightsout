// Copyright 2026 The Lightsout Authors
// SPDX-License-Identifier: Apache-2.0

package union_test

import (
	"errors"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/elliott-davis/lightsout/internal/candidate"
	"github.com/elliott-davis/lightsout/internal/union"
)

// failsWhenAOn makes every job whose featA switch is on block its gate. The conclusion is neutral, not failure: the gate
// is blocked but no definite failure starts a recovery, so these tests see trains carried as they always were.
func failsWhenAOn(j union.Job) candidate.Conclusion {
	if flagVariant(j, "featA") == "on" {
		return candidate.ConclusionNeutral
	}
	return candidate.ConclusionSuccess
}

func (r *rig) pagesWithPrefix(prefix string) []string {
	var out []string
	for _, k := range r.pager.keys() {
		if strings.HasPrefix(k, prefix) {
			out = append(out, k)
		}
	}
	return out
}

func (r *rig) pendingOf(f *feature) (finished int, ok bool) {
	for _, e := range r.sched().Pending {
		if e.Node == f.issue.NodeID {
			return e.Finished, true
		}
	}
	return 0, false
}

func TestTrain_CarriedCulpritParkedAfterTwoTrains(t *testing.T) { // PIP-5, P6
	t.Parallel()
	r := newRig(t)
	ctx := t.Context()
	a := r.newFeature("a", "featA")
	b := r.newFeature("b", "featB")
	c := r.newFeature("c", "prereq")
	r.ci(failsWhenAOn)
	// Train 1 carries A alone and is blocked.
	r.pass(a, "run-a")
	r.startTrain()
	if v := r.finishTrain(); v.State != "blocked" {
		t.Fatalf("train 1 = %s", v.State)
	}
	if n, ok := r.pendingOf(a); !ok || n != 1 {
		t.Fatalf("A after one train: finished %d, pending %v", n, ok)
	}
	// Train 2 carries B and A: blocked again, and A has now been carried through two trains.
	r.pass(b, "run-b")
	r.clock.Advance(2 * time.Hour)
	r.mustReread()
	v2 := r.wantState(2, "running")
	if len(v2.Features) != 2 {
		t.Fatalf("train 2 features = %+v", v2.Features)
	}
	if v2 = r.finishTrain(); v2.State != "blocked" {
		t.Fatalf("train 2 = %s", v2.State)
	}
	if _, ok := r.pendingOf(a); ok {
		t.Fatal("A is still pending after two finished trains")
	}
	if n, ok := r.pendingOf(b); !ok || n != 1 {
		t.Fatalf("B after one train: finished %d, pending %v", n, ok)
	}
	parked := r.audits("feature-parked")
	if len(parked) != 1 || parked[0].Attrs["node"] != a.issue.NodeID || parked[0].Attrs["run"] != "run-a" || parked[0].Attrs["train"] != v2.ID {
		t.Fatalf("feature-parked audits = %+v", parked)
	}
	if got := r.pagesWithPrefix("union-page:feature-parked:"); len(got) != 1 || !strings.HasSuffix(got[0], ":run-a") {
		t.Fatalf("feature-parked pages = %v", got)
	}
	// The feature row keeps the last verdict.
	if q, err := r.svc.SwitchQualification(ctx, r.repo, a.issue.NodeID); err != nil || q.Status != "union-blocked" {
		t.Errorf("A after parking = %+v, %v", q, err)
	}
	// Train 3 no longer carries A: C joins B, and it qualifies them both.
	r.pass(c, "run-c")
	r.clock.Advance(2 * time.Hour)
	r.mustReread()
	if v3 := r.finishTrain(); v3.State != "qualified" {
		t.Fatalf("train 3 = %s %v", v3.State, v3.Reasons)
	}
	for _, f := range []*feature{b, c} {
		if q, err := r.svc.SwitchQualification(ctx, r.repo, f.issue.NodeID); err != nil || q.Status != "union-qualified" {
			t.Errorf("%s = %+v, %v", f.key, q, err)
		}
	}
	// Re-reads page and audit nothing more for the parked feature.
	for range 3 {
		r.tick()
	}
	if n := len(r.pagesWithPrefix("union-page:feature-parked:")); n != 1 {
		t.Errorf("%d feature-parked pages after re-reads, want 1", n)
	}
	if n := len(r.audits("feature-parked")); n != 1 {
		t.Errorf("%d feature-parked audits after re-reads, want 1", n)
	}
	// A new run of A joins the queue again, with a fresh count.
	r.pass(a, "run-a2")
	if n, ok := r.pendingOf(a); !ok || n != 0 {
		t.Errorf("A re-added: finished %d, pending %v", n, ok)
	}
}

func TestTrain_PendingFullOfCarriedDrains(t *testing.T) { // PIP-11, P6
	t.Parallel()
	r := newRigWith(t, rigOpts{cfg: func(c *union.Config) { c.MaxPending = 2 }})
	a := r.newFeature("a", "featA")
	b := r.newFeature("b", "featB")
	c := r.newFeature("c", "prereq")
	r.ci(failsWhenAOn)
	r.pass(a, "run-a")
	r.pass(b, "run-b")
	r.startTrain()
	if v := r.finishTrain(); v.State != "blocked" {
		t.Fatalf("train 1 = %s", v.State)
	}
	// The queue is full of carried features: C's pass is deferred.
	if err := r.observe(c, "run-c"); !errors.Is(err, union.ErrPendingFull) {
		t.Fatalf("observe C: %v, want ErrPendingFull", err)
	}
	// The next due slot runs the carried features, which drains the queue.
	r.clock.Advance(2 * time.Hour)
	r.mustReread()
	v2 := r.wantState(2, "running")
	if len(v2.Features) != 2 {
		t.Fatalf("train 2 features = %+v, want the carried A and B", v2.Features)
	}
	if v2 = r.finishTrain(); v2.State != "blocked" {
		t.Fatalf("train 2 = %s", v2.State)
	}
	if got := r.sched().Pending; len(got) != 0 {
		t.Fatalf("pending = %+v, want A and B parked", got)
	}
	if n := len(r.audits("feature-parked")); n != 2 {
		t.Errorf("%d feature-parked audits, want 2", n)
	}
	// C's next pass lands and C joins a train that qualifies.
	r.pass(c, "run-c")
	r.clock.Advance(2 * time.Hour)
	r.mustReread()
	v3 := r.finishTrain()
	if v3.State != "qualified" || len(v3.Features) != 1 {
		t.Fatalf("train 3 = %s with %d features", v3.State, len(v3.Features))
	}
}

func TestTrain_ZeroMatrixRowIsNeverQualified(t *testing.T) { // PIP-5
	t.Parallel()
	r, _ := oneFeatureTrain(t)
	v := r.startTrain()
	r.ci(allSuccess)
	r.tamper("train:"+repoHex(r.repo)+":1", func(m jsonObject) {
		m.set("manifests", []any{})
		m.set("legs", map[string]any{})
	})
	r.mustReread()
	if s := r.sched(); s.Stop == nil || s.Stop.Reason != "train-row-damaged" {
		t.Fatalf("schedule = %+v, want the line stopped on a damaged train row", s)
	}
	if _, ok := r.rowRaw("qual:" + repoHex(r.repo) + ":" + strings.TrimPrefix(v.Legs["exact"], "sha256:")); ok {
		t.Error("a qual row was written for a train with no matrix")
	}
	if len(r.audits("qualified")) != 0 {
		t.Error("a train with no matrix was audited as qualified")
	}
}

func TestSwitchQualification_ProposalSettingSwitchOffDoesNotQualify(t *testing.T) { // FLG-3, PIP-5
	t.Parallel()
	r := newRig(t)
	a := r.newFeature("a", "featA")
	r.pass(a, "run-a")
	if err := r.svc.Propose(t.Context(), r.repo, r.aloneRequest("a-off", a, map[string]string{"featA": "off"})); err != nil {
		t.Fatal(err)
	}
	r.startTrain()
	r.ci(allSuccess)
	v := r.finishTrain()
	if v.State != "qualified" {
		t.Fatalf("train = %s %v", v.State, v.Reasons)
	}
	q, err := r.svc.SwitchQualification(t.Context(), r.repo, a.issue.NodeID)
	if err != nil || q.Status == "union-qualified" || q.ManifestID != "" {
		t.Errorf("qualification = %+v, %v: the exact manifest has the switch off", q, err)
	}
	// The proposal set A off and no failing leg turned it on: the train is no evidence about A, and does not count it (P6).
	if n, ok := r.pendingOf(a); !ok || n != 0 {
		t.Errorf("A is counted: finished %d, pending %v", n, ok)
	}
	for _, l := range r.labels(a) {
		t.Errorf("label %q on a feature the train did not qualify", l)
	}
}

func TestPropose_DormantDependencyCannotTurnOnUnacceptedSwitch(t *testing.T) { // PIP-3, SEC-11
	t.Parallel()
	r := newRig(t)
	ctx := t.Context()
	a := r.newFeature("a", "featA") // featB has no feature that passed
	r.pass(a, "run-a")
	req := r.aloneRequest("dormant", a, map[string]string{"featB": "on"})
	req.Dependencies = []candidate.Dependency{{Switch: "featA", When: "on", Requires: "featB", Is: "on"}}
	if err := r.svc.Propose(ctx, r.repo, req); err != nil {
		t.Fatal(err)
	}
	r.startTrain()
	r.ci(allSuccess)
	v := r.finishTrain()
	if got := r.audits("proposal-rejected"); len(got) != 1 {
		t.Fatalf("proposal-rejected audits = %+v", got)
	}
	if len(r.sched().Proposals) != 0 {
		t.Error("the rejected proposal was not consumed")
	}
	for _, m := range v.Manifests {
		for _, fv := range r.manifest(m.ID).Flags() {
			if fv.Key == "featB" && fv.Mode == candidate.ModeFixed && fv.Variant == "on" {
				t.Errorf("manifest %s fixes featB on", m.ID)
			}
		}
	}
	bad := r.manifestOf(sha(3), digest(1), map[string]string{"featA": "on", "featB": "on"})
	if ok, err := r.svc.Qualified(ctx, r.repo, bad.ID()); err != nil || ok {
		t.Errorf("Qualified(featB on) = %v, %v", ok, err)
	}
}

func TestPropose_DependencyCannotTurnOnUnacceptedSwitch(t *testing.T) { // PIP-5, SEC-11
	t.Parallel()
	r := newRig(t)
	ctx := t.Context()
	a := r.newFeature("a", "featA") // featB has no feature that passed
	r.pass(a, "run-a")
	req := r.aloneRequest("firing", a, map[string]string{"featA": "on", "featB": "on"})
	req.Dependencies = []candidate.Dependency{{Switch: "featA", When: "on", Requires: "featB", Is: "on"}}
	if err := r.svc.Propose(ctx, r.repo, req); err != nil {
		t.Fatal(err)
	}
	r.startTrain()
	r.ci(allSuccess)
	v := r.finishTrain()
	if got := r.audits("proposal-rejected"); len(got) != 1 {
		t.Fatalf("proposal-rejected audits = %+v", got)
	}
	if len(r.sched().Proposals) != 0 {
		t.Error("the rejected proposal was not consumed")
	}
	for _, m := range v.Manifests {
		for _, fv := range r.manifest(m.ID).Flags() {
			if fv.Key == "featB" && fv.Mode == candidate.ModeFixed && fv.Variant == "on" {
				t.Errorf("manifest %s fixes featB on", m.ID)
			}
		}
	}
	bad := r.manifestOf(sha(3), digest(1), map[string]string{"featA": "on", "featB": "on"})
	if ok, err := r.svc.Qualified(ctx, r.repo, bad.ID()); err != nil || ok {
		t.Errorf("Qualified(featB on) = %v, %v", ok, err)
	}
}

func TestRecovery_DormantProposalDependencyNeverReachesProbes(t *testing.T) { // PIP-5, REC-1
	t.Parallel()
	r := newRig(t)
	a := r.newFeature("a", "featA")
	c := r.newFeature("c", "prereq") // an accepted bystander of the proposal; featB has no feature that passed
	r.pass(a, "run-a")
	r.pass(c, "run-c")
	req := r.aloneRequest("a-alone", a, map[string]string{"featA": "on"})
	req.Dependencies = []candidate.Dependency{{Switch: "prereq", When: "on", Requires: "featB", Is: "on"}}
	if err := r.svc.Propose(t.Context(), r.repo, req); err != nil {
		t.Fatal(err)
	}
	r.ci(failsWhen("featA"))
	v := r.startTrain()
	if _, built := v.Legs["all-on"]; built || !slices.Equal(v.Unsatisfiable["all-on"], []string{candidate.UnsatUnacceptedPrerequisite}) {
		t.Fatalf("legs = %v, unsatisfiable = %v: all-on would turn on featB, which no feature owns", v.Legs, v.Unsatisfiable)
	}
	if v.Legs["exact"] == "" {
		t.Fatalf("legs = %v: the exact leg must be built", v.Legs)
	}
	r.settled()
	failed := r.wantState(1, "blocked")
	if !failed.RecoveryStarted {
		t.Fatalf("train 1 started no recovery: %+v", failed)
	}
	rec := r.recovery(1)
	if _, ok := rec.Target["featB"]; ok {
		t.Errorf("target = %v: it sets featB", rec.Target)
	}
	if len(rec.Probes) == 0 {
		t.Error("the recovery ran no probe")
	}
	if got := r.stopReason(); got == "probe-rejected" {
		t.Errorf("stop = %q: a probe was built from a dependency that turns on an unaccepted switch", got)
	}
	for _, p := range rec.Probes {
		if p.Manifest == "" {
			continue
		}
		for _, fv := range r.manifest(p.Manifest).Flags() {
			if fv.Key == "featB" && fv.Mode == candidate.ModeFixed && fv.Variant == "on" {
				t.Errorf("probe %s fixes featB on", p.Train)
			}
		}
	}
}
