// Copyright 2026 The Lightsout Authors
// SPDX-License-Identifier: Apache-2.0

package holdout

import (
	"math"
	"strings"
	"testing"

	"github.com/elliott-davis/lightsout/internal/forge"
)

func TestSuiteIDValid_RepoFollowsTextRule(t *testing.T) { // NFR-4
	t.Parallel()
	for _, tc := range []struct {
		name string
		repo forge.RepoID
		want bool
	}{
		{"plain", "github:1", true},
		{"256 bytes", forge.RepoID(strings.Repeat("a", 256)), true},
		{"empty", "", false},
		{"257 bytes", forge.RepoID(strings.Repeat("a", 257)), false},
		{"invalid utf-8", "github:1\xff", false},
		{"nul", "a\x00b", false},
		{"newline", "a\nb", false},
		{"del", "a\x7fb", false},
		{"c0 control", "a\x01b", false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			if got := (SuiteID{Repo: tc.repo, Issue: 1}).valid(); got != tc.want {
				t.Errorf("valid() = %v, want %v", got, tc.want)
			}
		})
	}
	for _, issue := range []int{0, math.MaxInt32 + 1} {
		if (SuiteID{Repo: "github:1", Issue: issue}).valid() {
			t.Errorf("issue %d with a good repo is valid", issue)
		}
	}
}

func TestWorkloadValid_RepoAndTemplateVersion(t *testing.T) { // NFR-4
	t.Parallel()
	for _, tc := range []struct {
		name     string
		repo     forge.RepoID
		template string
		want     bool
	}{
		{"valid", "github:1", "", true},
		{"template v1", "github:1", "v1", true},
		{"repo invalid utf-8", "github:1\xff", "", false},
		{"repo empty", "", "", false},
		{"repo control", "a\x01", "", false},
		{"template invalid utf-8", "github:1", "v\xff", false},
		{"template newline", "github:1", "a\nb", false},
		{"template 257 bytes", "github:1", strings.Repeat("v", 257), false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			w := Workload{Role: RoleQE, Repo: tc.repo, Principal: "p", Session: "s", TemplateVersion: tc.template}
			if got := w.valid(); got != tc.want {
				t.Errorf("valid() = %v, want %v", got, tc.want)
			}
		})
	}
}
