// Copyright 2026 The Lightsout Authors
// SPDX-License-Identifier: Apache-2.0

package pgstore_test

import (
	"errors"
	"strconv"
	"strings"
	"testing"
	"time"

	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgconn"

	"github.com/elliott-davis/lightsout/internal/holdout"
)

// sqlRestrict is restrict_violation, which the holdout guard triggers raise.
const sqlRestrict = "23001"

// sqlCode returns the SQLSTATE of err, or "" for nil or a non-database error.
func sqlCode(err error) string {
	var pe *pgconn.PgError
	if errors.As(err, &pe) {
		return pe.Code
	}
	return ""
}

// runRolledBack runs stmts in one transaction as the connection's role, then rolls it back, so each case starts
// from the seeded database. All but the last must succeed; it returns the last statement's error.
func runRolledBack(t *testing.T, c *pgx.Conn, stmts []string) error {
	t.Helper()
	tx, err := c.Begin(t.Context())
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = tx.Rollback(t.Context()) }()
	for i, q := range stmts {
		_, err := tx.Exec(t.Context(), q)
		if i == len(stmts)-1 {
			return err
		}
		if err != nil {
			t.Fatalf("setup %q: %v", q, err)
		}
	}
	return nil
}

func TestHoldoutStatusGuard_PG(t *testing.T) { // INT-9, SEC-11
	baseURL(t)
	e := newHoEnv(t, nil)
	rc := admin(t, e.runURL)
	// The store's own "review and activate" write still commits: the review is written before the status moves.
	seedHoldout(t, e.st)

	const key = `repo = 'github:1' AND issue = 77 AND revision = 'rev-1'`
	setupRev := []string{
		`INSERT INTO holdout_suites (repo, issue) VALUES ('github:1', 77)`,
		`INSERT INTO holdout_revisions (repo, issue, revision, bundle, files, author_principal, author_session, proposed_at)
		 VALUES ('github:1', 77, 'rev-1', '{}', '[]', 'qe', 's1', now())`,
		`INSERT INTO holdout_revision_status (repo, issue, revision, status) VALUES ('github:1', 77, 'rev-1', 'proposed')`,
	}
	review := func(verdict string) string {
		return `INSERT INTO holdout_reviews (repo, issue, revision, reviewer_principal, reviewer_session, verdict, intent_revision, reason, at)
		 VALUES ('github:1', 77, 'rev-1', 'rev', 's2', '` + verdict + `', 'intent-1', '', now())`
	}
	move := func(to string) string {
		return `UPDATE holdout_revision_status SET status = '` + to + `' WHERE ` + key
	}
	// states maps a state to the legal statements that reach it.
	states := map[string][]string{
		"proposed":           nil,
		"proposed-approved":  {review("approve")},
		"proposed-rejecting": {review("reject")},
		"active":             {review("approve"), move("active")},
		"stale":              {review("approve"), move("active"), move("stale")},
		"frozen":             {review("approve"), move("active"), move("frozen-after-failure")},
		"rejected":           {review("reject"), move("rejected")},
		"superseded":         {review("approve"), move("active"), move("superseded")},
	}
	build := func(state string, last ...string) []string {
		out := append([]string{}, setupRev...)
		out = append(out, states[state]...)
		return append(out, last...)
	}
	for _, c := range statusTransitions() {
		name := c.state + " to " + c.to
		if c.legal {
			t.Run("allowed/"+name, func(t *testing.T) {
				if err := runRolledBack(t, rc, build(c.state, move(c.to))); err != nil {
					t.Errorf("refused: %v", err)
				}
			})
			continue
		}
		t.Run("denied/"+name, func(t *testing.T) {
			if got := sqlCode(runRolledBack(t, rc, build(c.state, move(c.to)))); got != sqlRestrict {
				t.Errorf("SQLSTATE = %q, want %s", got, sqlRestrict)
			}
		})
	}
	t.Run("denied/revision key changed", func(t *testing.T) {
		stmt := `UPDATE holdout_revision_status SET revision = 'rev-2' WHERE ` + key
		if got := sqlCode(runRolledBack(t, rc, build("active", stmt))); got != sqlRestrict {
			t.Errorf("SQLSTATE = %q, want %s", got, sqlRestrict)
		}
	})
	t.Run("denied/status row born active", func(t *testing.T) {
		stmts := append(append([]string{}, setupRev[:2]...),
			`INSERT INTO holdout_revisions (repo, issue, revision, bundle, files, author_principal, author_session, proposed_at)
			 VALUES ('github:1', 77, 'rev-2', '{}', '[]', 'qe', 's1', now())`,
			`INSERT INTO holdout_revision_status (repo, issue, revision, status) VALUES ('github:1', 77, 'rev-2', 'active')`)
		if got := sqlCode(runRolledBack(t, rc, stmts)); got != sqlRestrict {
			t.Errorf("SQLSTATE = %q, want %s", got, sqlRestrict)
		}
	})
	t.Run("denied/upsert to active without a review", func(t *testing.T) {
		stmt := `INSERT INTO holdout_revision_status (repo, issue, revision, status) VALUES ('github:1', 77, 'rev-1', 'proposed')
		 ON CONFLICT (repo, issue, revision) DO UPDATE SET status = 'active'`
		if got := sqlCode(runRolledBack(t, rc, build("proposed", stmt))); got != sqlRestrict {
			t.Errorf("SQLSTATE = %q, want %s", got, sqlRestrict)
		}
	})
	t.Run("allowed/no-op update", func(t *testing.T) {
		if err := runRolledBack(t, rc, build("rejected", move("rejected"))); err != nil {
			t.Errorf("refused: %v", err)
		}
	})
	t.Run("allowed/a status row born proposed", func(t *testing.T) {
		if err := runRolledBack(t, rc, build("proposed")[:3:3]); err != nil {
			t.Errorf("refused: %v", err)
		}
	})
}

