// Copyright 2026 The Lightsout Authors
// SPDX-License-Identifier: Apache-2.0

package holdout_test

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
		if en := &entries[i]; en.Target == target && en.Outcome != "denied" && en.Outcome != "refused" {
			out = append(out, *en)
		}
	}
	return out
}

func TestReleaseAttempt_EndsOpenedAttempt(t *testing.T) { // PIP-15, P6
	t.Parallel()
	for _, cause := range []holdout.ReleaseCause{holdout.ReleaseFenced, holdout.ReleaseUnavailable} {
		t.Run(string(cause), func(t *testing.T) {
			t.Parallel()
			e, _ := openedEnv(t)
			*e.now = e.now.Add(time.Minute)
			if err := e.store.ReleaseAttempt(e.ctx(), "runner-a", "run-1", 1, cause); err != nil {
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
			if res, err := e.store.SettleRun(e.ctx(), "scheduler", "run-1"); err != nil || res.Attempts[0].Abandoned || res.Settleable {
				t.Errorf("SettleRun = %+v, %v; want the released attempt untouched", res, err)
			}
		})
	}
}

func TestReleaseAttempt_RepeatIsIdempotent(t *testing.T) { // P6
	t.Parallel()
	e, _ := openedEnv(t)
	if err := e.store.ReleaseAttempt(e.ctx(), "runner-a", "run-1", 1, holdout.ReleaseFenced); err != nil {
		t.Fatal(err)
	}
	first := e.result(t).Attempts[0]
	*e.now = e.now.Add(time.Minute)
	if err := e.store.ReleaseAttempt(e.ctx(), "runner-a", "run-1", 1, holdout.ReleaseFenced); err != nil {
		t.Fatalf("repeat = %v, want nil", err)
	}
	if got := e.result(t).Attempts[0]; got != first {
		t.Errorf("a repeat changed the attempt: %+v -> %+v", first, got)
	}
	got := releaseEntries(e, "holdout.release-attempt")
	if len(got) != 2 || got[1].Attrs["repeat"] != "true" {
		t.Errorf("entries = %+v, want a second ok entry with repeat=true", got)
	}
	err := e.store.ReleaseAttempt(e.ctx(), "runner-a", "run-1", 1, holdout.ReleaseUnavailable)
	if err != holdout.ErrDenied { //nolint:errorlint // identity is the point: the bare sentinel
		t.Fatalf("another cause = %v, want the bare ErrDenied", err)
	}
	if r := reasonsOf(e.entries(), "holdout.release-attempt", "denied"); !slices.Equal(r, []string{"released"}) {
		t.Errorf("denied reasons = %v, want [released]", r)
	}
}

func TestReleaseAttempt_Denials(t *testing.T) { // SEC-10, PIP-15
	t.Parallel()
	cases := []struct {
		name   string
		reason string
		do     func(e *env, rev holdout.Revision) (holdout.Credential, string, int)
	}{
		{"wrong assignment", "assignment", func(*env, holdout.Revision) (holdout.Credential, string, int) { return "runner-b", "run-1", 1 }},
		{"another repo", "unknown", func(*env, holdout.Revision) (holdout.Credential, string, int) { return "runner-o", "run-1", 1 }},
		{"another session", "session", func(*env, holdout.Revision) (holdout.Credential, string, int) { return "runner:asg-1", "run-1", 1 }},
		{"unopened", "not-opened", func(e *env, rev holdout.Revision) (holdout.Credential, string, int) {
			e.grant(rev, "run-2", "asg-9")
			return "runner:asg-9", "run-2", 1
		}},
		{"after an outcome", "recorded", func(e *env, _ holdout.Revision) (holdout.Credential, string, int) {
			if err := e.store.RecordOutcome(e.ctx(), "runner-a", "run-1", 1, holdout.Outcome{Passed: true}); err != nil {
				e.t.Fatal(err)
			}
			return "runner-a", "run-1", 1
		}},
		{"released with another cause", "released", func(e *env, _ holdout.Revision) (holdout.Credential, string, int) {
			if err := e.store.ReleaseAttempt(e.ctx(), "runner-a", "run-1", 1, holdout.ReleaseUnavailable); err != nil {
				e.t.Fatal(err)
			}
			return "runner-a", "run-1", 1
		}},
		{"at ReportBy", "late", func(e *env, _ holdout.Revision) (holdout.Credential, string, int) {
			*e.now = e.now.Add(30 * time.Minute)
			return "runner-a", "run-1", 1
		}},
		{"after SettleRun", "late", func(e *env, _ holdout.Revision) (holdout.Credential, string, int) {
			*e.now = e.now.Add(31 * time.Minute)
			if _, err := e.store.SettleRun(e.ctx(), "scheduler", "run-1"); err != nil {
				e.t.Fatal(err)
			}
			*e.now = e.now.Add(-20 * time.Minute) // a stepped-back clock
			return "runner-a", "run-1", 1
		}},
		{"unknown run", "unknown", func(*env, holdout.Revision) (holdout.Credential, string, int) { return "runner-a", "run-missing", 1 }},
		{"unknown attempt", "unknown", func(*env, holdout.Revision) (holdout.Credential, string, int) { return "runner-a", "run-1", 7 }},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			e, rev := openedEnv(t)
			cred, runID, attempt := tc.do(e, rev)
			before := e.result(t).Attempts[0]
			err := e.store.ReleaseAttempt(e.ctx(), cred, runID, attempt, holdout.ReleaseFenced)
			if err != holdout.ErrDenied { //nolint:errorlint // identity is the point: the bare sentinel
				t.Fatalf("error = %v, want the bare ErrDenied", err)
			}
			if got := reasonsOf(e.entries(), "holdout.release-attempt", "denied"); !slices.Contains(got, tc.reason) || got[len(got)-1] != tc.reason {
				t.Errorf("denied reasons = %v, want to end with %s", got, tc.reason)
			}
			after := e.result(t).Attempts[0]
			if after.Released != before.Released || !after.ReleasedAt.Equal(before.ReleasedAt) || after.Abandoned != before.Abandoned {
				t.Errorf("attempt changed: %+v -> %+v", before, after)
			}
		})
	}
}

