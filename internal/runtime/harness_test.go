// Copyright 2026 The Lightsout Authors
// SPDX-License-Identifier: Apache-2.0

package runtime_test

import (
	"errors"
	"testing"

	"github.com/elliott-davis/lightsout/internal/catalog/catalogtest"

	"github.com/google/go-cmp/cmp"

	"github.com/elliott-davis/lightsout/internal/harness"
	"github.com/elliott-davis/lightsout/internal/harness/harnesstest"
	"github.com/elliott-davis/lightsout/internal/install"
	"github.com/elliott-davis/lightsout/internal/install/installtest"
	"github.com/elliott-davis/lightsout/internal/runtime"
	"github.com/elliott-davis/lightsout/internal/runtime/fake"
)

func TestLauncher_RequiresHarnessTask(t *testing.T) { // SEC-9
	t.Parallel()
	t.Run("a nil task", func(t *testing.T) {
		t.Parallel()
		e := newEnv(t, envOpts{})
		req := coderRequest()
		req.Task = nil
		s, err := e.launcher.Start(t.Context(), req)
		if !errors.Is(err, runtime.ErrInvalidRequest) || s != nil {
			t.Fatalf("Start = %v, %v", s, err)
		}
		if len(e.rt.Starts()) != 0 || len(e.entries(t)) != 0 || e.source.Calls() != 0 {
			t.Error("a request without a task reached the runtime, the log or the install source")
		}
	})
	t.Run("an invalid task", func(t *testing.T) {
		t.Parallel()
		e := newEnv(t, envOpts{})
		req := coderRequest()
		req.Task.Prompt = nil
		if _, err := e.launcher.Start(t.Context(), req); !errors.Is(err, runtime.ErrInvalidRequest) {
			t.Fatalf("Start = %v", err)
		}
		if len(e.rt.Starts()) != 0 || len(e.entries(t)) != 0 {
			t.Error("an invalid task reached the runtime or the log")
		}
	})
	t.Run("a zero sandbox", func(t *testing.T) {
		t.Parallel()
		cfg := loadConfig(t)
		src := &staticSource{cfg: cfg}
		rt := &fake.Runtime{}
		log := newLog(t)
		l, err := runtime.NewLauncher(runtime.Config{
			Templates: catalogtest.Source(t),
			Runtime:   rt, Install: src, Qualifications: genuineStore(t, cfg), Audit: log, Identity: identity, BuildVersion: buildVersion,
		})
		if err != nil {
			t.Fatal(err)
		}
		if _, err = l.Start(t.Context(), coderRequest()); !errors.Is(err, runtime.ErrInvalidRequest) {
			t.Errorf("Start = %v", err)
		}
		_, err = l.Probe(t.Context(), runtime.ProbeRequest{RequestID: "p1", Role: "coder", InstallRevision: cfg.Revision(), InstallDigest: cfg.Digest()})
		if !errors.Is(err, runtime.ErrInvalidRequest) {
			t.Errorf("Probe = %v", err)
		}
		if len(rt.Starts()) != 0 || src.Calls() != 0 {
			t.Error("a launcher without a harness sandbox reached the runtime or the install source")
		}
		if h, _ := log.Head(t.Context()); h.Seq != 0 {
			t.Errorf("audit head = %d", h.Seq)
		}
	})
	t.Run("an invalid sandbox", func(t *testing.T) {
		t.Parallel()
		sb := harnesstest.Sandbox(t)
		sb.ModelURL = "http://user:pw@model.invalid"
		cfg := loadConfig(t)
		_, err := runtime.NewLauncher(runtime.Config{
			Templates: catalogtest.Source(t),
			Runtime:   &fake.Runtime{}, Install: &staticSource{cfg: cfg}, Qualifications: genuineStore(t, cfg), Audit: newLog(t),
			Identity: identity, BuildVersion: buildVersion, Harness: sb,
		})
		if err == nil {
			t.Error("NewLauncher accepted a sandbox with userinfo in the model URL")
		}
	})
}

func TestLauncher_BuildsBundleFromAdmittedProfile(t *testing.T) { // SEC-9, RUN-6
	t.Parallel()
	e := newEnv(t, envOpts{})
	_ = e.startCoder(t)
	starts := e.rt.Starts()
	if len(starts) != 1 || starts[0].Harness == nil {
		t.Fatalf("Starts = %+v", starts)
	}
	profile, _ := e.cfg.Role("coder")
	task := *coderRequest().Task
	task.Instructions = templateOf(t, "coder").Instructions() // the launcher fills them from the template
	want, err := harness.Build(profile, task, sandboxOf(t, e))
	if err != nil {
		t.Fatal(err)
	}
	if diff := cmp.Diff(want, *starts[0].Harness); diff != "" {
		t.Errorf("Spec.Harness (-want +got):\n%s", diff)
	}
	es := e.entries(t)
	for _, target := range []string{"session-admission", "session-started"} {
		got := byTarget(es, target)
		if len(got) != 1 {
			t.Fatalf("%d %s entries", len(got), target)
		}
		for k, v := range harnessAttrs(&want) {
			if got[0].Attrs[k] != v {
				t.Errorf("%s attr %s = %q, want %q", target, k, got[0].Attrs[k], v)
			}
		}
	}
}

