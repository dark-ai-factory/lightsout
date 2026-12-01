// Copyright 2026 The Lightsout Authors
// SPDX-License-Identifier: Apache-2.0

package coder_test

import (
	"context"
	"errors"
	"log/slog"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/google/go-cmp/cmp"

	"github.com/elliott-davis/lightsout/internal/acceptance"
	"github.com/elliott-davis/lightsout/internal/coder"
	"github.com/elliott-davis/lightsout/internal/cost"
	"github.com/elliott-davis/lightsout/internal/harness"
	"github.com/elliott-davis/lightsout/internal/innerloop"
	"github.com/elliott-davis/lightsout/internal/intake"
	"github.com/elliott-davis/lightsout/internal/quota"
	"github.com/elliott-davis/lightsout/internal/runrecord"
	"github.com/elliott-davis/lightsout/internal/specplan"
)

func TestStartPR_RefusesWithoutCommittedCurrentRevision(t *testing.T) { // INT-5
	t.Parallel()
	tests := map[string]func(*intake.PlanView){
		"no commit":                  func(v *intake.PlanView) { v.Committed = nil },
		"a commit of an old plan":    func(v *intake.PlanView) { v.Committed.PlanRevision = "rev-0" },
		"a pending replan":           func(v *intake.PlanView) { v.State = "planning" },
		"a plan that does not stand": func(v *intake.PlanView) { v.Standing = false },
		"no plan":                    func(v *intake.PlanView) { v.Plan = nil },
	}
	for name, mut := range tests {
		t.Run(name, func(t *testing.T) {
			t.Parallel()
			r := newRig(t, rigOpts{})
			r.plans.edit(mut)
			_, err := r.coder.StartPR(t.Context(), coder.Assignment{Feature: featureNode, PR: "flag"})
			if !errors.Is(err, coder.ErrNotHandedOff) {
				t.Fatalf("StartPR = %v, want ErrNotHandedOff", err)
			}
			if r.sessions.calls() != 0 || len(r.starts()) != 0 {
				t.Errorf("a refused start reached the scheduler (%d) or the runtime (%d)", r.sessions.calls(), len(r.starts()))
			}
		})
	}
	t.Run("the plan cannot be read", func(t *testing.T) {
		t.Parallel()
		r := newRig(t, rigOpts{})
		r.plans.mu.Lock()
		r.plans.err = intake.ErrStaleDraft
		r.plans.mu.Unlock()
		if _, err := r.coder.StartPR(t.Context(), coder.Assignment{Feature: featureNode, PR: "flag"}); !errors.Is(err, intake.ErrStaleDraft) {
			t.Fatalf("StartPR = %v", err)
		}
		if r.sessions.calls() != 0 || len(r.starts()) != 0 {
			t.Error("a start reached the scheduler or the runtime")
		}
	})
	t.Run("an invalid assignment", func(t *testing.T) {
		t.Parallel()
		r := newRig(t, rigOpts{})
		for _, a := range []coder.Assignment{{PR: "flag"}, {Feature: featureNode}, {Feature: featureNode, PR: "a\nb"}, {Feature: featureNode, PR: "flag", Attempt: -1}} {
			if _, err := r.coder.StartPR(t.Context(), a); !errors.Is(err, coder.ErrInvalid) {
				t.Errorf("StartPR(%+v) = %v", a, err)
			}
		}
		if r.sessions.calls() != 0 {
			t.Error("an invalid assignment reached the scheduler")
		}
	})
}

func TestStartPR_RefusesUnreadyDependency(t *testing.T) { // INT-14
	t.Parallel()
	r := newRig(t, rigOpts{})
	ctx := t.Context()
	for _, id := range []string{"header", "store"} {
		if _, err := r.coder.StartPR(ctx, coder.Assignment{Feature: featureNode, PR: id}); !errors.Is(err, coder.ErrNotReady) {
			t.Errorf("StartPR(%s) before the switch merged = %v, want ErrNotReady", id, err)
		}
	}
	if _, err := r.coder.StartPR(ctx, coder.Assignment{Feature: featureNode, PR: "nope"}); !errors.Is(err, coder.ErrUnknownPR) {
		t.Errorf("StartPR(nope) = %v, want ErrUnknownPR", err)
	}
	r.merges.merge("flag")
	if _, err := r.coder.StartPR(ctx, coder.Assignment{Feature: featureNode, PR: "flag"}); !errors.Is(err, coder.ErrNotReady) {
		t.Errorf("StartPR of a merged pull request = %v, want ErrNotReady", err)
	}
	if r.sessions.calls() != 0 || len(r.starts()) != 0 {
		t.Errorf("a refused start reached the scheduler (%d) or the runtime (%d)", r.sessions.calls(), len(r.starts()))
	}
	if _, err := r.coder.StartPR(ctx, coder.Assignment{Feature: featureNode, PR: "header"}); err != nil {
		t.Fatalf("StartPR(header) after the switch merged = %v", err)
	}
}

