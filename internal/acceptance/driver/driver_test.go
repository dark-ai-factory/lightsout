// Copyright 2026 The Lightsout Authors
// SPDX-License-Identifier: Apache-2.0

package driver_test

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"io/fs"
	"log/slog"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/google/go-cmp/cmp"

	"github.com/elliott-davis/lightsout/internal/acceptance"
	"github.com/elliott-davis/lightsout/internal/acceptance/acceptancetest"
	"github.com/elliott-davis/lightsout/internal/acceptance/candidates"
	"github.com/elliott-davis/lightsout/internal/acceptance/driver"
	"github.com/elliott-davis/lightsout/internal/forge"
	"github.com/elliott-davis/lightsout/internal/forge/gittree"
	"github.com/elliott-davis/lightsout/internal/holdout"
)

const (
	canary    = "CANARY-PRIVATE-91bd"
	switchKey = "dark-mode"
	flagsPath = "src/flagd/flags.flagd.json"
	flagsDoc  = `{"$schema":"https://flagd.dev/schema/v0/flags.json","flags":{"dark-mode":{"state":"ENABLED","variants":{"on":true,"off":false},"defaultVariant":"off"}}}`
)

var (
	sha1     = strings.Repeat("a", 40)
	artifact = "sha256:" + strings.Repeat("e", 64)
	layerA   = "layer-" + canary + "-a"
	layerB   = "layer-" + canary + "-b"
)

// trees serves one tree for every commit and counts reads.
type trees struct {
	mu    sync.Mutex
	fsys  fs.FS
	calls int
	err   error
}

func (tr *trees) Tree(context.Context, forge.RepoID, string) (fs.FS, error) {
	tr.mu.Lock()
	defer tr.mu.Unlock()
	tr.calls++
	return tr.fsys, tr.err
}

func newTrees(t *testing.T, flags string) *trees {
	t.Helper()
	tree, err := gittree.New([]gittree.Entry{{Path: flagsPath, Mode: gittree.ModeBlob, Data: []byte(flags)}}, gittree.Limits{})
	if err != nil {
		t.Fatal(err)
	}
	return &trees{fsys: tree}
}

type fakeEnv struct {
	mu       sync.Mutex
	torn     int
	tornCtx  error
	tearDown error
}

func (e *fakeEnv) Endpoint() string { return "http://candidate.invalid" }

func (e *fakeEnv) Teardown(ctx context.Context) error {
	e.mu.Lock()
	defer e.mu.Unlock()
	e.torn++
	e.tornCtx = ctx.Err()
	return e.tearDown
}

type environments struct {
	mu    sync.Mutex
	specs []driver.Spec
	err   error
	env   *fakeEnv
}

func (e *environments) Provision(_ context.Context, s driver.Spec) (driver.Environment, error) {
	e.mu.Lock()
	defer e.mu.Unlock()
	e.specs = append(e.specs, s)
	if e.err != nil {
		return nil, e.err
	}
	return e.env, nil
}

type executor func(ctx context.Context, in driver.ExecInput) ([]acceptance.ScenarioReport, error)

func (f executor) Run(ctx context.Context, in driver.ExecInput) ([]acceptance.ScenarioReport, error) {
	return f(ctx, in)
}

func pass(ids ...string) []acceptance.ScenarioReport {
	var out []acceptance.ScenarioReport
	for _, id := range ids {
		out = append(out, acceptance.ScenarioReport{ScenarioID: id, Passed: true})
	}
	return out
}

// rig is a real holdout store with an opened attempt, so the driver gets a real Reader.
type rig struct {
	t     *testing.T
	trees *trees
	envs  *environments
	logs  *bytes.Buffer
	job   acceptance.Job
	rd    *holdout.Reader
	ho    *acceptancetest.Holdouts
}

