// Copyright 2026 The Lightsout Authors
// SPDX-License-Identifier: Apache-2.0

package holdouttest

import (
	"errors"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/google/go-cmp/cmp"

	"github.com/elliott-davis/lightsout/internal/audit"
	"github.com/elliott-davis/lightsout/internal/forge"
	"github.com/elliott-davis/lightsout/internal/holdout"
)

// jobPinsOf returns the pins a faithful runner job claims for rr.
func jobPinsOf(rr holdout.RunRecord) holdout.JobPins {
	return holdout.JobPins{
		Repo: rr.Suite.Repo, Issue: rr.Suite.Issue, CandidateSHA: rr.CandidateSHA,
		ArtifactDigest: rr.ArtifactDigest, SwitchConfigDigest: rr.SwitchConfigDigest, SwitchKey: rr.SwitchKey,
	}
}

func (s scenarios) openPinnedMatchingPinsOpens(t *testing.T) { // PIP-15, SEC-10
	t.Parallel()
	e := newEnv(t, s.nb)
	rev := e.active()
	rr := runRecord(rev, run1, asg1)
	e.grant(rev, run1, asg1)
	rd, err := e.store.OpenPinned(e.ctx(), credRunnerA, run1, 1, jobPinsOf(rr))
	if err != nil {
		t.Fatal(err)
	}
	want := holdout.RunPins{
		RunID: rr.RunID, Suite: rr.Suite, SuiteRevision: rev, IntentRevision: rr.IntentRevision,
		CandidateSHA: rr.CandidateSHA, ArtifactDigest: rr.ArtifactDigest, SwitchConfigDigest: rr.SwitchConfigDigest,
		SwitchKey: rr.SwitchKey, SwitchConfig: rr.SwitchConfig,
	}
	if diff := cmp.Diff(want, rd.Pins()); diff != "" {
		t.Errorf("pins (-want +got):\n%s", diff)
	}
	if res := e.result(t); !res.Attempts[0].Opened {
		t.Errorf("attempt not opened: %+v", res.Attempts[0])
	}
	if got := reasonsOf(e.entries(), targetOpen, outcomeDenied); len(got) != 0 {
		t.Errorf("denials = %v, want none", got)
	}
	if !slices.ContainsFunc(e.entries(), func(en audit.Entry) bool { return en.Target == targetOpen && en.Outcome != outcomeDenied }) {
		t.Error("no successful holdout.open in the audit")
	}
}

func (s scenarios) openPinnedMismatchDeniedWithoutOpening(t *testing.T) { // PIP-15, SEC-10, P6
	t.Parallel()
	cases := map[string]func(p *holdout.JobPins){
		"repo":                 func(p *holdout.JobPins) { p.Repo = forge.RepoID("other/repo") },
		"issue":                func(p *holdout.JobPins) { p.Issue++ },
		"candidate sha":        func(p *holdout.JobPins) { p.CandidateSHA = "e" + p.CandidateSHA[1:] },
		"artifact digest":      func(p *holdout.JobPins) { p.ArtifactDigest = "sha256:" + strings.Repeat("9", 64) },
		"switch config digest": func(p *holdout.JobPins) { p.SwitchConfigDigest = "" },
		"switch key":           func(p *holdout.JobPins) { p.SwitchKey = "other-feature" },
		"empty switch key":     func(p *holdout.JobPins) { p.SwitchKey = "" },
	}
	for name, mutate := range cases {
		t.Run(name, func(t *testing.T) {
			t.Parallel()
			e := newEnv(t, s.nb)
			rev := e.active()
			rr := runRecord(rev, run1, asg1)
			e.grant(rev, run1, asg1)
			bad := jobPinsOf(rr)
			mutate(&bad)
			filesBefore := e.backend.files.Load()
			rd, err := e.store.OpenPinned(e.ctx(), credRunnerA, run1, 1, bad)
			if err != holdout.ErrDenied { //nolint:errorlint // identity is the point: the bare sentinel
				t.Fatalf("error = %v, want the bare ErrDenied", err)
			}
			if rd != nil {
				t.Error("a reader came back with the denial")
			}
			at := e.result(t).Attempts[0]
			if at.Opened || !at.ReportBy.IsZero() {
				t.Errorf("attempt = %+v, want unopened with no ReportBy", at)
			}
			if got := reasonsOf(e.entries(), targetOpen, outcomeDenied); !slices.Equal(got, []string{reasonPins}) {
				t.Errorf("denied reasons = %v, want [pins]", got)
			}
			if n := e.backend.files.Load(); n != filesBefore {
				t.Errorf("a pins refusal read private files %d times", n-filesBefore)
			}
			wantPinsReleased(t, e, rr, filesBefore)
		})
	}
}

