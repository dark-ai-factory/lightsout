// Copyright 2026 The Lightsout Authors
// SPDX-License-Identifier: Apache-2.0

package runtime_test

import (
	"context"
	"errors"
	"fmt"
	"os"
	"strings"
	"sync"
	"testing"
	"unicode/utf8"

	"github.com/elliott-davis/lightsout/internal/catalog/catalogtest"

	"github.com/elliott-davis/lightsout/internal/harness/harnesstest"

	"github.com/google/go-cmp/cmp"

	"github.com/elliott-davis/lightsout/internal/audit"
	"github.com/elliott-davis/lightsout/internal/install"
	"github.com/elliott-davis/lightsout/internal/install/installtest"
	"github.com/elliott-davis/lightsout/internal/runtime"
	"github.com/elliott-davis/lightsout/internal/runtime/fake"
	"github.com/elliott-davis/lightsout/internal/yamlsafe"
)

// overrideRuntime lets a test change what a fake runtime reports from Start.
type overrideRuntime struct {
	*fake.Runtime
	mutate func(*runtime.Started)
}

func (o overrideRuntime) Start(ctx context.Context, spec runtime.Spec) (runtime.Started, error) {
	s, err := o.Runtime.Start(ctx, spec)
	if err == nil && o.mutate != nil {
		o.mutate(&s)
	}
	return s, err
}

// newOverrideEnv builds an env whose runtime reports what mutate makes of the fake's answer.
func newOverrideEnv(t *testing.T, mutate func(*runtime.Started)) (*env, *fake.Runtime) {
	t.Helper()
	rt := &fake.Runtime{}
	cfg := loadConfig(t)
	log := newLog(t)
	src := &staticSource{cfg: cfg}
	l, err := runtime.NewLauncher(runtime.Config{
		Templates:      catalogtest.Source(t),
		Runtime:        overrideRuntime{Runtime: rt, mutate: mutate},
		Install:        src,
		Qualifications: genuineStore(t, cfg),
		Audit:          &failingAuditor{log: log},
		Identity:       identity,
		BuildVersion:   buildVersion,
		Harness:        harnesstest.Sandbox(t),
	})
	if err != nil {
		t.Fatal(err)
	}
	return &env{cfg: cfg, rt: rt, log: log, source: src, launcher: l}, rt
}

func TestNewLauncher_RejectsIncompleteConfig(t *testing.T) {
	t.Parallel()
	good := runtime.Config{
		Templates:      catalogtest.Source(t),
		Runtime:        &fake.Runtime{},
		Install:        &staticSource{},
		Qualifications: installtest.NewStore(),
		Audit:          &failingAuditor{},
		Identity:       "id",
		BuildVersion:   "v",
	}
	tests := map[string]func(*runtime.Config){
		"nil runtime":    func(c *runtime.Config) { c.Runtime = nil },
		"nil install":    func(c *runtime.Config) { c.Install = nil },
		"nil store":      func(c *runtime.Config) { c.Qualifications = nil },
		"nil audit":      func(c *runtime.Config) { c.Audit = nil },
		"empty identity": func(c *runtime.Config) { c.Identity = "" },
		"empty version":  func(c *runtime.Config) { c.BuildVersion = "" },
		"negative":       func(c *runtime.Config) { c.DetachTimeout = -1 },
	}
	if _, err := runtime.NewLauncher(good); err != nil {
		t.Fatalf("good config: %v", err)
	}
	for name, mutate := range tests {
		t.Run(name, func(t *testing.T) {
			t.Parallel()
			c := good
			mutate(&c)
			if _, err := runtime.NewLauncher(c); err == nil {
				t.Error("NewLauncher accepted the config")
			}
		})
	}
}