// transitionCase is one generated (seeded state, target status) pair and whether the trigger must allow it.
type transitionCase struct {
	state, to string
	legal     bool
}

// statusTransitions generates every (from, to) pair with from != to, from each seeded state in the from status.
// Legality comes from holdout.CheckAppendOnly, the Go rule the trigger mirrors, not from a table kept here: the
// seeded state's revision record carries the review it was reached with, and only the status differs after.
func statusTransitions() []transitionCase {
	statuses := []string{"proposed", "active", "rejected", "stale", "frozen-after-failure", "superseded"}
	goStatus := map[string]holdout.Status{
		"proposed":             holdout.StatusProposed,
		"active":               holdout.StatusActive,
		"rejected":             holdout.StatusRejected,
		"stale":                holdout.StatusStale,
		"frozen-after-failure": holdout.StatusFrozen,
		"superseded":           holdout.StatusSuperseded,
	}
	// reviews maps a seeded state to the verdict of the review it carries ("" for none).
	reviews := map[string]holdout.Verdict{
		"proposed-approved":  holdout.VerdictApprove,
		"proposed-rejecting": holdout.VerdictReject,
		"active":             holdout.VerdictApprove,
		"stale":              holdout.VerdictApprove,
		"frozen":             holdout.VerdictApprove,
		"superseded":         holdout.VerdictApprove,
		"rejected":           holdout.VerdictReject,
	}
	legalByGo := func(state, from, to string) bool {
		rec := func(status holdout.Status) *holdout.RevisionRecord {
			r := &holdout.RevisionRecord{Revision: "r", Status: status}
			if v, ok := reviews[state]; ok {
				r.Review = &holdout.ReviewRecord{Verdict: v}
			}
			return r
		}
		before := &holdout.State{Revisions: map[holdout.Revision]*holdout.RevisionRecord{"r": rec(goStatus[from])}}
		after := &holdout.State{Revisions: map[holdout.Revision]*holdout.RevisionRecord{"r": rec(goStatus[to])}}
		return holdout.CheckAppendOnly(before, after) == nil
	}
	// fromStates lists, per status, the seeded states in it: proposed with no review, an approve review and a reject review.
	fromStates := map[string][]string{
		"proposed":             {"proposed", "proposed-approved", "proposed-rejecting"},
		"active":               {"active"},
		"rejected":             {"rejected"},
		"stale":                {"stale"},
		"frozen-after-failure": {"frozen"},
		"superseded":           {"superseded"},
	}
	var out []transitionCase
	for _, from := range statuses {
		for _, state := range fromStates[from] {
			for _, to := range statuses {
				if to == from {
					continue
				}
				out = append(out, transitionCase{state, to, legalByGo(state, from, to)})
			}
		}
	}
	return out
}

