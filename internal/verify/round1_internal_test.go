// Copyright 2026 The Lightsout Authors
// SPDX-License-Identifier: Apache-2.0

package verify

import (
	"context"
	"reflect"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/elliott-davis/lightsout/internal/contract"
	"github.com/elliott-davis/lightsout/internal/forge"
	"github.com/elliott-davis/lightsout/internal/gate"
	"github.com/elliott-davis/lightsout/internal/nonswitch"
	"github.com/elliott-davis/lightsout/internal/oracle"
	"github.com/elliott-davis/lightsout/internal/review"
)

func TestApprovalData_DeclaredIsNonSwitchableWithoutADeclaration(t *testing.T) { // PIP-9, CON-8
	t.Parallel()
	ap := review.Approval{Generation: 2, ImpactRevision: "sha256:" + strings.Repeat("1", 64), RecoveryRevision: "sha256:" + strings.Repeat("2", 64)}
	in := &Inputs{Declared: true, Nonswitch: &nonswitch.Decision{Approval: &ap}} // no Declaration in the body
	for _, route := range []Route{RouteDark, RouteLightsOn} {
		ns, lo := approvalData(in, route, 5)
		if ns == nil || !reflect.DeepEqual(*ns, ap) || lo != nil {
			t.Errorf("route %s: nonSwitchable %+v, lightsOn %+v, want the declaration's approval and no lights-on data", route, ns, lo)
		}
	}
	// An undeclared lights-on change takes its approval data from the body, and a dark one has none.
	in = &Inputs{Declaration: &Declaration{ImpactRevision: ap.ImpactRevision, RecoveryRevision: ap.RecoveryRevision}}
	if ns, lo := approvalData(in, RouteLightsOn, 5); ns != nil || lo == nil || lo.Generation != 5 {
		t.Errorf("lights-on: %+v %+v", ns, lo)
	}
	if ns, lo := approvalData(in, RouteDark, 5); ns != nil || lo != nil {
		t.Errorf("dark: %+v %+v", ns, lo)
	}
}

func TestCheckState_UnpinnedCheckIsNeverSatisfied(t *testing.T) { // PIP-2
	t.Parallel()
	run := forge.CheckRun{Name: "ci", ProducerAppID: "666", Status: forge.CheckCompleted, Conclusion: forge.ConclusionSuccess}
	unpinned := forge.RequiredCheck{Context: "ci"}
	if got := checkState([]forge.CheckRun{run}, unpinned); got == CheckSuccess {
		t.Fatal("a foreign App's success satisfied an unpinned check")
	}
	if got := checkState(nil, unpinned); got != CheckPending {
		t.Errorf("no runs: %v, want pending", got)
	}
	if got := checkState([]forge.CheckRun{run}, forge.RequiredCheck{Context: "ci", AppID: "666"}); got != CheckSuccess {
		t.Errorf("a pinned check with its App's success: %v", got)
	}
	if got := checkState([]forge.CheckRun{run}, forge.RequiredCheck{Context: "ci", AppID: "15368"}); got == CheckSuccess {
		t.Error("another App's success satisfied a pinned check")
	}
}

type fakeNonswitch struct{ out NonswitchInputs }

func (f fakeNonswitch) NonswitchInputs(context.Context, NonswitchRequest) (NonswitchInputs, error) {
	return f.out, nil
}

