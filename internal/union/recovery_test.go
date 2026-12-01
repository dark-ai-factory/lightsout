// Copyright 2026 The Lightsout Authors
// SPDX-License-Identifier: Apache-2.0

package union_test

import (
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"slices"
	"strconv"
	"strings"
	"testing"
	"time"

	"github.com/elliott-davis/lightsout/internal/candidate"
	"github.com/elliott-davis/lightsout/internal/forge"
	"github.com/elliott-davis/lightsout/internal/union"
)

// recView is the recovery row as the tests read it.
type recView struct {
	ID        string            `json:"id"`
	Failed    string            `json:"failed"`
	FailedSeq int               `json:"failed_seq"`
	Kind      string            `json:"kind"`
	Phase     string            `json:"phase"`
	Order     []string          `json:"order"`
	Lo        int               `json:"lo"`
	Hi        int               `json:"hi"`
	Target    map[string]string `json:"target"`
	Probes    []struct {
		Train    string   `json:"train"`
		Index    int      `json:"index"`
		Verdict  string   `json:"verdict"`
		Manifest string   `json:"manifest"`
		Switches []string `json:"switches"`
		Role     string   `json:"role"`
		Gates    []string `json:"gates"`
	} `json:"probes"`
	Culprits []struct {
		Node      string `json:"node"`
		Number    int    `json:"number"`
		SwitchKey string `json:"switch_key"`
		Reason    string `json:"reason"`
		Change    *struct {
			Number int    `json:"number"`
			SHA    string `json:"sha"`
		} `json:"change"`
	} `json:"culprits"`
	WaitingSince     time.Time `json:"waiting_since"`
	PortFailingSince time.Time `json:"port_failing_since"`
	Method           string    `json:"method"`
	Outcome          string    `json:"outcome"`
	Replacement      string    `json:"replacement"`
	Attempts         int       `json:"attempts"`
	BaseProbed       bool      `json:"base_probed"`
	FailingChecks    []string  `json:"failing_checks"`
	PortFailing      string    `json:"port_failing"`
	Inverse          *struct {
		Attempt     int    `json:"attempt"`
		State       string `json:"state"`
		MergeSHA    string `json:"merge_sha"`
		Head        string `json:"head"`
		VerifyRun   string `json:"verify_run"`
		Unsubmitted bool   `json:"unsubmitted"`
	} `json:"inverse"`
	InverseHistory []struct {
		Attempt int    `json:"attempt"`
		PR      int    `json:"pr"`
		State   string `json:"state"`
	} `json:"inverse_history"`
	Changes []struct {
		Number  int    `json:"number"`
		SHA     string `json:"sha"`
		Flagged bool   `json:"flagged"`
	} `json:"changes"`
	Bystanders []string `json:"bystanders"`
}

func (r *rig) recovery(seq int) recView {
	r.t.Helper()
	row, ok := r.rowRaw("rec:" + repoHex(r.repo) + ":" + strconv.Itoa(seq))
	if !ok {
		r.t.Fatalf("recovery of train %d has no row", seq)
	}
	var v recView
	if err := json.Unmarshal(row.Payload, &v); err != nil {
		r.t.Fatal(err)
	}
	return v
}

func (r *rig) hasRecovery(seq int) bool {
	_, ok := r.rowRaw("rec:" + repoHex(r.repo) + ":" + strconv.Itoa(seq))
	return ok
}

// until re-reads, a poll interval apart, until cond holds. It fails after limit re-reads.
func (r *rig) until(limit int, what string, cond func() bool) {
	r.t.Helper()
	for range limit {
		if cond() {
			return
		}
		r.tick()
	}
	if !cond() {
		r.t.Fatalf("gave up waiting until %s: schedule %+v", what, r.sched())
	}
}

// settled re-reads until no recovery is in progress, no train is running and every ejection is announced.
func (r *rig) settled() {
	r.t.Helper()
	r.until(120, "the recovery ended", func() bool {
		s := r.sched()
		return s.Current == "" && s.Recovery == "" && s.Seq > 0 && len(s.Owed) == 0
	})
}

func (r *rig) stopReason() string {
	if s := r.sched(); s.Stop != nil {
		return s.Stop.Reason
	}
	return ""
}

