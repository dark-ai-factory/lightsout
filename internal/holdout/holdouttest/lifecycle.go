// Copyright 2026 The Lightsout Authors
// SPDX-License-Identifier: Apache-2.0

package holdouttest

import (
	"errors"
	"fmt"
	"reflect"
	"strconv"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"
	"unicode/utf8"

	"github.com/google/go-cmp/cmp"

	"github.com/elliott-davis/lightsout/internal/audit"
	"github.com/elliott-davis/lightsout/internal/forge"
	"github.com/elliott-davis/lightsout/internal/holdout"
	"github.com/elliott-davis/lightsout/internal/pathglob"
)

func (s scenarios) lifecycle(t *testing.T) { // INT-6, INT-7, INT-9, PIP-15
	t.Parallel()
	e := newEnv(t, s.nb)
	rev := e.active()

	got, err := e.store.Read(e.ctx(), "qe", suite, rev)
	if err != nil {
		t.Fatal(err)
	}
	if got.Status != holdout.StatusActive || got.Author.Principal != principalQE || len(got.Bundle.Files) != 2 {
		t.Fatalf("read: %+v", got)
	}
	if _, ierr := e.store.Read(e.ctx(), credReviewer, suite, rev); ierr != nil {
		t.Fatalf("reviewer read: %v", ierr)
	}

	g := e.grant(rev, run1, asg1)
	if g.Attempt != 1 || !g.ExpiresAt.Equal(e.now.Add(time.Hour)) {
		t.Fatalf("grant: %+v", g)
	}
	rd, err := e.store.Open(e.ctx(), credRunnerA, run1, 1)
	if err != nil {
		t.Fatal(err)
	}
	if rd.Revision() != rev || len(rd.Paths()) != 2 {
		t.Fatalf("reader: %v", rd.Paths())
	}
	f, ok := rd.File("tests/b_test.go")
	if !ok || !strings.Contains(string(f.Bytes), secret) {
		t.Fatal("reader lost file")
	}
	f.Bytes[0] = 'X' // a returned copy must not alias the store
	if f2, _ := rd.File("tests/b_test.go"); f2.Bytes[0] == 'X' {
		t.Fatal("reader aliases bytes")
	}
	if err := e.store.RecordOutcome(e.ctx(), credRunnerA, run1, 1, holdout.Outcome{Passed: true}); err != nil {
		t.Fatal(err)
	}

	// Failure -> freeze -> correction -> review -> new grant.
	g2 := e.grant(rev, run2, asg2)
	if _, err := e.store.Open(e.ctx(), credRunnerB, run2, g2.Attempt); err != nil {
		t.Fatal(err)
	}
	fail := failOut([]string{sc1})
	if err := e.store.RecordOutcome(e.ctx(), credRunnerB, run2, 1, fail); err != nil {
		t.Fatal(err)
	}
	frozen, _ := e.store.Read(e.ctx(), "qe", suite, rev)
	if frozen.Status != holdout.StatusFrozen {
		t.Fatalf("status %q, want frozen", frozen.Status)
	}
	// A frozen revision can be rerun (PIP-15).
	e.grant(rev, "run-3", "asg-3")

	corr := bundle(rev, intentV1)
	corr.Files[0].Bytes = []byte("package b // fixed " + secret)
	corr.Correction = &holdout.Correction{Replaces: rev, FailedRun: run2, Reason: reasonAssertionWrong}
	rev2 := e.propose(corr)
	if _, err := e.store.IssueGrant(e.ctx(), credScheduler, runRecord(rev2, "run-4", asg1)); !errors.Is(err, holdout.ErrState) {
		t.Fatalf("grant on unreviewed correction: %v", err)
	}
	if err := e.review(credReviewer, rev2, intentV1); err != nil {
		t.Fatal(err)
	}
	old, _ := e.store.Read(e.ctx(), "qe", suite, rev)
	if old.Status != holdout.StatusSuperseded {
		t.Fatalf("old status %q", old.Status)
	}
	e.grant(rev2, "run-5", "asg-5")

	if txt := e.auditText(); strings.Contains(txt, secret) {
		t.Fatal("audit log holds private bytes")
	}
}

func (s scenarios) sec11DeniedCallersUniformAndNoBackendRead(t *testing.T) { // SEC-11, INT-6, AGT-2
	t.Parallel()
	// Not parallel: the subtests share a backend call counter.
	e := newEnv(t, s.nb)
	rev := e.active()
	e.grant(rev, run1, asg1)
	missing := holdout.Revision("sha256:" + strings.Repeat("9", 64))

	type call struct {
		name string
		fn   func(cred holdout.Credential, r holdout.Revision) error
		// roles that may make the call; every other cred must be denied.
		allowed map[holdout.Credential]bool
	}
	calls := []call{
		{"propose", func(c holdout.Credential, _ holdout.Revision) error {
			_, err := e.store.Propose(e.ctx(), c, bundle(rev, intentV2))
			return err
		}, map[holdout.Credential]bool{"qe": true, credQE2: true}},
		{"read", func(c holdout.Credential, r holdout.Revision) error {
			_, err := e.store.Read(e.ctx(), c, suite, r)
			return err
		}, map[holdout.Credential]bool{"qe": true, credQE2: true, credReviewer: true, credRevSamePrincipal: true, credRevSameSession: true}},
		{"review", func(c holdout.Credential, r holdout.Revision) error {
			_, err := e.store.Review(e.ctx(), c, holdout.ReviewRequest{Suite: suite, Revision: r, IntentRevision: intentV1, Verdict: holdout.VerdictApprove})
			return err
		}, map[holdout.Credential]bool{credReviewer: true, credRevSamePrincipal: true, credRevSameSession: true}},
		{"leak-check", func(c holdout.Credential, r holdout.Revision) error {
			_, err := e.store.LeakCheck(e.ctx(), c, holdout.LeakRequest{Suite: suite, Revision: r})
			return err
		}, map[holdout.Credential]bool{"qe": true, credQE2: true, credReviewer: true, credRevSamePrincipal: true, credRevSameSession: true}},
		{"attest", func(c holdout.Credential, r holdout.Revision) error {
			return e.store.AttestCoverage(e.ctx(), c, holdout.CoverageRequest{Suite: suite, Revision: r})
		}, map[holdout.Credential]bool{credReviewer: true, credRevSamePrincipal: true, credRevSameSession: true}},
		{"status", func(c holdout.Credential, _ holdout.Revision) error {
			_, err := e.store.Status(e.ctx(), c, suite)
			return err
		}, map[holdout.Credential]bool{"qe": true, credQE2: true, credReviewer: true, credRevSamePrincipal: true, credRevSameSession: true, credScheduler: true}},
		{"issue-grant", func(c holdout.Credential, r holdout.Revision) error {
			_, err := e.store.IssueGrant(e.ctx(), c, runRecord(r, "run-x", asg1))
			return err
		}, map[holdout.Credential]bool{credScheduler: true}},
		{"open", func(c holdout.Credential, _ holdout.Revision) error {
			_, err := e.store.Open(e.ctx(), c, run1, 1)
			return err
		}, map[holdout.Credential]bool{credRunnerA: true, credRunnerB: true, credRunnerOther: true}},
		{"record-outcome", func(c holdout.Credential, _ holdout.Revision) error {
			return e.store.RecordOutcome(e.ctx(), c, run1, 1, holdout.Outcome{Passed: true})
		}, map[holdout.Credential]bool{credRunnerA: true, credRunnerB: true, credRunnerOther: true}},
	}
	creds := []holdout.Credential{
		credCoder, credPRReviewer, credSpec, "ci", credHuman, "no-session", credUnknown, "",
		credQEOther, credRevOther, credSchedOther, credQE8, credReviewer8, credQESibling, credScheduler, credRunnerA, credRunnerB, credRunnerOther, "qe", credQE2, credReviewer,
	}
	for _, c := range calls {
		for _, cred := range creds {
			// Denied by role or repo alone must be identical for existing and missing revisions, and read nothing.
			if c.allowed[cred] {
				continue
			}
			t.Run(c.name+"/"+string(cred), func(t *testing.T) {
				before := e.backend.calls.Load()
				errExisting := c.fn(cred, rev)
				errMissing := c.fn(cred, missing)
				if !errors.Is(errExisting, holdout.ErrDenied) {
					t.Fatalf("existing: got %v, want ErrDenied", errExisting)
				}
				if errExisting != errMissing { //nolint:errorlint // identity is the point: the very same sentinel
					t.Fatalf("errors differ: %v vs %v", errExisting, errMissing)
				}
				if errExisting.Error() != holdout.ErrDenied.Error() {
					t.Fatalf("denial carries detail: %q", errExisting)
				}
				if n := e.backend.calls.Load() - before; n != 0 {
					t.Fatalf("denied caller caused %d backend calls", n)
				}
			})
		}
	}
}

