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
	layerC   = "layer-" + canary + "-c"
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
	// hook runs first in Provision: a test cancels the context or moves the clock there.
	hook func()
}

func (e *environments) Provision(_ context.Context, s driver.Spec) (driver.Environment, error) {
	if e.hook != nil {
		e.hook()
	}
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
	// cfgText is the pinned canonical switch configuration the driver is handed; a test may replace it.
	cfgText string
	rd      *holdout.Reader
	ho      *acceptancetest.Holdouts
	// now is the fake clock, in unix nanoseconds. deadline is how far ahead of it in.Deadline is; the default leaves
	// every run chargeable.
	now      atomic.Int64
	deadline time.Duration
	// minBudget is Deps.MinTestBudget; zero is the default.
	minBudget time.Duration
}

var epoch = time.Date(2026, 11, 30, 12, 0, 0, 0, time.UTC)

func (r *rig) clock() time.Time { return time.Unix(0, r.now.Load()).UTC() }

func (r *rig) setClock(t time.Time) { r.now.Store(t.UnixNano()) }

func (r *rig) input() acceptance.DriverInput {
	return acceptance.DriverInput{Job: r.job, SwitchConfig: r.cfgText, Bindings: r.rd.Bindings(), Deadline: r.clock().Add(r.deadline)}
}

func newRig(t *testing.T) *rig {
	t.Helper()
	return newRigWith(t, []holdout.Binding{
		{ScenarioID: "s1", Layer: layerA, Entry: "entry-" + canary + "-1", Private: []string{"priv-" + canary + "-1"}},
		{ScenarioID: "s2", Layer: layerB, Entry: "entry-" + canary + "-2", Private: []string{"priv-" + canary + "-2"}},
		{ScenarioID: "s3", Layer: layerA, Entry: "entry-" + canary + "-3"},
	})
}

// newRigWith is newRig with the given bindings.
func newRigWith(t *testing.T, bindings []holdout.Binding) *rig {
	t.Helper()
	tr := newTrees(t, flagsDoc)
	cfg, err := candidates.SwitchConfigAt(t.Context(), tr, "r1", sha1, switchKey)
	if err != nil {
		t.Fatal(err)
	}
	text, err := cfg.Canonical()
	if err != nil {
		t.Fatal(err)
	}
	digest := acceptance.SwitchConfigDigest(text)
	ho := acceptancetest.New(t, "r1", 7, holdout.Bundle{
		Scenarios: bindings,
		Files:     []holdout.File{{Path: "tests/" + canary + "_test.go", Mode: 0o644, Kind: holdout.KindTest, Bytes: []byte("package t // " + canary)}},
	})
	job := ho.Grant(acceptancetest.Pins{RunID: "run-1", SwitchKey: switchKey, CandidateSHA: sha1, ArtifactDigest: artifact, SwitchConfigDigest: digest, SwitchConfig: text}, 1)
	rd, err := ho.Store.Open(t.Context(), holdout.Credential("runner:"+job.Assignment), job.RunID, 1)
	if err != nil {
		t.Fatal(err)
	}
	tr.calls = 0
	r := &rig{t: t, trees: tr, envs: &environments{env: &fakeEnv{}}, logs: &bytes.Buffer{}, job: job, cfgText: rd.Pins().SwitchConfig, rd: rd, ho: ho, deadline: time.Hour}
	r.setClock(epoch)
	return r
}

func (r *rig) driver(exs map[string]executor) *driver.Layered {
	r.t.Helper()
	m := map[string]driver.Executor{}
	for k, v := range exs {
		m[k] = v
	}
	d, err := driver.New(driver.Deps{Trees: r.trees, Environments: r.envs, Executors: m, Logger: slog.New(slog.NewJSONHandler(r.logs, nil)), Clock: r.clock, MinTestBudget: r.minBudget})
	if err != nil {
		r.t.Fatal(err)
	}
	return d
}

// run runs the driver and then its cleanup, as the runner would after the record.
func (r *rig) run(d *driver.Layered) (acceptance.Report, error) {
	r.t.Helper()
	return r.runCtx(r.t.Context(), d)
}

// runCtx is run with a given context.
func (r *rig) runCtx(ctx context.Context, d *driver.Layered) (acceptance.Report, error) {
	r.t.Helper()
	rep, cleanup, err := r.runRawCtx(ctx, d)
	if cleanup != nil {
		cleanup(context.WithoutCancel(ctx))
	}
	return rep, err
}

// runRaw runs the driver and returns its cleanup uncalled.
func (r *rig) runRaw(d *driver.Layered) (acceptance.Report, acceptance.Cleanup, error) {
	r.t.Helper()
	return r.runRawCtx(r.t.Context(), d)
}

