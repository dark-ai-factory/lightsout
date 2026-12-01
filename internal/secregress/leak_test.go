// Copyright 2026 The Lightsout Authors
// SPDX-License-Identifier: Apache-2.0

package secregress_test

import (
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
	"testing"
	"time"

	"github.com/google/go-cmp/cmp"

	"github.com/elliott-davis/lightsout/internal/acceptance"
	"github.com/elliott-davis/lightsout/internal/acceptance/acceptancetest"
	"github.com/elliott-davis/lightsout/internal/audit"
	"github.com/elliott-davis/lightsout/internal/forge"
	"github.com/elliott-davis/lightsout/internal/forge/fake"
	"github.com/elliott-davis/lightsout/internal/holdout"
	"github.com/elliott-davis/lightsout/internal/install"
	"github.com/elliott-davis/lightsout/internal/intake"
	"github.com/elliott-davis/lightsout/internal/specplan"
	"github.com/elliott-davis/lightsout/internal/store"
	"github.com/elliott-davis/lightsout/internal/store/storetest"
	"github.com/elliott-davis/lightsout/internal/verify"
)

const planR1 = "plan-r1"

var (
	sha1 = strings.Repeat("a", 40)
	sha2 = strings.Repeat("b", 40)
	sha3 = strings.Repeat("c", 40)
	sha4 = strings.Repeat("d", 40)
)

// ---- minimal fakes of the acceptance service's ports (WI-24c and WI-31 supply the real ones) ----

// credentials issues the test credentials the way the scheduler and the runner are given theirs.
type credentials struct{}

func (credentials) SchedulerCredential(context.Context, forge.RepoID) (holdout.Credential, error) {
	return "scheduler:" + secretCanary, nil
}

func (credentials) RunnerCredential(_ context.Context, _ forge.RepoID, assignment string) (holdout.Credential, error) {
	return holdout.Credential("runner:" + assignment + ":" + secretCanary), nil
}

// admitting admits every run.
type admitting struct{}

func (admitting) Admit(context.Context) (func(), error) { return func() {}, nil }

type plans struct{ view intake.PlanView }

func (p plans) Plan(context.Context, string) (intake.PlanView, error) { return p.view, nil }

type merges struct {
	mu sync.Mutex
	by map[int]verify.MergeRecord
}

func (m *merges) MergedPullRequest(_ context.Context, _ forge.RepoID, n int) (verify.MergeRecord, bool, error) {
	m.mu.Lock()
	defer m.mu.Unlock()
	rec, ok := m.by[n]
	return rec, ok, nil
}

func (m *merges) put(n int, rec verify.MergeRecord) {
	m.mu.Lock()
	defer m.mu.Unlock()
	m.by[n] = rec
}

type candidates struct {
	mu   sync.Mutex
	cand acceptance.Candidate
}

func (c *candidates) Candidate(context.Context, acceptance.CandidateRequest) (acceptance.Candidate, error) {
	c.mu.Lock()
	defer c.mu.Unlock()
	return c.cand, nil
}

func (c *candidates) set(sha string) {
	c.mu.Lock()
	defer c.mu.Unlock()
	c.cand = candidateOf(sha)
}

func candidateOf(sha string) acceptance.Candidate {
	return acceptancetest.Candidate(sha, "sha256:"+strings.Repeat("e", 64), featureSwitchKey)
}

// dispatcher records the jobs it is given and, when next is set, hands them on to it.
type dispatcher struct {
	mu   sync.Mutex
	jobs []acceptance.Job
	next acceptance.Dispatcher
}

func (d *dispatcher) Dispatch(ctx context.Context, j acceptance.Job) error {
	d.mu.Lock()
	d.jobs = append(d.jobs, j)
	next := d.next
	d.mu.Unlock()
	if next != nil {
		return next.Dispatch(ctx, j)
	}
	return nil
}

func (d *dispatcher) all() []acceptance.Job {
	d.mu.Lock()
	defer d.mu.Unlock()
	return slices.Clone(d.jobs)
}

