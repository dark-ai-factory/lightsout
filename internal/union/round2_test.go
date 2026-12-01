// Copyright 2026 The Lightsout Authors
// SPDX-License-Identifier: Apache-2.0

package union_test

import (
	"context"
	"errors"
	"fmt"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/elliott-davis/lightsout/internal/acceptance"
	"github.com/elliott-davis/lightsout/internal/candidate"
	"github.com/elliott-davis/lightsout/internal/forge"
	"github.com/elliott-davis/lightsout/internal/store"
	"github.com/elliott-davis/lightsout/internal/union"
)

// tooManyJobs is a config under which a train of two manifests with two mandatory gates needs more jobs than a train
// may have, so it aborts at start.
func tooManyJobs(c *union.Config) { c.MaxAttempts = 600 }

func TestTrain_IsolatedThenAbortDoesNotRepeat(t *testing.T) { // PIP-11, P6
	t.Parallel()
	t.Run("aborted at start", func(t *testing.T) {
		t.Parallel()
		r := newRigWith(t, rigOpts{cfg: tooManyJobs})
		ghost := r.newFeature("g", "ghost") // the candidate's tree has no such switch
		a := r.newFeature("a", "featA")
		r.pass(ghost, "run-g")
		r.pass(a, "run-a")
		for range 4 {
			r.mustReread()
			r.clock.Advance(time.Minute)
		}
		r.clock.Advance(5 * time.Hour)
		for range 3 {
			r.mustReread()
			r.clock.Advance(time.Minute)
		}
		if n := r.trainRows(); n != 1 {
			t.Fatalf("train rows = %d, want the one aborted train", n)
		}
		if v := r.wantState(1, "aborted"); v.Reason != "too-many-jobs" {
			t.Errorf("reason = %q", v.Reason)
		}
		if n := len(r.comments(a)); n != 1 {
			t.Errorf("comments on the good issue = %d, want one receipt", n)
		}
		if n := len(r.comments(ghost)); n != 0 {
			t.Errorf("comments on the isolated issue = %d", n)
		}
		if got := r.pager.keys(); len(got) != 1 {
			t.Errorf("pages = %v, want one", got)
		}
	})
	t.Run("aborted while running", func(t *testing.T) {
		t.Parallel()
		r := newRig(t)
		ghost := r.newFeature("g", "ghost")
		a := r.newFeature("a", "featA")
		r.pass(ghost, "run-g")
		r.pass(a, "run-a")
		v := r.startTrain()
		if len(v.Features) != 1 || v.Features[0].SwitchKey != "featA" {
			t.Fatalf("features = %+v, want the train isolated to A", v.Features)
		}
		// The policy view keeps its revisions but not its gates: the results cannot be judged.
		r.pol.set(policyView(sha(10), sha(11), unionGate("unit", sha(12), true)))
		r.ci(allSuccess)
		r.tick()
		if got := r.wantState(1, "aborted").Reason; got != "qualification-error" {
			t.Fatalf("reason = %q", got)
		}
		jobs := len(r.disp.all())
		for range 5 {
			r.tick()
		}
		r.clock.Advance(5 * time.Hour)
		for range 3 {
			r.tick()
		}
		if n := r.trainRows(); n != 1 || len(r.disp.all()) != jobs {
			t.Errorf("train rows = %d, jobs %d -> %d: the same inputs ran again", n, jobs, len(r.disp.all()))
		}
		if got := r.pager.keys(); len(got) != 1 {
			t.Errorf("pages = %v, want one", got)
		}
	})
}