func newRig(t *testing.T) *rig {
	t.Helper()
	tr := newTrees(t, flagsDoc)
	cfg, err := candidates.SwitchConfigAt(t.Context(), tr, "r1", sha1, switchKey)
	if err != nil {
		t.Fatal(err)
	}
	digest, err := cfg.Digest()
	if err != nil {
		t.Fatal(err)
	}
	ho := acceptancetest.New(t, "r1", 7, holdout.Bundle{
		Scenarios: []holdout.Binding{
			{ScenarioID: "s1", Layer: layerA, Entry: "entry-" + canary + "-1", Private: []string{"priv-" + canary + "-1"}},
			{ScenarioID: "s2", Layer: layerB, Entry: "entry-" + canary + "-2", Private: []string{"priv-" + canary + "-2"}},
			{ScenarioID: "s3", Layer: layerA, Entry: "entry-" + canary + "-3"},
		},
		Files: []holdout.File{{Path: "tests/" + canary + "_test.go", Mode: 0o644, Kind: holdout.KindTest, Bytes: []byte("package t // " + canary)}},
	})
	job := ho.Grant(acceptancetest.Pins{RunID: "run-1", SwitchKey: switchKey, CandidateSHA: sha1, ArtifactDigest: artifact, SwitchConfigDigest: digest}, 1)
	rd, err := ho.Store.Open(t.Context(), holdout.Credential("runner:"+job.Assignment), job.RunID, 1)
	if err != nil {
		t.Fatal(err)
	}
	tr.calls = 0
	return &rig{t: t, trees: tr, envs: &environments{env: &fakeEnv{}}, logs: &bytes.Buffer{}, job: job, rd: rd, ho: ho}
}

func (r *rig) driver(exs map[string]executor) *driver.Layered {
	r.t.Helper()
	m := map[string]driver.Executor{}
	for k, v := range exs {
		m[k] = v
	}
	d, err := driver.New(driver.Deps{Trees: r.trees, Environments: r.envs, Executors: m, Logger: slog.New(slog.NewJSONHandler(r.logs, nil))})
	if err != nil {
		r.t.Fatal(err)
	}
	return d
}

func (r *rig) run(d *driver.Layered) (acceptance.Report, error) {
	r.t.Helper()
	return d.Run(r.t.Context(), acceptance.DriverInput{Job: r.job, Bindings: r.rd.Bindings()}, r.rd)
}

// readPrivate is what a real executor does: it reads the private files and bindings.
func readPrivate(in driver.ExecInput) {
	for _, p := range in.Reader.Paths() {
		_, _ = in.Reader.File(p)
	}
}

func allPass() map[string]executor {
	return map[string]executor{
		layerA: func(_ context.Context, in driver.ExecInput) ([]acceptance.ScenarioReport, error) {
			readPrivate(in)
			return pass("s1", "s3"), nil
		},
		layerB: func(_ context.Context, in driver.ExecInput) ([]acceptance.ScenarioReport, error) {
			readPrivate(in)
			return pass("s2"), nil
		},
	}
}

func TestDriver_EnvironmentGetsPublicPinsOnly(t *testing.T) { // AGT-2, SEC-11
	t.Parallel()
	r := newRig(t)
	rep, err := r.run(r.driver(allPass()))
	if err != nil {
		t.Fatal(err)
	}
	if len(rep.Scenarios) != 3 {
		t.Fatalf("report = %+v", rep)
	}
	if len(r.envs.specs) != 1 {
		t.Fatalf("%d provisions", len(r.envs.specs))
	}
	spec := r.envs.specs[0]
	if text := fmt.Sprintf("%#v", spec); strings.Contains(text, canary) {
		t.Errorf("the spec holds a canary: %s", text)
	}
	if len(spec.Switch.Overrides) != 1 || spec.Switch.Overrides[0] != (candidates.Override{Key: switchKey, Variant: "on"}) {
		t.Errorf("switch overrides = %+v, want the on variant", spec.Switch.Overrides)
	}
	want := driver.Spec{Repo: "r1", RunID: "run-1", Attempt: 1, CandidateSHA: sha1, ArtifactDigest: artifact, Switch: spec.Switch}
	if diff := cmp.Diff(want, spec); diff != "" {
		t.Errorf("spec (-want +got):\n%s", diff)
	}
	mustNotContain(t, r.logs.String())
	if r.envs.env.torn != 1 {
		t.Errorf("%d teardowns, want 1", r.envs.env.torn)
	}
}

