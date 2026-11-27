// Copyright 2026 The Lightsout Authors
// SPDX-License-Identifier: Apache-2.0

package pgstore

import (
	"context"

	"github.com/jackc/pgx/v5/pgxpool"
)

// DirtySubjectsQuery exposes the repair scan's SQL to the external tests, which EXPLAIN it.
func DirtySubjectsQuery() string { return dirtySubjectsQuery() }

// HoldoutPool and WorkerPool expose the pools to the external tests, which check their session settings.
func (s *Store) HoldoutPool() *pgxpool.Pool { return s.holdout }

func (s *Store) WorkerPool() *pgxpool.Pool { return s.pool }

// WithBeforeChainAppend returns a copy of b that calls f after an Update's state is verified and before its staged
// audit records are appended.
func (b *HoldoutBackend) WithBeforeChainAppend(f func(context.Context)) *HoldoutBackend {
	c := *b
	c.beforeChainAppend = f
	return &c
}
