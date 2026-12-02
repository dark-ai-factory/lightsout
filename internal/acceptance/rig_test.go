// Copyright 2026 The Lightsout Authors
// SPDX-License-Identifier: Apache-2.0

package acceptance_test

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"log/slog"
	"os"
	"slices"
	"strconv"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/elliott-davis/lightsout/internal/acceptance"
	"github.com/elliott-davis/lightsout/internal/acceptance/acceptancetest"
	"github.com/elliott-davis/lightsout/internal/audit"
	"github.com/elliott-davis/lightsout/internal/authz"
	"github.com/elliott-davis/lightsout/internal/forge"
	"github.com/elliott-davis/lightsout/internal/forge/fake"
	"github.com/elliott-davis/lightsout/internal/holdout"
	"github.com/elliott-davis/lightsout/internal/holdout/holdouttest"
	"github.com/elliott-davis/lightsout/internal/holdout/memholdout"
	"github.com/elliott-davis/lightsout/internal/install"
	"github.com/elliott-davis/lightsout/internal/intake"
	"github.com/elliott-davis/lightsout/internal/loop"
	"github.com/elliott-davis/lightsout/internal/specplan"
	"github.com/elliott-davis/lightsout/internal/store"
	"github.com/elliott-davis/lightsout/internal/store/memstore"
	"github.com/elliott-davis/lightsout/internal/store/storetest"
	"github.com/elliott-davis/lightsout/internal/suitecap"
	"github.com/elliott-davis/lightsout/internal/verify"
)

const (
	forgeName = "github"
	canary    = "CANARY-PRIVATE-7f3a"
	intentV1  = "intent-1"
	planR1    = "plan-r1"
)

var (
	sha1 = strings.Repeat("a", 40)
	sha2 = strings.Repeat("b", 40)
	sha3 = strings.Repeat("c", 40)
	sha4 = strings.Repeat("d", 40)
)

func goodScenarios() []specplan.Scenario {
	return []specplan.Scenario{
		{ID: "toggle", Title: "Toggle", Given: []string{"a user"}, When: []string{"they press it"}, Then: []string{"the page is dark"}},
		{ID: "persist", Title: "Persist", Given: []string{"dark is on"}, When: []string{"they reload"}, Then: []string{"the page is still dark"}},
	}
}

// ---- fakes ----

// verifier maps credentials to workloads for the holdout store.
type verifier struct{ pl *place }

// place is the repository and suite the holdout workloads name. The rig moves it when a feature is transferred.
type place struct {
	mu    sync.Mutex
	repo  forge.RepoID
	suite holdout.SuiteID
}

func (p *place) get() (forge.RepoID, holdout.SuiteID) {
	p.mu.Lock()
	defer p.mu.Unlock()
	return p.repo, p.suite
}

func (p *place) set(repo forge.RepoID, suite holdout.SuiteID) {
	p.mu.Lock()
	defer p.mu.Unlock()
	p.repo, p.suite = repo, suite
}

func (v verifier) Verify(_ context.Context, c holdout.Credential) (holdout.Workload, error) {
	repo, _ := v.pl.get()
	if asg, ok := strings.CutPrefix(string(c), "runner:"); ok {
		return holdout.Workload{Role: holdout.RoleAcceptanceRunner, Repo: repo, Principal: "runner", Session: "s-" + asg, Assignment: asg}, nil
	}
	if asg, ok := strings.CutPrefix(string(c), "coder-runner:"); ok { // a coder that borrowed a runner's assignment
		return holdout.Workload{Role: "coder", Repo: repo, Principal: "coder", Session: "s-c-" + asg, Assignment: asg}, nil
	}
	switch c {
	case "scheduler":
		return holdout.Workload{Role: holdout.RoleAcceptanceScheduler, Repo: repo, Principal: "acceptance-scheduler", Session: "s-sch"}, nil
	case "coder", "pr-reviewer":
		return holdout.Workload{Role: holdout.Role(c), Repo: repo, Principal: string(c), Session: "s-" + string(c)}, nil
	}
	return holdout.Workload{}, errors.New("unverified")
}

type intents struct {
	mu  sync.Mutex
	st  holdout.IntentState
	err error
	// flip, when set, replaces the state after the next Current returns the current one (a one-shot change between reads).
	flip *holdout.IntentState
}

func (i *intents) Current(context.Context, holdout.SuiteID) (holdout.IntentState, error) {
	i.mu.Lock()
	defer i.mu.Unlock()
	st := i.st
	if i.flip != nil {
		i.st, i.flip = *i.flip, nil
	}
	return st, i.err
}

func (i *intents) set(st holdout.IntentState) {
	i.mu.Lock()
	defer i.mu.Unlock()
	i.st = st
}

// credentials issues the test credentials. coder makes RunnerCredential return a coder credential.
type credentials struct{ coder atomic.Bool }

func (*credentials) SchedulerCredential(context.Context, forge.RepoID) (holdout.Credential, error) {
	return "scheduler", nil
}

func (c *credentials) RunnerCredential(_ context.Context, _ forge.RepoID, assignment string) (holdout.Credential, error) {
	if c.coder.Load() {
		return holdout.Credential("coder-runner:" + assignment), nil
	}
	return holdout.Credential("runner:" + assignment), nil
}

type fakePlans struct {
	mu   sync.Mutex
	view intake.PlanView
	err  error
}

func (f *fakePlans) Plan(context.Context, string) (intake.PlanView, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	return f.view, f.err
}

func (f *fakePlans) edit(fn func(*intake.PlanView)) {
	f.mu.Lock()
	defer f.mu.Unlock()
	fn(&f.view)
}

type fakeMerges struct {
	mu  sync.Mutex
	by  map[int]verify.MergeRecord
	err error
	// repos are the repositories MergedPullRequest was asked about, in order.
	repos []forge.RepoID
}

