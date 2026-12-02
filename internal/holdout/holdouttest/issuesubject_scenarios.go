// Copyright 2026 The Lightsout Authors
// SPDX-License-Identifier: Apache-2.0

package holdouttest

import (
	"errors"
	"strconv"
	"strings"
	"testing"
	"time"
	"unicode/utf8"

	"github.com/google/go-cmp/cmp"

	"github.com/elliott-davis/lightsout/internal/audit"
	"github.com/elliott-davis/lightsout/internal/holdout"
)

const (
	targetAttest         = "holdout.attest-coverage"
	targetRecordOutcome  = "holdout.record-outcome"
	targetReleaseAttempt = "holdout.release-attempt"
	targetSettle         = "holdout.settle-run"
	targetRunResultOp    = "holdout.run-result"
	targetReleased       = "holdout.released"
	reasonIssueGone      = "issue-unavailable"
)

// issueSubject is the subject every issue entry of s must carry: the issue by its node ID, never its number (NFR-4, AGT-6).
func issueSubject(s holdout.SuiteID) audit.Subject {
	return audit.Subject{Kind: audit.SubjectIssue, Repo: string(s.Repo), ID: NodeOf(s)}
}

// storedState returns the suite's stored state, read from the harness backend itself (not counted).
func (e *env) storedState() holdout.State {
	e.t.Helper()
	var got holdout.State
	if err := e.raw.View(e.ctx(), suite, func(st *holdout.State, _ holdout.ReadTx) error {
		got = st.Clone()
		return nil
	}); err != nil {
		e.t.Fatal(err)
	}
	return got
}

// entriesOf returns the entries for target with the given outcome, in order.
func (e *env) entriesOf(target, outcome string) []audit.Entry {
	var out []audit.Entry
	all := e.entries()
	for i := range all {
		if all[i].Target == target && all[i].Outcome == outcome {
			out = append(out, all[i])
		}
	}
	return out
}

// wantSubjects fails unless every ok entry for target names the issue by node, and there is at least one.
func (e *env) wantSubjects(t *testing.T, target string) {
	t.Helper()
	e.wantSubjectsOutcome(t, target, outcomeOK, 1)
}

// wantSubjectsOutcome is wantSubjects for entries with another outcome ("abandoned" for an abandonment).
func (e *env) wantSubjectsOutcome(t *testing.T, target, outcome string, minimum int) {
	t.Helper()
	got := e.entriesOf(target, outcome)
	if len(got) < minimum {
		t.Errorf("%s: %d ok entries, want at least %d", target, len(got), minimum)
	}
	for i := range got {
		if diff := cmp.Diff(issueSubject(suite), got[i].Subject); diff != "" {
			t.Errorf("%s ok entry subject (-want +got):\n%s", target, diff)
		}
	}
}

