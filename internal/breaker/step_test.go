// Copyright 2026 The Lightsout Authors
// SPDX-License-Identifier: Apache-2.0

package breaker

import (
	"errors"
	"fmt"
	"math"
	"slices"
	"strconv"
	"strings"
	"testing"
	"time"

	"github.com/google/go-cmp/cmp"

	"github.com/elliott-davis/lightsout/internal/contract"
	"github.com/elliott-davis/lightsout/internal/cost"
	"github.com/elliott-davis/lightsout/internal/forge"
	"github.com/elliott-davis/lightsout/internal/gate"
	"github.com/elliott-davis/lightsout/internal/runrecord"
	"github.com/elliott-davis/lightsout/internal/specplan"
)

// stepLimits keep N and K out of the way unless a test sets them.
var stepLimits = Limits{SameGateFailures: 100, NoProgressIterations: 100, SpendOverEstimateFactor: 3}

// fail is the nth failed execution of check: a new attempt and job of one run.
func fail(check string, n int) verdict {
	return failed(check, "run1", strconv.Itoa(n), "job"+strconv.Itoa(n))
}

type stepper struct {
	t   *testing.T
	st  state
	lim Limits
	seq uint64 // the generation of the last new head apply sent
	clk stamper
}

func newStepper(t *testing.T, lim Limits) *stepper {
	t.Helper()
	return &stepper{t: t, st: state{V: stateVersion}, lim: lim}
}

// apply sends d with the generation of its head: the same as the last one for the same head, the next otherwise.
func (s *stepper) apply(d gate.Decision) (bool, []contract.GateKey) {
	s.t.Helper()
	if d.HeadSHA != s.st.Head {
		s.seq++
	}
	return s.applyAt(s.seq, d)
}

// applyAt sends d with an explicit head generation.
func (s *stepper) applyAt(seq uint64, d gate.Decision) (bool, []contract.GateKey) {
	s.t.Helper()
	changed, flakes, err := applyGate(&s.st, s.clk.stamp(d), seq, s.lim, epoch)
	if err != nil {
		s.t.Fatalf("applyGate: %v", err)
	}
	s.seq = max(s.seq, seq)
	return changed, flakes
}

func (s *stepper) gate(check string) gateState {
	s.t.Helper()
	for i := range s.st.Gates {
		if s.st.Gates[i].Key == idOf(gkey(check)) {
			return s.st.Gates[i]
		}
	}
	s.t.Fatalf("no state for gate %s", check)
	return gateState{}
}

func (s *stepper) streak(check string) int { s.t.Helper(); g := s.gate(check); return g.streak() }

func (s *stepper) reasons() []string {
	if s.st.Trip == nil {
		return nil
	}
	return s.st.Trip.Reasons
}

func TestApplyGate_SameGateFailuresTripAtConfiguredN(t *testing.T) { // COST-4
	t.Parallel()
	for _, n := range []int{1, 2, 4} {
		t.Run("N="+strconv.Itoa(n), func(t *testing.T) {
			t.Parallel()
			lim := stepLimits
			lim.SameGateFailures = n
			s := newStepper(t, lim)
			for i := 1; i < n; i++ {
				s.apply(decide(headA, fail("ci", i)))
				if s.st.Trip != nil {
					t.Fatalf("tripped after %d failures, want %d", i, n)
				}
			}
			s.apply(decide(headA, fail("ci", n)))
			want := &tripState{Reasons: []string{"same-gate-failures"}, At: epoch, Head: headA, Gate: ptr(idOf(gkey("ci"))), Count: n, Limit: n}
			if diff := cmp.Diff(want, s.st.Trip); diff != "" {
				t.Errorf("trip (-want +got):\n%s", diff)
			}
		})
	}
}

func ptr[T any](v T) *T { return &v }

func TestApplyGate_SameGateStreakResetsOnPass(t *testing.T) { // COST-4
	t.Parallel()
	lim := stepLimits
	lim.SameGateFailures = 3
	s := newStepper(t, lim)
	s.apply(decide(headA, fail("ci", 1)))
	s.apply(decide(headA, fail("ci", 2)))
	s.apply(decide(headB, passing("ci")))
	if got := s.streak("ci"); got != 0 {
		t.Fatalf("streak after a pass = %d, want 0", got)
	}
	s.apply(decide(headC, fail("ci", 3)))
	s.apply(decide(headC, fail("ci", 4)))
	if s.st.Trip != nil {
		t.Fatal("tripped on a streak that a pass broke")
	}
	s.apply(decide(headC, fail("ci", 5)))
	if s.st.Trip == nil {
		t.Fatal("did not trip on the third failure after the pass")
	}
}

func TestApplyGate_DifferentGatesDoNotShareStreak(t *testing.T) { // COST-4
	t.Parallel()
	lim := stepLimits
	lim.SameGateFailures = 3
	s := newStepper(t, lim)
	for i := 1; i <= 2; i++ {
		s.apply(decide(headA, fail("unit", i), fail("lint", i)))
	}
	s.apply(decide(headA, fail("unit", 3)))
	if got := s.reasons(); len(got) != 1 {
		t.Fatalf("reasons = %v, want one same-gate trip", got)
	}
	if k := s.st.Trip.Gate; k == nil || *k != idOf(gkey("unit")) {
		t.Errorf("tripped gate = %v, want unit", k)
	}
	if got := s.streak("lint"); got != 2 {
		t.Errorf("lint streak = %d, want 2", got)
	}
}

func TestApplyGate_ReplayedExecutionCountsOnce(t *testing.T) { // COST-4
	t.Parallel()
	s := newStepper(t, stepLimits)
	d := decide(headA, failed("ci", "run1", "1", "job1"))
	if changed, _ := s.apply(d); !changed {
		t.Fatal("the first observation changed nothing")
	}
	if changed, _ := s.apply(d); changed {
		t.Error("a replay changed the state")
	}
	if got := s.streak("ci"); got != 1 {
		t.Errorf("streak = %d, want 1", got)
	}
}

func TestApplyGate_SameHeadRerunFailureCounts(t *testing.T) { // COST-4
	t.Parallel()
	s := newStepper(t, stepLimits)
	s.apply(decide(headA, failed("ci", "run1", "1", "job1")))
	s.apply(decide(headA, failed("ci", "run1", "2", "job2")))
	if got := s.streak("ci"); got != 2 {
		t.Errorf("streak after a rerun on the same head = %d, want 2", got)
	}
}

func TestApplyGate_FailureWithoutExecutionIDNotCounted(t *testing.T) { // COST-4
	t.Parallel()
	for name, v := range map[string]verdict{
		"no run":     failed("ci", "", "1", "job1"),
		"no attempt": failed("ci", "run1", "", "job1"),
		"no job":     failed("ci", "run1", "1", ""),
		"too long":   failed("ci", string(make([]byte, 129)), "1", "job1"),
		"not ASCII":  failed("ci", "run\n1", "1", "job1"),
	} {
		t.Run(name, func(t *testing.T) {
			t.Parallel()
			s := newStepper(t, stepLimits)
			s.apply(decide(headA, v))
			if len(s.st.Gates) != 0 {
				t.Errorf("gates = %+v, want none", s.st.Gates)
			}
		})
	}
}

func TestExecKey_NoConcatenationCollisions(t *testing.T) { // COST-4
	t.Parallel()
	a, _ := execKey(gate.ObligationResult{RunID: "ab", RunAttempt: "c", JobID: "d"})
	b, _ := execKey(gate.ObligationResult{RunID: "a", RunAttempt: "bc", JobID: "d"})
	if a == b || a == "" {
		t.Errorf("keys %q and %q collide", a, b)
	}
}