// threeFeatures opens features A, B and C (switches featA, featB, prereq) and passes them under one run each.
func threeFeatures(t *testing.T) (*rig, *feature, *feature, *feature) {
	t.Helper()
	r := newRig(t)
	a := r.newFeature("a", "featA")
	b := r.newFeature("b", "featB")
	c := r.newFeature("c", "prereq")
	for _, f := range []*feature{a, b, c} {
		r.pass(f, "run-"+f.key)
	}
	return r, a, b, c
}

// failsWhen makes the unit gate fail, definitely, whenever the switch is on.
func failsWhen(key string) func(union.Job) candidate.Conclusion {
	return func(j union.Job) candidate.Conclusion {
		if j.Gate.CheckID == "unit" && flagVariant(j, key) == "on" {
			return candidate.ConclusionFailure
		}
		return candidate.ConclusionSuccess
	}
}

func TestRecovery_SwitchedBisectsPrefixes(t *testing.T) { // REC-1
	t.Parallel()
	r, a, b, c := threeFeatures(t)
	r.ci(failsWhen("featB"))
	r.startTrain()
	r.settled()
	failed := r.wantState(1, "blocked")
	if !failed.RecoveryStarted || !r.hasRecovery(1) {
		t.Fatalf("no recovery began: %+v", failed)
	}
	rec := r.recovery(1)
	if rec.Kind != "switched" || rec.Phase != "recovered" || rec.Method != "switch-off" || rec.Outcome != "recovered" {
		t.Fatalf("recovery = %+v", rec)
	}
	// The binary search over three switches, a confirming probe at the final bound and the solo probe of the culprit.
	if len(rec.Probes) == 0 || len(rec.Probes) > 5 {
		t.Errorf("%d probes for three switches, want a binary search", len(rec.Probes))
	}
	if rec.Probes[0].Index != 0 || len(rec.Probes[0].Switches) != 0 || rec.Probes[0].Verdict != "good" {
		t.Errorf("the first probe = %+v, want the one with every switch off, good", rec.Probes[0])
	}
	if len(rec.Culprits) != 1 || rec.Culprits[0].Node != b.issue.NodeID || rec.Culprits[0].Reason != "culprit" {
		t.Fatalf("culprits = %+v, want B", rec.Culprits)
	}
	if !slices.Equal(rec.FailingChecks, []string{"unit"}) {
		t.Errorf("failing checks = %v", rec.FailingChecks)
	}
	repl := r.train(r.sched().Seq)
	if repl.Kind != "replacement" || repl.State != "qualified" || !slices.Equal(repl.Ejects, []string{b.issue.NodeID}) {
		t.Fatalf("replacement = %+v", repl)
	}
	if repl.Candidate.SHA != failed.Candidate.SHA {
		t.Errorf("the replacement's candidate = %s, want the failed train's %s: the same source", repl.Candidate.SHA, failed.Candidate.SHA)
	}
	if repl.Candidate.Artifact != failed.Candidate.Artifact {
		t.Errorf("the replacement's artifact = %s, want the failed train's %s: disabling the switch leaves its source in the artifact", repl.Candidate.Artifact, failed.Candidate.Artifact) // REC-1
	}
	for _, f := range []*feature{a, c} {
		if q, err := r.svc.SwitchQualification(t.Context(), r.repo, f.issue.NodeID); err != nil || q.Status != "union-qualified" {
			t.Errorf("%s = %+v, %v", f.key, q, err)
		}
	}
	q, err := r.svc.SwitchQualification(t.Context(), r.repo, b.issue.NodeID)
	if err != nil || q.Status != "union-blocked" || q.ManifestID != failed.Legs["exact"] {
		t.Errorf("B = %+v, %v: want union-blocked with the failed exact manifest", q, err)
	}
	if got := r.labels(b); !slices.Equal(got, []string{"lightsout:union-ejected"}) {
		t.Errorf("B has labels %v", got)
	}
	if _, ok := r.pendingOf(b); ok {
		t.Error("B is still pending")
	}
	if s := r.sched(); s.Recovery != "" || s.Stop != nil || s.LastEligible == nil || s.LastEligible.Train != repl.ID {
		t.Errorf("schedule = %+v", s)
	}
}

// kindsOf are the kinds of the train rows, oldest first: "" for a normal train.
func (r *rig) kindsOf() []string {
	r.t.Helper()
	var out []string
	for seq := 1; r.hasTrain(seq); seq++ {
		out = append(out, r.train(seq).Kind)
	}
	return out
}

