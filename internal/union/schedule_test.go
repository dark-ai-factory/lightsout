// Copyright 2026 The Lightsout Authors
// SPDX-License-Identifier: Apache-2.0

package union_test

import (
	"testing"
	"time"

	"github.com/elliott-davis/lightsout/internal/union"
)

func at(day, hour int) time.Time { return time.Date(2026, 11, day, hour, 0, 0, 0, time.UTC) }

func TestInterval_FloorIsTwiceLastRun(t *testing.T) { // PIP-11
	t.Parallel()
	tests := []struct{ cadence, last, want time.Duration }{
		{2 * time.Hour, 0, 2 * time.Hour},
		{2 * time.Hour, time.Hour, 2 * time.Hour},
		{2 * time.Hour, 3 * time.Hour, 6 * time.Hour},
		{24 * time.Hour, 13 * time.Hour, 26 * time.Hour},
	}
	for _, tc := range tests {
		if got := union.Interval(tc.cadence, tc.last); got != tc.want {
			t.Errorf("Interval(%v, %v) = %v, want %v", tc.cadence, tc.last, got, tc.want)
		}
	}
}

func TestNextDue_WorkingDays(t *testing.T) { // PIP-11
	t.Parallel()
	day := 24 * time.Hour
	// 2026-11-20 is a Friday, 21 a Saturday, 22 a Sunday and 23 a Monday.
	tests := []struct {
		name     string
		last     time.Time
		interval time.Duration
		now      time.Time
		want     time.Time
	}{
		{"monday to tuesday", at(23, 9), day, at(23, 9), at(24, 9)},
		{"friday rolls over the weekend to monday", at(20, 9), day, at(20, 9), at(23, 0)},
		{"thursday to friday", at(19, 9), day, at(19, 9), at(20, 9)},
		{"a weekly interval from a friday", at(13, 9), 7 * day, at(13, 9), at(20, 9)},
		{"two days from thursday lands on saturday", at(19, 9), 2 * day, at(19, 9), at(23, 0)},
		{"zero slot on a saturday waits for monday", time.Time{}, day, at(21, 12), at(23, 0)},
		{"zero slot on a sunday waits for monday", time.Time{}, day, at(22, 12), at(23, 0)},
		{"zero slot on a wednesday is now", time.Time{}, day, at(25, 12), at(25, 12)},
		{"two hours runs on a saturday", at(21, 9), 2 * time.Hour, at(21, 9), at(21, 11)},
		{"two hours from a friday night crosses into saturday", at(20, 23), 2 * time.Hour, at(20, 23), at(21, 1)},
		{"zero slot with two hours on a sunday is now", time.Time{}, 2 * time.Hour, at(22, 12), at(22, 12)},
		{"just under a day runs on weekends", at(21, 9), 24*time.Hour - time.Minute, at(21, 9), at(22, 8).Add(59 * time.Minute)},
	}
	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			if got := union.NextDue(tc.last, tc.interval, tc.now); !got.Equal(tc.want) {
				t.Errorf("NextDue = %v, want %v", got, tc.want)
			}
		})
	}
}

func TestSchedule_DefaultDailyOnWorkingDays(t *testing.T) { // PIP-11
	t.Parallel()
	r := newRig(t)
	r.cad.set(24 * time.Hour)
	a := r.newFeature("a", "featA")
	r.pass(a, "run-a")
	r.ci(allSuccess)
	// The clock starts on a Saturday: no train until Monday 00:00 UTC.
	r.mustReread()
	if r.sched().Seq != 0 || len(r.disp.all()) != 0 {
		t.Fatalf("a train ran on a Saturday: seq %d", r.sched().Seq)
	}
	if got := r.sched().After; got != "2026-11-23T00:00:00Z" {
		t.Errorf("After = %s, want Monday 00:00", got)
	}
	r.clock.Advance(r.clockUntil(at(22, 12)))
	r.mustReread()
	if r.sched().Seq != 0 {
		t.Fatal("a train ran on a Sunday")
	}
	r.clock.Advance(r.clockUntil(at(23, 0)))
	r.mustReread()
	r.wantState(1, "running")
	r.finishTrain()
	r.wantState(1, "qualified")
	// The next slot is a day after the Monday slot started, and a feature that passed again joins it.
	r.pass(a, "run-a2")
	r.clock.Advance(r.clockUntil(at(24, 0)) - time.Minute)
	r.mustReread()
	if r.sched().Seq != 1 {
		t.Fatal("a train started before its day")
	}
	r.clock.Advance(r.clockUntil(at(24, 0)))
	r.mustReread()
	r.wantState(2, "running")
}

// clockUntil is how far the clock must move to reach t.
func (r *rig) clockUntil(t time.Time) time.Duration { return t.Sub(r.now()) }