func (f *fakeMerges) MergedPullRequest(_ context.Context, repo forge.RepoID, n int) (verify.MergeRecord, bool, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.repos = append(f.repos, repo)
	rec, ok := f.by[n]
	return rec, ok, f.err
}

type fakeCands struct {
	mu     sync.Mutex
	reqs   []acceptance.CandidateRequest
	cand   acceptance.Candidate
	err    error
	onCall func()
}

func (f *fakeCands) Candidate(_ context.Context, req acceptance.CandidateRequest) (acceptance.Candidate, error) {
	f.mu.Lock()
	f.reqs = append(f.reqs, req)
	cand, err, hook := f.cand, f.err, f.onCall
	f.mu.Unlock()
	if hook != nil {
		hook()
	}
	return cand, err
}

func (f *fakeCands) calls() []acceptance.CandidateRequest {
	f.mu.Lock()
	defer f.mu.Unlock()
	return slices.Clone(f.reqs)
}

func (f *fakeCands) set(c acceptance.Candidate, err error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.cand, f.err = c, err
}

func candidateOf(sha string) acceptance.Candidate {
	return acceptancetest.Candidate(sha, "sha256:"+strings.Repeat("e", 64), "dark-mode")
}

type fakeDispatcher struct {
	mu   sync.Mutex
	jobs []acceptance.Job
	err  error
}

func (f *fakeDispatcher) Dispatch(_ context.Context, j acceptance.Job) error {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.jobs = append(f.jobs, j)
	return f.err
}

func (f *fakeDispatcher) all() []acceptance.Job {
	f.mu.Lock()
	defer f.mu.Unlock()
	return slices.Clone(f.jobs)
}

// unique is the distinct (run, attempt) pairs: what an idempotent dispatcher would have started.
func (f *fakeDispatcher) unique() []acceptance.Job {
	f.mu.Lock()
	defer f.mu.Unlock()
	var out []acceptance.Job
	for i := range f.jobs {
		j := &f.jobs[i]
		if !slices.ContainsFunc(out, func(o acceptance.Job) bool { return o.RunID == j.RunID && o.Attempt == j.Attempt }) {
			out = append(out, *j)
		}
	}
	return out
}

type fakeRepairs struct {
	mu   sync.Mutex
	reqs []acceptance.RepairRequest
	err  error
	hook func()
}

func (f *fakeRepairs) RequestRepair(_ context.Context, r acceptance.RepairRequest) error {
	f.mu.Lock()
	f.reqs = append(f.reqs, r)
	hook := f.hook
	f.mu.Unlock()
	if hook != nil {
		hook()
	}
	return f.err
}

func (f *fakeRepairs) all() []acceptance.RepairRequest {
	f.mu.Lock()
	defer f.mu.Unlock()
	return slices.Clone(f.reqs)
}

type fakePager struct {
	mu    sync.Mutex
	pages []acceptance.Page
	// fail makes Page return an error and record nothing.
	fail atomic.Bool
}

func (f *fakePager) Page(_ context.Context, p acceptance.Page) error {
	if f.fail.Load() {
		return errors.New("pager down")
	}
	f.mu.Lock()
	defer f.mu.Unlock()
	f.pages = append(f.pages, p)
	return nil
}

func (f *fakePager) all() []acceptance.Page {
	f.mu.Lock()
	defer f.mu.Unlock()
	return slices.Clone(f.pages)
}

// fakeHealth is the scheduler's runner-health evidence: the start time of the last job that recorded, set by a test.
type fakeHealth struct {
	mu   sync.Mutex
	last time.Time
	err  error
}

// set says a runner recorded a result for a job that started at t.
func (h *fakeHealth) set(t time.Time) {
	h.mu.Lock()
	defer h.mu.Unlock()
	h.last = t
}

// fail makes every read return err (nil restores it).
func (h *fakeHealth) fail(err error) {
	h.mu.Lock()
	defer h.mu.Unlock()
	h.err = err
}

func (h *fakeHealth) RecordedSince(_ context.Context, since time.Time) (bool, error) {
	h.mu.Lock()
	defer h.mu.Unlock()
	if h.err != nil {
		return false, h.err
	}
	return h.last.After(since), nil
}

// fakeAdmission admits until a test makes it refuse.
type fakeAdmission struct {
	refuse   atomic.Bool
	calls    atomic.Int64
	releases atomic.Int64
	refused  atomic.Int64
	// cause, when set, is what a refusal returns instead of errNoRunner.
	cause atomic.Pointer[error]
	// onRefuse, when set, runs on every refusal.
	onRefuse func()
}

// live is the number of reservations admitted and not yet released.
func (a *fakeAdmission) live() int64 { return a.calls.Load() - a.refused.Load() - a.releases.Load() }

var errNoRunner = errors.New("no free runner")

func (a *fakeAdmission) Admit(context.Context) (func(), error) {
	a.calls.Add(1)
	if a.refuse.Load() {
		a.refused.Add(1)
		if a.onRefuse != nil {
			a.onRefuse()
		}
		if c := a.cause.Load(); c != nil {
			return nil, *c
		}
		return nil, errNoRunner
	}
	var once sync.Once
	return func() { once.Do(func() { a.releases.Add(1) }) }, nil
}

// refuseForHalt makes the pool refuse admission for the halt, as the real pool does while the installation is halted.
func (a *fakeAdmission) refuseForHalt() {
	cause := errors.Join(errNoRunner, loop.ErrHalted)
	a.cause.Store(&cause)
	a.refuse.Store(true)
}

// admitAgain makes the pool admit again.
func (a *fakeAdmission) admitAgain() {
	a.refuse.Store(false)
	a.cause.Store(nil)
}

type fakeHalt struct {
	halted     haltFlag
	unreadable atomic.Bool
}

// haltFlag is the halted bit with a revision that moves on every halt or resume transition, as *halt.Gate's does.
type haltFlag struct {
	mu  sync.Mutex
	v   bool
	rev int
}