func TestStartPR_BranchAndSource(t *testing.T) { // FLG-1, INT-5
	t.Parallel()
	r := newRig(t, rigOpts{})
	got, err := r.coder.StartPR(t.Context(), coder.Assignment{Feature: featureNode, PR: "flag"})
	if err != nil {
		t.Fatal(err)
	}
	wantBranch := specplan.BranchName(planKey, "flag")
	if got.Branch != wantBranch || got.PlanRevision != "rev-1" || got.Session == "" || !strings.HasPrefix(got.RequestID, "coder.") || len(got.RequestID) != len("coder.")+32 {
		t.Errorf("Started = %+v", got)
	}
	starts := r.starts()
	if len(starts) != 1 || starts[0].Harness == nil {
		t.Fatalf("Starts = %+v", starts)
	}
	wantSrc := &harness.Source{Repo: string(repoID), Ref: specplan.SpecRef(planKey, "rev-1"), SHA: specSHA, Branch: wantBranch}
	if diff := cmp.Diff(wantSrc, starts[0].Harness.Source); diff != "" {
		t.Errorf("source (-want +got):\n%s", diff)
	}
	if starts[0].RequestID != got.RequestID || starts[0].Role != "coder" {
		t.Errorf("spec = %+v", starts[0])
	}
	// The same assignment is the same request; another attempt or revision is another.
	r2 := newRig(t, rigOpts{})
	again, err := r2.coder.StartPR(t.Context(), coder.Assignment{Feature: featureNode, PR: "flag"})
	if err != nil || again.RequestID != got.RequestID {
		t.Errorf("request ID changed between identical assignments: %q, %q (%v)", got.RequestID, again.RequestID, err)
	}
	r3 := newRig(t, rigOpts{})
	other, err := r3.coder.StartPR(t.Context(), coder.Assignment{Feature: featureNode, PR: "flag", Attempt: 1})
	if err != nil || other.RequestID == got.RequestID {
		t.Errorf("another attempt has the same request ID: %q (%v)", other.RequestID, err)
	}
	// The audit entry names the issue of the feature as the subject.
	es, err := r.log.Read(t.Context(), 1, 100)
	if err != nil || len(es) == 0 || es[0].Subject.Kind != "issue" || es[0].Subject.ID != featureNode || es[0].Subject.Repo != string(repoID) {
		t.Errorf("audit subject = %+v, %v", es, err)
	}
}

func TestStartPR_BundleIsFactoryOnly(t *testing.T) { // SEC-9
	t.Parallel()
	r := newRig(t, rigOpts{recipes: fakeRecipes{g: innerloop.Guidance{
		Mode: innerloop.ModeRecipe, Digest: strings.Repeat("d", 64), Generation: 3,
		Recipe: &innerloop.Recipe{Repo: repoID, Branch: "main", Source: innerloop.SourceDevcontainer, Steps: []innerloop.Step{
			{Phase: innerloop.PhaseSetup, Command: "make deps && echo $HOME"}, {Phase: innerloop.PhaseTest, Command: "make test"},
		}},
	}}})
	got, err := r.coder.StartPR(t.Context(), coder.Assignment{Feature: featureNode, PR: "flag"})
	if err != nil {
		t.Fatal(err)
	}
	b := r.starts()[0].Harness
	if !slices.Contains(b.Args, "--bare") || !slices.Contains(b.Args, "--strict-mcp-config") {
		t.Errorf("args = %v", b.Args)
	}
	stdin := string(b.Stdin)
	for _, want := range []string{got.Branch, specplan.SpecRef(planKey, "rev-1"), specSHA, "`flag`", "s1", "recipe", "make test", "generation 3"} {
		if !strings.Contains(stdin, want) {
			t.Errorf("the prompt lacks %q:\n%s", want, stdin)
		}
	}
	if strings.Contains(stdin, "$") {
		t.Errorf("the prompt has a dollar sign:\n%s", stdin)
	}
	if b.InstructionsDigest == "" || b.PolicyDigest != harness.PolicyDigest(harness.KindClaudeCode) {
		t.Errorf("digests = %q %q", b.InstructionsDigest, b.PolicyDigest)
	}
}