// IssueSubjectIsNode: every issue entry of a whole lifecycle carries the issue's node ID, never its number.
func (s scenarios) issueSubjectIsNode(t *testing.T) { // NFR-4, AGT-6
	t.Parallel()
	e := newEnv(t, s.nb)
	ctx := e.ctx()
	must := func(what string, err error) {
		t.Helper()
		if err != nil {
			t.Fatalf("%s: %v", what, err)
		}
	}
	rev := e.active()
	must("attest", e.store.AttestCoverage(ctx, credReviewer, holdout.CoverageRequest{Suite: suite, Revision: rev}))
	_, err := e.store.LeakCheck(ctx, "qe", holdout.LeakRequest{
		Suite: suite, Revision: rev, Files: []holdout.PublicFile{{Path: publicFile, Bytes: []byte("package a")}},
	})
	must("leak check", err)
	_, err = e.store.Read(ctx, "qe", suite, rev)
	must("read", err)
	_, err = e.store.Status(ctx, credScheduler, suite)
	must("status", err)

	e.grant(rev, run1, asg1)
	_, err = e.store.Open(ctx, credRunnerA, run1, 1)
	must("open", err)
	must("record outcome", e.store.RecordOutcome(ctx, credRunnerA, run1, 1, holdout.Outcome{Passed: true}))

	rr := runRecord(rev, run2, asg2)
	e.grant(rev, run2, asg2)
	_, err = e.store.OpenPinned(ctx, credRunnerB, run2, 1, jobPinsOf(rr))
	must("open pinned", err)
	must("release", e.store.ReleaseAttempt(ctx, credRunnerB, run2, 1, holdout.ReleaseUnavailable))

	e.grant(rev, "run-3", "asg-3")
	_, err = e.store.Open(ctx, "runner:asg-3", "run-3", 1)
	must("open run-3", err)
	e.grant(rev, "run-4", "asg-4")
	_, err = e.store.Open(ctx, "runner:asg-4", "run-4", 1)
	must("open run-4", err)
	_, err = e.store.RunResult(ctx, credScheduler, run1)
	must("run result", err)

	*e.now = e.now.Add(31 * time.Minute) // past the report deadline of runs 3 and 4
	_, err = e.store.SettleRun(ctx, credScheduler, "run-3")
	must("settle", err)
	next := e.propose(e.successor(rev, "next"))
	must("approve successor", e.review(credReviewer, next, intentV1)) // abandons run-4's attempt on the way
	last := e.propose(e.successor(next, "last"))
	e.reject(last)

	for _, target := range []string{
		targetPropose, targetReview, targetAttest, targetLeakCheck, targetRead, targetStatus, targetIssueGrant,
		targetOpen, targetRecordOutcome, targetReleaseAttempt, targetRunResultOp, targetSettle,
	} {
		e.wantSubjects(t, target)
	}
	e.wantSubjectsOutcome(t, targetAbandoned, "abandoned", 2)
	all := e.entries()
	issueEntries := 0
	for i := range all {
		en := &all[i]
		if !strings.HasPrefix(en.Target, "holdout.") || en.Subject.Kind != audit.SubjectIssue {
			continue
		}
		issueEntries++
		if en.Subject.ID == strconv.Itoa(suite.Issue) {
			t.Errorf("%s entry names the issue by number: %+v", en.Target, en.Subject)
		}
		if diff := cmp.Diff(issueSubject(suite), en.Subject); diff != "" {
			t.Errorf("%s entry subject (-want +got):\n%s", en.Target, diff)
		}
	}
	if issueEntries == 0 {
		t.Error("no issue entry in the whole lifecycle")
	}
	// Three proposals made three lookups; every other call read the bound node.
	if got := e.issues.Calls(); got != 3 {
		t.Errorf("issue lookups = %d, want 3 (one per Propose)", got)
	}
}

// coldStore returns a second Store over e's backend whose issue resolver always fails, as after a restart while the
// forge is unreachable, and that resolver.
func coldStore(e *env) (*holdout.Store, *Issues) {
	down := &Issues{}
	down.SetMode(IssueError)
	return e.storeWith(e.top, func(c *holdout.Config) { c.Issues = down }), down
}

// FencedFailureNeedsNoForge: a fenced attempt's failure lands, and the attempt can be released, over a store whose
// issue resolver is down, because only Propose asks the forge (NFR-4, PIP-15, INT-9).
func (s scenarios) fencedFailureNeedsNoForge(t *testing.T) { // NFR-4, PIP-15, INT-9
	t.Parallel()
	t.Run("a fenced failure lands", func(t *testing.T) {
		t.Parallel()
		s.fencedFailureLands(t)
	})
	t.Run("an opened attempt is released", func(t *testing.T) {
		t.Parallel()
		e := newEnv(t, s.nb)
		twoAttempts(t, e)
		st, down := coldStore(e)
		if err := st.ReleaseAttempt(e.ctx(), credRunnerB, run1, 2, holdout.ReleaseUnavailable); err != nil {
			t.Fatalf("release over a failing resolver: %v", err)
		}
		got := e.entriesOf(targetReleaseAttempt, outcomeOK)
		if len(got) != 1 {
			t.Fatalf("release-attempt ok entries = %d, want 1", len(got))
		}
		if diff := cmp.Diff(issueSubject(suite), got[0].Subject); diff != "" {
			t.Errorf("release entry subject (-want +got):\n%s", diff)
		}
		if n := down.Calls(); n != 0 {
			t.Errorf("the failing resolver was called %d times, want 0", n)
		}
	})
}

