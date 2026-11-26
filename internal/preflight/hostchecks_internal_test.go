// Copyright 2026 The Lightsout Authors
// SPDX-License-Identifier: Apache-2.0

package preflight

import (
	"context"
	"strings"
	"testing"

	"github.com/elliott-davis/lightsout/internal/deployment"
)

// hostCluster answers RuntimeClassHandler and KVMAvailable with fixed values.
type hostCluster struct {
	handler string
	kvm     bool
}

func (hostCluster) ServerVersion(context.Context) (deployment.Version, error) {
	return deployment.Version{}, nil
}

func (hostCluster) ServedResources(context.Context, string, string) ([]string, error) {
	return nil, nil
}

func (c hostCluster) RuntimeClassHandler(context.Context, string) (string, error) {
	return c.handler, nil
}

func (c hostCluster) KVMAvailable(context.Context, string, string, string) (bool, error) {
	return c.kvm, nil
}
func (hostCluster) IdentityIssuance(context.Context, string) error { return nil }

func findCheck(r Report, name string) (Check, bool) {
	for _, c := range r.Checks {
		if c.Name == name {
			return c, true
		}
	}
	return Check{}, false
}

// The parser refuses two classes on one RuntimeClass, but hostChecks must not depend on it: a pool order must not hide
// the class whose handler is not a sandbox of its name.
func TestHostChecks_SharedRuntimeClassChecksEveryClassHandler(t *testing.T) { // RUN-2, SEC-11
	t.Parallel()
	gvisor := inUse{"agents", "agents", deployment.SandboxClass{Name: deployment.ClassGVisor, RuntimeClassName: "sbx", Handler: "runsc"}}
	microvm := inUse{"agents", "agents", deployment.SandboxClass{Name: deployment.ClassMicroVM, RuntimeClassName: "sbx", Handler: "kata-fc", RequiresKVM: true}}
	for name, used := range map[string][]inUse{"gvisor first": {gvisor, microvm}, "microvm first": {microvm, gvisor}} {
		t.Run(name, func(t *testing.T) {
			t.Parallel()
			b := newBuilder()
			if err := hostChecks(t.Context(), b, hostCluster{handler: "runsc", kvm: true}, used); err != nil {
				t.Fatal(err)
			}
			c, ok := findCheck(b.report(), "runtime-class:sbx")
			if !ok || c.Status != StatusFail || c.Reason != "unsafe-sandbox" {
				t.Errorf("runtime-class:sbx = %+v, want fail unsafe-sandbox", c)
			}
		})
	}
}

func TestHostChecks_MicroVMAlwaysNeedsKVM(t *testing.T) { // RUN-2
	t.Parallel()
	// A manifest cannot opt the microvm class out of the KVM check (the parser refuses it, but the check must hold).
	used := []inUse{{"agents", "agents", deployment.SandboxClass{Name: deployment.ClassMicroVM, RuntimeClassName: "kata-fc", Handler: "kata-fc", RequiresKVM: false}}}
	b := newBuilder()
	if err := hostChecks(t.Context(), b, hostCluster{handler: "kata-fc", kvm: false}, used); err != nil {
		t.Fatal(err)
	}
	c, ok := findCheck(b.report(), "kvm:agents/agents/kata-fc")
	if !ok || c.Status != StatusFail || c.Reason != "unavailable" {
		t.Errorf("kvm:agents/agents/kata-fc = %+v, want fail unavailable", c)
	}
}

type countingCluster struct {
	hostCluster
	kvmCalls int
}

func (c *countingCluster) KVMAvailable(ctx context.Context, ns, pool, rc string) (bool, error) {
	c.kvmCalls++
	return c.hostCluster.KVMAvailable(ctx, ns, pool, rc)
}

func TestHostChecks_InvalidPoolOrNamespaceIsNotAsked(t *testing.T) { // SEC-1
	t.Parallel()
	cls := deployment.SandboxClass{Name: deployment.ClassMicroVM, RuntimeClassName: "kata-fc", Handler: "kata-fc", RequiresKVM: true}
	for _, u := range []inUse{{"agents", "../x", cls}, {"agents", "", cls}, {"../x", "agents", cls}, {"", "agents", cls}} {
		cluster := &countingCluster{hostCluster: hostCluster{handler: "kata-fc", kvm: true}}
		b := newBuilder()
		if err := hostChecks(t.Context(), b, cluster, []inUse{u}); err != nil {
			t.Fatal(err)
		}
		if cluster.kvmCalls != 0 {
			t.Errorf("%+v: KVMAvailable was called", u)
		}
		failed := false
		for _, c := range b.report().Checks {
			if strings.HasPrefix(c.Name, "kvm:") {
				if c.Status == StatusPass {
					t.Errorf("%+v: %+v passed", u, c)
				}
				failed = failed || (c.Status == StatusFail && c.Reason == "invalid-pool")
			}
		}
		if !failed {
			t.Errorf("%+v: no kvm check failed with invalid-pool", u)
		}
	}
}