func TestLauncher_AdmitsBeforeScheduling(t *testing.T) { // NFR-2, RUN-6
	t.Parallel()
	rt := &fake.Runtime{RuntimeRevision: "rev-1"}
	e := newEnv(t, envOpts{rt: rt})
	var headInStart audit.Head
	rt.OnStart = func(runtime.SessionID) {
		h, err := e.log.Head(context.Background())
		if err != nil {
			t.Error(err)
		}
		headInStart = h
	}
	s := e.startCoder(t)

	if headInStart.Seq != 1 {
		t.Fatalf("audit head inside Start = %d, want 1 (the admission entry)", headInStart.Seq)
	}
	starts := rt.Starts()
	if len(starts) != 1 {
		t.Fatalf("Starts = %d", len(starts))
	}
	want, _ := e.cfg.Role("coder")
	if diff := cmp.Diff(want, starts[0].Profile); diff != "" {
		t.Errorf("Spec.Profile (-want +got):\n%s", diff)
	}
	if starts[0].RequestID != "req-1" || starts[0].Role != "coder" {
		t.Errorf("spec = %+v", starts[0])
	}

	es := e.entries(t)
	if len(es) != 2 {
		t.Fatalf("entries = %d, want 2", len(es))
	}
	adm, started := es[0], es[1]
	wantAdm := map[string]string{
		"role":                "coder",
		"tuple_digest":        want.TupleDigest(),
		"qualification":       want.Qualification,
		"install_revision":    installRevision,
		"deployment_manifest": e.cfg.DeploymentManifest(),
		"request_id":          "req-1",
		"template":            "coder@1.0.0",
		"template_digest":     coderTemplate(t),
		"model":               "model-a@2026-10-01",
	}
	for k, v := range harnessAttrs(starts[0].Harness) {
		wantAdm[k] = v
	}
	if adm.Target != "session-admission" || adm.Outcome != "admitted" || adm.Action != audit.ActionStateTransition {
		t.Errorf("admission entry = %v", adm)
	}
	if diff := cmp.Diff(wantAdm, adm.Attrs); diff != "" {
		t.Errorf("admission attrs (-want +got):\n%s", diff)
	}
	if adm.Actor != (audit.Actor{Kind: audit.ActorFactory, ID: identity}) || adm.TemplateVersion != buildVersion || adm.Subject != issueSubject {
		t.Errorf("admission entry names %+v %q %+v", adm.Actor, adm.TemplateVersion, adm.Subject)
	}
	wantStarted := map[string]string{
		"role":              "coder",
		"session":           string(s.ID()),
		"workload_identity": "fake:coder/req-1",
		"image":             want.Profile.Runtime.Image,
		"isolation":         "gvisor",
		"runtime_revision":  "rev-1",
		"install_revision":  installRevision,
	}
	for k, v := range harnessAttrs(starts[0].Harness) {
		wantStarted[k] = v
	}
	if started.Target != "session-started" || started.Outcome != "ok" {
		t.Errorf("started entry = %v", started)
	}
	if diff := cmp.Diff(wantStarted, started.Attrs); diff != "" {
		t.Errorf("started attrs (-want +got):\n%s", diff)
	}
	if s.Principal() != "fake:coder/req-1" || s.Role() != "coder" || s.TemplateVersion() != want.Profile.Template.Digest || s.Subject() != issueSubject {
		t.Errorf("session = %s %s %s %v", s.Principal(), s.Role(), s.TemplateVersion(), s.Subject())
	}
}

// storeFailing is a QualificationStore whose Get fails.
type storeFailing struct{}

func (storeFailing) Get(context.Context, string) ([]byte, error) {
	return nil, errors.New("disk on fire")
}

// countingStore counts Get calls.
type countingStore struct {
	install.QualificationStore
	mu sync.Mutex
	n  int
}

func (c *countingStore) Get(ctx context.Context, d string) ([]byte, error) {
	c.mu.Lock()
	c.n++
	c.mu.Unlock()
	return c.QualificationStore.Get(ctx, d)
}

func (c *countingStore) Calls() int {
	c.mu.Lock()
	defer c.mu.Unlock()
	return c.n
}

// withCoderRecord returns a config whose coder role pins the digest of data, and a store with every other genuine
// record plus data.
func withCoderRecord(t *testing.T, data []byte) (*install.Config, install.QualificationStore) {
	t.Helper()
	base := loadConfig(t)
	store := genuineStore(t, base)
	digest := store.Put(data)
	doc, err := os.ReadFile("../install/testdata/valid.yaml")
	if err != nil {
		t.Fatal(err)
	}
	coder, _ := base.Role("coder")
	cfg, err := install.Parse([]byte(strings.Replace(string(doc), coder.Qualification, digest, 1)))
	if err != nil {
		t.Fatal(err)
	}
	cfg, err = cfg.WithRevision(installRevision)
	if err != nil {
		t.Fatal(err)
	}
	return cfg, store
}