func (s scenarios) openPinnedSwappedSwitchKeyRefusedUnopened(t *testing.T) { // WI-24cj, SEC-10, PIP-15
	t.Parallel()
	e := newEnv(t, s.nb)
	rev := e.active()
	rr := runRecord(rev, run1, asg1)
	e.grant(rev, run1, asg1)
	bad := jobPinsOf(rr)
	bad.SwitchKey = "swapped-feature"
	filesBefore := e.backend.files.Load()
	rd, err := e.store.OpenPinned(e.ctx(), credRunnerA, run1, 1, bad)
	if err != holdout.ErrDenied { //nolint:errorlint // identity is the point: the bare sentinel
		t.Fatalf("error = %v, want the bare ErrDenied", err)
	}
	if rd != nil {
		t.Error("a reader came back with the denial")
	}
	if at := e.result(t).Attempts[0]; at.Opened {
		t.Errorf("attempt = %+v, want unopened", at)
	}
	if got := reasonsOf(e.entries(), targetOpen, outcomeDenied); !slices.Equal(got, []string{reasonPins}) {
		t.Errorf("denied reasons = %v, want [pins]", got)
	}
	wantPinsReleased(t, e, rr, filesBefore)
}

func (s scenarios) openPinnedOtherRefusalsTakePrecedenceOverPins(t *testing.T) { // SEC-10, NFR-4
	t.Parallel()
	t.Run(reasonReused, func(t *testing.T) {
		t.Parallel()
		e := newEnv(t, s.nb)
		rev := e.active()
		rr := runRecord(rev, run1, asg1)
		e.grant(rev, run1, asg1)
		good := jobPinsOf(rr)
		if _, err := e.store.OpenPinned(e.ctx(), credRunnerA, run1, 1, good); err != nil {
			t.Fatal(err)
		}
		bad := good
		bad.CandidateSHA = "e" + bad.CandidateSHA[1:]
		if _, err := e.store.OpenPinned(e.ctx(), credRunnerA, run1, 1, bad); !errors.Is(err, holdout.ErrDenied) {
			t.Fatalf("mismatched pins on an opened attempt: %v", err)
		}
		if got := reasonsOf(e.entries(), targetOpen, outcomeDenied); !slices.Equal(got, []string{reasonReused}) {
			t.Errorf("denied reasons = %v, want [reused]", got)
		}
	})
	t.Run(reasonExpired, func(t *testing.T) {
		t.Parallel()
		e := newEnv(t, s.nb)
		rev := e.active()
		rr := runRecord(rev, run1, asg1)
		e.grant(rev, run1, asg1)
		*e.now = e.now.Add(time.Hour + time.Minute)
		bad := jobPinsOf(rr)
		bad.Issue++
		if _, err := e.store.OpenPinned(e.ctx(), credRunnerA, run1, 1, bad); !errors.Is(err, holdout.ErrDenied) {
			t.Fatalf("mismatched pins on an expired attempt: %v", err)
		}
		if got := reasonsOf(e.entries(), targetOpen, outcomeDenied); !slices.Equal(got, []string{reasonExpired}) {
			t.Errorf("denied reasons = %v, want [expired]", got)
		}
		if at := e.result(t).Attempts[0]; at.Released != "" {
			t.Errorf("an expired attempt with bad pins was released %q", at.Released)
		}
	})
	t.Run(reasonUnusable, func(t *testing.T) {
		t.Parallel()
		e := newEnv(t, s.nb)
		rev := e.active()
		rr := runRecord(rev, run1, asg1)
		e.grant(rev, run1, asg1)
		next := e.propose(e.successor(rev, "next"))
		if err := e.review(credReviewer, next, intentV1); err != nil {
			t.Fatal(err)
		}
		bad := jobPinsOf(rr)
		bad.Issue++
		if _, err := e.store.OpenPinned(e.ctx(), credRunnerA, run1, 1, bad); !errors.Is(err, holdout.ErrDenied) {
			t.Fatalf("mismatched pins on a superseded revision: %v", err)
		}
		if got := reasonsOf(e.entries(), targetOpen, outcomeDenied); !slices.Equal(got, []string{reasonUnusable}) {
			t.Errorf("denied reasons = %v, want [unusable]", got)
		}
	})
	t.Run(reasonSession, func(t *testing.T) {
		t.Parallel()
		e := newEnv(t, s.nb)
		rev := e.active()
		rr := runRecord(rev, run1, asg1)
		e.grant(rev, run1, asg1)
		if _, err := e.store.OpenPinned(e.ctx(), credRunnerA, run1, 1, jobPinsOf(rr)); err != nil {
			t.Fatal(err)
		}
		g2 := e.grant(rev, run1, asg2)
		bad := jobPinsOf(rr)
		bad.Issue++
		if _, err := e.store.OpenPinned(e.ctx(), "runner-s1", run1, g2.Attempt, bad); !errors.Is(err, holdout.ErrDenied) {
			t.Fatalf("mismatched pins from the session that opened attempt 1: %v", err)
		}
		if got := reasonsOf(e.entries(), targetOpen, outcomeDenied); !slices.Equal(got, []string{reasonSession}) {
			t.Errorf("denied reasons = %v, want [session]", got)
		}
	})
}