// seqsOfKind are the sequence numbers of the trains of the kind.
func (r *rig) seqsOfKind(kind string) []int {
	var out []int
	for i, k := range r.kindsOf() {
		if k == kind {
			out = append(out, i+1)
		}
	}
	return out
}

// jobsOf are the distinct jobs dispatched for the train.
func (r *rig) jobsOf(train string) []union.Job {
	var out []union.Job
	jobs := r.disp.unique()
	for i := range jobs {
		if jobs[i].Train == train {
			out = append(out, jobs[i])
		}
	}
	return out
}

// proposeBoth queues a proposal of both features with the values and dependencies.
func (r *rig) proposeBoth(a, b *feature, values map[string]string, deps ...candidate.Dependency) {
	r.t.Helper()
	err := r.svc.Propose(r.t.Context(), r.repo, union.ProposalRequest{
		Ref: "pilot", Members: []union.FeatureRef{{Node: a.issue.NodeID, Number: a.issue.Number}, {Node: b.issue.NodeID, Number: b.issue.Number}},
		Values: values, Dependencies: deps,
	})
	if err != nil {
		r.t.Fatal(err)
	}
}

// aRequiresB is the dependency A has on B: A on needs B on.
var aRequiresB = candidate.Dependency{Switch: "featA", When: "on", Requires: "featB", Is: "on"}

// dependentPair opens A and B and proposes both on, with A needing B.
func dependentPair(t *testing.T) (*rig, *feature, *feature) {
	t.Helper()
	r := newRig(t)
	a := r.newFeature("a", "featA")
	b := r.newFeature("b", "featB")
	r.pass(a, "run-a")
	r.pass(b, "run-b")
	r.proposeBoth(a, b, map[string]string{"featA": "on", "featB": "on"}, aRequiresB)
	r.startTrain()
	return r, a, b
}

func TestRecovery_ProbesRespectDependencies(t *testing.T) { // REC-1
	t.Parallel()
	t.Run("a feature is never on without what it requires", testProbeOrderKeepsDependencies)
	t.Run("a feature that needs the culprit goes with it", testDependentGoesWithCulprit)
}

func testProbeOrderKeepsDependencies(t *testing.T) {
	t.Parallel()
	r, a, b := dependentPair(t)
	r.ci(failsWhen("featA"))
	r.settled()
	rec := r.recovery(1)
	if !slices.Equal(rec.Order, []string{b.issue.NodeID, a.issue.NodeID}) {
		t.Fatalf("order = %v, want B (required) before A", rec.Order)
	}
	if len(rec.Probes) != 3 || rec.Phase != "recovered" || len(rec.Culprits) != 1 || rec.Culprits[0].Node != a.issue.NodeID {
		t.Fatalf("recovery = %+v", rec)
	}
	for _, seq := range r.seqsOfKind("probe") {
		jobs := r.jobsOf(r.train(seq).ID)
		for i := range jobs {
			if flagVariant(jobs[i], "featA") == "on" && flagVariant(jobs[i], "featB") != "on" {
				t.Errorf("probe %d dispatched A on without B: %+v", seq, jobs[i].Flags)
			}
		}
	}
}

func testDependentGoesWithCulprit(t *testing.T) {
	t.Parallel()
	r, a, b := dependentPair(t)
	r.ci(failsWhen("featB"))
	r.settled()
	rec := r.recovery(1)
	if rec.Phase != "recovered" || len(rec.Culprits) != 2 {
		t.Fatalf("recovery = %+v", rec)
	}
	reasons := map[string]string{}
	for _, c := range rec.Culprits {
		reasons[c.Node] = c.Reason
	}
	if reasons[b.issue.NodeID] != "culprit" || reasons[a.issue.NodeID] != "depends-on-ejected" {
		t.Errorf("culprits = %v, want B the culprit and A depending on it", reasons)
	}
	repl := r.train(r.sched().Seq)
	if repl.Kind != "replacement" || repl.State != "qualified" || len(repl.Features) != 0 || len(repl.Ejects) != 2 {
		t.Errorf("replacement = %+v", repl)
	}
	for _, f := range []*feature{a, b} {
		if got := r.labels(f); !slices.Equal(got, []string{"lightsout:union-ejected"}) {
			t.Errorf("%s labels = %v", f.key, got)
		}
	}
}