func (f *haltFlag) Store(v bool) {
	f.mu.Lock()
	defer f.mu.Unlock()
	if f.v != v {
		f.rev++
	}
	f.v = v
}

func (f *haltFlag) Load() bool {
	f.mu.Lock()
	defer f.mu.Unlock()
	return f.v
}

func (f *haltFlag) state() (bool, string) {
	f.mu.Lock()
	defer f.mu.Unlock()
	return f.v, "rev-" + strconv.Itoa(f.rev)
}

func (h *fakeHalt) HaltedNow(context.Context) (bool, error) {
	if h.unreadable.Load() {
		return false, errors.New("the halt row cannot be read")
	}
	return h.halted.Load(), nil
}

// StateNow implements acceptance.HaltState.
func (h *fakeHalt) StateNow(context.Context) (bool, string, error) {
	if h.unreadable.Load() {
		return false, "", errors.New("the halt row cannot be read")
	}
	halted, rev := h.halted.state()
	return halted, rev, nil
}

func (h *fakeHalt) HaltedShared(ctx context.Context, _ store.SharedReader) (bool, error) {
	return h.HaltedNow(ctx)
}

// driverStep is one scripted call of the fake driver.
type driverStep struct {
	report acceptance.Report
	err    error
}

type fakeDriver struct {
	mu    sync.Mutex
	steps []driverStep
	calls int
	saw   []acceptance.DriverInput
}

func (f *fakeDriver) Run(ctx context.Context, in acceptance.DriverInput, rd *holdout.Reader) (acceptance.Report, acceptance.Cleanup, error) {
	rep, err := f.run(ctx, in, rd)
	return rep, nil, err
}

func (f *fakeDriver) run(_ context.Context, in acceptance.DriverInput, rd *holdout.Reader) (acceptance.Report, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.calls++
	f.saw = append(f.saw, in)
	if len(rd.Paths()) == 0 {
		return acceptance.Report{}, errors.New("the reader is empty")
	}
	if len(f.steps) == 0 {
		return acceptance.Report{}, errors.New("no scripted step")
	}
	s := f.steps[0]
	f.steps = f.steps[1:]
	return s.report, s.err
}

func (f *fakeDriver) script(steps ...driverStep) {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.steps = append(f.steps, steps...)
}

func allPass() driverStep {
	return driverStep{report: acceptance.Report{Scenarios: []acceptance.ScenarioReport{{ScenarioID: "persist", Passed: true}, {ScenarioID: "toggle", Passed: true}}}}
}

func failing(ids ...string) driverStep {
	var rep acceptance.Report
	for _, id := range []string{"persist", "toggle"} {
		if slices.Contains(ids, id) {
			rep.Scenarios = append(rep.Scenarios, acceptance.ScenarioReport{ScenarioID: id, Symptom: holdout.SymptomMismatch})
		} else {
			rep.Scenarios = append(rep.Scenarios, acceptance.ScenarioReport{ScenarioID: id, Passed: true})
		}
	}
	return driverStep{report: rep}
}

// countingHoldouts counts the calls that write, and forwards to the real store.
type countingHoldouts struct {
	acceptance.Holdouts
	grants, settles, results atomic.Int64
	// granted keeps each record IssueGrant was asked for, in order.
	grantedMu sync.Mutex
	granted   []holdout.RunRecord
	// afterGrant, when set, runs after each IssueGrant (a halt that flips between the grant and the dispatch).
	afterGrant   func()
	statusMu     sync.Mutex
	statusTamper func(*holdout.SuiteStatus)
	statusErr    error
	// tamper, when set, edits each RunResult the store returns, as a store that answered for another run would.
	tamper func(*holdout.RunResult)
	// failGrant, when set, is asked with the 1-based call number before each IssueGrant; a non-nil answer is the
	// grant's error and the store is not called.
	failGrant func(n int64) error
}

func (c *countingHoldouts) IssueGrant(ctx context.Context, cred holdout.Credential, rr holdout.RunRecord) (holdout.Grant, error) {
	n := c.grants.Add(1)
	c.grantedMu.Lock()
	c.granted = append(c.granted, rr)
	c.grantedMu.Unlock()
	if c.failGrant != nil {
		if err := c.failGrant(n); err != nil {
			return holdout.Grant{}, err
		}
	}
	g, err := c.Holdouts.IssueGrant(ctx, cred, rr)
	if c.afterGrant != nil {
		c.afterGrant()
	}
	return g, err
}

// Status forwards to the real store and then lets a test edit the answer (a suite that holds its revision limit is
// otherwise 32 real revisions away) or fail it.
func (c *countingHoldouts) Status(ctx context.Context, cred holdout.Credential, suite holdout.SuiteID) (holdout.SuiteStatus, error) {
	st, err := c.Holdouts.Status(ctx, cred, suite)
	c.statusMu.Lock()
	tamper, fail := c.statusTamper, c.statusErr
	c.statusMu.Unlock()
	if fail != nil {
		return holdout.SuiteStatus{}, fail
	}
	if err == nil && tamper != nil {
		tamper(&st)
	}
	return st, err
}

// forceStatus sets the edit every later Status answer gets, and the error it fails with (nil for none).
func (c *countingHoldouts) forceStatus(tamper func(*holdout.SuiteStatus), fail error) {
	c.statusMu.Lock()
	defer c.statusMu.Unlock()
	c.statusTamper, c.statusErr = tamper, fail
}

func (c *countingHoldouts) SettleRun(ctx context.Context, cred holdout.Credential, id string) (holdout.RunResult, error) {
	c.settles.Add(1)
	return c.Holdouts.SettleRun(ctx, cred, id)
}

func (c *countingHoldouts) RunResult(ctx context.Context, cred holdout.Credential, id string) (holdout.RunResult, error) {
	c.results.Add(1)
	res, err := c.Holdouts.RunResult(ctx, cred, id)
	if err == nil && c.tamper != nil {
		c.tamper(&res)
	}
	return res, err
}