func TestApplyGate_NonFailedResultsNeitherCountNorReset(t *testing.T) { // COST-4
	t.Parallel()
	for name, v := range map[string]verdict{
		"missing":    other(gate.ReasonMissing),
		"not-run":    other(gate.ReasonNotRun),
		"unpinned":   other(gate.ReasonUnpinned),
		"incomplete": other(gate.ReasonIncomplete),
		"pending":    pending("ci"),
	} {
		t.Run(name, func(t *testing.T) {
			t.Parallel()
			s := newStepper(t, stepLimits)
			s.apply(decide(headA, fail("ci", 1)))
			s.apply(decide(headA, v))
			s.apply(decide(headB, v))
			if got := s.streak("ci"); got != 1 {
				t.Errorf("streak = %d, want 1 (neither counted nor reset)", got)
			}
		})
	}
}

func TestApplyGate_AdvisoryGateIgnored(t *testing.T) { // COST-4
	t.Parallel()
	s := newStepper(t, stepLimits)
	s.apply(decide(headA, advisory(fail("lint", 1)), advisory(passing("fmt")), passing("ci")))
	if len(s.st.Gates) != 1 || s.st.Gates[0].Key != idOf(gkey("ci")) {
		t.Errorf("gates = %+v, want only ci", s.st.Gates)
	}
}

func TestApplyGate_RepinnedRevisionKeepsStreak(t *testing.T) { // COST-4
	t.Parallel()
	s := newStepper(t, stepLimits)
	v1 := fail("ci", 1)
	v2 := fail("ci", 2)
	v2.revision = "rev-2"
	s.apply(decide(headA, v1))
	s.apply(decide(headB, v2))
	if got := s.streak("ci"); got != 2 {
		t.Errorf("streak across a re-pin = %d, want 2", got)
	}
	if len(s.st.Gates) != 1 {
		t.Errorf("gates = %d, want 1", len(s.st.Gates))
	}
}

func TestApplyGate_FlakeOnSameHead(t *testing.T) { // COST-4
	t.Parallel()
	t.Run("fail then pass", func(t *testing.T) {
		t.Parallel()
		s := newStepper(t, stepLimits)
		s.apply(decide(headA, fail("ci", 1)))
		_, flakes := s.apply(decide(headA, passing("ci")))
		if diff := cmp.Diff([]contract.GateKey{gkey("ci")}, flakes); diff != "" {
			t.Errorf("flakes (-want +got):\n%s", diff)
		}
		if _, again := s.apply(decide(headA, passing("ci"))); len(again) != 0 {
			t.Errorf("a second pass on the head reported flakes %v", again)
		}
		if g := s.gate("ci"); g.Flakes != 1 || g.streak() != 0 {
			t.Errorf("gate = %+v, want 1 flake and no streak", g)
		}
	})
	t.Run("pass then fail still counts", func(t *testing.T) {
		t.Parallel()
		s := newStepper(t, stepLimits)
		s.apply(decide(headA, passing("ci")))
		_, flakes := s.apply(decide(headA, fail("ci", 1)))
		if len(flakes) != 1 {
			t.Fatalf("flakes = %v, want one", flakes)
		}
		_, again := s.apply(decide(headA, fail("ci", 2)))
		if len(again) != 0 {
			t.Errorf("the head was counted as a flake twice")
		}
		if g := s.gate("ci"); g.Flakes != 1 || g.streak() != 2 {
			t.Errorf("gate = %+v, want 1 flake and a streak of 2", g)
		}
	})
	t.Run("another head is another flake", func(t *testing.T) {
		t.Parallel()
		s := newStepper(t, stepLimits)
		s.apply(decide(headA, fail("ci", 1)))
		s.apply(decide(headA, passing("ci")))
		s.apply(decide(headB, fail("ci", 2)))
		s.apply(decide(headB, passing("ci")))
		if g := s.gate("ci"); g.Flakes != 2 {
			t.Errorf("flakes = %d, want 2", g.Flakes)
		}
	})
}

func TestApplyGate_NoProgressTripsAtConfiguredIterations(t *testing.T) { // COST-7
	t.Parallel()
	lim := stepLimits
	lim.NoProgressIterations = 3
	s := newStepper(t, lim)
	for i, h := range []string{headA, headB} {
		s.apply(decide(h, fail("ci", i)))
		if s.st.Trip != nil {
			t.Fatalf("tripped after %d settled heads, want 3", i+1)
		}
	}
	s.apply(decide(headC, fail("ci", 3)))
	want := &tripState{Reasons: []string{"no-progress"}, At: epoch, Head: headC, Count: 3, Limit: 3}
	if diff := cmp.Diff(want, s.st.Trip); diff != "" {
		t.Errorf("trip (-want +got):\n%s", diff)
	}
}

func TestApplyGate_SupersededUnsettledHeadCounted(t *testing.T) { // COST-7
	t.Parallel()
	lim := stepLimits
	lim.NoProgressIterations = 5
	s := newStepper(t, lim)
	s.apply(decide(headA, fail("unit", 1), pending("lint"))) // aggregate blocked, but a gate is pending
	if s.st.NoProgress != 0 || s.st.HeadSettled {
		t.Fatalf("an unsettled head counted before it was superseded: %+v", s.st)
	}
	s.apply(decide(headB, pending("unit"), pending("lint")))
	if s.st.NoProgress != 1 {
		t.Errorf("NoProgress = %d after a superseded unsettled head, want 1", s.st.NoProgress)
	}
	for _, h := range []string{headC, headD, headE} {
		s.apply(decide(h, pending("unit")))
	}
	if s.st.Trip != nil || s.st.NoProgress != 4 {
		t.Fatalf("NoProgress = %d, trip = %+v, want 4 and none: the fifth head is not superseded yet", s.st.NoProgress, s.st.Trip)
	}
	s.apply(decide(headA, pending("unit"))) // supersedes the fifth head
	if got := s.reasons(); len(got) != 1 || got[0] != "no-progress" || s.st.NoProgress != 5 {
		t.Errorf("reasons = %v NoProgress = %d, want a no-progress trip at 5", got, s.st.NoProgress)
	}
}

func TestApplyGate_SupersededHeadWithProgressAddsNothing(t *testing.T) { // COST-7
	t.Parallel()
	s := newStepper(t, stepLimits)
	s.apply(decide(headA, passing("ci"), pending("unit"))) // the first pass of ci is progress, though unit is pending
	s.apply(decide(headB, pending("unit")))
	if s.st.NoProgress != 0 {
		t.Errorf("NoProgress = %d, want 0 for a superseded head that made progress", s.st.NoProgress)
	}
}

func TestApplyGate_HeadCountedWhenItSettles(t *testing.T) { // COST-7
	t.Parallel()
	s := newStepper(t, stepLimits)
	s.apply(decide(headA, fail("unit", 1), pending("lint")))
	s.apply(decide(headA, fail("unit", 1), fail("lint", 2)))
	if s.st.NoProgress != 1 {
		t.Fatalf("NoProgress = %d, want 1 once the head settled", s.st.NoProgress)
	}
	s.apply(decide(headA, fail("unit", 3), fail("lint", 4)))
	if s.st.NoProgress != 1 {
		t.Errorf("NoProgress = %d, a head counts once", s.st.NoProgress)
	}
}

func TestApplyGate_NewlyPassingGateResetsNoProgress(t *testing.T) { // COST-7
	t.Parallel()
	s := newStepper(t, stepLimits)
	s.apply(decide(headA, fail("unit", 1), fail("lint", 2)))
	s.apply(decide(headB, fail("unit", 3), fail("lint", 4)))
	if s.st.NoProgress != 2 {
		t.Fatalf("NoProgress = %d, want 2", s.st.NoProgress)
	}
	s.apply(decide(headC, fail("unit", 5), passing("lint")))
	if s.st.NoProgress != 0 {
		t.Errorf("NoProgress = %d after a newly passing gate, want 0", s.st.NoProgress)
	}
	s.apply(decide(headD, fail("unit", 6), passing("lint")))
	if s.st.NoProgress != 1 {
		t.Errorf("NoProgress = %d, want 1 for a head with no newly passing gate", s.st.NoProgress)
	}
}

