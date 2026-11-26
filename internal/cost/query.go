// Copyright 2026 The Lightsout Authors
// SPDX-License-Identifier: Apache-2.0

package cost

import (
	"context"
	"fmt"
	"math"
	"time"

	"github.com/elliott-davis/lightsout/internal/install"
	"github.com/elliott-davis/lightsout/internal/runrecord"
	"github.com/elliott-davis/lightsout/internal/specplan"
)

// Feature totals every record of the feature (the issue node), failed attempts included, over all time.
func (m *Meter) Feature(ctx context.Context, node string) (runrecord.Totals, error) {
	if node == "" {
		return runrecord.Totals{}, fmt.Errorf("%w: empty feature", runrecord.ErrInvalid)
	}
	return m.cfg.Ledger.Sum(ctx, runrecord.Filter{Feature: node})
}

// Team totals the records charged to team in [from, to). A zero bound is open.
func (m *Meter) Team(ctx context.Context, team string, from, to time.Time) (runrecord.Totals, error) {
	if team == "" {
		return runrecord.Totals{}, fmt.Errorf("%w: empty team", runrecord.ErrInvalid)
	}
	return m.cfg.Ledger.Sum(ctx, runrecord.Filter{Team: team, From: from, To: to})
}

// Train totals the records tagged with the train. A train's total is the sum of its tagged records, and a record has at
// most one train, so trains never share a record.
func (m *Meter) Train(ctx context.Context, id string) (runrecord.Totals, error) {
	if id == "" {
		return runrecord.Totals{}, fmt.Errorf("%w: empty train", runrecord.ErrInvalid)
	}
	return m.cfg.Ledger.Sum(ctx, runrecord.Filter{Train: id})
}

// Sum passes through to the ledger.
func (m *Meter) Sum(ctx context.Context, f runrecord.Filter) (runrecord.Totals, error) {
	return m.cfg.Ledger.Sum(ctx, f)
}

// SumBy passes through to the ledger.
func (m *Meter) SumBy(ctx context.Context, f runrecord.Filter, d runrecord.Dim) (map[string]runrecord.Totals, error) {
	return m.cfg.Ledger.SumBy(ctx, f, d)
}

// Dimension names a measured quantity.
type Dimension string

// Dimensions, in the order Over reports them.
const (
	DimTokens     Dimension = "tokens"
	DimGPUSeconds Dimension = "gpu_seconds"
	DimCIMinutes  Dimension = "ci_minutes"
)

// Over reports the dimensions in which actual exceeds the plan's estimate (COST-1). An estimate of 0 is a real
// estimate: any use is over it. CI time is compared in seconds against CIMinutes*60, with checked arithmetic.
func Over(est specplan.Estimate, actual runrecord.Usage) []Dimension {
	return over(&est.Tokens, &est.GPUSeconds, &est.CIMinutes, actual)
}

// OverBudget is [Over] for a team budget. A dimension the budget leaves unset is unlimited.
func OverBudget(b install.Budget, actual runrecord.Usage) []Dimension {
	return over(b.Tokens, b.GPUSeconds, b.CIMinutes, actual)
}

func over(tokens, gpu, ciMinutes *int64, actual runrecord.Usage) []Dimension {
	var out []Dimension
	if tokens != nil && actual.Tokens > *tokens {
		out = append(out, DimTokens)
	}
	if gpu != nil && actual.GPUSeconds > *gpu {
		out = append(out, DimGPUSeconds)
	}
	if ciMinutes != nil && ciOver(actual.CISeconds, *ciMinutes) {
		out = append(out, DimCIMinutes)
	}
	return out
}

// ciOver reports seconds > minutes*60 without overflowing: a limit too large to hold is never exceeded.
func ciOver(seconds, minutes int64) bool {
	switch {
	case minutes > math.MaxInt64/60:
		return false
	case minutes < 0:
		return true
	}
	return seconds > minutes*60
}