func TestLauncher_DeniesUnadmitted(t *testing.T) { // NFR-2, SEC-11
	t.Parallel()
	base := loadConfig(t)
	coder, _ := base.Role("coder")
	signer := installtest.NewSigner("q1", "fixture")
	other := coder.TupleDigest()[:len(coder.TupleDigest())-1] + "0"
	if other == coder.TupleDigest() {
		other = coder.TupleDigest()[:len(coder.TupleDigest())-1] + "1"
	}
	record := func(s *installtest.Signer, tuple, result string) []byte {
		data, _ := installtest.Encode(s.Record(tuple, result))
		return data
	}
	tests := map[string]struct {
		role   string
		build  func(t *testing.T) (*install.Config, install.QualificationStore)
		reason string
		denied bool // errors.Is ErrNotAdmitted
	}{
		"unknown-role": {"ghost", func(*testing.T) (*install.Config, install.QualificationStore) {
			return base, genuineStore(t, base)
		}, "unknown-role", true},
		"missing": {"coder", func(*testing.T) (*install.Config, install.QualificationStore) {
			return base, installtest.NewStore()
		}, "missing", true},
		"tuple-mismatch": {"coder", func(t *testing.T) (*install.Config, install.QualificationStore) {
			t.Helper()
			return withCoderRecord(t, record(signer, other, install.ResultPass))
		}, "tuple-mismatch", true},
		"failed": {"coder", func(t *testing.T) (*install.Config, install.QualificationStore) {
			t.Helper()
			return withCoderRecord(t, record(signer, coder.TupleDigest(), install.ResultFail))
		}, "failed", true},
		"bad-signature": {"coder", func(t *testing.T) (*install.Config, install.QualificationStore) {
			t.Helper()
			return withCoderRecord(t, record(installtest.NewSigner("q1", "forger"), coder.TupleDigest(), install.ResultPass))
		}, "bad-signature", true},
		"store error": {"coder", func(*testing.T) (*install.Config, install.QualificationStore) {
			return base, storeFailing{}
		}, "error", false},
	}
	for name, tt := range tests {
		t.Run(name, func(t *testing.T) {
			t.Parallel()
			cfg, store := tt.build(t)
			e := newEnv(t, envOpts{cfg: cfg, store: store})
			s, err := e.launcher.Start(t.Context(), runtime.StartRequest{RequestID: "req-1", Role: tt.role, Subject: issueSubject, Task: harnesstest.TaskPtr()})
			if err == nil || s != nil {
				t.Fatalf("Start = %v, %v; want a denial", s, err)
			}
			if tt.denied && !errors.Is(err, install.ErrNotAdmitted) {
				t.Errorf("err = %v, want ErrNotAdmitted", err)
			}
			if n := len(e.rt.Starts()); n != 0 {
				t.Errorf("runtime was started %d times", n)
			}
			es := e.entries(t)
			if len(es) != 1 {
				t.Fatalf("entries = %d, want exactly one denied entry", len(es))
			}
			got := es[0]
			if got.Target != "session-admission" || got.Outcome != "denied" {
				t.Errorf("entry = %v", got)
			}
			if got.Attrs["reason"] != tt.reason || got.Attrs["install_revision"] != installRevision || got.Attrs["role"] != tt.role {
				t.Errorf("attrs = %v, want reason %q", got.Attrs, tt.reason)
			}
			_, hasTuple := got.Attrs["tuple_digest"]
			_, hasQual := got.Attrs["qualification"]
			if known := tt.role != "ghost"; hasTuple != known || hasQual != known {
				t.Errorf("tuple_digest=%v qualification=%v for role %q", hasTuple, hasQual, tt.role)
			}
		})
	}
}

func TestLauncher_RequiresInstallRevision(t *testing.T) { // RUN-1
	t.Parallel()
	doc, err := os.ReadFile("../install/testdata/valid.yaml")
	if err != nil {
		t.Fatal(err)
	}
	cfg, err := install.Parse(doc)
	if err != nil {
		t.Fatal(err)
	}
	counting := &countingStore{QualificationStore: genuineStore(t, cfg)}
	e := newEnv(t, envOpts{cfg: cfg, store: counting})
	s, err := e.launcher.Start(t.Context(), coderRequest())
	if !errors.Is(err, install.ErrNoRevision) || s != nil {
		t.Fatalf("Start = %v, %v; want ErrNoRevision", s, err)
	}
	if counting.Calls() != 0 {
		t.Error("Admit read the store for a config without a revision")
	}
	if len(e.rt.Starts()) != 0 || len(e.entries(t)) != 0 {
		t.Error("a session or an entry was made without a revision")
	}
}

