// Copyright 2026 The Lightsout Authors
// SPDX-License-Identifier: Apache-2.0

package pgstore

import (
	"context"
	"fmt"
	"math/big"
	"strconv"
	"strings"

	"github.com/jackc/pgx/v5"

	"github.com/elliott-davis/lightsout/internal/runrecord"
)

// RunRecordLedger is the durable [runrecord.Ledger] over the cost_records table (migration 0008, COST-5). Get it from
// [Store.RunRecords]. The table is insert-only for the runtime role.
type RunRecordLedger struct{ s *Store }

var _ runrecord.Ledger = (*RunRecordLedger)(nil)

// RunRecords returns the run-record ledger on the worker pool (the state pool, not the denial pool). The Store owns
// the pool: Close the Store, not the ledger.
func (s *Store) RunRecords() *RunRecordLedger { return &RunRecordLedger{s: s} }

const costColumns = `record_id, source, source_ref, repo, feature, change, plan_revision, train, team, role, outcome, recorded_at, tokens, gpu_seconds, ci_seconds`

// Append implements [runrecord.Ledger]: one INSERT ... ON CONFLICT DO NOTHING, and, when the ID exists, a comparison
// of the stored source fields. The stored row is never updated.
func (l *RunRecordLedger) Append(ctx context.Context, r runrecord.Record) (runrecord.Record, bool, error) {
	if err := r.Validate(); err != nil {
		return runrecord.Record{}, false, err
	}
	tag, err := l.s.pool.Exec(ctx,
		`INSERT INTO cost_records (`+costColumns+`) VALUES ($1,$2,$3,$4,$5,$6,$7,$8,$9,$10,$11,$12,$13,$14,$15)
		 ON CONFLICT (record_id) DO NOTHING`,
		r.ID, string(r.Source), r.SourceRef, r.Repo, r.Feature, r.Change, r.PlanRevision, r.Train, r.Team, r.Role,
		string(r.Outcome), r.At, r.Usage.Tokens, r.Usage.GPUSeconds, r.Usage.CISeconds)
	if err != nil {
		return runrecord.Record{}, false, mapErr("append run record", err)
	}
	if tag.RowsAffected() == 1 {
		return r, true, nil
	}
	var have runrecord.Record
	var source, outcome string
	err = l.s.pool.QueryRow(ctx, `SELECT `+costColumns+` FROM cost_records WHERE record_id = $1`, r.ID).Scan(
		&have.ID, &source, &have.SourceRef, &have.Repo, &have.Feature, &have.Change, &have.PlanRevision, &have.Train,
		&have.Team, &have.Role, &outcome, &have.At, &have.Usage.Tokens, &have.Usage.GPUSeconds, &have.Usage.CISeconds)
	if err != nil {
		return runrecord.Record{}, false, mapErr("read run record", err)
	}
	have.Source, have.Outcome, have.At = runrecord.Source(source), runrecord.Outcome(outcome), have.At.UTC()
	if !have.SameSource(r) {
		return runrecord.Record{}, false, fmt.Errorf("%w: record %s", runrecord.ErrConflict, r.ID)
	}
	return have, false, nil
}

// where builds the WHERE clause and arguments of a filter.
func costWhere(f runrecord.Filter) (string, []any) {
	var conds []string
	var args []any
	add := func(cond string, v any) {
		args = append(args, v)
		conds = append(conds, strings.ReplaceAll(cond, "?", "$"+strconv.Itoa(len(args))))
	}
	for _, c := range []struct{ col, v string }{
		{"feature", f.Feature}, {"change", f.Change}, {"plan_revision", f.PlanRevision}, {"team", f.Team}, {"train", f.Train},
	} {
		if c.v != "" {
			add(c.col+" = ?", c.v)
		}
	}
	if !f.From.IsZero() {
		add("recorded_at >= ?", f.From)
	}
	if !f.To.IsZero() {
		add("recorded_at < ?", f.To)
	}
	if len(conds) == 0 {
		return "", nil
	}
	return " WHERE " + strings.Join(conds, " AND "), args
}

const costSums = `COUNT(*), SUM(tokens)::numeric::text, SUM(gpu_seconds)::numeric::text, SUM(ci_seconds)::numeric::text,
 SUM(tokens) FILTER (WHERE outcome = 'failed')::numeric::text, SUM(gpu_seconds) FILTER (WHERE outcome = 'failed')::numeric::text,
 SUM(ci_seconds) FILTER (WHERE outcome = 'failed')::numeric::text`

func scanTotals(row pgx.Row, key *string) (runrecord.Totals, error) {
	var t runrecord.Totals
	var sums [6]*string
	dest := []any{&t.Records, &sums[0], &sums[1], &sums[2], &sums[3], &sums[4], &sums[5]}
	if key != nil {
		dest = append([]any{key}, dest...)
	}
	if err := row.Scan(dest...); err != nil {
		return runrecord.Totals{}, mapErr("sum run records", err)
	}
	var out [6]int64
	for i, s := range sums {
		if s == nil {
			continue
		}
		v, err := numericToInt64(*s)
		if err != nil {
			return runrecord.Totals{}, err
		}
		out[i] = v
	}
	t.All = runrecord.Usage{Tokens: out[0], GPUSeconds: out[1], CISeconds: out[2]}
	t.Failed = runrecord.Usage{Tokens: out[3], GPUSeconds: out[4], CISeconds: out[5]}
	return t, nil
}

// numericToInt64 converts the text of a PostgreSQL numeric sum. A value above the largest int64 is
// [runrecord.ErrOverflow], not a store error: the totals are what overflowed.
func numericToInt64(s string) (int64, error) {
	n, ok := new(big.Int).SetString(s, 10)
	if !ok || n.Sign() < 0 {
		return 0, fmt.Errorf("%w: sum %q is not a non-negative integer", runrecord.ErrInvalid, s)
	}
	if !n.IsInt64() {
		return 0, runrecord.ErrOverflow
	}
	return n.Int64(), nil
}

// Sum implements [runrecord.Ledger].
func (l *RunRecordLedger) Sum(ctx context.Context, f runrecord.Filter) (runrecord.Totals, error) {
	if err := f.Validate(); err != nil {
		return runrecord.Totals{}, err
	}
	where, args := costWhere(f)
	return scanTotals(l.s.pool.QueryRow(ctx, `SELECT `+costSums+` FROM cost_records`+where, args...), nil)
}

// SumBy implements [runrecord.Ledger].
func (l *RunRecordLedger) SumBy(ctx context.Context, f runrecord.Filter, d runrecord.Dim) (map[string]runrecord.Totals, error) {
	if err := f.Validate(); err != nil {
		return nil, err
	}
	var col string
	switch d {
	case runrecord.DimFeature:
		col = "feature"
	case runrecord.DimTeam:
		col = "team"
	case runrecord.DimTrain:
		col = "train"
	default:
		return nil, fmt.Errorf("%w: unknown dimension %q", runrecord.ErrInvalid, string(d))
	}
	where, args := costWhere(f)
	rows, err := l.s.pool.Query(ctx, `SELECT `+col+`, `+costSums+` FROM cost_records`+where+` GROUP BY `+col, args...)
	if err != nil {
		return nil, mapErr("sum run records by "+col, err)
	}
	defer rows.Close()
	out := map[string]runrecord.Totals{}
	for rows.Next() {
		var key string
		t, err := scanTotals(rows, &key)
		if err != nil {
			return nil, err
		}
		out[key] = t
	}
	if err := rows.Err(); err != nil {
		return nil, mapErr("sum run records by "+col, err)
	}
	return out, nil
}