func TestTrain_CarriedFeaturesNeverStarveNewlyAccepted(t *testing.T) { // PIP-11, PIP-5
	t.Parallel()
	r := newRig(t)
	flags := map[string]string{}
	for i := range 65 {
		flags[fmt.Sprintf("feat%02d", i)] = offBool
	}
	r.trees.set(sha(3), mkTree(t, flags))
	var feats []*feature
	for i := range 65 {
		feats = append(feats, r.newFeature(fmt.Sprintf("f%02d", i), fmt.Sprintf("feat%02d", i)))
	}
	for _, f := range feats[:64] {
		r.pass(f, "run-"+f.key)
	}
	r.startTrain()
	r.ci(func(j union.Job) candidate.Conclusion {
		if j.Gate.CheckID == "unit" {
			return candidate.ConclusionNeutral // blocks, but is no definite failure: no recovery starts
		}
		return candidate.ConclusionSuccess
	})
	if v := r.finishTrain(); v.State != "blocked" || len(v.Features) != 64 {
		t.Fatalf("train 1 = %s with %d features", v.State, len(v.Features))
	}
	late := feats[64]
	r.pass(late, "run-late")
	r.clock.Advance(3 * time.Hour)
	r.mustReread()
	v := r.wantState(2, "running")
	found := false
	for _, f := range v.Features {
		found = found || f.Node == late.issue.NodeID
	}
	if !found {
		t.Errorf("train 2 lacks the newly accepted feature: %d features, left out %+v", len(v.Features), v.LeftOut)
	}
	if len(v.Features) != 64 || len(v.LeftOut) != 1 || v.LeftOut[0].Reason != "train-full" {
		t.Errorf("features = %d, left out = %+v, want one carried feature left out as train-full", len(v.Features), v.LeftOut)
	}
}

func TestPropose_UnusableMemberDropsHeadAndNextRuns(t *testing.T) { // PIP-5
	t.Parallel()
	r := newRig(t)
	ctx := t.Context()
	keyless := r.newFeature("n", "")
	a := r.newFeature("a", "featA")
	r.pass(keyless, "run-n")
	r.pass(a, "run-a")
	if err := r.svc.Propose(ctx, r.repo, r.aloneRequest("p1", keyless, map[string]string{})); err != nil {
		t.Fatal(err)
	}
	if err := r.svc.Propose(ctx, r.repo, r.aloneRequest("p2", a, map[string]string{"featA": "on"})); err != nil {
		t.Fatal(err)
	}
	r.startTrain()
	if got := r.audits("proposal-dropped"); len(got) != 1 || got[0].Attrs["proposal"] != "p1" || got[0].Attrs["reason"] != "member-unusable" {
		t.Errorf("proposal-dropped audits = %+v", got)
	}
	if s := r.sched(); len(s.Proposals) != 1 || s.Proposals[0].Ref != "p2" {
		t.Errorf("proposals = %+v, want only p2", s.Proposals)
	}
	r.ci(allSuccess)
	r.finishTrain()
	r.clock.Advance(3 * time.Hour)
	r.mustReread()
	if v := r.wantState(2, "running"); v.ProposalRef != "p2" {
		t.Errorf("train 2 carries %q, want p2", v.ProposalRef)
	}
}

func TestPropose_UnacceptedSwitchOnNeverQualified(t *testing.T) { // PIP-3, PIP-5, SEC-11
	t.Parallel()
	r := newRig(t)
	ctx := t.Context()
	a := r.newFeature("a", "featA")
	r.newFeature("b", "featB") // featB's feature never passed Acceptance
	r.pass(a, "run-a")
	if err := r.svc.Propose(ctx, r.repo, r.aloneRequest("sneaky", a, map[string]string{"featA": "on", "featB": "on"})); err != nil {
		t.Fatal(err)
	}
	bOn := r.manifestOf(sha(3), digest(1), map[string]string{"featA": "on", "featB": "on"})
	r.startTrain()
	r.ci(allSuccess)
	v := r.finishTrain()
	if v.State != "qualified" {
		t.Fatalf("train = %s", v.State)
	}
	if ok, err := r.svc.Qualified(ctx, r.repo, bOn.ID()); err != nil || ok {
		t.Errorf("Qualified(featB on) = %v, %v", ok, err)
	}
	for _, tm := range v.Manifests {
		for _, fv := range r.manifest(tm.ID).Flags() {
			if fv.Key == "featB" && fv.Mode == candidate.ModeFixed && fv.Variant == "on" {
				t.Errorf("manifest %s fixes featB on", tm.ID)
			}
		}
	}
	for _, j := range r.disp.unique() {
		if flagVariant(j, "featB") == "on" {
			t.Errorf("a gate ran with featB on")
		}
	}
	if s := r.sched(); len(s.Proposals) != 0 {
		t.Errorf("proposals = %+v, want the rejected one consumed", s.Proposals)
	}
	if v.ProposalRef != "" || !slices.Contains(v.Reasons, "proposal-rejected") {
		t.Errorf("train: proposal %q, reasons %v", v.ProposalRef, v.Reasons)
	}
	if got := r.audits("proposal-rejected"); len(got) != 1 {
		t.Errorf("proposal-rejected audits = %d", len(got))
	}
	if !slices.Contains(r.pager.keys(), "union-page:proposal-rejected:"+repoHex(r.repo)+":sneaky") {
		t.Errorf("pages = %v, want the owner paged", r.pager.keys())
	}
	// A non-member switch at its default or off is not a rejection.
	if err := r.svc.Propose(ctx, r.repo, r.aloneRequest("fine", a, map[string]string{"featA": "on", "featB": "off"})); err != nil {
		t.Fatal(err)
	}
	r.clock.Advance(3 * time.Hour)
	r.pass(a, "run-a2")
	r.mustReread()
	if v2 := r.wantState(2, "running"); v2.ProposalRef != "fine" {
		t.Errorf("train 2 carries %q, want the proposal that only sets featB off", v2.ProposalRef)
	}
}

