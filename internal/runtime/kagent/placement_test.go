// Copyright 2026 The Lightsout Authors
// SPDX-License-Identifier: Apache-2.0

package kagent

import (
	"errors"
	"testing"

	"github.com/google/go-cmp/cmp"

	"github.com/elliott-davis/lightsout/internal/runtime"
)

func TestAdapter_Placement_ReadsRuntimeClassNames(t *testing.T) { // RUN-2
	t.Parallel()
	f := newFake()
	f.w.rawPool = `{"metadata":{"resourceVersion":"1"},"spec":{"sandboxClasses":[{"name":"gvisor","runtimeClassName":"runc"},{"name":"microvm","runtimeClassName":"kata-fc"}]}}`
	got, err := newAdapter(t, f).Placement(t.Context(), "coder")
	if err != nil {
		t.Fatalf("Placement: %v", err)
	}
	want := runtime.Placement{
		Namespace: testNS, Pool: "pool-a",
		Classes: []runtime.PlacementClass{{Name: "gvisor", RuntimeClassName: "runc"}, {Name: "microvm", RuntimeClassName: "kata-fc"}},
	}
	if diff := cmp.Diff(want, got); diff != "" {
		t.Errorf("placement (-want +got):\n%s", diff)
	}
	if f.numCreates() != 0 {
		t.Error("Placement created a session")
	}
}

func TestAdapter_Placement_JudgesNothing(t *testing.T) { // RUN-2
	t.Parallel()
	f := newFake()
	f.w.rawPool = `{"metadata":{"resourceVersion":"1"},"spec":{"sandboxClasses":[]}}`
	f.w.image = "registry.internal/other@sha256:" + "9999999999999999999999999999999999999999999999999999999999999999"
	got, err := newAdapter(t, f).Placement(t.Context(), "coder")
	if err != nil {
		t.Fatalf("Placement: %v", err)
	}
	if len(got.Classes) != 0 || got.Pool != "pool-a" {
		t.Errorf("placement = %+v: an empty class list and another image are reported, not refused", got)
	}
}

func TestAdapter_Placement_UnknownRole(t *testing.T) {
	t.Parallel()
	f := newFake()
	_, err := newAdapter(t, f).Placement(t.Context(), "ghost")
	if !errors.Is(err, ErrUnknownRole) {
		t.Fatalf("Placement = %v, want ErrUnknownRole", err)
	}
	if f.getAgents != 0 {
		t.Error("an unknown role reached the API")
	}
}

func TestAdapter_Placement_CrossNamespaceRefused(t *testing.T) { // SEC-1
	t.Parallel()
	tests := map[string]func(w *world){
		"agent harnessRef": func(w *world) {
			w.rawAgent = `{"metadata":{"uid":"` + testUID + `","resourceVersion":"1"},"spec":{"harnessRef":{"name":"coder-harness","namespace":"other"}}}`
		},
		"harness workerPoolRef": func(w *world) {
			w.rawHarness = `{"metadata":{"resourceVersion":"1"},"spec":{"substrate":{"workerPoolRef":{"name":"pool-a","namespace":"other"}}}}`
		},
		"pool without resourceVersion": func(w *world) { w.rawPool = `{"spec":{"sandboxClasses":[{"name":"gvisor"}]}}` },
	}
	for name, mutate := range tests {
		t.Run(name, func(t *testing.T) {
			t.Parallel()
			f := newFake()
			mutate(&f.w)
			if _, err := newAdapter(t, f).Placement(t.Context(), "coder"); err == nil {
				t.Error("Placement succeeded")
			}
		})
	}
}
