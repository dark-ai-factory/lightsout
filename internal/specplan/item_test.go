// Copyright 2026 The Lightsout Authors
// SPDX-License-Identifier: Apache-2.0

package specplan_test

import (
	"testing"

	"github.com/elliott-davis/lightsout/internal/specplan"
)

func TestPlan_ExpandOf(t *testing.T) { // PIP-9, SEC-11
	t.Parallel()
	mig := func(id, phase string) *specplan.Declared {
		return &specplan.Declared{Migration: &specplan.Migration{ID: id, Phase: phase}}
	}
	pr := func(id string, d *specplan.Declared) specplan.PR { return specplan.PR{ID: id, NonSwitchable: d} }
	tests := []struct {
		name   string
		prs    []specplan.PR
		of     string
		want   string
		wantOK bool
	}{
		{"unique", []specplan.PR{pr("a", mig("m1", "expand")), pr("b", mig("m1", "contract"))}, "b", "a", true},
		{"none", []specplan.PR{pr("a", nil), pr("b", mig("m1", "contract"))}, "b", "", false},
		{"duplicate expands", []specplan.PR{
			pr("a", mig("m1", "expand")), pr("c", mig("m1", "expand")), pr("b", mig("m1", "contract")),
		}, "b", "", false},
		{"expand of another migration", []specplan.PR{pr("a", mig("m2", "expand")), pr("b", mig("m1", "contract"))}, "b", "", false},
		{"the PR itself", []specplan.PR{pr("b", mig("m1", "contract"))}, "b", "", false},
		{"a non-contract PR", []specplan.PR{pr("a", mig("m1", "expand")), pr("b", mig("m1", "contract"))}, "a", "", false},
		{"no migration", []specplan.PR{pr("a", mig("m1", "expand")), pr("b", &specplan.Declared{})}, "b", "", false},
		{"unknown PR", []specplan.PR{pr("a", mig("m1", "expand"))}, "zz", "", false},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			t.Parallel()
			p := &specplan.Plan{PRs: tt.prs}
			got, ok := p.ExpandOf(tt.of)
			if got != tt.want || ok != tt.wantOK {
				t.Errorf("ExpandOf(%q) = %q, %v; want %q, %v", tt.of, got, ok, tt.want, tt.wantOK)
			}
		})
	}
}
