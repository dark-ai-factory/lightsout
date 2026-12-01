// Copyright 2026 The Lightsout Authors
// SPDX-License-Identifier: Apache-2.0

package coder_test

import (
	"bytes"
	"context"
	"errors"
	"log/slog"
	"os"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/elliott-davis/lightsout/internal/catalog/catalogtest"

	"github.com/elliott-davis/lightsout/internal/audit"
	"github.com/elliott-davis/lightsout/internal/coder"
	"github.com/elliott-davis/lightsout/internal/cost"
	"github.com/elliott-davis/lightsout/internal/forge"
	"github.com/elliott-davis/lightsout/internal/harness/harnesstest"
	"github.com/elliott-davis/lightsout/internal/innerloop"
	"github.com/elliott-davis/lightsout/internal/install"
	"github.com/elliott-davis/lightsout/internal/install/installtest"
	"github.com/elliott-davis/lightsout/internal/intake"
	"github.com/elliott-davis/lightsout/internal/quota"
	"github.com/elliott-davis/lightsout/internal/runrecord/memrecord"
	"github.com/elliott-davis/lightsout/internal/runtime"
	"github.com/elliott-davis/lightsout/internal/runtime/fake"
	"github.com/elliott-davis/lightsout/internal/specplan"
	"github.com/elliott-davis/lightsout/internal/store/memstore"
)

const (
	installRevision = "9f9f9f9f9f9f9f9f9f9f9f9f9f9f9f9f9f9f9f9f"
	repoID          = forge.RepoID("111") // listed in team github:team:42 of the install fixture
	featureNode     = "I_kwDOAbCd12"
	specSHA         = "cccccccccccccccccccccccccccccccccccccccc"
	planKey         = "dark-mode"
	oldQuotas       = "quotas:\n  teams: [{ teamId: \"github:team:9876\", agentSessions: 4, ciRuns: 8 }]\n  defaultTeam: { agentSessions: 2, ciRuns: 4 }\n  ciRunsPerPRPerHour: 6\n"
	newQuotas       = "quotas:\n  teams: [{ teamId: \"github:team:42\", agentSessions: 1, ciRuns: 2, repos: [\"111\", \"112\"] }]\n  defaultTeam: { agentSessions: 3, ciRuns: 2 }\n  ciRunsPerPRPerHour: 6\n"
)

// testPlan is the switch pull request first, then two pull requests that depend on it (INT-14).
func testPlan() *specplan.Plan {
	return &specplan.Plan{
		Key: planKey,
		Spec: []specplan.SpecItem{
			{ID: "s1", Text: "Add the switch."},
			{ID: "s2", Text: "A toggle in the header."},
			{ID: "s3", Text: "Remember it."},
		},
		PRs: []specplan.PR{
			{ID: "flag", Title: "Add the switch", SpecItems: []string{"s1"}, AddsSwitch: true},
			{ID: "header", Title: "Header toggle", DependsOn: []string{"flag"}, SpecItems: []string{"s2"}},
			{ID: "store", Title: "Remember the choice", DependsOn: []string{"flag"}, SpecItems: []string{"s3"}},
		},
		Complete: true,
	}
}

// fakePlans serves one PlanView, which a test edits.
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

func readyView() intake.PlanView {
	return intake.PlanView{
		Node: featureNode, Repo: repoID, Number: 7, State: "planned", Key: planKey, Revision: "rev-1", Plan: testPlan(), Standing: true,
		Committed: &intake.CommittedSpec{PlanRevision: "rev-1", SHA: specSHA, Ref: specplan.SpecRef(planKey, "rev-1")},
	}
}

type fakeMerges struct {
	mu     sync.Mutex
	merged map[string]bool
}

func (f *fakeMerges) Merged(context.Context, string) (map[string]bool, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	out := map[string]bool{}
	for k, v := range f.merged {
		out[k] = v
	}
	return out, nil
}

func (f *fakeMerges) merge(id string) {
	f.mu.Lock()
	defer f.mu.Unlock()
	if f.merged == nil {
		f.merged = map[string]bool{}
	}
	f.merged[id] = true
}

type fakeRecipes struct {
	g   innerloop.Guidance
	err error
}

