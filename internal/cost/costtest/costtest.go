// Copyright 2026 The Lightsout Authors
// SPDX-License-Identifier: Apache-2.0

// Package costtest is test support for the cost packages: an install config with a listed team and a budget, a
// settable install source and clock, and a PostgreSQL store opener.
package costtest

import (
	"bytes"
	"context"
	"crypto/rand"
	"encoding/hex"
	"log/slog"
	"net/url"
	"os"
	"path/filepath"
	"runtime"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/jackc/pgx/v5"

	"github.com/elliott-davis/lightsout/internal/install"
	"github.com/elliott-davis/lightsout/internal/store/pgstore"
)

const (
	oldQuotas = "quotas:\n  teams: [{ teamId: \"github:team:9876\", agentSessions: 4, ciRuns: 8 }]\n  defaultTeam: { agentSessions: 2, ciRuns: 4 }\n  ciRunsPerPRPerHour: 6\n"
	// Team is the one listed team.
	Team = "github:team:42"
	// Listed is a repo charged to Team.
	Listed = "111"
	// Listed2 is another repo charged to Team.
	Listed2 = "112"
	// BudgetTokens is Team's monthly token budget in the install with budgets.
	BudgetTokens = 1000
	// BudgetCIMinutes is Team's monthly CI-minute budget in the install with budgets.
	BudgetCIMinutes = 10
)

// Install loads the install fixture with team Team listed (repos Listed and Listed2) and, if budgets, its monthly budget.
func Install(t *testing.T, budgets bool) *install.Config {
	t.Helper()
	return InstallRepos(t, budgets, []string{Listed, Listed2})
}

// InstallRepos is [Install] with the repos that team Team lists. An empty list lists none.
func InstallRepos(t *testing.T, budgets bool, repos []string) *install.Config {
	t.Helper()
	quoted := make([]string, len(repos))
	for i, r := range repos {
		quoted[i] = "\"" + r + "\""
	}
	_, file, _, _ := runtime.Caller(0)
	data, err := os.ReadFile(filepath.Join(filepath.Dir(file), "..", "..", "install", "testdata", "valid.yaml"))
	if err != nil {
		t.Fatal(err)
	}
	if !bytes.Contains(data, []byte(oldQuotas)) {
		t.Fatal("the install fixture's quotas block changed: update oldQuotas")
	}
	block := "quotas:\n  teams: [{ teamId: \"" + Team + "\", agentSessions: 3, ciRuns: 3, repos: [" + strings.Join(quoted, ", ") + "] }]\n" +
		"  defaultTeam: { agentSessions: 2, ciRuns: 4 }\n  ciRunsPerPRPerHour: 6\n"
	if budgets {
		block += "budgets:\n  teams: [{ teamId: \"" + Team + "\", tokens: 1000, ciMinutes: 10 }]\n"
	}
	cfg, err := install.Parse(bytes.Replace(data, []byte(oldQuotas), []byte(block), 1))
	if err != nil {
		t.Fatalf("parse install fixture: %v", err)
	}
	return cfg
}

// Source is a settable install source.
type Source struct {
	mu  sync.Mutex
	cfg *install.Config
}

// NewSource returns a source that reads cfg.
func NewSource(cfg *install.Config) *Source { return &Source{cfg: cfg} }

// Current implements the install source of cost and notify.
func (s *Source) Current(context.Context) (*install.Config, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.cfg, nil
}

// Set replaces the config.
func (s *Source) Set(cfg *install.Config) {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.cfg = cfg
}

// Clock is a settable clock.
type Clock struct {
	mu sync.Mutex
	t  time.Time
}

// NewClock returns a clock at t.
func NewClock(t time.Time) *Clock { return &Clock{t: t} }

// Now returns the time.
func (c *Clock) Now() time.Time {
	c.mu.Lock()
	defer c.mu.Unlock()
	return c.t
}

// Advance moves the clock on.
func (c *Clock) Advance(d time.Duration) {
	c.mu.Lock()
	defer c.mu.Unlock()
	c.t = c.t.Add(d)
}

// Set moves the clock to t.
func (c *Clock) Set(t time.Time) {
	c.mu.Lock()
	defer c.mu.Unlock()
	c.t = t
}

// PGBase returns the PostgreSQL test URL, or skips the test.
func PGBase(t *testing.T) string {
	t.Helper()
	base := os.Getenv("LIGHTSOUT_TEST_POSTGRES_URL")
	if base == "" {
		t.Skip("LIGHTSOUT_TEST_POSTGRES_URL is not set: skipping the PostgreSQL cost tests")
	}
	return base
}

// OpenPG creates a database of its own, migrates it and opens a store on it.
func OpenPG(t *testing.T, clock func() time.Time) *pgstore.Store {
	t.Helper()
	base := PGBase(t)
	var b [6]byte
	if _, err := rand.Read(b[:]); err != nil {
		t.Fatal(err)
	}
	name := "lo_c_" + hex.EncodeToString(b[:])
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