func mustNotContain(t *testing.T, texts ...string) {
	t.Helper()
	for _, text := range texts {
		if strings.Contains(text, canary) {
			t.Errorf("the canary leaked: %s", text)
		}
	}
}

func TestDriver_SwappedSwitchKeyIsJobMismatch(t *testing.T) { // PIP-3, SEC-10
	t.Parallel()
	for name, mut := range map[string]func(j *acceptance.Job){
		"a key the tree does not define": func(j *acceptance.Job) { j.SwitchKey = "other-key" },
		"another configuration digest":   func(j *acceptance.Job) { j.SwitchConfigDigest = "sha256:" + strings.Repeat("9", 64) },
	} {
		t.Run(name, func(t *testing.T) {
			t.Parallel()
			r := newRig(t)
			mut(&r.job)
			_, err := r.run(r.driver(allPass()))
			if !errors.Is(err, acceptance.ErrJobMismatch) {
				t.Fatalf("error = %v, want ErrJobMismatch", err)
			}
			if len(r.envs.specs) != 0 {
				t.Error("an environment was provisioned for a mismatched job")
			}
		})
	}
}

func TestDriver_TreeReadFailureIsUnavailable(t *testing.T) { // P6
	t.Parallel()
	r := newRig(t)
	r.trees.err = fmt.Errorf("the forge said %s", canary)
	_, err := r.run(r.driver(allPass()))
	if !errors.Is(err, acceptance.ErrDriverUnavailable) || errors.Is(err, acceptance.ErrJobMismatch) || strings.Contains(err.Error(), canary) {
		t.Fatalf("error = %v", err)
	}
	if len(r.envs.specs) != 0 {
		t.Error("an environment was provisioned")
	}
}

func TestDriver_UnknownLayerIsUnavailable(t *testing.T) {
	t.Parallel()
	r := newRig(t)
	exs := allPass()
	delete(exs, layerB)
	_, err := r.run(r.driver(exs))
	if !errors.Is(err, acceptance.ErrDriverUnavailable) || strings.Contains(err.Error(), canary) {
		t.Fatalf("error = %v, want ErrDriverUnavailable without the layer name", err)
	}
	if len(r.envs.specs) != 0 || r.trees.calls != 0 {
		t.Errorf("%d provisions and %d tree reads before the layer check", len(r.envs.specs), r.trees.calls)
	}
	mustNotContain(t, r.logs.String())
}

func TestDriver_ProvisionFailureIsUnavailableWithoutText(t *testing.T) { // SEC-11
	t.Parallel()
	r := newRig(t)
	r.envs.err = fmt.Errorf("the platform said %s", canary)
	_, err := r.run(r.driver(allPass()))
	if !errors.Is(err, acceptance.ErrDriverUnavailable) || errors.Is(err, driver.ErrCandidateDown) {
		t.Fatalf("error = %v, want ErrDriverUnavailable", err)
	}
	mustNotContain(t, err.Error(), r.logs.String())
}

func TestDriver_CandidateDownAtProvisionRecordsUnavailable(t *testing.T) { // PIP-15
	t.Parallel()
	r := newRig(t)
	r.envs.err = fmt.Errorf("%s: %w", canary, driver.ErrCandidateDown)
	rep, err := r.run(r.driver(allPass()))
	if err != nil {
		t.Fatalf("error = %v, want nil", err)
	}
	got := map[string]holdout.Symptom{}
	for _, s := range rep.Scenarios {
		if s.Passed {
			t.Errorf("%s passed", s.ScenarioID)
		}
		got[s.ScenarioID] = s.Symptom
	}
	want := map[string]holdout.Symptom{"s1": holdout.SymptomUnavailable, "s2": holdout.SymptomUnavailable, "s3": holdout.SymptomUnavailable}
	if diff := cmp.Diff(want, got); diff != "" {
		t.Errorf("symptoms (-want +got):\n%s", diff)
	}
	mustNotContain(t, r.logs.String())
}

