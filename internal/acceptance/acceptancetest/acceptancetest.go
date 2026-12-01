// Copyright 2026 The Lightsout Authors
// SPDX-License-Identifier: Apache-2.0

// Package acceptancetest gives tests of the acceptance runner's ports a real holdout store over the in-memory backend,
// with one approved suite, so a test can open a real [holdout.Reader] and run a real [acceptance.Runner]. It is for
// tests only.
package acceptancetest

import (
	"context"
	"errors"
	"fmt"
	"strconv"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/elliott-davis/lightsout/internal/acceptance"
	"github.com/elliott-davis/lightsout/internal/audit"
	"github.com/elliott-davis/lightsout/internal/forge"
	"github.com/elliott-davis/lightsout/internal/holdout"
	"github.com/elliott-davis/lightsout/internal/holdout/memholdout"
	"github.com/elliott-davis/lightsout/internal/store"
)

// IntentRevision is the approved intent revision of the suite.
const IntentRevision = "intent-1"

// MaxRunDuration is how long an opened attempt may take to report.
const MaxRunDuration = 30 * time.Minute

// Holdouts is a holdout store with one approved suite.
type Holdouts struct {
	Store    *holdout.Store
	Suite    holdout.SuiteID
	Revision holdout.Revision

	t       testing.TB
	mu      sync.Mutex
	now     time.Time
	scenIDs []string
}

type intents struct{ ids []string }

func (i intents) Current(context.Context, holdout.SuiteID) (holdout.IntentState, error) {
	return holdout.IntentState{Approved: IntentRevision, ScenarioIDs: i.ids}, nil
}

type verifier struct{ h *Holdouts }

func (v verifier) Verify(_ context.Context, c holdout.Credential) (holdout.Workload, error) {
	suite := v.h.Suite
	if asg, ok := strings.CutPrefix(string(c), "runner:"); ok {
		return holdout.Workload{Role: holdout.RoleAcceptanceRunner, Repo: suite.Repo, Principal: "runner", Session: "s-" + asg, Assignment: asg}, nil
	}
	switch c {
	case "scheduler":
		return holdout.Workload{Role: holdout.RoleAcceptanceScheduler, Repo: suite.Repo, Principal: "acceptance-scheduler", Session: "s-sch"}, nil
	case "qe":
		return holdout.Workload{Role: holdout.RoleQE, Repo: suite.Repo, Assignment: suite.Assignment(), Principal: "qe-agent", Session: "s-qe"}, nil
	case "reviewer":
		return holdout.Workload{Role: holdout.RoleScenarioReviewer, Repo: suite.Repo, Assignment: suite.Assignment(), Principal: "rev-agent", Session: "s-rev"}, nil
	}
	return holdout.Workload{}, errors.New("unverified")
}

// New returns a store with the bundle approved. The bundle's Suite and IntentRevision are set here.
func New(tb testing.TB, repo forge.RepoID, issue int, b holdout.Bundle) *Holdouts {
	tb.Helper()
	h := &Holdouts{t: tb, Suite: holdout.SuiteID{Repo: repo, Issue: issue}, now: time.Date(2026, 11, 30, 12, 0, 0, 0, time.UTC)}
	for _, s := range b.Scenarios {
		h.scenIDs = append(h.scenIDs, s.ScenarioID)
	}
	log, err := audit.New(audit.NewMemory(), h.Now)
	if err != nil {
		tb.Fatal(err)
	}
	h.Store, err = holdout.New(holdout.Config{
		Halt: running{}, Backend: memholdout.New(), Verifier: verifier{h}, Intents: intents{h.scenIDs}, Audit: log, Clock: h.Now,
		GrantTTL: time.Hour, MaxRunDuration: MaxRunDuration,
	})
	if err != nil {
		tb.Fatal(err)
	}
	b.Suite, b.IntentRevision = h.Suite, IntentRevision
	rev, err := h.Store.Propose(tb.Context(), "qe", b)
	if err != nil {
		tb.Fatalf("propose: %v", err)
	}
	if _, err = h.Store.Review(tb.Context(), "reviewer", holdout.ReviewRequest{Suite: h.Suite, Revision: rev, IntentRevision: IntentRevision, Verdict: holdout.VerdictApprove}); err != nil {
		tb.Fatalf("review: %v", err)
	}
	h.Revision = rev
	return h
}

