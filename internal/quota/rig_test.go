// Copyright 2026 The Lightsout Authors
// SPDX-License-Identifier: Apache-2.0

package quota

import (
	"bytes"
	"context"
	"crypto/rand"
	"encoding/hex"
	"log/slog"
	"net/url"
	"os"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/jackc/pgx/v5"

	"github.com/elliott-davis/lightsout/internal/install"
	"github.com/elliott-davis/lightsout/internal/store"
	"github.com/elliott-davis/lightsout/internal/store/memstore"
	"github.com/elliott-davis/lightsout/internal/store/pgstore"
)

const (
	oldQuotas = "quotas:\n  teams: [{ teamId: \"github:team:9876\", agentSessions: 4, ciRuns: 8 }]\n  defaultTeam: { agentSessions: 2, ciRuns: 4 }\n  ciRunsPerPRPerHour: 6\n"
	// teamA is the one configured team: one session and one CI run at a time, repos 111 and 112.
	teamA     = Team("github:team:42")
	installID = "9f9f9f9f9f9f9f9f9f9f9f9f9f9f9f9f9f9f9f9f"
)

func quotasBlock(sessions, ciRuns, perHour int) string {
	return "quotas:\n  teams: [{ teamId: \"github:team:42\", agentSessions: " + itoa(sessions) + ", ciRuns: " + itoa(ciRuns) +
		", repos: [\"111\", \"112\"] }]\n  defaultTeam: { agentSessions: 3, ciRuns: 2 }\n  ciRunsPerPRPerHour: " + itoa(perHour) + "\n"
}

func itoa(n int) string { return string(appendInt(nil, n)) }

func appendInt(b []byte, n int) []byte {
	if n >= 10 {
		b = appendInt(b, n/10)
	}
	return append(b, byte('0'+n%10))
}

// loadInstall loads the install fixture with its quotas block replaced.
func loadInstall(t *testing.T, sessions, ciRuns, perHour int) *install.Config {
	t.Helper()
	data, err := os.ReadFile("../install/testdata/valid.yaml")
	if err != nil {
		t.Fatal(err)
	}
	if !bytes.Contains(data, []byte(oldQuotas)) {
		t.Fatal("the install fixture's quotas block changed: update oldQuotas")
	}
	data = bytes.Replace(data, []byte(oldQuotas), []byte(quotasBlock(sessions, ciRuns, perHour)), 1)
	cfg, err := install.Parse(data)
	if err != nil {
		t.Fatal(err)
	}
	cfg, err = cfg.WithRevision(installID)
	if err != nil {
		t.Fatal(err)
	}
	return cfg
}

// source is a mutable InstallSource.
type source struct {
	mu    sync.Mutex
	cfg   *install.Config
	calls int
}

func (s *source) Current(context.Context) (*install.Config, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.calls++
	return s.cfg, nil
}

func (s *source) set(cfg *install.Config) {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.cfg = cfg
}

func (s *source) count() int {
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.calls
}

// clock is a test clock that only moves when told.
type clock struct {
	mu sync.Mutex
	t  time.Time
}

func newClock() *clock { return &clock{t: time.Date(2026, 11, 25, 12, 0, 0, 0, time.UTC)} }

func (c *clock) Now() time.Time {
	c.mu.Lock()
	defer c.mu.Unlock()
	return c.t
}

func (c *clock) Advance(d time.Duration) {
	c.mu.Lock()
	defer c.mu.Unlock()
	c.t = c.t.Add(d)
}

// countingStore counts transactions and can fail them.
type countingStore struct {
	store.Store
	txs atomic.Int64
	err error
}

func (s *countingStore) Tx(ctx context.Context, fn func(context.Context, store.Txn) error) error {
	s.txs.Add(1)
	if s.err != nil {
		return s.err
	}
	return s.Store.Tx(ctx, fn)
}

type storeMaker func(t *testing.T, clock func() time.Time) store.Store

func memStore(t *testing.T, clock func() time.Time) store.Store {
	t.Helper()
	st, err := memstore.New(clock)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = st.Close() })
	return st
}

func needPG(t *testing.T) string {
	t.Helper()
	base := os.Getenv("LIGHTSOUT_TEST_POSTGRES_URL")
	if base == "" {
		t.Skip("LIGHTSOUT_TEST_POSTGRES_URL is not set: skipping the PostgreSQL quota tests")
	}
	return base
}

