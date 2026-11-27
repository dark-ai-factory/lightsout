// Copyright 2026 The Lightsout Authors
// SPDX-License-Identifier: Apache-2.0

package verify_test

import (
	"errors"
	"slices"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/elliott-davis/lightsout/internal/forge"
	"github.com/elliott-davis/lightsout/internal/loop"
	"github.com/elliott-davis/lightsout/internal/verify"
)

// settleHalt halts the rig and ticks the revocation task every 2s until the grace period is over and a clean sweep has
// settled the pacing. It returns once the next call would be skipped.
func (r *rig) settleHalt(t *testing.T) {
	t.Helper()
	r.halt.set(true)
	for range 70 { // 140s, past the 2 minute grace
		if err := r.v.RevokeHalted(t.Context()); err != nil {
			t.Fatal(err)
		}
		r.clock.Advance(2 * time.Second)
	}
	if err := r.v.RevokeHalted(t.Context()); err != nil { // the clean sweep that settles
		t.Fatal(err)
	}
}

func TestRevokeHalted_SettledHaltStopsPolling_SEC6(t *testing.T) {
	memOnly(t, func(t *testing.T, r *rig) {
		t.Helper()
		pr, cand := ready(t, r)
		r.ticks(2, pr)
		r.settleHalt(t)
		if r.candidateState(pr, cand) != "revoked" {
			t.Fatalf("setup: state %s", r.candidateState(pr, cand))
		}
		base := r.flaky.forgeCalls()
		for range 15 { // 30s on top of the 20s already past the settling sweep, under revokeSettledEvery
			r.clock.Advance(2 * time.Second)
			if err := r.v.RevokeHalted(t.Context()); err != nil {
				t.Fatal(err)
			}
		}
		if n := r.flaky.forgeCalls() - base; n != 0 {
			t.Fatalf("a settled halt made %d forge calls", n)
		}
		r.clock.Advance(20 * time.Second) // past the minute since the settling sweep
		if err := r.v.RevokeHalted(t.Context()); err != nil {
			t.Fatal(err)
		}
		swept := r.flaky.forgeCalls() - base
		if swept == 0 {
			t.Fatal("no sweep after revokeSettledEvery")
		}
		for range 5 {
			r.clock.Advance(2 * time.Second)
			if err := r.v.RevokeHalted(t.Context()); err != nil {
				t.Fatal(err)
			}
		}
		if n := r.flaky.forgeCalls() - base; n != swept {
			t.Errorf("more than one sweep: %d calls, one sweep is %d", n, swept)
		}
	})
}

func TestRevokeHalted_GraceSupersedesLateSuccess_SEC6(t *testing.T) {
	memOnly(t, func(t *testing.T, r *rig) {
		t.Helper()
		pr, cand := ready(t, r)
		r.ticks(2, pr)
		r.halt.set(true)
		if err := r.v.RevokeHalted(t.Context()); err != nil {
			t.Fatal(err)
		}
		if r.candidateState(pr, cand) != "revoked" {
			t.Fatalf("setup: state %s", r.candidateState(pr, cand))
		}
		// A publish already in flight lands after the first sweep.
		if _, err := r.fg.CreateCheckRun(t.Context(), r.repo, forge.CheckRunInput{
			HeadSHA: cand, Name: verify.CheckName, Status: forge.CheckCompleted, Conclusion: forge.ConclusionSuccess,
		}); err != nil {
			t.Fatal(err)
		}
		r.clock.Advance(2 * time.Second)
		if err := r.v.RevokeHalted(t.Context()); err != nil {
			t.Fatal(err)
		}
		if got := r.latest(cand); got.Conclusion != forge.ConclusionFailure {
			t.Errorf("the late success stands inside the grace period: %+v", got)
		}
	})
}

