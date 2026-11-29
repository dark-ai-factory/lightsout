// Copyright 2026 The Lightsout Authors
// SPDX-License-Identifier: Apache-2.0

package breaker

import (
	"context"
	crand "crypto/rand"
	"encoding/hex"
	"errors"
	"log/slog"
	"net/url"
	"os"
	"sync"
	"testing"
	"time"

	"github.com/jackc/pgx/v5"
	"golang.org/x/sync/errgroup"

	"github.com/elliott-davis/lightsout/internal/store"
	"github.com/elliott-davis/lightsout/internal/store/pgstore"
)

func needPG(t *testing.T) string {
	t.Helper()
	base := os.Getenv("LIGHTSOUT_TEST_POSTGRES_URL")
	if base == "" {
		t.Skip("LIGHTSOUT_TEST_POSTGRES_URL is not set: skipping the PostgreSQL breaker tests")
	}
	return base
}

// openPG creates a database of its own, migrates it and opens a store on it.
func openPG(t *testing.T, base string, clock func() time.Time) store.Store {
	t.Helper()
	var b [6]byte
	if _, err := crand.Read(b[:]); err != nil {
		t.Fatal(err)
	}
	name := "lo_b_" + hex.EncodeToString(b[:])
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
		URL: u.String(), Clock: clock, AllowOwnerRuntime: true, Logger: slog.New(slog.DiscardHandler), MaxConns: 8, ReservedConns: 1, HoldoutConns: 1,
	})
	if err != nil {
		t.Fatalf("open store: %v", err)
	}
	t.Cleanup(func() { _ = st.Close() })
	return st
}

func newPGRig(t *testing.T, tm timers) *rig {
	t.Helper()
	base := needPG(t)
	return newRigOn(t, tm, func(t *testing.T) store.Store {
		t.Helper()
		return openPG(t, base, func() time.Time { return epoch })
	})
}

func TestBreaker_ConcurrentObserves_PG(t *testing.T) { // COST-4
	t.Parallel()
	r := newPGRig(t, testTimers)
	d := decide(headA, failed("ci", "run1", "1", "job1"))
	var mu sync.Mutex
	var errs []error
	var g errgroup.Group
	for range 2 {
		g.Go(func() error {
			if _, err := r.observe(d); err != nil {
				mu.Lock()
				errs = append(errs, err)
				mu.Unlock()
			}
			return nil
		})
	}
	_ = g.Wait()
	for _, err := range errs {
		if !errors.Is(err, store.ErrConflict) {
			t.Errorf("a losing Observe returned %v, want a wrapped store.ErrConflict", err)
		}
	}
	if len(errs) > 1 {
		t.Errorf("%d of 2 observers failed", len(errs))
	}
	// The loser retries, as a caller does: the execution counts once.
	r.mustObserve(d)
	if g := r.status().Gates; len(g) != 1 || g[0].Streak != 1 {
		t.Errorf("gates = %+v, want one gate with a streak of 1", g)
	}
}

func TestBreaker_ObserveTripAudit_PG(t *testing.T) { // COST-4, COST-7
	t.Parallel()
	r := newPGRig(t, timers{same: 2})
	r.mustObserve(decide(headA, failed("ci", "run1", "1", "job1")))
	st := r.mustObserve(decide(headA, failed("ci", "run1", "2", "job2")))
	if !st.Tripped() || !st.Stopped || !st.Escalated {
		t.Fatalf("status = %+v, want a settled trip", st)
	}
	for _, target := range []string{"breaker-tripped", "breaker-stopped", "breaker-escalated"} {
		if n := len(r.auditsOf(target)); n != 1 {
			t.Errorf("%s records = %d, want 1", target, n)
		}
	}
	if e := r.auditsOf("breaker-tripped")[0]; e.Attrs["reason"] != "same-gate-failures" || e.Attrs["run_attempt"] != "2" || e.Attrs["job_id"] != "job2" {
		t.Errorf("tripped attrs = %v", e.Attrs)
	}
	if n := len(r.audits()); n != 3 {
		t.Errorf("breaker audit records = %d, want 3", n)
	}
}
