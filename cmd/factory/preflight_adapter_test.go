// Copyright 2026 The Lightsout Authors
// SPDX-License-Identifier: Apache-2.0

package main

import (
	"context"
	"errors"
	"sync/atomic"
	"testing"

	"github.com/elliott-davis/lightsout/internal/deployment"
	"github.com/elliott-davis/lightsout/internal/preflight"
	"github.com/elliott-davis/lightsout/internal/runtime"
	"github.com/elliott-davis/lightsout/internal/runtime/kagent"
)

// The kagent adapter satisfies preflight.Placements structurally; preflight does not import it.
var _ preflight.Placements = (*kagent.Adapter)(nil)

// poolAPI is a kagent whose every Agent runs on one Harness and one WorkerPool, and which cannot create sessions.
type poolAPI struct {
	pool string
}

var errNoSessions = errors.New("the test kagent starts no sessions")

func (poolAPI) CreateSession(context.Context, kagent.CreateSessionRequest) (kagent.Session, error) {
	return kagent.Session{}, errNoSessions
}
func (poolAPI) DeleteSession(context.Context, kagent.DeleteSessionRequest) error { return nil }
func (poolAPI) ResolveAgentIdentity(context.Context, string) (kagent.ResolvedIdentity, error) {
	return kagent.ResolvedIdentity{}, errNoSessions
}

func (poolAPI) GetAgent(_ context.Context, ref kagent.ResourceReference) (kagent.Agent, error) {
	doc := `{"metadata":{"uid":"0b7f3a52-1c1e-4a55-9a43-0c6f2b9d1e11","resourceVersion":"1"},"spec":{"harnessRef":{"name":"h"}}}`
	return kagent.Agent{Ref: ref, Resource: kagent.StructuredObject{Value: []byte(doc)}}, nil
}

func (poolAPI) ListHarnesses(_ context.Context, ns string) ([]kagent.Harness, error) {
	doc := `{"metadata":{"resourceVersion":"1"},"spec":{"substrate":{"workerPoolRef":{"name":"agents"}}}}`
	return []kagent.Harness{{Ref: kagent.ResourceReference{Namespace: ns, Name: "h"}, Resource: kagent.StructuredObject{Value: []byte(doc)}}}, nil
}

func (p poolAPI) ListWorkerPools(_ context.Context, ns string) ([]kagent.WorkerPool, error) {
	return []kagent.WorkerPool{{Ref: kagent.ResourceReference{Namespace: ns, Name: "agents"}, Resource: kagent.StructuredObject{Value: []byte(p.pool)}}}, nil
}

func (poolAPI) StageHarness(context.Context, kagent.StageHarnessRequest) error { return errNoSessions }

func (poolAPI) StreamEvents(context.Context, string) (kagent.WireStream, error) {
	return nil, errNoSessions
}

type healthyCluster struct{}

func (healthyCluster) ServerVersion(context.Context) (deployment.Version, error) {
	return deployment.Version{Major: 1, Minor: 32}, nil
}

func (healthyCluster) ServedResources(_ context.Context, group, _ string) ([]string, error) {
	if group == "" {
		return []string{"serviceaccounts/token"}, nil
	}
	return []string{"agents"}, nil
}

func (healthyCluster) RuntimeClassHandler(_ context.Context, name string) (string, error) {
	if name == "gvisor" {
		return "runsc", nil
	}
	return "kata-fc", nil
}

func (healthyCluster) KVMAvailable(context.Context, string, string, string) (bool, error) {
	return true, nil
}
func (healthyCluster) IdentityIssuance(context.Context, string) error { return nil }

type countingProber struct{ n atomic.Int64 }

func (p *countingProber) Probe(context.Context, runtime.ProbeRequest) (runtime.ProbeResult, error) {
	p.n.Add(1)
	return runtime.ProbeResult{}, errNoSessions
}

func TestPreflight_MislabelledClassThroughAdapter(t *testing.T) { // RUN-2, RUN-9, #99 sandbox-class-by-name
	t.Parallel()
	b := newBundle(t)
	agents := map[string]string{}
	for _, role := range b.Config.Roles() {
		agents[role] = role
	}
	pool := `{"metadata":{"resourceVersion":"1"},"spec":{"sandboxClasses":[{"name":"gvisor","runtimeClassName":"runc"}]}}`
	adapter, err := kagent.New(poolAPI{pool: pool}, kagent.Config{Namespace: "agents", Agents: agents})
	if err != nil {
		t.Fatal(err)
	}
	mirror, quals := b.Open(t)
	prober := &countingProber{}
	rep, err := preflight.Run(t.Context(), preflight.Input{
		Install: b.Config, Mirror: mirror, Qualifications: quals, Cluster: healthyCluster{},
		Placements: adapter, Prober: prober, RunID: "run-1",
	})
	if err != nil {
		t.Fatal(err)
	}
	var found bool
	for _, c := range rep.Checks {
		if c.Name == "sandbox-class:agents/agents/gvisor" {
			found = true
			if c.Status != preflight.StatusFail || c.Reason != "mislabelled" {
				t.Errorf("check = %+v, want fail mislabelled", c)
			}
		}
	}
	if !found || rep.OK() {
		t.Errorf("report:\n%v", rep.Checks)
	}
	if prober.n.Load() != 0 {
		t.Error("a session started on a mislabelled sandbox class")
	}
}