// openPG creates a database of its own, migrates it and opens a store on it.
func openPG(t *testing.T, base string, clock func() time.Time) store.Store {
	t.Helper()
	var b [6]byte
	if _, err := rand.Read(b[:]); err != nil {
		t.Fatal(err)
	}
	name := "lo_q_" + hex.EncodeToString(b[:])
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

// rig is a Quota over a store, with a test clock and a recording sleep.
type rig struct {
	t      *testing.T
	q      *Quota
	st     store.Store
	clk    *clock
	src    *source
	sleeps *sleepLog
}

type sleepLog struct {
	mu sync.Mutex
	d  []time.Duration
}

func (s *sleepLog) add(d time.Duration) {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.d = append(s.d, d)
}

func (s *sleepLog) all() []time.Duration {
	s.mu.Lock()
	defer s.mu.Unlock()
	return append([]time.Duration(nil), s.d...)
}

func quotaOver(t *testing.T, st store.Store, clk *clock, src *source, sl *sleepLog, cfg Config) *Quota {
	t.Helper()
	q, err := New(Deps{
		Store: st, Install: src, Now: clk.Now,
		Sleep: func(ctx context.Context, d time.Duration) error {
			sl.add(d)
			return ctx.Err()
		},
		Jitter: func() float64 { return 0.5 },
		Logger: slog.New(slog.DiscardHandler),
	}, cfg)
	if err != nil {
		t.Fatal(err)
	}
	return q
}

// newRig returns a rig with team 42 at 1 session and 1 CI run, 2 CI runs per hour, over a store from mk.
func newRig(t *testing.T, mk storeMaker, cfg Config) *rig {
	t.Helper()
	clk := newClock()
	st := mk(t, clk.Now)
	src := &source{cfg: loadInstall(t, 1, 1, 2)}
	sl := &sleepLog{}
	return &rig{t: t, q: quotaOver(t, st, clk, src, sl, cfg), st: st, clk: clk, src: src, sleeps: sl}
}

// sibling returns another Quota over the same store, clock and install source: another factory instance.
func (r *rig) sibling() *Quota {
	r.t.Helper()
	return quotaOver(r.t, r.st, r.clk, r.src, &sleepLog{}, Config{})
}

// team reads and decodes a team row.
func (r *rig) team() *teamLedger {
	r.t.Helper()
	var led *teamLedger
	err := r.st.Tx(r.t.Context(), func(ctx context.Context, tx store.Txn) error {
		row, err := tx.Get(ctx, store.KindQuota, string(teamA))
		if err != nil {
			return err
		}
		led, err = decodeTeam(teamA, row)
		return err
	})
	if err != nil {
		r.t.Fatalf("read team %s: %v", teamA, err)
	}
	return led
}

// ci reads and decodes the ci-rate row of run.
func (r *rig) ci(run CIRun) *ciLedger {
	r.t.Helper()
	id := ciRowID(run)
	var led *ciLedger
	err := r.st.Tx(r.t.Context(), func(ctx context.Context, tx store.Txn) error {
		row, err := tx.Get(ctx, store.KindCIRate, id)
		if err != nil {
			return err
		}
		led, err = decodeCI(id, row)
		return err
	})
	if err != nil {
		r.t.Fatalf("read ci row: %v", err)
	}
	return led
}

func nopLogger() *slog.Logger { return slog.New(slog.DiscardHandler) }

// loadInstallWithout loads the install fixture with team 42 listing no repos, so every repo is its own team.
func loadInstallWithout(t *testing.T) *install.Config {
	t.Helper()
	data, err := os.ReadFile("../install/testdata/valid.yaml")
	if err != nil {
		t.Fatal(err)
	}
	block := "quotas:\n  teams: [{ teamId: \"github:team:42\", agentSessions: 1, ciRuns: 1 }]\n  defaultTeam: { agentSessions: 3, ciRuns: 2 }\n  ciRunsPerPRPerHour: 2\n"
	data = bytes.Replace(data, []byte(oldQuotas), []byte(block), 1)
	cfg, err := install.Parse(data)
	if err != nil {
		t.Fatal(err)
	}
	cfg, err = cfg.WithRevision(installID)
	if err != nil {
		t.Fatal(err)
	}
	return cfg
}

// pgMaker returns a storeMaker that opens a database of its own on base.
func pgMaker(base string) storeMaker {
	return func(t *testing.T, clk func() time.Time) store.Store {
		t.Helper()
		return openPG(t, base, clk)
	}
}