func TestRecovery_MixedProposalPreserved(t *testing.T) { // REC-1
	t.Parallel()
	r := newRig(t)
	// B is created first, so it orders before A: the order must not decide what the replacement turns on.
	b := r.newFeature("b", "featB")
	a := r.newFeature("a", "featA")
	r.pass(a, "run-a")
	r.pass(b, "run-b")
	if err := r.svc.Propose(t.Context(), r.repo, r.aloneRequest("a-alone", a, map[string]string{"featA": "on"})); err != nil {
		t.Fatal(err)
	}
	r.startTrain()
	// A alone breaks; A with B, and nothing, pass: the mix is the failure.
	r.ci(func(j union.Job) candidate.Conclusion {
		if flagVariant(j, "featA") == "on" && flagVariant(j, "featB") != "on" && j.Gate.CheckID == "unit" {
			return candidate.ConclusionFailure
		}
		return candidate.ConclusionSuccess
	})
	r.settled()
	failed := r.wantState(1, "blocked")
	if !slices.Contains(failed.Reasons, "mixed-proposal-failed") {
		t.Fatalf("reasons = %v", failed.Reasons)
	}
	rec := r.recovery(1)
	if rec.Kind != "switched" || len(rec.Culprits) != 1 || rec.Culprits[0].Node != a.issue.NodeID || !slices.Equal(rec.Order, []string{a.issue.NodeID}) {
		t.Fatalf("recovery = %+v: the failing exact configuration has only A on", rec)
	}
	repl := r.train(r.sched().Seq)
	if repl.Kind != "replacement" || repl.State != "qualified" {
		t.Fatalf("replacement = %+v", repl)
	}
	// The exact configuration of the replacement is the proposal with A off: B was not on in it and is not turned on.
	for _, j := range r.jobsOf(repl.ID) {
		if j.Manifest != repl.Legs["exact"] {
			continue
		}
		if flagVariant(j, "featA") == "on" || flagVariant(j, "featB") == "on" {
			t.Errorf("the replacement's exact job has flags %+v, want both off as the proposal had B", j.Flags)
		}
	}
	if len(repl.Features) != 1 || repl.Features[0].Node != b.issue.NodeID {
		t.Errorf("replacement features = %+v, want B alone", repl.Features)
	}
	// B was not set on by the exact manifest, so the replacement does not qualify it: it is carried.
	if q, err := r.svc.SwitchQualification(t.Context(), r.repo, b.issue.NodeID); err != nil || q.Status == "union-qualified" {
		t.Errorf("B = %+v, %v", q, err)
	}
}

func TestRecovery_SwitchedCulpritEjectedAfterReplacementQualifies(t *testing.T) { // REC-1
	t.Parallel()
	r, _, b, _ := threeFeatures(t)
	r.ci(failsWhen("featB"))
	r.startTrain()
	r.settled()
	rec := r.recovery(1)
	repl := r.train(rec.FailedSeq + len(rec.Probes) + 1)
	if repl.ID != rec.Replacement || repl.State != "qualified" {
		t.Fatalf("replacement %s = %+v", rec.Replacement, repl)
	}
	// The ejection is audited, with the failed train, and the row of B is the failed train's, blocked, never qualified.
	got := r.audits("feature-ejected")
	if len(got) != 1 || got[0].Attrs["node"] != b.issue.NodeID || got[0].Attrs["failed"] != rec.Failed || got[0].Subject.ID != repl.ID {
		t.Fatalf("feature-ejected audits = %+v", got)
	}
	row, ok := r.rowRaw("feat:" + repoHex(r.repo) + ":" + nodeHash(b.issue.NodeID))
	if !ok {
		t.Fatal("B has no feature row")
	}
	var fr struct {
		Seq       int    `json:"seq"`
		Verdict   string `json:"verdict"`
		Qualified bool   `json:"qualified"`
		Ejected   bool   `json:"ejected"`
	}
	if err := json.Unmarshal(row.Payload, &fr); err != nil || fr.Seq != rec.FailedSeq || fr.Verdict != "blocked" || fr.Qualified || !fr.Ejected {
		t.Errorf("B's row = %+v, %v", fr, err)
	}
	if recs := r.audits("recovery-started"); len(recs) != 1 || recs[0].Attrs["kind"] != "switched" {
		t.Errorf("recovery-started audits = %+v", recs)
	}
}