func TestRevokeHalted_NewHaltRevisionSweepsImmediately_SEC6(t *testing.T) {
	memOnly(t, func(t *testing.T, r *rig) {
		t.Helper()
		r.settleHalt(t) // halted under revision A, settled, with nothing published
		pr, cand := ready(t, r)
		// The halt ends and the pass is published; the pacing is never told.
		r.halt.set(false)
		r.ticks(2, pr)
		if r.candidateState(pr, cand) != "published" {
			t.Fatalf("setup: state %s, %+v", r.candidateState(pr, cand), r.runs(cand))
		}
		// Revision B: back to halted with no not-halted revocation tick in between, while the pacing is still settled
		// under revision A (it was never told the halt ended).
		r.halt.set(true)
		r.clock.Advance(2 * time.Second)
		if err := r.v.RevokeHalted(t.Context()); err != nil {
			t.Fatal(err)
		}
		if got := r.latest(cand); got.Conclusion != forge.ConclusionFailure || r.candidateState(pr, cand) != "revoked" {
			t.Errorf("a new halt revision was not swept at once: %+v, state %s", got, r.candidateState(pr, cand))
		}
	})
}

func TestRevokeHalted_RateLimitAbortsAndWaits_SEC6(t *testing.T) {
	t.Parallel()
	r := newRig(t, memStore, func(o *rigOpts) { o.extraRepos = []string{"9999"} })
	r.halt.set(true)
	r.flaky.mu.Lock()
	r.flaky.groupsErr = &forge.RateLimitError{RetryAfter: 5 * time.Minute}
	r.flaky.mu.Unlock()
	err := r.v.RevokeHalted(t.Context())
	if !errors.Is(err, forge.ErrRateLimited) {
		t.Fatalf("err = %v, want a rate limit", err)
	}
	if n := r.flaky.groupCallsOf("9999"); n != 0 {
		t.Errorf("the second repository was called %d times after a rate limit", n)
	}
	base := r.flaky.forgeCalls()
	for range 100 { // 200s, short of 5m
		r.clock.Advance(2 * time.Second)
		if err = r.v.RevokeHalted(t.Context()); err != nil {
			t.Fatal(err)
		}
	}
	if n := r.flaky.forgeCalls() - base; n != 0 {
		t.Fatalf("%d forge calls before the retry-after passed", n)
	}
	r.clock.Advance(2 * time.Minute)
	_ = r.v.RevokeHalted(t.Context())
	if r.flaky.forgeCalls() == base {
		t.Error("no sweep after the retry-after passed")
	}
}

func TestRevokeHalted_ErrorBackoffCapped_SEC6(t *testing.T) {
	t.Parallel()
	r := newRig(t, memStore)
	r.halt.set(true)
	r.flaky.mu.Lock()
	r.flaky.groupsErr = forge.ErrIncomplete
	r.flaky.mu.Unlock()
	// Tick every 2s for 10 minutes: a fixed 2s retry would sweep 300 times.
	sweeps := 0
	last := r.flaky.groupCallsOf(r.repo)
	var gaps []time.Duration
	lastAt := r.clock.Now()
	for range 300 {
		_ = r.v.RevokeHalted(t.Context())
		if n := r.flaky.groupCallsOf(r.repo); n != last {
			sweeps++
			gaps = append(gaps, r.clock.Now().Sub(lastAt))
			lastAt, last = r.clock.Now(), n
		}
		r.clock.Advance(2 * time.Second)
	}
	if sweeps > 30 {
		t.Fatalf("%d sweeps in 10 minutes: the backoff never grew", sweeps)
	}
	var longest time.Duration
	for _, g := range gaps {
		longest = max(longest, g)
	}
	if longest < 30*time.Second || longest > time.Minute+2*time.Second {
		t.Errorf("longest gap %s, want it to reach but not pass revokeSettledEvery (1m)", longest)
	}
}