// countingForge counts the writes to the forge.
type countingForge struct {
	*fake.Forge
	comments, adds, removes, lists atomic.Int64

	hookMu sync.Mutex
	onGet  func(i *forge.Issue, err *error)
	// onComment, when set, runs before each CreateComment (the state of the world when a receipt is created).
	onComment func(body string)
	// failComment, when set, makes the next CreateComment fail once, before anything is posted.
	failComment atomic.Bool
	// repoErr, when set, makes GetRepo of that repository answer that error (wrapped).
	repoErr map[forge.RepoID]error
}

// failRepo makes GetRepo of repo answer err until it is called again with nil.
func (c *countingForge) failRepo(repo forge.RepoID, err error) {
	c.hookMu.Lock()
	defer c.hookMu.Unlock()
	if err == nil {
		delete(c.repoErr, repo)
		return
	}
	if c.repoErr == nil {
		c.repoErr = map[forge.RepoID]error{}
	}
	c.repoErr[repo] = err
}

// setOnComment sets the hook that runs before each CreateComment.
func (c *countingForge) setOnComment(fn func(body string)) {
	c.hookMu.Lock()
	defer c.hookMu.Unlock()
	c.onComment = fn
}

func (c *countingForge) GetRepo(ctx context.Context, repo forge.RepoID) (forge.Repo, error) {
	c.hookMu.Lock()
	err := c.repoErr[repo]
	c.hookMu.Unlock()
	if err != nil {
		return forge.Repo{}, fmt.Errorf("repo %s: %w", repo, err)
	}
	return c.Forge.GetRepo(ctx, repo)
}

// redirect sets a hook that rewrites each GetIssue answer (a forge that answers at another place, or a stale one).
func (c *countingForge) redirect(fn func(i *forge.Issue, err *error)) {
	c.hookMu.Lock()
	defer c.hookMu.Unlock()
	c.onGet = fn
}

func (c *countingForge) GetIssue(ctx context.Context, repo forge.RepoID, n int) (forge.Issue, error) {
	i, err := c.Forge.GetIssue(ctx, repo, n)
	c.hookMu.Lock()
	fn := c.onGet
	c.hookMu.Unlock()
	if fn != nil {
		fn(&i, &err)
	}
	return i, err
}

func (c *countingForge) CreateComment(ctx context.Context, repo forge.RepoID, issue int, body string) (forge.Comment, error) {
	c.comments.Add(1)
	c.hookMu.Lock()
	fn := c.onComment
	c.hookMu.Unlock()
	if fn != nil {
		fn(body)
	}
	if c.failComment.CompareAndSwap(true, false) {
		return forge.Comment{}, errors.New("forge down")
	}
	if len(body) > 65536 { // GitHub's comment limit
		return forge.Comment{}, fmt.Errorf("comment body is %d bytes, over 65536: %w", len(body), forge.ErrInvalid)
	}
	return c.Forge.CreateComment(ctx, repo, issue, body)
}

func (c *countingForge) ListComments(ctx context.Context, repo forge.RepoID, issue int) ([]forge.Comment, error) {
	c.lists.Add(1)
	return c.Forge.ListComments(ctx, repo, issue)
}

func (c *countingForge) AddLabels(ctx context.Context, repo forge.RepoID, n int, labels ...string) error {
	c.adds.Add(1)
	return c.Forge.AddLabels(ctx, repo, n, labels...)
}

func (c *countingForge) RemoveLabel(ctx context.Context, repo forge.RepoID, n int, label string) error {
	c.removes.Add(1)
	return c.Forge.RemoveLabel(ctx, repo, n, label)
}

// ---- the rig ----

type rig struct {
	t       *testing.T
	clock   *storetest.Clock
	st      store.Store
	fg      *countingForge
	repo    forge.RepoID
	issue   forge.Issue
	suite   holdout.SuiteID
	pl      *place
	ho      *holdout.Store
	hc      *countingHoldouts
	intents *intents
	creds   *credentials
	plans   *fakePlans
	merges  *fakeMerges
	cands   *fakeCands
	disp    *fakeDispatcher
	repairs *fakeRepairs
	pager   *fakePager
	halt    *fakeHalt
	admit   *fakeAdmission
	health  *fakeHealth
	driver  *fakeDriver
	svc     *acceptance.Service
	runner  *acceptance.Runner
	logs    *bytes.Buffer
	cfg     acceptance.Config
	deps    acceptance.Deps
	rev     holdout.Revision
	audit   *audit.Log
	// salt is appended to the private test file of every bundle the rig builds.
	salt string

	eventSeq int
}

func (r *rig) now() time.Time { return r.clock.Now().UTC() }

// newRig builds the whole world: a store, a forge with a feature issue, a real holdout store with an approved
// bundle that carries the canary, a plan that is complete and handed off, and the scheduler and runner on top.
func newRig(t *testing.T) *rig {
	t.Helper()
	return newRigWith(t, nil)
}

// newRigWith is newRig with the scheduler's dependencies edited before it is built.
func newRigWith(t *testing.T, mut func(*acceptance.Deps)) *rig {
	t.Helper()
	return newRigCfg(t, mut, nil)
}

// newRigCfg is newRigWith with the scheduler's configuration edited too.
func newRigCfg(t *testing.T, mut func(*acceptance.Deps), cfgMut func(*acceptance.Config)) *rig {
	t.Helper()
	return newRigSalt(t, "", mut, cfgMut)
}