func (f fakeRecipes) ForCoder(context.Context, forge.RepoID) (innerloop.Guidance, error) {
	if f.g.Mode == "" {
		return innerloop.Guidance{Mode: innerloop.ModeCI}, f.err
	}
	return f.g, f.err
}

type fakeUsage struct {
	tokens, gpu int64
	err         error
	mu          sync.Mutex
	asked       []string
}

func (f *fakeUsage) SessionTotals(_ context.Context, id string) (int64, int64, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.asked = append(f.asked, id)
	return f.tokens, f.gpu, f.err
}

// recordingMeter wraps a real meter and keeps what it was asked and what it recorded.
type recordingMeter struct {
	m    *cost.Meter
	fail error // when set, RecordSession records nothing and returns it

	mu   sync.Mutex
	ends []cost.SessionEnd
	attr []cost.Attribution
	got  []cost.Recorded
}

func (r *recordingMeter) RecordSession(ctx context.Context, a cost.Attribution, end cost.SessionEnd) (cost.Recorded, error) {
	if r.fail != nil {
		r.mu.Lock()
		defer r.mu.Unlock()
		r.ends, r.attr, r.got = append(r.ends, end), append(r.attr, a), append(r.got, cost.Recorded{})
		return cost.Recorded{}, r.fail
	}
	rec, err := r.m.RecordSession(ctx, a, end)
	r.mu.Lock()
	defer r.mu.Unlock()
	r.ends, r.attr, r.got = append(r.ends, end), append(r.attr, a), append(r.got, rec)
	return rec, err
}

type fakeNotifier struct {
	mu   sync.Mutex
	got  []cost.Charge
	node []string
	err  error // returned by every Notify, after it is recorded
	done chan struct{}
}

func (f *fakeNotifier) Notify(_ context.Context, node string, c cost.Charge) error {
	f.mu.Lock()
	f.got, f.node = append(f.got, c), append(f.node, node)
	f.mu.Unlock()
	select {
	case f.done <- struct{}{}:
	default:
	}
	return f.err
}

type fence struct{}

func (fence) HaltedNow(context.Context) (bool, error) { return false, nil }

type source struct{ cfg *install.Config }

func (s source) Current(context.Context) (*install.Config, error) { return s.cfg, nil }

// spySessions counts what reaches the scheduler.
type spySessions struct {
	inner coder.Sessions
	// afterStart, when set, runs after the scheduler started a session and before Start returns it to the coder.
	afterStart func()
	mu         sync.Mutex
	n          int
}

func (s *spySessions) Start(ctx context.Context, req runtime.StartRequest) (*quota.Running, error) {
	s.mu.Lock()
	s.n++
	s.mu.Unlock()
	run, err := s.inner.Start(ctx, req)
	if err == nil && s.afterStart != nil {
		s.afterStart()
	}
	return run, err
}

func (s *spySessions) calls() int {
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.n
}

// syncBuffer is a buffer the logger and the test can use at once.
type syncBuffer struct {
	mu sync.Mutex
	b  bytes.Buffer
}

func (s *syncBuffer) Write(p []byte) (int, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.b.Write(p)
}

func (s *syncBuffer) String() string {
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.b.String()
}

// logEntry is one record a recLogs handler saw.
type logEntry struct {
	level slog.Level
	msg   string
	attrs map[string]string
}

// recLogs is a slog handler that keeps every record, and also writes the text form to out.
type recLogs struct {
	text slog.Handler

	mu      sync.Mutex
	entries []logEntry
	signal  chan struct{} // receives a value for every record, if there is room
}

func newRecLogs(out *syncBuffer) *recLogs {
	return &recLogs{text: slog.NewTextHandler(out, nil), signal: make(chan struct{}, 64)}
}

func (h *recLogs) Enabled(context.Context, slog.Level) bool { return true }

func (h *recLogs) Handle(ctx context.Context, r slog.Record) error {
	e := logEntry{level: r.Level, msg: r.Message, attrs: map[string]string{}}
	r.Attrs(func(a slog.Attr) bool { e.attrs[a.Key] = a.Value.String(); return true })
	h.mu.Lock()
	h.entries = append(h.entries, e)
	h.mu.Unlock()
	select {
	case h.signal <- struct{}{}:
	default:
	}
	return h.text.Handle(ctx, r)
}

func (h *recLogs) WithAttrs([]slog.Attr) slog.Handler { return h }
func (h *recLogs) WithGroup(string) slog.Handler      { return h }