func TestApplyGate_NewPassAfterSettleResets(t *testing.T) { // COST-7
	t.Parallel()
	s := newStepper(t, stepLimits)
	s.apply(decide(headA, fail("unit", 1), pending("lint")))
	s.apply(decide(headA, fail("unit", 1), fail("lint", 2)))
	s.apply(decide(headA, fail("unit", 1), passing("lint")))
	if s.st.NoProgress != 0 {
		t.Errorf("NoProgress = %d, want 0 once a gate passed on the head", s.st.NoProgress)
	}
}

func TestApplyGate_RegainedPassIsNotNewlyPassing(t *testing.T) { // COST-7
	t.Parallel()
	s := newStepper(t, stepLimits)
	s.apply(decide(headA, passing("ci")))
	s.apply(decide(headB, fail("ci", 1)))
	s.apply(decide(headC, passing("ci"), fail("unit", 2))) // the aggregate is blocked, so the head counts
	if s.st.HeadProgress {
		t.Error("regaining a pass counted as progress")
	}
	if s.st.NoProgress != 2 {
		t.Errorf("NoProgress = %d, want 2 (heads B and C)", s.st.NoProgress)
	}
}

func TestApplyGate_UnknownAggregateIgnored(t *testing.T) { // COST-4
	t.Parallel()
	s := newStepper(t, stepLimits)
	d := decide(headA, fail("ci", 1))
	d.Disposition = "weird"
	if changed, _ := s.apply(d); changed {
		t.Error("a decision with an unknown aggregate changed the state")
	}
}

func TestApplyGate_TrippedIsTerminal(t *testing.T) { // COST-4
	t.Parallel()
	lim := stepLimits
	lim.SameGateFailures = 1
	s := newStepper(t, lim)
	s.apply(decide(headA, fail("ci", 1)))
	if s.st.Trip == nil {
		t.Fatal("did not trip")
	}
	before := s.st.clone()
	if changed, _ := s.apply(decide(headB, passing("ci"))); changed {
		t.Error("a tripped state changed")
	}
	if diff := cmp.Diff(before, s.st, cmp.AllowUnexported(state{})); diff != "" {
		t.Errorf("state moved (-before +after):\n%s", diff)
	}
	s.st.tripNew = false // a later call decodes the state afresh
	if applySpend(&s.st, "r", specplan.Estimate{}, runrecord.Usage{Tokens: 1}, 3, epoch) {
		t.Error("a spend check changed a state that tripped in an earlier call")
	}
}

func TestApplyGate_GateCapacityTripsAndKeepsFolding(t *testing.T) { // COST-4, SEC-11
	t.Parallel()
	s := newStepper(t, stepLimits)
	var vs []verdict
	for i := range maxGates {
		vs = append(vs, passing("gate"+strconv.Itoa(i)))
	}
	s.apply(decide(headA, vs...))
	changed, _, err := applyGate(&s.st, decide(headB, fail("gate0", 1), passing("gate-too-many")), 2, s.lim, epoch)
	if err != nil || !changed {
		t.Fatalf("applyGate = %v, %v, want a change and no error: a full gate list must not stop the fold", changed, err)
	}
	if got := s.reasons(); len(got) != 1 || got[0] != "state-capacity" {
		t.Errorf("reasons = %v, want state-capacity", got)
	}
	if got := s.streak("gate0"); got != 1 {
		t.Errorf("gate0 streak = %d, want the failure of the same call folded", got)
	}
	if n := len(s.st.Gates); n != maxGates {
		t.Errorf("gates = %d, want %d", n, maxGates)
	}
	if tr := s.st.Trip; tr.Count != maxGates || tr.Limit != maxGates {
		t.Errorf("trip count/limit = %d/%d, want the gate bound", tr.Count, tr.Limit)
	}
}

func TestApplyGate_UnrepresentableGateKeyIsInvalid(t *testing.T) { // COST-4
	t.Parallel()
	s := newStepper(t, stepLimits)
	d := decide(headA, passing("ci"))
	d.Obligations[0].Gate.CheckID = "café"
	_, _, err := applyGate(&s.st, d, 1, s.lim, epoch)
	if !errors.Is(err, ErrInvalid) {
		t.Fatalf("err = %v, want ErrInvalid", err)
	}
}

func TestApplyGate_BothReasonsInPrecedenceOrder(t *testing.T) { // COST-4, COST-7
	t.Parallel()
	lim := Limits{SameGateFailures: 2, NoProgressIterations: 2, SpendOverEstimateFactor: 3}
	s := newStepper(t, lim)
	s.apply(decide(headA, fail("ci", 1)))
	s.apply(decide(headB, fail("ci", 2)))
	want := []string{"same-gate-failures", "no-progress"}
	if diff := cmp.Diff(want, s.reasons()); diff != "" {
		t.Errorf("reasons (-want +got):\n%s", diff)
	}
}

// ---- COST-7 spend ----

func TestApplySpend_PastFactorTrips(t *testing.T) { // COST-7
	t.Parallel()
	est := specplan.Estimate{Tokens: 1000, GPUSeconds: 100, CIMinutes: 10}
	tests := []struct {
		name  string
		usage runrecord.Usage
		want  []string
	}{
		{"at the boundary", runrecord.Usage{Tokens: 3000, GPUSeconds: 300, CISeconds: 1800}, nil},
		{"tokens", runrecord.Usage{Tokens: 3001}, []string{"tokens"}},
		{"gpu", runrecord.Usage{GPUSeconds: 301}, []string{"gpu_seconds"}},
		{"ci", runrecord.Usage{CISeconds: 1801}, []string{"ci_minutes"}},
		{"all", runrecord.Usage{Tokens: 9999, GPUSeconds: 9999, CISeconds: 99999}, []string{"tokens", "gpu_seconds", "ci_minutes"}},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			t.Parallel()
			st := state{V: stateVersion, Head: headA}
			changed := applySpend(&st, "plan-rev-1", est, tt.usage, 3, epoch)
			if changed != (tt.want != nil) {
				t.Fatalf("changed = %v, want %v", changed, tt.want != nil)
			}
			if tt.want == nil {
				return
			}
			want := &tripState{Reasons: []string{"spend-over-estimate"}, At: epoch, Head: headA, Over: tt.want, PlanRevision: "plan-rev-1", Factor: 3}
			if diff := cmp.Diff(want, st.Trip); diff != "" {
				t.Errorf("trip (-want +got):\n%s", diff)
			}
		})
	}
}

func TestApplySpend_ZeroEstimateTripsOnAnyUse(t *testing.T) { // COST-7
	t.Parallel()
	est := specplan.Estimate{}
	st := state{V: stateVersion}
	if applySpend(&st, "r", est, runrecord.Usage{}, 5, epoch) {
		t.Error("no use tripped a zero estimate")
	}
	if !applySpend(&st, "r", est, runrecord.Usage{CISeconds: 1}, 5, epoch) {
		t.Error("any use did not trip a zero estimate")
	}
	if diff := cmp.Diff([]string{string(cost.DimCIMinutes)}, st.Trip.Over); diff != "" {
		t.Errorf("over (-want +got):\n%s", diff)
	}
}

func TestApplySpend_MergesWithGateTripOfTheSameCall(t *testing.T) { // COST-4, COST-7
	t.Parallel()
	lim := stepLimits
	lim.SameGateFailures = 1
	s := newStepper(t, lim)
	s.apply(decide(headA, fail("ci", 1)))
	if !applySpend(&s.st, "r", specplan.Estimate{Tokens: 1}, runrecord.Usage{Tokens: 100}, 3, epoch) {
		t.Fatal("the spend trip did not merge")
	}
	want := []string{"same-gate-failures", "spend-over-estimate"}
	if diff := cmp.Diff(want, s.reasons()); diff != "" {
		t.Errorf("reasons (-want +got):\n%s", diff)
	}
	if s.st.Trip.Count != 1 || s.st.Trip.Gate == nil {
		t.Errorf("the primary reason's detail was lost: %+v", s.st.Trip)
	}
}

