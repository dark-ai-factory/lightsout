// Copyright 2026 The Lightsout Authors
// SPDX-License-Identifier: Apache-2.0

package pgstore_test

import (
	"context"
	"crypto/rand"
	"encoding/hex"
	"net/url"
	"strings"
	"testing"
	"time"

	"github.com/jackc/pgx/v5"

	"github.com/elliott-davis/lightsout/internal/store"
	"github.com/elliott-davis/lightsout/internal/store/pgstore"
	"github.com/elliott-davis/lightsout/internal/store/storetest"
)

// ownDatabase creates a database with extra CREATE DATABASE options, dropped by name when the test ends.
func ownDatabase(t *testing.T, base, options string) string {
	t.Helper()
	var b [6]byte
	if _, err := rand.Read(b[:]); err != nil {
		t.Fatal(err)
	}
	name := "lo_scan_" + hex.EncodeToString(b[:])
	su, err := pgx.Connect(t.Context(), base)
	if err != nil {
		t.Fatal(err)
	}
	if _, err = su.Exec(t.Context(), "CREATE DATABASE "+name+" "+options); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() {
		ctx := context.WithoutCancel(t.Context())
		_, _ = su.Exec(ctx, "DROP DATABASE IF EXISTS "+name+" WITH (FORCE)")
		_ = su.Close(ctx)
	})
	u, err := url.Parse(base)
	if err != nil {
		t.Fatal(err)
	}
	u.Path = "/" + name
	return u.String()
}

// The repair scan's order is byte order of the key whatever the database's locale: in a database whose default
// collation is ICU en-US ("a" sorts before "B"), the order and cursor cases must still pass. Without COLLATE "C" in
// the query they fail. NFR-5.
func TestDirtySubjectsByteOrderInAnICUDatabase_PG(t *testing.T) {
	base := baseURL(t)
	storetest.RunCases(t, func(t *testing.T, clock func() time.Time) store.Store {
		t.Helper()
		u := ownDatabase(t, base, `TEMPLATE template0 LOCALE_PROVIDER icu ICU_LOCALE 'en-US' LOCALE 'en_US.utf8'`)
		return open(t, newSchemaAt(t, u), clock, nil)
	}, "Subjects_DirtyOrderAndLimit_NFR5", "Subjects_DirtyCursor_NFR5", "Subjects_DirtyLimit_NFR5")
}

// The repair scan never reads the whole table: with 200k settled subjects and a few dirty ones, the plan uses the
// partial indexes, not a sequential scan of subject_sched, and does not scan work_items. NFR-5.
func TestDirtySubjectsScanUsesIndexes_PG(t *testing.T) {
	base := baseURL(t)
	u := ownDatabase(t, base, "")
	migrate(t, u, "")
	c, err := pgx.Connect(t.Context(), u)
	if err != nil {
		t.Fatal(err)
	}
	defer c.Close(context.WithoutCancel(t.Context()))
	mustExec(t, c, `INSERT INTO subject_sched (forge, repo, subject_type, subject_id, version, wanted, done, allocated, outstanding)
		SELECT 'gh', 'r'||(g%50), 'comment', 'c'||g, 1, 1, 1, 1, '' FROM generate_series(1,200000) g`)
	mustExec(t, c, `INSERT INTO subject_sched (forge, repo, subject_type, subject_id, version, wanted, done, allocated, outstanding)
		SELECT 'gh', 'r1', 'comment', 'd'||g, 1, 2, 1, 1, '' FROM generate_series(1,50) g`)
	mustExec(t, c, `INSERT INTO subject_sched (forge, repo, subject_type, subject_id, version, wanted, done, allocated, outstanding)
		SELECT 'gh', 'r2', 'comment', 'o'||g, 1, 2, 1, 1, 'reread/'||g FROM generate_series(1,2000) g`)
	// Work items: many completed (the table only grows), a few dead, as in a long-running install.
	mustExec(t, c, `INSERT INTO work_items (key, kind, payload, completed) SELECT 'done/'||g, 'x', '{}', true FROM generate_series(1,100000) g`)
	mustExec(t, c, `INSERT INTO work_items (key, kind, payload, dead, dead_reason) SELECT 'reread/'||g, 'x', '{}', true, 'x' FROM generate_series(1,5) g`)
	mustExec(t, c, `ANALYZE subject_sched`)
	mustExec(t, c, `ANALYZE work_items`)
	rows, err := c.Query(t.Context(), "EXPLAIN (COSTS OFF) "+pgstore.DirtySubjectsQuery(), 100, "", "", "", "")
	if err != nil {
		t.Fatal(err)
	}
	var lines []string
	for rows.Next() {
		var l string
		if err = rows.Scan(&l); err != nil {
			t.Fatal(err)
		}
		lines = append(lines, l)
	}
	plan := strings.Join(lines, "\n")
	t.Logf("plan:\n%s", plan)
	if strings.Contains(plan, "Seq Scan on subject_sched") {
		t.Fatalf("the repair scan reads subject_sched sequentially:\n%s", plan)
	}
	if strings.Contains(plan, "Seq Scan on work_items") {
		t.Fatalf("the repair scan reads work_items sequentially:\n%s", plan)
	}
}