func TestLauncher_InstallSourceErrors(t *testing.T) {
	t.Parallel()
	e := newEnv(t, envOpts{})
	e.source.err = errors.New("no install")
	if s, err := e.launcher.Start(t.Context(), coderRequest()); err == nil || s != nil {
		t.Fatalf("Start = %v, %v", s, err)
	}
	if len(e.rt.Starts()) != 0 {
		t.Error("runtime started without an install config")
	}
}

func TestLauncher_RefusesPlainContainer(t *testing.T) { // RUN-2
	t.Parallel()
	for _, iso := range []runtime.Isolation{"", "container", "runc", "kata-containers", "GVISOR", "gvisor ", "MicroVM", "gv\xffisor", runtime.Isolation(strings.Repeat("g", 5<<10))} {
		t.Run("isolation "+yamlsafe.Escape(string(iso), 20), func(t *testing.T) {
			t.Parallel()
			e, rt := newOverrideEnv(t, func(s *runtime.Started) { s.Isolation = iso })
			s, err := e.launcher.Start(t.Context(), coderRequest())
			if !errors.Is(err, runtime.ErrNotSandboxed) || s != nil {
				t.Fatalf("Start = %v, %v; want ErrNotSandboxed", s, err)
			}
			wantRefused(t, e, rt, "not-sandboxed")
		})
	}
	for _, iso := range []runtime.Isolation{runtime.IsolationGVisor, runtime.IsolationMicroVM} {
		t.Run("accepts "+string(iso), func(t *testing.T) {
			t.Parallel()
			e, _ := newOverrideEnv(t, func(s *runtime.Started) { s.Isolation = iso })
			if _, err := e.launcher.Start(t.Context(), coderRequest()); err != nil {
				t.Fatalf("Start = %v", err)
			}
		})
	}
}

// wantRefused asserts the session was stopped and one session-refused entry with reason follows the admission.
func wantRefused(t *testing.T, e *env, rt *fake.Runtime, reason string) {
	t.Helper()
	if n := len(rt.Stops()); n != 1 {
		t.Errorf("Stops = %d, want 1", n)
	}
	es := e.entries(t)
	refused := byTarget(es, "session-refused")
	if len(refused) != 1 {
		t.Fatalf("session-refused entries = %d in %d entries", len(refused), len(es))
	}
	if refused[0].Outcome != "denied" || refused[0].Attrs["reason"] != reason {
		t.Errorf("refused entry = %v", refused[0])
	}
	for k, want := range map[string]string{"role": "coder", "request_id": "req-1", "install_revision": installRevision} {
		if got := refused[0].Attrs[k]; got != want {
			t.Errorf("refused entry attr %s = %q, want %q", k, got, want)
		}
	}
	if len(byTarget(es, "session-started")) != 0 {
		t.Error("a refused session was audited as started")
	}
}

func TestLauncher_RefusesImageMismatch(t *testing.T) { // RUN-6
	t.Parallel()
	pinned := "registry.internal/agent@sha256:2222222222222222222222222222222222222222222222222222222222222222"
	for name, image := range map[string]string{
		"different digest": "registry.internal/agent@sha256:" + strings.Repeat("3", 64),
		"tag form":         "registry.internal/agent:latest",
		"different case":   strings.ToUpper(pinned),
		"empty":            "",
		"trailing space":   pinned + " ",
		"invalid UTF-8":    "img\xff\xfe",
		"5 KiB":            strings.Repeat("i", 5<<10),
	} {
		t.Run(name, func(t *testing.T) {
			t.Parallel()
			e, rt := newOverrideEnv(t, func(s *runtime.Started) { s.Image = image })
			s, err := e.launcher.Start(t.Context(), coderRequest())
			if !errors.Is(err, runtime.ErrImageMismatch) || s != nil {
				t.Fatalf("Start = %v, %v; want ErrImageMismatch", s, err)
			}
			wantRefused(t, e, rt, "image-mismatch")
		})
	}
}

