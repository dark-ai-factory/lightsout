// Copyright 2026 The Lightsout Authors
// SPDX-License-Identifier: Apache-2.0

package install_test

import (
	"testing"

	"github.com/google/go-cmp/cmp"

	"github.com/elliott-davis/lightsout/internal/install"
)

const contractLine = `contractDefaults: { switchStaleDays: 30, switchAbandonedDays: 30, reviewBudgetLines: 300 }`

func withBudgets(t *testing.T, block string) string {
	t.Helper()
	return replaceOnce(t, validYAML(t), contractLine, block+"\n"+contractLine)
}

func i64(v int64) *int64 { return &v }

func TestParse_Budgets(t *testing.T) { // COST-1
	t.Parallel()
	t.Run("absent is the zero value", func(t *testing.T) {
		t.Parallel()
		if got := mustParse(t, validYAML(t)).Budgets(); len(got.Teams) != 0 {
			t.Errorf("Budgets = %+v, want none", got)
		}
	})
	t.Run("round trip", func(t *testing.T) {
		t.Parallel()
		cfg := mustParse(t, withBudgets(t, `budgets:
  teams: [{ teamId: "github:team:9876", tokens: 5000000, ciMinutes: 1200 }]`))
		want := install.Budgets{Teams: []install.TeamBudget{{TeamID: "github:team:9876", Budget: install.Budget{Tokens: i64(5000000), CIMinutes: i64(1200)}}}}
		if diff := cmp.Diff(want, cfg.Budgets()); diff != "" {
			t.Fatalf("Budgets (-want +got):\n%s", diff)
		}
		*cfg.Budgets().Teams[0].Tokens = 1 // a deep copy: the config is unchanged
		if got := *cfg.Budgets().Teams[0].Tokens; got != 5000000 {
			t.Errorf("mutating the result changed the config: tokens = %d", got)
		}
	})
	bad := map[string]struct {
		block, field string
		code         install.Code
	}{
		"unknown team":   {`budgets: { teams: [{ teamId: "github:team:1", tokens: 5 }] }`, "/budgets/teams/0/teamId", install.CodeInvalid},
		"duplicate":      {`budgets: { teams: [{ teamId: "github:team:9876", tokens: 5 }, { teamId: "github:team:9876", gpuSeconds: 5 }] }`, "/budgets/teams/1/teamId", install.CodeDuplicate},
		"zero":           {`budgets: { teams: [{ teamId: "github:team:9876", tokens: 0 }] }`, "/budgets/teams/0/tokens", install.CodeSchema},
		"above 1e15":     {`budgets: { teams: [{ teamId: "github:team:9876", gpuSeconds: 1000000000000001 }] }`, "/budgets/teams/0/gpuSeconds", install.CodeSchema},
		"empty object":   {`budgets: { teams: [{ teamId: "github:team:9876" }] }`, "/budgets/teams/0", install.CodeInvalid},
		"unknown member": {`budgets: { teams: [{ teamId: "github:team:9876", tokens: 5, dollars: 3 }] }`, "/budgets/teams/0/dollars", install.CodeUnknownField},
		"defaultTeam":    {`budgets: { defaultTeam: { tokens: 5 } }`, "/budgets/defaultTeam", install.CodeUnknownField},
	}
	for name, tc := range bad {
		t.Run(name, func(t *testing.T) {
			t.Parallel()
			wantProblem(t, withBudgets(t, tc.block), tc.code, tc.field)
		})
	}
}
