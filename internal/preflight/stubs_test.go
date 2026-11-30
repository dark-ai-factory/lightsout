// Copyright 2026 The Lightsout Authors
// SPDX-License-Identifier: Apache-2.0

package preflight_test

import (
	"context"
	"errors"
	"os"
	"path/filepath"
	"slices"
	"sync"
	"testing"
	"time"

	"github.com/elliott-davis/lightsout/internal/catalog/catalogtest"

	"github.com/elliott-davis/lightsout/internal/harness/harnesstest"

	"github.com/elliott-davis/lightsout/internal/audit"
	"github.com/elliott-davis/lightsout/internal/deployment"
	"github.com/elliott-davis/lightsout/internal/deployment/deploymenttest"
	"github.com/elliott-davis/lightsout/internal/install"
	"github.com/elliott-davis/lightsout/internal/preflight"
	"github.com/elliott-davis/lightsout/internal/runtime"
	"github.com/elliott-davis/lightsout/internal/runtime/fake"
)

var (
	_ preflight.Prober = (*runtime.Launcher)(nil)
	_ preflight.Prober = (*stubProber)(nil)
)

func installYAML(t *testing.T) []byte {
	t.Helper()
	data, err := os.ReadFile(filepath.Join("..", "install", "testdata", "valid.yaml"))
	if err != nil {
		t.Fatal(err)
	}
	return data
}

// stubCluster is a healthy cluster until a test changes it.
type stubCluster struct {
	mu          sync.Mutex
	calls       int
	version     deployment.Version
	versionErr  error
	served      map[string][]string // by group + "/" + version
	servedErr   map[string]error
	handlers    map[string]string // by RuntimeClass name; absent means not found
	handlerErr  error
	kvm         map[string]bool // by namespace + "/" + pool + "/" + RuntimeClass name
	kvmErr      error
	identityErr error
	kvmCalls    []string // every KVMAvailable call
	identityNS  []string // the namespaces IdentityIssuance was called with
}

func newCluster() *stubCluster {
	return &stubCluster{
		version:   deployment.Version{Major: 1, Minor: 32},
		served:    map[string][]string{"kagent.dev/v1alpha3": {"agents", "harnesses"}, "/v1": {"pods", "serviceaccounts/token"}},
		servedErr: map[string]error{},
		handlers:  map[string]string{"gvisor": "runsc", "kata-fc": "kata-fc"},
		kvm:       map[string]bool{"agents/agents/kata-fc": true},
	}
}

func (c *stubCluster) count() { c.mu.Lock(); c.calls++; c.mu.Unlock() }

func (c *stubCluster) Calls() int { c.mu.Lock(); defer c.mu.Unlock(); return c.calls }

func (c *stubCluster) ServerVersion(context.Context) (deployment.Version, error) {
	c.count()
	return c.version, c.versionErr
}

func (c *stubCluster) ServedResources(_ context.Context, group, version string) ([]string, error) {
	c.count()
	key := group + "/" + version
	if err := c.servedErr[key]; err != nil {
		return nil, err
	}
	res, ok := c.served[key]
	if !ok {
		return nil, preflight.ErrNotFound
	}
	return res, nil
}

func (c *stubCluster) RuntimeClassHandler(_ context.Context, name string) (string, error) {
	c.count()
	if c.handlerErr != nil {
		return "", c.handlerErr
	}
	h, ok := c.handlers[name]
	if !ok {
		return "", preflight.ErrNotFound
	}
	return h, nil
}

func (c *stubCluster) KVMAvailable(_ context.Context, namespace, pool, rc string) (bool, error) {
	c.count()
	c.mu.Lock()
	c.kvmCalls = append(c.kvmCalls, namespace+"/"+pool+"/"+rc)
	c.mu.Unlock()
	return c.kvm[namespace+"/"+pool+"/"+rc], c.kvmErr
}

// KVMCalls returns the namespace/pool/RuntimeClass of every KVMAvailable call.
func (c *stubCluster) KVMCalls() []string {
	c.mu.Lock()
	defer c.mu.Unlock()
	return slices.Clone(c.kvmCalls)
}

func (c *stubCluster) IdentityIssuance(_ context.Context, namespace string) error {
	c.count()
	c.mu.Lock()
	c.identityNS = append(c.identityNS, namespace)
	c.mu.Unlock()
	return c.identityErr
}

func (c *stubCluster) IdentityNamespaces() []string {
	c.mu.Lock()
	defer c.mu.Unlock()
	return append([]string(nil), c.identityNS...)
}

// stubPlacements places every role in the same pool unless a test says otherwise.
type stubPlacements struct {
	def  runtime.Placement
	by   map[string]runtime.Placement
	errs map[string]error
}

func newPlacements() *stubPlacements {
	return &stubPlacements{
		def: runtime.Placement{Namespace: "agents", Pool: "agents", Classes: []runtime.PlacementClass{
			{Name: "gvisor", RuntimeClassName: "gvisor"}, {Name: "microvm", RuntimeClassName: "kata-fc"},
		}},
		by: map[string]runtime.Placement{}, errs: map[string]error{},
	}
}