func (s scenarios) fencedFailureLands(t *testing.T) {
	t.Helper()
	e := newEnv(t, s.nb)
	twoAttempts(t, e) // attempt 1 is opened and fenced by the opened attempt 2
	if err := e.store.RecordOutcome(e.ctx(), credRunnerB, run1, 2, holdout.Outcome{Passed: true}); err != nil {
		t.Fatal(err)
	}
	st, down := coldStore(e)
	if err := st.RecordOutcome(e.ctx(), credRunnerA, run1, 1, failOut([]string{sc1})); err != nil {
		t.Fatalf("a fenced failure over a failing resolver: %v", err)
	}
	res, err := st.RunResult(e.ctx(), credScheduler, run1)
	if err != nil {
		t.Fatal(err)
	}
	if !res.Final || res.Passed {
		t.Errorf("result = Final %v, Passed %v, want a final failure", res.Final, res.Passed)
	}
	status, err := st.Status(e.ctx(), credScheduler, suite)
	if err != nil || status.Status != holdout.StatusFrozen {
		t.Errorf("status = %q, %v, want the revision frozen", status.Status, err)
	}
	outcomes := e.entriesOf(targetRecordOutcome, outcomeOK)
	if len(outcomes) != 2 || outcomes[1].Attrs["passed"] != "false" {
		t.Fatalf("record-outcome ok entries = %+v, want the pass and then attempt 1's failure", outcomes)
	}
	if diff := cmp.Diff(issueSubject(suite), outcomes[1].Subject); diff != "" {
		t.Errorf("failure entry subject (-want +got):\n%s", diff)
	}
	*e.now = e.now.Add(31 * time.Minute)
	settled, err := st.SettleRun(e.ctx(), credScheduler, run1)
	if err != nil {
		t.Fatal(err)
	}
	if !settled.Final || settled.Passed {
		t.Errorf("settled result = Final %v, Passed %v, want a final failure", settled.Final, settled.Passed)
	}
	if n := down.Calls(); n != 0 {
		t.Errorf("the failing resolver was called %d times, want 0", n)
	}
}

// RunnerPathsDoNoIssueLookup: runner and scheduler calls, denied or not, never ask the resolver, and a denial that
// claims only a run names no suite (SEC-11).
func (s scenarios) runnerPathsDoNoIssueLookup(t *testing.T) { // SEC-11
	t.Parallel()
	e := newEnv(t, s.nb)
	twoAttempts(t, e)
	e.issues.SetMode(IssueError)
	before := e.issues.Calls()
	rev := e.storedState().Head
	pins := jobPinsOf(runRecord(rev, run1, asg1))
	calls := map[string]func(cred holdout.Credential, run string) error{
		targetOpen: func(c holdout.Credential, run string) error {
			_, err := e.store.Open(e.ctx(), c, run, 1)
			return err
		},
		"holdout.open-pinned-probe": func(c holdout.Credential, run string) error {
			_, err := e.store.OpenPinned(e.ctx(), c, run, 1, pins)
			return err
		},
		targetRecordOutcome: func(c holdout.Credential, run string) error {
			return e.store.RecordOutcome(e.ctx(), c, run, 1, failOut([]string{sc1}))
		},
		targetReleaseAttempt: func(c holdout.Credential, run string) error {
			return e.store.ReleaseAttempt(e.ctx(), c, run, 1, holdout.ReleaseFenced)
		},
	}
	target := func(name string) string {
		if name == "holdout.open-pinned-probe" {
			return targetOpen
		}
		return name
	}
	for name, call := range calls {
		tgt := target(name)
		n := len(deniedFor(e.entries(), tgt))
		// A same-repo runner with another assignment, on a run that exists.
		if err := call("runner:asg-wrong", run1); !errors.Is(err, holdout.ErrDenied) {
			t.Errorf("%s with the wrong assignment: %v, want ErrDenied", name, err)
		}
		// A runner of the repo on a run that does not exist.
		if err := call(credRunnerA, "run-none"); !errors.Is(err, holdout.ErrDenied) {
			t.Errorf("%s on an unknown run: %v, want ErrDenied", name, err)
		}
		// A runner of another repo on a run that exists.
		if err := call(credRunnerOther, run1); !errors.Is(err, holdout.ErrDenied) {
			t.Errorf("%s on another repo's run: %v, want ErrDenied", name, err)
		}
		got := deniedFor(e.entries(), tgt)[n:]
		if len(got) != 3 {
			t.Errorf("%s: %d new denied entries, want 3", name, len(got))
			continue
		}
		if diff := cmp.Diff(issueSubject(suite), got[0].Subject); diff != "" {
			t.Errorf("%s wrong-assignment denial subject (-want +got):\n%s", name, diff)
		}
		for i := 1; i < len(got); i++ {
			en := &got[i]
			if diff := cmp.Diff(installSubject(), en.Subject); diff != "" {
				t.Errorf("%s run-lookup denial subject (-want +got):\n%s", name, diff)
			}
			if v, ok := en.Attrs["suite"]; ok {
				t.Errorf("%s run-lookup denial names a suite: %q", name, v)
			}
		}
	}
	s.schedulerDenials(t, e)
	if got := e.issues.Calls() - before; got != 0 {
		t.Errorf("runner and scheduler paths made %d issue lookups, want 0", got)
	}
}

