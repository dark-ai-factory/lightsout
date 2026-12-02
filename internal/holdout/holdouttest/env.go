// Copyright 2026 The Lightsout Authors
// SPDX-License-Identifier: Apache-2.0

package holdouttest

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"errors"
	"fmt"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/elliott-davis/lightsout/internal/audit"
	"github.com/elliott-davis/lightsout/internal/forge"
	"github.com/elliott-davis/lightsout/internal/holdout"
	"github.com/elliott-davis/lightsout/internal/store"
)

const (
	repo      = forge.RepoID("github:1")
	otherRepo = forge.RepoID("github:2")
	// badRepo is not valid UTF-8, so the audit log refuses a record that names it (NFR-4).
	badRepo  = forge.RepoID("github:1\xff")
	intentV1 = "intent-1"
	intentV2 = "intent-2"
	secret   = "SECRET-ASSERTION-BODY-do-not-leak"
)

var (
	suite  = holdout.SuiteID{Repo: repo, Issue: 7}
	suite8 = holdout.SuiteID{Repo: repo, Issue: 8}

	badSuite = holdout.SuiteID{Repo: badRepo, Issue: 1}
)

// fakeVerifier maps credentials to workloads. An unknown credential is unverified.
type fakeVerifier struct {
	m map[holdout.Credential]holdout.Workload
}

func (f fakeVerifier) Verify(_ context.Context, c holdout.Credential) (holdout.Workload, error) {
	if asg, ok := strings.CutPrefix(string(c), "runner:"); ok { // a runner for any assignment
		return holdout.Workload{Role: holdout.RoleAcceptanceRunner, Repo: repo, Principal: principalRunner, Session: "s-" + asg, Assignment: asg}, nil
	}
	w, ok := f.m[c]
	if !ok {
		return holdout.Workload{}, errors.New("unverified")
	}
	return w, nil
}

type fakeIntents struct {
	mu    sync.Mutex
	st    holdout.IntentState
	err   error        // when set, Current fails with it
	calls atomic.Int64 // Current calls
}

func (f *fakeIntents) Current(context.Context, holdout.SuiteID) (holdout.IntentState, error) {
	f.calls.Add(1)
	f.mu.Lock()
	defer f.mu.Unlock()
	if f.err != nil {
		return holdout.IntentState{}, f.err
	}
	return f.st, nil
}

func (f *fakeIntents) fail(err error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.err = err
}

func (f *fakeIntents) set(st holdout.IntentState) {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.st = st
}

// countingBackend counts every backend call.
type countingBackend struct {
	holdout.Backend
	calls  atomic.Int64
	suites atomic.Int64 // View and Update calls: reads or writes of suite state
	files  atomic.Int64 // WriteTx.Files calls made inside Update: reads of private file blobs
	audit  *failAudit   // while armed, the transaction's own auditor fails too
}

func (c *countingBackend) View(ctx context.Context, s holdout.SuiteID, fn func(*holdout.State, holdout.ReadTx) error) error {
	c.calls.Add(1)
	c.suites.Add(1)
	return c.Backend.View(ctx, s, fn)
}

func (c *countingBackend) Update(ctx context.Context, s holdout.SuiteID, fn func(*holdout.State, holdout.WriteTx) error) error {
	c.calls.Add(1)
	c.suites.Add(1)
	hooks := txHooks{
		files: func(_ holdout.Revision, files []holdout.File, ok bool) ([]holdout.File, bool) {
			c.files.Add(1)
			return files, ok
		},
		append: func(ctx context.Context, r audit.Record, next func(context.Context, audit.Record) (audit.Entry, error)) (audit.Entry, error) {
			if c.audit != nil && c.audit.fail.Load() {
				return audit.Entry{}, errDiskFull
			}
			return next(ctx, r)
		},
	}
	return c.Backend.Update(ctx, s, func(st *holdout.State, tx holdout.WriteTx) error {
		return fn(st, wrapTx(tx, hooks))
	})
}