type repairs struct {
	mu   sync.Mutex
	reqs []acceptance.RepairRequest
}

func (r *repairs) RequestRepair(_ context.Context, q acceptance.RepairRequest) error {
	r.mu.Lock()
	defer r.mu.Unlock()
	r.reqs = append(r.reqs, q)
	return nil
}

func (r *repairs) all() []acceptance.RepairRequest {
	r.mu.Lock()
	defer r.mu.Unlock()
	return slices.Clone(r.reqs)
}

type pager struct {
	mu    sync.Mutex
	pages []acceptance.Page
}

func (p *pager) Page(_ context.Context, pg acceptance.Page) error {
	p.mu.Lock()
	defer p.mu.Unlock()
	p.pages = append(p.pages, pg)
	return nil
}

func (p *pager) all() []acceptance.Page {
	p.mu.Lock()
	defer p.mu.Unlock()
	return slices.Clone(p.pages)
}

type running struct{}

func (running) HaltedNow(context.Context) (bool, error) { return false, nil }

// StateNow implements acceptance.HaltState: never halted, and the revision never moves.
func (running) StateNow(context.Context) (bool, string, error) { return false, "rev-0", nil }

func (running) HaltedShared(context.Context, store.SharedReader) (bool, error) { return false, nil }

type staticRepos []string

func (s staticRepos) Repositories() []string { return s }

// driverStep is one scripted call of the fake driver: its report, or its error.
type driverStep struct {
	report acceptance.Report
	err    error
}

// driver is the acceptance Driver stand-in (WI-24c supplies the real one). It refuses an empty reader.
type driver struct {
	mu    sync.Mutex
	steps []driverStep
}

func (d *driver) Run(ctx context.Context, in acceptance.DriverInput, rd *holdout.Reader) (acceptance.Report, acceptance.Cleanup, error) {
	rep, err := d.run(ctx, in, rd)
	return rep, nil, err
}

func (d *driver) run(_ context.Context, _ acceptance.DriverInput, rd *holdout.Reader) (acceptance.Report, error) {
	d.mu.Lock()
	defer d.mu.Unlock()
	if len(rd.Paths()) == 0 {
		return acceptance.Report{}, errors.New("the reader is empty")
	}
	if len(d.steps) == 0 {
		return acceptance.Report{}, errors.New("no scripted step")
	}
	s := d.steps[0]
	d.steps = d.steps[1:]
	return s.report, s.err
}

func (d *driver) script(steps ...driverStep) {
	d.mu.Lock()
	defer d.mu.Unlock()
	d.steps = append(d.steps, steps...)
}

func failing(ids ...string) driverStep {
	var rep acceptance.Report
	for _, id := range publicScenarioIDs() {
		if slices.Contains(ids, id) {
			rep.Scenarios = append(rep.Scenarios, acceptance.ScenarioReport{ScenarioID: id, Symptom: holdout.SymptomMismatch})
		} else {
			rep.Scenarios = append(rep.Scenarios, acceptance.ScenarioReport{ScenarioID: id, Passed: true})
		}
	}
	return driverStep{report: rep}
}

// acceptanceRepairs reads the repair limit the way production does: from a parsed install config whose timers set a
// non-default acceptanceRepairs (2).
func acceptanceRepairs(t *testing.T) int {
	t.Helper()
	raw, err := os.ReadFile(fixturePath)
	if err != nil {
		t.Fatal(err)
	}
	const old = "  sameGateFailures: 3\n"
	if strings.Count(string(raw), old) != 1 {
		t.Fatal("the install fixture changed: sameGateFailures")
	}
	cfg, err := install.Parse([]byte(strings.Replace(string(raw), old, old+"  acceptanceRepairs: 2\n", 1)))
	if err != nil {
		t.Fatal(err)
	}
	if n := cfg.Timers().AcceptanceRepairs; n != 2 {
		t.Fatalf("repairs = %d", n)
	}
	return cfg.Timers().AcceptanceRepairs
}

// ---- the rig ----