func TestTrain_FeatureLosingAcceptanceIsNotLabelledQualified(t *testing.T) { // FLG-3, PIP-14
	t.Parallel()
	r := newRig(t)
	a := r.newFeature("a", "featA")
	b := r.newFeature("b", "featB")
	r.pass(a, "run-a")
	r.pass(b, "run-b")
	r.startTrain()
	r.unpass(a, acceptance.QualUnverifiedMerge)
	r.ci(allSuccess)
	if v := r.finishTrain(); v.State != "qualified" {
		t.Fatalf("train = %s", v.State)
	}
	if got := r.labels(a); len(got) != 0 {
		t.Errorf("A has labels %v: it lost its Acceptance and was not qualified", got)
	}
	if got := r.labels(b); !slices.Equal(got, []string{"lightsout:union-qualified"}) {
		t.Errorf("B has labels %v", got)
	}
}

func TestTrain_AbortRestoresPreviousVerdictLabel(t *testing.T) { // FLG-3
	t.Parallel()
	r := newRig(t)
	a := r.newFeature("a", "featA")
	b := r.newFeature("b", "featB")
	r.pass(a, "run-a")
	r.startTrain()
	r.ci(func(j union.Job) candidate.Conclusion {
		if j.Gate.CheckID == "unit" {
			return candidate.ConclusionNeutral // blocks, but is no definite failure: no recovery starts
		}
		return candidate.ConclusionSuccess
	})
	if v := r.finishTrain(); v.State != "blocked" {
		t.Fatalf("train 1 = %s", v.State)
	}
	if got := r.labels(a); !slices.Equal(got, []string{"lightsout:union-blocked"}) {
		t.Fatalf("A has labels %v after a blocked train", got)
	}
	// A is carried into the next train, which a newly accepted B starts.
	r.pass(b, "run-b")
	r.clock.Advance(3 * time.Hour)
	r.startTrain()
	if got := r.labels(a); !slices.Equal(got, []string{"lightsout:union-running"}) {
		t.Fatalf("A has labels %v while train 2 runs", got)
	}
	r.pol.set(policyView(sha(20), sha(11), unionGate("unit", sha(12), true), unionGate("e2e", sha(13), true)))
	r.setActive(sha(20))
	r.tick()
	if v := r.wantState(2, "aborted"); v.Reason != "policy-changed" {
		t.Fatalf("reason = %q", v.Reason)
	}
	if got := r.labels(a); !slices.Equal(got, []string{"lightsout:union-blocked"}) {
		t.Errorf("A has labels %v, want its earlier blocked verdict back", got)
	}
	if got := r.labels(b); len(got) != 0 {
		t.Errorf("B has labels %v, want none: no train finished with it", got)
	}
}