// withPrefix returns the records whose message starts with prefix.
func (h *recLogs) withPrefix(prefix string) []logEntry {
	h.mu.Lock()
	defer h.mu.Unlock()
	var out []logEntry
	for _, e := range h.entries {
		if strings.HasPrefix(e.msg, prefix) {
			out = append(out, e)
		}
	}
	return out
}

// rig is a coder over a real quota scheduler, a real launcher and the fake runtime, with a team limit of one session.
type rig struct {
	t        *testing.T
	coder    *coder.Coder
	plans    *fakePlans
	merges   *fakeMerges
	rt       *fake.Runtime
	sessions *spySessions
	usage    *fakeUsage
	meter    *recordingMeter
	notifier *fakeNotifier
	log      *audit.Log
	logs     *syncBuffer
	rec      *recLogs
	sched    *quota.Scheduler
	cancel   context.CancelFunc
	wg       sync.WaitGroup
	// schedGate, when set, holds the scheduler's Run until openGate closes it.
	schedGate chan struct{}
	gateOnce  sync.Once
	// noSchedRun is rigOpts.noSchedRun: waitServing waits only for the coder.
	noSchedRun bool
}

// openGate lets a held scheduler start serving. It is safe to call more than once and when no gate is set.
func (r *rig) openGate() {
	if r.schedGate == nil {
		return
	}
	r.gateOnce.Do(func() { close(r.schedGate) })
}

type rigOpts struct {
	recipes coder.Recipes
	noRun   bool
	// usageErr, meterErr and notifyErr make the session-end accounting fail at that step.
	usageErr, meterErr, notifyErr error
	// afterStart runs inside Sessions.Start after the scheduler started the session.
	afterStart    func()
	holdScheduler bool // the scheduler's Run waits until waitServing has seen it not serving, so a test can check that the rig waits for it
	noSchedRun    bool // the coder's Run serves but the scheduler's Run never starts
}