func TestRecovery_NoEjectBeforeReplacementQualifies(t *testing.T) { // REC-1
	t.Parallel()
	r, _, b, _ := threeFeatures(t)
	r.ci(failsWhen("featB"))
	r.startTrain()
	// Until the replacement is running, and while it is, B is still in the queue, blocked and not ejected.
	r.until(60, "the replacement runs", func() bool {
		s := r.sched()
		return s.Current != "" && r.train(s.Seq).Kind == "replacement"
	})
	if got := r.labels(b); slices.Contains(got, "lightsout:union-ejected") {
		t.Errorf("B is labelled %v before the replacement qualified", got)
	}
	if _, ok := r.pendingOf(b); !ok || len(r.audits("feature-ejected")) != 0 {
		t.Error("B left the queue, or was audited as ejected, before the replacement qualified")
	}
	// The replacement fails too: nothing is ejected, and there are no further rounds.
	r.ci(func(union.Job) candidate.Conclusion { return candidate.ConclusionFailure })
	r.settled()
	if got := r.stopReason(); got != "replacement-failed" {
		t.Fatalf("stop = %q", got)
	}
	if got := r.labels(b); slices.Contains(got, "lightsout:union-ejected") || len(r.audits("feature-ejected")) != 0 {
		t.Errorf("B is ejected although the replacement failed: %v", got)
	}
	if n := len(r.seqsOfKind("replacement")); n != 1 {
		t.Errorf("%d replacements, want exactly one round", n)
	}
}

func TestRecovery_TargetedDefaultCulpritForcedOff(t *testing.T) { // REC-1
	t.Parallel()
	r := newRig(t)
	r.flags["featB"] = onBool // B is on by default
	r.trees.set(sha(3), mkTree(t, r.flags))
	a := r.newFeature("a", "featA")
	b := r.newFeature("b", "featB")
	c := r.newFeature("c", "prereq")
	for _, f := range []*feature{a, b, c} {
		r.pass(f, "run-"+f.key)
	}
	// A orders before B, so B is the one the search ends on. The proposal leaves C off: that mix alone breaks.
	r.proposeBoth(a, b, map[string]string{"featA": "on", "featB": "on"})
	r.startTrain()
	r.ci(func(j union.Job) candidate.Conclusion {
		if j.Gate.CheckID == "unit" && flagVariant(j, "featA") == "on" && flagVariant(j, "featB") == "on" && flagVariant(j, "prereq") != "on" {
			return candidate.ConclusionFailure
		}
		return candidate.ConclusionSuccess
	})
	r.settled()
	rec := r.recovery(1)
	if rec.Phase != "recovered" || len(rec.Culprits) != 1 || rec.Culprits[0].Node != b.issue.NodeID {
		t.Fatalf("recovery = %+v", rec)
	}
	repl := r.train(r.sched().Seq)
	checked := false
	for _, j := range r.jobsOf(repl.ID) {
		if j.Manifest != repl.Legs["exact"] {
			continue
		}
		for _, f := range j.Flags {
			if f.Key == "featB" {
				checked = true
				if f.Mode != candidate.ModeFixed || f.Variant != "off" {
					t.Errorf("featB in the replacement = %+v, want fixed off: it is on by default", f)
				}
			}
		}
	}
	if !checked {
		t.Error("the replacement dispatched nothing for its exact manifest")
	}
}

func TestRecovery_EjectedReceiptLinksManifestsChecksAndSwitch(t *testing.T) { // REC-1
	t.Parallel()
	r, a, _, _ := threeFeatures(t)
	b := a
	r.ci(failsWhen("featA"))
	r.startTrain()
	r.settled()
	failed := r.train(1)
	rec := r.recovery(1)
	repl := r.train(r.sched().Seq)
	var probeBad string
	for _, p := range rec.Probes {
		if p.Verdict == "bad" && p.Role == "confirm" {
			probeBad = p.Train
		}
	}
	if probeBad == "" {
		t.Fatalf("no bad probe in %+v", rec.Probes)
	}
	cs := r.comments(b)
	body := cs[len(cs)-1].Body
	if !strings.HasPrefix(body, repl.marker("ejected")+"\n") {
		t.Fatalf("the last receipt is not the ejected one:\n%s", body)
	}
	for _, want := range []string{
		failed.ID, failed.Failing[0].Manifest, "unit", probeBad, r.train(probeSeq(t, r, probeBad)).Failing[0].Manifest, repl.Legs["exact"], "featA", digest(1), sha(3), "now off",
	} {
		if !strings.Contains(body, want) {
			t.Errorf("the receipt lacks %q:\n%s", want, body)
		}
	}
	// A repeat of the same re-read posts nothing twice.
	n := len(r.comments(b))
	r.tick()
	r.tick()
	if len(r.comments(b)) != n {
		t.Error("a re-read posted the ejected receipt again")
	}
}