type leakRig struct {
	t       *testing.T
	clock   *storetest.Clock
	st      store.Store
	fg      *fake.Forge
	repo    forge.RepoID
	issue   forge.Issue
	ho      *holdout.Store
	merges  *merges
	cands   *candidates
	disp    *dispatcher
	repairs *repairs
	pager   *pager
	driver  *driver
	svc     *acceptance.Service
	runner  *acceptance.Runner
	logs    *logBuf
	// prod is the production runner stack, set by newProdLeakRig.
	prod *prodStack
}

func (r *leakRig) now() time.Time { return r.clock.Now().UTC() }

// newLeakRig builds the acceptance scheduler and runner over the real store, the real holdout store with an approved
// bundle that carries the canary, and a complete, handed-off feature plan.
func newLeakRig(t *testing.T, mk storeMaker) *leakRig {
	t.Helper()
	return newLeakRigWith(t, mk, nil)
}

// newLeakRigWith is newLeakRig with a hook that may change the scheduler's collaborators before it is built.
func newLeakRigWith(t *testing.T, mk storeMaker, wire func(r *leakRig, deps *acceptance.Deps)) *leakRig {
	t.Helper()
	ctx := t.Context()
	r := &leakRig{t: t, clock: storetest.NewClock(), logs: &logBuf{}}
	r.st = mk(t, r.clock.Now)
	r.fg = fake.New(r.now)
	var err error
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
	suite := holdout.SuiteID{Repo: r.repo, Issue: r.issue.Number}
	liveIntents := intents{holdout.IntentState{Approved: intentV1, ScenarioIDs: publicScenarioIDs()}}
	r.ho = newHoldoutStore(t, r.st, r.now, workloads{repo: r.repo, other: "fake:other", suite: suite}, liveIntents)
	approveCanaryBundle(t, r.ho, suite)

	r.merges = &merges{by: map[int]verify.MergeRecord{}}
	r.cands = &candidates{cand: candidateOf(sha3)}
	r.disp, r.repairs, r.pager, r.driver = &dispatcher{}, &repairs{}, &pager{}, &driver{}
	log := slog.New(slog.NewJSONHandler(r.logs, &slog.HandlerOptions{Level: slog.LevelDebug}))
	view := intake.PlanView{
		Node: r.issue.NodeID, Repo: r.repo, Number: r.issue.Number, State: "planned", Key: "dark-mode", Kind: intake.TypeFeature, Revision: planR1,
		Plan:      &specplan.Plan{Kind: "feature", Key: "dark-mode", Issue: r.issue.Number, Complete: true, PRs: []specplan.PR{{ID: "a"}, {ID: "b"}}},
		Bindings:  []intake.Binding{{PR: "a", Change: "chg-a", Number: 101}, {PR: "b", Change: "chg-b", Number: 102}},
		Committed: &intake.CommittedSpec{PlanRevision: planR1, SHA: sha1, Ref: "refs/lightsout/spec/dark-mode"},
		Standing:  true,
		Intent:    &intake.ApprovedIntent{Revision: intentV1, Scenarios: scenarios()},
	}
	creds := credentials{}
	deps := acceptance.Deps{
		Store: r.st, Forge: r.fg, Plans: plans{view}, Intents: liveIntents, Merges: r.merges, Holdouts: r.ho, Credentials: creds, Candidates: r.cands,
		Dispatcher: r.disp, Admission: admitting{}, Repairs: r.repairs, Pager: r.pager, Halt: running{}, RunnerHealth: noHealth{}, Repos: staticRepos{string(r.repo)}, Clock: r.now, Logger: log,
	}
	if wire != nil {
		wire(r, &deps)
	}
	r.svc, err = acceptance.New(deps, acceptance.Config{
		Forge: fake.ForgeName, FactoryActorID: r.fg.FactoryActor().ID, BuildVersion: "test-build", Repairs: acceptanceRepairs(t),
		MaxAttempts: 3, PollEvery: time.Minute, HaltRecheck: 30 * time.Second,
	})
	if err != nil {
		t.Fatal(err)
	}
	r.runner, err = acceptance.NewRunner(acceptance.RunnerDeps{
		Store: r.ho, Driver: r.driver, Waker: acceptance.StoreWaker{Store: r.st, Forge: fake.ForgeName}, Credentials: creds, Halt: running{}, Clock: r.now, Logger: log,
	})
	if err != nil {
		t.Fatal(err)
	}
	return r
}