func newRig(t *testing.T, o rigOpts) *rig {
	t.Helper()
	data, err := os.ReadFile("../install/testdata/valid.yaml")
	if err != nil {
		t.Fatal(err)
	}
	if !bytes.Contains(data, []byte(oldQuotas)) {
		t.Fatal("the install fixture's quotas block changed")
	}
	cfg, err := install.Parse(bytes.Replace(data, []byte(oldQuotas), []byte(newQuotas), 1))
	if err != nil {
		t.Fatal(err)
	}
	if cfg, err = cfg.WithRevision(installRevision); err != nil {
		t.Fatal(err)
	}
	src := source{cfg}
	now := func() time.Time { return time.Date(2026, 11, 28, 12, 0, 0, 0, time.UTC) }
	quiet := slog.New(slog.DiscardHandler)
	r := &rig{
		t: t, plans: &fakePlans{view: readyView()}, merges: &fakeMerges{}, rt: &fake.Runtime{}, usage: &fakeUsage{tokens: 123, gpu: 7},
		notifier: &fakeNotifier{done: make(chan struct{}, 8), err: o.notifyErr}, logs: &syncBuffer{},
	}
	r.usage.err = o.usageErr
	r.rec = newRecLogs(r.logs)

	st, err := memstore.New(now)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = st.Close() })
	blockSleep := func(ctx context.Context, _ time.Duration) error { <-ctx.Done(); return ctx.Err() }
	q, err := quota.New(quota.Deps{Store: st, Install: src, Now: now, Sleep: blockSleep, Jitter: func() float64 { return 0 }, Logger: quiet}, quota.Config{})
	if err != nil {
		t.Fatal(err)
	}
	signer := installtest.NewSigner("q1", "fixture")
	quals := installtest.NewStore()
	for _, role := range cfg.Roles() {
		p, _ := cfg.Role(role)
		enc, _ := installtest.Encode(signer.Record(p.TupleDigest(), install.ResultPass))
		quals.Put(enc)
	}
	if r.log, err = audit.New(audit.NewMemory(), now); err != nil {
		t.Fatal(err)
	}
	l, err := runtime.NewLauncher(runtime.Config{
		Templates: catalogtest.Source(t),
		Runtime:   r.rt, Install: src, Qualifications: quals, Audit: r.log, Identity: "spiffe://factory/launcher", BuildVersion: "test-1",
		Harness: harnesstest.Sandbox(t),
	})
	if err != nil {
		t.Fatal(err)
	}
	sched, err := quota.NewScheduler(quota.SchedulerDeps{Quota: q, Launcher: l, Fence: fence{}, Sleep: blockSleep, Logger: quiet}, quota.SchedulerConfig{})
	if err != nil {
		t.Fatal(err)
	}
	r.sched = sched
	r.sessions = &spySessions{inner: sched, afterStart: o.afterStart}
	ledger := memrecord.New()
	m, err := cost.New(cost.Config{Ledger: ledger, Install: src, Clock: now, Logger: quiet})
	if err != nil {
		t.Fatal(err)
	}
	r.meter = &recordingMeter{m: m, fail: o.meterErr}
	recipes := o.recipes
	if recipes == nil {
		recipes = fakeRecipes{}
	}
	c, err := coder.New(coder.Deps{
		Plans: r.plans, Merges: r.merges, Sessions: r.sessions, Recipes: recipes, Usage: r.usage, Meter: r.meter, Notifier: r.notifier,
		Clock: now, Logger: slog.New(r.rec),
	}, coder.Config{DetachTimeout: 5 * time.Second})
	if err != nil {
		t.Fatal(err)
	}
	r.coder = c
	if o.noRun {
		return r
	}
	ctx, cancel := context.WithCancel(t.Context())
	r.cancel = cancel
	// Run shares its context with the scheduler's Run: both stop together.
	if o.holdScheduler {
		r.schedGate = make(chan struct{})
	}
	r.noSchedRun = o.noSchedRun
	r.wg.Add(2)
	go func() {
		defer r.wg.Done()
		if o.noSchedRun {
			return
		}
		if r.schedGate != nil {
			select {
			case <-r.schedGate:
			case <-ctx.Done():
				return
			}
		}
		if rerr := sched.Run(ctx); rerr != nil {
			t.Errorf("scheduler Run = %v", rerr)
		}
	}()
	go func() {
		defer r.wg.Done()
		if rerr := c.Run(ctx); rerr != nil {
			t.Errorf("coder Run = %v", rerr)
		}
	}()
	t.Cleanup(func() {
		r.openGate()
		cancel()
		done := make(chan struct{})
		go func() { r.wg.Wait(); close(done) }()
		select {
		case <-done:
		case <-time.After(10 * time.Second):
			t.Error("Run did not return")
		}
	})
	r.waitServing()
	return r
}

// waitServing blocks until neither the coder nor the quota scheduler answers ErrNotRunning. It starts nothing. Both are
// probed because the coder's probe returns ErrUnknownPR without reaching the scheduler, so it cannot tell whether the
// scheduler's Run is serving yet.
func (r *rig) waitServing() {
	r.t.Helper()
	deadline := time.Now().Add(5 * time.Second)
	for time.Now().Before(deadline) {
		// An unknown PR is refused after the running check, so this probes Run without starting a session.
		_, err := r.coder.StartPR(r.t.Context(), coder.Assignment{Feature: featureNode, PR: "no-such-pr"})
		coderUp := !errors.Is(err, coder.ErrNotRunning)
		// A zero request fails validation right after the scheduler's running check, before the fence, the quota store
		// or the launcher, so it has no side effects and bypasses spySessions.
		_, err = r.sched.Start(r.t.Context(), runtime.StartRequest{})
		switch {
		case errors.Is(err, quota.ErrNotRunning):
			if r.noSchedRun {
				// The scheduler is meant to stay down: wait only for the coder.
				if coderUp {
					return
				}
				break
			}
			r.openGate()
		case errors.Is(err, runtime.ErrInvalidRequest):
			if coderUp {
				return
			}
		default:
			r.t.Fatalf("scheduler probe = %v, want quota.ErrNotRunning or runtime.ErrInvalidRequest", err)
		}
		time.Sleep(time.Millisecond)
	}
	r.t.Fatal("the coder and the quota scheduler did not both start serving")
}

func (r *rig) starts() []runtime.Spec { return r.rt.Starts() }

func contains(s string, subs ...string) bool {
	for _, sub := range subs {
		if !strings.Contains(s, sub) {
			return false
		}
	}
	return true
}