func TestReleaseAttempt_RunnerCannotClaimPinsOrUnknownCause(t *testing.T) { // SEC-10
	t.Parallel()
	e, _ := openedEnv(t)
	for _, cause := range []holdout.ReleaseCause{holdout.ReleasePins, "", "other"} {
		before := e.backend.calls.Load()
		err := e.store.ReleaseAttempt(e.ctx(), "runner-a", "run-1", 1, cause)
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

func TestReleaseAttempt_NonRunnerRolesDenied(t *testing.T) { // SEC-10
	t.Parallel()
	e, _ := openedEnv(t)
	for _, cred := range []holdout.Credential{"scheduler", "qe", "reviewer", "coder", "pr-review", "unknown-credential", ""} {
		before := e.backend.calls.Load()
		errExisting := e.store.ReleaseAttempt(e.ctx(), cred, "run-1", 1, holdout.ReleaseFenced)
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

func TestReleaseAttempt_AllowedWhileHalted(t *testing.T) { // SEC-6
	t.Parallel()
	for name, halt := range map[string]func(*env){
		"halted":       func(e *env) { e.halt.set(true, nil) },
		"halt unknown": func(e *env) { e.halt.set(false, errors.New("halt row unreadable")) },
	} {
		t.Run(name, func(t *testing.T) {
			t.Parallel()
			e, _ := openedEnv(t)
			halt(e)
			shared, now := e.halt.counts()
			if err := e.store.ReleaseAttempt(e.ctx(), "runner-a", "run-1", 1, holdout.ReleaseFenced); err != nil {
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

func TestRecordOutcome_HaltedRefusalReleasesFenced(t *testing.T) { // SEC-6, PIP-15
	t.Parallel()
	t.Run("halted", func(t *testing.T) {
		t.Parallel()
		e, rev := openedEnv(t)
		e.halt.set(true, nil)
		err := e.store.RecordOutcome(e.ctx(), "runner-a", "run-1", 1, holdout.Outcome{Passed: true})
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
		if got := releaseEntries(e, "holdout.released"); len(got) != 1 || got[0].Attrs["cause"] != "fenced" {
			t.Errorf("released entries = %+v", got)
		}
		if got := successes(e.entries()); len(got) != 0 {
			t.Errorf("record-outcome success entries = %d, want none", len(got))
		}
		e.halt.set(false, nil)
		err = e.store.RecordOutcome(e.ctx(), "runner-a", "run-1", 1, holdout.Outcome{Passed: true})
		if err != holdout.ErrDenied { //nolint:errorlint // identity is the point: the bare sentinel
			t.Fatalf("RecordOutcome after the release = %v, want the bare ErrDenied", err)
		}
		if got := reasonsOf(e.entries(), "holdout.record-outcome", "denied"); !slices.Equal(got, []string{"halted", "released"}) {
			t.Errorf("denied reasons = %v, want [halted released]", got)
		}
	})
	t.Run("halt unknown", func(t *testing.T) {
		t.Parallel()
		e, _ := openedEnv(t)
		e.halt.set(false, errors.New("halt row unreadable"))
		if err := e.store.RecordOutcome(e.ctx(), "runner-a", "run-1", 1, holdout.Outcome{Passed: true}); !errors.Is(err, holdout.ErrHalted) {
			t.Fatalf("RecordOutcome = %v, want ErrHalted", err)
		}
		if at := e.result(t).Attempts[0]; at.Released != "" || !at.Opened {
			t.Errorf("attempt = %+v, want opened and not released", at)
		}
		if err := e.store.ReleaseAttempt(e.ctx(), "runner-a", "run-1", 1, holdout.ReleaseFenced); err != nil {
			t.Fatalf("the runner's release after halt-unknown = %v", err)
		}
		if at := e.result(t).Attempts[0]; at.Released != holdout.ReleaseFenced {
			t.Errorf("attempt = %+v, want released fenced", at)
		}
	})
}

func TestRecordOutcome_RefusedAfterRelease(t *testing.T) { // PIP-15, SEC-6
	t.Parallel()
	for name, out := range map[string]holdout.Outcome{"pass": {Passed: true}, "failure": failOut([]string{"SC-1"})} {
		t.Run(name, func(t *testing.T) {
			t.Parallel()
			e, rev := openedEnv(t)
			if err := e.store.ReleaseAttempt(e.ctx(), "runner-a", "run-1", 1, holdout.ReleaseUnavailable); err != nil {
				t.Fatal(err)
			}
			shared, now := e.halt.counts()
			if err := e.store.RecordOutcome(e.ctx(), "runner-a", "run-1", 1, out); err != holdout.ErrDenied { //nolint:errorlint // identity is the point: the bare sentinel
				t.Fatalf("RecordOutcome = %v, want the bare ErrDenied", err)
			}
			if s2, n2 := e.halt.counts(); s2 != shared || n2 != now {
				t.Error("the released refusal read the halt state")
			}
			if got := reasonsOf(e.entries(), "holdout.record-outcome", "denied"); !slices.Equal(got, []string{"released"}) {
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

func TestOpen_RefusedAfterPinsRelease(t *testing.T) { // PIP-15, SEC-10
	t.Parallel()
	e := newEnv(t)
	rev := e.active()
	rr := runRecord(rev, "run-1", "asg-1")
	e.grant(rev, "run-1", "asg-1")
	bad := jobPinsOf(rr)
	bad.Issue++
	if _, err := e.store.OpenPinned(e.ctx(), "runner-a", "run-1", 1, bad); !errors.Is(err, holdout.ErrDenied) {
		t.Fatal(err)
	}
	if _, err := e.store.Open(e.ctx(), "runner-a", "run-1", 1); err != holdout.ErrDenied { //nolint:errorlint // identity is the point: the bare sentinel
		t.Fatalf("Open after a pins release = %v, want the bare ErrDenied", err)
	}
	if got := reasonsOf(e.entries(), "holdout.open", "denied"); !slices.Equal(got, []string{"pins", "released"}) {
		t.Errorf("denied reasons = %v, want [pins released]", got)
	}
	// A runner cannot release an attempt it never opened.
	if err := e.store.ReleaseAttempt(e.ctx(), "runner-a", "run-1", 1, holdout.ReleaseUnavailable); err != holdout.ErrDenied { //nolint:errorlint // identity is the point: the bare sentinel
		t.Fatalf("ReleaseAttempt of a pins-released attempt = %v", err)
	}
}

func TestRunResult_ReleasedFencedAttemptDoesNotBlockPass(t *testing.T) { // PIP-3, PIP-15
	t.Parallel()
	e := newEnv(t)
	twoAttempts(t, e)
	if err := e.store.ReleaseAttempt(e.ctx(), "runner-a", "run-1", 1, holdout.ReleaseFenced); err != nil {
		t.Fatal(err)
	}
	if err := e.store.RecordOutcome(e.ctx(), "runner-b", "run-1", 2, holdout.Outcome{Passed: true}); err != nil {
		t.Fatal(err)
	}
	if res := e.result(t); !res.Final || !res.Passed || res.Settleable {
		t.Errorf("result = %+v, want a final pass with nothing to settle, before attempt 1's deadline", res)
	}
}

func TestApproval_ReleasedAttemptDoesNotBlockSuccessor(t *testing.T) { // INT-9, P6
	t.Parallel()
	e, rev := openedEnv(t)
	next := e.propose(e.successor(rev, "next"))
	if err := e.review("reviewer", next, intentV1); !errors.Is(err, holdout.ErrState) {
		t.Fatalf("an opened attempt with no outcome: %v, want ErrState", err)
	}
	if err := e.store.ReleaseAttempt(e.ctx(), "runner-a", "run-1", 1, holdout.ReleaseUnavailable); err != nil {
		t.Fatal(err)
	}
	if err := e.review("reviewer", next, intentV1); err != nil {
		t.Fatalf("a released attempt blocks nothing: %v", err)
	}
}

func TestReleaseCause_Valid(t *testing.T) { // PIP-15
	t.Parallel()
	for c, want := range map[holdout.ReleaseCause]bool{
		holdout.ReleaseFenced: true, holdout.ReleaseUnavailable: true, holdout.ReleasePins: true, "": false, "other": false,
	} {
		if c.Valid() != want {
			t.Errorf("%q.Valid() = %v, want %v", c, c.Valid(), want)
		}
	}
}
