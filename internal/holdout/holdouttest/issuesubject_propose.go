// Copyright 2026 The Lightsout Authors
// SPDX-License-Identifier: Apache-2.0

package holdouttest

import (
	"errors"
	"strconv"
	"strings"
	"testing"

	"github.com/google/go-cmp/cmp"

	"github.com/elliott-davis/lightsout/internal/audit"
	"github.com/elliott-davis/lightsout/internal/forge"
	"github.com/elliott-davis/lightsout/internal/holdout"
)

// wantProposeInstallForm fails unless every non-ok propose entry is the install decision form: the install subject,
// outcome denied and the quoted suite attribute. A refusal decided before the transaction reads state never names an
// issue node, not even the bound one (NFR-4, AGT-6). It returns the number of non-ok propose entries.
func (e *env) wantProposeInstallForm(t *testing.T) int {
	t.Helper()
	n := 0
	all := e.entries()
	for i := range all {
		en := &all[i]
		if en.Target != targetPropose || en.Outcome == outcomeOK {
			continue
		}
		n++
		if en.Subject.Kind == audit.SubjectIssue {
			t.Errorf("propose %s entry names an issue subject %+v before the transaction read state", en.Outcome, en.Subject)
		}
		if diff := cmp.Diff(installSubject(), en.Subject); diff != "" {
			t.Errorf("propose %s entry subject (-want +got):\n%s", en.Outcome, diff)
		}
		if en.Action != audit.ActionDecision {
			t.Errorf("propose %s entry action = %q, want %q", en.Outcome, en.Action, audit.ActionDecision)
		}
		if en.Decision == nil {
			t.Errorf("propose %s entry has no decision", en.Outcome)
		} else {
			if en.Decision.Operation != targetPropose {
				t.Errorf("propose %s entry decision operation = %q, want holdout.propose", en.Outcome, en.Decision.Operation)
			}
			if en.Decision.Verdict != audit.VerdictDenied {
				t.Errorf("propose %s entry decision verdict = %q, want %q", en.Outcome, en.Decision.Verdict, audit.VerdictDenied)
			}
		}
		if en.Outcome != outcomeDenied {
			t.Errorf("propose entry outcome = %q, want %q", en.Outcome, outcomeDenied)
		}
		if got, want := en.Attrs["suite"], strconv.QuoteToASCII(suite.String()); got != want {
			t.Errorf("propose %s entry suite attr = %q, want %q", en.Outcome, got, want)
		}
	}
	return n
}

// nonOKProposeEntries returns every non-ok propose entry and fails if any propose entry names the node the forge now
// reports instead of the bound one.
func (e *env) nonOKProposeEntries(t *testing.T) []audit.Entry {
	t.Helper()
	var nonOK []audit.Entry
	all := e.entries()
	for i := range all {
		en := &all[i]
		if en.Target != targetPropose {
			continue
		}
		if en.Outcome != outcomeOK {
			nonOK = append(nonOK, *en)
		}
		if en.Subject.ID == NodeOf(suite)+"_moved" {
			t.Errorf("propose %s entry names the unbound node %q", en.Outcome, en.Subject.ID)
		}
	}
	return nonOK
}

// bindUnboundNode returns an env whose suite is bound to node A and whose forge now reports A+"_moved". It is a
// method, not a closure, so proposeRefusalsNeverNameTheUnboundNode names no backend factory: its parallel subtests
// each open their own backend (INT-6, SEC-11).
func (s scenarios) bindUnboundNode(t *testing.T) (*env, holdout.Revision) {
	t.Helper()
	e := newEnv(t, s.nb)
	rev := e.active()
	e.issues.SetMode(IssueOtherNode)
	return e, rev
}