func (s scenarios) sec11RolesNotListedAreDeniedEverywhere(t *testing.T) { // SEC-11
	t.Parallel()
	e := newEnv(t, s.nb)
	rev := e.active()
	// Wrong-but-known roles (qe cannot review, reviewer cannot propose, ...).
	if _, err := e.store.Review(e.ctx(), "qe", holdout.ReviewRequest{Suite: suite, Revision: rev, IntentRevision: intentV1, Verdict: holdout.VerdictApprove}); !errors.Is(err, holdout.ErrDenied) {
		t.Errorf("QE review: %v", err)
	}
	if _, err := e.store.Propose(e.ctx(), credReviewer, bundle(rev, intentV1)); !errors.Is(err, holdout.ErrDenied) {
		t.Errorf("reviewer propose: %v", err)
	}
	if _, err := e.store.IssueGrant(e.ctx(), "qe", runRecord(rev, "r", asg1)); !errors.Is(err, holdout.ErrDenied) {
		t.Errorf("QE issue grant: %v", err)
	}
	if _, err := e.store.Open(e.ctx(), "qe", "r", 1); !errors.Is(err, holdout.ErrDenied) {
		t.Errorf("QE open: %v", err)
	}
	if _, err := e.store.Read(e.ctx(), credScheduler, suite, rev); !errors.Is(err, holdout.ErrDenied) {
		t.Errorf("scheduler read: %v", err)
	}
	if _, err := e.store.Read(e.ctx(), credRunnerA, suite, rev); !errors.Is(err, holdout.ErrDenied) {
		t.Errorf("runner read: %v", err)
	}
}

func (s scenarios) denialsAreAudited(t *testing.T) { // SEC-11
	t.Parallel()
	e := newEnv(t, s.nb)
	rev := e.active()
	_, _ = e.store.Read(e.ctx(), credCoder, suite, rev)
	_, _ = e.store.Read(e.ctx(), "bogus", suite, rev)
	txt := e.auditText()
	for _, want := range []string{targetRead, outcomeDenied, "role", "unverified"} {
		if !strings.Contains(txt, want) {
			t.Errorf("audit lacks %q", want)
		}
	}
}

func (s scenarios) runnerGrantAbuse(t *testing.T) { // INT-6, SEC-11
	t.Parallel()
	e := newEnv(t, s.nb)
	rev := e.active()
	e.grant(rev, run1, asg1)
	e.grant(rev, run2, asg2)

	denied := func(name string, cred holdout.Credential, run string, attempt int) {
		t.Helper()
		if _, err := e.store.Open(e.ctx(), cred, run, attempt); !errors.Is(err, holdout.ErrDenied) {
			t.Errorf("%s: got %v, want ErrDenied", name, err)
		}
	}
	denied("grant for another run (assignment mismatch)", credRunnerB, run1, 1)
	denied("another run, other assignment", credRunnerA, run2, 1)
	denied(nameUnknownRun, credRunnerA, "nope", 1)
	denied("runner of another repo", credRunnerOther, run1, 1)
	denied("wrong attempt number", credRunnerA, run1, 2)

	if _, err := e.store.Open(e.ctx(), credRunnerA, run1, 1); err != nil {
		t.Fatal(err)
	}
	denied(reasonReused, credRunnerA, run1, 1) // once per attempt

	// Expired.
	*e.now = e.now.Add(2 * time.Hour)
	denied(reasonExpired, credRunnerB, run2, 1)
}

func (s scenarios) fencedAttempts(t *testing.T) { // INT-6, SEC-11
	t.Parallel()
	e := newEnv(t, s.nb)
	rev := e.active()
	e.grant(rev, run1, asg1)
	if _, err := e.store.Open(e.ctx(), credRunnerA, run1, 1); err != nil {
		t.Fatal(err)
	}
	g2 := e.grant(rev, run1, asg2) // replacement attempt fences attempt 1
	if g2.Attempt != 2 {
		t.Fatalf("attempt %d", g2.Attempt)
	}
	if err := e.store.RecordOutcome(e.ctx(), credRunnerA, run1, 1, holdout.Outcome{Passed: true}); !errors.Is(err, holdout.ErrDenied) {
		t.Errorf("fenced outcome: %v", err)
	}
	if _, err := e.store.Open(e.ctx(), credRunnerA, run1, 1); !errors.Is(err, holdout.ErrDenied) {
		t.Errorf("fenced open: %v", err)
	}
	if err := e.store.RecordOutcome(e.ctx(), credRunnerB, run1, 2, holdout.Outcome{Passed: true}); !errors.Is(err, holdout.ErrDenied) {
		t.Errorf("outcome before open: %v", err)
	}
	if _, err := e.store.Open(e.ctx(), credRunnerB, run1, 2); err != nil {
		t.Fatal(err)
	}
	if err := e.store.RecordOutcome(e.ctx(), credRunnerB, run1, 2, failOut([]string{sc1})); err != nil {
		t.Fatal(err)
	}
	if err := e.store.RecordOutcome(e.ctx(), credRunnerB, run1, 2, holdout.Outcome{Passed: true}); !errors.Is(err, holdout.ErrDenied) {
		t.Errorf("second outcome: %v", err)
	}
	// A pinned run cannot change inputs for a replacement attempt.
	rr := runRecord(rev, run1, "asg-3")
	rr.CandidateSHA = strings.Repeat("d", 40)
	if _, err := e.store.IssueGrant(e.ctx(), credScheduler, rr); !errors.Is(err, holdout.ErrConflict) {
		t.Errorf("changed pin: %v", err)
	}
}