func TestLauncher_RefusesInvalidIdentity(t *testing.T) { // RUN-5, SEC-1
	t.Parallel()
	tests := map[string]func(*runtime.Started){
		"empty principal":        func(s *runtime.Started) { s.Principal = "" },
		"principal with a space": func(s *runtime.Started) { s.Principal = "kagent:ns/a b" },
		"principal with newline": func(s *runtime.Started) { s.Principal = "kagent:ns/a\nb" },
		"129-byte principal":     func(s *runtime.Started) { s.Principal = strings.Repeat("a", 129) },
		"over-long id":           func(s *runtime.Started) { s.ID = runtime.SessionID(strings.Repeat("a", 129)) },
		"empty id":               func(s *runtime.Started) { s.ID = "" },
		"bad runtime revision":   func(s *runtime.Started) { s.RuntimeRevision = "rev one" },
		"invalid UTF-8 principal": func(s *runtime.Started) {
			s.Principal = "kagent:\xff\xfe"
		},
		"5 KiB principal": func(s *runtime.Started) { s.Principal = strings.Repeat("p", 5<<10) },
		"invalid UTF-8 image and 5 KiB isolation": func(s *runtime.Started) {
			s.Principal = "bad principal"
			s.Image = "img\xff\xfe"
			s.Isolation = runtime.Isolation(strings.Repeat("i", 5<<10))
		},
		"5 KiB id": func(s *runtime.Started) { s.ID = runtime.SessionID(strings.Repeat("\u202e", 2<<10)) },
	}
	for name, mutate := range tests {
		t.Run(name, func(t *testing.T) {
			t.Parallel()
			e, rt := newOverrideEnv(t, mutate)
			s, err := e.launcher.Start(t.Context(), coderRequest())
			if !errors.Is(err, runtime.ErrInvalidIdentity) || s != nil {
				t.Fatalf("Start = %v, %v; want ErrInvalidIdentity", s, err)
			}
			// The refusal is on a real *audit.Log, so every stored value passed its own validation.
			wantRefused(t, e, rt, "invalid-identity")
			refused := byTarget(e.entries(t), "session-refused")[0]
			for k, v := range refused.Attrs {
				if !utf8.ValidString(v) || len(v) > 256 {
					t.Errorf("attr %s = %q is not bounded valid text", k, v)
				}
			}
		})
	}
}

func TestLauncher_AuditFailureBlocksLaunch(t *testing.T) { // NFR-4
	t.Parallel()
	e := newEnv(t, envOpts{failAudit: 1})
	s, err := e.launcher.Start(t.Context(), coderRequest())
	if !errors.Is(err, errAudit) || s != nil {
		t.Fatalf("Start = %v, %v; want the audit error", s, err)
	}
	if n := len(e.rt.Starts()); n != 0 {
		t.Errorf("runtime started %d times although the admission could not be audited", n)
	}
}

func TestLauncher_DenialAuditFailureStillDenies(t *testing.T) { // NFR-4
	t.Parallel()
	e := newEnv(t, envOpts{failAudit: 1, store: installtest.NewStore()})
	_, err := e.launcher.Start(t.Context(), coderRequest())
	if !errors.Is(err, install.ErrNotAdmitted) || !errors.Is(err, errAudit) {
		t.Fatalf("err = %v, want ErrNotAdmitted joined with the audit error", err)
	}
	if len(e.rt.Starts()) != 0 {
		t.Error("runtime started")
	}
}

func TestLauncher_StartedAuditFailureStopsSession(t *testing.T) { // NFR-4, RUN-2
	t.Parallel()
	check := func(t *testing.T, e *env, s *runtime.Session, err error) {
		t.Helper()
		if !errors.Is(err, errAudit) || s != nil {
			t.Fatalf("Start = %v, %v; want the audit error", s, err)
		}
		if n := len(e.rt.Stops()); n != 1 {
			t.Errorf("Stops = %d, want 1: a session that could not be audited must not keep running", n)
		}
		es := e.entries(t)
		if len(es) != 2 || es[0].Target != "session-admission" || es[0].Outcome != "admitted" {
			t.Fatalf("entries = %v, want the admission and the refusal", es)
		}
		r := es[1]
		if r.Target != "session-refused" || r.Outcome != "denied" || r.Attrs["reason"] != "audit-failure" ||
			r.Attrs["session"] == "" || r.Attrs["role"] != "coder" || r.Attrs["request_id"] != "req-1" ||
			r.Attrs["install_revision"] != installRevision {
			t.Errorf("refusal entry = %+v", r)
		}
	}
	t.Run("append fails", func(t *testing.T) {
		t.Parallel()
		e := newEnv(t, envOpts{failAudit: 2})
		s, err := e.launcher.Start(t.Context(), coderRequest())
		check(t, e, s, err)
	})
	t.Run("caller cancelled during the append", func(t *testing.T) {
		t.Parallel()
		ctx, cancel := context.WithCancel(t.Context())
		defer cancel()
		n := 0
		e := newEnv(t, envOpts{failAudit: 2, wrap: func(next runtime.Auditor) runtime.Auditor {
			return auditorFunc(func(actx context.Context, r audit.Record) (audit.Entry, error) {
				n++
				if n == 2 {
					cancel()
				}
				return next.Append(actx, r)
			})
		}})
		s, err := e.launcher.Start(ctx, coderRequest())
		check(t, e, s, err)
	})
}

