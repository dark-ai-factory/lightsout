// Copyright 2026 The Lightsout Authors
// SPDX-License-Identifier: Apache-2.0

package secregress_test

import (
	"context"
	"errors"
	"fmt"
	"io/fs"
	"log/slog"
	"slices"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/elliott-davis/lightsout/internal/acceptance"
	acand "github.com/elliott-davis/lightsout/internal/acceptance/candidates"
	"github.com/elliott-davis/lightsout/internal/acceptance/dispatch"
	adriver "github.com/elliott-davis/lightsout/internal/acceptance/driver"
	"github.com/elliott-davis/lightsout/internal/forge"
	"github.com/elliott-davis/lightsout/internal/forge/fake"
	"github.com/elliott-davis/lightsout/internal/forge/gittree"
	"github.com/elliott-davis/lightsout/internal/holdout"
)

const featureSwitchKey = "dark-mode" // the plan's key, which the acceptance scheduler passes as the switch key

const featureFlags = `{"$schema":"https://flagd.dev/schema/v0/flags.json","flags":{"dark-mode":{"state":"ENABLED","variants":{"on":true,"off":false},"defaultVariant":"off"}}}`

// behavior is what the executor fake does for one attempt.
type behavior int

const (
	behaveFailures      behavior = iota // a report with failures
	behaveCandidateDown                 // ErrCandidateDown, whose text carries private bytes
	behavePlainError                    // a plain error, whose text carries private bytes
	behavePanic                         // a panic whose value carries private bytes
)

// scriptedExec is an executor that reads the private files, as a real one does, and then behaves as scripted.
type scriptedExec struct {
	mu     sync.Mutex
	script []behavior
	reads  int
}

func (e *scriptedExec) push(bs ...behavior) {
	e.mu.Lock()
	defer e.mu.Unlock()
	e.script = append(e.script, bs...)
}

func (e *scriptedExec) Run(_ context.Context, in adriver.ExecInput) ([]acceptance.ScenarioReport, error) {
	// The private text an executor holds: file paths and bytes, binding entries and case IDs.
	var private strings.Builder
	for _, p := range in.Reader.Paths() {
		f, _ := in.Reader.File(p)
		fmt.Fprintf(&private, "%s %s ", p, f.Bytes)
	}
	for _, b := range in.Bindings {
		fmt.Fprintf(&private, "%s %s %v ", b.Layer, b.Entry, b.Private)
	}
	e.mu.Lock()
	b := e.script[0]
	e.script = e.script[1:]
	e.reads++
	e.mu.Unlock()
	switch b {
	case behaveFailures:
		var out []acceptance.ScenarioReport
		for _, bd := range in.Bindings {
			sr := acceptance.ScenarioReport{ScenarioID: bd.ScenarioID, Symptom: holdout.SymptomMismatch}
			if bd.ScenarioID == "persist" {
				sr = acceptance.ScenarioReport{ScenarioID: bd.ScenarioID, Passed: true}
			}
			out = append(out, sr)
		}
		return out, nil
	case behaveCandidateDown:
		return nil, fmt.Errorf("the candidate refused %s: %s: %w", in.Endpoint, private.String(), adriver.ErrCandidateDown)
	case behavePanic:
		panic("executor crashed: " + private.String() + secretCanary)
	case behavePlainError:
	}
	return nil, fmt.Errorf("executor infrastructure failed: %s %s", private.String(), secretCanary)
}

type recordedEnv struct{}

func (recordedEnv) Endpoint() string               { return "http://candidate.invalid" }
func (recordedEnv) Teardown(context.Context) error { return nil }

// recordingEnvs records the spec of every environment it provisions.
type recordingEnvs struct {
	mu    sync.Mutex
	specs []adriver.Spec
}

func (e *recordingEnvs) Provision(_ context.Context, s adriver.Spec) (adriver.Environment, error) {
	e.mu.Lock()
	defer e.mu.Unlock()
	e.specs = append(e.specs, s)
	return recordedEnv{}, nil
}

func (e *recordingEnvs) text() string {
	e.mu.Lock()
	defer e.mu.Unlock()
	return fmt.Sprintf("%#v", e.specs)
}

// anyTreeOf serves one tree for every commit: the fake forge's real commit that defines the feature switch.
type anyTreeOf struct {
	fg     *fake.Forge
	repo   forge.RepoID
	commit string
}

