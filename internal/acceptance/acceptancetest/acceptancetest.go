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
	"github.com/elliott-davis/lightsout/internal/holdout/holdouttest"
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
	caps := holdouttest.LayerCaps()
	for _, s := range b.Scenarios {
		h.scenIDs = append(h.scenIDs, s.ScenarioID)
		if _, ok := caps[s.Layer]; !ok { // the suite binds this layer, so the store caps it at the most it may
			caps[s.Layer] = holdout.MaxScenarios
		}
	}
	log, err := audit.New(audit.NewMemory(), h.Now)
	if err != nil {
		tb.Fatal(err)
	}
	h.Store, err = holdout.New(holdout.Config{
		AllowNonDurable: true,
		LayerCaps:       caps,
		Limits:          holdouttest.FixedLimits(holdout.BaseRevisionLimit),
		Halt:            running{}, Backend: memholdout.New(), Verifier: verifier{h}, Intents: intents{h.scenIDs}, Issues: &holdouttest.Issues{}, Audit: log, Clock: h.Now,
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

// SwitchConfigText builds the canonical SwitchConfig v2 text that serves key on at sha, and its digest, so a fixture's
// text and digest always agree. The flag set is a fixed digest; the text is valid for [holdout.RunRecord]. It fails
// only for a sha or key that is not itself valid.
func SwitchConfigText(sha, key string) (text, digest string, err error) {
	cfg := acceptance.SwitchConfig{
		V: acceptance.SwitchConfigVersion, SHA: sha, FlagSet: "sha256:" + strings.Repeat("d", 64), Feature: key,
		Overrides: []acceptance.Override{{Key: key, Variant: "on"}},
	}
	if text, err = cfg.Canonical(); err != nil {
		return "", "", err
	}
	return text, acceptance.SwitchConfigDigest(text), nil
}

// SwitchConfig is [SwitchConfigText] that fails the test on an error.
func SwitchConfig(tb testing.TB, sha, key string) (text, digest string) {
	tb.Helper()
	text, digest, err := SwitchConfigText(sha, key)
	if err != nil {
		tb.Fatalf("switch config for %q at %q: %v", key, sha, err)
	}
	return text, digest
}

// Candidate is a candidate at sha with a verified-looking artifact digest and the consistent switch configuration text
// and digest for key. It panics on a sha or key that is not valid, which is a bug in the fixture.
func Candidate(sha, artifactDigest, key string) acceptance.Candidate {
	text, digest, err := SwitchConfigText(sha, key)
	if err != nil {
		panic("acceptancetest: " + err.Error())
	}
	return acceptance.Candidate{SHA: sha, ArtifactDigest: artifactDigest, SwitchConfigDigest: digest, SwitchConfig: text}
}

// Pins are the public inputs a run is granted for. An empty SwitchConfig is the canonical text for CandidateSHA and
// SwitchKey ([SwitchConfig]); SwitchConfigDigest is the caller's, because the holdout store pins the digest and the
// text separately.
type Pins struct {
	RunID, SwitchKey                                 string
	CandidateSHA, ArtifactDigest, SwitchConfigDigest string
	SwitchConfig                                     string
}

// Grant issues attempt n of the run (attempt 1 starts it) and returns the job a dispatcher would hand the runner.
func (h *Holdouts) Grant(p Pins, attempt int) acceptance.Job {
	h.t.Helper()
	asg := fmt.Sprintf("%s-asg-%d", p.RunID, attempt)
	if p.SwitchConfig == "" {
		p.SwitchConfig, _ = SwitchConfig(h.t, p.CandidateSHA, p.SwitchKey)
	}
	g, err := h.Store.IssueGrant(h.t.Context(), "scheduler", holdout.RunRecord{
		RunID: p.RunID, Suite: h.Suite, SuiteRevision: h.Revision, IntentRevision: IntentRevision,
		CandidateSHA: p.CandidateSHA, ArtifactDigest: p.ArtifactDigest, SwitchConfigDigest: p.SwitchConfigDigest,
		SwitchKey: p.SwitchKey, SwitchConfig: p.SwitchConfig, Assignment: asg,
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