// ProposeRefusalsNeverNameTheUnboundNode: a refusal that is decided before the transaction compared the forge's node
// with the bound one is audited without that node, even when the forge now reports another one (NFR-4, AGT-6).
func (s scenarios) proposeRefusalsNeverNameTheUnboundNode(t *testing.T) { // NFR-4, AGT-6
	t.Parallel()
	t.Run("a bundle that fails validation", func(t *testing.T) {
		t.Parallel()
		e, _ := s.bindUnboundNode(t)
		over := paddedBundle(t)
		over.Scenarios[2].Entry += "x" // one byte past the metadata cap
		capped := e.storeWith(e.top, func(c *holdout.Config) { c.LayerCaps = holdout.LayerCaps{layerCypress: 1} })
		for name, call := range map[string]func() error{
			"uncapped layer": func() error { _, err := capped.Propose(e.ctx(), "qe", bundle("", intentV1)); return err },
			"metadata":       func() error { _, err := e.store.Propose(e.ctx(), "qe", over); return err },
		} {
			if err := call(); !errors.Is(err, holdout.ErrInvalid) {
				t.Errorf("%s: %v, want ErrInvalid", name, err)
			}
		}
		if n := e.wantProposeInstallForm(t); n != 2 {
			t.Errorf("non-ok propose entries = %d, want 2", n)
		}
	})
	t.Run("a backend whose Update fails before the body runs", func(t *testing.T) {
		t.Parallel()
		e, rev := s.bindUnboundNode(t)
		errDown := errors.New("database down")
		st := e.storeOn(e.wrap(failUpdateBackend{Backend: e.raw, err: errDown}))
		_, err := st.Propose(e.ctx(), "qe", e.successor(rev, "next"))
		if !errors.Is(err, errDown) {
			t.Fatalf("Propose = %v, want the backend error", err)
		}
		if n := e.wantProposeInstallForm(t); n != 1 {
			t.Errorf("non-ok propose entries = %d, want 1", n)
		}
		noBackendTextInEntries(t, e.entries(), targetPropose)
	})
	// The forge reports the bound node itself: the pre-read refusals still name no node (NFR-4, AGT-6).
	t.Run("same node: a bundle that fails validation", func(t *testing.T) { // NFR-4, AGT-6
		t.Parallel()
		e := newEnv(t, s.nb)
		e.active()
		over := paddedBundle(t)
		over.Scenarios[2].Entry += "x"
		capped := e.storeWith(e.top, func(c *holdout.Config) { c.LayerCaps = holdout.LayerCaps{layerCypress: 1} })
		if _, err := capped.Propose(e.ctx(), "qe", bundle("", intentV1)); !errors.Is(err, holdout.ErrInvalid) {
			t.Errorf("uncapped layer: %v, want ErrInvalid", err)
		}
		if _, err := e.store.Propose(e.ctx(), "qe", over); !errors.Is(err, holdout.ErrInvalid) {
			t.Errorf("metadata: %v, want ErrInvalid", err)
		}
		if n := e.wantProposeInstallForm(t); n != 2 {
			t.Errorf("non-ok propose entries = %d, want 2", n)
		}
	})
	t.Run("same node: a backend whose Update fails", func(t *testing.T) { // NFR-4, AGT-6
		t.Parallel()
		e := newEnv(t, s.nb)
		rev := e.active()
		errDown := errors.New("database down")
		st := e.storeOn(e.wrap(failUpdateBackend{Backend: e.raw, err: errDown}))
		_, err := st.Propose(e.ctx(), "qe", e.successor(rev, "next"))
		if !errors.Is(err, errDown) {
			t.Fatalf("Propose = %v, want the backend error", err)
		}
		if n := e.wantProposeInstallForm(t); n != 1 {
			t.Errorf("non-ok propose entries = %d, want 1", n)
		}
	})
	t.Run("a valid bundle for a node that differs", func(t *testing.T) {
		t.Parallel()
		e, rev := s.bindUnboundNode(t)
		if _, err := e.store.Propose(e.ctx(), "qe", e.successor(rev, "next")); !errors.Is(err, holdout.ErrIssueUnavailable) {
			t.Fatalf("Propose = %v, want ErrIssueUnavailable", err)
		}
		nonOK := e.nonOKProposeEntries(t)
		if len(nonOK) != 1 {
			t.Fatalf("non-ok propose entries = %d, want 1", len(nonOK))
		}
		if diff := cmp.Diff(issueSubject(suite), nonOK[0].Subject); diff != "" {
			t.Errorf("subject (-want +got):\n%s", diff)
		}
	})
}