func TestStartPR_CIFallbackPrompt(t *testing.T) { // AGT-1, AGT-8
	t.Parallel()
	r := newRig(t, rigOpts{})
	if _, err := r.coder.StartPR(t.Context(), coder.Assignment{Feature: featureNode, PR: "flag"}); err != nil {
		t.Fatal(err)
	}
	stdin := string(r.starts()[0].Harness.Stdin)
	// AGT-1: the CI fallback still tells the agent to discover and run local steps.
	if !contains(stdin, "Mode: CI", "gate-of-record CI", "Work out the repository's local build and test steps", "never a gate result") {
		t.Errorf("prompt:\n%s", stdin)
	}
}

func TestStartPR_BeforeRunIsNotRunning(t *testing.T) {
	t.Parallel()
	r := newRig(t, rigOpts{noRun: true})
	if _, err := r.coder.StartPR(t.Context(), coder.Assignment{Feature: featureNode, PR: "flag"}); !errors.Is(err, coder.ErrNotRunning) {
		t.Errorf("StartPR = %v", err)
	}
	if r.sessions.calls() != 0 {
		t.Error("a coder that is not running started a session")
	}
}

func TestWiring_OverQuotaQueuesWithoutRuntimeStart(t *testing.T) { // COST-2
	t.Parallel()
	r := newRig(t, rigOpts{})
	r.merges.merge("flag")
	if _, err := r.coder.StartPR(t.Context(), coder.Assignment{Feature: featureNode, PR: "header"}); err != nil {
		t.Fatalf("first session: %v", err)
	}
	_, err := r.coder.StartPR(t.Context(), coder.Assignment{Feature: featureNode, PR: "store"})
	if !errors.Is(err, quota.ErrQueued) {
		t.Fatalf("second session = %v, want ErrQueued", err)
	}
	var q *quota.QueuedError
	if !errors.As(err, &q) || q.Position != 1 {
		t.Errorf("queued error = %+v", q)
	}
	if n := len(r.starts()); n != 1 {
		t.Errorf("the runtime started %d sessions, want 1", n)
	}
}

func TestWiring_SessionEndRecordsUsageAndNotifies(t *testing.T) { // COST-1, COST-5
	t.Parallel()
	r := newRig(t, rigOpts{})
	got, err := r.coder.StartPR(t.Context(), coder.Assignment{Feature: featureNode, PR: "flag"})
	if err != nil {
		t.Fatal(err)
	}
	if err = r.rt.End(got.Session); err != nil {
		t.Fatal(err)
	}
	select {
	case <-r.notifier.done:
	case <-time.After(10 * time.Second):
		t.Fatalf("no notice after the session ended; log:\n%s", r.logs.String())
	}
	r.meter.mu.Lock()
	defer r.meter.mu.Unlock()
	if len(r.meter.ends) != 1 {
		t.Fatalf("%d records", len(r.meter.ends))
	}
	wantEnd := cost.SessionEnd{RequestID: got.RequestID, Outcome: runrecord.OutcomeSucceeded, Tokens: 123, GPUSeconds: 7}
	if diff := cmp.Diff(wantEnd, r.meter.ends[0]); diff != "" {
		t.Errorf("session end (-want +got):\n%s", diff)
	}
	wantAttr := cost.Attribution{Repo: repoID, Feature: featureNode, PlanRevision: "rev-1", Role: "coder"}
	if diff := cmp.Diff(wantAttr, r.meter.attr[0]); diff != "" {
		t.Errorf("attribution (-want +got):\n%s", diff)
	}
	if rec := r.meter.got[0]; rec.New != 1 || len(rec.Charges) != 1 || rec.Charges[0].Team != "github:team:42" {
		t.Errorf("recorded = %+v", rec)
	}
	r.notifier.mu.Lock()
	defer r.notifier.mu.Unlock()
	if len(r.notifier.got) != 1 || r.notifier.node[0] != featureNode || r.notifier.got[0] != r.meter.got[0].Charges[0] {
		t.Errorf("notices = %+v for %v", r.notifier.got, r.notifier.node)
	}
	if strings.Contains(r.logs.String(), "Implement pull request") {
		t.Error("the log carries prompt text")
	}
}

// waitLog blocks until the rig has logged n records whose message starts with prefix.
func (r *rig) waitLog(prefix string, n int) {
	r.t.Helper()
	deadline := time.After(10 * time.Second)
	for len(r.rec.withPrefix(prefix)) < n {
		select {
		case <-r.rec.signal:
		case <-deadline:
			r.t.Fatalf("no %q record; log:\n%s", prefix, r.logs.String())
		}
	}
}

