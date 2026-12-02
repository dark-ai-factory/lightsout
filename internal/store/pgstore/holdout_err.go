// Copyright 2026 The Lightsout Authors
// SPDX-License-Identifier: Apache-2.0

package pgstore

import (
	"context"
	"errors"
	"fmt"

	"github.com/jackc/pgx/v5/pgconn"

	"github.com/elliott-davis/lightsout/internal/holdout"
	"github.com/elliott-davis/lightsout/internal/store"
)

// holdoutErr turns a failure of a holdout statement into an error that is safe to return and log (AGT-2, INT-6).
// The driver's PgError carries the server's message, detail and constraint values, which for these tables can hold
// private bytes (a unique violation's detail echoes the offending key, a failed parameter is quoted), so none of its
// text is forwarded and the PgError is never wrapped: errors.As cannot reach it from the result.
//
// Context errors and the holdout sentinels pass through. A unique violation is [holdout.ErrConflict] naming only the
// constraint, which is a schema name. Deadlocks, serialization failures and lock timeouts are [store.ErrRetry].
// A restrict violation, which the append-only and holdout guard triggers raise, is [holdout.ErrConflict] too.
// Values PostgreSQL cannot hold or check constraints are [holdout.ErrInvalid]. Everything else is a generic database
// error with its SQLSTATE.
func holdoutErr(op string, err error) error {
	if err == nil {
		return nil
	}
	// Only the sentinel is wrapped: a cancelled statement's error can carry the driver's PgError.
	if errors.Is(err, context.Canceled) {
		return fmt.Errorf("%s: %w", op, context.Canceled)
	}
	if errors.Is(err, context.DeadlineExceeded) {
		return fmt.Errorf("%s: %w", op, context.DeadlineExceeded)
	}
	for _, s := range []error{
		holdout.ErrInvalid, holdout.ErrConflict, holdout.ErrNotFound, holdout.ErrDenied, holdout.ErrAudit, store.ErrRetry,
	} {
		if errors.Is(err, s) {
			return err
		}
	}
	var pe *pgconn.PgError
	if !errors.As(err, &pe) {
		return fmt.Errorf("%s: database error", op)
	}
	switch pe.Code {
	case "23505":
		return fmt.Errorf("%s: %w (constraint %s)", op, holdout.ErrConflict, pe.ConstraintName)
	case "23001":
		return fmt.Errorf("%s: %w (SQLSTATE %s)", op, holdout.ErrConflict, pe.Code)
	case sqlDeadlock, sqlSerialization, sqlLockTimeout:
		return fmt.Errorf("%s: %w (SQLSTATE %s)", op, store.ErrRetry, pe.Code)
	case "22021", "22P05", "22P02", "22003", "22008", "23514":
		return fmt.Errorf("%s: %w (SQLSTATE %s)", op, holdout.ErrInvalid, pe.Code)
	}
	return fmt.Errorf("%s: database error (SQLSTATE %s)", op, pe.Code)
}

// SQLSTATEs that mean "try again": a deadlock, a serialization failure and a lock timeout.
const (
	sqlDeadlock      = "40P01"
	sqlSerialization = "40001"
	sqlLockTimeout   = "55P03"
)