// sandboxOf returns the sandbox layout the env's launcher was built with.
func sandboxOf(t *testing.T, e *env) harness.Sandbox {
	t.Helper()
	return e.sandbox
}

func TestLauncher_UnsupportedHarnessZeroRuntimeCalls(t *testing.T) { // SEC-9
	t.Parallel()
	// Re-pin the coder's harness to a name the factory cannot confine. The tuple digest changes, so the qualification
	// is signed for the new profile.
	data := mustReadInstall(t)
	data = replaceFirst(t, data, "harness: { name: claude-code,", "harness: { name: other,")
	cfg, err := install.Parse(data)
	if err != nil {
		t.Fatal(err)
	}
	coder, _ := cfg.Role("coder")
	enc, digest := installtest.Encode(installtest.NewSigner("q1", "fixture").Record(coder.TupleDigest(), install.ResultPass))
	store := installtest.NewStore()
	store.Put(enc)
	// The config pins the digest of the signed record, so pin the new one.
	original, _ := loadConfig(t).Role("coder")
	data = replaceFirst(t, data, original.Qualification, digest)
	if cfg, err = install.Parse(data); err != nil {
		t.Fatal(err)
	}
	if cfg, err = cfg.WithRevision(installRevision); err != nil {
		t.Fatal(err)
	}
	e := newEnv(t, envOpts{cfg: cfg, store: store})
	if p, _ := cfg.Role("coder"); p.Profile.Harness.Name != "other" {
		t.Fatalf("fixture harness = %s", p.Profile.Harness.Name)
	}
	s, err := e.launcher.Start(t.Context(), coderRequest())
	if !errors.Is(err, runtime.ErrHarnessUnsupported) || s != nil {
		t.Fatalf("Start = %v, %v", s, err)
	}
	if len(e.rt.Starts()) != 0 {
		t.Errorf("the runtime started %d sessions", len(e.rt.Starts()))
	}
	refused := byTarget(e.entries(t), "session-refused")
	if len(refused) != 1 || refused[0].Attrs["reason"] != "harness-unsupported" {
		t.Errorf("refusals = %+v", refused)
	}
	if n := len(byTarget(e.entries(t), "session-admission")); n != 0 {
		t.Errorf("%d admission entries for a refused harness", n)
	}
}

func TestProbe_CarriesProbeBundle(t *testing.T) { // RUN-9, SEC-9
	t.Parallel()
	e := newEnv(t, envOpts{})
	_, err := e.launcher.Probe(t.Context(), runtime.ProbeRequest{RequestID: "p1", Role: "coder", InstallRevision: e.cfg.Revision(), InstallDigest: e.cfg.Digest()})
	if err != nil {
		t.Fatal(err)
	}
	starts := e.rt.Starts()
	if len(starts) != 1 || starts[0].Harness == nil {
		t.Fatalf("Starts = %+v", starts)
	}
	profile, _ := e.cfg.Role("coder")
	want, err := harness.Build(profile, harness.ProbeTask(), e.sandbox)
	if err != nil {
		t.Fatal(err)
	}
	if diff := cmp.Diff(want, *starts[0].Harness); diff != "" {
		t.Errorf("probe bundle (-want +got):\n%s", diff)
	}
	adm := byTarget(e.entries(t), "session-admission")
	if len(adm) != 1 || adm[0].Attrs["harness_bundle"] != want.Digest() {
		t.Errorf("admission entry = %+v", adm)
	}
}

func TestLauncher_UndeliverableHarnessAudited(t *testing.T) { // SEC-9
	t.Parallel()
	rt := &fake.Runtime{}
	rt.StartErr = runtime.ErrHarnessUndeliverable
	e := newEnv(t, envOpts{rt: rt})
	if _, err := e.launcher.Start(t.Context(), coderRequest()); !errors.Is(err, runtime.ErrHarnessUndeliverable) {
		t.Fatalf("Start = %v", err)
	}
	refused := byTarget(e.entries(t), "session-refused")
	if len(refused) != 1 || refused[0].Attrs["reason"] != "harness-undeliverable" {
		t.Errorf("refusals = %+v", refused)
	}
}