func TestDriver_CandidateDownInExecutorMarksLayer(t *testing.T) { // PIP-15
	t.Parallel()
	r := newRig(t)
	exs := allPass()
	exs[layerA] = func(context.Context, driver.ExecInput) ([]acceptance.ScenarioReport, error) {
		return pass("s1"), fmt.Errorf("%s: %w", canary, driver.ErrCandidateDown)
	}
	rep, err := r.run(r.driver(exs))
	if err != nil {
		t.Fatal(err)
	}
	want := []acceptance.ScenarioReport{
		{ScenarioID: "s1", Symptom: holdout.SymptomUnavailable},
		{ScenarioID: "s3", Symptom: holdout.SymptomUnavailable},
		{ScenarioID: "s2", Passed: true},
	}
	if diff := cmp.Diff(want, rep.Scenarios); diff != "" {
		t.Errorf("report (-want +got):\n%s", diff)
	}
	if r.envs.env.torn != 1 {
		t.Errorf("%d teardowns", r.envs.env.torn)
	}
}

func TestDriver_ExecutorErrorIsUnavailableAndTearsDown(t *testing.T) {
	t.Parallel()
	r := newRig(t)
	exs := allPass()
	exs[layerB] = func(context.Context, driver.ExecInput) ([]acceptance.ScenarioReport, error) {
		return nil, fmt.Errorf("the executor said %s", canary)
	}
	_, err := r.run(r.driver(exs))
	if !errors.Is(err, acceptance.ErrDriverUnavailable) {
		t.Fatalf("error = %v", err)
	}
	mustNotContain(t, err.Error(), r.logs.String())
	if r.envs.env.torn != 1 {
		t.Errorf("%d teardowns, want 1", r.envs.env.torn)
	}
}

func TestDriver_ExecutorPanicStillTearsDown(t *testing.T) {
	t.Parallel()
	r := newRig(t)
	exs := allPass()
	exs[layerA] = func(context.Context, driver.ExecInput) ([]acceptance.ScenarioReport, error) {
		panic("the executor said " + canary)
	}
	d := r.driver(exs)
	func() {
		defer func() {
			if recover() == nil {
				t.Error("the panic did not propagate (the runner recovers it)")
			}
		}()
		_, _ = r.run(d)
	}()
	if r.envs.env.torn != 1 {
		t.Errorf("%d teardowns, want 1", r.envs.env.torn)
	}
}

func TestDriver_TeardownRunsAfterCancellationAndFailureIsStatic(t *testing.T) {
	t.Parallel()
	r := newRig(t)
	r.envs.env.tearDown = fmt.Errorf("the platform said %s", canary)
	ctx, cancel := context.WithCancel(t.Context())
	defer cancel()
	exs := allPass()
	exs[layerA] = func(context.Context, driver.ExecInput) ([]acceptance.ScenarioReport, error) {
		cancel()
		return pass("s1", "s3"), nil
	}
	_, err := r.driver(exs).Run(ctx, acceptance.DriverInput{Job: r.job, Bindings: r.rd.Bindings()}, r.rd)
	if !errors.Is(err, acceptance.ErrDriverUnavailable) {
		t.Fatalf("error = %v, want ErrDriverUnavailable", err)
	}
	if r.envs.env.torn != 1 || r.envs.env.tornCtx != nil {
		t.Errorf("%d teardowns with context error %v, want one with a live context", r.envs.env.torn, r.envs.env.tornCtx)
	}
	mustNotContain(t, r.logs.String())
	if !strings.Contains(r.logs.String(), "acceptance_environment_teardown_failed") {
		t.Errorf("no teardown failure logged:\n%s", r.logs.String())
	}
}