// unitFails makes the unit gate fail, definitely, for the jobs the condition holds for.
func unitFails(cond func(union.Job) bool) func(union.Job) candidate.Conclusion {
	return func(j union.Job) candidate.Conclusion {
		if j.Gate.CheckID == "unit" && cond(j) {
			return candidate.ConclusionFailure
		}
		return candidate.ConclusionSuccess
	}
}

// inconclusiveCase is a recovery that ends in a stop for the reason.
type inconclusiveCase struct {
	reason string
	// defaultOnA makes A on by default, so that all-off differs from the release defaults.
	defaultOnA bool
	cfg        func(*union.Config)
	setup      func(r *rig, a, b *feature)
	// timeouts makes the probes' jobs never answer.
	timeouts bool
}

func inconclusiveCases() map[string]inconclusiveCase {
	bOn := func(j union.Job) bool { return flagVariant(j, "featB") == "on" }
	return map[string]inconclusiveCase{
		"probe-cap": {
			reason: "probe-cap", cfg: func(c *union.Config) { c.MaxProbes = 1 },
			setup: func(r *rig, _, _ *feature) { r.ci(unitFails(bOn)) },
		},
		"inconclusive-all-off": {
			// A is on by default, so all-off differs from the release defaults and is the only leg that fails.
			reason: "inconclusive-all-off", defaultOnA: true,
			setup: func(r *rig, _, _ *feature) {
				r.ci(unitFails(func(j union.Job) bool { return flagVariant(j, "featA") == "off" }))
			},
		},
		"inconclusive-switches-off": {
			// B on fails, and so does A off: with every switch off the failure is still there.
			reason: "inconclusive-switches-off", defaultOnA: true,
			setup: func(r *rig, _, _ *feature) {
				r.ci(unitFails(func(j union.Job) bool { return bOn(j) || flagVariant(j, "featA") == "off" }))
			},
		},
		"dependency-cycle": {
			reason: "dependency-cycle",
			setup: func(r *rig, a, b *feature) {
				r.proposeBoth(a, b, map[string]string{"featA": "on", "featB": "on"}, aRequiresB,
					candidate.Dependency{Switch: "featB", When: "on", Requires: "featA", Is: "on"})
				r.ci(unitFails(bOn))
			},
		},
		"probe-inconclusive": {
			reason: "probe-inconclusive", timeouts: true,
			setup: func(r *rig, _, _ *feature) {
				// The probes' jobs never answer: each times out, and a timeout says nothing about the code.
				failed := unitFails(bOn)
				r.results.set(func(j union.Job) (union.Execution, bool) {
					if j.Train != trainID(r, 1) {
						return union.Execution{}, false
					}
					jobConclusion := forge.ConclusionSuccess
					if failed(j) == candidate.ConclusionFailure {
						jobConclusion = forge.ConclusionFailure
					}
					return union.Execution{
						Gate: j.Gate, Source: j.Source, Artifact: j.Artifact, Configuration: j.Configuration, Conclusion: failed(j), Evidence: "ci",
						Jobs: []forge.JobExecution{{Repo: r.repo, CandidateSHA: j.Source, Conclusion: jobConclusion, RunID: "r", JobID: "j", RunAttempt: "1"}},
					}, true
				})
			},
		},
	}
}