func TestOverFactor_NoOverflow(t *testing.T) { // COST-7
	t.Parallel()
	const m = math.MaxInt64
	tests := []struct {
		name                string
		actual, est, factor int64
		want                bool
	}{
		{"plain over", 31, 10, 3, true},
		{"plain at", 30, 10, 3, false},
		{"zero est, use", 1, 0, 5, true},
		{"zero est, none", 0, 0, 5, false},
		{"product overflows", m, m/2 + 1, 2, false},
		{"largest product fits", m, m / 2, 2, true},
		{"huge est huge actual", m, m, 5, false},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			t.Parallel()
			if got := overFactor(tt.actual, tt.est, tt.factor); got != tt.want {
				t.Errorf("overFactor(%d, %d, %d) = %v, want %v", tt.actual, tt.est, tt.factor, got, tt.want)
			}
		})
	}
	t.Run("ci", func(t *testing.T) {
		t.Parallel()
		for _, c := range []struct {
			name                string
			seconds, minutes, f int64
			want                bool
		}{
			{"over", 1801, 10, 3, true},
			{"at", 1800, 10, 3, false},
			{"minutes*60 overflows", m, m/60 + 1, 3, false},
			{"minutes*60*factor overflows", m, m / 60, 3, false},
			{"zero estimate", 1, 0, 3, true},
		} {
			if got := ciOverFactor(c.seconds, c.minutes, c.f); got != c.want {
				t.Errorf("%s: ciOverFactor(%d, %d, %d) = %v, want %v", c.name, c.seconds, c.minutes, c.f, got, c.want)
			}
		}
	})
}

// ---- head order (HeadSeq) ----

// stepAt is the nth second of the hour before the test clock (epoch): execution times later than it are clamped.
func stepAt(n int) time.Time { return epoch.Add(-time.Hour + time.Duration(n)*time.Second) }

func withN(n int) Limits {
	lim := stepLimits
	lim.SameGateFailures = n
	return lim
}

func TestApplyGate_ForcePushBackToSeenHeadIsANewHead(t *testing.T) { // COST-4
	t.Parallel()
	s := newStepper(t, withN(2))
	s.applyAt(1, decide(headA, other(gate.ReasonMissing)))
	s.applyAt(2, decide(headB, other(gate.ReasonMissing)))
	s.applyAt(3, decide(headA, other(gate.ReasonMissing)))
	if s.st.Head != headA || s.st.HeadSeq != 3 || s.st.Iterations != 3 {
		t.Fatalf("state = head %s seq %d iterations %d, want A at 3 with 3 iterations", s.st.Head, s.st.HeadSeq, s.st.Iterations)
	}
	s.applyAt(3, decide(headA, fail("ci", 1)))
	s.applyAt(3, decide(headA, fail("ci", 2)))
	if got := s.reasons(); len(got) == 0 || got[0] != "same-gate-failures" {
		t.Errorf("reasons = %v, want a same-gate trip on the re-pushed head", got)
	}
}

func TestApplyGate_LateDecisionOfAnOlderHeadDoesNotMoveTheHead(t *testing.T) { // COST-4
	t.Parallel()
	s := newStepper(t, withN(2))
	s.applyAt(2, decide(headB, other(gate.ReasonMissing)))
	s.applyAt(1, decide(headA, passing("ci"))) // a late pass of the older head
	if s.st.Head != headB || s.st.HeadSeq != 2 || s.st.Iterations != 1 {
		t.Fatalf("a stale decision moved the head: %+v", s.st)
	}
	s.applyAt(2, decide(headB, fail("ci", 1)))
	s.applyAt(2, decide(headB, fail("ci", 2)))
	if s.st.Trip == nil || s.st.Head != headB {
		t.Errorf("trip = %+v head %s, want a trip with B still the head", s.st.Trip, s.st.Head)
	}
}

func TestApplyGate_StaleDecisionDoesNotSettleOrCount(t *testing.T) { // COST-4, COST-7
	t.Parallel()
	s := newStepper(t, stepLimits)
	s.applyAt(2, decide(headB, pending("ci")))
	changed, _ := s.applyAt(1, decide(headA, fail("ci", 1)))
	if !changed || s.streak("ci") != 1 {
		t.Errorf("a stale execution was not folded: streak = %d", s.streak("ci"))
	}
	if s.st.HeadSettled || s.st.NoProgress != 0 || s.st.Iterations != 1 {
		t.Errorf("a stale decision settled or counted: %+v", s.st)
	}
}

func TestApplyGate_SameSeqOtherCommitIsInvalid(t *testing.T) { // COST-4
	t.Parallel()
	s := newStepper(t, stepLimits)
	s.applyAt(1, decide(headA, fail("ci", 1)))
	before := s.st.clone()
	_, _, err := applyGate(&s.st, decide(headB, fail("ci", 2)), 1, s.lim, epoch)
	if !errors.Is(err, ErrInvalid) {
		t.Fatalf("err = %v, want ErrInvalid", err)
	}
	if diff := cmp.Diff(before, s.st, cmp.AllowUnexported(state{})); diff != "" {
		t.Errorf("state moved on error (-before +after):\n%s", diff)
	}
}

func TestApplyGate_SameSeqSameCommitIsTheSameHead(t *testing.T) { // COST-4
	t.Parallel()
	s := newStepper(t, stepLimits)
	s.applyAt(1, decide(headA, fail("ci", 1)))
	s.applyAt(1, decide(headA, fail("ci", 2)))
	if s.st.Iterations != 1 || s.streak("ci") != 2 {
		t.Errorf("iterations = %d streak = %d, want 1 and 2", s.st.Iterations, s.streak("ci"))
	}
}

func TestApplyGate_MoreThan64HeadsStillTrips(t *testing.T) { // COST-4
	t.Parallel()
	s := newStepper(t, withN(3))
	var h string
	for i := range 70 {
		h = fmt.Sprintf("%040x", i+1)
		s.apply(decide(h, other(gate.ReasonMissing)))
	}
	for i := 1; i <= 3; i++ {
		s.apply(decide(h, fail("ci", i)))
	}
	if s.st.Trip == nil {
		t.Fatal("failures on the current head did not trip after more than 64 heads")
	}
}

// ---- execution order and replays ----

func sameGateAt(t *testing.T, n int, vs ...verdict) *stepper {
	t.Helper()
	s := newStepper(t, withN(n))
	for i := range vs {
		s.apply(decide(headA, vs[i]))
	}
	return s
}

func TestApplyGate_ReplayedPassDoesNotResetTheStreak(t *testing.T) { // COST-4
	t.Parallel()
	p1 := passedAt("run0", "1", "job0", stepAt(1))
	s := sameGateAt(t, 3, p1,
		failedAt("1", "j1", stepAt(2)), failedAt("2", "j2", stepAt(3)),
		p1, // a redelivery
	)
	if got := s.streak("ci"); got != 2 {
		t.Fatalf("streak after a replayed pass = %d, want 2", got)
	}
	s.apply(decide(headA, failedAt("3", "j3", stepAt(4))))
	if s.st.Trip == nil {
		t.Error("a replayed pass hid a third failure")
	}
}

func TestApplyGate_LatePassBeforeAFailureDoesNotClearIt(t *testing.T) { // COST-4
	t.Parallel()
	s := sameGateAt(t, 2,
		failedAt("1", "j1", stepAt(2)),
		passedAt("run0", "1", "job0", stepAt(1)), // delivered late, completed first
		failedAt("2", "j2", stepAt(3)),
	)
	if s.st.Trip == nil {
		t.Errorf("streak = %d, want the late older pass to leave both failures counted", s.streak("ci"))
	}
}