// schedulerDenials checks that RunResult and SettleRun work over a failing resolver, and that another repo's run is a
// bare install denial.
func (s scenarios) schedulerDenials(t *testing.T, e *env) {
	t.Helper()
	for _, tgt := range []string{targetRunResultOp, targetSettle} {
		call := func(c holdout.Credential, run string) error {
			if tgt == targetRunResultOp {
				_, err := e.store.RunResult(e.ctx(), c, run)
				return err
			}
			_, err := e.store.SettleRun(e.ctx(), c, run)
			return err
		}
		if err := call(credScheduler, run1); err != nil {
			t.Errorf("%s over a failing resolver: %v", tgt, err)
		}
		n := len(deniedFor(e.entries(), tgt))
		if err := call(credSchedOther, run1); !errors.Is(err, holdout.ErrNotFound) {
			t.Errorf("%s of another repo's run: %v, want ErrNotFound", tgt, err)
		}
		got := deniedFor(e.entries(), tgt)[n:]
		if len(got) != 1 {
			t.Errorf("%s: %d new denied entries for another repo's run, want 1", tgt, len(got))
			continue
		}
		if diff := cmp.Diff(installSubject(), got[0].Subject); diff != "" {
			t.Errorf("%s foreign-run denial subject (-want +got):\n%s", tgt, diff)
		}
		if v, ok := got[0].Attrs["suite"]; ok {
			t.Errorf("%s foreign-run denial names a suite: %q", tgt, v)
		}
	}
}

// DeniedCallerDrivesNoIssueLookup: authorization-time denials never call the resolver or read the backend, and
// name the claimed suite only as an attribute of an install decision entry (SEC-11, NFR-4).
func (s scenarios) deniedCallerDrivesNoIssueLookup(t *testing.T) { // SEC-11, NFR-4
	t.Parallel()
	e := newEnv(t, s.nb)
	rev := e.active() // the suite is bound, and a denied caller still gets no issue subject
	e.issues.SetMode(IssueError)
	before := e.issues.Calls()
	// For each verb's good credential: the other-repo credential, the other-assignment one (none for the scheduler),
	// and the principal of each workload.
	type creds struct {
		otherRepo, otherSuite holdout.Credential
		principal             string
	}
	byGood := map[holdout.Credential]creds{
		"qe":          {credQEOther, credQESibling, principalQE},
		credReviewer:  {credRevOther, credReviewer8, principalReviewer},
		credScheduler: {credSchedOther, "", principalSched},
	}
	for _, o := range unauditableRepoOps(e, rev) {
		c, ok := byGood[o.good]
		if !ok || c.otherRepo == "" {
			t.Fatalf("%s: no credentials for %q", o.target, o.good)
		}
		t.Run(o.target, func(t *testing.T) {
			e.checkUnauditableDenial(t, o, credUnknown, suite, reasonUnverified, unverifiedActor, installSubject())
			e.checkUnauditableDenial(t, o, credCoder, suite, "role", audit.Actor{Kind: audit.ActorAgent, ID: roleCoder}, installSubject())
			e.checkUnauditableDenial(t, o, c.otherRepo, suite, "repo", audit.Actor{Kind: audit.ActorAgent, ID: c.principal}, installSubject())
			if c.otherSuite != "" {
				e.checkUnauditableDenial(t, o, c.otherSuite, suite, reasonAssignment, audit.Actor{Kind: audit.ActorAgent, ID: c.principal}, installSubject())
			}
		})
	}
	if n := e.issues.Calls() - before; n != 0 {
		t.Errorf("denied callers made %d issue lookups, want 0", n)
	}
}

