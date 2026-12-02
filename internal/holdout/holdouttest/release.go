// Copyright 2026 The Lightsout Authors
// SPDX-License-Identifier: Apache-2.0

package holdouttest

import (
	"errors"
	"slices"
	"testing"
	"time"

	"github.com/elliott-davis/lightsout/internal/audit"
	"github.com/elliott-davis/lightsout/internal/holdout"
)

// releaseEntries returns the audit entries of one target.
func releaseEntries(e *env, target string) []audit.Entry {
	var out []audit.Entry
	entries := e.entries()
	for i := range entries {
		if en := &entries[i]; en.Target == target && en.Outcome != outcomeDenied && en.Outcome != outcomeRefused {
			out = append(out, *en)
		}
	}
	return out
}

func (s scenarios) releaseAttemptEndsOpenedAttempt(t *testing.T) { // PIP-15, P6
	t.Parallel()
	for _, cause := range []holdout.ReleaseCause{holdout.ReleaseFenced, holdout.ReleaseUnavailable} {
		t.Run(string(cause), func(t *testing.T) {
			t.Parallel()
			e, _ := openedEnv(t, s.nb)
			*e.now = e.now.Add(time.Minute)
			if err := e.store.ReleaseAttempt(e.ctx(), credRunnerA, run1, 1, cause); err != nil {
				t.Fatal(err)
			}
			res := e.result(t)
			at := res.Attempts[0]
			if at.Released != cause || !at.ReleasedAt.Equal(*e.now) || at.Recorded || at.Abandoned {
				t.Errorf("attempt = %+v, want released %q at the store clock", at, cause)
			}
			if res.Final || res.Settleable {
				t.Errorf("result = final %v settleable %v, want neither", res.Final, res.Settleable)
			}
			got := releaseEntries(e, "holdout.release-attempt")
			if len(got) != 1 || got[0].Attrs["cause"] != string(cause) || got[0].Attrs["repeat"] != "" {
				t.Errorf("release-attempt entries = %+v", got)
			}
			// Settling after the deadline abandons nothing: the attempt is already released.
			*e.now = e.now.Add(time.Hour)
			if res, err := e.store.SettleRun(e.ctx(), credScheduler, run1); err != nil || res.Attempts[0].Abandoned || res.Settleable {
				t.Errorf("SettleRun = %+v, %v; want the released attempt untouched", res, err)
			}
		})
	}
}

func (s scenarios) releaseAttemptRepeatIsIdempotent(t *testing.T) { // P6
	t.Parallel()
	e, _ := openedEnv(t, s.nb)
	if err := e.store.ReleaseAttempt(e.ctx(), credRunnerA, run1, 1, holdout.ReleaseFenced); err != nil {
		t.Fatal(err)
	}
	first := e.result(t).Attempts[0]
	*e.now = e.now.Add(time.Minute)
	if err := e.store.ReleaseAttempt(e.ctx(), credRunnerA, run1, 1, holdout.ReleaseFenced); err != nil {
		t.Fatalf("repeat = %v, want nil", err)
	}
	if got := e.result(t).Attempts[0]; got != first {
		t.Errorf("a repeat changed the attempt: %+v -> %+v", first, got)
	}
	got := releaseEntries(e, "holdout.release-attempt")
	if len(got) != 2 || got[1].Attrs["repeat"] != "true" {
		t.Errorf("entries = %+v, want a second ok entry with repeat=true", got)
	}
	err := e.store.ReleaseAttempt(e.ctx(), credRunnerA, run1, 1, holdout.ReleaseUnavailable)
	if err != holdout.ErrDenied { //nolint:errorlint // identity is the point: the bare sentinel
		t.Fatalf("another cause = %v, want the bare ErrDenied", err)
	}
	if r := reasonsOf(e.entries(), "holdout.release-attempt", outcomeDenied); !slices.Equal(r, []string{reasonReleased}) {
		t.Errorf("denied reasons = %v, want [released]", r)
	}
}

