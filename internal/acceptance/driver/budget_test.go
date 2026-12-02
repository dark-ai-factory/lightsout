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
	"github.com/elliott-davis/lightsout/internal/holdout"
)

// budgetDriver is a Layered with the given ProvisionTimeout, MinTestBudget 2m, TeardownTimeout 3m and the given
// scenario timeouts, one layer each, named "a", "b", ....
func budgetDriver(t *testing.T, provision time.Duration, timeouts ...time.Duration) *driver.Layered {
	t.Helper()
	bounds := map[string]driver.LayerBound{}
	for i, to := range timeouts {
		bounds[string(rune('a'+i))] = driver.LayerBound{ScenarioTimeout: to}
	}
	return boundsDriver(t, provision, bounds)
}

// boundsDriver is a Layered with the given layer bounds and an executor for each.
func boundsDriver(t *testing.T, provision time.Duration, bounds map[string]driver.LayerBound) *driver.Layered {
	t.Helper()
	r := newRig(t)
	execs := map[string]driver.Executor{}
	for name := range bounds {
		execs[name] = executor(nil)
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

// capsFor caps one scenario in each of the first n layers "a", "b", ..., which are the layers [budgetDriver] makes.
func capsFor(n int) holdout.LayerCaps {
	c := holdout.LayerCaps{}
	for i := range n {
		c[string(rune('a'+i))] = 1
	}
	return c
}

// withCaps returns b with caps for n layers.
func withCaps(b driver.Budget, n int) driver.Budget {
	b.LayerCaps = capsFor(n)
	return b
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
	if err := d.CheckBudget(driver.Budget{MaxRunDuration: 30 * time.Minute, LayerCaps: capsFor(2)}); err != nil {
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
			wantBudgetError(t, budgetDriver(t, time.Second, time.Second).CheckBudget(withCaps(tc.b, 1)), "must exceed RecordMargin")
		})
	}
}

func TestCheckBudget_RefusesRecordMarginWithoutRecordWindow(t *testing.T) { // P6
	t.Parallel()
	d := budgetDriver(t, time.Minute, time.Second)
	base := driver.Budget{MaxRunDuration: time.Hour, AdmissionWait: 24 * time.Hour, LayerCaps: capsFor(1)}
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
	wantBudgetError(t, d.CheckBudget(driver.Budget{MaxRunDuration: 30 * time.Minute, LayerCaps: capsFor(1)}),
		"ProvisionTimeout", "MinTestBudget")
}

func TestCheckBudget_RefusesLayerBoundsPastTheRun(t *testing.T) { // PIP-15 (suite-budget-sizing)
	t.Parallel()
	b := driver.Budget{MaxRunDuration: 30 * time.Minute, LayerCaps: capsFor(2)}
	// The one-round-per-layer floor: M - P - R = 24m30s, over two layers. A single capped round must also leave MinTestBudget:
	// M - P - MinTestBudget - R = 22m30s.
	wantBudgetError(t, budgetDriver(t, 5*time.Minute, 15*time.Minute, 10*time.Minute).CheckBudget(b), "ScenarioTimeout")
	b.LayerCaps = capsFor(1)
	if err := budgetDriver(t, 5*time.Minute, 22*time.Minute+30*time.Second).CheckBudget(b); err != nil {
		t.Fatalf("a layer that exactly fits was refused: %v", err)
	}
	wantBudgetError(t, budgetDriver(t, 5*time.Minute, 22*time.Minute+30*time.Second+1).CheckBudget(b), "worst case of the layer caps")
}

func TestCheckBudget_RefusesAdmissionWaitWithinTheRun(t *testing.T) { // P6
	t.Parallel()
	d := budgetDriver(t, time.Minute, time.Second)
	b := driver.Budget{MaxRunDuration: 2 * time.Hour, LayerCaps: capsFor(1)}
	wantBudgetError(t, d.CheckBudget(b), "AdmissionWait", "TeardownTimeout")
	b.AdmissionWait = 2*time.Hour + 3*time.Minute + 30*time.Second + 1
	if err := d.CheckBudget(b); err != nil {
		t.Fatalf("an explicit admission wait past the run was refused: %v", err)
	}
}

func TestCheckBudget_RejectsBadInput(t *testing.T) { // P6
	t.Parallel()
	ok := driver.Budget{MaxRunDuration: 30 * time.Minute, LayerCaps: capsFor(1)}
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
	b := driver.Budget{MaxRunDuration: 3 * time.Hour, RecordMargin: 3 * time.Hour, AdmissionWait: time.Hour, LayerCaps: capsFor(1)}
	err := budgetDriver(t, time.Minute, time.Second).CheckBudget(b)
	// Two messages no single violation contains: the MaxRunDuration-over-RecordMargin check and the AdmissionWait check.
	wantBudgetError(t, err, "must exceed RecordMargin", "AdmissionWait")
	var joined interface{ Unwrap() []error }
	if !errors.As(err, &joined) || len(joined.Unwrap()) < 2 {
		t.Errorf("error = %v, want at least two joined violations", err)
	}
}

func TestCheckBudget_AcceptsTheMinTestBudgetBoundary(t *testing.T) { // PIP-15, P6
	t.Parallel()
	// The cap-sizing boundary: P 5m + worst 1s (one capped 1s round) + MinTestBudget 2m + R 30s. The admission wait
	// is large.
	const exact = 7*time.Minute + 30*time.Second + time.Second
	d := budgetDriver(t, 5*time.Minute, time.Second)
	b := driver.Budget{MaxRunDuration: exact, AdmissionWait: 24 * time.Hour, LayerCaps: capsFor(1)}
	if err := d.CheckBudget(b); err != nil {
		t.Fatalf("an exactly fitting budget was refused: %v", err)
	}
	b.MaxRunDuration = exact - 1
	wantBudgetError(t, d.CheckBudget(b), "worst case of the layer caps")
}