// mergePR records the merge of a pull request of the plan as verify would, and tells the scheduler.
func (r *leakRig) mergePR(pr int, planPR, commit string) {
	r.t.Helper()
	r.merges.put(pr, verify.MergeRecord{Commit: commit, At: r.now(), HadPass: true})
	err := r.svc.MergeObserved(r.t.Context(), r.repo, verify.MergeObservation{
		Merge:   forge.ObservedMerge{Repo: r.repo, PR: pr, MergedCommit: commit, At: r.now()},
		Feature: r.issue.NodeID, FeatureNumber: r.issue.Number, PlanPR: planPR, HadPass: true,
	})
	if err != nil {
		r.t.Fatalf("MergeObserved: %v", err)
	}
}

// reread is one re-read of the feature in a store transaction, as the loop runs it.
func (r *leakRig) reread() {
	r.t.Helper()
	fn, err := r.svc.RereadAcceptance(r.t.Context(), r.repo, r.issue.Number)
	if err != nil {
		r.t.Fatalf("reread: %v", err)
	}
	if fn == nil {
		return
	}
	if err = r.st.Tx(r.t.Context(), fn); err != nil {
		r.t.Fatalf("reread: %v", err)
	}
}

// runLatest runs the runner for the latest dispatched job.
func (r *leakRig) runLatest() error {
	r.t.Helper()
	jobs := r.disp.all()
	if len(jobs) == 0 {
		r.t.Fatal("no job was dispatched")
	}
	return r.runner.Run(r.t.Context(), jobs[len(jobs)-1])
}

func (r *leakRig) finishRun(step driverStep) {
	r.t.Helper()
	r.driver.script(step)
	if err := r.runLatest(); err != nil {
		r.t.Fatalf("runner: %v", err)
	}
	r.reread()
}

