// Copyright 2026 The Lightsout Authors
// SPDX-License-Identifier: Apache-2.0

package backendtest

import (
	"bytes"
	"errors"
	"fmt"
	"math"
	"strings"
	"testing"
	"time"

	"github.com/google/go-cmp/cmp"
	"github.com/google/go-cmp/cmp/cmpopts"

	"github.com/elliott-davis/lightsout/internal/forge"
	"github.com/elliott-davis/lightsout/internal/holdout"
)

const asg9 = "asg-9"

const (
	blobTestPath  = "f_test.go"
	blobBogusKind = "bogus"
)

// mutation changes a state in place.
type mutation struct {
	name string
	fn   func(*holdout.State)
}

func attempt(st *holdout.State, i int) *holdout.AttemptState { return &st.Runs[run1].Attempts[i] }

func storedEquals(t *testing.T, b holdout.Backend, want holdout.State) {
	t.Helper()
	if err := b.View(t.Context(), suiteA, func(st *holdout.State, _ holdout.ReadTx) error {
		if d := cmp.Diff(want, *st, cmpopts.EquateEmpty()); d != "" {
			t.Errorf("stored state differs (-want +got):\n%s", d)
		}
		return nil
	}); err != nil {
		t.Fatal(err)
	}
}

// appendOnlyRecords checks every CheckAppendOnly rule (NFR-4, INT-9): the update is ErrConflict and what was
// stored is unchanged after a reopen.
func appendOnlyRecords(t *testing.T, b holdout.Backend, reopen func() holdout.Backend) {
	t.Helper()
	commitFull(t, b)
	cases := []mutation{
		{"issue node rebound", func(st *holdout.State) { st.IssueNode = "I_kwDOother" }},
		{"issue node cleared", func(st *holdout.State) { st.IssueNode = "" }},
		{"revision removed", func(st *holdout.State) { delete(st.Revisions, rev("0")) }},
		{"bundle changed", func(st *holdout.State) { st.Revisions[rev("1")].Bundle.IntentRevision = mutated }},
		{"bundle scenario changed", func(st *holdout.State) { st.Revisions[rev("1")].Bundle.Scenarios[0].Entry = mutated }},
		{"correction cleared", func(st *holdout.State) { st.Revisions[rev("1")].Bundle.Correction = nil }},
		{"files changed", func(st *holdout.State) { st.Revisions[rev("1")].Files[0].SHA256 = mutated }},
		{"files cleared", func(st *holdout.State) { st.Revisions[rev("1")].Files = nil }},
		{"author changed", func(st *holdout.State) { st.Revisions[rev("1")].Author.Session = mutated }},
		{"proposed at changed", func(st *holdout.State) {
			st.Revisions[rev("1")].ProposedAt = st.Revisions[rev("1")].ProposedAt.Add(time.Second)
		}},
		{"review cleared", func(st *holdout.State) { st.Revisions[rev("1")].Review = nil }},
		{"review changed", func(st *holdout.State) { st.Revisions[rev("1")].Review.Verdict = holdout.VerdictReject }},
		{"review reason changed", func(st *holdout.State) { st.Revisions[rev("1")].Review.Reason = mutated }},
		{"attestation cleared", func(st *holdout.State) { st.Revisions[rev("1")].Attestation = nil }},
		{"disclosed removed", func(st *holdout.State) { delete(st.Disclosed, caseA2) }},
		{"run removed", func(st *holdout.State) { delete(st.Runs, run1) }},
		{"run record changed", func(st *holdout.State) { st.Runs[run1].Record.CandidateSHA = strings.Repeat("d", 40) }},
		{"run record switch key changed", func(st *holdout.State) { st.Runs[run1].Record.SwitchKey = mutated }},
		{"run record switch config changed", func(st *holdout.State) { st.Runs[run1].Record.SwitchConfig = "{}" }},
		{"attempt removed", func(st *holdout.State) { st.Runs[run1].Attempts = st.Runs[run1].Attempts[:1] }},
		{"attempt number changed", func(st *holdout.State) { attempt(st, 1).Number = 3 }},
		{"attempt assignment changed", func(st *holdout.State) { attempt(st, 1).Assignment = asg9 }},
		{"attempt expiry changed", func(st *holdout.State) { attempt(st, 0).ExpiresAt = attempt(st, 0).ExpiresAt.Add(time.Second) }},
		{"attempt unopened", func(st *holdout.State) {
			a := attempt(st, 0)
			a.Opened, a.Session, a.ReportBy, a.Abandoned = false, "", time.Time{}, false
		}},
		{"attempt session changed", func(st *holdout.State) { attempt(st, 0).Session = mutated }},
		{"attempt report by changed", func(st *holdout.State) { attempt(st, 0).ReportBy = attempt(st, 0).ReportBy.Add(time.Second) }},
		{"attempt abandonment cleared", func(st *holdout.State) { attempt(st, 0).Abandoned = false }},
		{"outcome cleared", func(st *holdout.State) { attempt(st, 1).Outcome = nil }},
		{"outcome changed", func(st *holdout.State) {
			attempt(st, 1).Outcome.Passed = true
			attempt(st, 1).Outcome.FailedScenarios = nil
			attempt(st, 1).Outcome.Symptoms = nil
		}},
		{"new revision born active", func(st *holdout.State) {
			rec := fullState().Revisions[rev("0")]
			rec.Revision, rec.Review, rec.Status = rev("2"), nil, holdout.StatusActive
			st.Revisions[rev("2")] = rec
		}},
		{"new revision born frozen", func(st *holdout.State) {
			rec := fullState().Revisions[rev("0")]
			rec.Revision, rec.Review, rec.Status = rev("2"), nil, holdout.StatusFrozen
			st.Revisions[rev("2")] = rec
		}},
		{"new revision born with a review", func(st *holdout.State) {
			rec := fullState().Revisions[rev("0")]
			rec.Revision, rec.Status = rev("2"), holdout.StatusProposed
			st.Revisions[rev("2")] = rec
		}},
		{"new run born opened with an outcome", func(st *holdout.State) {
			st.Runs["run-2"] = &holdout.RunState{
				Record:   holdout.RunRecord{RunID: "run-2", Suite: suiteA, SuiteRevision: rev("1"), Assignment: asg9},
				Attempts: []holdout.AttemptState{{Number: 1, Assignment: asg9, Opened: true, Outcome: &holdout.Outcome{Passed: true}}},
			}
		}},
		{"abandoned attempt appended", func(st *holdout.State) {
			st.Runs[run1].Attempts = append(st.Runs[run1].Attempts, holdout.AttemptState{
				Number: 3, Assignment: "asg-3", Opened: true, Session: "s-r3", ReportBy: attempt(st, 1).ReportBy, Abandoned: true,
			})
		}},
		{"release cause changed", func(st *holdout.State) { st.Runs["run-released"].Attempts[1].Released = holdout.ReleaseUnavailable }},
		{"release cleared", func(st *holdout.State) {
			a := &st.Runs["run-released"].Attempts[1]
			a.Released, a.ReleasedAt = "", time.Time{}
		}},
		{"release pins cleared", func(st *holdout.State) {
			a := &st.Runs["run-released"].Attempts[0]
			a.Released, a.ReleasedAt = "", time.Time{}
		}},
		{"release time changed", func(st *holdout.State) {
			a := &st.Runs["run-released"].Attempts[2]
			a.ReleasedAt = a.ReleasedAt.Add(time.Second)
		}},
		{"new attempt born released", func(st *holdout.State) {
			run := st.Runs["run-released"]
			run.Attempts = append(run.Attempts, holdout.AttemptState{
				Number: 5, Assignment: "asg-r5", Released: holdout.ReleasePins, ReleasedAt: run.Attempts[0].ReleasedAt,
			})
		}},
		{"opened and released fenced in one write", func(st *holdout.State) {
			a := &st.Runs["run-released"].Attempts[3]
			a.Opened, a.Session, a.ReportBy = true, "s-r4", a.ExpiresAt
			a.Released, a.ReleasedAt = holdout.ReleaseFenced, a.ExpiresAt.Add(-time.Minute)
		}},
		{"pass on a fenced attempt", func(st *holdout.State) { attempt(st, 0).Outcome = &holdout.Outcome{Passed: true} }},
		{"pass naming a failed scenario", func(st *holdout.State) {
			a := &st.Runs["run-released"].Attempts[3]
			a.Opened, a.Session, a.ReportBy = true, "s-r4", a.ExpiresAt
			a.Outcome = &holdout.Outcome{Passed: true, FailedScenarios: []string{sc1}}
		}},
		{"outcome symptom changed", func(st *holdout.State) { attempt(st, 1).Outcome.Symptoms[sc1] = holdout.SymptomTimeout }},
		{"outcome symptom cleared", func(st *holdout.State) { attempt(st, 1).Outcome.Symptoms = nil }},
		{"legacy outcome gains a symptom", func(st *holdout.State) {
			st.Runs["run-legacy"].Attempts[0].Outcome.Symptoms = map[string]holdout.Symptom{sc1: holdout.SymptomError}
		}},
		{"outcome scenarios changed", func(st *holdout.State) {
			attempt(st, 1).Outcome.FailedScenarios = []string{sc2}
			attempt(st, 1).Outcome.Symptoms = map[string]holdout.Symptom{sc2: holdout.SymptomMismatch}
		}},
	}
	for _, c := range cases {
		err := b.Update(t.Context(), suiteA, func(st *holdout.State, _ holdout.WriteTx) error {
			c.fn(st)
			return nil
		})
		if !errors.Is(err, holdout.ErrConflict) {
			t.Errorf("%s: got %v, want ErrConflict", c.name, err)
		}
	}
	storedEquals(t, reopen(), fullState())
}