func TestTrain_BothExtremesUnsatisfiableOffSettingRejected(t *testing.T) { // PIP-5, SEC-11, FLG-3
	t.Parallel()
	r := newRig(t)
	ctx := t.Context()
	r.trees.set(sha(3), mkTree(t, map[string]string{"featA": onBool, "featB": offBool, "prereq": offBool}))
	a := r.newFeature("a", "featA")
	b := r.newFeature("b", "featB")
	r.pass(a, "run-a")
	r.pass(b, "run-b")
	deps := []candidate.Dependency{
		{Switch: "featA", When: "on", Requires: "featB", Is: "off"},
		{Switch: "featA", When: "off", Requires: "featB", Is: "on"},
	}
	values := map[string]string{"featA": "off", "featB": "on"}
	if err := r.svc.Propose(ctx, r.repo, union.ProposalRequest{
		Ref: "off", Members: []union.FeatureRef{{Node: a.issue.NodeID, Number: a.issue.Number}}, Values: values, Dependencies: deps,
	}); err != nil {
		t.Fatal(err)
	}
	v := r.startTrain()
	wantExtremeRejected(t, r, v)
	legs := map[string]bool{}
	for _, rj := range v.Rejections {
		if rj.Code == string(candidate.CodeUnsatisfiableExtreme) {
			legs[rj.Leg] = true
		}
	}
	if !legs["all-on"] || !legs["all-off"] {
		t.Errorf("rejections = %+v, want both extremes", v.Rejections)
	}
	r.ci(allSuccess)
	if done := r.finishTrain(); done.State != "qualified" {
		t.Fatalf("train = %s", done.State)
	}
	// The exact configuration the proposal fixed (A off, B on, with its dependencies) never qualified.
	wantProposalNotQualified(t, r, deps, values)
}

func TestTrain_ReceiptShowsDefaultOffForInvertedVariantNames(t *testing.T) { // FLG-3
	t.Parallel()
	r := newRig(t)
	r.trees.set(sha(3), mkTree(t, map[string]string{
		"featA": `{"state":"ENABLED","variants":{"on":false,"off":true},"defaultVariant":"on"}`,
	}))
	a := r.newFeature("a", "featA")
	r.pass(a, "run-a")
	r.startTrain()
	r.ci(allSuccess)
	if v := r.finishTrain(); v.State != "qualified" {
		t.Fatalf("train = %s", v.State)
	}
	cs := r.comments(a)
	body := cs[len(cs)-1].Body
	if !strings.Contains(body, "default off") || strings.Contains(body, "default on") || !strings.Contains(body, "variant on") {
		t.Errorf("the receipt does not show the default as off, variant on:\n%s", body)
	}
}

func TestNew_RejectsLimitsAboveBudget(t *testing.T) {
	t.Parallel()
	r := newRig(t)
	for name, mut := range map[string]func(*union.Config){
		"pending":   func(c *union.Config) { c.MaxPending = union.DefaultMaxPending + 1 },
		"proposals": func(c *union.Config) { c.MaxProposals = union.DefaultMaxProposals + 1 },
		"expand":    func(c *union.Config) { c.MaxExpand = union.DefaultMaxExpand + 1 },
	} {
		cfg := r.cfg
		mut(&cfg)
		if _, err := union.New(r.deps(), cfg); err == nil {
			t.Errorf("%s: a limit over the budget was accepted", name)
		}
	}
	cfg := r.cfg
	cfg.MaxPending, cfg.MaxProposals, cfg.MaxExpand = union.DefaultMaxPending, union.DefaultMaxProposals, union.DefaultMaxExpand
	if _, err := union.New(r.deps(), cfg); err != nil {
		t.Errorf("the budget itself was refused: %v", err)
	}
}

func TestSchedule_LoweredLimitStillReads(t *testing.T) { // NFR-5
	t.Parallel()
	r := newRig(t)
	for i := range 10 {
		r.pass(r.newFeature(fmt.Sprintf("f%d", i), "featA"), fmt.Sprintf("run-%d", i))
	}
	low := r.serviceWith(func(c *union.Config) { c.MaxPending = 5 })
	if _, err := low.RereadTrain(t.Context(), r.repo); errors.Is(err, union.ErrCorrupt) {
		t.Fatalf("RereadTrain of a row over the lowered limit: %v", err)
	}
	extra := r.newFeature("extra", "featB")
	r.accepted.set(extra.issue.Number, acceptance.Qualification{Passed: true, Reason: acceptance.QualQualified, RunID: "run-x", CandidateSHA: extra.sha})
	err := r.st.Tx(t.Context(), func(ctx context.Context, tx store.Txn) error {
		return low.FeaturePassed(ctx, tx, acceptance.PassObservation{
			Repo: r.repo, Node: extra.issue.NodeID, Number: extra.issue.Number, RunID: "run-x", CandidateSHA: extra.sha,
		})
	})
	if errors.Is(err, union.ErrCorrupt) || !errors.Is(err, union.ErrPendingFull) {
		t.Errorf("FeaturePassed = %v, want a deferred pending-full, not ErrCorrupt", err)
	}
}

