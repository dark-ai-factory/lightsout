// Copyright 2026 The Lightsout Authors
// SPDX-License-Identifier: Apache-2.0

package innerloop_test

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
	"github.com/elliott-davis/lightsout/internal/store/pgstore"
)

// pgStore makes a store on a database of its own, migrated, whose time comes from clock.
func pgStore(t *testing.T, clock func() time.Time) store.Store {
	t.Helper()
	base := os.Getenv("LIGHTSOUT_TEST_POSTGRES_URL")
	if base == "" {
		t.Skip("LIGHTSOUT_TEST_POSTGRES_URL is not set: skipping the PostgreSQL innerloop tests")
	}
	var b [6]byte
	if _, err := crand.Read(b[:]); err != nil {
		t.Fatal(err)
	}
	name := "lo_i_" + hex.EncodeToString(b[:])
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
		URL: u.String(), Clock: clock, AllowOwnerRuntime: true, Logger: slog.New(slog.DiscardHandler), MaxConns: 4, ReservedConns: 1, HoldoutConns: 1,
	})
	if err != nil {
		t.Fatalf("open store: %v", err)
	}
	t.Cleanup(func() { _ = st.Close() })
	return st
}

func TestPG_Accept_RequiresReproducedRecentGreen(t *testing.T) { // AGT-8
	t.Parallel()
	testAcceptRequiresReproducedRecentGreen(t, pgStore)
}

func TestPG_Accept_RefusedWhenRecordMovesDuringGreen(t *testing.T) { // AGT-8, SEC-11
	t.Parallel()
	testAcceptRefusedWhenRecordMovesDuringGreen(t, pgStore)
}

func TestPG_Propose_RecordedOnce(t *testing.T) { // AGT-8
	t.Parallel()
	testProposeRecordedOnce(t, pgStore)
}

func TestPG_Flag_FallsBackToCI(t *testing.T) { // AGT-8
	t.Parallel()
	testFlagFallsBackToCI(t, pgStore)
}

func TestPG_Flag_StaleGenerationCannotFlagReplacement(t *testing.T) { // AGT-8
	t.Parallel()
	testFlagStaleGeneration(t, pgStore)
}