func TestRevokeHalted_ConcurrentCallsRace_SEC6(t *testing.T) {
	t.Parallel()
	r := newRig(t, memStore)
	pr, cand := ready(t, r)
	r.ticks(2, pr)
	r.halt.set(true)
	var wg sync.WaitGroup
	for range 2 {
		wg.Add(1)
		go func() {
			defer wg.Done()
			for range 20 {
				if err := r.v.RevokeHalted(t.Context()); err != nil {
					t.Error(err)
					return
				}
			}
		}()
	}
	wg.Wait()
	if r.latest(cand).Conclusion != forge.ConclusionFailure {
		t.Errorf("latest = %+v, want a halted failure", r.latest(cand))
	}
}

// ---- an unreadable queue on a dark row wakes the repository pass ----

func TestVerifyMember_UnreadableQueueOnDarkRowWakesRepoPass_SEC2(t *testing.T) {
	t.Parallel()
	r := newRig(t, memStore)
	pr, cand := ready(t, r)
	r.ticks(3, pr)
	if r.candidateState(pr, cand) != "published" {
		t.Fatalf("setup: state %s", r.candidateState(pr, cand))
	}
	if mode, _, _ := r.repoRowOf(); mode != string(verify.RulesDark) {
		t.Fatalf("setup: mode %s, want dark", mode)
	}
	head := r.headOf(pr)
	headRuns, candRuns, succ := len(r.runs(head)), len(r.runs(cand)), r.successes(cand)
	if err := r.fg.InjectIncomplete(t.Context(), "MergeGroups"); err != nil {
		t.Fatal(err)
	}
	before := r.wanted(loop.VerifySubject(forgeName, r.repo))
	r.clock.Advance(time.Second)
	if err := r.reread(pr); !errors.Is(err, forge.ErrIncomplete) {
		t.Fatalf("reread = %v, want ErrIncomplete", err)
	}
	if r.wanted(loop.VerifySubject(forgeName, r.repo)) <= before {
		t.Error("the repository pass was not woken")
	}
	if len(r.runs(head)) != headRuns || len(r.runs(cand)) != candRuns || r.successes(cand) != succ {
		t.Errorf("the failed re-read wrote: head %d->%d runs, candidate %d->%d runs", headRuns, len(r.runs(head)), candRuns, len(r.runs(cand)))
	}
	// The woken repository pass and the woken re-read, as the loop would run them.
	r.clock.Advance(time.Second)
	if err := r.repoPass(); err != nil {
		t.Fatal(err)
	}
	if mode, reasons, _ := r.repoRowOf(); mode != string(verify.RulesRefused) || !slices.Contains(reasons, verify.ReasonQueueUnreadable) {
		t.Fatalf("row = %s %v, want refused for an unreadable queue", mode, reasons)
	}
	r.clock.Advance(time.Second)
	if err := r.reread(pr); err != nil {
		t.Fatal(err)
	}
	if got := r.latest(cand); got.Conclusion != forge.ConclusionFailure || r.candidateState(pr, cand) != "revoked" {
		t.Errorf("the pass was not revoked: state %s, %+v", r.candidateState(pr, cand), got)
	}
}

func TestVerifyMember_UnreadableQueueWritesNoAdmission_SEC2(t *testing.T) {
	t.Parallel()
	r := newRig(t, memStore)
	pr := r.addPR(r.alice, map[string]string{"svc/b/new.go": "package b\n"}, false)
	head := r.headOf(pr)
	r.clock.Advance(time.Second)
	if err := r.repoPass(); err != nil { // the row is dark
		t.Fatal(err)
	}
	if err := r.fg.InjectIncomplete(t.Context(), "MergeGroups"); err != nil {
		t.Fatal(err)
	}
	r.clock.Advance(time.Second)
	if err := r.reread(pr); !errors.Is(err, forge.ErrIncomplete) {
		t.Fatalf("reread = %v, want ErrIncomplete", err)
	}
	for _, run := range r.runs(head) {
		if run.Conclusion == forge.ConclusionSuccess || strings.Contains(run.Output.Title, "Admitted") {
			t.Errorf("an incomplete queue wrote %+v on the head", run)
		}
	}
}