func (s scenarios) releaseAttemptDenials(t *testing.T) { // SEC-10, PIP-15
	t.Parallel()
	cases := []struct {
		name   string
		reason string
		do     func(e *env, rev holdout.Revision) (holdout.Credential, string, int)
	}{
		{"wrong assignment", reasonAssignment, func(*env, holdout.Revision) (holdout.Credential, string, int) { return credRunnerB, run1, 1 }},
		{"another repo", reasonUnknown, func(*env, holdout.Revision) (holdout.Credential, string, int) { return credRunnerOther, run1, 1 }},
		{"another session", reasonSession, func(*env, holdout.Revision) (holdout.Credential, string, int) { return "runner:asg-1", run1, 1 }},
		{"unopened", "not-opened", func(e *env, rev holdout.Revision) (holdout.Credential, string, int) {
			e.grant(rev, run2, "asg-9")
			return "runner:asg-9", run2, 1
		}},
		{"after an outcome", "recorded", func(e *env, _ holdout.Revision) (holdout.Credential, string, int) {
			if err := e.store.RecordOutcome(e.ctx(), credRunnerA, run1, 1, holdout.Outcome{Passed: true}); err != nil {
				e.t.Fatal(err)
			}
			return credRunnerA, run1, 1
		}},
		{"released with another cause", reasonReleased, func(e *env, _ holdout.Revision) (holdout.Credential, string, int) {
			if err := e.store.ReleaseAttempt(e.ctx(), credRunnerA, run1, 1, holdout.ReleaseUnavailable); err != nil {
				e.t.Fatal(err)
			}
			return credRunnerA, run1, 1
		}},
		{"at ReportBy", reasonLate, func(e *env, _ holdout.Revision) (holdout.Credential, string, int) {
			*e.now = e.now.Add(30 * time.Minute)
			return credRunnerA, run1, 1
		}},
		{"after SettleRun", reasonLate, func(e *env, _ holdout.Revision) (holdout.Credential, string, int) {
			*e.now = e.now.Add(31 * time.Minute)
			if _, err := e.store.SettleRun(e.ctx(), credScheduler, run1); err != nil {
				e.t.Fatal(err)
			}
			*e.now = e.now.Add(-20 * time.Minute) // a stepped-back clock
			return credRunnerA, run1, 1
		}},
		{nameUnknownRun, reasonUnknown, func(*env, holdout.Revision) (holdout.Credential, string, int) { return credRunnerA, "run-missing", 1 }},
		{"unknown attempt", reasonUnknown, func(*env, holdout.Revision) (holdout.Credential, string, int) { return credRunnerA, run1, 7 }},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			e, rev := openedEnv(t, s.nb)
			cred, runID, attempt := tc.do(e, rev)
			before := e.result(t).Attempts[0]
			err := e.store.ReleaseAttempt(e.ctx(), cred, runID, attempt, holdout.ReleaseFenced)
			if err != holdout.ErrDenied { //nolint:errorlint // identity is the point: the bare sentinel
				t.Fatalf("error = %v, want the bare ErrDenied", err)
			}
			if got := reasonsOf(e.entries(), "holdout.release-attempt", outcomeDenied); !slices.Contains(got, tc.reason) || got[len(got)-1] != tc.reason {
				t.Errorf("denied reasons = %v, want to end with %s", got, tc.reason)
			}
			after := e.result(t).Attempts[0]
			if after.Released != before.Released || !after.ReleasedAt.Equal(before.ReleasedAt) || after.Abandoned != before.Abandoned {
				t.Errorf("attempt changed: %+v -> %+v", before, after)
			}
		})
	}
}

func (s scenarios) releaseAttemptRunnerCannotClaimPinsOrUnknownCause(t *testing.T) { // SEC-10
	t.Parallel()
	e, _ := openedEnv(t, s.nb)
	for _, cause := range []holdout.ReleaseCause{holdout.ReleasePins, "", "other"} {
		before := e.backend.calls.Load()
		err := e.store.ReleaseAttempt(e.ctx(), credRunnerA, run1, 1, cause)
		if !errors.Is(err, holdout.ErrInvalid) || errors.Is(err, holdout.ErrDenied) {
			t.Errorf("cause %q: error = %v, want ErrInvalid", cause, err)
		}
		if n := e.backend.calls.Load() - before; n != 0 {
			t.Errorf("cause %q: %d backend calls before the refusal", cause, n)
		}
	}
	if at := e.result(t).Attempts[0]; at.Released != "" {
		t.Errorf("attempt released %q, want nothing stored", at.Released)
	}
}

func (s scenarios) releaseAttemptNonRunnerRolesDenied(t *testing.T) { // SEC-10
	t.Parallel()
	e, _ := openedEnv(t, s.nb)
	for _, cred := range []holdout.Credential{credScheduler, "qe", credReviewer, credCoder, credPRReviewer, credUnknown, ""} {
		before := e.backend.calls.Load()
		errExisting := e.store.ReleaseAttempt(e.ctx(), cred, run1, 1, holdout.ReleaseFenced)
		errMissing := e.store.ReleaseAttempt(e.ctx(), cred, "run-missing", 1, holdout.ReleaseFenced)
		if errExisting != holdout.ErrDenied || errMissing != holdout.ErrDenied { //nolint:errorlint // identity is the point: the very same sentinel
			t.Errorf("%q: errors %v and %v, want the same bare ErrDenied", cred, errExisting, errMissing)
		}
		if n := e.backend.calls.Load() - before; n != 0 {
			t.Errorf("%q: a denied caller caused %d backend calls", cred, n)
		}
	}
	if at := e.result(t).Attempts[0]; at.Released != "" {
		t.Errorf("attempt released %q", at.Released)
	}
}