func (r *rig) runRawCtx(ctx context.Context, d *driver.Layered) (acceptance.Report, acceptance.Cleanup, error) {
	r.t.Helper()
	return d.Run(ctx, r.input(), r.rd)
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
	if len(spec.Switch.Overrides) != 1 || spec.Switch.Overrides[0] != (acceptance.Override{Key: switchKey, Variant: "on"}) {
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

// pinnedConfig is a canonical configuration with the given fields and its digest.
func pinnedConfig(t *testing.T, sha, flagSet, key string) (text, digest string) {
	t.Helper()
	c := acceptance.SwitchConfig{
		V: acceptance.SwitchConfigVersion, SHA: sha, FlagSet: flagSet, Feature: key,
		Overrides: []acceptance.Override{{Key: key, Variant: "on"}},
	}
	text, err := c.Canonical()
	if err != nil {
		t.Fatal(err)
	}
	return text, acceptance.SwitchConfigDigest(text)
}

func TestLayered_PinnedConfigMismatchRefused(t *testing.T) { // WI-24cj, PIP-3, SEC-10
	t.Parallel()
	cases := map[string]func(t *testing.T, r *rig){
		"text does not match the digest": func(t *testing.T, r *rig) {
			t.Helper()
			r.job.SwitchConfigDigest = "sha256:" + strings.Repeat("9", 64)
		},
		"a config SHA other than the job's": func(t *testing.T, r *rig) {
			t.Helper()
			flagSet := mustConfig(t, r.cfgText).FlagSet
			r.cfgText, r.job.SwitchConfigDigest = pinnedConfig(t, strings.Repeat("b", 40), flagSet, switchKey)
		},
		"a feature other than the job key": func(t *testing.T, r *rig) {
			t.Helper()
			flagSet := mustConfig(t, r.cfgText).FlagSet
			r.cfgText, r.job.SwitchConfigDigest = pinnedConfig(t, sha1, flagSet, "other-feature")
		},
		"a valid other switch key swapped into both the job and the config": func(t *testing.T, r *rig) {
			t.Helper()
			flagSet := mustConfig(t, r.cfgText).FlagSet
			r.job.SwitchKey = "switchkey-swap-valid-switch-untested"
			r.cfgText, r.job.SwitchConfigDigest = pinnedConfig(t, sha1, flagSet, r.job.SwitchKey)
		},
		"non-canonical text": func(t *testing.T, r *rig) {
			t.Helper()
			r.cfgText += "\n"
			r.job.SwitchConfigDigest = acceptance.SwitchConfigDigest(r.cfgText)
		},
		"a tree whose recomputed text differs": func(t *testing.T, r *rig) {
			t.Helper()
			r.cfgText, r.job.SwitchConfigDigest = pinnedConfig(t, sha1, "sha256:"+strings.Repeat("7", 64), switchKey)
		},
		// The digest is recomputed for the edited text, so only the byte comparison against the tree-derived
		// configuration can refuse it (PIP-3, SEC-10, SEC-11).
		"off variant": func(t *testing.T, r *rig) {
			t.Helper()
			cfg := mustConfig(t, r.cfgText)
			cfg.Overrides[0].Variant = "off"
			text, err := cfg.Canonical()
			if err != nil {
				t.Fatal(err)
			}
			r.cfgText, r.job.SwitchConfigDigest = text, acceptance.SwitchConfigDigest(text)
		},
		"empty text": func(t *testing.T, r *rig) {
			t.Helper()
			r.cfgText = ""
		},
	}
	for name, mut := range cases {
		t.Run(name, func(t *testing.T) {
			t.Parallel()
			r := newRig(t)
			mut(t, r)
			_, err := r.run(r.driver(allPass()))
			if !errors.Is(err, acceptance.ErrJobMismatch) {
				t.Fatalf("error = %v, want ErrJobMismatch", err)
			}
			if len(r.envs.specs) != 0 {
				t.Error("an environment was provisioned for a mismatched pinned configuration")
			}
		})
	}
}

func mustConfig(t *testing.T, text string) acceptance.SwitchConfig {
	t.Helper()
	c, err := acceptance.ParseSwitchConfig(text)
	if err != nil {
		t.Fatal(err)
	}
	return c
}

func TestLayered_SpecServesPinnedConfig(t *testing.T) { // PIP-3
	t.Parallel()
	r := newRig(t)
	if _, err := r.run(r.driver(allPass())); err != nil {
		t.Fatal(err)
	}
	if len(r.envs.specs) != 1 {
		t.Fatalf("%d provisions, want 1", len(r.envs.specs))
	}
	got, err := r.envs.specs[0].Switch.Canonical()
	if err != nil {
		t.Fatal(err)
	}
	if got != r.cfgText {
		t.Errorf("the spec's configuration is %s, want the pinned %s", got, r.cfgText)
	}
	if diff := cmp.Diff(mustConfig(t, r.cfgText), r.envs.specs[0].Switch); diff != "" {
		t.Errorf("spec switch (-pinned +got):\n%s", diff)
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
	_, err := r.runCtx(ctx, r.driver(exs))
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
	good := driver.Deps{Trees: r.trees, Environments: r.envs, Executors: map[string]driver.Executor{"x": executor(nil)}, Logger: slog.New(slog.DiscardHandler), Clock: r.clock}
	if _, err := driver.New(good); err != nil {
		t.Fatal(err)
	}
	for name, mut := range map[string]func(*driver.Deps){
		"trees": func(d *driver.Deps) { d.Trees = nil }, "environments": func(d *driver.Deps) { d.Environments = nil },
		"executors": func(d *driver.Deps) { d.Executors = nil }, "logger": func(d *driver.Deps) { d.Logger = nil },
		"clock": func(d *driver.Deps) { d.Clock = nil }, "a negative test budget": func(d *driver.Deps) { d.MinTestBudget = -time.Second },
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
		Logger: slog.New(slog.NewJSONHandler(r.logs, nil)), TeardownTimeout: 5 * time.Millisecond, Clock: r.clock,
	})
	if err != nil {
		t.Fatal(err)
	}
	done := make(chan error, 1)
	go func() {
		_, rerr := r.runCtx(ctx, d)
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
	_, err := r.runCtx(ctx, d)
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
	_, err := r.runCtx(ctx, d)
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

// torn reads the environment's teardown count.
func (r *rig) torn() int {
	r.envs.env.mu.Lock()
	defer r.envs.env.mu.Unlock()
	return r.envs.env.torn
}

func TestDriver_TeardownWaitsForCleanup(t *testing.T) { // PIP-15, P6
	t.Parallel()
	r := newRig(t)
	r.envs.env.tearDown = fmt.Errorf("the platform said %s", canary)
	rep, cleanup, err := r.runRaw(r.driver(allPass()))
	if err != nil || len(rep.Scenarios) != 3 {
		t.Fatalf("report = %+v, error = %v; want a full report and a nil error", rep, err)
	}
	if cleanup == nil {
		t.Fatal("no cleanup")
	}
	if n := r.torn(); n != 0 {
		t.Fatalf("%d teardowns before the cleanup, want 0", n)
	}
	cleanup(t.Context())
	if n := r.torn(); n != 1 {
		t.Errorf("%d teardowns after the cleanup, want 1", n)
	}
	if !strings.Contains(r.logs.String(), "acceptance_environment_teardown_failed") {
		t.Errorf("no teardown failure logged:\n%s", r.logs.String())
	}
	mustNotContain(t, r.logs.String())
}

func TestDriver_ErrorPathsHandTeardownToCleanup(t *testing.T) { // P6, SEC-6
	t.Parallel()
	for _, tc := range []struct {
		name string
		want error
		mut  func(r *rig, exs map[string]executor, cancel context.CancelCauseFunc)
	}{
		{"executor error", acceptance.ErrDriverUnavailable, func(_ *rig, exs map[string]executor, _ context.CancelCauseFunc) {
			exs[layerA] = func(context.Context, driver.ExecInput) ([]acceptance.ScenarioReport, error) {
				return nil, fmt.Errorf("the executor said %s", canary)
			}
		}},
		{"report outside its layer", acceptance.ErrBadReport, func(_ *rig, exs map[string]executor, _ context.CancelCauseFunc) {
			exs[layerA] = func(context.Context, driver.ExecInput) ([]acceptance.ScenarioReport, error) {
				return pass("s1", "s2"), nil
			}
		}},
		{"fence mid-executor", acceptance.ErrDriverUnavailable, func(_ *rig, exs map[string]executor, cancel context.CancelCauseFunc) {
			exs[layerA] = func(context.Context, driver.ExecInput) ([]acceptance.ScenarioReport, error) {
				cancel(context.Canceled)
				return pass("s1", "s3"), nil
			}
		}},
		{"context ended during provision", acceptance.ErrDriverUnavailable, func(r *rig, _ map[string]executor, cancel context.CancelCauseFunc) {
			r.envs.hook = func() { cancel(context.Canceled) }
		}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			r := newRig(t)
			ctx, cancel := context.WithCancelCause(t.Context())
			defer cancel(nil)
			exs := allPass()
			tc.mut(r, exs, cancel)
			_, cleanup, err := r.runRawCtx(ctx, r.driver(exs))
			if !errors.Is(err, tc.want) {
				t.Fatalf("error = %v, want %v", err, tc.want)
			}
			mustNotContain(t, err.Error(), r.logs.String())
			if cleanup == nil {
				t.Fatal("no cleanup")
			}
			if n := r.torn(); n != 0 {
				t.Fatalf("%d teardowns at return, want 0", n)
			}
			cleanup(context.WithoutCancel(ctx))
			if n := r.torn(); n != 1 {
				t.Errorf("%d teardowns after the cleanup, want 1", n)
			}
		})
	}
}

type attrPhase struct {
	name string
	// arrange installs the phase's fakes. cancel ends the context with the row's cause.
	arrange func(r *rig, exs map[string]executor, cancel func())
	// before is true when the context ends before the driver runs.
	before bool
	// aWant is the report a deadline row gets.
	aWant []acceptance.ScenarioReport
	// bCalls is how many times layer B ran.
	aCalls int32
}

func attrPhases() []attrPhase {
	return []attrPhase{
		{name: "before provision", before: true},
		{name: "during provision", arrange: func(r *rig, _ map[string]executor, cancel func()) { r.envs.hook = cancel }},
		{
			name: "between layers", aCalls: 1, aWant: []acceptance.ScenarioReport{{ScenarioID: "s1", Passed: true}, {ScenarioID: "s3", Passed: true}},
			arrange: func(_ *rig, exs map[string]executor, cancel func()) {
				exs[layerA] = func(context.Context, driver.ExecInput) ([]acceptance.ScenarioReport, error) {
					cancel()
					return pass("s1", "s3"), nil
				}
			},
		},
		{
			name: "mid-executor returning the context error", aCalls: 1,
			aWant: []acceptance.ScenarioReport{{ScenarioID: "s1", Symptom: holdout.SymptomTimeout}, {ScenarioID: "s3", Symptom: holdout.SymptomTimeout}},
			arrange: func(_ *rig, exs map[string]executor, cancel func()) {
				exs[layerA] = func(ctx context.Context, _ driver.ExecInput) ([]acceptance.ScenarioReport, error) {
					cancel()
					return nil, ctx.Err()
				}
			},
		},
		{
			name: "mid-executor returning a partial report", aCalls: 1,
			aWant: []acceptance.ScenarioReport{{ScenarioID: "s1", Passed: true}, {ScenarioID: "s3", Symptom: holdout.SymptomTimeout}},
			arrange: func(_ *rig, exs map[string]executor, cancel func()) {
				exs[layerA] = func(context.Context, driver.ExecInput) ([]acceptance.ScenarioReport, error) {
					cancel()
					return pass("s1"), nil
				}
			},
		},
	}
}

func TestDriver_AttributionTable(t *testing.T) { // PIP-15, P6, SEC-6
	t.Parallel()
	causes := []struct {
		name string
		err  error
	}{
		{"report deadline", acceptance.ErrReportDeadline},
		{"a foreign deadline", context.DeadlineExceeded},
		{"a fence", context.Canceled},
	}
	for _, ph := range attrPhases() {
		for _, cs := range causes {
			t.Run(ph.name+"/"+cs.name, func(t *testing.T) {
				t.Parallel()
				checkAttribution(t, ph, cs.err)
			})
		}
	}
}

// checkAttribution runs one phase with the context ended by cause and checks the driver's attribution.
func checkAttribution(t *testing.T, ph attrPhase, cause error) {
	t.Helper()
	r := newRig(t)
	ctx, cancelCause := context.WithCancelCause(t.Context())
	defer cancelCause(nil)
	cancel := func() { cancelCause(cause) }
	var aCalls, bCalls atomic.Int32
	exs := allPass()
	if ph.arrange != nil {
		ph.arrange(r, exs, cancel)
	}
	wrap := func(n *atomic.Int32, ex executor) executor {
		return func(ctx context.Context, in driver.ExecInput) ([]acceptance.ScenarioReport, error) {
			n.Add(1)
			return ex(ctx, in)
		}
	}
	exs[layerA], exs[layerB] = wrap(&aCalls, exs[layerA]), wrap(&bCalls, exs[layerB])
	if ph.before {
		cancel()
	}
	rep, cleanup, err := r.runRawCtx(ctx, r.driver(exs))
	if n := bCalls.Load(); n != 0 {
		t.Errorf("layer B ran %d times", n)
	}
	if n := aCalls.Load(); n != ph.aCalls {
		t.Errorf("layer A ran %d times, want %d", n, ph.aCalls)
	}
	mustNotContain(t, r.logs.String())
	if cleanup != nil {
		cleanup(context.WithoutCancel(ctx))
	}
	charged := errors.Is(cause, acceptance.ErrReportDeadline) && !ph.before && ph.aWant != nil
	if !charged {
		if !errors.Is(err, acceptance.ErrDriverUnavailable) || len(rep.Scenarios) != 0 {
			t.Errorf("report = %+v, error = %v; want ErrDriverUnavailable and no report", rep, err)
		}
		if strings.Contains(r.logs.String(), "acceptance_driver_deadline_overrun") {
			t.Errorf("the overrun was logged for a row that is not the candidate's:\n%s", r.logs.String())
		}
		return
	}
	if err != nil {
		t.Fatalf("error = %v, want nil", err)
	}
	if diff := cmp.Diff(ph.aWant, rep.Scenarios); diff != "" {
		t.Errorf("report (-want +got):\n%s", diff)
	}
	if !strings.Contains(r.logs.String(), "acceptance_driver_deadline_overrun") {
		t.Errorf("no overrun logged:\n%s", r.logs.String())
	}
}

func TestDriver_DeadlineSoonAfterProvisionIsUnavailable(t *testing.T) { // P6
	t.Parallel()
	for _, tc := range []struct {
		name       string
		left       time.Duration // test time left when Provision returns
		chargeable bool
	}{
		{"below the budget floor", time.Second, false},
		{"exactly the budget floor", driver.DefaultMinTestBudget, true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			r := newRig(t)
			ctx, cancel := context.WithCancelCause(t.Context())
			defer cancel(nil)
			r.envs.hook = func() { r.setClock(epoch.Add(r.deadline - tc.left)) }
			exs := allPass()
			exs[layerA] = func(ctx context.Context, _ driver.ExecInput) ([]acceptance.ScenarioReport, error) {
				cancel(acceptance.ErrReportDeadline)
				return nil, ctx.Err()
			}
			rep, cleanup, err := r.runRawCtx(ctx, r.driver(exs))
			if cleanup == nil {
				t.Error("no cleanup")
			}
			mustNotContain(t, r.logs.String())
			if tc.chargeable {
				if err != nil || len(rep.Scenarios) != 2 {
					t.Errorf("report = %+v, error = %v; want timeouts for the interrupted layer", rep, err)
				}
				return
			}
			if !errors.Is(err, acceptance.ErrDriverUnavailable) || len(rep.Scenarios) != 0 {
				t.Errorf("report = %+v, error = %v; want ErrDriverUnavailable and no report", rep, err)
			}
			if !strings.Contains(r.logs.String(), "acceptance_driver_deadline_too_soon") {
				t.Errorf("no too-soon log:\n%s", r.logs.String())
			}
		})
	}
}

func TestDriver_OverrunSymptoms(t *testing.T) { // PIP-15
	t.Parallel()
	r := newRigWith(t, []holdout.Binding{
		{ScenarioID: "s1", Layer: layerA, Entry: "entry-" + canary + "-1"},
		{ScenarioID: "s2", Layer: layerB, Entry: "entry-" + canary + "-2"},
		{ScenarioID: "s3", Layer: layerB, Entry: "entry-" + canary + "-3"},
		{ScenarioID: "s4", Layer: layerC, Entry: "entry-" + canary + "-4"},
	})
	ctx, cancel := context.WithCancelCause(t.Context())
	defer cancel(nil)
	var cCalls atomic.Int32
	d := r.driver(map[string]executor{
		layerA: func(context.Context, driver.ExecInput) ([]acceptance.ScenarioReport, error) {
			return []acceptance.ScenarioReport{{ScenarioID: "s1", Symptom: holdout.SymptomMismatch}}, nil
		},
		layerB: func(context.Context, driver.ExecInput) ([]acceptance.ScenarioReport, error) {
			cancel(acceptance.ErrReportDeadline)
			return pass("s2"), nil
		},
		layerC: func(context.Context, driver.ExecInput) ([]acceptance.ScenarioReport, error) {
			cCalls.Add(1)
			return pass("s4"), nil
		},
	})
	rep, err := r.runCtx(ctx, d)
	if err != nil {
		t.Fatal(err)
	}
	want := []acceptance.ScenarioReport{
		{ScenarioID: "s1", Symptom: holdout.SymptomMismatch},
		{ScenarioID: "s2", Passed: true},
		{ScenarioID: "s3", Symptom: holdout.SymptomTimeout},
	}
	if diff := cmp.Diff(want, rep.Scenarios); diff != "" {
		t.Errorf("report (-want +got):\n%s", diff)
	}
	if n := cCalls.Load(); n != 0 {
		t.Errorf("layer C ran %d times", n)
	}
	mustNotContain(t, r.logs.String())
}

func TestDriver_BadReportAfterDeadlineIsBadReport(t *testing.T) { // PIP-15
	t.Parallel()
	r := newRig(t)
	ctx, cancel := context.WithCancelCause(t.Context())
	defer cancel(nil)
	exs := allPass()
	exs[layerA] = func(context.Context, driver.ExecInput) ([]acceptance.ScenarioReport, error) {
		cancel(acceptance.ErrReportDeadline)
		return pass("s1", "s2"), nil // s2 is bound to the other layer
	}
	if _, err := r.runCtx(ctx, r.driver(exs)); !errors.Is(err, acceptance.ErrBadReport) {
		t.Fatalf("error = %v, want ErrBadReport", err)
	}
}

func TestDriver_CandidateDownAfterContextEndedIsUnavailable(t *testing.T) { // PIP-15, P6
	t.Parallel()
	for _, cs := range []struct {
		name string
		err  error
	}{
		{"report deadline", acceptance.ErrReportDeadline},
		{"a fence", context.Canceled},
		{"a foreign deadline", context.DeadlineExceeded},
	} {
		t.Run(cs.name, func(t *testing.T) {
			t.Parallel()
			r := newRig(t)
			ctx, cancel := context.WithCancelCause(t.Context())
			defer cancel(nil)
			r.envs.hook = func() { cancel(cs.err) }
			r.envs.err = fmt.Errorf("%s: %w", canary, driver.ErrCandidateDown)
			rep, cleanup, err := r.runRawCtx(ctx, r.driver(allPass()))
			if cleanup != nil {
				t.Error("a cleanup for an environment that does not exist")
			}
			if !errors.Is(err, acceptance.ErrDriverUnavailable) || len(rep.Scenarios) != 0 {
				t.Errorf("report = %+v, error = %v; want ErrDriverUnavailable and no report", rep, err)
			}
			mustNotContain(t, r.logs.String())
			if err != nil {
				mustNotContain(t, err.Error())
			}
		})
	}
}

func TestDriver_LastLayerEndedByForeignCauseIsUnavailable(t *testing.T) { // PIP-15, P6
	t.Parallel()
	for _, tc := range []struct {
		name  string
		cause error
		// down makes the executor return ErrCandidateDown; otherwise it returns a complete report.
		down bool
	}{
		{"a fence with a complete report", context.Canceled, false},
		{"a foreign deadline with a complete report", context.DeadlineExceeded, false},
		{"a fence with the candidate down", context.Canceled, true},
		{"a foreign deadline with the candidate down", context.DeadlineExceeded, true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			r := newRig(t)
			ctx, cancel := context.WithCancelCause(t.Context())
			defer cancel(nil)
			exs := allPass()
			exs[layerB] = func(context.Context, driver.ExecInput) ([]acceptance.ScenarioReport, error) {
				cancel(tc.cause)
				if tc.down {
					return nil, driver.ErrCandidateDown
				}
				return pass("s2"), nil
			}
			rep, err := r.runCtx(ctx, r.driver(exs))
			if !errors.Is(err, acceptance.ErrDriverUnavailable) || len(rep.Scenarios) != 0 {
				t.Errorf("report = %+v, error = %v; want ErrDriverUnavailable and no report", rep, err)
			}
		})
	}
}

func TestDriver_ReportDeadlineDuringLastLayerChargesItsUnreported(t *testing.T) { // PIP-15, P6
	t.Parallel()
	r := newRig(t)
	ctx, cancel := context.WithCancelCause(t.Context())
	defer cancel(nil)
	exs := allPass()
	exs[layerB] = func(ctx context.Context, _ driver.ExecInput) ([]acceptance.ScenarioReport, error) {
		cancel(acceptance.ErrReportDeadline)
		return nil, ctx.Err()
	}
	rep, err := r.runCtx(ctx, r.driver(exs))
	if err != nil {
		t.Fatal(err)
	}
	want := []acceptance.ScenarioReport{
		{ScenarioID: "s1", Passed: true}, {ScenarioID: "s3", Passed: true}, {ScenarioID: "s2", Symptom: holdout.SymptomTimeout},
	}
	if diff := cmp.Diff(want, rep.Scenarios); diff != "" {
		t.Errorf("report (-want +got):\n%s", diff)
	}
}

func TestDriver_CompleteReportSurvivesTheDeadline(t *testing.T) { // PIP-15, P6
	t.Parallel()
	for _, chargeable := range []bool{false, true} {
		name := "not chargeable"
		if chargeable {
			name = "chargeable"
		}
		t.Run(name, func(t *testing.T) {
			t.Parallel()
			r := newRig(t)
			ctx, cancel := context.WithCancelCause(t.Context())
			defer cancel(nil)
			if !chargeable {
				r.envs.hook = func() { r.setClock(epoch.Add(r.deadline - time.Second)) }
			}
			exs := allPass()
			exs[layerB] = func(context.Context, driver.ExecInput) ([]acceptance.ScenarioReport, error) {
				cancel(acceptance.ErrReportDeadline)
				return pass("s2"), nil
			}
			rep, err := r.runCtx(ctx, r.driver(exs))
			if err != nil {
				t.Fatalf("error = %v, want nil", err)
			}
			if len(rep.Scenarios) != 3 {
				t.Errorf("report = %+v, want every scenario", rep)
			}
			for _, sr := range rep.Scenarios {
				if !sr.Passed {
					t.Errorf("scenario %s = %+v, want the reported pass", sr.ScenarioID, sr)
				}
			}
			for _, line := range []string{"acceptance_driver_deadline_overrun", "acceptance_driver_deadline_too_soon"} {
				if strings.Contains(r.logs.String(), line) {
					t.Errorf("the log has %s for a complete report:\n%s", line, r.logs.String())
				}
			}
		})
	}
}

func TestDriver_PartialReportWithErrorAfterDeadlineIsKept(t *testing.T) { // PIP-15, P6
	t.Parallel()
	for _, tc := range []struct {
		name    string
		partial []acceptance.ScenarioReport
		want    []acceptance.ScenarioReport
		wantErr error
	}{
		{
			name:    "a partial report in the layer",
			partial: []acceptance.ScenarioReport{{ScenarioID: "s2", Symptom: holdout.SymptomMismatch}},
			want: []acceptance.ScenarioReport{
				{ScenarioID: "s1", Passed: true},
				{ScenarioID: "s2", Symptom: holdout.SymptomMismatch},
				{ScenarioID: "s3", Symptom: holdout.SymptomTimeout},
			},
		},
		{
			name:    "a partial report outside the layer",
			partial: pass("s4"),
			wantErr: acceptance.ErrBadReport,
		},
	} {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			r := newRigWith(t, []holdout.Binding{
				{ScenarioID: "s1", Layer: layerA, Entry: "entry-" + canary + "-1"},
				{ScenarioID: "s2", Layer: layerB, Entry: "entry-" + canary + "-2"},
				{ScenarioID: "s3", Layer: layerB, Entry: "entry-" + canary + "-3"},
				{ScenarioID: "s4", Layer: layerC, Entry: "entry-" + canary + "-4"},
			})
			ctx, cancel := context.WithCancelCause(t.Context())
			defer cancel(nil)
			var cCalls atomic.Int32
			d := r.driver(map[string]executor{
				layerA: func(context.Context, driver.ExecInput) ([]acceptance.ScenarioReport, error) { return pass("s1"), nil },
				layerB: func(ctx context.Context, _ driver.ExecInput) ([]acceptance.ScenarioReport, error) {
					cancel(acceptance.ErrReportDeadline)
					return tc.partial, ctx.Err()
				},
				layerC: func(context.Context, driver.ExecInput) ([]acceptance.ScenarioReport, error) {
					cCalls.Add(1)
					return pass("s4"), nil
				},
			})
			rep, err := r.runCtx(ctx, d)
			if tc.wantErr != nil {
				if !errors.Is(err, tc.wantErr) {
					t.Fatalf("error = %v, want %v", err, tc.wantErr)
				}
				return
			}
			if err != nil {
				t.Fatal(err)
			}
			if diff := cmp.Diff(tc.want, rep.Scenarios); diff != "" {
				t.Errorf("report (-want +got):\n%s", diff)
			}
			if n := cCalls.Load(); n != 0 {
				t.Errorf("layer C ran %d times", n)
			}
		})
	}
}