// issueNodeWriteOnce checks that the suite's issue node binds once (NFR-4, AGT-6): it round-trips, an empty node may
// become a value (alone, with no revision), the same value may be written again, and a different value or an empty
// one is ErrConflict, leaving the stored node unchanged.
func issueNodeWriteOnce(t *testing.T, b holdout.Backend, reopen func() holdout.Backend) {
	t.Helper()
	set := func(node string) error {
		return b.Update(t.Context(), suiteA, func(st *holdout.State, _ holdout.WriteTx) error {
			st.IssueNode = node
			return nil
		})
	}
	if err := set(issueNode); err != nil {
		t.Fatalf("bind: %v", err)
	}
	if err := set(issueNode); err != nil {
		t.Errorf("writing the bound node again: %v", err)
	}
	for _, node := range []string{"I_kwDOother", ""} {
		if err := set(node); !errors.Is(err, holdout.ErrConflict) {
			t.Errorf("node %q over a bound one: got %v, want ErrConflict", node, err)
		}
	}
	// The node belongs to the suite: another suite binds its own.
	if err := b.Update(t.Context(), suiteB, func(st *holdout.State, _ holdout.WriteTx) error {
		st.IssueNode = "I_kwDOnode-B"
		return nil
	}); err != nil {
		t.Errorf("another suite binds its own node: %v", err)
	}

	var got string
	if err := reopen().View(t.Context(), suiteA, func(st *holdout.State, _ holdout.ReadTx) error {
		got = st.IssueNode
		return nil
	}); err != nil {
		t.Fatal(err)
	}
	if got != issueNode {
		t.Errorf("stored node = %q, want %q", got, issueNode)
	}
}