func (s scenarios) outcomeValidation(t *testing.T) { // PIP-15
	t.Parallel()
	e := newEnv(t, s.nb)
	rev := e.active()
	e.grant(rev, run1, asg1)
	if _, err := e.store.Open(e.ctx(), credRunnerA, run1, 1); err != nil {
		t.Fatal(err)
	}
	for name, o := range map[string]holdout.Outcome{
		"passed with failures": {Passed: true, FailedScenarios: []string{sc1}},
		"unknown scenario":     {FailedScenarios: []string{"SC-99"}},
	} {
		if err := e.store.RecordOutcome(e.ctx(), credRunnerA, run1, 1, o); !errors.Is(err, holdout.ErrDenied) {
			t.Errorf("%s: %v", name, err)
		}
	}
}

func (s scenarios) reviewIndependenceAndAuthority(t *testing.T) { // INT-9
	t.Parallel()
	e := newEnv(t, s.nb)
	rev := e.propose(bundle("", intentV1))
	for _, cred := range []holdout.Credential{credRevSamePrincipal, credRevSameSession} {
		if err := e.review(cred, rev, intentV1); !errors.Is(err, holdout.ErrNotIndependent) {
			t.Errorf("%s: got %v, want ErrNotIndependent", cred, err)
		}
	}
	if err := e.review(credReviewer, rev, "intent-other"); !errors.Is(err, holdout.ErrIntentMismatch) {
		t.Errorf("wrong named intent: %v", err)
	}
	if err := e.review(credReviewer, rev, intentV1); err != nil {
		t.Fatal(err)
	}
	if err := e.review(credReviewer, rev, intentV1); !errors.Is(err, holdout.ErrState) {
		t.Errorf("second review: %v", err)
	}
}

func (s scenarios) reviewRejectReturnsMismatchedIDs(t *testing.T) { // INT-9
	t.Parallel()
	e := newEnv(t, s.nb)
	rev := e.propose(bundle("", intentV1))
	res, err := e.store.Review(e.ctx(), credReviewer, holdout.ReviewRequest{
		Suite: suite, Revision: rev, IntentRevision: intentV1, Verdict: holdout.VerdictReject, Mismatched: []string{sc2, sc1, sc2}, Reason: "coverage gap",
	})
	if err != nil {
		t.Fatal(err)
	}
	if res.Status != holdout.StatusRejected || strings.Join(res.Mismatched, ",") != "SC-1,SC-2" {
		t.Fatalf("result %+v", res)
	}
	// A rejected revision reverts the head, so the next proposal starts from the same parent again.
	next := bundle("", intentV1)
	next.Files[0].Bytes = []byte("second try")
	e.propose(next)
}

func (s scenarios) reviewRejectNeedsIDs(t *testing.T) { // INT-9
	t.Parallel()
	e := newEnv(t, s.nb)
	rev := e.propose(bundle("", intentV1))
	_, err := e.store.Review(e.ctx(), credReviewer, holdout.ReviewRequest{Suite: suite, Revision: rev, IntentRevision: intentV1, Verdict: holdout.VerdictReject})
	if !errors.Is(err, holdout.ErrInvalid) {
		t.Fatalf("got %v", err)
	}
}

func (s scenarios) reviewChecksBoundScenariosAgainstApproved(t *testing.T) { // INT-9
	t.Parallel()
	e := newEnv(t, s.nb)
	e.intents.set(holdout.IntentState{Approved: intentV1, ScenarioIDs: []string{sc1, sc2, "SC-3"}})
	rev := e.propose(bundle("", intentV1))
	err := e.review(credReviewer, rev, intentV1)
	var mm *holdout.MismatchError
	if !errors.As(err, &mm) || strings.Join(mm.ScenarioIDs, ",") != "SC-3" {
		t.Fatalf("got %v", err)
	}
}

func (s scenarios) staleAndPendingIntentBlock(t *testing.T) { // INT-9, SEC-10
	t.Parallel()
	t.Run("review", func(t *testing.T) {
		t.Parallel()
		e := newEnv(t, s.nb)
		rev := e.propose(bundle("", intentV1))
		e.intents.set(holdout.IntentState{Approved: intentV1, Pending: true, ScenarioIDs: []string{sc1, sc2}})
		if err := e.review(credReviewer, rev, intentV1); !errors.Is(err, holdout.ErrIntentPending) {
			t.Errorf("pending: %v", err)
		}
		e.intents.set(approved(intentV2))
		if err := e.review(credReviewer, rev, intentV1); !errors.Is(err, holdout.ErrStaleIntent) {
			t.Errorf("stale: %v", err)
		}
	})
	t.Run("issue grant and open", func(t *testing.T) {
		t.Parallel()
		e := newEnv(t, s.nb)
		rev := e.active()
		e.grant(rev, run1, asg1)
		e.intents.set(holdout.IntentState{Approved: intentV1, Pending: true, ScenarioIDs: []string{sc1, sc2}})
		if _, err := e.store.IssueGrant(e.ctx(), credScheduler, runRecord(rev, run2, asg1)); !errors.Is(err, holdout.ErrIntentPending) {
			t.Errorf("pending grant: %v", err)
		}
		if _, err := e.store.Open(e.ctx(), credRunnerA, run1, 1); !errors.Is(err, holdout.ErrDenied) {
			t.Errorf("pending open: %v", err)
		}
		// The pending edit is withdrawn: the grant works again (not consumed by the refusal).
		e.intents.set(approved(intentV1))
		if _, err := e.store.Open(e.ctx(), credRunnerA, run1, 1); err != nil {
			t.Errorf("open after withdrawal: %v", err)
		}
	})
	t.Run("stale revision", func(t *testing.T) {
		t.Parallel()
		e := newEnv(t, s.nb)
		rev := e.active()
		e.grant(rev, run1, asg1)
		e.intents.set(approved(intentV2))
		if _, err := e.store.IssueGrant(e.ctx(), credScheduler, runRecord(rev, run2, asg1)); !errors.Is(err, holdout.ErrStaleIntent) {
			t.Errorf("stale grant: %v", err)
		}
		if _, err := e.store.Open(e.ctx(), credRunnerA, run1, 1); !errors.Is(err, holdout.ErrDenied) {
			t.Errorf("stale open: %v", err)
		}
		got, _ := e.store.Read(e.ctx(), "qe", suite, rev)
		if got.Status != holdout.StatusStale {
			t.Errorf("status %q, want stale", got.Status)
		}
		// Even if the old intent is somehow re-approved, a stale revision stays ineligible.
		e.intents.set(approved(intentV1))
		if _, err := e.store.IssueGrant(e.ctx(), credScheduler, runRecord(rev, "run-3", asg1)); !errors.Is(err, holdout.ErrState) {
			t.Errorf("stale stays stale: %v", err)
		}
		// A new revision for the new intent restores progress.
		e.intents.set(approved(intentV2))
		n := e.propose(bundle(rev, intentV2))
		if err := e.review(credReviewer, n, intentV2); err != nil {
			t.Fatal(err)
		}
	})
}