func TestApplyGate_PassAndFailureAtTheSameTimeFailureWins(t *testing.T) { // COST-4
	t.Parallel()
	f := failedAt("1", "j1", stepAt(5))
	p := passedAt("run0", "1", "job0", stepAt(5))
	for name, order := range map[string][]verdict{"pass first": {p, f}, "failure first": {f, p}} {
		t.Run(name, func(t *testing.T) {
			t.Parallel()
			s := sameGateAt(t, 5, order...)
			if got := s.streak("ci"); got != 1 {
				t.Errorf("streak = %d, want 1 in either order", got)
			}
		})
	}
}

func TestApplyGate_UndatedFailureIsNotClearedByAnOlderPass(t *testing.T) { // COST-4
	t.Parallel()
	s := sameGateAt(t, 5,
		passedAt("run0", "1", "job0", stepAt(5)),
		failed("ci", "run1", "1", "j1"), // no completion time
		passedAt("run0", "2", "job9", stepAt(3)),
	)
	if got := s.streak("ci"); got != 1 {
		t.Fatalf("streak = %d after an older pass, want the undated failure kept", got)
	}
	s.apply(decide(headA, passedAt("run0", "3", "job9", stepAt(6))))
	if got := s.streak("ci"); got != 0 {
		t.Errorf("streak = %d after a strictly later pass, want 0", got)
	}
}

func TestApplyGate_FailureOlderThanThePassIsIgnoredButStillAFlake(t *testing.T) { // COST-4
	t.Parallel()
	s := sameGateAt(t, 5, passedAt("run0", "1", "job0", stepAt(5)))
	_, flakes := s.apply(decide(headA, failedAt("1", "j1", stepAt(2))))
	if got := s.streak("ci"); got != 0 {
		t.Errorf("streak = %d, want a failure that completed before the pass ignored", got)
	}
	if len(flakes) != 1 {
		t.Errorf("flakes = %v, want the late same-head failure to still count as a flake", flakes)
	}
}

func TestApplyGate_FailuresSurviveAHeadChange(t *testing.T) { // COST-4
	t.Parallel()
	s := newStepper(t, withN(3))
	s.apply(decide(headA, fail("ci", 1)))
	s.apply(decide(headB, fail("ci", 2)))
	s.apply(decide(headC, fail("ci", 3)))
	if s.st.Trip == nil {
		t.Error("failures on three heads did not trip")
	}
}

func TestApplyGate_ManyDistinctFailuresAreNotReplays(t *testing.T) { // COST-4
	t.Parallel()
	s := newStepper(t, withN(18))
	for i := 1; i <= 17; i++ {
		s.apply(decide(headA, fail("ci", i)))
	}
	s.apply(decide(headA, fail("ci", 1))) // a replay of the first
	if s.st.Trip != nil {
		t.Fatal("a replay of an old failure counted as an 18th")
	}
	if got := s.streak("ci"); got != 17 {
		t.Errorf("streak = %d, want 17", got)
	}
	s.apply(decide(headA, fail("ci", 18)))
	if s.st.Trip == nil {
		t.Error("the 18th distinct failure did not trip")
	}
}

func TestApplyGate_CapacityTripsAndRoundTrips(t *testing.T) { // COST-4
	t.Parallel()
	s := newStepper(t, withN(1000))
	gates := []string{"g1", "g2", "g3", "g4"}
	for i := 1; s.st.Trip == nil && i <= maxTotalFails; i++ {
		var vs []verdict
		for _, g := range gates {
			vs = append(vs, fail(g, i))
		}
		s.apply(decide(headA, vs...))
	}
	tr := s.st.Trip
	if tr == nil || tr.Reasons[0] != string(ReasonCapacity) || tr.Limit != maxTotalFails {
		t.Fatalf("trip = %+v, want a state-capacity trip", tr)
	}
	if n := s.st.totalFails(); n != maxTotalFails {
		t.Errorf("stored failures = %d, want exactly the cap (nothing evicted, nothing over)", n)
	}
	tr.Feature, tr.Number, tr.Node = testFeature, testNumber, testNode // set by Observe, which owns the change
	raw, err := encode(&s.st)
	if err != nil {
		t.Fatalf("encode: %v", err)
	}
	out, err := decode(raw)
	if err != nil {
		t.Fatalf("decode: %v", err)
	}
	if out.Trip == nil || out.Trip.Reasons[0] != "state-capacity" {
		t.Errorf("round-tripped trip = %+v", out.Trip)
	}
}

// ---- COST-7 ----

func TestApplyGate_GreenHeadsDoNotCountAsNoProgress(t *testing.T) { // COST-7
	t.Parallel()
	lim := stepLimits
	lim.NoProgressIterations = 5
	s := newStepper(t, lim)
	for i := range 6 {
		s.apply(decide(fmt.Sprintf("%040x", i+1), passing("ci"), passing("unit")))
	}
	if s.st.Trip != nil || s.st.NoProgress != 0 {
		t.Fatalf("six green heads: NoProgress = %d, trip = %+v", s.st.NoProgress, s.st.Trip)
	}
	if s.st.Iterations != 6 {
		t.Errorf("iterations = %d, want 6", s.st.Iterations)
	}
}

func TestApplyGate_PendingAggregateStillFoldsItsPass(t *testing.T) { // COST-4
	t.Parallel()
	s := newStepper(t, withN(2))
	s.apply(decide(headA, fail("a", 1), pending("b")))
	d := decide(headA, passing("a"), pending("b"))
	if d.Disposition != gate.Pending {
		t.Fatalf("disposition = %s, want a pending aggregate", d.Disposition)
	}
	s.apply(d)
	s.apply(decide(headA, fail("a", 3), pending("b")))
	if s.st.Trip != nil {
		t.Errorf("tripped though a pass sat between the failures (streak %d)", s.streak("a"))
	}
	if s.st.HeadSettled {
		t.Error("a pending aggregate settled its head")
	}
}

func TestApplyGate_UnattributedRunDoesNotSettle(t *testing.T) { // COST-7
	t.Parallel()
	lim := stepLimits
	lim.NoProgressIterations = 2
	s := newStepper(t, lim)
	for range 3 {
		d := decide(headA, fail("ci", 1))
		d.Reasons = []gate.Reason{gate.ReasonUnattributedRun}
		s.apply(d)
	}
	if s.st.Trip != nil || s.st.NoProgress != 0 || s.st.HeadSettled {
		t.Errorf("an unattributed running record settled the head: %+v", s.st)
	}
}

// ---- gates built through gate.Evaluate ----

const evProducer = "15368" // the forge's app ID, as in JobExecution.ProducerAppID

var evPin = strings.Repeat("1", 40)

func evObligation(check string) contract.Obligation {
	ref := contract.GateRef{
		ProducerID: "github-app:" + evProducer, WorkflowID: "4242/.github/workflows/verify.yml", WorkflowRevision: evPin, CheckID: check,
	}
	return contract.Obligation{Gate: contract.Gate{Name: check, GateRef: ref, Mandatory: true}, Owner: contract.OwnerContract, Sources: []string{"contract.json"}}
}

func evKey(check string) contract.GateKey { return evObligation(check).Gate.Key() }

// evExec is a completed execution of check on head, by run1 attempt 1 unless mod says otherwise.
func evExec(check, head string, mod ...func(*forge.JobExecution)) forge.JobExecution {
	e := forge.JobExecution{
		Repo: testRepo, CandidateSHA: head, Event: "merge_group", ProducerAppID: evProducer,
		WorkflowRepo: "4242", WorkflowPath: ".github/workflows/verify.yml", WorkflowCommit: evPin,
		JobKey: check, RunID: "run1", RunAttempt: "1", JobID: "job-" + check,
		Started: epoch.Add(-2 * time.Hour), Completed: epoch.Add(-time.Hour), Conclusion: forge.ConclusionSuccess,
		Provenance: forge.ProvenanceComplete,
	}
	for _, m := range mod {
		m(&e)
	}
	return e
}