func TestHoldoutOutcomeGuard_PG(t *testing.T) { // INT-6, PIP-15, SEC-11
	baseURL(t)
	e := newHoEnv(t, nil)
	seedHoldout(t, e.st) // run-r's only attempt is released
	rev := holdout.Revision("sha256:" + strings.Repeat("1", 64))
	at := time.Date(2026, 11, 25, 12, 0, 0, 0, time.UTC)
	steps := []func(s *holdout.State, tx holdout.WriteTx) error{
		func(s *holdout.State, _ holdout.WriteTx) error { // grant a run
			s.Runs["run-2"] = &holdout.RunState{
				Record:   holdout.RunRecord{RunID: "run-2", Suite: hoSuite(5), SuiteRevision: rev, Assignment: "asg-2a"},
				Attempts: []holdout.AttemptState{{Number: 1, Assignment: "asg-2a", ExpiresAt: at}},
			}
			return nil
		},
		func(s *holdout.State, _ holdout.WriteTx) error { // open and abandon attempt 1, append attempt 2
			run := s.Runs["run-2"]
			a := &run.Attempts[0]
			a.Opened, a.Session, a.ReportBy, a.Abandoned = true, "s-a", at.Add(time.Hour), true
			run.Attempts = append(run.Attempts, holdout.AttemptState{Number: 2, Assignment: "asg-2b", ExpiresAt: at})
			return nil
		},
		func(s *holdout.State, _ holdout.WriteTx) error { // open attempt 2
			a := &s.Runs["run-2"].Attempts[1]
			a.Opened, a.Session, a.ReportBy = true, "s-b", at.Add(time.Hour)
			return nil
		},
	}
	for i, step := range steps {
		if err := e.st.Holdouts().Update(t.Context(), hoSuite(5), step); err != nil {
			t.Fatalf("seed step %d: %v", i, err)
		}
	}
	rc := admin(t, e.runURL)
	ins := func(run string, n int, passed bool, failed string) string {
		p := "false"
		if passed {
			p = "true"
		}
		return `INSERT INTO holdout_outcomes (run_id, number, passed, failed_scenarios) VALUES ('` + run + `', ` + string(rune('0'+n)) + `, ` + p + `, '` + failed + `')`
	}
	denied := map[string]string{
		"a pass on a fenced attempt":                 ins("run-2", 1, true, "{}"),
		"a pass naming a failed scenario":            ins("run-2", 2, true, "{SC-1}"),
		"a pass on a released attempt":               ins("run-r", 1, true, "{}"),
		"a failure on a released attempt":            ins("run-r", 1, false, "{SC-1}"),
		"a fenced pass that also names a scenario":   ins("run-2", 1, true, "{SC-1}"),
		"a pass on a released attempt naming a case": ins("run-r", 1, true, "{SC-1}"),
	}
	for name, q := range denied {
		t.Run("denied/"+name, func(t *testing.T) {
			if got := sqlCode(runRolledBack(t, rc, []string{q})); got != sqlRestrict {
				t.Errorf("SQLSTATE = %q, want %s", got, sqlRestrict)
			}
		})
	}
	allowed := map[string]string{
		"a fenced failure":      ins("run-2", 1, false, "{SC-1}"),
		"a pass on the last":    ins("run-2", 2, true, "{}"),
		"a failure on the last": ins("run-2", 2, false, "{SC-1}"),
	}
	for name, q := range allowed {
		t.Run("allowed/"+name, func(t *testing.T) {
			if err := runRolledBack(t, rc, []string{q}); err != nil {
				t.Errorf("refused: %v", err)
			}
		})
	}
}