// assertPromotionBlocked checks what every inconclusive end leaves: nothing qualified or ejected, the failed train's
// features carried and labelled blocked, no recovery or train running.
func assertPromotionBlocked(t *testing.T, r *rig, feats ...*feature) {
	t.Helper()
	for _, f := range feats {
		if q, err := r.svc.SwitchQualification(t.Context(), r.repo, f.issue.NodeID); err != nil || q.Status != "union-blocked" {
			t.Errorf("%s = %+v, %v", f.key, q, err)
		}
		if got := r.labels(f); !slices.Equal(got, []string{"lightsout:union-blocked"}) {
			t.Errorf("%s labels = %v", f.key, got)
		}
		if n, ok := r.pendingOf(f); !ok || n != 1 {
			t.Errorf("%s: finished %d, pending %v, want it carried through the failed train", f.key, n, ok)
		}
	}
	if s := r.sched(); s.Recovery != "" || s.Current != "" || s.Stop.Train != r.train(1).ID || s.LastEligible != nil {
		t.Errorf("schedule = %+v", s)
	}
	if len(r.audits("feature-ejected")) != 0 {
		t.Error("a feature was ejected")
	}
}

func TestRecovery_InconclusiveLeavesPromotionBlocked(t *testing.T) { // REC-1
	t.Parallel()
	for name, tc := range inconclusiveCases() {
		t.Run(name, func(t *testing.T) {
			t.Parallel()
			r := newRigWith(t, rigOpts{cfg: tc.cfg})
			if tc.defaultOnA {
				r.flags["featA"] = onBool
				r.trees.set(sha(3), mkTree(t, r.flags))
			}
			a := r.newFeature("a", "featA")
			b := r.newFeature("b", "featB")
			r.pass(a, "run-a")
			r.pass(b, "run-b")
			tc.setup(r, a, b)
			r.startTrain()
			for range 80 {
				if r.sched().Stop != nil {
					break
				}
				r.clock.Advance(7 * time.Hour)
				r.mustReread()
			}
			if got := r.stopReason(); got != tc.reason {
				t.Fatalf("stop = %q, want %q (schedule %+v)", got, tc.reason, r.sched())
			}
			assertPromotionBlocked(t, r, a, b)
		})
	}
}

// assertProbeQualifiedNothing checks that the probe wrote nothing a qualified train writes: no qual row of its own, no
// place in the index, no last run or last eligible train, no receipt, and only its verdict leg dispatched.
func assertProbeQualifiedNothing(t *testing.T, r *rig, seq int, replacementExact string) {
	t.Helper()
	p, s := r.train(seq), r.sched()
	if _, ok := r.rowRaw("qual:" + repoHex(r.repo) + ":" + strings.TrimPrefix(p.Legs["exact"], "sha256:")); ok && p.Legs["exact"] != replacementExact {
		t.Errorf("probe %d wrote a qual row for its manifest", seq)
	}
	for _, f := range s.Finished {
		if f.ID == p.ID {
			t.Errorf("probe %d is in the finished index", seq)
		}
	}
	if (s.LastRun != nil && s.LastRun.Train == p.ID) || (s.LastEligible != nil && s.LastEligible.Train == p.ID) {
		t.Errorf("probe %d is the last run or the last eligible train", seq)
	}
	for _, f := range r.feats {
		cs := r.comments(f)
		for i := range cs {
			if strings.Contains(cs[i].Body, p.ID) && strings.Contains(cs[i].Body, "Union train") {
				t.Errorf("a receipt of probe %d was posted on %s", seq, f.key)
			}
		}
	}
	jobs := r.jobsOf(p.ID)
	for i := range jobs {
		if jobs[i].Manifest != p.Legs["exact"] || !slices.Contains(jobs[i].Legs, candidate.LegExact) {
			t.Errorf("probe %d dispatched a job of %s (legs %v), want the exact leg alone", seq, jobs[i].Manifest, jobs[i].Legs)
		}
	}
}

func TestRecovery_ProbeTrainsQualifyNothing(t *testing.T) { // REC-1, REC-2
	t.Parallel()
	r, _, b, _ := threeFeatures(t)
	r.ci(failsWhen("featB"))
	r.startTrain()
	r.settled()
	probes := r.seqsOfKind("probe")
	if len(probes) == 0 {
		t.Fatal("no probe ran")
	}
	repl := r.train(r.sched().Seq)
	for _, seq := range probes {
		assertProbeQualifiedNothing(t, r, seq, repl.Legs["exact"])
	}
	// B's row is the failed train's: no probe wrote a feature row.
	if row, ok := r.rowRaw("feat:" + repoHex(r.repo) + ":" + nodeHash(b.issue.NodeID)); !ok || !strings.Contains(string(row.Payload), `"seq":1`) {
		t.Errorf("B's feature row = %s", row.Payload)
	}
}