func TestDriver_ReportOutsideLayerIsBadReport(t *testing.T) {
	t.Parallel()
	r := newRig(t)
	exs := allPass()
	exs[layerA] = func(context.Context, driver.ExecInput) ([]acceptance.ScenarioReport, error) {
		return pass("s1", "s2"), nil // s2 is bound to the other layer
	}
	if _, err := r.run(r.driver(exs)); !errors.Is(err, acceptance.ErrBadReport) {
		t.Fatalf("error = %v, want ErrBadReport", err)
	}
	if r.envs.env.torn != 1 {
		t.Errorf("%d teardowns", r.envs.env.torn)
	}
}

func TestDriver_MergesLayerReports(t *testing.T) {
	t.Parallel()
	r := newRig(t)
	var sawBindings []string
	exs := allPass()
	exs[layerA] = func(_ context.Context, in driver.ExecInput) ([]acceptance.ScenarioReport, error) {
		for _, b := range in.Bindings {
			sawBindings = append(sawBindings, b.ScenarioID)
		}
		if in.Endpoint != "http://candidate.invalid" || in.Reader == nil {
			t.Errorf("exec input = %+v", in)
		}
		return []acceptance.ScenarioReport{{ScenarioID: "s1", Passed: true}, {ScenarioID: "s3", Symptom: holdout.SymptomMismatch}}, nil
	}
	exs[layerB] = func(context.Context, driver.ExecInput) ([]acceptance.ScenarioReport, error) {
		return []acceptance.ScenarioReport{{ScenarioID: "s2", Symptom: holdout.SymptomTimeout}}, nil
	}
	rep, err := r.run(r.driver(exs))
	if err != nil {
		t.Fatal(err)
	}
	want := []acceptance.ScenarioReport{
		{ScenarioID: "s1", Passed: true}, {ScenarioID: "s3", Symptom: holdout.SymptomMismatch}, {ScenarioID: "s2", Symptom: holdout.SymptomTimeout},
	}
	if diff := cmp.Diff(want, rep.Scenarios); diff != "" {
		t.Errorf("report (-want +got):\n%s", diff)
	}
	if diff := cmp.Diff([]string{"s1", "s3"}, sawBindings); diff != "" {
		t.Errorf("layer bindings (-want +got):\n%s", diff)
	}
}

func TestNew_RejectsBadDeps(t *testing.T) {
	t.Parallel()
	r := newRig(t)
	good := driver.Deps{Trees: r.trees, Environments: r.envs, Executors: map[string]driver.Executor{"x": executor(nil)}, Logger: slog.New(slog.DiscardHandler)}
	if _, err := driver.New(good); err != nil {
		t.Fatal(err)
	}
	for name, mut := range map[string]func(*driver.Deps){
		"trees": func(d *driver.Deps) { d.Trees = nil }, "environments": func(d *driver.Deps) { d.Environments = nil },
		"executors": func(d *driver.Deps) { d.Executors = nil }, "logger": func(d *driver.Deps) { d.Logger = nil },
		"a nil executor": func(d *driver.Deps) { d.Executors = map[string]driver.Executor{"x": nil} },
	} {
		d := good
		mut(&d)
		if _, err := driver.New(d); err == nil {
			t.Errorf("%s: accepted", name)
		}
	}
}

// hangingEnv blocks in Teardown until its context ends.
type hangingEnv struct {
	started chan struct{}
	ctxErr  chan error
}

func (e *hangingEnv) Endpoint() string { return "http://candidate.invalid" }

func (e *hangingEnv) Teardown(ctx context.Context) error {
	close(e.started)
	<-ctx.Done()
	e.ctxErr <- ctx.Err()
	return ctx.Err()
}

