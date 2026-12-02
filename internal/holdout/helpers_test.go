// Copyright 2026 The Lightsout Authors
// SPDX-License-Identifier: Apache-2.0

package holdout_test

import (
	"context"
	"errors"
	"strings"
	"sync"
	"time"

	"github.com/elliott-davis/lightsout/internal/audit"
	"github.com/elliott-davis/lightsout/internal/forge"
	"github.com/elliott-davis/lightsout/internal/holdout"
	"github.com/elliott-davis/lightsout/internal/store"
)

// These fakes serve the tests of pure functions and constructors, which never build a Store over a backend. The
// Store scenarios have their own fixtures in package holdouttest.

const (
	repo     = forge.RepoID("github:1")
	intentV1 = "intent-1"
	secret   = "SECRET-ASSERTION-BODY-do-not-leak"
	marker   = "MARKER-private-value"
)

var suite = holdout.SuiteID{Repo: repo, Issue: 7}

// workloads is the one credential the constructor tests hand a verifier.
var workloads = map[holdout.Credential]holdout.Workload{
	"qe": {Role: holdout.RoleQE, Repo: repo, Assignment: suite.Assignment(), Principal: "qe-agent", Session: "s-qe"},
	// qe-bad is assigned the suite with issue 0, so its Status call passes authorization and is then refused as invalid.
	"qe-bad": {Role: holdout.RoleQE, Repo: repo, Assignment: holdout.SuiteID{Repo: repo}.Assignment(), Principal: "qe-agent", Session: "s-qe-bad"},
}

// fakeVerifier maps credentials to workloads. An unknown credential is unverified.
type fakeVerifier struct {
	m map[holdout.Credential]holdout.Workload
}

func (f fakeVerifier) Verify(_ context.Context, c holdout.Credential) (holdout.Workload, error) {
	w, ok := f.m[c]
	if !ok {
		return holdout.Workload{}, errors.New("unverified")
	}
	return w, nil
}

// fakeIntents is an intent source that approves everything.
type fakeIntents struct{}

func (*fakeIntents) Current(context.Context, holdout.SuiteID) (holdout.IntentState, error) {
	return holdout.IntentState{Approved: intentV1, ScenarioIDs: []string{"SC-1", "SC-2"}}, nil
}

// running is a halt state that is never halted.
type running struct{}

func (running) HaltedShared(context.Context, store.SharedReader) (bool, error) { return false, nil }

func (running) HaltedNow(context.Context) (bool, error) { return false, nil }

// recordingAudit records every append in memory.
type recordingAudit struct {
	mu   sync.Mutex
	recs []audit.Record
}

func (r *recordingAudit) Append(_ context.Context, rec audit.Record) (audit.Entry, error) {
	r.mu.Lock()
	defer r.mu.Unlock()
	r.recs = append(r.recs, rec)
	return audit.Entry{}, nil
}

type durableWrap struct{ holdout.Backend }

func (durableWrap) Durable() {}

func bundle() holdout.Bundle {
	return holdout.Bundle{
		Suite: suite, IntentRevision: intentV1,
		Scenarios: []holdout.Binding{
			{ScenarioID: "SC-2", Layer: "cypress", Entry: "case-b", Private: []string{"case-b2"}},
			{ScenarioID: "SC-1", Layer: "go-integration", Entry: "case-a", Private: []string{"case-a2", "case-a3"}},
		},
		Files: []holdout.File{
			{Path: "tests/b_test.go", Mode: 0o644, Kind: holdout.KindTest, Bytes: []byte("package b // " + secret)},
			{Path: "fixtures/data.json", Mode: 0o644, Kind: holdout.KindFixture, Bytes: []byte(`{"k":"` + secret + `"}`)},
		},
	}
}

func fixedState() holdout.State {
	at := time.Date(2026, 11, 22, 12, 0, 0, 0, time.UTC)
	author := holdout.Author{Principal: "qe-agent", Session: "s-qe"}
	return holdout.State{
		Head: holdout.Revision("sha256:" + strings.Repeat("1", 64)),
		Revisions: map[holdout.Revision]*holdout.RevisionRecord{
			holdout.Revision("sha256:" + strings.Repeat("1", 64)): {
				Revision: holdout.Revision("sha256:" + strings.Repeat("1", 64)),
				Bundle: holdout.Bundle{
					Suite: suite, IntentRevision: intentV1,
					Scenarios: []holdout.Binding{{ScenarioID: "SC-1", Layer: "go", Entry: "case-a", Private: []string{"case-a2"}}},
				},
				Status: holdout.StatusActive, Author: author, ProposedAt: at,
				Review: &holdout.ReviewRecord{
					Reviewer: holdout.Author{Principal: "rev", Session: "s-rev"}, Verdict: holdout.VerdictApprove,
					IntentRevision: intentV1, Reason: marker, At: at,
				},
				Attestation: &holdout.Attestation{Reviewer: author, Disclosed: map[string]bool{"case-a2": true}, At: at},
			},
		},
		Runs: map[string]*holdout.RunState{"run-1": {
			Record: holdout.RunRecord{RunID: "run-1", Suite: suite, Assignment: "asg-1"},
			Attempts: []holdout.AttemptState{
				{Number: 1, Assignment: "asg-1", ExpiresAt: at, Opened: true, Session: "s-r1", ReportBy: at.Add(time.Hour)},
				{Number: 2, Assignment: "asg-2", ExpiresAt: at},
			},
		}},
		Disclosed: map[string]bool{"case-a2": true},
	}
}