func (s scenarios) issueGrantValidation(t *testing.T) { // INT-7
	t.Parallel()
	e := newEnv(t, s.nb)
	rev := e.active()
	bad := runRecord(rev, run1, asg1)
	bad.CandidateSHA = "main"
	if _, err := e.store.IssueGrant(e.ctx(), credScheduler, bad); !errors.Is(err, holdout.ErrInvalid) {
		t.Errorf("bad sha: %v", err)
	}
	wrongIntent := runRecord(rev, "run-3", asg1)
	wrongIntent.IntentRevision = intentV2
	if _, err := e.store.IssueGrant(e.ctx(), credScheduler, wrongIntent); !errors.Is(err, holdout.ErrIntentMismatch) {
		t.Errorf("wrong intent: %v", err)
	}
	// Proposed after the checks above: a proposed head takes no grant on its parent.
	unreviewed := e.propose(bundle(rev, intentV1)) // proposed, not active
	if _, err := e.store.IssueGrant(e.ctx(), credScheduler, runRecord(unreviewed, run2, asg1)); !errors.Is(err, holdout.ErrState) {
		t.Errorf("unreviewed: %v", err)
	}
	// Open of a revision that was never made active is impossible: no grant exists.
	if _, err := e.store.Open(e.ctx(), credRunnerA, run2, 1); !errors.Is(err, holdout.ErrDenied) {
		t.Errorf("open without grant: %v", err)
	}
}

func (s scenarios) runRecordValidateSwitchFields(t *testing.T) { // PIP-3, NFR-4
	t.Parallel()
	cases := map[string]func(r *holdout.RunRecord){
		"empty key":     func(r *holdout.RunRecord) { r.SwitchKey = "" },
		"257 byte key":  func(r *holdout.RunRecord) { r.SwitchKey = strings.Repeat("k", 257) },
		"key with 0x7f": func(r *holdout.RunRecord) { r.SwitchKey = "k\x7f" },
		"empty config":  func(r *holdout.RunRecord) { r.SwitchConfig = "" },
		"oversize": func(r *holdout.RunRecord) {
			r.SwitchConfig = `"` + strings.Repeat("a", holdout.MaxSwitchConfigBytes) + `"`
		},
		"invalid JSON": func(r *holdout.RunRecord) { r.SwitchConfig = `{"v":2` },
		"control char": func(r *holdout.RunRecord) { r.SwitchConfig = "{\"v\":2,\n\"x\":1}" },
		"trailing NUL": func(r *holdout.RunRecord) { r.SwitchConfig = "{\"v\":2}\x00" },
	}
	for name, mut := range cases {
		t.Run(name, func(t *testing.T) {
			t.Parallel()
			e := newEnv(t, s.nb)
			rev := e.active()
			rr := runRecord(rev, run1, asg1)
			mut(&rr)
			if _, err := e.store.IssueGrant(e.ctx(), credScheduler, rr); !errors.Is(err, holdout.ErrInvalid) {
				t.Errorf("error = %v, want ErrInvalid", err)
			}
		})
	}
	t.Run("a 256-byte key", func(t *testing.T) {
		e := newEnv(t, s.nb)
		rev := e.active()
		rr := runRecord(rev, "run-ok", asg1)
		rr.SwitchKey = strings.Repeat("k", 256)
		if _, err := e.store.IssueGrant(e.ctx(), credScheduler, rr); err != nil {
			t.Errorf("a 256-byte key: %v", err)
		}
	})
}

func (s scenarios) issueGrantPersistsSwitchKeyAndCanonicalConfig(t *testing.T) { // PIP-3, NFR-4
	t.Parallel()
	e := newEnv(t, s.nb)
	rev := e.active()
	rr := runRecord(rev, run1, asg1)
	e.grant(rev, run1, asg1)
	got := e.result(t).Record
	if got.SwitchKey != rr.SwitchKey || got.SwitchConfig != rr.SwitchConfig {
		t.Errorf("record = key %q config %q, want key %q config %q", got.SwitchKey, got.SwitchConfig, rr.SwitchKey, rr.SwitchConfig)
	}
	txt := e.auditText()
	if !strings.Contains(txt, rr.SwitchKey) {
		t.Error("the audit does not name the switch key")
	}
	if strings.Contains(txt, rr.SwitchConfig) || strings.Contains(txt, "flag_set") {
		t.Error("the audit carries the config text")
	}
	for name, mut := range map[string]func(*holdout.RunRecord){
		"key":    func(r *holdout.RunRecord) { r.SwitchKey = "feature-b" },
		"config": func(r *holdout.RunRecord) { r.SwitchConfig = `{"v":2}` },
	} {
		bad := runRecord(rev, run1, "asg-"+name)
		mut(&bad)
		if _, err := e.store.IssueGrant(e.ctx(), credScheduler, bad); !errors.Is(err, holdout.ErrConflict) {
			t.Errorf("retry with another %s: %v", name, err)
		}
	}
}

func (s scenarios) proposeCAS(t *testing.T) { // INT-7
	t.Parallel()
	e := newEnv(t, s.nb)
	rev := e.active()
	b := bundle(rev, intentV1)
	b.Files[0].Bytes = []byte("v2")
	e.propose(b)
	c := bundle(rev, intentV1) // old parent, different content
	c.Files[0].Bytes = []byte("v3")
	if _, err := e.store.Propose(e.ctx(), credQE2, c); !errors.Is(err, holdout.ErrConflict) {
		t.Errorf("old parent: %v", err)
	}
	if _, err := e.store.Propose(e.ctx(), "qe", b); !errors.Is(err, holdout.ErrConflict) {
		t.Errorf("duplicate: %v", err)
	}
	// The head awaits review, so a proposal on top of it is refused too.
	d := bundle(b.Revision(), intentV1)
	d.Files[0].Bytes = []byte("v4")
	if _, err := e.store.Propose(e.ctx(), "qe", d); !errors.Is(err, holdout.ErrState) {
		t.Errorf("on top of pending head: %v", err)
	}
}