func (s scenarios) releaseAttemptAllowedWhileHalted(t *testing.T) { // SEC-6
	t.Parallel()
	for name, halt := range map[string]func(*env){
		reasonHalted:   func(e *env) { e.halt.set(true, nil) },
		"halt unknown": func(e *env) { e.halt.set(false, errors.New("halt row unreadable")) },
	} {
		t.Run(name, func(t *testing.T) {
			t.Parallel()
			e, _ := openedEnv(t, s.nb)
			halt(e)
			shared, now := e.halt.counts()
			if err := e.store.ReleaseAttempt(e.ctx(), credRunnerA, run1, 1, holdout.ReleaseFenced); err != nil {
				t.Fatalf("ReleaseAttempt = %v, want nil", err)
			}
			if s2, n2 := e.halt.counts(); s2 != shared || n2 != now {
				t.Errorf("ReleaseAttempt read the halt state (%d,%d) -> (%d,%d)", shared, now, s2, n2)
			}
			if at := e.result(t).Attempts[0]; at.Released != holdout.ReleaseFenced {
				t.Errorf("attempt = %+v, want released fenced", at)
			}
		})
	}
}

func (s scenarios) recordOutcomeHaltedRefusalReleasesFenced(t *testing.T) { // SEC-6, PIP-15
	t.Parallel()
	t.Run(reasonHalted, func(t *testing.T) {
		t.Parallel()
		e, rev := openedEnv(t, s.nb)
		e.halt.set(true, nil)
		err := e.store.RecordOutcome(e.ctx(), credRunnerA, run1, 1, holdout.Outcome{Passed: true})
		if !errors.Is(err, holdout.ErrHalted) || errors.Is(err, holdout.ErrDenied) {
			t.Fatalf("RecordOutcome = %v, want ErrHalted", err)
		}
		at := e.result(t).Attempts[0]
		if at.Recorded || at.Released != holdout.ReleaseFenced || !at.ReleasedAt.Equal(*e.now) {
			t.Errorf("attempt = %+v, want released fenced with no outcome", at)
		}
		if r, rerr := e.store.Read(e.ctx(), "qe", suite, rev); rerr != nil || r.Status != holdout.StatusActive {
			t.Errorf("revision = %+v, %v; want active", r, rerr)
		}
		if got := releaseEntries(e, "holdout.released"); len(got) != 1 || got[0].Attrs["cause"] != reasonFenced {
			t.Errorf("released entries = %+v", got)
		}
		if got := successes(e.entries()); len(got) != 0 {
			t.Errorf("record-outcome success entries = %d, want none", len(got))
		}
		e.halt.set(false, nil)
		err = e.store.RecordOutcome(e.ctx(), credRunnerA, run1, 1, holdout.Outcome{Passed: true})
		if err != holdout.ErrDenied { //nolint:errorlint // identity is the point: the bare sentinel
			t.Fatalf("RecordOutcome after the release = %v, want the bare ErrDenied", err)
		}
		if got := reasonsOf(e.entries(), "holdout.record-outcome", outcomeDenied); !slices.Equal(got, []string{reasonHalted, reasonReleased}) {
			t.Errorf("denied reasons = %v, want [halted released]", got)
		}
	})
	t.Run("halt unknown", func(t *testing.T) {
		t.Parallel()
		e, _ := openedEnv(t, s.nb)
		e.halt.set(false, errors.New("halt row unreadable"))
		if err := e.store.RecordOutcome(e.ctx(), credRunnerA, run1, 1, holdout.Outcome{Passed: true}); !errors.Is(err, holdout.ErrHalted) {
			t.Fatalf("RecordOutcome = %v, want ErrHalted", err)
		}
		if at := e.result(t).Attempts[0]; at.Released != "" || !at.Opened {
			t.Errorf("attempt = %+v, want opened and not released", at)
		}
		if err := e.store.ReleaseAttempt(e.ctx(), credRunnerA, run1, 1, holdout.ReleaseFenced); err != nil {
			t.Fatalf("the runner's release after halt-unknown = %v", err)
		}
		if at := e.result(t).Attempts[0]; at.Released != holdout.ReleaseFenced {
			t.Errorf("attempt = %+v, want released fenced", at)
		}
	})
}