// UnresolvedIssueRefusesPropose: a Propose whose issue does not resolve to storable text is refused before any
// backend work and audited as an install decision with the suite attribute (NFR-4, SEC-1).
func (s scenarios) unresolvedIssueRefusesPropose(t *testing.T) { // NFR-4, SEC-1
	t.Parallel()
	for name, mode := range map[string]IssueMode{
		"port error":    IssueError,
		"not ok":        IssueNotOK,
		"empty node":    IssueEmpty,
		"control byte":  IssueBadNode,
		"invalid UTF-8": IssueInvalid,
		"257 bytes":     IssueLongNode,
	} {
		t.Run(name, func(t *testing.T) {
			t.Parallel()
			s.unresolvedCase(t, mode)
		})
	}
	t.Run("a node that differs from the bound one", func(t *testing.T) {
		t.Parallel()
		e := newEnv(t, s.nb)
		rev := e.active()
		want := e.storedState()
		e.issues.SetMode(IssueOtherNode)
		_, err := e.store.Propose(e.ctx(), "qe", e.successor(rev, "next"))
		if !errors.Is(err, holdout.ErrIssueUnavailable) {
			t.Fatalf("Propose = %v, want ErrIssueUnavailable", err)
		}
		if diff := cmp.Diff(want, e.storedState()); diff != "" {
			t.Errorf("state changed (-before +after):\n%s", diff)
		}
		refused := e.entriesOf(targetPropose, outcomeRefused)
		if len(refused) != 1 || refused[0].Attrs["reason"] != reasonIssueGone {
			t.Fatalf("refused propose entries = %+v, want one with reason %q", refused, reasonIssueGone)
		}
		if diff := cmp.Diff(issueSubject(suite), refused[0].Subject); diff != "" {
			t.Errorf("subject (-want +got):\n%s", diff)
		}
		if n := e.okCount(targetPropose); n != 1 {
			t.Errorf("propose ok entries = %d, want only the first", n)
		}
	})
}

// unresolvedCase proposes with the resolver in mode and checks the refusal.
func (s scenarios) unresolvedCase(t *testing.T, mode IssueMode) {
	t.Helper()
	e := newEnv(t, s.nb)
	e.issues.SetMode(mode)
	before := e.backend.calls.Load()
	_, err := e.store.Propose(e.ctx(), "qe", bundle("", intentV1))
	if !errors.Is(err, holdout.ErrIssueUnavailable) {
		t.Fatalf("Propose = %v, want ErrIssueUnavailable", err)
	}
	if mode == IssueError && !errors.Is(err, ErrIssuesDown) {
		t.Errorf("Propose = %v, want the port error wrapped", err)
	}
	if n := e.backend.calls.Load() - before; n != 0 {
		t.Errorf("a refused Propose made %d backend calls", n)
	}
	if st := e.storedState(); st.Head != "" || len(st.Revisions) != 0 || st.IssueNode != "" {
		t.Errorf("a refused Propose stored %+v", st)
	}
	if n := e.okCount(targetPropose); n != 0 {
		t.Errorf("propose ok entries = %d, want 0", n)
	}
	var all []audit.Entry
	entries := e.entries()
	for i := range entries {
		if entries[i].Target == targetPropose {
			all = append(all, entries[i])
		}
	}
	if len(all) != 1 {
		t.Fatalf("propose entries = %d, want exactly one", len(all))
	}
	en := all[0]
	if diff := cmp.Diff(installSubject(), en.Subject); diff != "" {
		t.Errorf("subject (-want +got):\n%s", diff)
	}
	if en.Action != audit.ActionDecision || en.Decision == nil || en.Decision.Reason != reasonIssueGone || en.Outcome != outcomeDenied {
		t.Errorf("entry = %+v, want a denied decision with reason %q", en, reasonIssueGone)
	}
	if got, want := en.Attrs["suite"], strconv.QuoteToASCII(suite.String()); got != want {
		t.Errorf("suite attr = %q, want %q", got, want)
	}
	for _, f := range entryStrings(en.Record) {
		if !utf8.ValidString(f) || strings.ContainsRune(f, '\x01') {
			t.Errorf("entry carries untrusted forge text: %q", f)
		}
	}
}