// FirstBindCommitFailureLeavesNoNode: a first Propose whose commit fails rolls the binding back, so its refusal
// cannot name the node it resolved and the suite stays unbound (NFR-4, AGT-6).
func (s scenarios) firstBindCommitFailureLeavesNoNode(t *testing.T) { // NFR-4, AGT-6
	t.Parallel()
	e := newEnv(t, s.nb)
	tb := &txAuditBackend{Backend: e.raw, failCommit: true, failWith: errCommit}
	st := e.storeWith(tb, nil)
	if _, err := st.Propose(e.ctx(), "qe", bundle("", intentV1)); !errors.Is(err, errCommit) {
		t.Fatalf("Propose = %v, want the commit error", err)
	}
	if got := e.storedState(); got.IssueNode != "" || len(got.Revisions) != 0 {
		t.Errorf("a failed first Propose left state %+v, want an unbound empty suite", got)
	}
	if tb.committedCount(targetPropose) != 0 {
		t.Error("a failed commit left a success entry")
	}
	n := 0
	all := e.entries()
	for i := range all {
		en := &all[i]
		if en.Target != targetPropose {
			continue
		}
		n++
		if en.Subject.Kind == audit.SubjectIssue {
			t.Errorf("the refusal names an issue subject %+v for a suite that stayed unbound", en.Subject)
		}
		if diff := cmp.Diff(installSubject(), en.Subject); diff != "" {
			t.Errorf("subject (-want +got):\n%s", diff)
		}
		if got, want := en.Attrs["suite"], strconv.QuoteToASCII(suite.String()); got != want {
			t.Errorf("suite attr = %q, want %q", got, want)
		}
	}
	if n == 0 {
		t.Error("the failed first Propose left no audit entry")
	}
}

// SuiteAttrIsNotTruncated: two suites of one long repo that differ only in the issue number get distinct suite
// attributes, because the attribute is quoted whole and never cut short (NFR-4).
func (s scenarios) suiteAttrIsNotTruncated(t *testing.T) { // NFR-4
	t.Parallel()
	e := newEnv(t, s.nb)
	long := forge.RepoID("github:" + strings.Repeat("r", 193))
	attrs := map[int]string{}
	for _, issue := range []int{7, 8} {
		su := holdout.SuiteID{Repo: long, Issue: issue}
		before := len(deniedFor(e.entries(), targetStatus))
		if _, err := e.store.Status(e.ctx(), credUnknown, su); !errors.Is(err, holdout.ErrDenied) {
			t.Fatalf("Status of %s with an unverified credential: %v, want ErrDenied", su, err)
		}
		got := deniedFor(e.entries(), targetStatus)[before:]
		if len(got) != 1 {
			t.Fatalf("new denied entries = %d, want 1", len(got))
		}
		attrs[issue] = got[0].Attrs["suite"]
		if want := `#` + strconv.Itoa(issue) + `"`; !strings.HasSuffix(attrs[issue], want) {
			t.Errorf("suite attr %q does not end with %s", attrs[issue], want)
		}
	}
	if attrs[7] == attrs[8] {
		t.Errorf("suites 7 and 8 share the suite attr %q", attrs[7])
	}
}

// UnboundSuiteSuccessUsesRepoSubject: a call that succeeds on a suite nothing was proposed to is recorded on the
// repository as a whole (ID equals Repo) with the quoted suite attribute (NFR-4, AGT-6).
func (s scenarios) unboundSuiteSuccessUsesRepoSubject(t *testing.T) { // NFR-4, AGT-6
	t.Parallel()
	e := newEnv(t, s.nb)
	if _, err := e.store.Status(e.ctx(), credScheduler, suite); err != nil {
		t.Fatal(err)
	}
	got := e.entriesOf(targetStatus, outcomeOK)
	if len(got) != 1 {
		t.Fatalf("status ok entries = %d, want 1", len(got))
	}
	want := audit.Subject{Kind: audit.SubjectRepo, Repo: string(repo), ID: string(repo)}
	if diff := cmp.Diff(want, got[0].Subject); diff != "" {
		t.Errorf("subject (-want +got):\n%s", diff)
	}
	if diff := cmp.Diff(strconv.QuoteToASCII(suite.String()), got[0].Attrs["suite"]); diff != "" {
		t.Errorf("suite attr (-want +got):\n%s", diff)
	}
}
