// Copyright 2026 The Lightsout Authors
// SPDX-License-Identifier: Apache-2.0

// Package memrecord is an in-memory [runrecord.Ledger] for tests and single-process use.
package memrecord

import (
	"context"
	"fmt"
	"sync"

	"github.com/elliott-davis/lightsout/internal/runrecord"
)

// Ledger is a mutex-guarded in-memory ledger with checked sums.
type Ledger struct {
	mu   sync.Mutex
	recs map[string]*runrecord.Record
}

var _ runrecord.Ledger = (*Ledger)(nil)

// New returns an empty ledger.
func New() *Ledger { return &Ledger{recs: map[string]*runrecord.Record{}} }

// Append implements [runrecord.Ledger].
func (l *Ledger) Append(ctx context.Context, r runrecord.Record) (runrecord.Record, bool, error) {
	if err := ctx.Err(); err != nil {
		return runrecord.Record{}, false, err
	}
	if err := r.Validate(); err != nil {
		return runrecord.Record{}, false, err
	}
	l.mu.Lock()
	defer l.mu.Unlock()
	if have, ok := l.recs[r.ID]; ok {
		if !have.SameSource(r) {
			return runrecord.Record{}, false, fmt.Errorf("%w: record %s", runrecord.ErrConflict, r.ID)
		}
		return *have, false, nil
	}
	l.recs[r.ID] = &r
	return r, true, nil
}

// Sum implements [runrecord.Ledger].
func (l *Ledger) Sum(ctx context.Context, f runrecord.Filter) (runrecord.Totals, error) {
	if err := ctx.Err(); err != nil {
		return runrecord.Totals{}, err
	}
	if err := f.Validate(); err != nil {
		return runrecord.Totals{}, err
	}
	l.mu.Lock()
	defer l.mu.Unlock()
	var t runrecord.Totals
	for _, r := range l.recs {
		if f.Matches(*r) {
			if err := t.AddRecord(*r); err != nil {
				return runrecord.Totals{}, err
			}
		}
	}
	return t, nil
}

// SumBy implements [runrecord.Ledger].
func (l *Ledger) SumBy(ctx context.Context, f runrecord.Filter, d runrecord.Dim) (map[string]runrecord.Totals, error) {
	if err := ctx.Err(); err != nil {
		return nil, err
	}
	if err := f.Validate(); err != nil {
		return nil, err
	}
	if _, err := d.Key(runrecord.Record{}); err != nil {
		return nil, err
	}
	l.mu.Lock()
	defer l.mu.Unlock()
	out := map[string]runrecord.Totals{}
	for _, r := range l.recs {
		if !f.Matches(*r) {
			continue
		}
		k, err := d.Key(*r)
		if err != nil {
			return nil, err
		}
		t := out[k]
		if err := t.AddRecord(*r); err != nil {
			return nil, err
		}
		out[k] = t
	}
	return out, nil
}