// allowedChanges checks that the changes the store makes still commit and read back.
func allowedChanges(t *testing.T, b holdout.Backend, reopen func() holdout.Backend) {
	t.Helper()
	commitFull(t, b)
	want := fullState()
	at := time.Date(2026, 11, 22, 18, 0, 0, 0, time.UTC)
	steps := []mutation{
		{"status", func(st *holdout.State) { st.Revisions[rev("1")].Status = holdout.StatusSuperseded }}, // frozen -> superseded
		{"head and last reject", func(st *holdout.State) { st.Head, st.LastReject = rev("0"), nil }},
		{"head and last reject again", func(st *holdout.State) { st.Head, st.LastReject = "", []string{"SC-3"} }},
		{"new proposed revision", func(st *holdout.State) {
			rec := fullState().Revisions[rev("0")]
			rec.Revision, rec.Review, rec.Status = rev("2"), nil, holdout.StatusProposed
			st.Revisions[rev("2")] = rec
		}},
		{"first review", func(st *holdout.State) {
			st.Revisions[rev("2")].Review = &holdout.ReviewRecord{
				Reviewer: holdout.Author{Principal: reviewerAgent, Session: "s-rev"}, Verdict: holdout.VerdictReject,
				IntentRevision: intent1, Mismatched: []string{sc1}, Reason: "why", At: at,
			}
		}},
		{"append attempt", func(st *holdout.State) {
			st.Runs[run1].Attempts = append(st.Runs[run1].Attempts, holdout.AttemptState{Number: 3, Assignment: "asg-3", ExpiresAt: at})
		}},
		{"open, abandon and outcome", func(st *holdout.State) {
			a := attempt(st, 2)
			a.Opened, a.Session, a.ReportBy, a.Abandoned = true, "s-r3", at.Add(time.Hour), true
			a.Outcome = &holdout.Outcome{Passed: true}
		}},
		{"append another attempt", func(st *holdout.State) {
			st.Runs[run1].Attempts = append(st.Runs[run1].Attempts, holdout.AttemptState{Number: 4, Assignment: "asg-4", ExpiresAt: at})
		}},
		{"replace attestation", func(st *holdout.State) {
			st.Revisions[rev("1")].Attestation = &holdout.Attestation{
				Reviewer:  holdout.Author{Principal: reviewerAgent, Session: "s-rev-2"},
				Disclosed: map[string]bool{caseA2: true, "case-z": true}, At: at,
			}
			st.Disclosed["case-y"] = true
		}},
	}
	for _, s := range steps {
		s.fn(&want)
		err := b.Update(t.Context(), suiteA, func(st *holdout.State, _ holdout.WriteTx) error {
			s.fn(st)
			return nil
		})
		if err != nil {
			t.Fatalf("%s: %v", s.name, err)
		}
		storedEquals(t, b, want)
	}
	storedEquals(t, reopen(), want)
}

