// Copyright 2026 The Lightsout Authors
// SPDX-License-Identifier: Apache-2.0

package pgstore

import (
	"errors"
	"fmt"
	"reflect"
	"slices"
	"testing"
	"time"

	"github.com/google/go-cmp/cmp"

	"github.com/elliott-davis/lightsout/internal/holdout"
)

// canonicalFields mirrors canonicalState: every field of [holdout.State] whose type is a slice, a map or a time.Time,
// which is where two spellings of one value can differ (nil against empty, one instant in two zones). File.Bytes is
// exempt from the mutation test: CheckStorable refuses Bundle.Files in a State, and canonicalBundle sets the empty
// slice to nil.
var canonicalFields = []string{
	"State.Revisions", "State.Runs", "State.Disclosed", "State.LastReject",
	"RevisionRecord.Files", "RevisionRecord.ProposedAt",
	"Bundle.Scenarios", "Bundle.Files", "Binding.Private", "File.Bytes",
	"ReviewRecord.Mismatched", "ReviewRecord.At",
	"Attestation.Disclosed", "Attestation.At",
	"RunState.Attempts",
	"AttemptState.ExpiresAt", "AttemptState.ReportBy", "AttemptState.ReleasedAt",
	"Outcome.FailedScenarios", "Outcome.Symptoms",
}

var canonicalExempt = []string{"File.Bytes"}

// normalizedFields walks the type graph of root and returns "Struct.Field" for every field whose type, after
// pointers, is a slice, a map or a time.Time. It fails the test on a type canonicalState cannot compare.
func normalizedFields(t *testing.T, root reflect.Type) map[string]bool {
	t.Helper()
	timeType := reflect.TypeFor[time.Time]()
	found := map[string]bool{}
	seen := map[reflect.Type]bool{}
	var walk func(rt reflect.Type)
	walk = func(rt reflect.Type) {
		switch rt.Kind() { //nolint:exhaustive // scalar kinds hold nothing to descend into
		case reflect.Interface, reflect.Func, reflect.Chan, reflect.UnsafePointer:
			t.Fatalf("State reaches a %s (%v): canonicalState cannot compare it, so extend the guard", rt.Kind(), rt)
		case reflect.Pointer, reflect.Slice, reflect.Array:
			walk(rt.Elem())
		case reflect.Map:
			walk(rt.Key())
			walk(rt.Elem())
		case reflect.Struct:
			if rt == timeType || seen[rt] {
				return
			}
			seen[rt] = true
			for f := range rt.Fields() {
				ft := f.Type
				for ft.Kind() == reflect.Pointer {
					ft = ft.Elem()
				}
				if ft == timeType || ft.Kind() == reflect.Slice || ft.Kind() == reflect.Map {
					found[rt.Name()+"."+f.Name] = true
				}
				walk(f.Type)
			}
		}
	}
	walk(root)
	return found
}

func TestCanonicalState_CoversEveryNormalizedField(t *testing.T) { // NFR-4, INT-6
	t.Parallel()
	found := normalizedFields(t, reflect.TypeFor[holdout.State]())
	got := make([]string, 0, len(found))
	for k := range found {
		got = append(got, k)
	}
	slices.Sort(got)
	want := slices.Sorted(slices.Values(canonicalFields))
	if diff := cmp.Diff(want, got); diff != "" {
		t.Errorf("a State field of slice, map or time type is not covered by canonicalState (-allowlist +state):\n%s", diff)
	}
}

func TestNormalizedFields_SeesThroughPointers(t *testing.T) { // NFR-4, INT-6
	t.Parallel()
	type synthetic struct {
		At    *time.Time
		Names *[]string
		Deep  **map[string]int
		Plain string
	}
	got := normalizedFields(t, reflect.TypeFor[synthetic]())
	want := map[string]bool{"synthetic.At": true, "synthetic.Names": true, "synthetic.Deep": true}
	if diff := cmp.Diff(want, got); diff != "" {
		t.Errorf("found fields (-want +got):\n%s", diff)
	}
}