func TestLauncher_RuntimeStartFailureIsAudited(t *testing.T) { // RUN-2, NFR-4
	t.Parallel()
	tests := map[string]struct {
		err     error
		target  string
		outcome string
		reason  string
		absent  string
	}{
		"plain error":     {errors.New("scheduler down"), "session-start", "error", "error", "session-refused"},
		"not sandboxed":   {runtime.ErrNotSandboxed, "session-refused", "denied", "not-sandboxed", "session-start"},
		"image mismatch":  {runtime.ErrImageMismatch, "session-refused", "denied", "image-mismatch", "session-start"},
		"bad identity":    {runtime.ErrInvalidIdentity, "session-refused", "denied", "invalid-identity", "session-start"},
		"wrapped refusal": {fmt.Errorf("adapter: %w", runtime.ErrNotSandboxed), "session-refused", "denied", "not-sandboxed", "session-start"},
	}
	for name, tt := range tests {
		t.Run(name, func(t *testing.T) {
			t.Parallel()
			e := newEnv(t, envOpts{rt: &fake.Runtime{StartErr: tt.err}})
			s, err := e.launcher.Start(t.Context(), coderRequest())
			if !errors.Is(err, tt.err) || s != nil {
				t.Fatalf("Start = %v, %v", s, err)
			}
			es := byTarget(e.entries(t), tt.target)
			if len(es) != 1 || es[0].Outcome != tt.outcome || es[0].Attrs["reason"] != tt.reason ||
				es[0].Attrs["role"] != "coder" || es[0].Attrs["install_revision"] != installRevision || es[0].Attrs["request_id"] != "req-1" {
				t.Errorf("%s entries = %v", tt.target, es)
			}
			if n := len(byTarget(e.entries(t), tt.absent)); n != 0 {
				t.Errorf("%d %s entries, want none", n, tt.absent)
			}
		})
	}
}

func TestLauncher_SubjectAcceptsForgeIDs(t *testing.T) { // AGT-6
	t.Parallel()
	for _, repo := range []string{"123456789", "github:99", "acme/widgets"} {
		for _, id := range []string{"I_kwDOAbCd12", "PR_kwDOAbCd12", "MDU6SXNzdWUxMjM0NTY3ODk="} {
			t.Run(repo+"/"+id, func(t *testing.T) {
				t.Parallel()
				e := newEnv(t, envOpts{})
				req := coderRequest()
				req.Subject = audit.Subject{Kind: audit.SubjectIssue, Repo: repo, ID: id}
				if _, err := e.launcher.Start(t.Context(), req); err != nil {
					t.Errorf("Start = %v", err)
				}
			})
		}
	}
	t.Run("256 bytes", func(t *testing.T) {
		t.Parallel()
		e := newEnv(t, envOpts{})
		req := coderRequest()
		req.Subject.ID = strings.Repeat("a", 256)
		if _, err := e.launcher.Start(t.Context(), req); err != nil {
			t.Errorf("Start = %v", err)
		}
	})
}

func TestLauncher_SubjectRejectsMalformedIDs(t *testing.T) { // AGT-6, SEC-1
	t.Parallel()
	bad := map[string]string{
		"empty":         "",
		"space":         "a b",
		"newline":       "a\n",
		"NUL":           "a\x00",
		"non-ASCII":     "caf\u00e9",
		"257 bytes":     strings.Repeat("a", 257),
		"DEL":           "a\x7f",
		"tab":           "a\tb",
		"invalid UTF-8": "a\xff",
	}
	setters := map[string]func(*runtime.StartRequest, string){
		"repo": func(r *runtime.StartRequest, v string) { r.Subject.Repo = v },
		"id":   func(r *runtime.StartRequest, v string) { r.Subject.ID = v },
	}
	for name, v := range bad {
		for field, set := range setters {
			t.Run(field+"/"+name, func(t *testing.T) {
				t.Parallel()
				e := newEnv(t, envOpts{})
				req := coderRequest()
				set(&req, v)
				if s, err := e.launcher.Start(t.Context(), req); !errors.Is(err, runtime.ErrInvalidRequest) || s != nil {
					t.Fatalf("Start = %v, %v; want ErrInvalidRequest", s, err)
				}
				if len(e.rt.Starts()) != 0 || len(e.entries(t)) != 0 {
					t.Error("a rejected subject started a session or was audited")
				}
			})
		}
	}
}

