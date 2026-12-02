// Copyright 2026 The Lightsout Authors
// SPDX-License-Identifier: Apache-2.0

package driver

import (
	"errors"
	"fmt"
	"maps"
	"math"
	"slices"
	"time"

	"github.com/elliott-davis/lightsout/internal/acceptance"
	"github.com/elliott-davis/lightsout/internal/holdout"
)

// ErrBudget says the acceptance run budget does not fit: the configured bounds cannot all hold inside one run.
var ErrBudget = errors.New("driver: the acceptance run budget does not fit")

// DefaultExecutorGrace is [Budget.ExecutorGrace] when it is zero.
const DefaultExecutorGrace = 5 * time.Second

// Budget is the set of bounds [Layered.CheckBudget] checks against each other.
type Budget struct {
	// MaxRunDuration is holdout.Config.MaxRunDuration. Required.
	MaxRunDuration time.Duration
	// RecordMargin is acceptance.RunnerDeps.RecordMargin. Zero means [acceptance.DefaultRecordMargin].
	RecordMargin time.Duration
	// AdmissionWait is acceptance.Config.AdmissionWait. Zero means [acceptance.DefaultAdmissionWait].
	AdmissionWait time.Duration
	// ExecutorGrace is how long an executor may take to return after ctx ends. Zero means [DefaultExecutorGrace].
	ExecutorGrace time.Duration
	// LayerCaps is holdout.Config.LayerCaps. It is required and must be the same value: the store refuses a suite past
	// it and CheckBudget sizes the run against it. WI-24b wires one value to both (PIP-15, P6).
	LayerCaps holdout.LayerCaps
}

// CheckBudget checks that the budget's bounds fit together with the driver's own (ProvisionTimeout, MinTestBudget,
// TeardownTimeout and the layer bounds), and sizes the suite through the layer caps: every capped layer needs a bound,
// and ProvisionTimeout plus the worst case of the caps (per layer, ceil(cap/parallelism) rounds of ScenarioTimeout)
// plus MinTestBudget plus RecordMargin must fit MaxRunDuration. A suite the store accepts under those caps then fits
// the run, so one that can never fit is refused here and at write time. The run-time rule in [Layered.Run] stays as
// the backstop for a configuration mismatch or a slow start. The one-round-per-layer floor still
// applies. WI-24b calls it at serve and refuses to start on an error. It reports every violation, each wrapping
// [ErrBudget] (PIP-15, P6).
func (l *Layered) CheckBudget(b Budget) error {
	if b.RecordMargin == 0 {
		b.RecordMargin = acceptance.DefaultRecordMargin
	}
	if b.AdmissionWait == 0 {
		b.AdmissionWait = acceptance.DefaultAdmissionWait
	}
	if b.ExecutorGrace == 0 {
		b.ExecutorGrace = DefaultExecutorGrace
	}
	m, r, p, g, d, a := b.MaxRunDuration, b.RecordMargin, l.d.ProvisionTimeout, b.ExecutorGrace, l.d.TeardownTimeout, b.AdmissionWait
	t := l.d.MinTestBudget
	var errs []error
	fail := func(format string, args ...any) {
		errs = append(errs, fmt.Errorf("%w: "+format, append([]any{ErrBudget}, args...)...))
	}
	if m <= 0 {
		fail("MaxRunDuration %s must be positive", m)
	}
	if r < 0 {
		fail("RecordMargin %s must not be negative", r)
	}
	if a < 0 {
		fail("AdmissionWait %s must not be negative", a)
	}
	if g < 0 {
		fail("ExecutorGrace %s must not be negative", g)
	}
	if err := b.LayerCaps.Validate(); err != nil {
		fail("LayerCaps: %v", err)
	}
	if len(errs) > 0 {
		return errors.Join(errs...)
	}
	if m <= r {
		fail("MaxRunDuration %s must exceed RecordMargin %s", m, r)
	}
	if r < satAdd(g, acceptance.MinRecordWindow) {
		fail("RecordMargin %s must be at least ExecutorGrace %s plus the minimum record window %s", r, g, acceptance.MinRecordWindow)
	}
	// ProvisionTimeout + MinTestBudget + RecordMargin <= MaxRunDuration needs no check of its own: the cap-sizing check
	// below adds a worst case that is never negative (it is 0 when no capped layer has a bound), so it refuses every
	// budget this one would.
	var scenarios time.Duration
	for _, name := range slices.Sorted(maps.Keys(l.d.Bounds)) {
		scenarios = satAdd(scenarios, l.d.Bounds[name].ScenarioTimeout)
	}
	if satAdd(satAdd(p, scenarios), r) > m {
		fail("ProvisionTimeout %s plus one scenario round of every layer (ScenarioTimeout total %s) plus RecordMargin %s must not exceed MaxRunDuration %s", p, scenarios, r, m)
	}
	bounded := map[string]int{}
	for _, name := range slices.Sorted(maps.Keys(b.LayerCaps)) {
		if _, ok := l.d.Bounds[name]; !ok {
			fail("layer %q has a scenario cap but no layer bound", name)
			continue
		}
		bounded[name] = b.LayerCaps[name]
	}
	if worst := worstCase(bounded, l.d.Bounds); satAdd(satAdd(satAdd(p, worst), t), r) > m {
		fail("ProvisionTimeout %s plus the worst case of the layer caps %s plus MinTestBudget %s plus RecordMargin %s must not exceed MaxRunDuration %s", p, worst, t, r, m)
	}
	if a <= satAdd(satAdd(m, d), r) {
		fail("AdmissionWait %s must exceed MaxRunDuration %s plus TeardownTimeout %s plus RecordMargin %s", a, m, d, r)
	}
	return errors.Join(errs...)
}

// satAdd adds two non-negative durations, saturating at the largest duration.
func satAdd(a, b time.Duration) time.Duration {
	if a > math.MaxInt64-b {
		return math.MaxInt64
	}
	return a + b
}

// satMul multiplies a non-negative count by a non-negative duration, saturating at the largest duration.
func satMul(n int, d time.Duration) time.Duration {
	if n > 0 && d > math.MaxInt64/time.Duration(n) {
		return math.MaxInt64
	}
	return time.Duration(n) * d
}