func (s scenarios) recordOutcomeRefusedAfterRelease(t *testing.T) { // PIP-15, SEC-6
	t.Parallel()
	for name, out := range map[string]holdout.Outcome{namePass: {Passed: true}, "failure": failOut([]string{sc1})} {
		t.Run(name, func(t *testing.T) {
			t.Parallel()
			e, rev := openedEnv(t, s.nb)
			if err := e.store.ReleaseAttempt(e.ctx(), credRunnerA, run1, 1, holdout.ReleaseUnavailable); err != nil {
				t.Fatal(err)
			}
			shared, now := e.halt.counts()
			if err := e.store.RecordOutcome(e.ctx(), credRunnerA, run1, 1, out); err != holdout.ErrDenied { //nolint:errorlint // identity is the point: the bare sentinel
				t.Fatalf("RecordOutcome = %v, want the bare ErrDenied", err)
			}
			if s2, n2 := e.halt.counts(); s2 != shared || n2 != now {
				t.Error("the released refusal read the halt state")
			}
			if got := reasonsOf(e.entries(), "holdout.record-outcome", outcomeDenied); !slices.Equal(got, []string{reasonReleased}) {
				t.Errorf("denied reasons = %v, want [released]", got)
			}
			if at := e.result(t).Attempts[0]; at.Recorded {
				t.Errorf("attempt = %+v, want nothing recorded", at)
			}
			if r, err := e.store.Read(e.ctx(), "qe", suite, rev); err != nil || r.Status != holdout.StatusActive {
				t.Errorf("revision = %+v, %v; want active (not frozen)", r, err)
			}
		})
	}
}

func (s scenarios) openRefusedAfterPinsRelease(t *testing.T) { // PIP-15, SEC-10
	t.Parallel()
	e := newEnv(t, s.nb)
	rev := e.active()
	rr := runRecord(rev, run1, asg1)
	e.grant(rev, run1, asg1)
	bad := jobPinsOf(rr)
	bad.Issue++
	if _, err := e.store.OpenPinned(e.ctx(), credRunnerA, run1, 1, bad); !errors.Is(err, holdout.ErrDenied) {
		t.Fatal(err)
	}
	if _, err := e.store.Open(e.ctx(), credRunnerA, run1, 1); err != holdout.ErrDenied { //nolint:errorlint // identity is the point: the bare sentinel
		t.Fatalf("Open after a pins release = %v, want the bare ErrDenied", err)
	}
	if got := reasonsOf(e.entries(), targetOpen, outcomeDenied); !slices.Equal(got, []string{reasonPins, reasonReleased}) {
		t.Errorf("denied reasons = %v, want [pins released]", got)
	}
	// A runner cannot release an attempt it never opened.
	if err := e.store.ReleaseAttempt(e.ctx(), credRunnerA, run1, 1, holdout.ReleaseUnavailable); err != holdout.ErrDenied { //nolint:errorlint // identity is the point: the bare sentinel
		t.Fatalf("ReleaseAttempt of a pins-released attempt = %v", err)
	}
}

func (s scenarios) runResultReleasedFencedAttemptDoesNotBlockPass(t *testing.T) { // PIP-3, PIP-15
	t.Parallel()
	e := newEnv(t, s.nb)
	twoAttempts(t, e)
	if err := e.store.ReleaseAttempt(e.ctx(), credRunnerA, run1, 1, holdout.ReleaseFenced); err != nil {
		t.Fatal(err)
	}
	if err := e.store.RecordOutcome(e.ctx(), credRunnerB, run1, 2, holdout.Outcome{Passed: true}); err != nil {
		t.Fatal(err)
	}
	if res := e.result(t); !res.Final || !res.Passed || res.Settleable {
		t.Errorf("result = %+v, want a final pass with nothing to settle, before attempt 1's deadline", res)
	}
}

func (s scenarios) approvalReleasedAttemptDoesNotBlockSuccessor(t *testing.T) { // INT-9, P6
	t.Parallel()
	e, rev := openedEnv(t, s.nb)
	next := e.propose(e.successor(rev, "next"))
	if err := e.review(credReviewer, next, intentV1); !errors.Is(err, holdout.ErrState) {
		t.Fatalf("an opened attempt with no outcome: %v, want ErrState", err)
	}
	if err := e.store.ReleaseAttempt(e.ctx(), credRunnerA, run1, 1, holdout.ReleaseUnavailable); err != nil {
		t.Fatal(err)
	}
	if err := e.review(credReviewer, next, intentV1); err != nil {
		t.Fatalf("a released attempt blocks nothing: %v", err)
	}
}
