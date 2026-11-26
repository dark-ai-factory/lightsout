// Copyright 2026 The Lightsout Authors
// SPDX-License-Identifier: Apache-2.0

package runtime_test

import (
	"errors"
	"os"
	"strings"
	"testing"

	"github.com/elliott-davis/lightsout/internal/audit"
	"github.com/elliott-davis/lightsout/internal/install"
	"github.com/elliott-davis/lightsout/internal/install/installtest"
	"github.com/elliott-davis/lightsout/internal/runtime"
	"github.com/elliott-davis/lightsout/internal/runtime/fake"
)

func coderProbe(e *env) runtime.ProbeRequest {
	return runtime.ProbeRequest{RequestID: "probe-1", Role: "coder", InstallRevision: installRevision, InstallDigest: e.cfg.Digest()}
}

func TestLauncher_Probe_StartsChecksAndStops(t *testing.T) { // RUN-9
	t.Parallel()
	e := newEnv(t, envOpts{})
	res, err := e.launcher.Probe(t.Context(), coderProbe(e))
	if err != nil {
		t.Fatalf("Probe: %v", err)
	}
	if len(e.rt.Starts()) != 1 || len(e.rt.Stops()) != 1 || e.rt.Stops()[0] != res.Session {
		t.Errorf("starts = %d, stops = %v, session = %s", len(e.rt.Starts()), e.rt.Stops(), res.Session)
	}
	coder, _ := e.cfg.Role("coder")
	if res.Isolation != runtime.IsolationGVisor || res.Principal == "" || res.InstallRevision != installRevision || res.TupleDigest != coder.TupleDigest() {
		t.Errorf("result = %+v", res)
	}
	es := e.entries(t)
	var targets []string
	for _, en := range es {
		targets = append(targets, en.Target)
		if en.Subject.Kind != audit.SubjectInstall || en.Subject.Repo != "" || en.Subject.ID != "inst-1" {
			t.Errorf("entry %s subject = %+v, want the install", en.Target, en.Subject)
		}
	}
	if got, want := strings.Join(targets, ","), "session-admission,session-started,session-stopped"; got != want {
		t.Errorf("entries = %s, want %s", got, want)
	}
	if stopped := byTarget(es, "session-stopped"); stopped[0].Attrs["reason"] != "preflight-probe" || stopped[0].Outcome != "ok" {
		t.Errorf("stopped entry = %+v", stopped[0])
	}
}

func TestLauncher_Probe_RequestIDCarriesPrefix(t *testing.T) { // RUN-9
	t.Parallel()
	e := newEnv(t, envOpts{})
	if _, err := e.launcher.Probe(t.Context(), coderProbe(e)); err != nil {
		t.Fatalf("Probe: %v", err)
	}
	starts := e.rt.Starts()
	if len(starts) != 1 || starts[0].RequestID != runtime.ProbeRequestPrefix+"probe-1" {
		t.Errorf("starts = %+v, want one with request id %q", starts, runtime.ProbeRequestPrefix+"probe-1")
	}
}

func TestLauncher_Probe_DigestMismatch(t *testing.T) { // RUN-1, SEC-11
	t.Parallel()
	e := newEnv(t, envOpts{})
	req := coderProbe(e) // the right revision, another config's digest
	req.InstallDigest = "sha256:" + strings.Repeat("1", 64)
	_, err := e.launcher.Probe(t.Context(), req)
	if !errors.Is(err, runtime.ErrRevisionMismatch) {
		t.Fatalf("err = %v, want ErrRevisionMismatch", err)
	}
	if len(e.rt.Starts()) != 0 || len(e.entries(t)) != 0 {
		t.Error("a digest mismatch reached the runtime or the log")
	}
}