// newRigSalt is newRigCfg whose private test bytes end with salt: two rigs that differ only in salt hold the same
// public scenario IDs, symptoms and clock over different private bundles (SEC-11).
func newRigSalt(t *testing.T, salt string, mut func(*acceptance.Deps), cfgMut func(*acceptance.Config)) *rig {
	t.Helper()
	r := &rig{t: t, clock: storetest.NewClock(), logs: &bytes.Buffer{}, salt: salt}
	var err error
	if r.st, err = memstore.New(r.clock.Now); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = r.st.Close() })
	now := r.now
	r.fg = &countingForge{Forge: fake.New(now)}
	ctx := t.Context()
	if r.repo, err = r.fg.AddRepo(ctx, "app", false); err != nil {
		t.Fatal(err)
	}
	author, err := r.fg.AddActor(ctx, "alice", forge.ActorUser)
	if err != nil {
		t.Fatal(err)
	}
	if r.issue, err = r.fg.AddIssue(ctx, r.repo, author, "Dark mode", "please"); err != nil {
		t.Fatal(err)
	}
	r.suite = holdout.SuiteID{Repo: r.repo, Issue: r.issue.Number}
	r.pl = &place{repo: r.repo, suite: r.suite}

	r.audit, err = audit.New(r.st.Denials(), now)
	if err != nil {
		t.Fatal(err)
	}
	r.halt = &fakeHalt{}
	r.intents = &intents{st: holdout.IntentState{Approved: intentV1, ScenarioIDs: []string{"persist", "toggle"}}}
	limits, err := suitecap.NewLimits(r.st)
	if err != nil {
		t.Fatal(err)
	}
	r.ho, err = holdout.New(holdout.Config{
		AllowNonDurable: true,
		LayerCaps:       holdout.LayerCaps{"go": holdout.MaxScenarios, "go-integration": holdout.MaxScenarios, "cypress": holdout.MaxScenarios},
		Limits:          limits,
		Halt:            r.halt, Backend: memholdout.New(), Verifier: qeVerifier{verifier{r.pl}}, Intents: r.intents, Issues: &holdouttest.Issues{}, Audit: r.audit, Clock: now,
		GrantTTL: time.Hour, MaxRunDuration: 30 * time.Minute,
	})
	if err != nil {
		t.Fatal(err)
	}
	r.hc = &countingHoldouts{Holdouts: r.ho}
	r.rev = r.approve(holdout.Bundle{})

	r.creds = &credentials{}
	r.plans = &fakePlans{view: r.planView()}
	r.merges = &fakeMerges{by: map[int]verify.MergeRecord{}}
	r.cands = &fakeCands{cand: candidateOf(sha3)}
	r.disp = &fakeDispatcher{}
	r.repairs = &fakeRepairs{}
	r.pager = &fakePager{}
	r.admit = &fakeAdmission{}
	r.health = &fakeHealth{}
	r.driver = &fakeDriver{}
	log := slog.New(slog.NewJSONHandler(r.logs, &slog.HandlerOptions{Level: slog.LevelDebug}))

	r.cfg = acceptance.Config{
		Forge: forgeName, FactoryActorID: r.fg.FactoryActor().ID, BuildVersion: "test-build", Repairs: installRepairs(t),
		MaxAttempts: 3, PollEvery: time.Minute, HaltRecheck: 30 * time.Second,
	}
	if cfgMut != nil {
		cfgMut(&r.cfg)
	}
	deps := acceptance.Deps{
		Store: r.st, Forge: r.fg, Plans: r.plans, Intents: r.intents, Merges: r.merges, Holdouts: r.hc, Credentials: r.creds, Candidates: r.cands,
		Dispatcher: r.disp, Admission: r.admit, Repairs: r.repairs, Pager: r.pager, Halt: r.halt, RunnerHealth: r.health, Repos: staticRepos{string(r.repo)}, Clock: now, Logger: log,
	}
	if mut != nil {
		mut(&deps)
	}
	r.deps = deps
	r.svc, err = acceptance.New(deps, r.cfg)
	if err != nil {
		t.Fatal(err)
	}
	r.runner, err = acceptance.NewRunner(acceptance.RunnerDeps{
		Store: r.ho, Driver: r.driver, Waker: acceptance.StoreWaker{Store: r.st, Forge: forgeName}, Credentials: r.creds, Halt: r.halt, Clock: now, Logger: log,
	})
	if err != nil {
		t.Fatal(err)
	}
	return r
}

type staticRepos []string

func (s staticRepos) Repositories() []string { return s }

// qeVerifier adds the QE and the scenario reviewer of the suite to the verifier.
type qeVerifier struct{ verifier }

func (v qeVerifier) Verify(ctx context.Context, c holdout.Credential) (holdout.Workload, error) {
	repo, suite := v.pl.get()
	switch c {
	case "qe":
		return holdout.Workload{Role: holdout.RoleQE, Repo: repo, Assignment: suite.Assignment(), Principal: "qe-agent", Session: "s-qe"}, nil
	case "reviewer":
		return holdout.Workload{Role: holdout.RoleScenarioReviewer, Repo: repo, Assignment: suite.Assignment(), Principal: "rev-agent", Session: "s-rev"}, nil
	}
	return v.verifier.Verify(ctx, c)
}

// installRepairs reads the repair limit the way production does: from a parsed install config whose timers set a
// non-default acceptanceRepairs (2).
func installRepairs(t *testing.T) int {
	t.Helper()
	raw, err := os.ReadFile("../install/testdata/valid.yaml")
	if err != nil {
		t.Fatal(err)
	}
	cfg, err := install.Parse([]byte(strings.Replace(string(raw), "  sameGateFailures: 3\n", "  sameGateFailures: 3\n  acceptanceRepairs: 2\n", 1)))
	if err != nil {
		t.Fatal(err)
	}
	if n := cfg.Timers().AcceptanceRepairs; n != 2 {
		t.Fatalf("repairs = %d", n)
	}
	return cfg.Timers().AcceptanceRepairs
}

