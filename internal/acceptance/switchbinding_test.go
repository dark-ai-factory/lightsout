// Copyright 2026 The Lightsout Authors
// SPDX-License-Identifier: Apache-2.0

package acceptance_test

import (
	"errors"
	"slices"
	"strings"
	"testing"

	"github.com/google/go-cmp/cmp"

	"github.com/elliott-davis/lightsout/internal/acceptance"
	"github.com/elliott-davis/lightsout/internal/acceptance/acceptancetest"
	"github.com/elliott-davis/lightsout/internal/holdout"
	"github.com/elliott-davis/lightsout/internal/intake"
)

func TestScheduler_CandidateConfigBindingIsBadCandidate(t *testing.T) { // WI-24cj, SEC-10, PIP-3
	t.Parallel()
	artifact := "sha256:" + strings.Repeat("e", 64)
	// withText is the candidate at sha3 carrying text, with the digest of that text.
	withText := func(text string) acceptance.Candidate {
		return acceptance.Candidate{SHA: sha3, ArtifactDigest: artifact, SwitchConfig: text, SwitchConfigDigest: acceptance.SwitchConfigDigest(text)}
	}
	textFor := func(t *testing.T, sha, key string) string {
		t.Helper()
		text, _ := acceptancetest.SwitchConfig(t, sha, key)
		return text
	}
	badSHA := withText(textFor(t, sha4, "dark-mode"))
	badDigest := withText(textFor(t, sha3, "dark-mode"))
	badDigest.SwitchConfigDigest = "sha256:" + strings.Repeat("9", 64)
	cases := map[string]acceptance.Candidate{
		"a valid pair whose feature is another key": withText(textFor(t, sha3, "other-feature")),
		"a valid pair whose SHA is another SHA":     badSHA,
		"text that does not hash to the digest":     badDigest,
		"empty text":                                withText(""),
		"non-canonical text":                        withText(textFor(t, sha3, "dark-mode") + "\n"),
		"text for another config version":           withText(strings.Replace(textFor(t, sha3, "dark-mode"), `"v":2`, `"v":1`, 1)),
	}
	for name, cand := range cases {
		t.Run(name, func(t *testing.T) {
			t.Parallel()
			r := newRig(t)
			r.mergeAll()
			r.cands.set(cand, nil)
			if _, err := r.fn(); !errors.Is(err, acceptance.ErrBadCandidate) {
				t.Fatalf("error = %v, want ErrBadCandidate", err)
			}
			if n := r.hc.grants.Load(); n != 0 {
				t.Errorf("%d IssueGrant calls for a candidate whose config is not bound, want 0", n)
			}
			if len(r.disp.all()) != 0 {
				t.Error("a job was dispatched")
			}
		})
	}
}

func TestScheduler_JobCarriesPinnedSwitchKey(t *testing.T) { // WI-24cj, PIP-15
	t.Parallel()
	r := newRig(t)
	r.startedRun()
	granted := r.disp.all()[0]
	if granted.SwitchKey != "dark-mode" {
		t.Fatalf("granted key = %q", granted.SwitchKey)
	}
	// The plan's key changes after the grant; a redispatch must still claim the key the run was granted for.
	r.plans.edit(func(v *intake.PlanView) { v.Key = "renamed-switch" })
	r.mustReread()
	jobs := r.disp.all()
	again := jobs[len(jobs)-1]
	if again.SwitchKey != "dark-mode" {
		t.Errorf("redispatched job carries key %q, want the pinned dark-mode", again.SwitchKey)
	}
	// The store opens it: the job is still the grant.
	r.driver.script(allPass())
	if err := r.runner.Run(t.Context(), again); err != nil {
		t.Fatalf("the pinned job did not run: %v", err)
	}
}

func TestQualification_SwitchKeyChangedNotQualified(t *testing.T) { // SEC-10, PIP-3
	t.Parallel()
	r := newRig(t)
	r.startedRun()
	r.finishRun(allPass())
	r.wantState("passed")
	if q, err := r.svc.Qualification(t.Context(), r.repo, r.issue.Number); err != nil || !q.Passed {
		t.Fatalf("setup: %+v, %v", q, err)
	}
	r.plans.edit(func(v *intake.PlanView) { v.Key = "renamed-switch" })
	q, err := r.svc.Qualification(t.Context(), r.repo, r.issue.Number)
	if err != nil || q.Passed {
		t.Fatalf("qualification = %+v, %v; want not passed after the plan's key changed", q, err)
	}
}

func TestQualification_StoreRecordWithOtherSwitchKeyNotQualified(t *testing.T) { // SEC-10
	t.Parallel()
	r := newRig(t)
	r.startedRun()
	r.finishRun(allPass())
	r.wantState("passed")
	r.hc.tamper = func(res *holdout.RunResult) { res.Record.SwitchKey = "other-switch" }
	q, err := r.svc.Qualification(t.Context(), r.repo, r.issue.Number)
	if err != nil || q.Passed || q.Reason != acceptance.QualRunNotFinal {
		t.Fatalf("qualification = %+v, %v; want QualRunNotFinal for a record with another key", q, err)
	}
}