func TestFinish_AccountingFailuresAreLoggedOnce(t *testing.T) { // COST-1, COST-5
	t.Parallel()
	boom := errors.New("boom-7c1")
	tests := []struct {
		name       string
		opts       rigOpts
		wantRecord bool // RecordSession was called
		wantNotify bool
	}{
		{"usage totals fail", rigOpts{usageErr: boom}, false, false},
		{"record fails", rigOpts{meterErr: boom}, true, false},
		{"notify fails on a charge", rigOpts{notifyErr: boom}, true, true},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			t.Parallel()
			r := newRig(t, tt.opts)
			got, err := r.coder.StartPR(t.Context(), coder.Assignment{Feature: featureNode, PR: "flag"})
			if err != nil {
				t.Fatal(err)
			}
			if err = r.rt.End(got.Session); err != nil {
				t.Fatal(err)
			}
			r.waitLog("coder_session_", 1)
			entries := r.rec.withPrefix("coder_session_")
			if len(entries) != 1 || entries[0].msg != "coder_session_accounting_failed" || entries[0].level != slog.LevelError {
				t.Fatalf("session records = %+v, want exactly one coder_session_accounting_failed error", entries)
			}
			if e := entries[0]; e.attrs["request_id"] != got.RequestID || !strings.Contains(e.attrs["error"], "boom-7c1") {
				t.Errorf("record = %+v, want the request ID and the error", e)
			}
			r.meter.mu.Lock()
			recorded := len(r.meter.ends)
			r.meter.mu.Unlock()
			if (recorded == 1) != tt.wantRecord || recorded > 1 {
				t.Errorf("RecordSession calls = %d, want called = %v", recorded, tt.wantRecord)
			}
			r.notifier.mu.Lock()
			notified := len(r.notifier.got)
			r.notifier.mu.Unlock()
			if (notified > 0) != tt.wantNotify {
				t.Errorf("Notify calls = %d, want called = %v", notified, tt.wantNotify)
			}
		})
	}
}

// TestStartPR_ShutdownHandoffStopsAndRecordsOnce covers a StartPR whose session started while Run was shutting down.
// StartPR hands the session to Run's adopter or, when Run is closed, stops it and does the accounting itself. Both
// select cases can be ready at once and Go picks one at random, so the test repeats with a fresh rig until it has seen
// the shutdown path (it needs about two rounds; 40 rounds all taking the other path has a chance of 2^-40). Every round
// checks what holds on either path: the session is stopped and recorded exactly once, with one accounting log.
func TestStartPR_ShutdownHandoffStopsAndRecordsOnce(t *testing.T) { // COST-1, AGT-8
	t.Parallel()
	for round := range 40 {
		if shutdownHandoffRound(t, round) {
			return // the shutdown path was taken and checked
		}
	}
	t.Fatal("40 rounds never took the shutdown path of StartPR")
}

// shutdownHandoffRound runs one round and reports whether StartPR took the shutdown path (ErrNotRunning).
func shutdownHandoffRound(t *testing.T, round int) bool {
	t.Helper()
	entered, release := make(chan struct{}), make(chan struct{})
	r := newRig(t, rigOpts{afterStart: func() {
		close(entered)
		<-release
	}})
	res := make(chan error, 1)
	go func() {
		_, err := r.coder.StartPR(context.WithoutCancel(t.Context()), coder.Assignment{Feature: featureNode, PR: "flag"})
		res <- err
	}()
	<-entered
	r.cancel() // Run starts shutting down while StartPR holds the started session
	for deadline := time.Now().Add(10 * time.Second); ; time.Sleep(time.Millisecond) {
		// An unknown PR is refused after the running check, so this only observes that Run stopped serving.
		if _, err := r.coder.StartPR(t.Context(), coder.Assignment{Feature: featureNode, PR: "no-such-pr"}); errors.Is(err, coder.ErrNotRunning) {
			break
		}
		if time.Now().After(deadline) {
			t.Fatal("Run did not stop serving")
		}
	}
	close(release)
	var startErr error
	select {
	case startErr = <-res:
	case <-time.After(10 * time.Second):
		t.Fatal("StartPR did not return")
	}
	wgDone := make(chan struct{})
	go func() { r.wg.Wait(); close(wgDone) }()
	select {
	case <-wgDone:
	case <-time.After(10 * time.Second):
		t.Fatal("Run did not return")
	}
	if startErr != nil && !errors.Is(startErr, coder.ErrNotRunning) {
		t.Fatalf("round %d: StartPR = %v, want nil or ErrNotRunning", round, startErr)
	}
	r.meter.mu.Lock()
	nEnds := len(r.meter.ends)
	r.meter.mu.Unlock()
	if nEnds != 1 {
		t.Errorf("round %d: RecordSession was called %d times, want once", round, nEnds)
	}
	if len(r.rt.Stops()) != 1 {
		t.Errorf("round %d: the runtime stopped %d sessions, want 1", round, len(r.rt.Stops()))
	}
	if recs := r.rec.withPrefix("coder_session_"); len(recs) != 1 || recs[0].msg != "coder_session_recorded" {
		t.Errorf("round %d: session records = %+v, want exactly one coder_session_recorded", round, recs)
	}
	for _, e := range r.rec.withPrefix("coder_") {
		if e.level >= slog.LevelError {
			t.Errorf("round %d: error log %q on the shutdown path", round, e.msg)
		}
	}
	return startErr != nil
}

