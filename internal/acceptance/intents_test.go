// Copyright 2026 The Lightsout Authors
// SPDX-License-Identifier: Apache-2.0

package acceptance_test

import (
	"log/slog"
	"testing"

	"github.com/elliott-davis/lightsout/internal/acceptance"
	"github.com/elliott-davis/lightsout/internal/intake"
)

var _ acceptance.Intents = (*intake.Service)(nil)

func TestNew_RequiresIntents(t *testing.T) { // SEC-10, INT-9
	t.Parallel()
	r := newRig(t)
	deps := acceptance.Deps{
		Store: r.st, Forge: r.fg, Plans: r.plans, Merges: r.merges, Holdouts: r.hc, Credentials: r.creds, Candidates: r.cands,
		Dispatcher: r.disp, Admission: r.admit, Repairs: r.repairs, Pager: r.pager, Halt: r.halt, RunnerHealth: r.health, Repos: staticRepos{string(r.repo)}, Clock: r.now,
		Logger: slog.New(slog.DiscardHandler),
	}
	if _, err := acceptance.New(deps, r.cfg); err == nil || err.Error() != "acceptance: nil intents" {
		t.Fatalf("New without intents: %v", err)
	}
}