func (c *countingBackend) SuiteOfRun(ctx context.Context, id string) (holdout.SuiteID, bool, error) {
	c.calls.Add(1)
	return c.Backend.SuiteOfRun(ctx, id)
}

var errDiskFull = errors.New("disk full")

// failAudit fails every append while armed.
type failAudit struct {
	inner holdout.Auditor
	fail  atomic.Bool
}

func (f *failAudit) Append(ctx context.Context, r audit.Record) (audit.Entry, error) {
	if f.fail.Load() {
		return audit.Entry{}, errDiskFull
	}
	return f.inner.Append(ctx, r)
}

type env struct {
	t       *testing.T
	store   *holdout.Store
	backend *countingBackend // counts calls; wraps the harness backend
	top     holdout.Backend  // backend with the harness backend's capabilities, the store's own
	raw     holdout.Backend  // the harness backend itself, uncounted
	intents *fakeIntents
	issues  *Issues // the store's issue resolver
	audit   *failAudit
	nb      NewBackend
	b       Backend
	now     *time.Time
	halt    *fakeHalt
	limits  *Limits // the store's revision limits; a test sets a suite's limit here
}

var workloads = map[holdout.Credential]holdout.Workload{
	"qe":                 {Role: holdout.RoleQE, Repo: repo, Assignment: suite.Assignment(), Principal: principalQE, Session: sessionQE},
	credQE2:              {Role: holdout.RoleQE, Repo: repo, Assignment: suite.Assignment(), Principal: principalQE, Session: "s-qe-2"},
	credQEOther:          {Role: holdout.RoleQE, Repo: otherRepo, Principal: principalQE, Session: "s-qe-o"},
	credReviewer:         {Role: holdout.RoleScenarioReviewer, Repo: repo, Assignment: suite.Assignment(), Principal: principalReviewer, Session: sessionRev},
	credRevSamePrincipal: {Role: holdout.RoleScenarioReviewer, Repo: repo, Assignment: suite.Assignment(), Principal: principalQE, Session: sessionRev},
	credRevSameSession:   {Role: holdout.RoleScenarioReviewer, Repo: repo, Assignment: suite.Assignment(), Principal: principalReviewer, Session: sessionQE},
	credRevOther:         {Role: holdout.RoleScenarioReviewer, Repo: otherRepo, Principal: principalReviewer, Session: "s-rev-o"},
	credScheduler:        {Role: holdout.RoleAcceptanceScheduler, Repo: repo, Principal: principalSched, Session: sessionSched},
	credRunnerA:          {Role: holdout.RoleAcceptanceRunner, Repo: repo, Principal: principalRunner, Session: sessionR1, Assignment: asg1},
	credRunnerB:          {Role: holdout.RoleAcceptanceRunner, Repo: repo, Principal: principalRunner, Session: "s-r2", Assignment: asg2},
	credSchedOther:       {Role: holdout.RoleAcceptanceScheduler, Repo: otherRepo, Principal: principalSched, Session: "s-sch-o"},
	"runner-s1":          {Role: holdout.RoleAcceptanceRunner, Repo: repo, Principal: principalRunner, Session: sessionR1, Assignment: asg2},
	"qe-bad":             {Role: holdout.RoleQE, Repo: repo, Assignment: holdout.SuiteID{Repo: repo}.Assignment(), Principal: principalQE, Session: "s-qe-bad"},
	credRunnerOther:      {Role: holdout.RoleAcceptanceRunner, Repo: otherRepo, Principal: principalRunner, Session: "s-r3", Assignment: asg1},
	credQE8:              {Role: holdout.RoleQE, Repo: repo, Assignment: suite8.Assignment(), Principal: principalQE, Session: "s-qe-8"},
	credReviewer8:        {Role: holdout.RoleScenarioReviewer, Repo: repo, Assignment: suite8.Assignment(), Principal: principalReviewer, Session: "s-rev-8"},
	credQESibling:        {Role: holdout.RoleQE, Repo: repo, Assignment: suite8.Assignment(), Principal: principalQE, Session: "s-qe-sib"},
	credCoder:            {Role: roleCoder, Repo: repo, Principal: roleCoder, Session: "s-c"},
	credPRReviewer:       {Role: "pr-reviewer", Repo: repo, Principal: "prr", Session: "s-p"},
	credSpec:             {Role: "spec-writer", Repo: repo, Principal: principalSpec, Session: "s-s"},
	"ci":                 {Role: "ci", Repo: repo, Principal: "ci", Session: "s-ci"},
	credHuman:            {Role: roleHuman, Repo: repo, Principal: "github:1", Session: "s-h"},
	credQEBadRepo:        {Role: holdout.RoleQE, Repo: badRepo, Assignment: badSuite.Assignment(), Principal: principalQE, Session: "s-qe-bad-repo"},
	credReviewerBadRepo:  {Role: holdout.RoleScenarioReviewer, Repo: badRepo, Assignment: badSuite.Assignment(), Principal: principalReviewer, Session: "s-rev-bad-repo"},
	credSchedulerBadRepo: {Role: holdout.RoleAcceptanceScheduler, Repo: badRepo, Principal: principalSched, Session: "s-sch-bad-repo"},
	credQEBadTemplate:    {Role: holdout.RoleQE, Repo: repo, Assignment: suite.Assignment(), Principal: principalQE, Session: "s-qe-bad-tpl", TemplateVersion: "v\xff"},
	"no-session":         {Role: holdout.RoleQE, Repo: repo, Assignment: suite.Assignment(), Principal: principalQE},
}