func TestTrain_SuccessWithSkippedJobIsNotPass(t *testing.T) { // PIP-2
	t.Parallel()
	jobsOf := func(j union.Job, conclusions ...forge.JobExecution) union.Execution {
		return union.Execution{
			Gate: j.Gate, Source: j.Source, Artifact: j.Artifact, Configuration: j.Configuration,
			Conclusion: candidate.ConclusionSuccess, Evidence: "ci-run", Jobs: conclusions,
		}
	}
	t.Run("skipped", func(t *testing.T) {
		t.Parallel()
		r, _ := oneFeatureTrain(t)
		r.startTrain()
		r.results.set(func(j union.Job) (union.Execution, bool) {
			return jobsOf(j,
				forge.JobExecution{Repo: r.repo, CandidateSHA: j.Source, Conclusion: forge.ConclusionSuccess, RunID: "r1", JobID: "j1", RunAttempt: "1"},
				forge.JobExecution{Repo: r.repo, CandidateSHA: j.Source, Conclusion: forge.ConclusionSkipped, RunID: "r1", JobID: "j2", RunAttempt: "1"}), true
		})
		v := r.finishTrain()
		if v.State != "blocked" {
			t.Fatalf("state = %s: a success that folds a skipped job passed", v.State)
		}
		for _, j := range v.Jobs {
			if j.Recorded == nil || j.Recorded.Conclusion == "success" {
				t.Errorf("job %+v was recorded as passing", j)
			}
		}
	})
	t.Run("superseded failure", func(t *testing.T) {
		t.Parallel()
		r, _ := oneFeatureTrain(t)
		r.startTrain()
		r.results.set(func(j union.Job) (union.Execution, bool) {
			return jobsOf(j,
				forge.JobExecution{Repo: r.repo, CandidateSHA: j.Source, Conclusion: forge.ConclusionFailure, RunID: "r1", JobID: "j1", RunAttempt: "1", SupersededBy: "j2", JobKey: "unit", ProducerAppID: "app-1", WorkflowRepo: r.repo, WorkflowPath: ".github/workflows/ci.yml", WorkflowCommit: strings.Repeat("a", 40), Event: "merge_group"},
				forge.JobExecution{Repo: r.repo, CandidateSHA: j.Source, Conclusion: forge.ConclusionSuccess, RunID: "r1", JobID: "j2", RunAttempt: "2", JobKey: "unit", ProducerAppID: "app-1", WorkflowRepo: r.repo, WorkflowPath: ".github/workflows/ci.yml", WorkflowCommit: strings.Repeat("a", 40), Event: "merge_group"}), true
		})
		if v := r.finishTrain(); v.State != "qualified" {
			t.Errorf("state = %s: a retried job that then passed is a pass", v.State)
		}
	})
}

func TestTrain_ForeignJobSHANotCharged(t *testing.T) { // COST-5
	t.Parallel()
	r, _ := oneFeatureTrain(t)
	r.startTrain()
	r.results.set(func(j union.Job) (union.Execution, bool) {
		return union.Execution{
			Gate: j.Gate, Source: j.Source, Artifact: j.Artifact, Configuration: j.Configuration,
			Conclusion: candidate.ConclusionSuccess, Evidence: "ci-run",
			Jobs: []forge.JobExecution{{Repo: r.repo, CandidateSHA: sha(9), Conclusion: forge.ConclusionSuccess, RunID: "r1", JobID: "j1", RunAttempt: "1"}},
		}, true
	})
	v := r.finishTrain()
	if v.State != "blocked" {
		t.Fatalf("state = %s: an execution with a job of another commit passed", v.State)
	}
	r.costs.mu.Lock()
	defer r.costs.mu.Unlock()
	if n := len(r.costs.calls); n != 0 {
		t.Errorf("%d cost records for jobs of another commit", n)
	}
}
