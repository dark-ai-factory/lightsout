// Copyright 2026 The Lightsout Authors
// SPDX-License-Identifier: Apache-2.0

package runtime_test

import (
	"context"
	"errors"
	"os"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/elliott-davis/lightsout/internal/catalog"
	"github.com/elliott-davis/lightsout/internal/catalog/catalogtest"

	"github.com/elliott-davis/lightsout/internal/harness/harnesstest"

	"github.com/elliott-davis/lightsout/internal/audit"
	"github.com/elliott-davis/lightsout/internal/harness"
	"github.com/elliott-davis/lightsout/internal/install"
	"github.com/elliott-davis/lightsout/internal/install/installtest"
	"github.com/elliott-davis/lightsout/internal/runtime"
	"github.com/elliott-davis/lightsout/internal/runtime/fake"
)

const (
	installRevision = "9f9f9f9f9f9f9f9f9f9f9f9f9f9f9f9f9f9f9f9f"
	identity        = "spiffe://factory/launcher"
	buildVersion    = "factory-test-1"
)

var fixtureRoles = []string{"coder", "pr-reviewer", "security-reviewer", "payments-specialist"}

// loadConfig loads the install fixture with an install revision.
func loadConfig(t *testing.T) *install.Config {
	t.Helper()
	data, err := os.ReadFile("../install/testdata/valid.yaml")
	if err != nil {
		t.Fatal(err)
	}
	cfg, err := install.Parse(data)
	if err != nil {
		t.Fatal(err)
	}
	cfg, err = cfg.WithRevision(installRevision)
	if err != nil {
		t.Fatal(err)
	}
	return cfg
}

// genuineStore holds the signed pass record of every fixture role.
func genuineStore(t *testing.T, cfg *install.Config) *installtest.Store {
	t.Helper()
	signer := installtest.NewSigner("q1", "fixture")
	store := installtest.NewStore()
	for _, name := range fixtureRoles {
		r, ok := cfg.Role(name)
		if !ok {
			t.Fatalf("fixture lacks role %s", name)
		}
		data, _ := installtest.Encode(signer.Record(r.TupleDigest(), install.ResultPass))
		store.Put(data)
	}
	return store
}

// staticSource is an InstallSource that returns one config.
type staticSource struct {
	cfg *install.Config
	err error

	mu    sync.Mutex
	calls int
}

func (s *staticSource) Current(context.Context) (*install.Config, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.calls++
	return s.cfg, s.err
}

func (s *staticSource) Calls() int {
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.calls
}

func newLog(t *testing.T) *audit.Log {
	t.Helper()
	now := time.Date(2026, 11, 25, 12, 0, 0, 0, time.UTC)
	log, err := audit.New(audit.NewMemory(), func() time.Time { return now })
	if err != nil {
		t.Fatal(err)
	}
	return log
}

// failingAuditor appends to log, except that the nth append (1-based) fails. An n of 0 never fails.
type failingAuditor struct {
	log *audit.Log
	n   int

	mu    sync.Mutex
	count int
}

var errAudit = errors.New("audit store is down")

func (a *failingAuditor) Append(ctx context.Context, r audit.Record) (audit.Entry, error) {
	a.mu.Lock()
	a.count++
	fail := a.count == a.n
	a.mu.Unlock()
	if fail {
		return audit.Entry{}, errAudit
	}
	return a.log.Append(ctx, r)
}

// env is a launcher with everything a test needs to look at.
type env struct {
	cfg      *install.Config
	rt       *fake.Runtime
	log      *audit.Log
	source   *staticSource
	launcher *runtime.Launcher
	sandbox  harness.Sandbox
}

type envOpts struct {
	rt        *fake.Runtime
	store     install.QualificationStore
	failAudit int
	cfg       *install.Config
	detach    time.Duration
	// wrap, if set, wraps the log's auditor (after failAudit).
	wrap func(runtime.Auditor) runtime.Auditor
	// templates, if set, replaces the catalog as the launcher's template source.
	templates catalog.Source
}

func newEnv(t *testing.T, o envOpts) *env {
	t.Helper()
	cfg := o.cfg
	if cfg == nil {
		cfg = loadConfig(t)
	}
	rt := o.rt
	if rt == nil {
		rt = &fake.Runtime{}
	}
	store := o.store
	if store == nil {
		store = genuineStore(t, loadConfig(t))
	}
	log := newLog(t)
	src := &staticSource{cfg: cfg}
	var aud runtime.Auditor = &failingAuditor{log: log, n: o.failAudit}
	if o.wrap != nil {
		aud = o.wrap(aud)
	}
	sb := harnesstest.Sandbox(t)
	templates := o.templates
	if templates == nil {
		templates = catalogtest.Source(t)
	}
	l, err := runtime.NewLauncher(runtime.Config{
		Templates:      templates,
		Runtime:        rt,
		Install:        src,
		Qualifications: store,
		Audit:          aud,
		Identity:       identity,
		BuildVersion:   buildVersion,
		Harness:        sb,
		DetachTimeout:  o.detach,
	})
	if err != nil {
		t.Fatal(err)
	}
	return &env{cfg: cfg, rt: rt, log: log, source: src, launcher: l, sandbox: sb}
}