func evFailed(e *forge.JobExecution) { e.Conclusion = forge.ConclusionFailure }

// evaluate is gate.Evaluate for mandatory gates checks on head, with a policy conflict when conflict is set.
func evaluate(head string, conflict bool, checks []string, execs ...forge.JobExecution) gate.Decision {
	eff := &contract.Effective{Revision: "pol1", InstallRevision: "inst1"}
	for _, c := range checks {
		eff.VerifyGates = append(eff.VerifyGates, evObligation(c))
	}
	if conflict {
		eff.Conflicts = []contract.Conflict{{Stage: "verify"}}
	}
	t := gate.Target{Forge: "github", Repo: testRepo, PR: testNumber, HeadSHA: head, CandidateSHA: head}
	return gate.Evaluate(eff, t, gate.Evidence{Executions: execs, Complete: true})
}

func headN(n int) string { return fmt.Sprintf("%040x", n) }

// ---- settling and progress ----

func TestApplyGate_MissingGateDoesNotSettleTheHead(t *testing.T) { // COST-7
	t.Parallel()
	lim := stepLimits
	lim.NoProgressIterations = 5
	s := newStepper(t, lim)
	s.apply(decide(headN(1), passing("ci"))) // ci passes for the first time
	for i := 2; i <= 6; i++ {
		s.apply(decide(headN(i), other(gate.ReasonMissing))) // Verify has not seen the run yet
		s.apply(decide(headN(i), passing("ci")))
	}
	if s.st.NoProgress != 0 || s.st.Trip != nil {
		t.Fatalf("NoProgress = %d, trip = %+v, want 0 and none: a missing gate that then passed is not a failed head", s.st.NoProgress, s.st.Trip)
	}
}

func TestApplyGate_OnlyTerminalVerdictsSettle(t *testing.T) { // COST-7
	t.Parallel()
	for name, v := range map[string]verdict{
		"missing":    other(gate.ReasonMissing),
		"incomplete": other(gate.ReasonIncomplete),
		"ambiguous":  other(gate.ReasonAmbiguous),
		"pending":    pending("ci"),
	} {
		t.Run(name, func(t *testing.T) {
			t.Parallel()
			s := newStepper(t, stepLimits)
			s.apply(decide(headA, fail("unit", 1), v)) // a failed gate next to one that may still change
			if s.st.HeadSettled || s.st.NoProgress != 0 {
				t.Errorf("HeadSettled = %v NoProgress = %d, want an unsettled head", s.st.HeadSettled, s.st.NoProgress)
			}
		})
	}
	for name, v := range map[string]verdict{"failed": fail("ci", 1), "not-run": other(gate.ReasonNotRun)} {
		t.Run(name+" settles", func(t *testing.T) {
			t.Parallel()
			s := newStepper(t, stepLimits)
			s.apply(decide(headA, v))
			if !s.st.HeadSettled || s.st.NoProgress != 1 {
				t.Errorf("HeadSettled = %v NoProgress = %d, want a settled head that counted", s.st.HeadSettled, s.st.NoProgress)
			}
		})
	}
}

func TestApplyGate_PolicyConflictWithEveryGatePassingIsNotNoProgress(t *testing.T) { // COST-7
	t.Parallel()
	s := newStepper(t, stepLimits)
	checks := []string{"ci", "unit"}
	pass := func(head string) []forge.JobExecution {
		return []forge.JobExecution{evExec("ci", head), evExec("unit", head)}
	}
	s.apply(evaluate(headA, false, checks, pass(headA)...)) // both gates pass for the first time
	d := evaluate(headB, true, checks, pass(headB)...)
	if d.Disposition != gate.Blocked || !slices.Contains(d.Reasons, gate.ReasonConflict) {
		t.Fatalf("decision = %s %v, want blocked by a conflict", d.Disposition, d.Reasons)
	}
	s.apply(d)
	if !s.st.HeadSettled || s.st.NoProgress != 0 {
		t.Errorf("HeadSettled = %v NoProgress = %d, want a settled head that did not count", s.st.HeadSettled, s.st.NoProgress)
	}
}

// ---- stale and error decisions ----

func TestApplyGate_StalePassIsIgnored(t *testing.T) { // COST-7
	t.Parallel()
	lim := stepLimits
	lim.NoProgressIterations = 5
	s := newStepper(t, lim)
	for i := 2; i <= 5; i++ {
		s.applyAt(uint64(i), decide(headN(i), fail("unit", i))) // settles blocked, no progress
	}
	if s.st.NoProgress != 4 {
		t.Fatalf("NoProgress = %d, want 4", s.st.NoProgress)
	}
	s.applyAt(1, decide(headN(1), passing("ci"))) // the first pass of ci, from a head that is long gone
	if len(s.st.Gates) != 1 || s.st.HeadProgress || s.st.NoProgress != 4 {
		t.Fatalf("a stale pass changed the state: %+v", s.st)
	}
	s.applyAt(6, decide(headN(6), fail("unit", 6)))
	if got := s.reasons(); len(got) != 1 || got[0] != "no-progress" {
		t.Errorf("reasons = %v, want a no-progress trip: a stale pass is not progress", got)
	}
}

func TestApplyGate_StalePassDoesNotBreakAStreak(t *testing.T) { // COST-4
	t.Parallel()
	s := newStepper(t, withN(3))
	s.applyAt(2, decide(headB, failedAt("1", "j1", stepAt(1))))
	s.applyAt(2, decide(headB, failedAt("2", "j2", stepAt(2))))
	s.applyAt(1, decide(headA, passedAt("run0", "1", "job0", stepAt(3)))) // later than both failures, from a stale head
	if got := s.streak("ci"); got != 2 {
		t.Fatalf("streak after a stale pass = %d, want 2", got)
	}
	if g := s.gate("ci"); g.Passed || g.LastPassAt != 0 || g.LastPassKey != "" {
		t.Errorf("a stale pass was recorded: %+v", g)
	}
	s.applyAt(2, decide(headB, failedAt("3", "j3", stepAt(4))))
	if got := s.reasons(); len(got) != 1 || got[0] != "same-gate-failures" {
		t.Errorf("reasons = %v, want a same-gate trip", got)
	}
}

func TestApplyGate_ErrorDecisionFoldsOnlyIdentifiedFailures(t *testing.T) { // COST-4, COST-7
	t.Parallel()
	s := newStepper(t, stepLimits)
	s.applyAt(1, decide(headA, other(gate.ReasonMissing)))
	// ci failed in an identified execution, and a completed record that cannot be attributed makes the snapshot an error.
	stray := evExec("ci", headB, func(e *forge.JobExecution) { e.Repo = "elsewhere"; e.Conclusion = forge.ConclusionFailure })
	d := evaluate(headB, false, []string{"ci", "unit"}, evExec("ci", headB, evFailed), evExec("unit", headB), stray)
	if d.Disposition != gate.Error || !slices.Contains(d.Reasons, gate.ReasonMalformedEvidence) {
		t.Fatalf("decision = %s %v, want an error with malformed evidence", d.Disposition, d.Reasons)
	}
	streak := func() int {
		for _, g := range s.st.Gates {
			if g.Key == idOf(evKey("ci")) {
				return g.streak()
			}
		}
		return 0
	}
	s.applyAt(5, d)
	// The error decision moves the head, and the superseded unsettled head counts, but nothing settles.
	if s.st.Head != headB || s.st.HeadSeq != 5 || s.st.Iterations != 2 || s.st.HeadSettled || s.st.NoProgress != 1 {
		t.Errorf("an error decision at a higher seq did not move the head the right way: %+v", s.st)
	}
	if got := streak(); got != 1 {
		t.Fatalf("ci streak = %d, want the identified failure counted once", got)
	}
	for _, g := range s.st.Gates {
		if g.Key == idOf(evKey("unit")) {
			t.Errorf("the pass of an error decision was recorded: %+v", g)
		}
	}
	s.applyAt(5, d) // a replay
	if got := streak(); got != 1 {
		t.Errorf("ci streak after replays = %d, want 1", got)
	}
	if s.st.Iterations != 2 || s.st.NoProgress != 1 {
		t.Errorf("a replay moved the counters: %+v", s.st)
	}
}

