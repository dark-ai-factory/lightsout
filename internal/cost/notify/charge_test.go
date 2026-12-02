// Copyright 2026 The Lightsout Authors
// SPDX-License-Identifier: Apache-2.0

package notify

import (
	"context"
	"errors"
	"strings"
	"testing"
	"time"

	"github.com/elliott-davis/lightsout/internal/cost"
	"github.com/elliott-davis/lightsout/internal/cost/costtest"
	"github.com/elliott-davis/lightsout/internal/runrecord"
	"github.com/elliott-davis/lightsout/internal/specplan"
)

func TestNotify_TeamBreachAtMonthBoundaryPostsOldMonth(t *testing.T) { // COST-1
	t.Parallel()
	eachBackend(t, func(t *testing.T, e *env) {
		t.Helper()
		node := e.issue.NodeID
		e.plans.set(node, planned("rev1", specplan.Estimate{Tokens: 1e9, GPUSeconds: 1e9, CIMinutes: 1e9}))
		e.clock.Set(time.Date(2026, time.November, 30, 23, 59, 59, 0, time.UTC))
		e.spendTeam(node, "n1", 1200)
		e.clock.Set(time.Date(2026, time.December, 1, 0, 0, 1, 0, time.UTC))
		if err := e.n.Notify(t.Context(), node, cost.Charge{Team: costtest.Team, Period: "2026-11"}); err != nil {
			t.Fatal(err)
		}
		if got := e.notices(e.issue); len(got) != 1 || !strings.Contains(got[0].Body, "2026-11") {
			t.Fatalf("notices = %+v, want the 2026-11 notice", got)
		}
	})
}

func TestNotify_FailedTeamPostRetriedNextMonthPostsOnce(t *testing.T) { // COST-1
	t.Parallel()
	e := newEnv(t, false)
	node := e.issue.NodeID
	e.plans.set(node, planned("rev1", specplan.Estimate{Tokens: 1e9, GPUSeconds: 1e9, CIMinutes: 1e9}))
	e.spendTeam(node, "n1", 1200)
	charge := cost.Charge{Team: costtest.Team, Period: "2026-11"}
	e.ff.set(func(f *faultForge) { f.createErr = errInject })
	if err := e.n.Notify(t.Context(), node, charge); !errors.Is(err, errInject) {
		t.Fatalf("first: err = %v, want errInject", err)
	}
	e.ff.set(func(f *faultForge) { f.createErr = nil })
	e.clock.Set(time.Date(2026, time.December, 2, 9, 0, 0, 0, time.UTC))
	for range 2 {
		if err := e.n.Notify(t.Context(), node, charge); err != nil {
			t.Fatal(err)
		}
	}
	if got := e.notices(e.issue); len(got) != 1 || !strings.Contains(got[0].Body, "2026-11") {
		t.Errorf("notices = %+v, want the 2026-11 notice once", got)
	}
}

func TestRecordSession_ReplayByOtherFeatureChargesNoForeignTeam(t *testing.T) { // COST-1
	t.Parallel()
	e := newEnv(t, false)
	a, b := e.issue.NodeID, e.otherIssue("b").NodeID
	e.plans.set(a, planned("rev1", specplan.Estimate{Tokens: 1e9, GPUSeconds: 1e9, CIMinutes: 1e9}))
	e.plans.set(b, planned("rev1", specplan.Estimate{Tokens: 1e9, GPUSeconds: 1e9, CIMinutes: 1e9}))
	end := cost.SessionEnd{RequestID: "shared", Outcome: runrecord.OutcomeSucceeded, Tokens: 1200}
	if _, err := e.meter.RecordSession(t.Context(), cost.Attribution{Repo: costtest.Listed, Feature: a}, end); err != nil {
		t.Fatal(err)
	}
	got, err := e.meter.RecordSession(t.Context(), cost.Attribution{Repo: costtest.Listed, Feature: b}, end)
	if err != nil || got.Repeats != 1 || len(got.Charges) != 0 {
		t.Fatalf("replay: %+v, %v; want a repeat with no charge", got, err)
	}
	for _, c := range got.Charges {
		if err := e.n.Notify(t.Context(), b, c); err != nil {
			t.Errorf("Notify: %v", err)
		}
	}
	if n := len(e.notices(e.issue)); n != 0 {
		t.Errorf("comments = %d, want 0", n)
	}
}