func TestCheckBudget_SaturatesHugeValues(t *testing.T) { // P6
	t.Parallel()
	huge := time.Duration(math.MaxInt64 - 1)
	d := budgetDriver(t, huge, huge, huge)
	for _, b := range []driver.Budget{
		{MaxRunDuration: huge, RecordMargin: huge - 1, ExecutorGrace: huge, AdmissionWait: huge, LayerCaps: capsFor(2)},
		{MaxRunDuration: math.MaxInt64, RecordMargin: math.MaxInt64 - 1, AdmissionWait: math.MaxInt64, LayerCaps: capsFor(2)},
	} {
		wantBudgetError(t, d.CheckBudget(b))
	}
}

// capBudget is a budget whose only tight rule is the cap sizing: a large admission wait, and a run that fits the
// bounds' floor with room to spare.
func capBudget(m time.Duration, caps holdout.LayerCaps) driver.Budget {
	return driver.Budget{MaxRunDuration: m, AdmissionWait: 24 * time.Hour, LayerCaps: caps}
}

func TestCheckBudget_LayerCapsAtAndPastLimit(t *testing.T) { // PIP-15, P6
	t.Parallel()
	// Worst case: a is 4 rounds of 1m (cap 4, parallelism 1); b is 2 rounds of 2m (cap 3, parallelism 2) = 8m.
	// P 5m + 8m + MinTestBudget 2m + RecordMargin 30s = 15m30s.
	const exact = 15*time.Minute + 30*time.Second
	bounds := map[string]driver.LayerBound{
		"a": {ScenarioTimeout: time.Minute},
		"b": {ScenarioTimeout: 2 * time.Minute, Parallelism: 2},
	}
	d := boundsDriver(t, 5*time.Minute, bounds)
	if err := d.CheckBudget(capBudget(exact, holdout.LayerCaps{"a": 4, "b": 3})); err != nil {
		t.Fatalf("caps that exactly fit were refused: %v", err)
	}
	wantBudgetError(t, d.CheckBudget(capBudget(exact-1, holdout.LayerCaps{"a": 4, "b": 3})), "worst case of the layer caps")
	// One more scenario on a cap costs one more round.
	wantBudgetError(t, d.CheckBudget(capBudget(exact, holdout.LayerCaps{"a": 5, "b": 3})), "worst case of the layer caps")
	// A fourth scenario on b fits in its second round, so it costs nothing.
	if err := d.CheckBudget(capBudget(exact, holdout.LayerCaps{"a": 4, "b": 4})); err != nil {
		t.Fatalf("a cap filling its last round was refused: %v", err)
	}
}

func TestCheckBudget_RefusesCapWithoutBound(t *testing.T) { // PIP-15
	t.Parallel()
	d := budgetDriver(t, time.Minute, time.Second)
	b := capBudget(time.Hour, holdout.LayerCaps{"a": 1, "zz": 1})
	err := d.CheckBudget(b)
	wantBudgetError(t, err, `layer "zz" has a scenario cap but no layer bound`)
	if strings.Contains(err.Error(), `layer "a"`) {
		t.Errorf("error %q names a layer that has a bound", err)
	}
	if err = d.CheckBudget(capBudget(time.Hour, holdout.LayerCaps{"a": 1})); err != nil {
		t.Fatalf("capped, bounded layer refused: %v", err)
	}
}

func TestCheckBudget_RefusesInvalidLayerCaps(t *testing.T) { // PIP-15
	t.Parallel()
	d := budgetDriver(t, time.Minute, time.Second)
	for _, caps := range map[string]holdout.LayerCaps{
		"nil":           nil,
		"empty":         {},
		"zero":          {"a": 0},
		"over the max":  {"a": holdout.MaxScenarios + 1},
		"bad layer key": {"a b": 1},
	} {
		wantBudgetError(t, d.CheckBudget(capBudget(time.Hour, caps)), "LayerCaps")
	}
}

func TestCheckBudget_CapSizingUsesParallelismRounds(t *testing.T) { // PIP-15, P6
	t.Parallel()
	// Cap 5 at parallelism 2 is 3 rounds of 3m = 9m; P 5m + 9m + 2m + 30s = 16m30s.
	d := boundsDriver(t, 5*time.Minute, map[string]driver.LayerBound{"a": {ScenarioTimeout: 3 * time.Minute, Parallelism: 2}})
	caps := holdout.LayerCaps{"a": 5}
	if err := d.CheckBudget(capBudget(16*time.Minute+30*time.Second, caps)); err != nil {
		t.Fatalf("3 rounds refused: %v", err)
	}
	wantBudgetError(t, d.CheckBudget(capBudget(16*time.Minute+29*time.Second, caps)), "worst case of the layer caps 9m0s")
}

func TestCheckBudget_CapSizingSaturates(t *testing.T) { // P6
	t.Parallel()
	huge := time.Duration(math.MaxInt64 - 1)
	d := boundsDriver(t, time.Minute, map[string]driver.LayerBound{"a": {ScenarioTimeout: huge}, "b": {ScenarioTimeout: huge}})
	wantBudgetError(t, d.CheckBudget(capBudget(time.Hour, holdout.LayerCaps{"a": holdout.MaxScenarios, "b": holdout.MaxScenarios})),
		"worst case of the layer caps")
}