func TestHoldoutFilesCountBound_PG(t *testing.T) { // SEC-1, INT-6
	baseURL(t)
	e := newHoEnv(t, nil)
	seedHoldout(t, e.st)
	rev := holdout.Revision("sha256:" + strings.Repeat("1", 64))
	rc := admin(t, e.runURL)
	own := admin(t, e.owner)

	t.Run("the CHECK refuses a count of MaxFiles+1 and accepts MaxFiles", func(t *testing.T) {
		err := runRolledBack(t, rc, []string{`INSERT INTO holdout_blob_sets (repo, issue, revision, file_count) VALUES ('github:1', 5, 'rev-big', ` + strconv.Itoa(holdout.MaxFiles+1) + `)`})
		if got := sqlCode(err); got != "23514" {
			t.Errorf("SQLSTATE = %q, want 23514", got)
		}
		if err := runRolledBack(t, rc, []string{`INSERT INTO holdout_blob_sets (repo, issue, revision, file_count) VALUES ('github:1', 5, 'rev-max', ` + strconv.Itoa(holdout.MaxFiles) + `)`}); err != nil {
			t.Errorf("a set of MaxFiles files was refused: %v", err)
		}
	})

	readFiles := func() error {
		return e.st.Holdouts().View(t.Context(), hoSuite(5), func(_ *holdout.State, tx holdout.ReadTx) error {
			if files, ok := tx.Files(rev); ok || files != nil {
				t.Errorf("Files = %d files, ok=%v; want a fail-closed miss", len(files), ok)
			}
			return nil
		})
	}
	// The owner may drop the constraint (Open checks only at startup); the read must still fail closed.
	mustExec(t, own, `ALTER TABLE holdout_blob_sets DROP CONSTRAINT holdout_blob_sets_file_count_max`)
	mustExec(t, own, `UPDATE holdout_blob_sets SET file_count = 2147483647 WHERE revision = '`+string(rev)+`'`)
	if err := readFiles(); err == nil {
		t.Error("a read of a set counting 2147483647 files succeeded")
	}
	mustExec(t, own, `UPDATE holdout_blob_sets SET file_count = 1 WHERE revision = '`+string(rev)+`'`) // as seeded

	// An extra file row beyond the count, inserted by the runtime role, fails the read closed too.
	mustExec(t, rc, `INSERT INTO holdout_blob_files (repo, issue, revision, ord, path, mode, kind, bytes)
		VALUES ('github:1', 5, '`+string(rev)+`', 1, 'extra_test.go', 420, 'test', '\x78')`)
	err := e.st.Holdouts().View(t.Context(), hoSuite(5), func(_ *holdout.State, tx holdout.ReadTx) error {
		if _, ok := tx.Files(rev); ok {
			t.Error("Files returned a set with more rows than its count")
		}
		return nil
	})
	if err == nil {
		t.Error("a read of a set with an extra file row succeeded")
	}
}

func TestHoldoutPutFilesBound_PG(t *testing.T) { // SEC-1, INT-6
	baseURL(t)
	e := newHoEnv(t, nil)
	seedHoldout(t, e.st)
	rev2 := holdout.Revision("sha256:" + strings.Repeat("2", 64))
	files := make([]holdout.File, holdout.MaxFiles+1)
	for i := range files {
		files[i] = holdout.File{Path: "f_test.go", Mode: 0o644, Kind: holdout.KindTest, Bytes: []byte("x")}
	}
	err := e.st.Holdouts().Update(t.Context(), hoSuite(5), func(_ *holdout.State, tx holdout.WriteTx) error {
		return tx.PutFiles(rev2, files)
	})
	if !errors.Is(err, holdout.ErrInvalid) {
		t.Errorf("PutFiles with MaxFiles+1 files: err = %v, want ErrInvalid", err)
	}
	var n int
	if err := admin(t, e.owner).QueryRow(t.Context(), `SELECT count(*) FROM holdout_blob_sets WHERE revision = $1`, string(rev2)).Scan(&n); err != nil {
		t.Fatal(err)
	}
	if n != 0 {
		t.Errorf("%d blob sets stored for the refused write", n)
	}
}

func TestHoldoutFilesByteBound_PG(t *testing.T) { // SEC-1, INT-6
	baseURL(t)
	e := newHoEnv(t, nil)
	seedHoldout(t, e.st)
	rc := admin(t, e.runURL)
	own := admin(t, e.owner)

	insertFile := func(rev string, ord, size int) string {
		return `INSERT INTO holdout_blob_files (repo, issue, revision, ord, path, mode, kind, bytes)
		 VALUES ('github:1', 5, '` + rev + `', ` + strconv.Itoa(ord) + `, 'big_test.go', 420, 'test', decode(repeat('78', ` + strconv.Itoa(size) + `), 'hex'))`
	}
	insertSet := func(rev string, n int) string {
		return `INSERT INTO holdout_blob_sets (repo, issue, revision, file_count) VALUES ('github:1', 5, '` + rev + `', ` + strconv.Itoa(n) + `)`
	}

	t.Run("the CHECK refuses a file of MaxFileBytes+1 and accepts MaxFileBytes", func(t *testing.T) {
		err := runRolledBack(t, rc, []string{insertSet("rev-big", 1), insertFile("rev-big", 0, holdout.MaxFileBytes+1)})
		if got := sqlCode(err); got != "23514" {
			t.Errorf("SQLSTATE = %q, want 23514", got)
		}
		if err := runRolledBack(t, rc, []string{insertSet("rev-max", 1), insertFile("rev-max", 0, holdout.MaxFileBytes)}); err != nil {
			t.Errorf("a file of MaxFileBytes was refused: %v", err)
		}
	})

	// The owner may drop the constraint (Open checks only at startup); the read must still fail closed.
	mustExec(t, own, `ALTER TABLE holdout_blob_files DROP CONSTRAINT holdout_blob_files_bytes_max`)
	failsClosed := func(t *testing.T, rev holdout.Revision) {
		t.Helper()
		err := e.st.Holdouts().View(t.Context(), hoSuite(5), func(_ *holdout.State, tx holdout.ReadTx) error {
			if files, ok := tx.Files(rev); ok || files != nil {
				t.Errorf("Files = %d files, ok=%v; want a fail-closed miss", len(files), ok)
			}
			return nil
		})
		if err == nil {
			t.Error("View succeeded; want the read error")
		}
	}
	t.Run("a file past MaxFileBytes fails closed", func(t *testing.T) {
		mustExec(t, own, insertSet("rev-bigfile", 1))
		mustExec(t, own, insertFile("rev-bigfile", 0, holdout.MaxFileBytes+1))
		failsClosed(t, holdout.Revision("rev-bigfile"))
	})
	t.Run("a bundle past MaxBundleBytes fails closed", func(t *testing.T) {
		n := holdout.MaxBundleBytes/holdout.MaxFileBytes + 1
		mustExec(t, own, insertSet("rev-bigbundle", n))
		for i := range n {
			mustExec(t, own, insertFile("rev-bigbundle", i, holdout.MaxFileBytes))
		}
		failsClosed(t, holdout.Revision("rev-bigbundle"))
	})
}