func canonicalBase() holdout.State {
	at := time.Date(2026, 12, 2, 10, 0, 0, 123000, time.UTC)
	rev := holdout.Revision("sha256:" + fmt.Sprintf("%064d", 1))
	reviewer := holdout.Author{Principal: "rev", Session: "s2"}
	return holdout.State{
		Head:       rev,
		LastReject: []string{"SC-9"},
		Disclosed:  map[string]bool{"case-a2": true},
		Revisions: map[holdout.Revision]*holdout.RevisionRecord{rev: {
			Revision: rev, Status: holdout.StatusFrozen, Author: holdout.Author{Principal: "qe", Session: "s1"}, ProposedAt: at,
			Bundle: holdout.Bundle{
				Suite: holdout.SuiteID{Repo: "github:1", Issue: 5}, IntentRevision: "intent-1",
				Scenarios: []holdout.Binding{{ScenarioID: "SC-1", Layer: "go", Entry: "case-a", Private: []string{"case-a2"}}},
			},
			Files: []holdout.FileMeta{{Path: "a_test.go", Mode: 0o644, Kind: holdout.KindTest, Size: 1, SHA256: fmt.Sprintf("%064d", 2)}},
			Review: &holdout.ReviewRecord{
				Reviewer: reviewer, Verdict: holdout.VerdictReject, IntentRevision: "intent-1", Mismatched: []string{"SC-2"}, At: at,
			},
			Attestation: &holdout.Attestation{Reviewer: reviewer, Disclosed: map[string]bool{"case-a2": true}, At: at},
		}},
		Runs: map[string]*holdout.RunState{"run-1": {
			Record: holdout.RunRecord{RunID: "run-1", Suite: holdout.SuiteID{Repo: "github:1", Issue: 5}, SuiteRevision: rev, Assignment: "asg-1"},
			Attempts: []holdout.AttemptState{
				{
					Number: 1, Assignment: "asg-1", Session: "s3", ExpiresAt: at.Add(time.Hour), Opened: true, ReportBy: at.Add(2 * time.Hour),
					Outcome: &holdout.Outcome{
						FailedScenarios: []string{"SC-1"}, Symptoms: map[string]holdout.Symptom{"SC-1": holdout.SymptomMismatch},
					},
				},
				{
					Number: 2, Assignment: "asg-2", ExpiresAt: at.Add(time.Hour),
					Released: holdout.ReleaseFenced, ReleasedAt: at.Add(time.Minute),
				},
			},
		}},
	}
}

