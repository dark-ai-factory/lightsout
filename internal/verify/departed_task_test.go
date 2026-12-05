// Copyright 2026 The Lightsout Authors
// SPDX-License-Identifier: Apache-2.0

package verify_test

import (
	"context"
	"errors"
	"log/slog"
	"testing"
	"time"

	"github.com/google/go-cmp/cmp"

	"github.com/elliott-davis/lightsout/internal/authz"
	"github.com/elliott-davis/lightsout/internal/forge"
	"github.com/elliott-davis/lightsout/internal/store"
	"github.com/elliott-davis/lightsout/internal/verify"
)

// setUpdateErr makes every UpdateCheckRun answer err until it is cleared with nil.
func (f *flakyForge) setUpdateErr(err error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.updateErr = err
}

// failedFirstCancel is a Retrying candidate whose pull request closed, whose repository pass recorded the departure
// and failed to cancel the run, with the forge restored afterwards. No webhook or further pass follows.
func failedFirstCancel(t *testing.T, r *rig) (pr int, cand string, run forge.CheckRun) {
	t.Helper()
	pr, cand, run = retryingCandidate(t, r)
	if err := r.fg.ClosePullRequest(t.Context(), r.repo, pr); err != nil {
		t.Fatal(err)
	}
	r.flaky.setUpdateErr(errors.New("the forge refused the update"))
	if err := r.repoPass(); err != nil {
		t.Fatal(err)
	}
	r.flaky.setUpdateErr(nil)
	if got := r.latest(cand); got.Status != forge.CheckInProgress {
		t.Fatalf("setup: run = %+v, want it still in progress", got)
	}
	if diff := cmp.Diff(map[string]int{cand: 1}, r.departedOf()); diff != "" {
		t.Fatalf("setup: departed (-want +got):\n%s", diff)
	}
	return pr, cand, run
}

func TestDepartedTask_CancelsAfterFailedFirstCancelWithoutWebhook(t *testing.T) { // PIP-2
	t.Parallel()
	r := memRig(t)
	_, cand, run := failedFirstCancel(t, r)
	if err := r.v.SettleDeparted(t.Context()); err != nil {
		t.Fatal(err)
	}
	runs := r.runs(cand)
	if len(runs) != 1 {
		t.Fatalf("runs = %+v, want the one run, updated in place", runs)
	}
	if got := runs[0]; got.ID != run.ID || got.Status != forge.CheckCompleted || got.Conclusion != forge.ConclusionCancelled {
		t.Fatalf("run = %+v, want run %s completed cancelled", got, run.ID)
	}
	if r.successes(cand) != 0 {
		t.Fatalf("a success was written on the departed candidate: %+v", r.runs(cand))
	}
	if err := r.v.SettleDeparted(t.Context()); err != nil {
		t.Fatal(err)
	}
	if d := r.departedOf(); len(d) != 0 {
		t.Fatalf("departed after one more tick = %v, want it empty", d)
	}
}

func TestDepartedTask_NoDepartedMakesNoForgeCalls(t *testing.T) { // PIP-2
	t.Parallel()
	r := memRig(t)
	ready(t, r)
	if err := r.repoPass(); err != nil {
		t.Fatal(err)
	}
	before := r.flaky.forgeCalls()
	if err := r.v.SettleDeparted(t.Context()); err != nil {
		t.Fatal(err)
	}
	if n := r.flaky.forgeCalls(); n != before {
		t.Fatalf("forge calls went from %d to %d with nothing departed", before, n)
	}
	if n := r.flaky.updateCount(); n != 0 {
		t.Fatalf("UpdateCheckRun calls = %d, want 0", n)
	}
}

func TestDepartedTask_SkipsWhileHalted(t *testing.T) { // SEC-6, PIP-2
	t.Parallel()
	r := memRig(t)
	_, cand, _ := failedFirstCancel(t, r)
	r.halt.set(true)
	before := r.flaky.forgeCalls()
	if err := r.v.SettleDeparted(t.Context()); err != nil {
		t.Fatal(err)
	}
	if n := r.flaky.forgeCalls(); n != before {
		t.Fatalf("forge calls went from %d to %d while halted", before, n)
	}
	if got := r.latest(cand); got.Status != forge.CheckInProgress {
		t.Fatalf("run = %+v, want it untouched while halted", got)
	}
	if diff := cmp.Diff(map[string]int{cand: 1}, r.departedOf()); diff != "" {
		t.Fatalf("departed while halted (-want +got):\n%s", diff)
	}
	r.halt.set(false)
	if err := r.v.SettleDeparted(t.Context()); err != nil {
		t.Fatal(err)
	}
	if got := r.latest(cand); got.Status != forge.CheckCompleted {
		t.Fatalf("run = %+v, want it cancelled once the halt is lifted", got)
	}
}