// IssueNodeBoundOnce: the first Propose binds the node, later calls read it, and a transfer leaves the bound node.
func (s scenarios) issueNodeBoundOnce(t *testing.T) { // NFR-4
	t.Parallel()
	e := newEnv(t, s.nb)
	rev := e.propose(bundle("", intentV1))
	if got := e.issues.Calls(); got != 1 {
		t.Fatalf("lookups after the first Propose = %d, want 1", got)
	}
	if got := e.storedState().IssueNode; got != NodeOf(suite) {
		t.Fatalf("bound node = %q, want %q", got, NodeOf(suite))
	}
	if err := e.review(credReviewer, rev, intentV1); err != nil {
		t.Fatal(err)
	}
	next := e.propose(e.successor(rev, "next"))
	if got := e.issues.Calls(); got != 2 {
		t.Errorf("lookups after a later Propose = %d, want 2 (one more)", got)
	}
	if got := e.storedState().IssueNode; got != NodeOf(suite) {
		t.Errorf("node after a later Propose = %q, want it unchanged", got)
	}

	// The issue is transferred: the number no longer resolves, a fresh store knows nothing but the stored node.
	e.issues.SetMode(IssueNotOK)
	fresh := e.storeWith(e.top, nil)
	before := e.issues.Calls()
	if _, err := fresh.Status(e.ctx(), credScheduler, suite); err != nil {
		t.Fatal(err)
	}
	if _, err := fresh.Read(e.ctx(), "qe", suite, rev); err != nil {
		t.Fatal(err)
	}
	if _, err := fresh.IssueGrant(e.ctx(), credScheduler, runRecord(rev, run1, asg1)); !errors.Is(err, holdout.ErrState) {
		// The head is the proposed successor, so a new grant is refused; the refusal is audited under the bound node.
		t.Fatalf("IssueGrant = %v, want ErrState (a successor is pending)", err)
	}
	if got := e.issues.Calls() - before; got != 0 {
		t.Errorf("read paths made %d lookups after the transfer, want 0", got)
	}
	e.wantSubjects(t, targetStatus)
	e.wantSubjects(t, targetRead)
	refused := e.entriesOf(targetIssueGrant, outcomeRefused)
	if len(refused) != 1 {
		t.Fatalf("issue-grant refusals = %d, want 1", len(refused))
	}
	if diff := cmp.Diff(issueSubject(suite), refused[0].Subject); diff != "" {
		t.Errorf("issue-grant refusal subject (-want +got):\n%s", diff)
	}
	if err := e.review(credReviewer, next, intentV1); err != nil { // the successor becomes the head, and a grant works
		t.Fatal(err)
	}
	if _, err := fresh.IssueGrant(e.ctx(), credScheduler, runRecord(next, run1, asg1)); err != nil {
		t.Fatal(err)
	}
	e.wantSubjects(t, targetIssueGrant)
	if got := e.issues.Calls() - before; got != 0 {
		t.Errorf("a grant after the transfer made %d lookups, want 0", got)
	}
	if _, err := fresh.Propose(e.ctx(), "qe", e.successor(next, "after the move")); !errors.Is(err, holdout.ErrIssueUnavailable) {
		t.Errorf("Propose after the transfer = %v, want ErrIssueUnavailable", err)
	}
	if got := e.storedState().IssueNode; got != NodeOf(suite) {
		t.Errorf("node after the transfer = %q, want the bound one", got)
	}
}