// bundle is a QE bundle whose private bytes, case IDs and entry names carry the canary.
func (r *rig) bundle(parent holdout.Revision, intent string, corr *holdout.Correction) holdout.Bundle {
	return holdout.Bundle{
		Suite: r.suite, Parent: parent, IntentRevision: intent, Correction: corr,
		Scenarios: []holdout.Binding{
			{ScenarioID: "toggle", Layer: "go-integration", Entry: "entry-" + canary + "-a", Private: []string{"priv-" + canary + "-a1"}},
			{ScenarioID: "persist", Layer: "go-integration", Entry: "entry-" + canary + "-b", Private: []string{"priv-" + canary + "-b1"}},
		},
		Files: []holdout.File{
			{Path: "tests/" + canary + "_test.go", Mode: 0o644, Kind: holdout.KindTest, Bytes: []byte("package t // " + canary + " " + string(parent) + r.salt)},
			{Path: "fixtures/" + canary + ".json", Mode: 0o644, Kind: holdout.KindFixture, Bytes: []byte(`{"k":"` + canary + `"}`)},
		},
	}
}

// approve proposes the bundle (the first revision when b is zero) and has the reviewer approve it.
func (r *rig) approve(b holdout.Bundle) holdout.Revision {
	r.t.Helper()
	if b.Suite == (holdout.SuiteID{}) {
		b = r.bundle("", intentV1, nil)
	}
	rev, err := r.ho.Propose(r.t.Context(), "qe", b)
	if err != nil {
		r.t.Fatalf("propose: %v", err)
	}
	r.review(rev, b.IntentRevision)
	return rev
}

// readyAt re-points the rig to the place a feature was transferred to, so the helpers act there: holdout workloads
// name the new repository and suite, a fresh bundle is approved for it, the plan view names it and is handed off, and
// both plan pull requests merged with a pass.
func (r *rig) readyAt(b forge.RepoID, moved forge.Issue) {
	r.t.Helper()
	r.repo, r.issue = b, moved
	r.suite = holdout.SuiteID{Repo: b, Issue: moved.Number}
	r.pl.set(b, r.suite)
	r.rev = r.approve(r.bundle("", intentV1, nil))
	r.plans.edit(func(v *intake.PlanView) {
		v.Repo, v.Number, v.Revision = b, moved.Number, "plan-r2"
		v.Committed = &intake.CommittedSpec{PlanRevision: "plan-r2", SHA: sha1, Ref: "refs/lightsout/spec/dark-mode"}
		plan := *v.Plan
		plan.Issue = moved.Number
		v.Plan = &plan
		v.Bindings = []intake.Binding{{PR: "a", Change: "chg-a", Number: 201}, {PR: "b", Change: "chg-b", Number: 202}}
	})
	r.mergePR(201, "a", strings.Repeat("7", 40), true)
	r.mergePR(202, "b", strings.Repeat("8", 40), true)
}

func (r *rig) review(rev holdout.Revision, intent string) {
	r.t.Helper()
	_, err := r.ho.Review(r.t.Context(), "reviewer", holdout.ReviewRequest{Suite: r.suite, Revision: rev, IntentRevision: intent, Verdict: holdout.VerdictApprove})
	if err != nil {
		r.t.Fatalf("review: %v", err)
	}
}

// planView is a feature plan that is planned, complete with two pull requests, bound, handed off and approved.
func (r *rig) planView() intake.PlanView {
	return intake.PlanView{
		Node: r.issue.NodeID, Repo: r.repo, Number: r.issue.Number, State: "planned", Key: "dark-mode", Kind: intake.TypeFeature, Revision: planR1,
		Plan:      &specplan.Plan{Kind: "feature", Key: "dark-mode", Issue: r.issue.Number, Complete: true, PRs: []specplan.PR{{ID: "a"}, {ID: "b"}}},
		Bindings:  []intake.Binding{{PR: "a", Change: "chg-a", Number: 101}, {PR: "b", Change: "chg-b", Number: 102}},
		Committed: &intake.CommittedSpec{PlanRevision: planR1, SHA: sha1, Ref: "refs/lightsout/spec/dark-mode"},
		Standing:  true,
		Intent:    &intake.ApprovedIntent{Revision: intentV1, Scenarios: goodScenarios()},
	}
}

// ---- driving ----

// mergePR records the merge of a pull request of the plan (or a repair) as verify would, and tells the scheduler.
func (r *rig) mergePR(pr int, planPR, commit string, hadPass bool) {
	r.t.Helper()
	at := r.now()
	r.merges.mu.Lock()
	r.merges.by[pr] = verify.MergeRecord{Commit: commit, At: at, HadPass: hadPass}
	r.merges.mu.Unlock()
	r.observe(pr, planPR, commit, hadPass)
}

// observe is verify telling the scheduler of a merge of a feature's pull request.
func (r *rig) observe(pr int, planPR, commit string, hadPass bool) {
	r.t.Helper()
	err := r.svc.MergeObserved(r.t.Context(), r.repo, verify.MergeObservation{
		Merge:   forge.ObservedMerge{Repo: r.repo, PR: pr, MergedCommit: commit, At: r.now()},
		Feature: r.issue.NodeID, FeatureNumber: r.issue.Number, PlanPR: planPR, HadPass: hadPass,
	})
	if err != nil {
		r.t.Fatalf("MergeObserved: %v", err)
	}
}

// mergeAll merges both plan pull requests with a pass.
func (r *rig) mergeAll() {
	r.t.Helper()
	r.mergePR(101, "a", sha1, true)
	r.mergePR(102, "b", sha2, true)
}

// fn is one re-read: it returns the function the loop would run, without running it.
func (r *rig) fn() (func(context.Context, store.Txn) error, error) {
	return r.svc.RereadAcceptance(r.t.Context(), r.repo, r.issue.Number)
}

// apply runs the function in a store transaction, as the loop does.
func (r *rig) apply(fn func(context.Context, store.Txn) error) error {
	if fn == nil {
		return nil
	}
	return r.st.Tx(r.t.Context(), fn)
}

// reread is a re-read and its transaction.
func (r *rig) reread() error {
	r.t.Helper()
	fn, err := r.fn()
	if err != nil {
		return err
	}
	return r.apply(fn)
}

