// Copyright 2026 The Lightsout Authors
// SPDX-License-Identifier: Apache-2.0

package pgstore_test

import (
	"strings"
	"testing"

	"github.com/jackc/pgx/v5"

	"github.com/elliott-davis/lightsout/internal/runrecord"
	"github.com/elliott-davis/lightsout/internal/runrecord/ledgertest"
	"github.com/elliott-davis/lightsout/internal/store/storetest"
)

func costLedger(t *testing.T) (*pgx.Conn, runrecord.Ledger) {
	t.Helper()
	owner := newSchema(t)
	role := newRole(t, -1)
	st := openAsRole(t, owner, role, storetest.NewClock().Now, nil)
	conn, err := pgx.Connect(t.Context(), roleURL(t, owner, role))
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = conn.Close(t.Context()) })
	return conn, st.RunRecords()
}

func TestRunRecords_Conformance_PG(t *testing.T) { // COST-5
	baseURL(t)
	ledgertest.Run(t, func(t *testing.T) runrecord.Ledger {
		t.Helper()
		_, l := costLedger(t)
		return l
	})
}

func TestRunRecords_InsertOnly_PG(t *testing.T) { // COST-5, NFR-4 negative
	baseURL(t)
	conn, l := costLedger(t)
	if _, _, err := l.Append(t.Context(), ledgertest.Session(1)); err != nil {
		t.Fatal(err)
	}
	for _, stmt := range []string{
		`UPDATE cost_records SET tokens = 0`,
		`DELETE FROM cost_records`,
		`TRUNCATE cost_records`,
	} {
		if _, err := conn.Exec(t.Context(), stmt); err == nil {
			t.Errorf("%s succeeded as the runtime role", stmt)
		}
	}
	if got, err := l.Sum(t.Context(), runrecord.Filter{}); err != nil || got.Records != 1 {
		t.Errorf("after the refused statements: %+v, %v", got, err)
	}
}

// TestRunRecords_RuntimeRoleCannotDisableTriggers_PG: the statements that would switch the append-only protection off
// are the owner's, so the runtime role is refused.
func TestRunRecords_RuntimeRoleCannotDisableTriggers_PG(t *testing.T) { // COST-5, SEC-11 negative
	baseURL(t)
	conn, _ := costLedger(t)
	for _, q := range []string{
		`ALTER TABLE cost_records DISABLE TRIGGER USER`,
		`ALTER TABLE cost_records DISABLE TRIGGER cost_records_append_only_row`,
		`DROP TRIGGER cost_records_append_only_row ON cost_records`,
		`DROP TRIGGER cost_records_append_only_stmt ON cost_records`,
		`ALTER TABLE cost_records ENABLE REPLICA TRIGGER cost_records_append_only_row`,
	} {
		if _, err := conn.Exec(t.Context(), q); err == nil {
			t.Errorf("runtime role could run: %s", q)
		}
	}
}

func TestRunRecords_Grants_PG(t *testing.T) { // COST-5
	baseURL(t)
	conn, _ := costLedger(t)
	for priv, want := range map[string]bool{"SELECT": true, "INSERT": true, "UPDATE": false, "DELETE": false, "TRUNCATE": false, "TRIGGER": false, "REFERENCES": false} {
		var got bool
		if err := conn.QueryRow(t.Context(), `SELECT has_table_privilege(current_user, 'cost_records', $1)`, priv).Scan(&got); err != nil {
			t.Fatal(err)
		}
		if got != want {
			t.Errorf("%s on cost_records = %v, want %v", priv, got, want)
		}
	}
}

// TestRunRecords_CheckBackstop_PG: the database refuses a row that breaks an invariant even when the application is
// bypassed.
func TestRunRecords_CheckBackstop_PG(t *testing.T) { // COST-5
	baseURL(t)
	conn, _ := costLedger(t)
	const cols = `record_id, source, source_ref, repo, feature, change, train, team, outcome, recorded_at, tokens, gpu_seconds, ci_seconds`
	id := ledgertest.ID(1)
	ok := []any{id, "session", "session:r", "github:1", "I_f", "", "", "team:a", "succeeded", ledgertest.Base, 1, 1, 0}
	insert := func(args []any) error {
		_, err := conn.Exec(t.Context(), `INSERT INTO cost_records (`+cols+`) VALUES ($1,$2,$3,$4,$5,$6,$7,$8,$9,$10,$11,$12,$13)`, args...)
		return err
	}
	with := func(i int, v any) []any {
		a := append([]any(nil), ok...)
		a[i] = v
		return a
	}
	cases := map[string][]any{
		"id not hex":          with(0, strings.Repeat("g", 64)),
		"unknown source":      with(1, "other"),
		"empty source ref":    with(2, ""),
		"space in repo":       with(3, "a b"),
		"no feature or train": with(4, ""),
		"bad train":           with(6, "a b"),
		"empty team":          with(7, ""),
		"unknown outcome":     with(8, "maybe"),
		"negative tokens":     with(10, -1),
		"tokens too large":    with(10, runrecord.MaxTokens+1),
		"gpu too large":       with(11, runrecord.MaxGPUSeconds+1),
		"ci too large":        with(12, runrecord.MaxCISeconds+1),
		"session with ci":     with(12, 5),
	}
	cases["change without feature"] = with(5, "c1")
	cases["change without feature"][4], cases["change without feature"][6] = "", "train-1"
	ci := with(1, "ci-job")
	ci[10], ci[11], ci[12] = 5, 0, 5
	cases["ci job with tokens"] = ci
	for name, args := range cases {
		if err := insert(args); err == nil {
			t.Errorf("%s: insert succeeded", name)
		}
	}
	// A conflict check aborts nothing: the valid row still goes in.
	if err := insert(ok); err != nil {
		t.Fatalf("valid row: %v", err)
	}
	// A train-only record is valid.
	trainOnly := with(0, ledgertest.ID(2))
	trainOnly[1], trainOnly[10], trainOnly[11], trainOnly[12] = "ci-job", 0, 0, 9
	trainOnly[4], trainOnly[6] = "", "train-1"
	if err := insert(trainOnly); err != nil {
		t.Fatalf("train-only row: %v", err)
	}
}