func (s scenarios) openPinnedPinsCheckedBeforeIntentCheck(t *testing.T) { // PIP-15, SEC-10, P6
	t.Parallel()
	cases := map[string]holdout.IntentState{
		"moved on":    approved(intentV2),
		reasonPending: {Approved: intentV1, Pending: true, ScenarioIDs: []string{sc1, sc2}},
	}
	for name, st := range cases {
		t.Run(name, func(t *testing.T) {
			t.Parallel()
			e := newEnv(t, s.nb)
			rev := e.active()
			rr := runRecord(rev, run1, asg1)
			e.grant(rev, run1, asg1)
			e.intents.set(st)
			bad := jobPinsOf(rr)
			bad.CandidateSHA = "e" + bad.CandidateSHA[1:]
			before := e.intents.calls.Load()
			_, err := e.store.OpenPinned(e.ctx(), credRunnerA, run1, 1, bad)
			if err != holdout.ErrDenied { //nolint:errorlint // identity is the point: the bare sentinel
				t.Fatalf("error = %v, want the bare ErrDenied", err)
			}
			if got := reasonsOf(e.entries(), targetOpen, outcomeDenied); !slices.Equal(got, []string{reasonPins}) {
				t.Errorf("denied reasons = %v, want [pins]", got)
			}
			if n := e.intents.calls.Load(); n != before {
				t.Errorf("a pins refusal consulted the intent source %d times", n-before)
			}
			if name != "moved on" {
				return
			}
			// The refusal must not have marked the revision stale. The attempt is released, so even with the intent
			// back a faithful job is refused as released, not stale.
			e.intents.set(approved(intentV1))
			if _, err := e.store.OpenPinned(e.ctx(), credRunnerA, run1, 1, jobPinsOf(rr)); !errors.Is(err, holdout.ErrDenied) {
				t.Fatalf("OpenPinned with the right pins after a pins release = %v, want ErrDenied", err)
			}
			if got := reasonsOf(e.entries(), targetOpen, outcomeDenied); slices.Contains(got, "stale") || !slices.Contains(got, reasonReleased) {
				t.Errorf("denied reasons = %v, want no stale", got)
			}
		})
	}
}