func (s scenarios) proposeValidation(t *testing.T) { // INT-6
	t.Parallel()
	e := newEnv(t, s.nb)
	tests := map[string]func(*holdout.Bundle){
		"no scenarios":       func(b *holdout.Bundle) { b.Scenarios = nil },
		"duplicate scenario": func(b *holdout.Bundle) { b.Scenarios[1].ScenarioID = b.Scenarios[0].ScenarioID },
		"duplicate case":     func(b *holdout.Bundle) { b.Scenarios[0].Private = []string{b.Scenarios[0].Entry} },
		"path traversal":     func(b *holdout.Bundle) { b.Files[0].Path = "../x" },
		"absolute path":      func(b *holdout.Bundle) { b.Files[0].Path = "/etc/x" },
		"wildcard path":      func(b *holdout.Bundle) { b.Files[0].Path = "a/*.go" },
		"duplicate path":     func(b *holdout.Bundle) { b.Files[1].Path = b.Files[0].Path },
		"bad mode":           func(b *holdout.Bundle) { b.Files[0].Mode = 0o777 },
		"bad kind":           func(b *holdout.Bundle) { b.Files[0].Kind = "x" },
		"file too large":     func(b *holdout.Bundle) { b.Files[0].Bytes = make([]byte, holdout.MaxFileBytes+1) },
		"too many files":     func(b *holdout.Bundle) { b.Files = make([]holdout.File, holdout.MaxFiles+1) },
		"empty intent":       func(b *holdout.Bundle) { b.IntentRevision = "" },
		"correction no parent": func(b *holdout.Bundle) {
			b.Correction = &holdout.Correction{Replaces: holdout.Revision("sha256:" + strings.Repeat("1", 64)), FailedRun: "r", Reason: "x"}
		},
	}
	for name, mut := range tests {
		// Sequential: the subtests share the holder's backend, and a backend holder must not wait on parallel subtests (see Run).
		t.Run(name, func(t *testing.T) {
			b := bundle("", intentV1)
			mut(&b)
			if _, err := e.store.Propose(e.ctx(), "qe", b); !errors.Is(err, holdout.ErrInvalid) {
				t.Fatalf("got %v, want ErrInvalid", err)
			}
		})
	}
	// Bundles for another repo are denied, not invalid.
	b := bundle("", intentV1)
	b.Suite.Repo = otherRepo
	if _, err := e.store.Propose(e.ctx(), "qe", b); !errors.Is(err, holdout.ErrDenied) {
		t.Errorf("foreign repo: %v", err)
	}
}

func (s scenarios) freezeAndCorrection(t *testing.T) { // INT-9, PIP-15
	t.Parallel()
	e := newEnv(t, s.nb)
	rev := e.active()
	e.grant(rev, run1, asg1)
	if _, err := e.store.Open(e.ctx(), credRunnerA, run1, 1); err != nil {
		t.Fatal(err)
	}
	if err := e.store.RecordOutcome(e.ctx(), credRunnerA, run1, 1, failOut([]string{sc2})); err != nil {
		t.Fatal(err)
	}

	plain := bundle(rev, intentV1)
	plain.Files[0].Bytes = []byte("tweak")
	if _, err := e.store.Propose(e.ctx(), "qe", plain); !errors.Is(err, holdout.ErrFrozen) {
		t.Fatalf("plain successor of frozen: %v", err)
	}

	// Another suite's failed run, and an unknown run, are refused.
	otherSuite := holdout.SuiteID{Repo: repo, Issue: 8}
	foreign := bundle("", intentV1)
	foreign.Suite = otherSuite
	foreignRev, perr := e.store.Propose(e.ctx(), credQE8, foreign)
	if perr != nil {
		t.Fatal(perr)
	}
	if _, err := e.store.Review(e.ctx(), credReviewer8, holdout.ReviewRequest{Suite: otherSuite, Revision: foreignRev, IntentRevision: intentV1, Verdict: holdout.VerdictApprove}); err != nil {
		t.Fatal(err)
	}
	rr := runRecord(foreignRev, "run-foreign", "asg-9")
	rr.Suite = otherSuite
	if _, err := e.store.IssueGrant(e.ctx(), credScheduler, rr); err != nil {
		t.Fatal(err)
	}
	if _, err := e.store.Open(e.ctx(), "runner:asg-9", "run-foreign", 1); err != nil {
		t.Fatal(err)
	}
	if err := e.store.RecordOutcome(e.ctx(), "runner:asg-9", "run-foreign", 1, failOut([]string{sc1})); err != nil {
		t.Fatal(err)
	}
	for name, failedRun := range map[string]string{"another suite's run": "run-foreign", nameUnknownRun: "run-none"} {
		c := plain
		c.Correction = &holdout.Correction{Replaces: rev, FailedRun: failedRun, Reason: correctionReason}
		if _, err := e.store.Propose(e.ctx(), "qe", c); !errors.Is(err, holdout.ErrBadCorrection) {
			t.Errorf("%s: %v", name, err)
		}
	}

	// Another revision's failure: run on a second revision of this suite cannot unlock the first.
	// (Simulated by citing a revision that is not the frozen head.)
	c := plain
	c.Correction = &holdout.Correction{Replaces: holdout.Revision("sha256:" + strings.Repeat("7", 64)), FailedRun: run1, Reason: correctionReason}
	if _, err := e.store.Propose(e.ctx(), "qe", c); !errors.Is(err, holdout.ErrInvalid) {
		t.Errorf("replaces non-parent: %v", err)
	}

	// A correction of a revision that never failed is refused.
	// The good correction goes through but needs its own review.
	good := plain
	good.Correction = &holdout.Correction{Replaces: rev, FailedRun: run1, Reason: correctionReason}
	grev, err := e.store.Propose(e.ctx(), "qe", good)
	if err != nil {
		t.Fatal(err)
	}
	if err := e.review(credRevSamePrincipal, grev, intentV1); !errors.Is(err, holdout.ErrNotIndependent) {
		t.Errorf("author principal reviewing own correction: %v", err)
	}
}

func (s scenarios) correctionOfUnfrozenRevisionRefused(t *testing.T) { // INT-9
	t.Parallel()
	e := newEnv(t, s.nb)
	rev := e.active()
	c := bundle(rev, intentV1)
	c.Files[0].Bytes = []byte("tweak")
	c.Correction = &holdout.Correction{Replaces: rev, FailedRun: run1, Reason: correctionReason}
	if _, err := e.store.Propose(e.ctx(), "qe", c); !errors.Is(err, holdout.ErrBadCorrection) {
		t.Fatalf("got %v", err)
	}
}

func (s scenarios) frozenStaysFrozenAfterIntentChange(t *testing.T) { // INT-9, PIP-15
	t.Parallel()
	e := newEnv(t, s.nb)
	rev := e.active()
	e.grant(rev, run1, asg1)
	if _, err := e.store.Open(e.ctx(), credRunnerA, run1, 1); err != nil {
		t.Fatal(err)
	}
	if err := e.store.RecordOutcome(e.ctx(), credRunnerA, run1, 1, failOut([]string{sc1})); err != nil {
		t.Fatal(err)
	}
	e.intents.set(approved(intentV2))
	next := bundle(rev, intentV2)
	if _, err := e.store.Propose(e.ctx(), "qe", next); !errors.Is(err, holdout.ErrFrozen) {
		t.Fatalf("got %v", err)
	}
}