func TestSchedule_FridayRollsOverToMonday(t *testing.T) { // PIP-11
	t.Parallel()
	r := newRig(t)
	r.cad.set(24 * time.Hour)
	a := r.newFeature("a", "featA")
	r.pass(a, "run-a")
	r.ci(allSuccess)
	r.clock.Advance(r.clockUntil(at(20, 9))) // a Friday
	r.mustReread()
	r.wantState(1, "running")
	r.finishTrain()
	if got := r.sched().After; got != "2026-11-23T00:00:00Z" {
		t.Errorf("After = %s, want the Monday after the Friday slot", got)
	}
}

func TestSchedule_RootOverrideEveryTwoHoursRunsWeekends(t *testing.T) { // PIP-11
	t.Parallel()
	r := newRig(t) // 2 hours, starting on a Saturday
	a := r.newFeature("a", "featA")
	r.pass(a, "run-a")
	r.ci(allSuccess)
	r.mustReread()
	r.wantState(1, "running")
	start := r.now()
	r.finishTrain()
	due := r.sched().After
	if want := start.Add(2 * time.Hour).Format(time.RFC3339Nano); due != want {
		t.Errorf("After = %s, want %s: two hours after the slot, on a weekend", due, want)
	}
	r.pass(a, "run-a2")
	r.clock.Advance(2 * time.Hour)
	r.mustReread()
	r.wantState(2, "running")
}

func TestSchedule_FloorTwiceLastRun(t *testing.T) { // PIP-11
	t.Parallel()
	r := newRig(t)
	a := r.newFeature("a", "featA")
	r.pass(a, "run-a")
	r.mustReread()
	r.wantState(1, "running")
	r.mustReread() // the first attempts
	start := r.now()
	// The gates take three hours.
	r.clock.Advance(3 * time.Hour)
	r.ci(allSuccess)
	r.mustReread()
	r.wantState(1, "qualified")
	// The interval is twice that: six hours from the slot, not two.
	if want := start.Add(6 * time.Hour).Format(time.RFC3339Nano); r.sched().After != want {
		t.Errorf("After = %s, want %s", r.sched().After, want)
	}
	r.pass(a, "run-a2")
	r.clock.Advance(2 * time.Hour)
	r.mustReread()
	if r.sched().Seq != 1 {
		t.Error("a train started inside the floor")
	}
}

func TestSchedule_AbortedAndSkippedDoNotSetLastRun(t *testing.T) { // PIP-11
	t.Parallel()
	r := newRig(t)
	r.mustReread() // nothing accepted: skipped
	r.wantState(1, "skipped")
	if s := r.sched(); s.LastRun != nil || s.Seq != 1 {
		t.Fatalf("skipped: %+v", s)
	}
	a := r.newFeature("a", "featA")
	r.pass(a, "run-a")
	r.anc.denyPair(a.sha, sha(3))
	r.clock.Advance(2 * time.Hour)
	r.mustReread()
	r.wantState(2, "aborted")
	if s := r.sched(); s.LastRun != nil {
		t.Errorf("an aborted train set LastRun: %+v", s.LastRun)
	}
}

func TestSchedule_NoKeyFeatureDoesNotRunEmptyTrains(t *testing.T) { // PIP-11
	t.Parallel()
	r := newRig(t)
	nk := r.newFeature("nk", "")
	r.pass(nk, "run-nk")
	r.ci(allSuccess)
	for range 6 {
		r.clock.Advance(24 * time.Hour)
		r.mustReread()
	}
	if r.sched().Seq < 3 {
		t.Fatalf("only %d trains in six days", r.sched().Seq)
	}
	for seq := 1; seq <= r.sched().Seq; seq++ {
		if v := r.train(seq); v.State != "skipped" || len(v.Manifests) != 0 {
			t.Errorf("train %d = %s %q with %d manifests: a feature with no key has nothing to test", seq, v.State, v.Reason, len(v.Manifests))
		}
	}
	if n := len(r.disp.all()); n != 0 {
		t.Errorf("%d jobs were dispatched", n)
	}
	if s := r.sched(); s.LastRun != nil || len(s.Finished) != 0 {
		t.Errorf("schedule = %+v: nothing qualified", s)
	}
	if r.cands.calls.Load() != 0 {
		t.Error("a candidate was asked for a train with nothing to test")
	}
	// The feature can never become usable by waiting: it left the queue, with an audit record and no page.
	if len(r.sched().Pending) != 0 {
		t.Errorf("pending = %+v, want the no-key feature dropped", r.sched().Pending)
	}
	if got := r.audits("feature-dropped"); len(got) != 1 || got[0].Attrs["node"] != nk.issue.NodeID || got[0].Attrs["reason"] != "no-switch-key" {
		t.Errorf("feature-dropped audits = %+v", got)
	}
	if len(r.pager.keys()) != 0 {
		t.Errorf("pages = %v: a dropped feature is not paged", r.pager.keys())
	}
}
