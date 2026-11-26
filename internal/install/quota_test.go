// Copyright 2026 The Lightsout Authors
// SPDX-License-Identifier: Apache-2.0

package install_test

import (
	"strings"
	"testing"

	"github.com/google/go-cmp/cmp"

	"github.com/elliott-davis/lightsout/internal/install"
)

const teamLine = `teams: [{ teamId: "github:team:9876", agentSessions: 4, ciRuns: 8 }]`

func TestParse_QuotaTeamRepos(t *testing.T) { // COST-2
	t.Parallel()
	withRepos := func(t *testing.T, repos string) string {
		t.Helper()
		return replaceOnce(t, validYAML(t), teamLine,
			`teams: [{ teamId: "github:team:9876", agentSessions: 4, ciRuns: 8, repos: `+repos+` }]`)
	}
	t.Run("round-trip", func(t *testing.T) {
		t.Parallel()
		cfg := mustParse(t, withRepos(t, `["123456789", "42"]`))
		got := cfg.Quotas().Teams[0].Repos
		if diff := cmp.Diff([]string{"123456789", "42"}, got); diff != "" {
			t.Fatalf("repos (-want +got):\n%s", diff)
		}
	})
	t.Run("cross-team duplicate", func(t *testing.T) {
		t.Parallel()
		doc := replaceOnce(t, validYAML(t), teamLine,
			`teams: [{ teamId: "github:team:9876", agentSessions: 4, ciRuns: 8, repos: ["7"] }, { teamId: "github:team:1", agentSessions: 1, ciRuns: 1, repos: ["7"] }]`)
		wantProblem(t, doc, install.CodeDuplicate, "/quotas/teams/1/repos/0")
	})
	t.Run("same-team duplicate", func(t *testing.T) {
		t.Parallel()
		// uniqueItems in the schema refuses it, at the repos array.
		wantProblem(t, withRepos(t, `["7", "7"]`), install.CodeSchema, "/quotas/teams/0/repos")
	})
	// On a forge that is not GitHub the schema's own pattern (printable ASCII without spaces) refuses the ID first, so
	// validate.go's printableASCII is unreachable through Parse and TestPrintableASCII covers it directly.
	nonGitHub := func(t *testing.T, repo string) string {
		t.Helper()
		doc := strings.ReplaceAll(withRepos(t, `["`+repo+`"]`), "forge: github", "forge: gitlab")
		if !strings.Contains(doc, "forge: gitlab") {
			t.Fatal("fixture has no forge to swap")
		}
		return doc
	}
	t.Run("non-github repo id with a space", func(t *testing.T) {
		t.Parallel()
		wantProblem(t, nonGitHub(t, "a b"), install.CodeSchema, "/quotas/teams/0/repos/0")
	})
	t.Run("non-github non-ASCII repo id", func(t *testing.T) {
		t.Parallel()
		wantProblem(t, nonGitHub(t, "café"), install.CodeSchema, "/quotas/teams/0/repos/0")
	})
	t.Run("slug on github", func(t *testing.T) {
		t.Parallel()
		wantProblem(t, withRepos(t, `["acme/widgets"]`), install.CodeInvalid, "/quotas/teams/0/repos/0")
	})
	t.Run("value of 1001", func(t *testing.T) {
		t.Parallel()
		doc := replaceOnce(t, validYAML(t), "ciRunsPerPRPerHour: 6", "ciRunsPerPRPerHour: 1001")
		wantProblem(t, doc, install.CodeSchema, "/quotas/ciRunsPerPRPerHour")
		doc = replaceOnce(t, validYAML(t), "agentSessions: 4", "agentSessions: 1001")
		wantProblem(t, doc, install.CodeSchema, "/quotas/teams/0/agentSessions")
	})
	t.Run("returned repos are a copy", func(t *testing.T) {
		t.Parallel()
		cfg := mustParse(t, withRepos(t, `["5"]`))
		cfg.Quotas().Teams[0].Repos[0] = "9"
		if got := cfg.Quotas().Teams[0].Repos[0]; got != "5" {
			t.Fatalf("second Quotas() sees %q, want 5", got)
		}
	})
}