func (s scenarios) leakCheck(t *testing.T) { // INT-7
	t.Parallel()
	e := newEnv(t, s.nb)
	rev := e.active()
	got, err := e.store.Read(e.ctx(), "qe", suite, rev)
	if err != nil {
		t.Fatal(err)
	}
	var fixture holdout.File
	for i := range got.Bundle.Files {
		if f := got.Bundle.Files[i]; f.Kind == holdout.KindFixture {
			fixture = f
		}
	}
	digest := sha256Hex(fixture.Bytes)
	rep, err := e.store.LeakCheck(e.ctx(), "qe", holdout.LeakRequest{
		Suite: suite, Revision: rev,
		Files: []holdout.PublicFile{
			{Path: "e2e/copied_test.go", Bytes: got.Bundle.Files[1].Bytes},
			{Path: "e2e/ok_test.go", Bytes: []byte("package e2e // public")},
			{Path: "e2e/empty.txt"},
		},
		Digests: []holdout.PublicDigest{{Path: "e2e/data.bin", SHA256: digest}, {Path: "e2e/other.bin", SHA256: strings.Repeat("0", 64)}},
	})
	if err != nil {
		t.Fatal(err)
	}
	var paths []string
	for _, f := range rep.Findings {
		paths = append(paths, f.Path+":"+string(f.Kind))
	}
	want := "e2e/copied_test.go:file-copy,e2e/data.bin:fixture-digest"
	if strings.Join(paths, ",") != want {
		t.Fatalf("findings %v, want %s", paths, want)
	}
	if strings.Contains(fmt.Sprintf("%+v", rep), secret) {
		t.Fatal("report contains private text")
	}
	clean, err := e.store.LeakCheck(e.ctx(), "qe", holdout.LeakRequest{
		Suite: suite, Revision: rev,
		Files: []holdout.PublicFile{{Path: publicFile, Bytes: []byte("package a")}},
	})
	if err != nil || !clean.Clean() {
		t.Fatalf("clean: %v %+v", err, clean)
	}
	if _, err := e.store.LeakCheck(e.ctx(), "qe", holdout.LeakRequest{
		Suite: suite, Revision: rev,
		Files: []holdout.PublicFile{{Path: "../x"}},
	}); !errors.Is(err, holdout.ErrInvalid) {
		t.Errorf("bad path: %v", err)
	}
	if _, err := e.store.LeakCheck(e.ctx(), "qe", holdout.LeakRequest{Suite: suite, Revision: holdout.Revision("sha256:" + strings.Repeat("9", 64))}); !errors.Is(err, holdout.ErrNotFound) {
		t.Errorf("missing: %v", err)
	}
}

func (s scenarios) attestCoverage(t *testing.T) { // INT-7
	t.Parallel()
	e := newEnv(t, s.nb)
	rev := e.active()
	req := holdout.CoverageRequest{Suite: suite, Revision: rev, Disclosed: []string{caseA}}
	if err := e.store.AttestCoverage(e.ctx(), credReviewer, req); err != nil {
		t.Fatal(err)
	}
	req.Disclosed = []string{caseA, caseB, "case-b2"} // SC-2 has nothing left
	var ce *holdout.CoverageError
	if err := e.store.AttestCoverage(e.ctx(), credReviewer, req); !errors.As(err, &ce) || strings.Join(ce.ScenarioIDs, ",") != sc2 {
		t.Errorf("got %v", err)
	}
	req.Disclosed = []string{caseA, "nonexistent"}
	if err := e.store.AttestCoverage(e.ctx(), credReviewer, req); !errors.Is(err, holdout.ErrInvalid) {
		t.Errorf("unknown case: %v", err)
	}
	req.Disclosed = []string{caseA, caseA2}
	if err := e.store.AttestCoverage(e.ctx(), credReviewer, req); err != nil {
		t.Errorf("superset: %v", err)
	}
	e.intents.set(approved(intentV2))
	if err := e.store.AttestCoverage(e.ctx(), credReviewer, req); !errors.Is(err, holdout.ErrStaleIntent) {
		t.Errorf("stale: %v", err)
	}
}

func (s scenarios) failedAuditReleasesNothing(t *testing.T) { // AGT-2, INT-6
	t.Parallel()
	e := newEnv(t, s.nb)
	rev := e.active()
	e.grant(rev, run1, asg1)
	e.audit.fail.Store(true)

	got, err := e.store.Read(e.ctx(), "qe", suite, rev)
	if !errors.Is(err, holdout.ErrAudit) || got.Bundle.Files != nil || got.Revision != "" {
		t.Errorf("read released data: %v %+v", err, got)
	}
	rd, err := e.store.Open(e.ctx(), credRunnerA, run1, 1)
	if !errors.Is(err, holdout.ErrAudit) || rd != nil {
		t.Errorf("open released a reader: %v", err)
	}
	if rep, err := e.store.LeakCheck(e.ctx(), "qe", holdout.LeakRequest{Suite: suite, Revision: rev}); !errors.Is(err, holdout.ErrAudit) || len(rep.Findings) != 0 {
		t.Errorf("leak check: %v", err)
	}
	if _, err := e.store.Propose(e.ctx(), "qe", bundle(rev, intentV1)); !errors.Is(err, holdout.ErrAudit) {
		t.Errorf("propose: %v", err)
	}

	// Nothing changed: the grant was not consumed, and no revision was stored.
	e.audit.fail.Store(false)
	if _, err := e.store.Open(e.ctx(), credRunnerA, run1, 1); err != nil {
		t.Errorf("grant consumed by failed audit: %v", err)
	}
	if _, err := e.store.Propose(e.ctx(), "qe", bundle(rev, intentV1)); err != nil {
		t.Errorf("head moved by failed propose: %v", err)
	}
}

func (s scenarios) auditEntriesHoldNoPrivateBytes(t *testing.T) { // AGT-2
	t.Parallel()
	e := newEnv(t, s.nb)
	rev := e.active()
	e.grant(rev, run1, asg1)
	_, _ = e.store.Open(e.ctx(), credRunnerA, run1, 1)
	_, _ = e.store.LeakCheck(e.ctx(), "qe", holdout.LeakRequest{Suite: suite, Revision: rev, Files: []holdout.PublicFile{{Path: publicFile, Bytes: []byte(secret)}}})
	txt := e.auditText()
	if strings.Contains(txt, secret) || strings.Contains(txt, "b_test.go") {
		t.Fatal("audit log holds private data")
	}
	for _, want := range []string{"holdout.propose", "holdout.review", "holdout.issue-grant", targetOpen, targetLeakCheck} {
		if !strings.Contains(txt, want) {
			t.Errorf("audit lacks %s", want)
		}
	}
}

func (s scenarios) concurrentOpenSucceedsOnce(t *testing.T) { // INT-6
	t.Parallel()
	e := newEnv(t, s.nb)
	rev := e.active()
	e.grant(rev, run1, asg1)
	var ok atomic.Int64
	var wg sync.WaitGroup
	for range 8 {
		wg.Add(1)
		go func() {
			defer wg.Done()
			if _, err := e.store.Open(e.ctx(), credRunnerA, run1, 1); err == nil {
				ok.Add(1)
			}
		}()
	}
	wg.Wait()
	if ok.Load() != 1 {
		t.Fatalf("%d opens succeeded, want 1", ok.Load())
	}
}

func (s scenarios) concurrentProposeForksNothing(t *testing.T) { // INT-7
	t.Parallel()
	e := newEnv(t, s.nb)
	rev := e.active()
	var ok atomic.Int64
	var wg sync.WaitGroup
	for i := range 8 {
		wg.Add(1)
		go func() {
			defer wg.Done()
			b := bundle(rev, intentV1)
			b.Files[0].Bytes = fmt.Appendf(nil, "v%d", i)
			if _, err := e.store.Propose(e.ctx(), "qe", b); err == nil {
				ok.Add(1)
			}
		}()
	}
	wg.Wait()
	if ok.Load() != 1 {
		t.Fatalf("%d proposals won, want 1", ok.Load())
	}
}