// Now is the store's clock.
func (h *Holdouts) Now() time.Time {
	h.mu.Lock()
	defer h.mu.Unlock()
	return h.now
}

// Advance moves the store's clock forward.
func (h *Holdouts) Advance(d time.Duration) {
	h.mu.Lock()
	defer h.mu.Unlock()
	h.now = h.now.Add(d)
}

// Pins are the public inputs a run is granted for.
type Pins struct {
	RunID, SwitchKey                                 string
	CandidateSHA, ArtifactDigest, SwitchConfigDigest string
}

// Grant issues attempt n of the run (attempt 1 starts it) and returns the job a dispatcher would hand the runner.
func (h *Holdouts) Grant(p Pins, attempt int) acceptance.Job {
	h.t.Helper()
	asg := fmt.Sprintf("%s-asg-%d", p.RunID, attempt)
	g, err := h.Store.IssueGrant(h.t.Context(), "scheduler", holdout.RunRecord{
		RunID: p.RunID, Suite: h.Suite, SuiteRevision: h.Revision, IntentRevision: IntentRevision,
		CandidateSHA: p.CandidateSHA, ArtifactDigest: p.ArtifactDigest, SwitchConfigDigest: p.SwitchConfigDigest, Assignment: asg,
	})
	if err != nil {
		h.t.Fatalf("issue grant: %v", err)
	}
	return acceptance.Job{
		RunID: p.RunID, Attempt: g.Attempt, Assignment: asg, Repo: h.Suite.Repo, Issue: h.Suite.Issue, SwitchKey: p.SwitchKey,
		CandidateSHA: p.CandidateSHA, ArtifactDigest: p.ArtifactDigest, SwitchConfigDigest: p.SwitchConfigDigest,
	}
}

// Result is the run's public result, read as the scheduler.
func (h *Holdouts) Result(runID string) holdout.RunResult {
	h.t.Helper()
	res, err := h.Store.RunResult(h.t.Context(), "scheduler", runID)
	if err != nil {
		h.t.Fatalf("run result: %v", err)
	}
	return res
}

// Credentials issues the runner credential of an assignment.
func (h *Holdouts) Credentials() acceptance.RunnerCredentials { return credentials{} }

type credentials struct{}

func (credentials) RunnerCredential(_ context.Context, _ forge.RepoID, assignment string) (holdout.Credential, error) {
	return holdout.Credential("runner:" + assignment), nil
}

// Running is a halt reader that reports a running installation until Halt is called.
type Running struct {
	mu     sync.Mutex
	halted bool
	err    error
	rev    int
}

// StateNow implements [acceptance.HaltState]. The revision moves on every halt or resume transition.
func (r *Running) StateNow(context.Context) (halted bool, revision string, err error) {
	r.mu.Lock()
	defer r.mu.Unlock()
	return r.halted, "rev-" + strconv.Itoa(r.rev), r.err
}

// HaltedNow implements [acceptance.Halt].
func (r *Running) HaltedNow(context.Context) (bool, error) {
	r.mu.Lock()
	defer r.mu.Unlock()
	return r.halted, r.err
}

// Halt makes HaltedNow report a halt.
func (r *Running) Halt() {
	r.mu.Lock()
	defer r.mu.Unlock()
	if !r.halted {
		r.rev++
	}
	r.halted = true
}

// Resume makes HaltedNow report a running installation.
func (r *Running) Resume() {
	r.mu.Lock()
	defer r.mu.Unlock()
	if r.halted {
		r.rev++
	}
	r.halted, r.err = false, nil
}

// FailRead makes HaltedNow return an error.
func (r *Running) FailRead(err error) {
	r.mu.Lock()
	defer r.mu.Unlock()
	r.err = err
}

// Waker counts wakes.
type Waker struct {
	mu sync.Mutex
	n  int
}

// Wake implements [acceptance.Waker].
func (w *Waker) Wake(context.Context, forge.RepoID, int) error {
	w.mu.Lock()
	defer w.mu.Unlock()
	w.n++
	return nil
}

// Wakes is how many times Wake was called.
func (w *Waker) Wakes() int {
	w.mu.Lock()
	defer w.mu.Unlock()
	return w.n
}

// running is a halt state that is never halted.
type running struct{}

func (running) HaltedShared(context.Context, store.SharedReader) (bool, error) { return false, nil }
func (running) HaltedNow(context.Context) (bool, error)                        { return false, nil }