func newEnv(t *testing.T, nb NewBackend) *env {
	t.Helper()
	now := time.Date(2026, 11, 22, 12, 0, 0, 0, time.UTC)
	e := &env{t: t, now: &now, halt: &fakeHalt{}, nb: nb, limits: &Limits{}}
	e.b = nb(t, func() time.Time { return *e.now })
	e.raw = e.b.Backend
	e.audit = &failAudit{inner: e.b.Audit}
	e.backend = &countingBackend{Backend: e.raw, audit: e.audit}
	e.top = wrapBackend(e.raw, e.backend)
	e.intents = &fakeIntents{st: approved(intentV1)}
	e.issues = &Issues{}
	e.store = e.storeOn(e.top)
	return e
}

func approved(intent string) holdout.IntentState {
	return holdout.IntentState{Approved: intent, ScenarioIDs: []string{sc1, sc2}}
}

func bundle(parent holdout.Revision, intent string) holdout.Bundle {
	return holdout.Bundle{
		Suite: suite, Parent: parent, IntentRevision: intent,
		Scenarios: []holdout.Binding{
			{ScenarioID: sc2, Layer: layerCypress, Entry: caseB, Private: []string{"case-b2"}},
			{ScenarioID: sc1, Layer: layerGoIntegration, Entry: caseA, Private: []string{caseA2, "case-a3"}},
		},
		Files: []holdout.File{
			{Path: "tests/b_test.go", Mode: 0o644, Kind: holdout.KindTest, Bytes: []byte("package b // " + secret)},
			{Path: "fixtures/data.json", Mode: 0o644, Kind: holdout.KindFixture, Bytes: []byte(`{"k":"` + secret + `"}`)},
		},
	}
}

// isDurable reports whether b is a holdout.DurableBackend, which is what a store over it must demand.
func isDurable(b holdout.Backend) bool {
	_, ok := b.(holdout.DurableBackend)
	return ok
}

// wrap makes w, a wrapper over the harness backend, carry the harness backend's durability.
func (e *env) wrap(w holdout.Backend) holdout.Backend { return wrapBackend(e.raw, w) }

// storeOn returns a store over the same collaborators with another backend (a wrapper), for fault injection.
func (e *env) storeOn(b holdout.Backend) *holdout.Store { return e.storeWith(b, nil) }