func (s scenarios) openReaderCarriesRunPins(t *testing.T) { // PIP-3, SEC-10
	t.Parallel()
	e := newEnv(t, s.nb)
	rev := e.active()
	rr := runRecord(rev, run1, asg1)
	e.grant(rev, run1, asg1)
	want := holdout.RunPins{
		RunID: rr.RunID, Suite: rr.Suite, SuiteRevision: rev, IntentRevision: rr.IntentRevision,
		CandidateSHA: rr.CandidateSHA, ArtifactDigest: rr.ArtifactDigest, SwitchConfigDigest: rr.SwitchConfigDigest,
		SwitchKey: rr.SwitchKey, SwitchConfig: rr.SwitchConfig,
	}
	opened := *e.now
	rd1, err := e.store.Open(e.ctx(), credRunnerA, run1, 1)
	if err != nil {
		t.Fatal(err)
	}
	if diff := cmp.Diff(want, rd1.Pins()); diff != "" {
		t.Errorf("attempt 1 pins (-want +got):\n%s", diff)
	}
	if got, wantBy := rd1.ReportBy(), opened.Add(30*time.Minute); !got.Equal(wantBy) {
		t.Errorf("ReportBy = %v, want %v", got, wantBy)
	}
	// Attempt 2 is granted with another assignment: the pins stay the run's own.
	e.grant(rev, run1, asg2)
	rd2, err := e.store.Open(e.ctx(), credRunnerB, run1, 2)
	if err != nil {
		t.Fatal(err)
	}
	if diff := cmp.Diff(want, rd2.Pins()); diff != "" {
		t.Errorf("attempt 2 pins (-want +got):\n%s", diff)
	}
	if _, ok := reflect.TypeFor[holdout.RunPins]().FieldByName("Assignment"); ok {
		t.Error("RunPins has an Assignment field")
	}
}

// TestPropose_PathBoundMatchesStorable pins pathglob's path limit to holdout.MaxPathBytes: a path one byte past it is
// refused by Bundle validation, and one of exactly MaxPathBytes passes it, so every accepted path fits a blob row. // SEC-1, INT-6
func (s scenarios) proposePathBoundMatchesStorable(t *testing.T) {
	t.Parallel()
	e := newEnv(t, s.nb)
	seg := strings.Repeat("a", 99) + "/"
	long := strings.Repeat(seg, holdout.MaxPathBytes/len(seg)) + strings.Repeat("a", holdout.MaxPathBytes%len(seg)+1) // MaxPathBytes+1 bytes
	if len(long) != holdout.MaxPathBytes+1 {
		t.Fatalf("test path is %d bytes", len(long))
	}
	// Pin pathglob itself, not only Propose: CheckStorableFiles also refuses the long path, so a raised pathglob limit
	// would otherwise go unnoticed.
	if err := pathglob.ValidatePath(long); !errors.Is(err, pathglob.ErrInvalidPath) {
		t.Fatalf("pathglob.ValidatePath of MaxPathBytes+1: got %v, want ErrInvalidPath", err)
	}
	if err := pathglob.ValidatePath(long[:holdout.MaxPathBytes]); err != nil {
		t.Fatalf("pathglob.ValidatePath of MaxPathBytes: %v", err)
	}
	b := bundle("", intentV1)
	b.Files[0].Path = long
	if _, err := e.store.Propose(e.ctx(), "qe", b); !errors.Is(err, holdout.ErrInvalid) {
		t.Fatalf("a path of MaxPathBytes+1: got %v, want ErrInvalid", err)
	}
	b = bundle("", intentV1)
	b.Files[0].Path = long[:holdout.MaxPathBytes]
	if len(b.Files[0].Path) != holdout.MaxPathBytes {
		t.Fatalf("test path is %d bytes", len(b.Files[0].Path))
	}
	if _, err := e.store.Propose(e.ctx(), "qe", b); err != nil {
		t.Fatalf("a path of MaxPathBytes: %v", err)
	}
}

// sec11UnauditableRepoDenialIsAudited checks that a denied call about a suite whose repo the audit log cannot name
// (invalid UTF-8, or a control character) still leaves an entry, under the install subject, and that the hostile
// bytes never reach the entry.
func (s scenarios) sec11UnauditableRepoDenialIsAudited(t *testing.T) { // SEC-11, NFR-4
	t.Parallel()
	// Not parallel inside: the subtests share a backend call counter.
	e := newEnv(t, s.nb)
	rev := e.active()
	install := installSubject()

	ops := unauditableRepoOps(e, rev)

	for _, r := range []forge.RepoID{"github:1\xff", "github:1\x01"} {
		hostile := holdout.SuiteID{Repo: r, Issue: 1}
		for _, o := range ops {
			t.Run(fmt.Sprintf("%s/%q", o.target, string(r)), func(t *testing.T) {
				e.checkUnauditableDenial(t, o, credUnknown, hostile, reasonUnverified, unverifiedActor, install)
				e.checkUnauditableDenial(t, o, o.good, hostile, "repo", audit.Actor{Kind: audit.ActorAgent, ID: o.goodPrincipal}, install)
				if r == badRepo {
					e.checkUnauditableDenial(t, o, o.bad, hostile, reasonUnverified, unverifiedActor, install)
				}
			})
		}
	}
	t.Run("coder role", func(t *testing.T) { // SEC-11
		// A coder may not touch a private fixture, and the audit log cannot name the repo it asked about.
		for _, r := range []forge.RepoID{"github:1\xff", "github:1\x01"} {
			hostile := holdout.SuiteID{Repo: r, Issue: 1}
			for _, o := range ops {
				e.checkUnauditableDenial(t, o, credCoder, hostile, "role", audit.Actor{Kind: audit.ActorAgent, ID: roleCoder}, install)
			}
		}
	})
	t.Run("bad template version", func(t *testing.T) {
		// The suite is fine, but a denied caller drives no read, so the entry has no bound node: it is the install
		// subject with the claimed suite in the suite attribute. The workload's template version never reaches it.
		e.checkUnauditableDenial(t, ops[0], credQEBadTemplate, suite, reasonUnverified, unverifiedActor, install)
	})
}

// unauditableRepoOp is one store call the SEC-11 scenario makes about a suite it names in the request.
type unauditableRepoOp struct {
	target string
	// call makes the call on hostile (the suite named in the request) as cred.
	call func(cred holdout.Credential, hostile holdout.SuiteID) error
	// good is an in-role credential for a repo other than the hostile one; bad is the in-role credential whose
	// workload repo is badRepo.
	good, bad holdout.Credential
	// goodPrincipal is the principal of the good credential's workload.
	goodPrincipal string
}