func TestApplyGate_ErrorDecisionsNeverResetNoProgress(t *testing.T) { // COST-7
	t.Parallel()
	lim := stepLimits
	lim.NoProgressIterations = 2
	s := newStepper(t, lim)
	s.applyAt(1, decide(headN(1), other(gate.ReasonMissing)))
	errDec := func(n int) gate.Decision {
		d := decide(headN(n), passing("ci"))
		d.Disposition = gate.Error
		return d
	}
	s.applyAt(2, errDec(2))
	if s.st.Trip != nil || s.st.NoProgress != 1 || s.st.Head != headN(2) {
		t.Fatalf("after the 2nd head: NoProgress = %d, trip = %+v, head = %s", s.st.NoProgress, s.st.Trip, s.st.Head)
	}
	s.applyAt(3, errDec(3))
	if got := s.reasons(); len(got) != 1 || got[0] != "no-progress" {
		t.Fatalf("reasons = %v, want a no-progress trip by the 3rd head: a pass in an error decision resets nothing", got)
	}
	if s.st.HeadProgress || s.st.NoProgress != 2 {
		t.Errorf("HeadProgress = %v NoProgress = %d, want the passes ignored", s.st.HeadProgress, s.st.NoProgress)
	}
}

func TestApplyGate_NoProgressCheckedBeforeTheNewDecisionIsFolded(t *testing.T) { // COST-7
	t.Parallel()
	lim := stepLimits
	lim.NoProgressIterations = 3
	for name, fourth := range map[string]gate.Decision{
		"first-time pass and pending": decide(headN(4), pending("ci"), passing("lint")),
		"pending only":                decide(headN(4), pending("ci")),
	} {
		t.Run(name, func(t *testing.T) {
			t.Parallel()
			s := newStepper(t, lim)
			s.apply(decide(headN(1), fail("ci", 1)))
			s.apply(decide(headN(2), fail("ci", 2)))
			s.apply(decide(headN(3), pending("ci"))) // stays pending
			s.apply(fourth)
			want := &tripState{Reasons: []string{"no-progress"}, At: epoch, Head: headN(4), Count: 3, Limit: 3}
			if diff := cmp.Diff(want, s.st.Trip); diff != "" {
				t.Errorf("trip (-want +got):\n%s", diff)
			}
		})
	}
}

func TestApplyGate_RegressedGreenHeadsCountAsNoProgress(t *testing.T) { // COST-7
	t.Parallel()
	lim := stepLimits
	lim.NoProgressIterations = 3
	s := newStepper(t, lim)
	s.apply(decide(headN(1), passing("ci"))) // every gate passed before
	for i := 2; i <= 4; i++ {
		s.apply(decide(headN(i), passing("ci")))   // green: not counted
		s.apply(decide(headN(i), fail("ci", i-1))) // a red rerun with a new failed execution: counted
	}
	want := &tripState{Reasons: []string{"no-progress"}, At: epoch, Head: headN(4), Count: 3, Limit: 3}
	if diff := cmp.Diff(want, s.st.Trip); diff != "" {
		t.Errorf("trip (-want +got):\n%s", diff)
	}
}

func TestApplyGate_RedThenGreenRerunCountsOnce(t *testing.T) { // COST-7
	t.Parallel()
	s := newStepper(t, stepLimits)
	s.apply(decide(headN(1), passing("ci")))
	s.apply(decide(headN(2), fail("ci", 1))) // red: counted
	s.apply(decide(headN(2), passing("ci"))) // green rerun
	s.apply(decide(headN(2), fail("ci", 2))) // red again: still the same head
	if s.st.NoProgress != 1 || !s.st.HeadCounted {
		t.Fatalf("NoProgress = %d HeadCounted = %v, want the head counted once", s.st.NoProgress, s.st.HeadCounted)
	}
	s.apply(decide(headN(3), pending("ci"))) // supersedes the counted head
	if s.st.NoProgress != 1 {
		t.Errorf("NoProgress = %d after superseding a counted head, want 1", s.st.NoProgress)
	}
}

func TestApplyGate_ErrorDecisionOfAnotherCommitUnderTheSameSeqIsInvalid(t *testing.T) { // COST-4
	t.Parallel()
	s := newStepper(t, stepLimits)
	s.applyAt(1, decide(headA, fail("ci", 1)))
	d := decide(headB, fail("ci", 2))
	d.Disposition = gate.Error
	if _, _, err := applyGate(&s.st, d, 1, s.lim, epoch); !errors.Is(err, ErrInvalid) {
		t.Errorf("err = %v, want ErrInvalid", err)
	}
}

// ---- flakes by head generation ----

func TestApplyGate_FlakeIsOfTheCurrentHead(t *testing.T) { // COST-4
	t.Parallel()
	s := newStepper(t, stepLimits)
	s.applyAt(2, decide(headB, fail("ci", 1)))
	s.applyAt(1, decide(headA, fail("ci", 2))) // a stale failure says nothing about head B
	_, flakes := s.applyAt(2, decide(headB, passing("ci")))
	if diff := cmp.Diff([]contract.GateKey{gkey("ci")}, flakes); diff != "" {
		t.Fatalf("flakes (-want +got):\n%s", diff)
	}
	// Redeliveries of the older head's failure and pass add no flake.
	_, again := s.applyAt(1, decide(headA, fail("ci", 2)))
	_, again2 := s.applyAt(1, decide(headA, passing("ci")))
	if len(again)+len(again2) != 0 {
		t.Errorf("replays of the older head flaked: %v %v", again, again2)
	}
	if g := s.gate("ci"); g.Flakes != 1 || g.FlakeSeq != 2 || g.PassSeq != 2 || g.FailSeq != 2 {
		t.Errorf("gate = %+v, want one flake of generation 2", g)
	}
}

func TestApplyGate_ForcePushBackToASeenHeadCanFlakeAgain(t *testing.T) { // COST-4
	t.Parallel()
	s := newStepper(t, stepLimits)
	s.applyAt(1, decide(headA, fail("ci", 1)))
	s.applyAt(1, decide(headA, passing("ci")))
	s.applyAt(2, decide(headB, other(gate.ReasonMissing)))
	s.applyAt(3, decide(headA, fail("ci", 2)))
	_, flakes := s.applyAt(3, decide(headA, passing("ci")))
	if len(flakes) != 1 || s.gate("ci").Flakes != 2 {
		t.Errorf("flakes = %v count = %d, want the re-pushed head to flake once more", flakes, s.gate("ci").Flakes)
	}
}

// ---- undated failures ----

func TestApplyGate_ClearedUndatedFailureStaysAReplay(t *testing.T) { // COST-4
	t.Parallel()
	s := newStepper(t, withN(5))
	j := func(n int) verdict { return failed("ci", "run1", strconv.Itoa(n), "j"+strconv.Itoa(n)) } // no completion time
	s.apply(decide(headA, j(1)))
	s.apply(decide(headA, passedAt("run0", "1", "job0", stepAt(5))))
	if g := s.gate("ci"); len(g.Fails) != 0 || len(g.Cleared) != 1 {
		t.Fatalf("gate = %+v, want the undated failure moved to Cleared", g)
	}
	s.apply(decide(headA, j(1)))
	s.apply(decide(headA, j(1)))
	if got := s.streak("ci"); got != 0 {
		t.Fatalf("streak after redeliveries of a cleared failure = %d, want 0", got)
	}
	s.apply(decide(headA, j(2)))
	if got := s.streak("ci"); got != 1 {
		t.Errorf("streak = %d, want a new undated failure to count", got)
	}
}