func badTexts() []string { return []string{"a\x00b", "\xff"} }

// unstorableState checks every CheckStorable rule (NFR-4): ErrInvalid, nothing stored, and the transaction is not
// poisoned for a following valid change.
func unstorableState(t *testing.T, b holdout.Backend, reopen func() holdout.Backend) {
	t.Helper()
	cases := []mutation{
		{"nil revision", func(st *holdout.State) { st.Revisions[rev("9")] = nil }},
		{"nil run", func(st *holdout.State) { st.Runs["run-9"] = nil }},
		{"revision key mismatch", func(st *holdout.State) {
			r := *st.Revisions[rev("1")]
			st.Revisions[rev("9")] = &r
		}},
		{"more than MaxRevisions revisions", func(st *holdout.State) { // INT-6, SEC-1
			for i := range holdout.MaxRevisions + 1 {
				key := holdout.Revision(fmt.Sprintf("sha256:%064x", i+1000))
				r := *st.Revisions[rev("1")]
				r.Revision, r.Status, r.Review, r.Attestation = key, holdout.StatusProposed, nil, nil
				st.Revisions[key] = &r
			}
		}},
		{"revision metadata over MaxMetadataBytes", func(st *holdout.State) { // INT-6, SEC-1
			st.Revisions[rev("1")].Bundle.IntentRevision = strings.Repeat("i", holdout.MaxMetadataBytes+1)
		}},
		{"file bytes in a record", func(st *holdout.State) { st.Revisions[rev("1")].Bundle.Files = file("x") }},
		{"status", func(st *holdout.State) { st.Revisions[rev("1")].Status = "bogus" }},
		{"empty status", func(st *holdout.State) { st.Revisions[rev("1")].Status = "" }},
		{"verdict", func(st *holdout.State) { st.Revisions[rev("1")].Review.Verdict = "bogus" }},
		{"false disclosed", func(st *holdout.State) { st.Disclosed["case-f"] = false }},
		{"false attested disclosed", func(st *holdout.State) { st.Revisions[rev("1")].Attestation.Disclosed["case-f"] = false }},
		{"attempt number zero", func(st *holdout.State) { attempt(st, 0).Number = 0 }},
		{"attempt number negative", func(st *holdout.State) { attempt(st, 0).Number = -1 }},
		{"attempt numbers repeat", func(st *holdout.State) { attempt(st, 1).Number = 1 }},
		{"attempt numbers decrease", func(st *holdout.State) { attempt(st, 0).Number, attempt(st, 1).Number = 2, 1 }},
		{"session while unopened", func(st *holdout.State) { attempt(st, 0).Opened = false }},
		{"report by while unopened", func(st *holdout.State) {
			a := attempt(st, 0)
			a.Opened, a.Session, a.Abandoned = false, "", false
		}},
		{"abandoned while unopened", func(st *holdout.State) {
			a := attempt(st, 0)
			a.Opened, a.Session, a.ReportBy = false, "", time.Time{}
		}},
		{"outcome while unopened", func(st *holdout.State) {
			a := attempt(st, 1)
			a.Opened, a.Session, a.ReportBy = false, "", time.Time{}
		}},
		{"release with an unknown cause", func(st *holdout.State) { st.Runs["run-released"].Attempts[1].Released = "other" }},
		{"release without a time", func(st *holdout.State) {
			st.Runs["run-released"].Attempts[0].ReleasedAt = time.Time{}
		}},
		{"release time without a cause", func(st *holdout.State) {
			st.Runs["run-released"].Attempts[1].Released = ""
		}},
		{"release with an outcome", func(st *holdout.State) {
			st.Runs["run-released"].Attempts[1].Outcome = &holdout.Outcome{Passed: true}
		}},
		{"release with an abandonment", func(st *holdout.State) { st.Runs["run-released"].Attempts[1].Abandoned = true }},
		{"pins release on an opened attempt", func(st *holdout.State) {
			st.Runs["run-released"].Attempts[1].Released = holdout.ReleasePins
		}},
		{"release fenced while unopened", func(st *holdout.State) {
			a := &st.Runs["run-released"].Attempts[0]
			a.Released = holdout.ReleaseFenced
		}},
		{"nanosecond release time", func(st *holdout.State) {
			st.Runs["run-released"].Attempts[2].ReleasedAt = time.Date(2026, 1, 1, 0, 0, 0, 1, time.UTC)
		}},
		{"symptoms on a pass", func(st *holdout.State) {
			st.Runs["run-pass"].Attempts[0].Outcome.Symptoms = map[string]holdout.Symptom{sc1: holdout.SymptomError}
		}},
		{"unknown symptom", func(st *holdout.State) { attempt(st, 1).Outcome.Symptoms[sc1] = "outside-the-vocabulary" }},
		{"symptom for an unfailed scenario", func(st *holdout.State) { attempt(st, 1).Outcome.Symptoms["SC-9"] = holdout.SymptomError }},
		{"partly covered failure", func(st *holdout.State) {
			attempt(st, 1).Outcome.FailedScenarios = []string{sc1, sc2}
		}},
		{"issue node past 256 bytes", func(st *holdout.State) { st.IssueNode = strings.Repeat("n", 257) }},
		{"time past year 9999", func(st *holdout.State) {
			st.Revisions[rev("1")].ProposedAt = time.Date(10000, 1, 1, 0, 0, 0, 0, time.UTC)
		}},
		{"time before year 1", func(st *holdout.State) { attempt(st, 0).ExpiresAt = time.Date(0, 1, 1, 0, 0, 0, 0, time.UTC) }},
		{"nanosecond review time", func(st *holdout.State) {
			st.Revisions[rev("1")].Review.At = time.Date(2026, 1, 1, 0, 0, 0, 1, time.UTC)
		}},
		{"nanosecond report by", func(st *holdout.State) { attempt(st, 0).ReportBy = time.Date(2026, 1, 1, 0, 0, 0, 1500, time.UTC) }},
		{"nanosecond attestation time", func(st *holdout.State) {
			st.Revisions[rev("1")].Attestation.At = time.Date(2026, 1, 1, 0, 0, 0, 1, time.UTC)
		}},
	}
	// Every string field, map key and slice element refuses invalid UTF-8 and NUL.
	strs := map[string]func(*holdout.State, string){
		"head":              func(st *holdout.State, v string) { st.Head = holdout.Revision(v) },
		"issue node":        func(st *holdout.State, v string) { st.IssueNode = v },
		"last reject":       func(st *holdout.State, v string) { st.LastReject = []string{v} },
		"disclosed key":     func(st *holdout.State, v string) { st.Disclosed[v] = true },
		"revision key":      func(st *holdout.State, v string) { st.Revisions[holdout.Revision(v)] = st.Revisions[rev("0")] },
		"run key":           func(st *holdout.State, v string) { st.Runs[v] = &holdout.RunState{} },
		"revision":          func(st *holdout.State, v string) { st.Revisions[rev("1")].Revision = holdout.Revision(v) },
		"author principal":  func(st *holdout.State, v string) { st.Revisions[rev("1")].Author.Principal = v },
		"author session":    func(st *holdout.State, v string) { st.Revisions[rev("1")].Author.Session = v },
		"bundle suite repo": func(st *holdout.State, v string) { st.Revisions[rev("1")].Bundle.Suite.Repo = forge.RepoID(v) },
		"bundle parent":     func(st *holdout.State, v string) { st.Revisions[rev("1")].Bundle.Parent = holdout.Revision(v) },
		"bundle intent":     func(st *holdout.State, v string) { st.Revisions[rev("1")].Bundle.IntentRevision = v },
		"binding id":        func(st *holdout.State, v string) { st.Revisions[rev("1")].Bundle.Scenarios[0].ScenarioID = v },
		"binding layer":     func(st *holdout.State, v string) { st.Revisions[rev("1")].Bundle.Scenarios[0].Layer = v },
		"binding entry":     func(st *holdout.State, v string) { st.Revisions[rev("1")].Bundle.Scenarios[0].Entry = v },
		"binding private":   func(st *holdout.State, v string) { st.Revisions[rev("1")].Bundle.Scenarios[0].Private = []string{v} },
		"correction replaces": func(st *holdout.State, v string) {
			st.Revisions[rev("1")].Bundle.Correction.Replaces = holdout.Revision(v)
		},
		"correction failed run":    func(st *holdout.State, v string) { st.Revisions[rev("1")].Bundle.Correction.FailedRun = v },
		"correction reason":        func(st *holdout.State, v string) { st.Revisions[rev("1")].Bundle.Correction.Reason = v },
		"file path":                func(st *holdout.State, v string) { st.Revisions[rev("1")].Files[0].Path = v },
		"file kind":                func(st *holdout.State, v string) { st.Revisions[rev("1")].Files[0].Kind = holdout.FileKind(v) },
		"file digest":              func(st *holdout.State, v string) { st.Revisions[rev("1")].Files[0].SHA256 = v },
		"reviewer principal":       func(st *holdout.State, v string) { st.Revisions[rev("1")].Review.Reviewer.Principal = v },
		"reviewer session":         func(st *holdout.State, v string) { st.Revisions[rev("1")].Review.Reviewer.Session = v },
		"review intent":            func(st *holdout.State, v string) { st.Revisions[rev("1")].Review.IntentRevision = v },
		"review mismatched":        func(st *holdout.State, v string) { st.Revisions[rev("1")].Review.Mismatched = []string{v} },
		"review reason":            func(st *holdout.State, v string) { st.Revisions[rev("1")].Review.Reason = v },
		"attestor principal":       func(st *holdout.State, v string) { st.Revisions[rev("1")].Attestation.Reviewer.Principal = v },
		"attestor session":         func(st *holdout.State, v string) { st.Revisions[rev("1")].Attestation.Reviewer.Session = v },
		"attested disclosed":       func(st *holdout.State, v string) { st.Revisions[rev("1")].Attestation.Disclosed[v] = true },
		"run record id":            func(st *holdout.State, v string) { st.Runs[run1].Record.RunID = v },
		"run record repo":          func(st *holdout.State, v string) { st.Runs[run1].Record.Suite.Repo = forge.RepoID(v) },
		"run record revision":      func(st *holdout.State, v string) { st.Runs[run1].Record.SuiteRevision = holdout.Revision(v) },
		"run record intent":        func(st *holdout.State, v string) { st.Runs[run1].Record.IntentRevision = v },
		"run record candidate":     func(st *holdout.State, v string) { st.Runs[run1].Record.CandidateSHA = v },
		"run record artifact":      func(st *holdout.State, v string) { st.Runs[run1].Record.ArtifactDigest = v },
		"run record switch":        func(st *holdout.State, v string) { st.Runs[run1].Record.SwitchConfigDigest = v },
		"run record switch key":    func(st *holdout.State, v string) { st.Runs[run1].Record.SwitchKey = v },
		"run record switch config": func(st *holdout.State, v string) { st.Runs[run1].Record.SwitchConfig = v },
		"run record assignment":    func(st *holdout.State, v string) { st.Runs[run1].Record.Assignment = v },
		"attempt assignment":       func(st *holdout.State, v string) { attempt(st, 1).Assignment = v },
		"attempt session":          func(st *holdout.State, v string) { attempt(st, 1).Session = v },
		"outcome symptom key": func(st *holdout.State, v string) {
			attempt(st, 1).Outcome.FailedScenarios = []string{v}
			attempt(st, 1).Outcome.Symptoms = map[string]holdout.Symptom{v: holdout.SymptomError}
		},
		"outcome scenario": func(st *holdout.State, v string) { attempt(st, 1).Outcome.FailedScenarios = []string{v} },
	}
	for name, fn := range strs {
		for _, v := range badTexts() {
			cases = append(cases, mutation{name + " " + strings.ToValidUTF8(strings.ReplaceAll(v, "\x00", "NUL"), "?"), func(st *holdout.State) { fn(st, v) }})
		}
	}
	for _, c := range cases {
		err := b.Update(t.Context(), suiteA, func(st *holdout.State, tx holdout.WriteTx) error {
			*st = fullState()
			c.fn(st)
			return tx.PutFiles(rev("1"), file("hello"))
		})
		if !errors.Is(err, holdout.ErrInvalid) {
			t.Errorf("%s: got %v, want ErrInvalid", c.name, err)
		}
	}
	for _, s := range []holdout.SuiteID{
		{Repo: repoID}, {Repo: "", Issue: 1}, {Repo: "a\x00b", Issue: 1}, {Repo: "\xff", Issue: 1}, {Repo: repoID, Issue: -1},
	} {
		err := b.Update(t.Context(), s, func(*holdout.State, holdout.WriteTx) error { return nil })
		if !errors.Is(err, holdout.ErrInvalid) {
			t.Errorf("suite %q/%d: got %v, want ErrInvalid", s.Repo, s.Issue, err)
		}
	}
	b = reopen()
	if err := b.View(t.Context(), suiteA, func(st *holdout.State, tx holdout.ReadTx) error {
		if st.Head != "" || len(st.Revisions) != 0 || len(st.Runs) != 0 || len(st.Disclosed) != 0 {
			t.Error("an unstorable update stored state")
		}
		if _, ok := tx.Files(rev("1")); ok {
			t.Error("an unstorable update stored blobs")
		}
		return nil
	}); err != nil {
		t.Fatal(err)
	}

	blobRules(t, b, reopen)
}