func TestHoldoutFilesPathKindBound_PG(t *testing.T) { // SEC-1, INT-6, SEC-11
	baseURL(t)
	e := newHoEnv(t, nil)
	seedHoldout(t, e.st)
	rc := admin(t, e.runURL)
	own := admin(t, e.owner)

	insertSet := func(rev string) string {
		return `INSERT INTO holdout_blob_sets (repo, issue, revision, file_count) VALUES ('github:1', 5, '` + rev + `', 1)`
	}
	insertFile := func(rev string, pathLen int, kind string) string {
		return `INSERT INTO holdout_blob_files (repo, issue, revision, ord, path, mode, kind, bytes)
		 VALUES ('github:1', 5, '` + rev + `', 0, repeat('p', ` + strconv.Itoa(pathLen) + `), 420, '` + kind + `', '\x78'::bytea)`
	}

	t.Run("the CHECKs refuse a long path and a bogus kind", func(t *testing.T) {
		err := runRolledBack(t, rc, []string{insertSet("rev-longpath"), insertFile("rev-longpath", holdout.MaxPathBytes+1, "test")})
		if got := sqlCode(err); got != "23514" {
			t.Errorf("long path: SQLSTATE = %q, want 23514", got)
		}
		if err = runRolledBack(t, rc, []string{insertSet("rev-maxpath"), insertFile("rev-maxpath", holdout.MaxPathBytes, "test")}); err != nil {
			t.Errorf("a path of MaxPathBytes was refused: %v", err)
		}
		err = runRolledBack(t, rc, []string{insertSet("rev-bogus"), insertFile("rev-bogus", 1, "bogus")})
		if got := sqlCode(err); got != "23514" {
			t.Errorf("bogus kind: SQLSTATE = %q, want 23514", got)
		}
	})

	// The owner may drop the constraints (Open checks only at startup); the read must still fail closed.
	mustExec(t, own, `ALTER TABLE holdout_blob_files DROP CONSTRAINT holdout_blob_files_path_max`)
	mustExec(t, own, `ALTER TABLE holdout_blob_files DROP CONSTRAINT holdout_blob_files_kind_valid`)
	failsClosed := func(t *testing.T, rev holdout.Revision) {
		t.Helper()
		err := e.st.Holdouts().View(t.Context(), hoSuite(5), func(_ *holdout.State, tx holdout.ReadTx) error {
			if files, ok := tx.Files(rev); ok || files != nil {
				t.Errorf("Files = %d files, ok=%v; want a fail-closed miss", len(files), ok)
			}
			return nil
		})
		if err == nil {
			t.Error("View succeeded; want the read error")
		}
	}
	t.Run("a path past MaxPathBytes fails closed", func(t *testing.T) {
		mustExec(t, own, insertSet("rev-pathfile"))
		mustExec(t, own, insertFile("rev-pathfile", holdout.MaxPathBytes+1, "test"))
		failsClosed(t, holdout.Revision("rev-pathfile"))
	})
	t.Run("a bogus kind fails closed", func(t *testing.T) {
		mustExec(t, own, insertSet("rev-kindfile"))
		mustExec(t, own, insertFile("rev-kindfile", 1, "bogus"))
		failsClosed(t, holdout.Revision("rev-kindfile"))
	})
}