func TestRunner_DriverInputUsesPinnedSwitchKeyAndConfig(t *testing.T) { // PIP-3, SEC-10
	t.Parallel()
	r := newRig(t)
	r.startedRun()
	job := r.disp.all()[0]
	res, err := r.testResult(job)
	if err != nil {
		t.Fatal(err)
	}
	r.driver.script(allPass())
	if err := r.runLatest(); err != nil {
		t.Fatal(err)
	}
	if len(r.driver.saw) != 1 {
		t.Fatalf("%d driver calls", len(r.driver.saw))
	}
	in := r.driver.saw[0]
	if in.Job.SwitchKey != res.Record.SwitchKey || in.SwitchConfig != res.Record.SwitchConfig || in.SwitchConfig == "" {
		t.Errorf("driver input key %q config %q, want the store's %q and %q", in.Job.SwitchKey, in.SwitchConfig, res.Record.SwitchKey, res.Record.SwitchConfig)
	}
	if _, err := acceptance.ParseSwitchConfig(in.SwitchConfig); err != nil {
		t.Errorf("the pinned text does not parse: %v", err)
	}
}

func TestRunner_PostOpenSwitchKeyMismatch(t *testing.T) { // WI-24cj, SEC-10
	t.Parallel()
	r := newRig(t)
	r.startedRun()
	job := r.disp.all()[0]
	truePins := holdout.JobPins{
		Repo: job.Repo, Issue: job.Issue, CandidateSHA: job.CandidateSHA, ArtifactDigest: job.ArtifactDigest,
		SwitchConfigDigest: job.SwitchConfigDigest, SwitchKey: job.SwitchKey,
	}
	job.SwitchKey = "other-switch"
	w := &countingWaker{Waker: acceptance.StoreWaker{Store: r.st, Forge: forgeName}}
	rs := &recordingStore{RunnerStore: truePinsStore{RunnerStore: r.ho, pins: truePins}}
	err := r.runnerFor(r.driver, rs, w, running{}, 0).Run(t.Context(), job)
	if !errors.Is(err, acceptance.ErrJobMismatch) {
		t.Fatalf("error = %v, want ErrJobMismatch", err)
	}
	if r.driver.calls != 0 || rs.records.Load() != 0 {
		t.Errorf("%d driver calls and %d records after a swapped key", r.driver.calls, rs.records.Load())
	}
	rs.wantReleases(t, job, holdout.ReleaseUnavailable)
}

func TestQualification_StoredSwitchConfigMustBindToRecord(t *testing.T) { // PIP-3, NFR-4, SEC-10
	t.Parallel()
	canon := func(t *testing.T, c acceptance.SwitchConfig) string {
		t.Helper()
		text, err := c.Canonical()
		if err != nil {
			t.Fatal(err)
		}
		return text
	}
	// Each case returns the tampered (text, digest) pair computed from the original record. A case that changes the
	// digest also rewrites the scheduler row's pinned digest, so the older row-versus-store digest check passes and the
	// binding clauses are the ones that refuse. The canonical case is refused only because ParseSwitchConfig demands
	// canonical bytes. The parse clause (perr == nil) itself remains an equivalent mutant: ParseSwitchConfig returns a
	// zero SwitchConfig on error, which then fails the SHA clause, so it has no case of its own.
	cases := map[string]func(t *testing.T, rec holdout.RunRecord) (text, digest string){
		"digest clause: another canonical config, digest left alone": func(t *testing.T, rec holdout.RunRecord) (string, string) {
			t.Helper()
			cfg, err := acceptance.ParseSwitchConfig(rec.SwitchConfig)
			if err != nil {
				t.Fatal(err)
			}
			cfg.FlagSet = "sha256:" + strings.Repeat("1", 64)
			cfg.Overrides = []acceptance.Override{{Key: cfg.Feature, Variant: "off"}}
			return canon(t, cfg), rec.SwitchConfigDigest
		},
		"SHA clause: a digested config for another SHA": func(t *testing.T, rec holdout.RunRecord) (string, string) {
			t.Helper()
			return acceptancetest.SwitchConfig(t, sha4, rec.SwitchKey)
		},
		"feature clause: a digested config for another feature key": func(t *testing.T, rec holdout.RunRecord) (string, string) {
			t.Helper()
			return acceptancetest.SwitchConfig(t, rec.CandidateSHA, "other-feature")
		},
		"canonical clause: valid JSON that is not canonical": func(t *testing.T, rec holdout.RunRecord) (string, string) {
			t.Helper()
			text := rec.SwitchConfig + "\n"
			return text, acceptance.SwitchConfigDigest(text)
		},
	}
	for name, mut := range cases {
		t.Run(name, func(t *testing.T) {
			t.Parallel()
			r := newRig(t)
			r.startedRun()
			r.finishRun(allPass())
			r.wantState("passed")
			var orig holdout.RunRecord
			r.hc.tamper = func(res *holdout.RunResult) { orig = res.Record }
			if q := r.qualReason(); !q.Passed {
				t.Fatalf("setup: %+v", q)
			}
			text, digest := mut(t, orig)
			if digest != orig.SwitchConfigDigest {
				r.editRow("f:"+r.issue.NodeID, func(m map[string]any) {
					objectOf(t, objectOf(t, m, "current"), "record")["switch_config_digest"] = digest
				})
			}
			r.hc.tamper = func(res *holdout.RunResult) {
				res.Record.SwitchConfig = text
				res.Record.SwitchConfigDigest = digest
			}
			if q := r.qualReason(); q.Passed || q.Reason != acceptance.QualRunNotFinal {
				t.Errorf("qualification = %+v, want it denied with %s", q, acceptance.QualRunNotFinal)
			}
		})
	}
}