// blobRules checks the blob rules of CheckStorableFiles: more than MaxFiles files, or bad text in the path or kind, is
// ErrInvalid (the size, sum, path-length and kind bounds are covered through blobBoundRules), the same transaction can
// still commit afterwards, and binary bytes round-trip exactly.
func blobRules(t *testing.T, b holdout.Backend, reopen func() holdout.Backend) {
	t.Helper()
	commitFullWith(t, b, func(tx holdout.WriteTx) {
		for _, v := range badTexts() {
			for _, f := range []holdout.File{
				{Path: v, Mode: 0o644, Kind: holdout.KindTest},
				{Path: "ok.go", Mode: 0o644, Kind: holdout.FileKind(v)},
			} {
				if perr := tx.PutFiles(rev("2"), []holdout.File{f}); !errors.Is(perr, holdout.ErrInvalid) {
					t.Errorf("PutFiles(%q, %q): got %v, want ErrInvalid", f.Path, f.Kind, perr)
				}
			}
		}
	})
	storedEquals(t, reopen(), fullState())

	// More than MaxFiles files is ErrInvalid on every backend, and nothing is stored for the revision.
	many := make([]holdout.File, holdout.MaxFiles+1)
	for i := range many {
		many[i] = holdout.File{Path: blobTestPath, Mode: 0o644, Kind: holdout.KindTest, Bytes: []byte("x")}
	}
	if err := b.Update(t.Context(), suiteB, func(_ *holdout.State, tx holdout.WriteTx) error {
		return tx.PutFiles(rev("4"), many)
	}); !errors.Is(err, holdout.ErrInvalid) {
		t.Errorf("PutFiles with MaxFiles+1 files: got %v, want ErrInvalid", err)
	}
	if err := reopen().View(t.Context(), suiteB, func(_ *holdout.State, tx holdout.ReadTx) error {
		if files, ok := tx.Files(rev("4")); ok {
			t.Errorf("a refused PutFiles left %d files", len(files))
		}
		return nil
	}); err != nil {
		t.Fatal(err)
	}

	blobBoundRules(t, b, reopen)

	// Binary bytes round-trip exactly.
	bin := []holdout.File{
		{Path: "a.bin", Mode: 0o644, Kind: holdout.KindFixture, Bytes: []byte{0x00, 0xff, 0x00, 0xfe, 0x80}},
		{Path: "b.bin", Mode: 0o644, Kind: holdout.KindFixture, Bytes: nil},
		{Path: "c.bin", Mode: 0o755, Kind: holdout.KindTest, Bytes: []byte("\xff\x00")},
	}
	if err := b.Update(t.Context(), suiteB, func(_ *holdout.State, tx holdout.WriteTx) error { return tx.PutFiles(rev("3"), bin) }); err != nil {
		t.Fatal(err)
	}
	if err := reopen().View(t.Context(), suiteB, func(_ *holdout.State, tx holdout.ReadTx) error {
		got, ok := tx.Files(rev("3"))
		if !ok || len(got) != len(bin) {
			t.Fatalf("binary blobs: ok=%v len=%d", ok, len(got))
		}
		for i := range bin {
			if got[i].Path != bin[i].Path || got[i].Mode != bin[i].Mode || got[i].Kind != bin[i].Kind || !bytes.Equal(got[i].Bytes, bin[i].Bytes) {
				t.Errorf("binary file %d changed", i)
			}
		}
		return nil
	}); err != nil {
		t.Fatal(err)
	}
}