func TestLauncher_RoleMatchesInstallSchema(t *testing.T) { // CON-11
	t.Parallel()
	for name, role := range map[string]string{
		"leading digit": "1coder",
		"65 chars":      "a" + strings.Repeat("b", 64),
	} {
		t.Run(name, func(t *testing.T) {
			t.Parallel()
			e := newEnv(t, envOpts{})
			req := coderRequest()
			req.Role = role
			if s, err := e.launcher.Start(t.Context(), req); !errors.Is(err, runtime.ErrInvalidRequest) || s != nil {
				t.Fatalf("Start = %v, %v; want ErrInvalidRequest", s, err)
			}
			if len(e.rt.Starts()) != 0 || len(e.entries(t)) != 0 {
				t.Error("a rejected role started a session or was audited")
			}
		})
	}
	t.Run("64 chars passes validation", func(t *testing.T) {
		t.Parallel()
		e := newEnv(t, envOpts{})
		req := coderRequest()
		req.Role = "a" + strings.Repeat("b", 63)
		// Validation passes, so the request reaches admission, which denies the unknown role.
		_, err := e.launcher.Start(t.Context(), req)
		if errors.Is(err, runtime.ErrInvalidRequest) {
			t.Fatalf("Start = %v, a 64-char role is valid", err)
		}
		if e.source.Calls() != 1 {
			t.Error("a valid role did not reach the install source")
		}
	})
}

func TestLauncher_InvalidRequest(t *testing.T) {
	t.Parallel()
	valid := coderRequest()
	with := func(f func(*runtime.StartRequest)) runtime.StartRequest {
		r := valid
		f(&r)
		return r
	}
	tests := map[string]runtime.StartRequest{
		"empty request id":      with(func(r *runtime.StartRequest) { r.RequestID = "" }),
		"request id with space": with(func(r *runtime.StartRequest) { r.RequestID = "a b" }),
		"request id newline":    with(func(r *runtime.StartRequest) { r.RequestID = "a\n" }),
		"probe request id":      with(func(r *runtime.StartRequest) { r.RequestID = runtime.ProbeRequestPrefix + "x" }), // RUN-9
		"long request id":       with(func(r *runtime.StartRequest) { r.RequestID = strings.Repeat("a", 129) }),
		"install subject": with(func(r *runtime.StartRequest) {
			r.Subject = audit.Subject{Kind: audit.SubjectInstall, ID: "inst-1"}
		}),
		"empty repo":       with(func(r *runtime.StartRequest) { r.Subject.Repo = "" }),
		"empty subject id": with(func(r *runtime.StartRequest) { r.Subject.ID = "" }),
		"invalid UTF-8 subject": with(func(r *runtime.StartRequest) {
			r.Subject.Repo = "acme/\xff"
		}),
		"invalid UTF-8 role":   with(func(r *runtime.StartRequest) { r.Role = "co\xffder" }),
		"empty role":           with(func(r *runtime.StartRequest) { r.Role = "" }),
		"uppercase role":       with(func(r *runtime.StartRequest) { r.Role = "Coder" }),
		"unknown subject kind": with(func(r *runtime.StartRequest) { r.Subject.Kind = "pr" }),
	}
	for name, req := range tests {
		t.Run(name, func(t *testing.T) {
			t.Parallel()
			e := newEnv(t, envOpts{})
			s, err := e.launcher.Start(t.Context(), req)
			if !errors.Is(err, runtime.ErrInvalidRequest) || s != nil {
				t.Fatalf("Start = %v, %v; want ErrInvalidRequest", s, err)
			}
			if e.source.Calls() != 0 || len(e.rt.Starts()) != 0 || len(e.entries(t)) != 0 {
				t.Error("an invalid request reached the install source, the runtime or the log")
			}
		})
	}
}
