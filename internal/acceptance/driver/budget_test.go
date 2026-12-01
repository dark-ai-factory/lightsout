// Copyright 2026 The Lightsout Authors
// SPDX-License-Identifier: Apache-2.0

package driver_test

import (
	"errors"
	"log/slog"
	"math"
	"strings"
	"testing"
	"time"

	"github.com/elliott-davis/lightsout/internal/acceptance/driver"
)

// budgetDriver is a Layered with the given ProvisionTimeout, MinTestBudget 2m, TeardownTimeout 3m and the given
// scenario timeouts.
func budgetDriver(t *testing.T, provision time.Duration, timeouts ...time.Duration) *driver.Layered {
	t.Helper()
	r := newRig(t)
	execs := map[string]driver.Executor{}
	bounds := map[string]driver.LayerBound{}
	for i, to := range timeouts {
		name := string(rune('a' + i))
		execs[name] = executor(nil)
		bounds[name] = driver.LayerBound{ScenarioTimeout: to}
	}
	d, err := driver.New(driver.Deps{
		Trees: r.trees, Environments: r.envs, Executors: execs, Bounds: bounds, Logger: slog.New(slog.DiscardHandler),
		Clock: r.clock, ProvisionTimeout: provision, MinTestBudget: 2 * time.Minute, TeardownTimeout: 3 * time.Minute,
	})
	if err != nil {
		t.Fatal(err)
	}
	return d
}

// wantBudgetError checks err wraps ErrBudget and every want text is in its message.
func wantBudgetError(t *testing.T, err error, want ...string) {
	t.Helper()
	if !errors.Is(err, driver.ErrBudget) {
		t.Fatalf("error = %v, want ErrBudget", err)
	}
	for _, w := range want {
		if !strings.Contains(err.Error(), w) {
			t.Errorf("error %q lacks %q", err, w)
		}
	}
}

func TestCheckBudget_DefaultsFit(t *testing.T) { // PIP-15, P6
	t.Parallel()
	d := budgetDriver(t, 5*time.Minute, 30*time.Second, 30*time.Second)
	if err := d.CheckBudget(driver.Budget{MaxRunDuration: 30 * time.Minute}); err != nil {
		t.Fatal(err)
	}
}

func TestCheckBudget_RefusesMaxRunNotAboveRecordMargin(t *testing.T) { // PIP-15, P6
	t.Parallel()
	for _, tc := range []struct {
		name string
		b    driver.Budget
	}{
		{"max run at the default margin", driver.Budget{MaxRunDuration: 30 * time.Second}},
		{"max run equal to the margin", driver.Budget{MaxRunDuration: time.Minute, RecordMargin: time.Minute}},
		{"max run below the margin", driver.Budget{MaxRunDuration: time.Minute, RecordMargin: 2 * time.Minute}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			wantBudgetError(t, budgetDriver(t, time.Second, time.Second).CheckBudget(tc.b), "must exceed RecordMargin")
		})
	}
}

func TestCheckBudget_RefusesRecordMarginWithoutRecordWindow(t *testing.T) { // P6
	t.Parallel()
	d := budgetDriver(t, time.Minute, time.Second)
	base := driver.Budget{MaxRunDuration: time.Hour, AdmissionWait: 24 * time.Hour}
	b := base
	b.RecordMargin = 12 * time.Second
	wantBudgetError(t, d.CheckBudget(b), "RecordMargin", "ExecutorGrace")
	b.RecordMargin = 15 * time.Second
	if err := d.CheckBudget(b); err != nil {
		t.Fatalf("15s margin refused: %v", err)
	}
}

func TestCheckBudget_RefusesProvisionLeavingNoTestBudget(t *testing.T) { // PIP-15
	t.Parallel()
	d := budgetDriver(t, 28*time.Minute, time.Second)
	wantBudgetError(t, d.CheckBudget(driver.Budget{MaxRunDuration: 30 * time.Minute}),
		"ProvisionTimeout", "MinTestBudget")
}