// blobBoundRules checks the remaining bounds of CheckStorableFiles.
func blobBoundRules(t *testing.T, b holdout.Backend, reopen func() holdout.Backend) {
	t.Helper()
	// Each bound is ErrInvalid on every backend, stores nothing for the revision and leaves the transaction able to
	// commit: a file past MaxFileBytes, a sum past MaxBundleBytes, a path past MaxPathBytes and an undefined kind.
	chunk := make([]byte, holdout.MaxFileBytes)
	sum := make([]holdout.File, holdout.MaxBundleBytes/holdout.MaxFileBytes+1)
	for i := range sum {
		sum[i] = holdout.File{Path: blobTestPath, Mode: 0o644, Kind: holdout.KindTest, Bytes: chunk}
	}
	bounds := map[string][]holdout.File{
		"a file of MaxFileBytes+1":  {{Path: blobTestPath, Mode: 0o644, Kind: holdout.KindTest, Bytes: make([]byte, holdout.MaxFileBytes+1)}},
		"a sum over MaxBundleBytes": sum,
		"a path of MaxPathBytes+1":  {{Path: strings.Repeat("p", holdout.MaxPathBytes+1), Mode: 0o644, Kind: holdout.KindTest, Bytes: []byte("x")}},
		"kind bogus":                {{Path: blobTestPath, Mode: 0o644, Kind: blobBogusKind, Bytes: []byte("x")}},
	}
	for name, files := range bounds {
		if err := b.Update(t.Context(), suiteB, func(_ *holdout.State, tx holdout.WriteTx) error {
			if perr := tx.PutFiles(rev("5"), files); !errors.Is(perr, holdout.ErrInvalid) {
				t.Errorf("PutFiles with %s: got %v, want ErrInvalid", name, perr)
			}
			return nil // the refusal left the transaction able to commit
		}); err != nil {
			t.Errorf("commit after a refused PutFiles with %s: %v", name, err)
		}
	}
	if err := reopen().View(t.Context(), suiteB, func(_ *holdout.State, tx holdout.ReadTx) error {
		if files, ok := tx.Files(rev("5")); ok {
			t.Errorf("a refused PutFiles left %d files", len(files))
		}
		return nil
	}); err != nil {
		t.Fatal(err)
	}
}