// deadlineInLastLayer runs the three-scenario rig with layer B cancelling the driver context with the report
// deadline and then returning what it is given.
func deadlineInLastLayer(t *testing.T, chargeable bool, reports []acceptance.ScenarioReport, rerr error, ctxErr bool) (*rig, acceptance.Report, error) {
	t.Helper()
	r := newRig(t)
	ctx, cancel := context.WithCancelCause(t.Context())
	defer cancel(nil)
	if !chargeable {
		r.envs.hook = func() { r.setClock(epoch.Add(r.deadline - time.Second)) }
	}
	exs := allPass()
	exs[layerB] = func(ctx context.Context, _ driver.ExecInput) ([]acceptance.ScenarioReport, error) {
		cancel(acceptance.ErrReportDeadline)
		if ctxErr {
			return reports, ctx.Err()
		}
		return reports, rerr
	}
	rep, err := r.runCtx(ctx, r.driver(exs))
	return r, rep, err
}

func TestDriver_TooSoonDeadlineNeverChargesACompletedReport(t *testing.T) { // PIP-15, P6
	t.Parallel()
	for _, tc := range []struct {
		name    string
		reports []acceptance.ScenarioReport
		rerr    error
		ctxErr  bool
	}{
		{name: "candidate down after the deadline", rerr: driver.ErrCandidateDown},
		{name: "a timeout with the context error", reports: []acceptance.ScenarioReport{{ScenarioID: "s2", Symptom: holdout.SymptomTimeout}}, ctxErr: true},
		{name: "a timeout with no error", reports: []acceptance.ScenarioReport{{ScenarioID: "s2", Symptom: holdout.SymptomTimeout}}},
		{name: "candidate-unavailable with no error", reports: []acceptance.ScenarioReport{{ScenarioID: "s2", Symptom: holdout.SymptomUnavailable}}},
		{name: "an unexpected error with no error", reports: []acceptance.ScenarioReport{{ScenarioID: "s2", Symptom: holdout.SymptomError}}},
		{name: "candidate down after the deadline with reports", reports: []acceptance.ScenarioReport{{ScenarioID: "s2", Symptom: holdout.SymptomMismatch}}, rerr: driver.ErrCandidateDown},
	} {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			r, rep, err := deadlineInLastLayer(t, false, tc.reports, tc.rerr, tc.ctxErr)
			if !errors.Is(err, acceptance.ErrDriverUnavailable) || len(rep.Scenarios) != 0 {
				t.Errorf("report = %+v, error = %v; want ErrDriverUnavailable and no report", rep, err)
			}
			if !strings.Contains(r.logs.String(), "acceptance_driver_deadline_too_soon") {
				t.Errorf("no too-soon log:\n%s", r.logs.String())
			}
		})
	}
}