func TestRecovery_TimeoutBlockedTrainStartsNoRecovery(t *testing.T) { // REC-1, REC-2
	t.Parallel()
	r, _ := oneFeatureTrain(t)
	r.startTrain()
	// No result ever arrives: every attempt times out, which is no evidence about the code.
	for range 4 {
		r.clock.Advance(7 * time.Hour)
		r.mustReread()
	}
	v := r.wantState(1, "blocked")
	if v.RecoveryStarted || r.hasRecovery(1) {
		t.Fatal("a recovery began on timeouts")
	}
	if s := r.sched(); s.Recovery != "" || s.Stop != nil || len(s.Pending) != 1 || s.Pending[0].Train != v.ID || s.Pending[0].Finished != 1 {
		t.Errorf("schedule = %+v, want the train carried as always", s)
	}
	if len(r.audits("recovery-started")) != 0 {
		t.Error("a recovery was audited")
	}
}

func nodeHash(node string) string {
	sum := sha256.Sum256([]byte(node))
	return hex.EncodeToString(sum[:])
}

// probeSeq is the sequence number of a probe train.
func probeSeq(t *testing.T, r *rig, id string) int {
	t.Helper()
	for seq := 1; r.hasTrain(seq); seq++ {
		if r.train(seq).ID == id {
			return seq
		}
	}
	t.Fatalf("no train %s", id)
	return 0
}

func TestRecovery_AbortOfRecoveryTrainStopsLine(t *testing.T) { // REC-1, REC-3
	t.Parallel()
	r, _, _, _ := threeFeatures(t)
	r.ci(failsWhen("featB"))
	r.startTrain()
	r.until(40, "a probe runs", func() bool { s := r.sched(); return s.Current != "" && r.train(s.Seq).Kind == "probe" })
	slot := r.sched().LastSlotS
	// The policy moves under the running probe: it aborts, and the abort stops the line instead of giving a slot back.
	r.pol.set(policyView(sha(20), sha(11), unionGate("unit", sha(12), true), unionGate("e2e", sha(13), true), unionGate("lint", sha(14), false)))
	r.setActive(sha(20))
	r.tick()
	s := r.sched()
	if s.Stop == nil || s.Stop.Reason != "recovery-train-aborted" || s.Current != "" || s.Recovery != "" || s.LastAbort != nil || s.LastSlotS != slot {
		t.Fatalf("schedule = %+v", s)
	}
	if p := r.train(s.Seq); p.Kind != "probe" || p.State != "aborted" || p.Reason != "policy-changed" {
		t.Errorf("probe = %+v", p)
	}
	if rec := r.recovery(1); rec.Phase != "stopped" || rec.Outcome != "recovery-train-aborted" {
		t.Errorf("recovery = %+v", rec)
	}
}

func TestRecovery_AbortedBeginLeavesNoProbeBehind(t *testing.T) { // REC-4
	t.Parallel()
	r, _, _, _ := threeFeatures(t)
	r.ci(failsWhen("featB"))
	r.startTrain()
	// From here a train needs more jobs than a row may hold, so the first probe is aborted as it begins.
	r.svc = r.serviceWith(func(c *union.Config) { c.MaxAttempts = 600 })
	r.until(40, "the line stops", func() bool { return r.sched().Stop != nil })
	if s := r.sched(); s.Stop.Reason != "recovery-train-aborted" || s.Current != "" || s.Recovery != "" {
		t.Fatalf("schedule = %+v", s)
	}
	rec := r.recovery(1)
	if rec.Phase != "stopped" {
		t.Errorf("recovery = %+v", rec)
	}
	for _, p := range rec.Probes {
		if !r.hasTrainID(p.Train) {
			t.Errorf("probe %s has no train row", p.Train)
		}
	}
	r.tick()
	pages := r.pager.lineStopPages()
	if len(pages) != 1 {
		t.Fatalf("pages = %+v", pages)
	}
	for _, a := range pages[0].Stop.Attempts {
		if a.Kind == "probe" && !r.hasTrainID(a.Train) {
			t.Errorf("attempt %s has no train row", a.Train)
		}
	}
}

// hasTrainID reports whether a train row with the ID exists.
func (r *rig) hasTrainID(id string) bool {
	for seq := 1; r.hasTrain(seq); seq++ {
		if r.train(seq).ID == id {
			return true
		}
	}
	return false
}