func TestApplyGate_ClearedKeysCountTowardTheCapacity(t *testing.T) { // COST-4
	t.Parallel()
	s := newStepper(t, stepLimits)
	cleared := make([]string, maxTotalFails)
	for i := range cleared {
		cleared[i] = dg(i + 1)
	}
	s.st.Gates = []gateState{{Key: idOf(gkey("ci")), Cleared: cleared}}
	s.apply(decide(headA, fail("ci", 1)))
	if got := s.reasons(); len(got) != 1 || got[0] != "state-capacity" {
		t.Fatalf("reasons = %v, want state-capacity", got)
	}
	if g := s.gate("ci"); len(g.Cleared) != maxTotalFails || len(g.Fails) != 0 {
		t.Errorf("gate holds %d cleared and %d failures, want nothing evicted and nothing over", len(g.Cleared), len(g.Fails))
	}
}

// ---- clock clamp ----

func TestApplyGate_PassDatedInTheFutureDoesNotHideFailures(t *testing.T) { // COST-4
	t.Parallel()
	s := newStepper(t, withN(3))
	s.apply(decide(headA, passedAt("run0", "1", "job0", epoch.AddDate(100, 0, 0))))
	if g := s.gate("ci"); g.LastPassAt != epoch.UnixMicro() {
		t.Fatalf("LastPassAt = %d, want it clamped to the clock %d", g.LastPassAt, epoch.UnixMicro())
	}
	for i := 1; i <= 3; i++ {
		s.apply(decide(headA, failedAt(strconv.Itoa(i), "j"+strconv.Itoa(i), epoch)))
	}
	if got := s.reasons(); len(got) != 1 || got[0] != "same-gate-failures" {
		t.Errorf("reasons = %v, want a same-gate trip", got)
	}
}

func TestApplyGate_FutureDatedFailureKeepsItsReplayIdentity(t *testing.T) { // COST-4
	t.Parallel()
	st := state{V: stateVersion}
	lim := withN(3)
	at := func(d time.Duration, dec gate.Decision) {
		t.Helper()
		if _, _, err := applyGate(&st, dec, 1, lim, epoch.Add(d)); err != nil {
			t.Fatal(err)
		}
	}
	future := failedAt("1", "j1", epoch.Add(time.Hour))
	at(0, decide(headA, future))
	at(2*time.Minute, decide(headA, passedAt("run0", "1", "job0", epoch.Add(time.Minute))))
	for _, d := range []time.Duration{3 * time.Minute, 10 * time.Minute} {
		at(d, decide(headA, future))
		if i := slices.IndexFunc(st.Gates, func(g gateState) bool { return g.Key == idOf(gkey("ci")) }); i < 0 || st.Gates[i].streak() != 0 {
			t.Fatalf("after a redelivery at +%s: gates = %+v, want streak 0", d, st.Gates)
		}
	}
}

func TestApplyGate_ReplayedFailureStillSetsFailSeq(t *testing.T) { // COST-4
	t.Parallel()
	steps := func(apply func(gate.Decision), check func()) {
		apply(decide(headA, pending("ci")))
		e := decide(headA, fail("ci", 1))
		e.Disposition = gate.Error
		apply(e)                            // counted, but not current
		apply(decide(headA, fail("ci", 1))) // the same execution, now on a current decision
		check()
		apply(decide(headA, passing("ci")))
	}
	t.Run("step", func(t *testing.T) {
		t.Parallel()
		s := newStepper(t, stepLimits)
		steps(func(d gate.Decision) {
			s.apply(d)
			if len(s.st.Gates) > 0 && s.streak("ci") > 1 {
				t.Errorf("streak = %d, want at most 1", s.streak("ci"))
			}
		}, func() {})
		if g := s.gate("ci"); g.Flakes != 1 {
			t.Errorf("Flakes = %d, want 1", g.Flakes)
		}
	})
	t.Run("observe", func(t *testing.T) {
		t.Parallel()
		r := newRig(t, testTimers)
		steps(func(d gate.Decision) {
			st := r.mustObserve(d)
			if len(st.Gates) > 0 && st.Gates[0].Streak > 1 {
				t.Errorf("streak = %d, want at most 1", st.Gates[0].Streak)
			}
		}, func() {})
		if n := len(r.auditsOf("breaker-gate-flake")); n != 1 {
			t.Errorf("flake records = %d, want 1", n)
		}
	})
}

func TestApplySpend_HugeFactorStaysStorable(t *testing.T) { // COST-7
	t.Parallel()
	st := state{V: stateVersion}
	if !applySpend(&st, "r", specplan.Estimate{}, runrecord.Usage{Tokens: 1}, 2_000_000, epoch) {
		t.Fatal("applySpend did not trip on any use of a zero estimate")
	}
	if st.Trip.Factor != maxCount {
		t.Errorf("Factor = %d, want it capped at %d", st.Trip.Factor, maxCount)
	}
	st.Trip.Feature, st.Trip.Number, st.Trip.Node = "f", 1, "n"
	if _, err := encode(&st); err != nil {
		t.Errorf("encode: %v, want a committable trip", err)
	}
}

// ---- SEC-11: results that must not count, clear a streak or make progress ----

func TestApplyGate_ForeignAndNonPassResultsChangeNothing(t *testing.T) { // SEC-11, COST-4, COST-7
	t.Parallel()
	cases := map[string]func(head string) forge.JobExecution{
		"same-name check from another app": func(h string) forge.JobExecution {
			return evExec("ci", h, func(e *forge.JobExecution) { e.ProducerAppID = "99999" })
		},
		"skipped": func(h string) forge.JobExecution {
			return evExec("ci", h, func(e *forge.JobExecution) { e.Conclusion = forge.ConclusionSkipped })
		},
		"neutral": func(h string) forge.JobExecution {
			return evExec("ci", h, func(e *forge.JobExecution) { e.Conclusion = forge.ConclusionNeutral })
		},
		"other head": func(string) forge.JobExecution {
			return evExec("ci", headN(77), func(e *forge.JobExecution) { e.RunID = "run9" })
		},
	}
	for name, mk := range cases {
		t.Run(name, func(t *testing.T) {
			t.Parallel()
			s := newStepper(t, stepLimits)
			for i := 1; i <= 2; i++ {
				s.apply(evaluate(headA, false, []string{"ci"}, evExec("ci", headA, evFailed, func(e *forge.JobExecution) {
					e.RunAttempt, e.JobID = strconv.Itoa(i), "job"+strconv.Itoa(i)
				})))
			}
			ci := func() gateState {
				for _, g := range s.st.Gates {
					if g.Key == idOf(evKey("ci")) {
						return g
					}
				}
				t.Fatal("no state for gate ci")
				return gateState{}
			}
			if g := ci(); g.streak() != 2 {
				t.Fatalf("setup streak = %d, want 2", len(g.Fails))
			}
			np := s.st.NoProgress
			s.apply(evaluate(headA, false, []string{"ci"}, mk(headA)))
			g := ci()
			if g.streak() != 2 || g.Passed || s.st.HeadProgress || s.st.NoProgress != np {
				t.Errorf("streak = %d Passed = %v HeadProgress = %v NoProgress = %d (was %d), want nothing changed",
					g.streak(), g.Passed, s.st.HeadProgress, s.st.NoProgress, np)
			}
		})
	}
}