func (r *rig) mustReread() {
	r.t.Helper()
	if err := r.reread(); err != nil {
		r.t.Fatalf("reread: %v", err)
	}
}

// runLatest runs the runner for the latest dispatched job.
func (r *rig) runLatest() error {
	r.t.Helper()
	jobs := r.disp.all()
	if len(jobs) == 0 {
		r.t.Fatal("no job was dispatched")
	}
	return r.runner.Run(r.t.Context(), jobs[len(jobs)-1])
}

// finishRun runs the runner with the scripted driver and re-reads.
func (r *rig) finishRun(step driverStep) {
	r.t.Helper()
	r.driver.script(step)
	if err := r.runLatest(); err != nil {
		r.t.Fatalf("runner: %v", err)
	}
	r.mustReread()
}

// rowView is the part of the feature row the tests read.
type rowView struct {
	V          int      `json:"v"`
	State      string   `json:"state"`
	WaitReason string   `json:"wait_reason"`
	Seq        int      `json:"seq"`
	Repairs    int      `json:"repairs"`
	Refunded   []string `json:"refunded"`
	Pinned     string   `json:"pinned"`
	IntentRev  string   `json:"intent_revision"`
	Passed     string   `json:"passed_plan_revision"`
	// CandidateWait is the candidate-wait episode (PIP-15, P6).
	CandidateWait *struct {
		Since string `json:"since"`
		Paged bool   `json:"paged"`
	} `json:"candidate_wait"`
	// AdmissionWait is the admission-wait episode of a run that waits to start (PIP-15, P6).
	AdmissionWait *struct {
		Since       string `json:"since"`
		Halt        string `json:"halt"`
		Paged       bool   `json:"paged"`
		LastRefused string `json:"last_refused"`
	} `json:"admission_wait"`
	Current *struct {
		RunID      string   `json:"run_id"`
		Basis      string   `json:"basis"`
		Verdict    string   `json:"verdict"`
		Attempt    int      `json:"attempt"`
		Charged    bool     `json:"charged"`
		Dispatched bool     `json:"dispatched"`
		GrantHalt  string   `json:"grant_halt"`
		HaltFenced []int    `json:"halt_fenced"`
		Contains   []string `json:"contains"`
		// SuiteNumber is the public suite revision number the run ID hashes (SEC-11).
		SuiteNumber int `json:"suite_number"`
		Record      struct {
			SuiteRevision      string `json:"suite_revision"`
			IntentRevision     string `json:"intent_revision"`
			CandidateSHA       string `json:"candidate_sha"`
			ArtifactDigest     string `json:"artifact_digest"`
			SwitchConfigDigest string `json:"switch_config_digest"`
		} `json:"record"`
		Results []struct {
			ScenarioID string `json:"scenario"`
			Passed     bool   `json:"passed"`
			Symptom    string `json:"symptom"`
		} `json:"results"`
	} `json:"current"`
	History []json.RawMessage `json:"history"`
	// RunnerBlock, RunnerLifts and Lifted are the runner-block fields (PIP-15, P6).
	RunnerBlock *struct {
		RunID   string `json:"run_id"`
		Attempt int    `json:"attempt"`
		At      string `json:"at"`
		Repairs int    `json:"repairs"`
	} `json:"runner_block"`
	RunnerLifts int `json:"runner_lifts"`
	Lifted      *struct {
		Kind      string `json:"kind"`
		BlockRun  string `json:"block_run"`
		Attempted int    `json:"attempted"`
		Repairs   int    `json:"repairs"`
		Limit     int    `json:"limit"`
	} `json:"lifted"`
}

func (r *rig) rowRaw(id string) (store.Row, bool) {
	r.t.Helper()
	var row store.Row
	err := r.st.Tx(r.t.Context(), func(ctx context.Context, tx store.Txn) error {
		var gerr error
		row, gerr = tx.Get(ctx, store.KindAcceptance, id)
		return gerr
	})
	if errors.Is(err, store.ErrNotFound) {
		return store.Row{}, false
	}
	if err != nil {
		r.t.Fatal(err)
	}
	return row, true
}

func (r *rig) row() rowView {
	r.t.Helper()
	raw, ok := r.rowRaw("f:" + r.issue.NodeID)
	if !ok {
		return rowView{}
	}
	var v rowView
	if err := json.Unmarshal(raw.Payload, &v); err != nil {
		r.t.Fatal(err)
	}
	return v
}

func (r *rig) wantState(state string) rowView {
	r.t.Helper()
	v := r.row()
	if v.State != state {
		r.t.Fatalf("state = %q (wait %q), want %q", v.State, v.WaitReason, state)
	}
	return v
}

// labels returns the acceptance labels of the issue.
func (r *rig) labels() []string {
	r.t.Helper()
	i, err := r.fg.GetIssue(r.t.Context(), r.repo, r.issue.Number)
	if err != nil {
		r.t.Fatal(err)
	}
	var out []string
	for _, l := range i.Labels {
		if strings.HasPrefix(l, "lightsout:acceptance-") {
			out = append(out, l)
		}
	}
	return out
}

func (r *rig) comments() []forge.Comment {
	r.t.Helper()
	cs, err := r.fg.ListComments(r.t.Context(), r.repo, r.issue.Number)
	if err != nil {
		r.t.Fatal(err)
	}
	return cs
}

// decisions is the decision chain, and denials the denial chain (where the holdout store writes).
func (r *rig) decisions() []audit.Entry {
	r.t.Helper()
	es, err := r.st.Decisions().Read(r.t.Context(), 1, 10000)
	if err != nil {
		r.t.Fatal(err)
	}
	return es
}

func (r *rig) denials() []audit.Entry {
	r.t.Helper()
	es, err := r.st.Denials().Read(r.t.Context(), 1, 10000)
	if err != nil {
		r.t.Fatal(err)
	}
	return es
}