// storeWith is storeOn with tweak applied to the configuration first, if it is not nil.
func (e *env) storeWith(b holdout.Backend, tweak func(*holdout.Config)) *holdout.Store {
	e.t.Helper()
	cfg := holdout.Config{
		LayerCaps: LayerCaps(), Limits: e.limits, Halt: e.halt, Backend: b, Verifier: fakeVerifier{m: workloads}, Intents: e.intents, Issues: e.issues, Audit: e.audit,
		Clock: func() time.Time { return *e.now }, GrantTTL: time.Hour, MaxRunDuration: 30 * time.Minute,
		AllowNonDurable: !isDurable(b),
	}
	if tweak != nil {
		tweak(&cfg)
	}
	st, err := holdout.New(cfg)
	if err != nil {
		e.t.Fatal(err)
	}
	return st
}

// entries returns every audit entry the backend's chains hold, ordered within each chain only.
func (e *env) entries() []audit.Entry {
	e.t.Helper()
	return e.b.Entries(e.t)
}

func (e *env) ctx() context.Context { return e.t.Context() }

func (e *env) propose(b holdout.Bundle) holdout.Revision {
	e.t.Helper()
	r, err := e.store.Propose(e.ctx(), "qe", b)
	if err != nil {
		e.t.Fatalf("propose: %v", err)
	}
	return r
}

func (e *env) review(cred holdout.Credential, rev holdout.Revision, intent string) error {
	_, err := e.store.Review(e.ctx(), cred, holdout.ReviewRequest{
		Suite: suite, Revision: rev, IntentRevision: intent, Verdict: holdout.VerdictApprove,
	})
	return err
}

// active proposes and approves a first revision.
func (e *env) active() holdout.Revision {
	e.t.Helper()
	rev := e.propose(bundle("", intentV1))
	if err := e.review(credReviewer, rev, intentV1); err != nil {
		e.t.Fatalf("review: %v", err)
	}
	return rev
}

func runRecord(rev holdout.Revision, runID, assignment string) holdout.RunRecord {
	return holdout.RunRecord{
		RunID: runID, Suite: suite, SuiteRevision: rev, IntentRevision: intentV1,
		CandidateSHA:       strings.Repeat("a", 40),
		ArtifactDigest:     "sha256:" + strings.Repeat("b", 64),
		SwitchConfigDigest: "sha256:" + strings.Repeat("c", 64),
		SwitchKey:          testSwitchKey,
		SwitchConfig:       testSwitchConfig,
		Assignment:         assignment,
	}
}

// testSwitchKey and testSwitchConfig are a feature key and a canonical SwitchConfig v2 text. holdout must not import
// acceptance, so the text is a literal; only its JSON validity and bounds matter here.
const (
	testSwitchKey    = "feature-a"
	testSwitchConfig = `{"v":2,"sha":"` + "aaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaa" + `","flag_set":"sha256:` +
		"cccccccccccccccccccccccccccccccccccccccccccccccccccccccccccccccc" + `","feature":"feature-a","overrides":[{"key":"feature-a","variant":"on"}]}`
)

func (e *env) grant(rev holdout.Revision, runID, assignment string) holdout.Grant {
	e.t.Helper()
	g, err := e.store.IssueGrant(e.ctx(), credScheduler, runRecord(rev, runID, assignment))
	if err != nil {
		e.t.Fatalf("issue grant: %v", err)
	}
	return g
}

func (e *env) auditText() string {
	e.t.Helper()
	var sb strings.Builder
	allEntries := e.entries()
	for i := range allEntries {
		en := &allEntries[i]
		fmt.Fprintf(&sb, "%+v\n", *en)
	}
	return sb.String()
}

// running is a halt state that is never halted.
type running struct{}

func (running) HaltedShared(context.Context, store.SharedReader) (bool, error) { return false, nil }
func (running) HaltedNow(context.Context) (bool, error)                        { return false, nil }

// failOut is a failing outcome for the given public scenario IDs, each with the mismatch symptom (PIP-15).
func failOut(ids []string) holdout.Outcome {
	o := holdout.Outcome{FailedScenarios: ids, Symptoms: map[string]holdout.Symptom{}}
	for _, id := range ids {
		o.Symptoms[id] = holdout.SymptomMismatch
	}
	return o
}

func sha256Hex(b []byte) string {
	s := sha256.Sum256(b)
	return hex.EncodeToString(s[:])
}