func TestCollectNonswitch_AuthorizationIDKeptAndMismatchRejected(t *testing.T) { // PIP-9, SEC-2
	t.Parallel()
	sha := func(c string) string { return strings.Repeat(c, 40) }
	tgt := gate.Target{Forge: "fake", Repo: "r", PR: 1, HeadSHA: sha("a"), CandidateSHA: sha("b")}
	run := func(src NonswitchInputs) nonswitch.Decision {
		t.Helper()
		v := &Verifier{d: Deps{Nonswitch: fakeNonswitch{out: src}}}
		m := &member{repo: "r", pr: forge.PullRequest{Number: 1}, issue: forge.Issue{NodeID: "node"}, baseline: sha("c")}
		c := &collected{eff: &contract.Effective{Revision: sha("d"), InstallRevision: sha("e")}}
		c.in.Gate = &gate.Decision{Target: tgt, PolicyRevision: sha("d"), InstallRevision: sha("e"), Disposition: gate.Pending}
		c.in.Oracle = &oracle.Decision{
			Target: tgt, BaselineSHA: sha("c"), PolicyRevision: sha("d"), InstallRevision: sha("e"), Kind: oracle.KindTask,
			AuthorizationID: "auth-1", Disposition: oracle.Blocked, Reasons: []oracle.Reason{oracle.ReasonOracleMissing},
		}
		c.in.Kind = string(oracle.KindTask)
		if err := v.collectNonswitch(t.Context(), m, c, tgt); err != nil {
			t.Fatal(err)
		}
		return *c.in.Nonswitch
	}
	invalid := func(d nonswitch.Decision) bool { return slices.Contains(d.Reasons, nonswitch.ReasonInvalidInput) }
	if d := run(NonswitchInputs{}); invalid(d) || d.AuthorizationID != "auth-1" {
		t.Errorf("a source that names no authorization changed the oracle's: %+v", d)
	}
	if d := run(NonswitchInputs{AuthorizationID: "auth-1"}); invalid(d) {
		t.Errorf("a source that agrees was rejected: %+v", d)
	}
	if d := run(NonswitchInputs{AuthorizationID: "other"}); !invalid(d) {
		t.Errorf("a source that names another authorization was accepted: %+v", d)
	}
}

func TestCheckState_QueuedRerunIsPending(t *testing.T) { // PIP-2
	t.Parallel()
	started := time.Date(2026, 11, 26, 12, 0, 0, 0, time.UTC)
	done := forge.CheckRun{ID: "100", Name: "ci", ProducerAppID: "15368", Status: forge.CheckCompleted, Conclusion: forge.ConclusionSuccess, Started: started}
	// A queued re-run has no start time yet and a higher ID: it is the newest run, and the check is pending again.
	queued := forge.CheckRun{ID: "101", Name: "ci", ProducerAppID: "15368", Status: forge.CheckQueued}
	rc := forge.RequiredCheck{Context: "ci", AppID: "15368"}
	for _, runs := range [][]forge.CheckRun{{done, queued}, {queued, done}} {
		if got := checkState(runs, rc); got != CheckPending {
			t.Errorf("a queued re-run over a success: %v, want pending", got)
		}
	}
	// A queued run with a lower ID than the success is older: the success stands.
	old := queued
	old.ID = "99"
	if got := checkState([]forge.CheckRun{done, old}, rc); got != CheckSuccess {
		t.Errorf("an older queued run over a success: %v, want success", got)
	}
	// The same order holds for the factory's own latest run.
	v := &Verifier{cfg: Config{FactoryAppID: "factory"}}
	fdone := done
	fdone.Name, fdone.ProducerAppID = CheckName, "factory"
	fqueued := queued
	fqueued.Name, fqueued.ProducerAppID = CheckName, "factory"
	for _, runs := range [][]forge.CheckRun{{fdone, fqueued}, {fqueued, fdone}} {
		if got := v.latestFactoryRun(runs); got == nil || got.ID != "101" {
			t.Errorf("latestFactoryRun = %+v, want the queued run 101", got)
		}
	}
}

func TestRulesMode_Enqueues(t *testing.T) { // SEC-2
	t.Parallel()
	for mode, want := range map[RulesMode]bool{RulesDark: true, RulesLightsOn: true, RulesAdvisory: false, RulesRefused: false, "bogus": false, "": false} {
		if got := mode.enqueues(); got != want {
			t.Errorf("%q.enqueues() = %v, want %v", mode, got, want)
		}
	}
}