// unrepresentableLookups checks that text no record could hold is simply not found, with no error (INT-6): a
// durable backend must not turn a runner's odd run ID into a database error or a match.
func unrepresentableLookups(t *testing.T, b holdout.Backend) {
	t.Helper()
	if err := b.Update(t.Context(), suiteA, func(st *holdout.State, _ holdout.WriteTx) error {
		withRun(st, suiteA, run1, 1, "asg-1")
		return nil
	}); err != nil {
		t.Fatal(err)
	}
	check := func(where string, tx holdout.ReadTx) {
		for _, v := range badTexts() {
			if s, ok := tx.RunSuite(v); ok || s != (holdout.SuiteID{}) {
				t.Errorf("%s: RunSuite(%q) = %v, %v", where, v, s, ok)
			}
			if tx.AssignmentBound(v) {
				t.Errorf("%s: AssignmentBound(%q) = true", where, v)
			}
		}
	}
	if err := b.View(t.Context(), suiteA, func(_ *holdout.State, tx holdout.ReadTx) error { check("view", tx); return nil }); err != nil {
		t.Fatal(err)
	}
	if err := b.Update(t.Context(), suiteA, func(_ *holdout.State, tx holdout.WriteTx) error { check("update", tx); return nil }); err != nil {
		t.Fatal(err)
	}
	for _, v := range badTexts() {
		if s, ok, err := b.SuiteOfRun(t.Context(), v); ok || err != nil || s != (holdout.SuiteID{}) {
			t.Errorf("SuiteOfRun(%q) = %v, %v, %v", v, s, ok, err)
		}
	}
}