func (r *leakRig) rowRaw(id string) (store.Row, bool) {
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

func (r *leakRig) wantState(state string) {
	r.t.Helper()
	raw, ok := r.rowRaw("f:" + r.issue.NodeID)
	if !ok {
		r.t.Fatalf("no feature row, want state %q", state)
	}
	var v struct {
		State string `json:"state"`
	}
	if err := json.Unmarshal(raw.Payload, &v); err != nil {
		r.t.Fatal(err)
	}
	if v.State != state {
		r.t.Fatalf("state = %q, want %q", v.State, state)
	}
}

func (r *leakRig) chain(b audit.Backend) []audit.Entry {
	r.t.Helper()
	es, err := b.Read(r.t.Context(), 1, 100000)
	if err != nil {
		r.t.Fatal(err)
	}
	return es
}

// A failing acceptance whose private bytes, case IDs, entry names and driver error text all carry a canary, taken
// through the failure, the repairs and the block, leaves the canary nowhere a coder, an issue, a check run, an
// audit chain, a repair request, a page or a log can see it (SEC-11, PIP-15, AGT-2).
func TestSEC11_FailedAcceptanceLeaksNothing(t *testing.T) { // SEC-11, PIP-15, AGT-2
	t.Parallel()
	forEachStore(t, func(t *testing.T, mk storeMaker) {
		t.Helper()
		r := newLeakRig(t, mk)
		r.driveToBlock()
		results := r.runResults()
		surfaces := r.surfaces(results)
		r.wantSurfacesPopulated(surfaces, results)
		for what, text := range surfaces {
			for _, secret := range append(slices.Clone(privateStrings), "package t //", secretCanary) {
				if strings.Contains(text, secret) {
					t.Errorf("%s contains %q:\n%s", what, secret, text)
				}
			}
		}
		// What the coder gets is the closed vocabulary only.
		for _, q := range r.repairs.all() {
			for _, f := range q.Failures {
				if f.ScenarioID != "toggle" && f.ScenarioID != "persist" {
					t.Errorf("feedback names %q", f.ScenarioID)
				}
			}
		}
		for runID := range results {
			for _, sy := range results[runID].Symptoms {
				if !sy.Valid() {
					t.Errorf("run %s: symptom %q is outside the vocabulary", runID, sy)
				}
			}
		}
	})
}

// A report that does not fit the bound scenarios is refused as a whole: nothing is recorded, nothing is asked of the
// coder, nothing is posted, and the private text the report carried is on no surface (SEC-11, PIP-15).
func TestSEC11_BadDriverReportRecordsNothing(t *testing.T) { // SEC-11, PIP-15
	t.Parallel()
	forEachStore(t, func(t *testing.T, mk storeMaker) {
		t.Helper()
		for _, tt := range []struct {
			name   string
			report acceptance.Report
		}{
			{
				name: "scenario ID that carries private text",
				report: acceptance.Report{Scenarios: []acceptance.ScenarioReport{
					{ScenarioID: "priv-" + canary + "-a1", Symptom: holdout.SymptomMismatch},
					{ScenarioID: "persist", Passed: true},
				}},
			},
			{
				name: "symptom outside the vocabulary",
				report: acceptance.Report{Scenarios: []acceptance.ScenarioReport{
					{ScenarioID: "toggle", Symptom: holdout.Symptom("not-a-symptom-" + canary)},
					{ScenarioID: "persist", Passed: true},
				}},
			},
		} {
			t.Run(tt.name, func(t *testing.T) {
				t.Parallel()
				newLeakRig(t, mk).wantBadReportRecordsNothing(tt.report)
			})
		}
	})
}

// wantBadReportRecordsNothing runs the first job of a running feature with a driver that returns the report, and checks
// that the runner refuses it as malformed, that no outcome, repair request or comment results, and that the private
// text of the report is on no surface.
func (r *leakRig) wantBadReportRecordsNothing(report acceptance.Report) {
	r.t.Helper()
	t := r.t
	r.mergePR(101, "a", sha1)
	r.mergePR(102, "b", sha2)
	r.reread()
	r.wantState("running")
	jobs := r.disp.all()
	if len(jobs) != 1 {
		t.Fatalf("setup: %d jobs", len(jobs))
	}
	resBefore, errBefore := r.ho.RunResult(t.Context(), r.schedulerCredential(), jobs[0].RunID)
	comments, repairs := len(r.comments()), len(r.repairs.all())

	r.driver.script(driverStep{report: report})
	if err := r.runLatest(); !errors.Is(err, acceptance.ErrBadReport) {
		t.Fatalf("runner error = %v, want ErrBadReport", err)
	}
	resAfter, errAfter := r.ho.RunResult(t.Context(), r.schedulerCredential(), jobs[0].RunID)
	if (errBefore == nil) != (errAfter == nil) || (errBefore != nil && errBefore.Error() != errAfter.Error()) {
		t.Errorf("run result error was %v, is now %v", errBefore, errAfter)
	}
	// Opening the attempt and releasing it as unavailable are not outcomes: they mark the attempt opened, set its report
	// deadline and end it early (WI-24ca), with a public cause.
	if a := resAfter.Attempts; len(a) != 1 || a[0].Released != holdout.ReleaseUnavailable {
		t.Errorf("attempts after a bad report = %+v, want one released unavailable", a)
	}
	for _, res := range []*holdout.RunResult{&resBefore, &resAfter} {
		res.Attempts = slices.Clone(res.Attempts)
		for i := range res.Attempts {
			res.Attempts[i].Opened, res.Attempts[i].ReportBy = false, time.Time{}
			res.Attempts[i].Released, res.Attempts[i].ReleasedAt = "", time.Time{}
		}
	}
	if d := cmp.Diff(resBefore, resAfter); d != "" {
		t.Errorf("the run result changed (-before +after):\n%s", d)
	}
	if n := len(r.repairs.all()); n != repairs {
		t.Errorf("%d new repair requests, want none", n-repairs)
	}
	if n := len(r.comments()); n != comments {
		t.Errorf("%d new comments, want none", n-comments)
	}
	r.reread()
	r.wantState("running")
	for what, text := range r.surfaces(r.runResults()) {
		for _, secret := range append(slices.Clone(privateStrings), secretCanary, "not-a-symptom") {
			if strings.Contains(text, secret) {
				t.Errorf("%s contains %q:\n%s", what, secret, text)
			}
		}
	}
}

// schedulerCredential is the credential the scheduler holds, as the acceptance service is given it.
func (r *leakRig) schedulerCredential() holdout.Credential {
	r.t.Helper()
	c, err := credentials{}.SchedulerCredential(r.t.Context(), r.repo)
	if err != nil {
		r.t.Fatal(err)
	}
	return c
}

// comments are the comments of the feature issue.
func (r *leakRig) comments() []forge.Comment {
	r.t.Helper()
	cs, err := r.fg.ListComments(r.t.Context(), r.repo, r.issue.Number)
	if err != nil {
		r.t.Fatal(err)
	}
	return cs
}

// runResults are the results of every run the dispatcher was given, by run ID. A run that has no result yet is absent.
func (r *leakRig) runResults() map[string]holdout.RunResult {
	r.t.Helper()
	out := map[string]holdout.RunResult{}
	jobs := r.disp.all()
	for i := range jobs {
		res, err := r.ho.RunResult(r.t.Context(), r.schedulerCredential(), jobs[i].RunID)
		if err != nil {
			continue
		}
		out[jobs[i].RunID] = res
	}
	return out
}

// wantSurfacesPopulated checks that the surfaces the leak scan reads hold what a failed acceptance leaves there, so an
// empty surface cannot pass the scan for lack of anything to find.
func (r *leakRig) wantSurfacesPopulated(surfaces map[string]string, results map[string]holdout.RunResult) {
	r.t.Helper()
	var failed, blocked int
	comments := r.comments()
	for i := range comments {
		first, _, _ := strings.Cut(comments[i].Body, "\n")
		if !strings.HasPrefix(first, "<!-- lightsout:acceptance:") {
			continue
		}
		switch {
		case strings.HasSuffix(first, ":failed -->"):
			failed++
		case strings.HasSuffix(first, ":blocked -->"):
			blocked++
		}
	}
	if failed == 0 || blocked == 0 {
		r.t.Errorf("factory comments: %d failed receipts and %d blocked receipts, want at least one of each", failed, blocked)
	}
	is, err := r.fg.GetIssue(r.t.Context(), r.repo, r.issue.Number)
	if err != nil {
		r.t.Fatal(err)
	}
	if !slices.Contains(is.Labels, "lightsout:acceptance-blocked") {
		r.t.Errorf("issue labels = %v, want lightsout:acceptance-blocked", is.Labels)
	}
	if log := surfaces["the log"]; log == "" || !strings.Contains(log, "acceptance_driver_failed") {
		r.t.Errorf("the log is empty or lacks the runner's failure message key: %q", log)
	}
	if len(results) < 3 {
		r.t.Errorf("%d run results, want at least 3", len(results))
	}
	symptoms := false
	for id := range results {
		symptoms = symptoms || len(results[id].Symptoms) > 0
	}
	if !symptoms {
		r.t.Error("no run result has a symptom: the symptoms column (migration 0012) was not exercised")
	}
}

// driveToBlock takes the feature through a driver error that carries the canary, two failing runs with repairs and the
// block, and a denied attempt by a coder to open the run.
func (r *leakRig) driveToBlock() {
	r.t.Helper()
	r.mergePR(101, "a", sha1)
	r.mergePR(102, "b", sha2)
	r.reread()
	r.wantState("running")
	// Run 1: the driver fails with the canary in its error and a private path in it.
	r.driver.script(driverStep{err: fmt.Errorf("%s: assertion failed in tests/%s_test.go entry-%s-a", canary, canary, canary)})
	if err := r.runLatest(); err == nil || strings.Contains(err.Error(), canary) {
		r.t.Fatalf("runner error = %v", err)
	}
	r.reread()
	r.wantState("repairing")
	// Run 2: scenarios fail with symptoms. Run 3 exhausts the repair limit and blocks.
	r.mergePR(103, "repair-103", sha4)
	r.cands.set(sha4)
	r.reread()
	r.finishRun(failing("toggle"))
	r.mergePR(104, "repair-104", strings.Repeat("9", 40))
	r.reread()
	r.finishRun(failing("toggle", "persist"))
	r.wantState("blocked")
	// A denied attempt to read the run leaves its own entry in the denial chain.
	before := len(r.chain(r.st.Denials()))
	if _, err := r.ho.Open(r.t.Context(), "coder", r.disp.all()[0].RunID, 1); !errors.Is(err, holdout.ErrDenied) {
		r.t.Fatalf("a coder opened the suite: %v", err)
	}
	wantDenialEntry(r.t, r.st, before, "open", "coder", "coder", "role")
	if len(r.repairs.all()) != 2 || len(r.pager.all()) != 1 {
		r.t.Fatalf("setup: %d repairs, %d pages", len(r.repairs.all()), len(r.pager.all()))
	}
}

// surfaces is everything a coder, an issue, a check run, a log or the audit chains could show, by name.
func (r *leakRig) surfaces(results map[string]holdout.RunResult) map[string]string {
	r.t.Helper()
	ctx := r.t.Context()
	out := map[string]string{"the log": r.logs.String()}
	for id := range results {
		out["the run result of "+id] = fmt.Sprintf("%+v", results[id])
	}
	cs, err := r.fg.ListComments(ctx, r.repo, r.issue.Number)
	if err != nil {
		r.t.Fatal(err)
	}
	for i := range cs {
		out[fmt.Sprintf("comment %d", i)] = cs[i].Body
	}
	is, err := r.fg.GetIssue(ctx, r.repo, r.issue.Number)
	if err != nil {
		r.t.Fatal(err)
	}
	out["the issue"] = fmt.Sprintf("%+v", is)
	for _, sha := range []string{sha1, sha2, sha3, sha4, strings.Repeat("9", 40)} {
		runs, rerr := r.fg.ListCheckRuns(ctx, r.repo, sha)
		if rerr != nil {
			r.t.Fatal(rerr)
		}
		out["check runs of "+sha] = fmt.Sprintf("%+v", runs)
	}
	ds, ns := r.chain(r.st.Decisions()), r.chain(r.st.Denials())
	for i := range ds {
		out[fmt.Sprintf("decision-chain entry %d", i)] = fmt.Sprintf("%+v", &ds[i])
	}
	for i := range ns {
		out[fmt.Sprintf("denial-chain entry %d", i)] = fmt.Sprintf("%+v", &ns[i])
	}
	ledgerID := "m:" + r.issue.NodeID + "@" + string(r.repo) + "#" + strconv.Itoa(r.issue.Number) // acceptance's place-keyed ledger ID
	for _, id := range []string{"f:" + r.issue.NodeID, ledgerID, "open:" + string(r.repo)} {
		row, ok := r.rowRaw(id)
		if !ok {
			r.t.Fatalf("row %s is missing: the scenario writes it", id)
		}
		out["row "+id] = string(row.Payload)
	}
	js, qs := r.disp.all(), r.repairs.all()
	for i := range js {
		out[fmt.Sprintf("job %d", i)] = fmt.Sprintf("%+v", &js[i])
	}
	for i := range qs {
		out[fmt.Sprintf("repair request %d", i)] = fmt.Sprintf("%+v", &qs[i])
	}
	for i, p := range r.pager.all() {
		out[fmt.Sprintf("page %d", i)] = fmt.Sprintf("%+v", p)
	}
	return out
}

// noHealth is runner-health evidence that never shows a recorded result.
type noHealth struct{}

func (noHealth) RecordedSince(context.Context, time.Time) (bool, error) { return false, nil }