func TestDriver_TooSoonDeadlineKeepsAGenuineLastReport(t *testing.T) { // PIP-15, P6
	t.Parallel()
	r, rep, err := deadlineInLastLayer(t, false, []acceptance.ScenarioReport{{ScenarioID: "s2", Symptom: holdout.SymptomMismatch}}, nil, false)
	if err != nil {
		t.Fatalf("error = %v, want nil", err)
	}
	want := []acceptance.ScenarioReport{
		{ScenarioID: "s1", Passed: true}, {ScenarioID: "s3", Passed: true}, {ScenarioID: "s2", Symptom: holdout.SymptomMismatch},
	}
	if diff := cmp.Diff(want, rep.Scenarios); diff != "" {
		t.Errorf("report (-want +got):\n%s", diff)
	}
	if strings.Contains(r.logs.String(), "acceptance_driver_deadline_too_soon") {
		t.Errorf("too-soon logged for a genuine report:\n%s", r.logs.String())
	}
}

func TestDriver_CandidateDownAfterDeadlineIsAnInterruptedLayer(t *testing.T) { // PIP-15, P6
	t.Parallel()
	t.Run("last layer", func(t *testing.T) {
		t.Parallel()
		r, rep, err := deadlineInLastLayer(t, true, nil, driver.ErrCandidateDown, false)
		if err != nil {
			t.Fatalf("error = %v, want nil", err)
		}
		want := []acceptance.ScenarioReport{
			{ScenarioID: "s1", Passed: true}, {ScenarioID: "s3", Passed: true}, {ScenarioID: "s2", Symptom: holdout.SymptomTimeout},
		}
		if diff := cmp.Diff(want, rep.Scenarios); diff != "" {
			t.Errorf("report (-want +got):\n%s", diff)
		}
		if !strings.Contains(r.logs.String(), "acceptance_driver_deadline_overrun") {
			t.Errorf("no overrun logged:\n%s", r.logs.String())
		}
	})
	t.Run("first of three layers", func(t *testing.T) {
		t.Parallel()
		r := newRigWith(t, []holdout.Binding{
			{ScenarioID: "s1", Layer: layerA, Entry: "entry-" + canary + "-1"},
			{ScenarioID: "s2", Layer: layerA, Entry: "entry-" + canary + "-2"},
			{ScenarioID: "s4", Layer: layerC, Entry: "entry-" + canary + "-4"},
		})
		ctx, cancel := context.WithCancelCause(t.Context())
		defer cancel(nil)
		var cCalls atomic.Int32
		d := r.driver(map[string]executor{
			layerA: func(context.Context, driver.ExecInput) ([]acceptance.ScenarioReport, error) {
				cancel(acceptance.ErrReportDeadline)
				return nil, driver.ErrCandidateDown
			},
			layerC: func(context.Context, driver.ExecInput) ([]acceptance.ScenarioReport, error) {
				cCalls.Add(1)
				return pass("s4"), nil
			},
		})
		rep, err := r.runCtx(ctx, d)
		if err != nil {
			t.Fatal(err)
		}
		want := []acceptance.ScenarioReport{
			{ScenarioID: "s1", Symptom: holdout.SymptomTimeout}, {ScenarioID: "s2", Symptom: holdout.SymptomTimeout},
		}
		if diff := cmp.Diff(want, rep.Scenarios); diff != "" {
			t.Errorf("report (-want +got):\n%s", diff)
		}
		if n := cCalls.Load(); n != 0 {
			t.Errorf("layer C ran %d times", n)
		}
	})
}