func (s scenarios) openPinnedMismatchDoesNotBlockSuccessor(t *testing.T) { // PIP-15, INT-9
	t.Parallel()
	t.Run("pins refusal", func(t *testing.T) {
		t.Parallel()
		e := newEnv(t, s.nb)
		a := e.active()
		rr := runRecord(a, run1, asg1)
		e.grant(a, run1, asg1)
		bad := jobPinsOf(rr)
		bad.Issue++
		if _, err := e.store.OpenPinned(e.ctx(), credRunnerA, run1, 1, bad); !errors.Is(err, holdout.ErrDenied) {
			t.Fatalf("got %v", err)
		}
		next := e.propose(e.successor(a, "next"))
		if err := e.review(credReviewer, next, intentV1); err != nil {
			t.Fatalf("a refused job blocks nothing: %v", err)
		}
	})
	t.Run("matching open blocks until ReportBy", func(t *testing.T) {
		t.Parallel()
		e := newEnv(t, s.nb)
		a := e.active()
		rr := runRecord(a, run1, asg1)
		e.grant(a, run1, asg1)
		if _, err := e.store.OpenPinned(e.ctx(), credRunnerA, run1, 1, jobPinsOf(rr)); err != nil {
			t.Fatal(err)
		}
		next := e.propose(e.successor(a, "next"))
		if err := e.review(credReviewer, next, intentV1); !errors.Is(err, holdout.ErrState) {
			t.Fatalf("an opened attempt with no outcome: %v, want ErrState", err)
		}
		*e.now = e.now.Add(30 * time.Minute)
		if err := e.review(credReviewer, next, intentV1); err != nil {
			t.Fatalf("after ReportBy: %v", err)
		}
	})
}

func (s scenarios) openPinnedDeniedBeforeRead(t *testing.T) { // SEC-10, SEC-11
	t.Parallel()
	e := newEnv(t, s.nb)
	rev := e.active()
	rr := runRecord(rev, run1, asg1)
	e.grant(rev, run1, asg1)
	pins := jobPinsOf(rr)
	for _, cred := range []holdout.Credential{credCoder, credPRReviewer, "qe", credReviewer, credScheduler, credUnknown, ""} {
		before := e.backend.calls.Load()
		_, errExisting := e.store.OpenPinned(e.ctx(), cred, run1, 1, pins)
		_, errMissing := e.store.OpenPinned(e.ctx(), cred, "run-missing", 1, pins)
		if errExisting != holdout.ErrDenied || errMissing != holdout.ErrDenied { //nolint:errorlint // identity is the point: the very same sentinel
			t.Errorf("%q: errors %v and %v, want the same bare ErrDenied", cred, errExisting, errMissing)
		}
		if n := e.backend.calls.Load() - before; n != 0 {
			t.Errorf("%q: a denied caller caused %d backend calls", cred, n)
		}
	}
}

// wantPinsReleased checks the state after a pins refusal: the attempt is released with cause pins and never opened, the
// release is audited, and a faithful job can no longer open it (PIP-15, SEC-10, P6).
func wantPinsReleased(t *testing.T, e *env, rr holdout.RunRecord, filesBefore int64) {
	t.Helper()
	at := e.result(t).Attempts[0]
	// The mismatch ended the attempt early: released with cause pins, still unopened, and never openable.
	if at.Released != holdout.ReleasePins || !at.ReleasedAt.Equal(*e.now) {
		t.Errorf("attempt = %+v, want released pins at the store clock", at)
	}
	if !slices.ContainsFunc(e.entries(), func(en audit.Entry) bool {
		return en.Target == "holdout.released" && en.Attrs["cause"] == reasonPins
	}) {
		t.Error("no released audit entry with cause pins")
	}
	if _, err := e.store.OpenPinned(e.ctx(), credRunnerA, run1, 1, jobPinsOf(rr)); err != holdout.ErrDenied { //nolint:errorlint // identity is the point: the bare sentinel
		t.Fatalf("OpenPinned with the right pins after a release = %v, want the bare ErrDenied", err)
	}
	if got := reasonsOf(e.entries(), targetOpen, outcomeDenied); !slices.Equal(got, []string{reasonPins, reasonReleased}) {
		t.Errorf("denied reasons = %v, want [pins released]", got)
	}
	if n := e.backend.files.Load(); n != filesBefore {
		t.Errorf("a released attempt read private files %d times", n-filesBefore)
	}
}
