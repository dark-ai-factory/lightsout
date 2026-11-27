// Copyright 2026 The Lightsout Authors
// SPDX-License-Identifier: Apache-2.0

package secregress_test

import (
	"context"
	crand "crypto/rand"
	"encoding/hex"
	"log/slog"
	"net/url"
	"os"
	"testing"
	"time"

	"github.com/jackc/pgx/v5"

	"github.com/elliott-davis/lightsout/internal/store"
	"github.com/elliott-davis/lightsout/internal/store/memstore"
	"github.com/elliott-davis/lightsout/internal/store/pgstore"
)

// storeMaker makes a store whose time comes from clock.
type storeMaker func(t *testing.T, clock func() time.Time) store.Store

// forEachStore runs fn once over the in-memory store and once over PostgreSQL. The PostgreSQL run is skipped when
// LIGHTSOUT_TEST_POSTGRES_URL is unset, and `make test-postgres` fails on any skip.
func forEachStore(t *testing.T, fn func(t *testing.T, mk storeMaker)) {
	t.Helper()
	t.Run("mem", func(t *testing.T) {
		t.Parallel()
		fn(t, memStore)
	})
	t.Run("pg", func(t *testing.T) {
		t.Parallel()
		base := os.Getenv("LIGHTSOUT_TEST_POSTGRES_URL")
		if base == "" {
			t.Skip("LIGHTSOUT_TEST_POSTGRES_URL is not set: skipping the PostgreSQL SEC-11 tests")
		}
		fn(t, func(t *testing.T, clock func() time.Time) store.Store {
			t.Helper()
			return openPG(t, base, clock)
		})
	})
}

func memStore(t *testing.T, clock func() time.Time) store.Store {
	t.Helper()
	st, err := memstore.New(clock)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = st.Close() })
	return st
}

// openPG creates a database of its own, migrates it and opens a store on it. The database is dropped on cleanup.
func openPG(t *testing.T, base string, clock func() time.Time) *pgstore.Store {
	t.Helper()
	var b [6]byte
	if _, err := crand.Read(b[:]); err != nil {
		t.Fatal(err)
	}
	name := "lo_s_" + hex.EncodeToString(b[:])
	admin, err := pgx.Connect(t.Context(), base)
	if err != nil {
		t.Fatalf("connect to PostgreSQL: %v", err)
	}
	if _, err = admin.Exec(t.Context(), "CREATE DATABASE "+name); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() {
		ctx := context.WithoutCancel(t.Context())
		_, _ = admin.Exec(ctx, "DROP DATABASE IF EXISTS "+name+" WITH (FORCE)")
		_ = admin.Close(ctx)
	})
	u, err := url.Parse(base)
	if err != nil {
		t.Fatal(err)
	}
	u.Path = "/" + name
	if err = pgstore.Migrate(t.Context(), u.String(), ""); err != nil {
		t.Fatalf("migrate: %v", err)
	}
	st, err := pgstore.Open(t.Context(), pgstore.Config{
		URL: u.String(), Clock: clock, AllowOwnerRuntime: true, Logger: slog.New(slog.DiscardHandler),
		MaxConns: 4, ReservedConns: 1, HoldoutConns: 2,
	})
	if err != nil {
		t.Fatalf("open store: %v", err)
	}
	t.Cleanup(func() { _ = st.Close() })
	return st
}