func TestDriver_CandidateDownAfterDeadlineKeepsItsReports(t *testing.T) { // PIP-15, P6
	t.Parallel()
	t.Run("a report inside the layer", func(t *testing.T) {
		t.Parallel()
		_, rep, err := deadlineInLastLayer(t, true, []acceptance.ScenarioReport{{ScenarioID: "s2", Symptom: holdout.SymptomMismatch}}, driver.ErrCandidateDown, false)
		if err != nil {
			t.Fatalf("error = %v, want nil", err)
		}
		want := []acceptance.ScenarioReport{
			{ScenarioID: "s1", Passed: true}, {ScenarioID: "s3", Passed: true}, {ScenarioID: "s2", Symptom: holdout.SymptomMismatch},
		}
		if diff := cmp.Diff(want, rep.Scenarios); diff != "" {
			t.Errorf("report (-want +got):\n%s", diff)
		}
	})
	t.Run("a report outside the layer", func(t *testing.T) {
		t.Parallel()
		_, _, err := deadlineInLastLayer(t, true, []acceptance.ScenarioReport{{ScenarioID: "s1", Symptom: holdout.SymptomMismatch}}, driver.ErrCandidateDown, false)
		if !errors.Is(err, acceptance.ErrBadReport) {
			t.Errorf("error = %v, want ErrBadReport", err)
		}
	})
}