func (a anyTreeOf) Tree(ctx context.Context, _ forge.RepoID, _ string) (fs.FS, error) {
	return a.fg.Tree(ctx, a.repo, a.commit)
}

// signalRunner reports each run's result on a channel, so the test waits for the pool's worker without sleeping.
type signalRunner struct {
	inner dispatch.Runner
	errs  chan error
}

func (s signalRunner) Run(ctx context.Context, j acceptance.Job) error {
	err := s.inner.Run(ctx, j)
	s.errs <- err
	return err
}

// prodStack is the production runner stack: the pool, the real runner and the layered adriver.
type prodStack struct {
	pool  *dispatch.Pool
	envs  *recordingEnvs
	exec  *scriptedExec
	errs  chan error
	trees anyTreeOf
}

// newProdLeakRig wires the scheduler to the production dispatcher, admission, runner and adriver. Their ports are fakes:
// the forge is the fake forge, the environments and executors are scripted, and the pool runs on its own goroutines.
func newProdLeakRig(t *testing.T, mk storeMaker) *leakRig {
	t.Helper()
	return newLeakRigWith(t, mk, func(r *leakRig, deps *acceptance.Deps) {
		log := slog.New(slog.NewJSONHandler(r.logs, &slog.HandlerOptions{Level: slog.LevelDebug}))
		entries := []gittree.Entry{{Path: "src/flagd/flags.flagd.json", Mode: gittree.ModeBlob, Data: []byte(featureFlags)}}
		commit, err := r.fg.CommitTree(t.Context(), r.repo, nil, "flags", entries)
		if err != nil {
			t.Fatal(err)
		}
		trees := anyTreeOf{fg: r.fg, repo: r.repo, commit: commit}
		st := &prodStack{envs: &recordingEnvs{}, exec: &scriptedExec{}, errs: make(chan error, 16), trees: trees}
		drv, err := adriver.New(adriver.Deps{
			Trees: trees, Environments: st.envs, Executors: map[string]adriver.Executor{"go-integration": st.exec},
			Bounds: map[string]adriver.LayerBound{"go-integration": {ScenarioTimeout: time.Nanosecond}}, Logger: log, Clock: r.now, ProvisionTimeout: time.Nanosecond,
		})
		if err != nil {
			t.Fatal(err)
		}
		rn, err := acceptance.NewRunner(acceptance.RunnerDeps{
			Store: r.ho, Driver: drv, Waker: acceptance.StoreWaker{Store: r.st, Forge: fake.ForgeName}, Credentials: credentials{},
			Halt: running{}, Clock: r.now, Logger: log,
		})
		if err != nil {
			t.Fatal(err)
		}
		st.pool, err = dispatch.New(dispatch.Deps{Runner: signalRunner{inner: rn, errs: st.errs}, Halt: running{}, Logger: log}, dispatch.Config{Workers: 2})
		if err != nil {
			t.Fatal(err)
		}
		ctx, cancel := context.WithCancel(t.Context())
		done := make(chan error, 1)
		go func() { done <- st.pool.Run(ctx) }()
		t.Cleanup(func() {
			cancel()
			if rerr := <-done; rerr != nil {
				t.Errorf("pool: %v", rerr)
			}
		})
		<-st.pool.Ready()
		r.disp.next = st.pool
		deps.Admission = st.pool
		r.prod = st
	})
}

// setCandidate makes the scheduler's candidate one whose switch configuration digest is the one the driver computes.
func (r *leakRig) setCandidate(sha string) {
	r.t.Helper()
	cfg, err := acand.SwitchConfigAt(r.t.Context(), r.prod.trees, r.repo, sha, featureSwitchKey)
	if err != nil {
		r.t.Fatal(err)
	}
	text, err := cfg.Canonical()
	if err != nil {
		r.t.Fatal(err)
	}
	r.cands.mu.Lock()
	defer r.cands.mu.Unlock()
	r.cands.cand = acceptance.Candidate{
		SHA: sha, ArtifactDigest: "sha256:" + strings.Repeat("e", 64), SwitchConfigDigest: acceptance.SwitchConfigDigest(text), SwitchConfig: text,
	}
}

// runOnPool re-reads the feature, which starts or retries a run and hands it to the pool, and waits for the pool's
// worker to finish it. It returns the runner's error.
func (r *leakRig) runOnPool(b behavior) error {
	r.t.Helper()
	r.prod.exec.push(b)
	r.reread()
	select {
	case err := <-r.prod.errs:
		return err
	case <-r.t.Context().Done():
		r.t.Fatal("the run did not finish")
		return nil
	}
}