func TestScheduler_SwitchKeyChangeWhileRunningReruns(t *testing.T) { // PIP-3, SEC-10
	t.Parallel()
	r, obs := observedRig(t)
	r.startedRun()
	firstRun := r.row().Current.RunID
	const newKey = "renamed-switch"
	r.plans.edit(func(v *intake.PlanView) { v.Key = newKey })
	r.cands.set(acceptancetest.Candidate(sha3, "sha256:"+strings.Repeat("e", 64), newKey), nil)
	r.finishRun(allPass())
	// A pass for the old key does not stand: nothing is observed and the feature stays open.
	if n := len(obs.calls()); n != 0 {
		t.Fatalf("%d observations for a pass under the old key, want 0", n)
	}
	if !slices.Contains(r.openSet(), r.issue.Number) {
		t.Errorf("open set %v lost the feature after a pass under the old key", r.openSet())
	}
	if q := r.qualReason(); q.Passed {
		t.Fatalf("qualification = %+v, want it not passed under the new key", q)
	}
	r.mustReread()
	row := r.row()
	if row.Current == nil || row.Current.RunID == firstRun || row.Current.Basis != "plan-change" {
		t.Fatalf("current run = %+v, want a new run with the plan-change basis", row.Current)
	}
	r.hc.grantedMu.Lock()
	granted := append([]holdout.RunRecord(nil), r.hc.granted...)
	r.hc.grantedMu.Unlock()
	if len(granted) == 0 {
		t.Fatal("no grant recorded")
	}
	if last := granted[len(granted)-1]; last.SwitchKey != newKey || last.RunID != row.Current.RunID {
		t.Errorf("last grant = %q for %q, want key %q pinned on the new run", last.SwitchKey, last.RunID, newKey)
	}
	r.finishRun(allPass())
	r.wantState("passed")
	var ids []string
	for _, o := range obs.calls() {
		ids = append(ids, o.RunID)
	}
	if diff := cmp.Diff([]string{row.Current.RunID}, ids); diff != "" {
		t.Errorf("observed runs (-want +got):\n%s", diff)
	}
	if q := r.qualReason(); !q.Passed || q.RunID != row.Current.RunID {
		t.Errorf("qualification = %+v, want passed on the new run", q)
	}
}

func TestScheduler_SwitchKeyChangeAtSameRevisionReruns(t *testing.T) { // PIP-3, SEC-10
	t.Parallel()
	r, obs := observedRig(t)
	r.startedRun()
	r.finishRun(allPass())
	r.wantState("passed")
	firstRun := r.row().Current.RunID
	if n := len(obs.calls()); n != 1 {
		t.Fatalf("setup: %d observations, want 1", n)
	}
	// Only the key changes; the plan revision stays. The candidate now serves the new key.
	const newKey = "renamed-switch"
	r.plans.edit(func(v *intake.PlanView) { v.Key = newKey })
	r.cands.set(acceptancetest.Candidate(sha3, "sha256:"+strings.Repeat("e", 64), newKey), nil)
	if q := r.qualReason(); q.Passed {
		t.Fatalf("qualification = %+v, want it not passed under the new key", q)
	}
	r.mustReread()
	row := r.row()
	if row.Current == nil || row.Current.RunID == firstRun || row.Current.Basis != "plan-change" {
		t.Fatalf("current run = %+v, want a new run with the plan-change basis", row.Current)
	}
	r.hc.grantedMu.Lock()
	granted := append([]holdout.RunRecord(nil), r.hc.granted...)
	r.hc.grantedMu.Unlock()
	if len(granted) == 0 {
		t.Fatal("no grant recorded")
	}
	if last := granted[len(granted)-1]; last.SwitchKey != newKey || last.RunID != row.Current.RunID {
		t.Errorf("last grant = %q for %q, want key %q pinned on the new run", last.SwitchKey, last.RunID, newKey)
	}
	if q := r.qualReason(); q.Passed {
		t.Fatalf("qualification = %+v, want it not passed until the new run passes", q)
	}
	r.finishRun(allPass())
	r.wantState("passed")
	if q := r.qualReason(); !q.Passed || q.RunID != row.Current.RunID {
		t.Errorf("qualification = %+v, want passed on the new run", q)
	}
	var ids []string
	for _, o := range obs.calls() {
		ids = append(ids, o.RunID)
	}
	if diff := cmp.Diff([]string{firstRun, row.Current.RunID}, ids); diff != "" {
		t.Errorf("observed runs (-want +got):\n%s", diff)
	}
}