// deadlineOnSecondRead is a context whose report deadline fires on the second Err read (each Cause read starts with one) after arming, so the deadline
// lands between the first read after a layer returns and the next one. It holds the base context's methods as
// functions, not the context itself.
type deadlineOnSecondRead struct {
	deadline func() (time.Time, bool)
	done     func() <-chan struct{}
	err      func() error
	value    func(any) any
	cancel   context.CancelCauseFunc
	armed    atomic.Bool
	reads    atomic.Int32
}

func newDeadlineOnSecondRead(base context.Context, cancel context.CancelCauseFunc) *deadlineOnSecondRead {
	return &deadlineOnSecondRead{deadline: base.Deadline, done: base.Done, err: base.Err, value: base.Value, cancel: cancel}
}

func (c *deadlineOnSecondRead) Deadline() (time.Time, bool) { return c.deadline() }
func (c *deadlineOnSecondRead) Done() <-chan struct{}       { return c.done() }
func (c *deadlineOnSecondRead) Value(key any) any           { return c.value(key) }

// Err is the first thing [context.Cause] reads, so it counts the reads of the deadline.
func (c *deadlineOnSecondRead) Err() error {
	if c.armed.Load() && c.reads.Add(1) == 2 {
		c.cancel(acceptance.ErrReportDeadline)
	}
	return c.err()
}

func TestDriver_DeadlineAfterExecutorInfraErrorIsUnavailable(t *testing.T) { // PIP-15, P6
	t.Parallel()
	r := newRig(t)
	r.envs.hook = func() { r.setClock(epoch.Add(r.deadline - time.Second)) }
	base, cancel := context.WithCancelCause(t.Context())
	defer cancel(nil)
	ctx := newDeadlineOnSecondRead(base, cancel)
	exs := allPass()
	exs[layerB] = func(context.Context, driver.ExecInput) ([]acceptance.ScenarioReport, error) {
		ctx.armed.Store(true)
		return pass("s2"), errors.New("executor infrastructure failed")
	}
	rep, err := r.runCtx(ctx, r.driver(exs))
	if !errors.Is(err, acceptance.ErrDriverUnavailable) || len(rep.Scenarios) != 0 {
		t.Errorf("report = %+v, error = %v; want ErrDriverUnavailable and no report", rep, err)
	}
}