func (r *rig) acceptanceAudit(target string) []audit.Entry {
	var out []audit.Entry
	es := r.decisions()
	for i := range es {
		if e := &es[i]; e.Actor.ID == "lightsout-acceptance" && (target == "" || e.Target == target) {
			out = append(out, *e)
		}
	}
	return out
}

func (r *rig) openSet() []int {
	r.t.Helper()
	raw, ok := r.rowRaw("open:" + string(r.repo))
	if !ok {
		return nil
	}
	var o struct {
		Entries []struct {
			Number int    `json:"number"`
			After  string `json:"after"`
		} `json:"entries"`
	}
	if err := json.Unmarshal(raw.Payload, &o); err != nil {
		r.t.Fatal(err)
	}
	var out []int
	for _, e := range o.Entries {
		out = append(out, e.Number)
	}
	return out
}

func (r *rig) openAfter(number int) (time.Time, bool) {
	r.t.Helper()
	raw, ok := r.rowRaw("open:" + string(r.repo))
	if !ok {
		return time.Time{}, false
	}
	var o struct {
		Entries []struct {
			Number int    `json:"number"`
			After  string `json:"after"`
		} `json:"entries"`
	}
	if err := json.Unmarshal(raw.Payload, &o); err != nil {
		r.t.Fatal(err)
	}
	for _, e := range o.Entries {
		if e.Number == number {
			t, err := time.Parse(time.RFC3339Nano, e.After)
			if err != nil {
				r.t.Fatal(err)
			}
			return t, true
		}
	}
	return time.Time{}, false
}

// startedRun merges everything and re-reads until the first run is dispatched.
func (r *rig) startedRun() rowView {
	r.t.Helper()
	r.mergeAll()
	r.mustReread()
	return r.wantState("running")
}

func mustContain(t *testing.T, what, hay, needle string) {
	t.Helper()
	if !strings.Contains(hay, needle) {
		t.Errorf("%s does not contain %q:\n%s", what, needle, hay)
	}
}

func mustNotContain(t *testing.T, what, hay, needle string) {
	t.Helper()
	if strings.Contains(hay, needle) {
		t.Errorf("%s contains %q", what, needle)
	}
}

// mergeOfNoFeature is a merge observation of a pull request that belongs to no feature.
func mergeOfNoFeature(pr int, commit string) verify.MergeObservation {
	return verify.MergeObservation{Merge: forge.ObservedMerge{PR: pr, MergedCommit: commit}, HadPass: true}
}

func mergeOfFeature(r *rig, pr int, commit string) verify.MergeObservation {
	return verify.MergeObservation{
		Merge:   forge.ObservedMerge{Repo: r.repo, PR: pr, MergedCommit: commit, At: r.now()},
		Feature: r.issue.NodeID, FeatureNumber: r.issue.Number, PlanPR: "a", HadPass: true,
	}
}

func mergeRecordOf(commit string, at time.Time) verify.MergeRecord {
	return verify.MergeRecord{Commit: commit, At: at, HadPass: true}
}

// noAuthz is an authorizer that refuses everything: the event path under test carries no command.
type noAuthz struct{}

func (noAuthz) Authorize(context.Context, authz.Tx, authz.Decision, authz.Target) (authz.Grant, error) {
	return authz.Grant{}, errors.New("no commands in this rig")
}

// issuesEvent delivers an "issues" webhook hint for the feature issue to a real loop with the scheduler as its
// acceptance re-reader, and runs the loop until nothing is ready: the path a close or a reopen takes in production.
func (r *rig) issuesEvent() {
	r.t.Helper()
	log := slog.New(slog.NewJSONHandler(r.logs, &slog.HandlerOptions{Level: slog.LevelDebug}))
	const installation = "inst-1"
	scope, err := loop.NewStaticScope(forgeName, []string{installation}, []string{string(r.repo)})
	if err != nil {
		r.t.Fatal(err)
	}
	router, err := loop.NewRouter(loop.RouterDeps{Authz: noAuthz{}, Reader: r.fg, Now: r.now, Logger: log}, loop.RouterConfig{Forge: forgeName})
	if err != nil {
		r.t.Fatal(err)
	}
	ev, err := loop.NewEvents(loop.EventsDeps{Store: r.st, Scope: scope, Reader: r.fg, Commands: router, Logger: log, Acceptance: r.svc},
		loop.EventsConfig{Forge: forgeName, InstallationID: installation})
	if err != nil {
		r.t.Fatal(err)
	}
	lp, err := loop.New(loop.Deps{
		Store: r.st, Now: r.now, Logger: log, Handlers: ev.Handlers(),
		Sleep:  func(context.Context, time.Duration) error { return nil },
		Jitter: func() float64 { return 0 },
	}, loop.Config{Owner: "w1", MaxAttempts: 3, BackoffBase: time.Second, BackoffMax: time.Second})
	if err != nil {
		r.t.Fatal(err)
	}
	r.eventSeq++
	hint := forge.EventHint{
		Event: "issues", Action: "reopened", InstallationID: installation, RepositoryID: string(r.repo),
		Subject: forge.EventSubject{ID: "9000", Number: strconv.Itoa(r.issue.Number)},
	}
	name := "d" + strconv.Itoa(r.eventSeq)
	payload, err := json.Marshal(map[string]any{"v": 1, "forge": forgeName, "delivery_id": name, "hint": hint})
	if err != nil {
		r.t.Fatal(err)
	}
	if err := r.st.Tx(r.t.Context(), func(ctx context.Context, tx store.Txn) error {
		return tx.Enqueue(ctx, store.WorkItem{Key: "delivery/" + forgeName + "/sha256-" + name, Kind: "forge-event", Payload: payload})
	}); err != nil {
		r.t.Fatal(err)
	}
	for range 50 {
		n, err := lp.Step(r.t.Context())
		if err != nil {
			r.t.Fatal(err)
		}
		if n == 0 {
			return
		}
	}
	r.t.Fatal("the loop did not settle")
}