func TestCanonicalState_EquatesEquivalentSpellings(t *testing.T) { // NFR-4, INT-6
	t.Parallel()
	zone := time.FixedZone("x", 3600)
	rev := canonicalBase().Head
	// Each mutation spells one field's value another way. A field whose base value is non-empty gets the same instant
	// in another zone; a field that is nil or empty gets an empty, non-nil value, on a copy where it is first emptied.
	// The base is emptied there too, so the pair differs only in the spelling.
	rec := func(s *holdout.State) *holdout.RevisionRecord { return s.Revisions[rev] }
	att := func(s *holdout.State, i int) *holdout.AttemptState { return &s.Runs["run-1"].Attempts[i] }
	mutations := map[string]func(s *holdout.State){
		"State.Revisions":  func(s *holdout.State) { s.Revisions = map[holdout.Revision]*holdout.RevisionRecord{} },
		"State.Runs":       func(s *holdout.State) { s.Runs = map[string]*holdout.RunState{} },
		"State.Disclosed":  func(s *holdout.State) { s.Disclosed = map[string]bool{} },
		"State.LastReject": func(s *holdout.State) { s.LastReject = []string{} },
		"RevisionRecord.Files": func(s *holdout.State) {
			rec(s).Files = []holdout.FileMeta{}
		},
		"RevisionRecord.ProposedAt": func(s *holdout.State) { rec(s).ProposedAt = rec(s).ProposedAt.In(zone) },
		"Bundle.Scenarios": func(s *holdout.State) {
			rec(s).Bundle.Scenarios = []holdout.Binding{}
		},
		"Bundle.Files": func(s *holdout.State) { rec(s).Bundle.Files = []holdout.File{} },
		"Binding.Private": func(s *holdout.State) {
			rec(s).Bundle.Scenarios[0].Private = []string{}
		},
		"ReviewRecord.Mismatched": func(s *holdout.State) { rec(s).Review.Mismatched = []string{} },
		"ReviewRecord.At":         func(s *holdout.State) { rec(s).Review.At = rec(s).Review.At.In(zone) },
		"Attestation.Disclosed": func(s *holdout.State) {
			rec(s).Attestation.Disclosed = map[string]bool{}
		},
		"Attestation.At": func(s *holdout.State) { rec(s).Attestation.At = rec(s).Attestation.At.In(zone) },
		"RunState.Attempts": func(s *holdout.State) {
			s.Runs["run-1"].Attempts = []holdout.AttemptState{}
		},
		"AttemptState.ExpiresAt":  func(s *holdout.State) { att(s, 0).ExpiresAt = att(s, 0).ExpiresAt.In(zone) },
		"AttemptState.ReportBy":   func(s *holdout.State) { att(s, 0).ReportBy = att(s, 0).ReportBy.In(zone) },
		"AttemptState.ReleasedAt": func(s *holdout.State) { att(s, 1).ReleasedAt = att(s, 1).ReleasedAt.In(zone) },
		"Outcome.FailedScenarios": func(s *holdout.State) { att(s, 0).Outcome.FailedScenarios = []string{} },
		"Outcome.Symptoms":        func(s *holdout.State) { att(s, 0).Outcome.Symptoms = map[string]holdout.Symptom{} },
	}
	// emptied says which mutations are empty-spelling ones: the base is emptied the same way (nil) first.
	emptied := map[string]func(s *holdout.State){
		"State.Revisions":         func(s *holdout.State) { s.Revisions = nil },
		"State.Runs":              func(s *holdout.State) { s.Runs = nil },
		"State.Disclosed":         func(s *holdout.State) { s.Disclosed = nil },
		"State.LastReject":        func(s *holdout.State) { s.LastReject = nil },
		"RevisionRecord.Files":    func(s *holdout.State) { rec(s).Files = nil },
		"Bundle.Scenarios":        func(s *holdout.State) { rec(s).Bundle.Scenarios = nil },
		"Bundle.Files":            func(s *holdout.State) { rec(s).Bundle.Files = nil },
		"Binding.Private":         func(s *holdout.State) { rec(s).Bundle.Scenarios[0].Private = nil },
		"ReviewRecord.Mismatched": func(s *holdout.State) { rec(s).Review.Mismatched = nil },
		"Attestation.Disclosed":   func(s *holdout.State) { rec(s).Attestation.Disclosed = nil },
		"RunState.Attempts":       func(s *holdout.State) { s.Runs["run-1"].Attempts = nil },
		"Outcome.FailedScenarios": func(s *holdout.State) { att(s, 0).Outcome.FailedScenarios = nil },
		"Outcome.Symptoms":        func(s *holdout.State) { att(s, 0).Outcome.Symptoms = nil },
	}

	keys := make([]string, 0, len(mutations)+len(canonicalExempt))
	for k := range mutations {
		keys = append(keys, k)
	}
	keys = append(keys, canonicalExempt...)
	slices.Sort(keys)
	if diff := cmp.Diff(slices.Sorted(slices.Values(canonicalFields)), keys); diff != "" {
		t.Fatalf("a field of the allowlist has no mutation, or a mutation names no field (-allowlist +mutations):\n%s", diff)
	}

	for name, mutate := range mutations {
		t.Run(name, func(t *testing.T) {
			t.Parallel()
			base, mutated := canonicalBase(), canonicalBase()
			if empty, ok := emptied[name]; ok {
				empty(&base) // nil on one side, empty and non-nil on the other
				empty(&mutated)
			}
			mutate(&mutated)
			if err := holdoutVerify(&base, &mutated); err != nil {
				t.Errorf("equivalent spellings differ: %v", err)
			}
		})
	}

	negatives := map[string]func(s *holdout.State){
		"ReleasedAt a microsecond later": func(s *holdout.State) { att(s, 1).ReleasedAt = att(s, 1).ReleasedAt.Add(time.Microsecond) },
		"dropped Released cause":         func(s *holdout.State) { att(s, 1).Released = "" },
	}
	for name, mutate := range negatives {
		t.Run(name, func(t *testing.T) {
			t.Parallel()
			base, mutated := canonicalBase(), canonicalBase()
			mutate(&mutated)
			if err := holdoutVerify(&base, &mutated); !errors.Is(err, holdout.ErrInvalid) {
				t.Errorf("a real difference gave %v, want ErrInvalid", err)
			}
		})
	}
}