func TestHoldoutLoadRefusesTooManyRevisions_PG(t *testing.T) { // INT-6, SEC-1
	baseURL(t)
	e := newHoEnv(t, nil)
	own := admin(t, e.owner)
	const issue = 90
	suite := hoSuite(issue)
	// The owner forges one more revision row than a suite may hold (a compromised credential, the WI-21c residual).
	mustExec(t, own, `INSERT INTO holdout_suites (repo, issue) VALUES ('github:1', 90)`)
	mustExec(t, own, `INSERT INTO holdout_revisions (repo, issue, revision, bundle, files, author_principal, author_session, proposed_at)
		SELECT 'github:1', 90, 'rev-' || i,
		'{"v":1,"repo":"github:1","issue":90,"parent":"","intent_revision":"intent-1","scenarios":[],"correction":null}',
		'{"v":1,"files":[]}', 'qe', 's1', now() FROM generate_series(1, `+strconv.Itoa(holdout.MaxRevisions+1)+`) AS i`)
	mustExec(t, own, `INSERT INTO holdout_revision_status (repo, issue, revision, status)
		SELECT 'github:1', 90, 'rev-' || i, 'proposed' FROM generate_series(1, `+strconv.Itoa(holdout.MaxRevisions+1)+`) AS i`)

	const tooMany = "too many revisions"
	called := false
	err := e.st.Holdouts().View(t.Context(), suite, func(*holdout.State, holdout.ReadTx) error {
		called = true
		return nil
	})
	if err == nil || !strings.Contains(err.Error(), tooMany) || called {
		t.Errorf("View = %v (callback ran: %v), want a %q error without running the callback", err, called, tooMany)
	}
	err = e.st.Holdouts().Update(t.Context(), suite, func(*holdout.State, holdout.WriteTx) error {
		called = true
		return nil
	})
	if err == nil || !strings.Contains(err.Error(), tooMany) || called {
		t.Errorf("Update = %v (callback ran: %v), want a %q error without running the callback", err, called, tooMany)
	}
	var n int
	if err = own.QueryRow(t.Context(), `SELECT count(*) FROM holdout_revisions WHERE repo = 'github:1' AND issue = 90`).Scan(&n); err != nil {
		t.Fatal(err)
	}
	if n != holdout.MaxRevisions+1 {
		t.Errorf("%d revision rows, want %d: the refused Update stored something", n, holdout.MaxRevisions+1)
	}
}

func TestHoldoutSuiteNodeGuard_PG(t *testing.T) { // NFR-4, AGT-6
	baseURL(t)
	e := newHoEnv(t, nil)
	roles := map[string]*pgx.Conn{"runtime": admin(t, e.runURL), "owner": admin(t, e.owner)}
	const key = `repo = 'github:1' AND issue = 78`
	insert := `INSERT INTO holdout_suites (repo, issue) VALUES ('github:1', 78)`
	bind := `UPDATE holdout_suites SET issue_node = 'I_kwDO1' WHERE ` + key
	for role, c := range roles {
		t.Run(role+"/allowed/bind from empty", func(t *testing.T) {
			if err := runRolledBack(t, c, []string{insert, bind}); err != nil {
				t.Errorf("refused: %v", err)
			}
		})
		t.Run(role+"/allowed/same node again", func(t *testing.T) {
			if err := runRolledBack(t, c, []string{insert, bind, bind}); err != nil {
				t.Errorf("refused: %v", err)
			}
		})
		t.Run(role+"/allowed/head moves with a bound node", func(t *testing.T) {
			if err := runRolledBack(t, c, []string{insert, bind, `UPDATE holdout_suites SET head = 'x' WHERE ` + key}); err != nil {
				t.Errorf("refused: %v", err)
			}
		})
		for name, stmt := range map[string]string{
			"rebind": `UPDATE holdout_suites SET issue_node = 'I_other' WHERE ` + key,
			"clear":  `UPDATE holdout_suites SET issue_node = '' WHERE ` + key,
		} {
			t.Run(role+"/denied/"+name, func(t *testing.T) {
				if got := sqlCode(runRolledBack(t, c, []string{insert, bind, stmt})); got != sqlRestrict {
					t.Errorf("SQLSTATE = %q, want %s", got, sqlRestrict)
				}
			})
		}
	}
}