func (e *env) entries(t *testing.T) []audit.Entry {
	t.Helper()
	es, err := e.log.Read(t.Context(), 1, 1000)
	if err != nil {
		t.Fatal(err)
	}
	return es
}

// entriesAfter returns the entries after seq.
func (e *env) entriesAfter(t *testing.T, seq uint64) []audit.Entry {
	t.Helper()
	es, err := e.log.Read(t.Context(), seq+1, 1000)
	if err != nil {
		t.Fatal(err)
	}
	return es
}

func (e *env) head(t *testing.T) uint64 {
	t.Helper()
	h, err := e.log.Head(t.Context())
	if err != nil {
		t.Fatal(err)
	}
	return h.Seq
}

// byTarget returns the entries whose target is target.
func byTarget(es []audit.Entry, target string) []audit.Entry {
	var out []audit.Entry
	for i := range es {
		if es[i].Target == target {
			out = append(out, es[i])
		}
	}
	return out
}

var (
	issueSubject  = audit.Subject{Kind: audit.SubjectIssue, Repo: "123456789", ID: "I_kwDOAbCd12"}
	changeSubject = audit.Subject{Kind: audit.SubjectChange, Repo: "123456789", ID: "PR_kwDOAbCd12"}
)

func coderRequest() runtime.StartRequest {
	return runtime.StartRequest{RequestID: "req-1", Role: "coder", Subject: issueSubject, Task: harnesstest.TaskPtr()}
}

// startCoder starts a coder session on the issue.
func (e *env) startCoder(t *testing.T) *runtime.Session {
	t.Helper()
	s, err := e.launcher.Start(t.Context(), coderRequest())
	if err != nil {
		t.Fatalf("Start: %v", err)
	}
	return s
}

// auditorFunc adapts a function to runtime.Auditor.
type auditorFunc func(context.Context, audit.Record) (audit.Entry, error)

func (f auditorFunc) Append(ctx context.Context, r audit.Record) (audit.Entry, error) {
	return f(ctx, r)
}

// harnessAttrs are the harness attributes the launcher puts on the admission and start entries for a bundle.
func harnessAttrs(b *harness.Bundle) map[string]string {
	return map[string]string{
		"harness":              b.Harness + "@" + b.Version,
		"harness_policy":       b.PolicyDigest,
		"harness_bundle":       b.Digest(),
		"harness_instructions": b.InstructionsDigest,
	}
}

func mustReadInstall(t *testing.T) []byte {
	t.Helper()
	data, err := os.ReadFile("../install/testdata/valid.yaml")
	if err != nil {
		t.Fatal(err)
	}
	return data
}

// replaceFirst replaces the first occurrence of old, which must exist.
func replaceFirst(t *testing.T, data []byte, old, repl string) []byte {
	t.Helper()
	s := string(data)
	if !strings.Contains(s, old) {
		t.Fatalf("fixture lacks %q", old)
	}
	return []byte(strings.Replace(s, old, repl, 1))
}

// pinRoleTemplate rewrites the template digest in role's own block of doc to digest. The accepted suites are left
// alone, and a test that signs records (see resigned) gets them rewritten.
func pinRoleTemplate(t *testing.T, doc []byte, role, digest string) []byte {
	t.Helper()
	text := string(doc)
	start := strings.Index(text, "\n  "+role+":\n")
	if start < 0 {
		t.Fatalf("fixture lacks role %s", role)
	}
	const marker = `template: { digest: "`
	i := strings.Index(text[start:], marker)
	if i < 0 {
		t.Fatalf("role %s has no template digest", role)
	}
	i += start + len(marker)
	return []byte(text[:i] + digest + text[i+len("sha256:")+64:])
}

// templateOf returns the catalog template called name.
func templateOf(t *testing.T, name string) catalog.Template {
	t.Helper()
	cat, err := catalog.New()
	if err != nil {
		t.Fatal(err)
	}
	tmpl, ok := cat.ByName(name)
	if !ok {
		t.Fatalf("catalog has no template %s", name)
	}
	return tmpl
}

// coderTemplate returns the digest of the coder template the fixture pins.
func coderTemplate(t *testing.T) string {
	t.Helper()
	return templateOf(t, "coder").Digest()
}