func TestDriver_TeardownIsBounded(t *testing.T) { // SEC-6, P6
	t.Parallel()
	r := newRig(t)
	env := &hangingEnv{started: make(chan struct{}), ctxErr: make(chan error, 1)}
	envs := &envFunc{env: env}
	ctx, cancel := context.WithCancel(t.Context())
	defer cancel()
	d, err := driver.New(driver.Deps{
		Trees: r.trees, Environments: envs, Executors: map[string]driver.Executor{layerA: executor(func(context.Context, driver.ExecInput) ([]acceptance.ScenarioReport, error) {
			cancel() // the run is cancelled mid-executor
			return pass("s1", "s3"), nil
		}), layerB: executor(func(context.Context, driver.ExecInput) ([]acceptance.ScenarioReport, error) {
			return pass("s2"), nil
		})},
		Logger: slog.New(slog.NewJSONHandler(r.logs, nil)), TeardownTimeout: 5 * time.Millisecond,
	})
	if err != nil {
		t.Fatal(err)
	}
	done := make(chan error, 1)
	go func() {
		_, rerr := d.Run(ctx, acceptance.DriverInput{Job: r.job, Bindings: r.rd.Bindings()}, r.rd)
		done <- rerr
	}()
	<-env.started
	if got := <-env.ctxErr; !errors.Is(got, context.DeadlineExceeded) {
		t.Errorf("teardown context error = %v, want DeadlineExceeded", got)
	}
	if err := <-done; !errors.Is(err, acceptance.ErrDriverUnavailable) {
		t.Errorf("Run = %v, want ErrDriverUnavailable", err)
	}
	if !strings.Contains(r.logs.String(), "acceptance_environment_teardown_failed") {
		t.Errorf("no teardown failure logged:\n%s", r.logs.String())
	}
}

func TestDriver_CancelledRunStopsBeforeNextLayer(t *testing.T) { // SEC-6, AGT-2
	t.Parallel()
	r := newRig(t)
	ctx, cancel := context.WithCancel(t.Context())
	defer cancel()
	var bCalls atomic.Int32
	d := r.driver(map[string]executor{layerA: executor(func(context.Context, driver.ExecInput) ([]acceptance.ScenarioReport, error) {
		cancel()
		return pass("s1", "s3"), nil
	}), layerB: executor(func(context.Context, driver.ExecInput) ([]acceptance.ScenarioReport, error) {
		bCalls.Add(1)
		return pass("s2"), nil
	})})
	_, err := d.Run(ctx, acceptance.DriverInput{Job: r.job, Bindings: r.rd.Bindings()}, r.rd)
	if !errors.Is(err, acceptance.ErrDriverUnavailable) {
		t.Errorf("Run = %v, want ErrDriverUnavailable", err)
	}
	if n := bCalls.Load(); n != 0 {
		t.Errorf("layer B ran %d times after cancellation", n)
	}
	if r.envs.env.torn != 1 {
		t.Errorf("%d teardowns, want 1", r.envs.env.torn)
	}
}

func TestDriver_CancelledBeforeProvisionProvisionsNothing(t *testing.T) { // SEC-6, AGT-2
	t.Parallel()
	r := newRig(t)
	ctx, cancel := context.WithCancel(t.Context())
	cancel()
	d := r.driver(map[string]executor{
		layerA: executor(func(context.Context, driver.ExecInput) ([]acceptance.ScenarioReport, error) {
			return pass("s1", "s3"), nil
		}),
		layerB: executor(func(context.Context, driver.ExecInput) ([]acceptance.ScenarioReport, error) { return pass("s2"), nil }),
	})
	_, err := d.Run(ctx, acceptance.DriverInput{Job: r.job, Bindings: r.rd.Bindings()}, r.rd)
	if !errors.Is(err, acceptance.ErrDriverUnavailable) {
		t.Errorf("Run = %v, want ErrDriverUnavailable", err)
	}
	if len(r.envs.specs) != 0 {
		t.Errorf("%d provisions after cancellation", len(r.envs.specs))
	}
}

type envFunc struct{ env driver.Environment }

func (e *envFunc) Provision(context.Context, driver.Spec) (driver.Environment, error) {
	return e.env, nil
}