func TestCheckBudget_RefusesLayerBoundsPastTheRun(t *testing.T) { // PIP-15 (suite-budget-sizing)
	t.Parallel()
	b := driver.Budget{MaxRunDuration: 30 * time.Minute}
	// M - P - R = 24m30s.
	wantBudgetError(t, budgetDriver(t, 5*time.Minute, 15*time.Minute, 10*time.Minute).CheckBudget(b), "ScenarioTimeout")
	if err := budgetDriver(t, 5*time.Minute, 24*time.Minute+30*time.Second).CheckBudget(b); err != nil {
		t.Fatalf("a layer that exactly fits was refused: %v", err)
	}
}

func TestCheckBudget_RefusesAdmissionWaitWithinTheRun(t *testing.T) { // P6
	t.Parallel()
	d := budgetDriver(t, time.Minute, time.Second)
	b := driver.Budget{MaxRunDuration: 2 * time.Hour}
	wantBudgetError(t, d.CheckBudget(b), "AdmissionWait", "TeardownTimeout")
	b.AdmissionWait = 2*time.Hour + 3*time.Minute + 30*time.Second + 1
	if err := d.CheckBudget(b); err != nil {
		t.Fatalf("an explicit admission wait past the run was refused: %v", err)
	}
}

func TestCheckBudget_RejectsBadInput(t *testing.T) { // P6
	t.Parallel()
	ok := driver.Budget{MaxRunDuration: 30 * time.Minute}
	for _, tc := range []struct {
		name string
		mut  func(*driver.Budget)
		want string
	}{
		{"zero max run", func(b *driver.Budget) { b.MaxRunDuration = 0 }, "MaxRunDuration"},
		{"negative record margin", func(b *driver.Budget) { b.RecordMargin = -time.Second }, "RecordMargin"},
		{"negative admission wait", func(b *driver.Budget) { b.AdmissionWait = -time.Second }, "AdmissionWait"},
		{"negative executor grace", func(b *driver.Budget) { b.ExecutorGrace = -time.Second }, "ExecutorGrace"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			b := ok
			tc.mut(&b)
			wantBudgetError(t, budgetDriver(t, 5*time.Minute, time.Second).CheckBudget(b), tc.want)
		})
	}
}

func TestCheckBudget_ReportsEveryViolation(t *testing.T) { // P6
	t.Parallel()
	// The run is no longer than the margin, and the explicit admission wait is under the run.
	b := driver.Budget{MaxRunDuration: 3 * time.Hour, RecordMargin: 3 * time.Hour, AdmissionWait: time.Hour}
	err := budgetDriver(t, time.Minute, time.Second).CheckBudget(b)
	// Two messages no single violation contains: check (1) and check (5).
	wantBudgetError(t, err, "must exceed RecordMargin", "AdmissionWait")
	var joined interface{ Unwrap() []error }
	if !errors.As(err, &joined) || len(joined.Unwrap()) < 2 {
		t.Errorf("error = %v, want at least two joined violations", err)
	}
}

func TestCheckBudget_AcceptsTheMinTestBudgetBoundary(t *testing.T) { // PIP-15, P6
	t.Parallel()
	// P + MinTestBudget + R = 5m + 2m + 30s. The layer is small and the admission wait large, so only check (3) is
	// at its boundary.
	const exact = 7*time.Minute + 30*time.Second
	d := budgetDriver(t, 5*time.Minute, time.Second)
	b := driver.Budget{MaxRunDuration: exact, AdmissionWait: 24 * time.Hour}
	if err := d.CheckBudget(b); err != nil {
		t.Fatalf("an exactly fitting budget was refused: %v", err)
	}
	b.MaxRunDuration = exact - 1
	wantBudgetError(t, d.CheckBudget(b), "MinTestBudget")
}

func TestCheckBudget_SaturatesHugeValues(t *testing.T) { // P6
	t.Parallel()
	huge := time.Duration(math.MaxInt64 - 1)
	d := budgetDriver(t, huge, huge, huge)
	for _, b := range []driver.Budget{
		{MaxRunDuration: huge, RecordMargin: huge - 1, ExecutorGrace: huge, AdmissionWait: huge},
		{MaxRunDuration: math.MaxInt64, RecordMargin: math.MaxInt64 - 1, AdmissionWait: math.MaxInt64},
	} {
		wantBudgetError(t, d.CheckBudget(b))
	}
}