func TestLauncher_Probe_DeniedWhenNotAdmitted(t *testing.T) { // RUN-9, NFR-2
	t.Parallel()
	e := newEnv(t, envOpts{store: installtest.NewStore()})
	_, err := e.launcher.Probe(t.Context(), coderProbe(e))
	if !errors.Is(err, install.ErrNotAdmitted) {
		t.Fatalf("err = %v, want ErrNotAdmitted", err)
	}
	if len(e.rt.Starts()) != 0 {
		t.Error("the runtime was called for a role that is not admitted")
	}
	denied := byTarget(e.entries(t), "session-admission")
	if len(denied) != 1 || denied[0].Outcome != string(audit.VerdictDenied) || denied[0].Subject.Kind != audit.SubjectInstall {
		t.Errorf("entries = %+v", e.entries(t))
	}
}

func TestLauncher_Probe_RevisionMismatch(t *testing.T) { // RUN-9
	t.Parallel()
	e := newEnv(t, envOpts{})
	req := coderProbe(e)
	req.InstallRevision = strings.Repeat("1", 40)
	_, err := e.launcher.Probe(t.Context(), req)
	if !errors.Is(err, runtime.ErrRevisionMismatch) {
		t.Fatalf("err = %v, want ErrRevisionMismatch", err)
	}
	if len(e.rt.Starts()) != 0 || len(e.entries(t)) != 0 {
		t.Error("a revision mismatch reached the runtime or the log")
	}
}

func TestLauncher_Probe_RefusesUnsandboxed(t *testing.T) { // RUN-2
	t.Parallel()
	rt := &fake.Runtime{Isolation: func(runtime.Spec) runtime.Isolation { return "runc" }}
	e := newEnv(t, envOpts{rt: rt})
	_, err := e.launcher.Probe(t.Context(), coderProbe(e))
	if !errors.Is(err, runtime.ErrNotSandboxed) {
		t.Fatalf("err = %v, want ErrNotSandboxed", err)
	}
	if len(rt.Stops()) != 1 {
		t.Errorf("stops = %v, want the refused session stopped", rt.Stops())
	}
	refused := byTarget(e.entries(t), "session-refused")
	if len(refused) != 1 || refused[0].Attrs["reason"] != "not-sandboxed" || refused[0].Subject.Kind != audit.SubjectInstall {
		t.Errorf("session-refused entries = %+v", refused)
	}
}

func TestLauncher_Probe_RefusesInvalidIdentity(t *testing.T) { // RUN-5
	t.Parallel()
	rt := &fake.Runtime{Principal: func(runtime.Spec) string { return "" }}
	e := newEnv(t, envOpts{rt: rt})
	if _, err := e.launcher.Probe(t.Context(), coderProbe(e)); !errors.Is(err, runtime.ErrInvalidIdentity) {
		t.Fatalf("err = %v, want ErrInvalidIdentity", err)
	}
	if len(rt.Stops()) != 1 {
		t.Errorf("stops = %v", rt.Stops())
	}
}

func TestLauncher_Probe_InvalidRequest(t *testing.T) { // RUN-5
	t.Parallel()
	base := coderProbe(&env{cfg: loadConfig(t)})
	with := func(f func(*runtime.ProbeRequest)) runtime.ProbeRequest {
		r := base
		f(&r)
		return r
	}
	tests := map[string]runtime.ProbeRequest{
		"empty request id":   with(func(r *runtime.ProbeRequest) { r.RequestID = "" }),
		"request id newline": with(func(r *runtime.ProbeRequest) { r.RequestID = "a\n" }),
		"long request id":    with(func(r *runtime.ProbeRequest) { r.RequestID = strings.Repeat("a", 129) }),
		"uppercase role":     with(func(r *runtime.ProbeRequest) { r.Role = "Coder" }),
		"long role":          with(func(r *runtime.ProbeRequest) { r.Role = "c" + strings.Repeat("a", 64) }),
		"empty revision":     with(func(r *runtime.ProbeRequest) { r.InstallRevision = "" }),
		"empty digest":       with(func(r *runtime.ProbeRequest) { r.InstallDigest = "" }), // RUN-1
		"request id too long once prefixed": with(func(r *runtime.ProbeRequest) {
			r.RequestID = strings.Repeat("a", 128-len(runtime.ProbeRequestPrefix)+1)
		}),
	}
	for name, req := range tests {
		t.Run(name, func(t *testing.T) {
			t.Parallel()
			e := newEnv(t, envOpts{})
			if _, err := e.launcher.Probe(t.Context(), req); !errors.Is(err, runtime.ErrInvalidRequest) {
				t.Fatalf("err = %v, want ErrInvalidRequest", err)
			}
			if e.source.Calls() != 0 || len(e.rt.Starts()) != 0 || len(e.entries(t)) != 0 {
				t.Error("an invalid request reached the install source, the runtime or the log")
			}
		})
	}
}