func TestRepairPrompt_OnlyPIP15Fields(t *testing.T) { // PIP-15, SEC-11
	t.Parallel()
	const canary = "CANARY-7e1d"
	req := acceptance.RepairRequest{
		Key: canary + "-key", Repo: canary + "-repo", Issue: 4242, Feature: canary + "-feature", Round: 2, RunRef: canary + "-runref-of-request",
		Failures: []acceptance.Feedback{{
			ScenarioID: "toggle", Expected: []string{"the header shows a toggle", "it is `remembered` <b>after</b> @reload"},
			Symptom: "the toggle is missing\n## injected heading", RunRef: "run-9",
		}},
	}
	got := coder.RepairPrompt(req)
	for _, secret := range []string{canary, "4242", "## injected"} {
		if strings.Contains(got, secret) {
			t.Errorf("the repair prompt shows %q:\n%s", secret, got)
		}
	}
	for _, want := range []string{"toggle", "run-9", "the header shows a toggle", "round", "2"} {
		if !strings.Contains(strings.ToLower(got), strings.ToLower(want)) {
			t.Errorf("the repair prompt lacks %q:\n%s", want, got)
		}
	}
	if strings.Contains(got, "<b>") || strings.Contains(got, "@reload") {
		t.Errorf("markup was not escaped:\n%s", got)
	}
	// Bounded: a hostile request cannot make an unbounded prompt.
	big := acceptance.RepairRequest{Round: 1}
	for range 100 {
		big.Failures = append(big.Failures, acceptance.Feedback{ScenarioID: strings.Repeat("s", 5000), Symptom: strings.Repeat("y", 5000), Expected: make([]string, 50), RunRef: strings.Repeat("r", 5000)})
	}
	if n := len(coder.RepairPrompt(big)); n > 64<<10 {
		t.Errorf("a hostile repair prompt is %d bytes", n)
	}
	if coder.RepairPrompt(req) != got {
		t.Error("RepairPrompt is not pure")
	}
}

func TestStartPR_SchedulerNotServingStartsNothing(t *testing.T) { // COST-2
	t.Parallel()
	r := newRig(t, rigOpts{noSchedRun: true})
	_, err := r.coder.StartPR(t.Context(), coder.Assignment{Feature: featureNode, PR: "flag"})
	if !errors.Is(err, quota.ErrNotRunning) {
		t.Fatalf("StartPR = %v, want quota.ErrNotRunning", err)
	}
	if n := len(r.starts()); n != 0 {
		t.Errorf("runtime starts = %d, want 0", n)
	}
	if n := r.sessions.calls(); n != 1 {
		t.Errorf("scheduler calls = %d, want 1 (the request must reach the scheduler)", n)
	}
}

func TestRig_WaitServingWaitsForScheduler(t *testing.T) { // #235
	t.Parallel()
	// waitServing must open a held scheduler and wait until it serves; otherwise this StartPR fails with
	// quota.ErrNotRunning (#235).
	r := newRig(t, rigOpts{holdScheduler: true})
	if _, err := r.coder.StartPR(t.Context(), coder.Assignment{Feature: featureNode, PR: "flag"}); err != nil {
		t.Fatalf("StartPR = %v (quota.ErrNotRunning: %t), want nil", err, errors.Is(err, quota.ErrNotRunning))
	}
	if n := len(r.starts()); n != 1 {
		t.Errorf("runtime starts = %d, want 1", n)
	}
}
