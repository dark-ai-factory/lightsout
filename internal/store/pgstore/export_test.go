// Copyright 2026 The Lightsout Authors
// SPDX-License-Identifier: Apache-2.0

package pgstore

import "github.com/jackc/pgx/v5/pgxpool"

// DirtySubjectsQuery exposes the repair scan's SQL to the external tests, which EXPLAIN it.
func DirtySubjectsQuery() string { return dirtySubjectsQuery() }

// HoldoutPool and WorkerPool expose the pools to the external tests, which check their session settings.
func (s *Store) HoldoutPool() *pgxpool.Pool { return s.holdout }

func (s *Store) WorkerPool() *pgxpool.Pool { return s.pool }