func TestLauncher_Probe_NoRevision(t *testing.T) { // RUN-1
	t.Parallel()
	data, err := os.ReadFile("../install/testdata/valid.yaml")
	if err != nil {
		t.Fatal(err)
	}
	cfg, err := install.Parse(data)
	if err != nil {
		t.Fatal(err)
	}
	e := newEnv(t, envOpts{cfg: cfg})
	if _, err := e.launcher.Probe(t.Context(), coderProbe(e)); !errors.Is(err, install.ErrNoRevision) {
		t.Fatalf("err = %v, want ErrNoRevision", err)
	}
	if len(e.rt.Starts()) != 0 {
		t.Error("the runtime was called without an install revision")
	}
}

func TestLauncher_Probe_StopFailureReturnsSessionID(t *testing.T) { // RUN-9
	t.Parallel()
	stopErr := errors.New("stop refused")
	rt := &fake.Runtime{StopErr: stopErr}
	e := newEnv(t, envOpts{rt: rt})
	res, err := e.launcher.Probe(t.Context(), coderProbe(e))
	if !errors.Is(err, stopErr) {
		t.Fatalf("err = %v, want the stop error", err)
	}
	if res.Session == "" || res.Isolation != runtime.IsolationGVisor || res.TupleDigest == "" {
		t.Errorf("result = %+v, want the started session so it can be named", res)
	}
}

func TestLauncher_Probe_MaxLengthRequestID(t *testing.T) { // RUN-9
	t.Parallel()
	role := "r" + strings.Repeat("o", 63)
	if len(role) != 64 {
		t.Fatalf("role is %d bytes", len(role))
	}
	data, err := os.ReadFile("../install/testdata/valid.yaml")
	if err != nil {
		t.Fatal(err)
	}
	doc := strings.ReplaceAll(string(data), "payments-specialist", role)
	cfg, err := install.Parse([]byte(doc))
	if err != nil {
		t.Fatal(err)
	}
	r, _ := cfg.Role(role)
	rec, digest := installtest.Encode(installtest.NewSigner("q1", "fixture").Record(r.TupleDigest(), install.ResultPass))
	cfg, err = install.Parse([]byte(strings.Replace(doc, r.Qualification, digest, 1)))
	if err != nil {
		t.Fatal(err)
	}
	if cfg, err = cfg.WithRevision(installRevision); err != nil {
		t.Fatal(err)
	}
	store := installtest.NewStore()
	store.Put(rec)
	runID := strings.Repeat("a", 128-len(runtime.ProbeRequestPrefix)-1-len(role))
	req := runtime.ProbeRequest{RequestID: runID + "-" + role, Role: role, InstallRevision: installRevision, InstallDigest: cfg.Digest()}
	if n := len(runtime.ProbeRequestPrefix + req.RequestID); n != 128 {
		t.Fatalf("request id is %d bytes", n)
	}
	// The fake principal embeds the request ID, which would exceed the 128-byte principal cap.
	rt := &fake.Runtime{Principal: func(runtime.Spec) string { return "fake:probe" }}
	e := newEnv(t, envOpts{cfg: cfg, store: store, rt: rt})
	res, err := e.launcher.Probe(t.Context(), req)
	if err != nil {
		t.Fatalf("Probe: %v", err)
	}
	if res.Session == "" {
		t.Error("no session")
	}
}