func TestNotify_ChargeOutOfPeriodOrMalformedIsInvalid(t *testing.T) { // COST-1
	t.Parallel()
	e := newEnv(t, false)
	node := e.issue.NodeID
	e.plans.set(node, planned("rev1", specplan.Estimate{Tokens: 1e9, GPUSeconds: 1e9, CIMinutes: 1e9}))
	e.spendTeam(node, "n1", 1200) // November
	e.clock.Set(time.Date(2026, time.December, 3, 9, 0, 0, 0, time.UTC))
	dec := e.otherIssue("december")
	e.plans.set(dec.NodeID, planned("rev1", specplan.Estimate{Tokens: 1e9, GPUSeconds: 1e9, CIMinutes: 1e9}))
	e.spendTeam(dec.NodeID, "d1", 1200) // the team is over in December too, but this feature only spent then
	e.spendTeam(node, "d2", 1)
	nov := cost.Charge{Team: costtest.Team, Period: "2026-11"}
	if err := e.n.Notify(t.Context(), dec.NodeID, nov); !errors.Is(err, runrecord.ErrInvalid) {
		t.Errorf("December-only feature with a November charge: err = %v, want ErrInvalid", err)
	}
	for _, c := range []cost.Charge{
		{Team: costtest.Team, Period: "2026-13"}, {Team: costtest.Team, Period: "nov"}, {Team: costtest.Team}, {Period: "2026-11"},
	} {
		if err := e.n.Notify(t.Context(), node, c); !errors.Is(err, runrecord.ErrInvalid) {
			t.Errorf("charge %+v: err = %v, want ErrInvalid", c, err)
		}
	}
	if n := len(e.notices(e.issue)) + len(e.notices(dec)); n != 0 {
		t.Errorf("comments = %d, want 0", n)
	}
}

func TestNotify_MalformedChargeIsRejectedBeforeAnySideEffect(t *testing.T) { // COST-1
	t.Parallel()
	e := newEnv(t, false)
	node := e.issue.NodeID
	e.plans.set(node, planned("rev1", specplan.Estimate{Tokens: 10}))
	e.spend(node, "s1", runrecord.OutcomeSucceeded, 1500) // over the estimate
	for _, c := range []cost.Charge{
		{Team: costtest.Team, Period: "2026-13"}, {Team: costtest.Team, Period: "nov"}, {Team: costtest.Team}, {Period: "2026-11"},
	} {
		if err := e.n.Notify(t.Context(), node, c); !errors.Is(err, runrecord.ErrInvalid) {
			t.Errorf("charge %+v: err = %v, want ErrInvalid", c, err)
		}
	}
	if n := len(e.notices(e.issue)); n != 0 {
		t.Errorf("comments = %d, want 0", n)
	}
	if _, found := e.row(noticeID(scopeFeature, node, "rev1", "")); found {
		t.Error("a cost-notice row was written")
	}
	if n := len(e.audits()); n != 0 {
		t.Errorf("audit entries = %d, want 0", n)
	}
	e.mustNotify(node, "") // the zero charge still posts the feature notice
	if n := len(e.notices(e.issue)); n != 1 {
		t.Errorf("comments = %d, want 1", n)
	}
}

func TestNotify_EmptyNodeWithTeamChargeMakesNoCalls(t *testing.T) { // COST-1
	t.Parallel()
	e := newEnv(t, false)
	e.spendTeam(e.issue.NodeID, "n1", 1200)
	if err := e.n.Notify(t.Context(), "", e.charge(costtest.Team)); !errors.Is(err, runrecord.ErrInvalid) {
		t.Fatalf("err = %v, want ErrInvalid", err)
	}
	e.ff.mu.Lock()
	gets := e.ff.gets
	e.ff.mu.Unlock()
	if gets != 0 {
		t.Errorf("GetIssueByNodeID calls = %d, want 0", gets)
	}
	if _, found := e.row(noticeID(scopeTeam, costtest.Team, e.charge(costtest.Team).Period, "")); found {
		t.Error("a row was written")
	}
	if n := len(e.notices(e.issue)); n != 0 {
		t.Errorf("comments = %d, want 0", n)
	}
}

// errTotals fails the team query.
type errTotals struct{ Totals }

func (errTotals) Team(context.Context, string, time.Time, time.Time) (runrecord.Totals, error) {
	return runrecord.Totals{}, errInject
}

func TestNotify_TeamTotalsErrorIsReturned(t *testing.T) { // COST-1
	t.Parallel()
	e := newEnv(t, false)
	e.plans.set(e.issue.NodeID, planned("rev1", specplan.Estimate{Tokens: 1e9, GPUSeconds: 1e9, CIMinutes: 1e9}))
	e.spendTeam(e.issue.NodeID, "n1", 1200)
	e.withConfig(func(c *Config) { c.Meter = errTotals{Totals: c.Meter} })
	if err := e.notify(e.issue.NodeID, costtest.Team); !errors.Is(err, errInject) {
		t.Fatalf("err = %v, want errInject", err)
	}
	if n := len(e.notices(e.issue)); n != 0 {
		t.Errorf("comments = %d, want 0", n)
	}
}