// With the production dispatcher, runner and driver in place, an executor that reports failures, one that finds the
// candidate down, one that fails with a plain error and one that panics, each carrying private bytes, leave the canary
// on no surface: not the log, an issue, a check run, a result, a page or an audit chain, and not the spec the
// environment was provisioned from. A candidate that is down is the coder's failure and records symptoms; a platform
// failure records nothing and the attempts expire into a runner-unavailable page (SEC-11, AGT-2, PIP-15).
func TestSEC11_ProductionRunnerPortsLeakNothing(t *testing.T) { // SEC-11, AGT-2, PIP-15
	t.Parallel()
	forEachStore(t, func(t *testing.T, mk storeMaker) {
		t.Helper()
		r := newProdLeakRig(t, mk)
		r.driveProdScenario()
		r.wantNoLeakOnProdSurfaces()
	})
}

// driveProdScenario takes a feature through a recorded failure, a candidate that is down and three platform failures.
func (r *leakRig) driveProdScenario() {
	r.t.Helper()
	t := r.t
	r.mergePR(101, "a", sha1)
	r.mergePR(102, "b", sha2)
	r.setCandidate(sha3)

	// Run 1: a report with failures is recorded, and the feature goes to repair.
	if err := r.runOnPool(behaveFailures); err != nil {
		t.Fatalf("run 1: %v", err)
	}
	r.reread()
	r.wantState("repairing")

	// Run 2: the candidate is down. That is the coder's failure: it is recorded with candidate-unavailable.
	r.mergePR(103, "repair-103", sha4)
	r.setCandidate(sha4)
	if err := r.runOnPool(behaveCandidateDown); err != nil {
		t.Fatalf("run 2: %v", err)
	}
	r.reread()
	r.wantState("repairing")

	// Run 3: the platform fails three attempts running (a plain error, a panic, a plain error). Nothing is recorded, each
	// attempt is released, and the owner is paged.
	sha9 := strings.Repeat("9", 40)
	r.mergePR(104, "repair-104", sha9)
	r.setCandidate(sha9)
	for i, b := range []behavior{behavePlainError, behavePanic, behavePlainError} {
		if err := r.runOnPool(b); !errors.Is(err, acceptance.ErrDriverUnavailable) || strings.Contains(err.Error(), canary) || strings.Contains(err.Error(), secretCanary) {
			t.Fatalf("attempt %d: error = %v, want a bare ErrDriverUnavailable", i+1, err)
		}
		r.clock.Advance(31 * time.Minute) // past the report deadline
	}
	r.reread()
	r.wantState("blocked")
	if pages := r.pager.all(); len(pages) != 1 || pages[0].Reason != acceptance.ReasonRunnerUnavailable {
		t.Fatalf("pages = %+v, want one runner-unavailable page", pages)
	}
	if n := len(r.repairs.all()); n != 2 {
		t.Fatalf("%d repair requests, want 2: the platform failures charge nothing", n)
	}
}

// wantNoLeakOnProdSurfaces scans every surface and the provisioned specs for the canaries, and checks that the surfaces
// hold something to scan.
func (r *leakRig) wantNoLeakOnProdSurfaces() {
	r.t.Helper()
	t := r.t
	results := r.runResults()
	surfaces := r.surfaces(results)
	surfaces["the provisioned specs"] = r.prod.envs.text()
	for what, text := range surfaces {
		for _, secret := range append(slices.Clone(privateStrings), "package t //", secretCanary) {
			if strings.Contains(text, secret) {
				t.Errorf("%s contains %q:\n%s", what, secret, text)
			}
		}
	}
	log := surfaces["the log"]
	for _, msg := range []string{"acceptance_driver_unavailable", "acceptance_run_failed"} {
		if !strings.Contains(log, msg) {
			t.Errorf("the log lacks %s", msg)
		}
	}
	if n := len(r.prod.envs.specs); n != 5 {
		t.Errorf("%d environments were provisioned, want 5", n)
	}
	var down, mismatch bool
	for id := range results {
		for _, sy := range results[id].Symptoms {
			down = down || sy == holdout.SymptomUnavailable
			mismatch = mismatch || sy == holdout.SymptomMismatch
		}
	}
	if !down || !mismatch {
		t.Errorf("results = %+v, want candidate-unavailable and behavior-mismatch symptoms", results)
	}
}