func TestDepartedTask_ForeignRunLeftAlone(t *testing.T) { // SEC-11, PIP-2
	t.Parallel()
	r := memRig(t)
	_, cand, own := failedFirstCancel(t, r)
	foreign, err := r.fg.AddCheckRun(t.Context(), forge.CheckRun{
		Repo: r.repo, HeadSHA: cand, Name: verify.CheckName, ProducerAppID: "666", Status: forge.CheckInProgress, Started: r.clock.Now(),
	})
	if err != nil {
		t.Fatal(err)
	}
	if err = r.v.SettleDeparted(t.Context()); err != nil {
		t.Fatal(err)
	}
	runs, err := r.fg.ListCheckRuns(t.Context(), r.repo, cand)
	if err != nil {
		t.Fatal(err)
	}
	seen := map[string]forge.CheckRun{}
	for _, run := range runs {
		seen[run.ID] = run
	}
	if got := seen[foreign.ID]; got.Status != forge.CheckInProgress || got.Conclusion != forge.ConclusionNone {
		t.Fatalf("foreign run = %+v, want it untouched", got)
	}
	if got := seen[own.ID]; got.Status != forge.CheckCompleted || got.Conclusion != forge.ConclusionCancelled {
		t.Fatalf("own run = %+v, want it cancelled", got)
	}
}

func TestDepartedTask_DropsAfterMaxTries(t *testing.T) { // PIP-2
	t.Parallel()
	r := memRig(t)
	_, cand, _ := failedFirstCancel(t, r)
	r.flaky.setUpdateErr(errors.New("the forge refuses every update"))
	for want := 2; want <= 5; want++ {
		if err := r.v.SettleDeparted(t.Context()); err != nil {
			t.Fatal(err)
		}
		if diff := cmp.Diff(map[string]int{cand: want}, r.departedOf()); diff != "" {
			t.Fatalf("departed (-want +got):\n%s", diff)
		}
	}
	if err := r.v.SettleDeparted(t.Context()); err != nil {
		t.Fatal(err)
	}
	if d := r.departedOf(); len(d) != 0 {
		t.Fatalf("departed after the last try = %v, want the candidate dropped", d)
	}
	if got := r.latest(cand); got.Status != forge.CheckInProgress {
		t.Fatalf("run = %+v, want it still in progress: the forge refused every cancel", got)
	}
}

func TestDepartedTask_ConflictWithRepoPassSkips(t *testing.T) { // PIP-2
	t.Parallel()
	r := memRig(t)
	_, cand, _ := failedFirstCancel(t, r)
	rowVersion := func() store.Version {
		var v store.Version
		err := r.st.Tx(t.Context(), func(ctx context.Context, tx store.Txn) error {
			row, gerr := tx.Get(ctx, store.KindVerify, string(r.repo)+"/repo")
			v = row.Version
			return gerr
		})
		if err != nil {
			t.Fatal(err)
		}
		return v
	}
	var afterPass store.Version
	first := true
	r.flaky.mu.Lock()
	r.flaky.beforeUpdate = func() {
		if !first {
			return
		}
		first = false
		// A repository pass writes the row while the drain is cancelling.
		if err := r.repoPass(); err != nil {
			t.Error(err)
		}
		afterPass = rowVersion()
	}
	r.flaky.mu.Unlock()
	if err := r.v.SettleDeparted(t.Context()); err != nil {
		t.Fatalf("a conflict with the repository pass is not an error: %v", err)
	}
	if afterPass == 0 {
		t.Fatal("the repository pass did not run")
	}
	if got := rowVersion(); got != afterPass {
		t.Fatalf("row version = %d, want %d: the drain overwrote the repository pass's row", got, afterPass)
	}
	if diff := cmp.Diff(map[string]int{cand: 2}, r.departedOf()); diff != "" {
		t.Fatalf("departed (-want +got):\n%s", diff)
	}
}

func TestNewVerifier_NegativeDepartedEveryRejected(t *testing.T) { // PIP-2
	t.Parallel()
	r := memRig(t)
	_, err := verify.New(verify.Deps{
		Store: r.st, Forge: r.flaky, Rules: r.rules, Policy: r.pol, Install: r.inst, Plans: r.plans, Proposals: r.props, Reviews: r.reviews,
		Identities: r.fg, Denials: r.denials, Halt: r.halt, Repos: repoList(r.repo, nil), Clock: func() time.Time { return r.clock.Now() },
		Logger: slog.New(slog.DiscardHandler),
	}, verify.Config{
		Forge: forgeName, FactoryAppID: r.fg.FactoryAppID(), FactoryActorID: "wl-factory", TemplateVersion: buildVer,
		Authz: authz.Config{Forge: forgeName, InstallID: installID}, DepartedEvery: -time.Second,
	})
	if err == nil {
		t.Fatal("a negative DepartedEvery was accepted")
	}
	if task := r.v.DepartedTask(); task.Name != "verify-settle-departed" || task.Every <= 0 || task.Run == nil {
		t.Fatalf("task = %+v", task)
	}
}