// statusTransitions checks that a terminal status cannot be left at commit (INT-6, INT-9): a rejected revision
// cannot become active, and what was stored is unchanged.
func statusTransitions(t *testing.T, b holdout.Backend, reopen func() holdout.Backend) {
	t.Helper()
	commitFull(t, b)
	start := fullState()
	rec := fullState().Revisions[rev("0")]
	rec.Revision, rec.Status, rec.Review = rev("2"), holdout.StatusProposed, nil
	if err := b.Update(t.Context(), suiteA, func(st *holdout.State, _ holdout.WriteTx) error {
		st.Revisions[rev("2")] = rec
		return nil
	}); err != nil {
		t.Fatal(err)
	}
	rejected := fullState().Revisions[rev("0")]
	rejected.Revision, rejected.Status = rev("2"), holdout.StatusRejected
	rejected.Review = &holdout.ReviewRecord{Reviewer: rejected.Review.Reviewer, Verdict: holdout.VerdictReject, IntentRevision: intent1, At: rejected.ProposedAt}
	if err := b.Update(t.Context(), suiteA, func(st *holdout.State, _ holdout.WriteTx) error {
		st.Revisions[rev("2")].Review, st.Revisions[rev("2")].Status = rejected.Review, holdout.StatusRejected
		return nil
	}); err != nil {
		t.Fatal(err)
	}
	start.Revisions[rev("2")] = rejected
	for _, to := range []holdout.Status{holdout.StatusActive, holdout.StatusProposed, holdout.StatusStale} {
		err := b.Update(t.Context(), suiteA, func(st *holdout.State, _ holdout.WriteTx) error {
			st.Revisions[rev("2")].Status = to
			return nil
		})
		if !errors.Is(err, holdout.ErrConflict) {
			t.Errorf("rejected -> %s: got %v, want ErrConflict", to, err)
		}
	}
	storedEquals(t, reopen(), start)
}

// integerRange checks that a value past the 32-bit columns is ErrInvalid and not a database error (NFR-4).
func integerRange(t *testing.T, b holdout.Backend) {
	t.Helper()
	big := holdout.SuiteID{Repo: repoID, Issue: math.MaxInt32 + 1}
	err := b.Update(t.Context(), big, func(*holdout.State, holdout.WriteTx) error { return nil })
	if !errors.Is(err, holdout.ErrInvalid) {
		t.Errorf("issue past MaxInt32: got %v, want ErrInvalid", err)
	}
}