func (p *stubPlacements) Placement(_ context.Context, role string) (runtime.Placement, error) {
	if err := p.errs[role]; err != nil {
		return runtime.Placement{}, err
	}
	if pl, ok := p.by[role]; ok {
		return pl, nil
	}
	return p.def, nil
}

// stubProber answers a probe with what a healthy launch reports, unless tweak changes it.
type stubProber struct {
	cfg   *install.Config
	mu    sync.Mutex
	reqs  []runtime.ProbeRequest
	tweak func(role string, res *runtime.ProbeResult) error
}

func (p *stubProber) Probe(_ context.Context, req runtime.ProbeRequest) (runtime.ProbeResult, error) {
	p.mu.Lock()
	p.reqs = append(p.reqs, req)
	p.mu.Unlock()
	profile, _ := p.cfg.Role(req.Role)
	res := runtime.ProbeResult{
		Session: runtime.SessionID("s-" + req.Role), Principal: "stub:" + req.Role, Isolation: runtime.IsolationGVisor,
		InstallRevision: p.cfg.Revision(), TupleDigest: profile.TupleDigest(),
	}
	if p.tweak != nil {
		if err := p.tweak(req.Role, &res); err != nil {
			return res, err
		}
	}
	return res, nil
}

func (p *stubProber) Calls() int { p.mu.Lock(); defer p.mu.Unlock(); return len(p.reqs) }

// setup is one preflight run's world.
type setup struct {
	b       deploymenttest.Bundle
	cfg     *install.Config
	cluster *stubCluster
	pl      *stubPlacements
	prober  *stubProber
}

func newSetup(t *testing.T, opts ...deploymenttest.Option) *setup {
	t.Helper()
	b := deploymenttest.NewBundle(t, installYAML(t), opts...)
	return &setup{b: b, cfg: b.Config, cluster: newCluster(), pl: newPlacements(), prober: &stubProber{cfg: b.Config}}
}

func (s *setup) input(t *testing.T) preflight.Input {
	t.Helper()
	m, q := s.b.Open(t)
	in := preflight.Input{Install: s.cfg, Mirror: m, Qualifications: q, Cluster: s.cluster, Placements: s.pl, RunID: "run-1"}
	if s.prober != nil {
		s.prober.cfg = s.cfg
		in.Prober = s.prober
	}
	return in
}

func (s *setup) run(t *testing.T) preflight.Report {
	t.Helper()
	rep, err := preflight.Run(t.Context(), s.input(t))
	if err != nil {
		t.Fatalf("Run: %v", err)
	}
	return rep
}

// check returns the check called name.
func check(rep preflight.Report, name string) (preflight.Check, bool) {
	for _, c := range rep.Checks {
		if c.Name == name {
			return c, true
		}
	}
	return preflight.Check{}, false
}

func wantFail(t *testing.T, rep preflight.Report, name, reason string) preflight.Check {
	t.Helper()
	c, ok := check(rep, name)
	if !ok {
		t.Fatalf("no check %q in:\n%s", name, text(rep))
	}
	if c.Status != preflight.StatusFail || c.Reason != reason {
		t.Fatalf("check %q = %s %q (%s), want fail %q\n%s", name, c.Status, c.Reason, c.Detail, reason, text(rep))
	}
	if rep.OK() {
		t.Error("a report with a failed check is OK")
	}
	return c
}

func text(rep preflight.Report) string {
	var b stringsBuilder
	_ = rep.WriteText(&b)
	return b.String()
}

type stringsBuilder struct{ buf []byte }

func (b *stringsBuilder) Write(p []byte) (int, error) {
	b.buf = append(b.buf, p...)
	return len(p), nil
}
func (b *stringsBuilder) String() string { return string(b.buf) }

// realLauncher builds a launcher over the fake runtime for the setup's bundle, with a real audit log.
func realLauncher(t *testing.T, s *setup, rt *fake.Runtime) *runtime.Launcher {
	t.Helper()
	_, q := s.b.Open(t)
	now := time.Date(2026, 11, 25, 12, 0, 0, 0, time.UTC)
	log, err := audit.New(audit.NewMemory(), func() time.Time { return now })
	if err != nil {
		t.Fatal(err)
	}
	l, err := runtime.NewLauncher(runtime.Config{
		Templates: catalogtest.Source(t),
		Runtime:   rt, Install: staticSource{s.cfg}, Qualifications: q, Audit: log,
		Identity: "spiffe://factory/launcher", BuildVersion: "test-1", Harness: harnesstest.Sandbox(t),
	})
	if err != nil {
		t.Fatal(err)
	}
	return l
}

type staticSource struct{ cfg *install.Config }

func (s staticSource) Current(context.Context) (*install.Config, error) { return s.cfg, nil }

var errBoom = errors.New("boom")