// unauditableRepoOps lists the seven calls that audit a denial, with an in-role credential for another repo and one for
// the unauditable repo.
func unauditableRepoOps(e *env, rev holdout.Revision) []unauditableRepoOp {
	return []unauditableRepoOp{
		{targetRead, func(c holdout.Credential, h holdout.SuiteID) error {
			_, err := e.store.Read(e.ctx(), c, h, rev)
			return err
		}, "qe", credQEBadRepo, principalQE},
		{targetStatus, func(c holdout.Credential, h holdout.SuiteID) error {
			_, err := e.store.Status(e.ctx(), c, h)
			return err
		}, "qe", credQEBadRepo, principalQE},
		{targetPropose, func(c holdout.Credential, h holdout.SuiteID) error {
			b := bundle(rev, intentV2)
			b.Suite = h
			_, err := e.store.Propose(e.ctx(), c, b)
			return err
		}, "qe", credQEBadRepo, principalQE},
		{targetReview, func(c holdout.Credential, h holdout.SuiteID) error {
			_, err := e.store.Review(e.ctx(), c, holdout.ReviewRequest{Suite: h, Revision: rev, IntentRevision: intentV1, Verdict: holdout.VerdictApprove})
			return err
		}, credReviewer, credReviewerBadRepo, principalReviewer},
		{targetLeakCheck, func(c holdout.Credential, h holdout.SuiteID) error {
			_, err := e.store.LeakCheck(e.ctx(), c, holdout.LeakRequest{Suite: h, Revision: rev})
			return err
		}, "qe", credQEBadRepo, principalQE},
		{"holdout.attest-coverage", func(c holdout.Credential, h holdout.SuiteID) error {
			return e.store.AttestCoverage(e.ctx(), c, holdout.CoverageRequest{Suite: h, Revision: rev})
		}, credReviewer, credReviewerBadRepo, principalReviewer},
		{targetIssueGrant, func(c holdout.Credential, h holdout.SuiteID) error {
			r := runRecord(rev, "run-bad", asg1)
			r.Suite = h
			_, err := e.store.IssueGrant(e.ctx(), c, r)
			return err
		}, credScheduler, credSchedulerBadRepo, principalSched},
	}
}

// reasonUnverified is the decision reason for a caller whose credential does not verify to a valid workload.
const reasonUnverified = "unverified"

// unverifiedActor is the actor of an entry for a caller that did not verify.
var unverifiedActor = audit.Actor{Kind: audit.ActorExternal, ID: reasonUnverified}

// checkUnauditableDenial makes one call and asserts it was denied uniformly, read nothing, and left exactly one
// denied entry with the want subject, reason and actor, free of invalid UTF-8.
func (e *env) checkUnauditableDenial(t *testing.T, o unauditableRepoOp, cred holdout.Credential, hostile holdout.SuiteID, wantReason string, wantActor audit.Actor, want audit.Subject) {
	t.Helper()
	install := installSubject()
	before := e.backend.calls.Load()
	issuesBefore := e.issues.Calls()
	n := len(deniedFor(e.entries(), o.target))
	err := o.call(cred, hostile)
	if !errors.Is(err, holdout.ErrDenied) {
		t.Fatalf("got %v, want ErrDenied", err)
	}
	if err.Error() != holdout.ErrDenied.Error() {
		t.Fatalf("denial carries detail: %q", err)
	}
	if c := e.backend.calls.Load() - before; c != 0 {
		t.Fatalf("denied caller caused %d backend calls", c)
	}
	if c := e.issues.Calls() - issuesBefore; c != 0 {
		t.Fatalf("denied caller caused %d issue lookups", c)
	}
	got := deniedFor(e.entries(), o.target)
	if len(got) != n+1 {
		t.Fatalf("denied entries for %s: got %d, want %d", o.target, len(got), n+1)
	}
	en := got[len(got)-1]
	if diff := cmp.Diff(want, en.Subject); diff != "" {
		t.Errorf("subject (-want +got):\n%s", diff)
	}
	if en.Decision == nil || en.Decision.Reason != wantReason {
		t.Errorf("decision = %+v, want reason %q", en.Decision, wantReason)
	}
	if diff := cmp.Diff(wantActor, en.Actor); diff != "" {
		t.Errorf("actor (-want +got):\n%s", diff)
	}
	// The claimed suite is named only when it is a valid one, so hostile bytes never reach the entry (SEC-11).
	gotSuite, hasSuite := en.Attrs["suite"]
	switch wantSuite := strconv.QuoteToASCII(hostile.String()); {
	case validSuiteText(hostile) && (!hasSuite || gotSuite != wantSuite):
		t.Errorf("suite attr = %q (present %v), want %q", gotSuite, hasSuite, wantSuite)
	case !validSuiteText(hostile) && hasSuite:
		t.Errorf("suite attr = %q for an unauditable suite, want none", gotSuite)
	}
	for _, f := range entryStrings(en.Record) {
		if !utf8.ValidString(f) {
			t.Errorf("entry carries invalid UTF-8: %q", f)
		}
		if want == install && !validSuiteText(hostile) && strings.Contains(f, string(hostile.Repo)) {
			t.Errorf("entry carries the hostile repo: %q", f)
		}
	}
}

// entryStrings returns every raw string of r. Formatting the entry would not do: its String method quotes every value,
// which hides invalid UTF-8 and hostile bytes.
func entryStrings(r audit.Record) []string {
	out := []string{
		string(r.Actor.Kind), r.Actor.ID, r.Actor.Display, r.TemplateVersion,
		string(r.Subject.Kind), r.Subject.Repo, r.Subject.ID,
		string(r.Action), r.Target, r.Outcome,
	}
	if d := r.Decision; d != nil {
		out = append(out, d.Operation, d.Role, d.Revision, string(d.Verdict), d.Reason)
	}
	if l := r.Link; l != nil {
		out = append(out, string(l.Kind), l.Repo, l.ID)
	}
	for k, v := range r.Attrs {
		out = append(out, k, v)
	}
	return out
}

// validSuiteText reports whether s names a suite the store accepts in an audit entry: a repo of valid text and a
// positive issue number.
func validSuiteText(s holdout.SuiteID) bool {
	r := string(s.Repo)
	if r == "" || len(r) > 256 || !utf8.ValidString(r) || s.Issue <= 0 {
		return false
	}
	for _, c := range r {
		if c < 0x20 || c == 0x7f {
			return false
		}
	}
	return true
}

// checkNoIssueSubject asserts that no entry for target names an issue and that each names the claimed suite in the
// suite attribute. It is for calls whose backend failed before the suite's state was read, so no node was known.
func (e *env) checkNoIssueSubject(t *testing.T, target string) {
	t.Helper()
	entries := e.entries()
	for i := range entries {
		if entries[i].Target != target {
			continue
		}
		if entries[i].Subject.Kind == audit.SubjectIssue {
			t.Errorf("%s entry has the issue subject %+v without a node", target, entries[i].Subject)
		}
		if entries[i].Attrs["suite"] == "" {
			t.Errorf("%s entry does not name the claimed suite: %+v", target, entries[i].Attrs)
		}
	}
}

// installSubject is the subject of an entry that cannot name a suite.
func installSubject() audit.Subject {
	return audit.Subject{Kind: audit.SubjectInstall, ID: "holdout"}
}
