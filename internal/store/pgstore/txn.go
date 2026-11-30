// Copyright 2026 The Lightsout Authors
// SPDX-License-Identifier: Apache-2.0

package pgstore

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"time"

	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgconn"

	"github.com/elliott-davis/lightsout/internal/audit"
	"github.com/elliott-davis/lightsout/internal/authz"
	"github.com/elliott-davis/lightsout/internal/store"
)

type txn struct {
	s    *Store
	tx   pgx.Tx
	done bool
	log  *audit.Log
}

func (t *txn) check(ctx context.Context) error {
	if t.done {
		return store.ErrTxDone
	}
	return ctx.Err()
}

// Consume inserts the decision ID into a table whose primary key is the ID. Only a conflict on that key is a
// replay, so the statement names it as the arbiter. A concurrent transaction that inserted the same ID first makes
// this one wait until it commits (replay) or rolls back (this insert succeeds).
func (t *txn) Consume(ctx context.Context, decisionID string) error {
	if err := t.check(ctx); err != nil {
		return err
	}
	if err := store.ValidateKey("decision id", decisionID); err != nil {
		return err
	}
	tag, err := t.tx.Exec(ctx,
		`INSERT INTO consumed_decisions (decision_id, consumed_at) VALUES ($1, $2) ON CONFLICT (decision_id) DO NOTHING`,
		decisionID, t.s.now())
	if err != nil {
		return mapErr("consume decision", err)
	}
	if tag.RowsAffected() == 0 {
		return authz.ErrReplayed
	}
	return nil
}

// Append appends to the decision chain inside this transaction.
func (t *txn) Append(ctx context.Context, r audit.Record) (audit.Entry, error) {
	if err := t.check(ctx); err != nil {
		return audit.Entry{}, err
	}
	if t.log == nil {
		l, err := audit.New(txChain{id: store.ChainDecision, tx: t.tx}, t.s.now)
		if err != nil {
			return audit.Entry{}, err
		}
		t.log = l
	}
	return t.log.Append(ctx, r)
}

func (t *txn) RecordDelivery(ctx context.Context, forge, deliveryID string, digest store.Digest, work store.WorkItem) (bool, error) {
	if err := t.check(ctx); err != nil {
		return false, err
	}
	if err := store.ValidateKey("delivery forge", forge); err != nil {
		return false, err
	}
	if err := store.ValidateKey("delivery id", deliveryID); err != nil {
		return false, err
	}
	if err := work.Validate(); err != nil {
		return false, err
	}
	// A savepoint makes the receipt and the enqueue one unit even if the caller swallows an error and commits: if
	// the enqueue fails, the receipt insert is rolled back with it.
	sp, err := t.tx.Begin(ctx)
	if err != nil {
		return false, fmt.Errorf("begin delivery savepoint: %w", err)
	}
	tag, err := sp.Exec(ctx,
		`INSERT INTO deliveries (forge, delivery_id, digest, received_at) VALUES ($1, $2, $3, $4)
		 ON CONFLICT (forge, delivery_id) DO NOTHING`,
		forge, deliveryID, digest[:], t.s.now())
	if err != nil {
		_ = sp.Rollback(ctx)
		return false, mapErr("record delivery", err)
	}
	if tag.RowsAffected() == 0 {
		var have []byte
		err = sp.QueryRow(ctx, `SELECT digest FROM ONLY deliveries WHERE forge = $1 AND delivery_id = $2`, forge, deliveryID).Scan(&have)
		if err != nil {
			_ = sp.Rollback(ctx)
			return false, mapErr("read delivery", err)
		}
		if err = sp.Commit(ctx); err != nil {
			return false, fmt.Errorf("release delivery savepoint: %w", err)
		}
		if !bytes.Equal(have, digest[:]) {
			return false, store.ErrDeliveryConflict
		}
		return false, nil
	}
	if err = enqueue(ctx, sp, work); err != nil {
		_ = sp.Rollback(ctx)
		return false, err
	}
	if err = sp.Commit(ctx); err != nil {
		return false, fmt.Errorf("release delivery savepoint: %w", err)
	}
	return true, nil
}

func (t *txn) Get(ctx context.Context, kind store.Kind, id string) (store.Row, error) {
	return t.getRow(ctx, kind, id, "")
}

func (t *txn) GetForShare(ctx context.Context, kind store.Kind, id string) (store.Row, error) {
	return t.getRow(ctx, kind, id, " FOR SHARE")
}

func (t *txn) GetForUpdate(ctx context.Context, kind store.Kind, id string) (store.Row, error) {
	return t.getRow(ctx, kind, id, " FOR UPDATE")
}

// selectRow reads one state row in tx; lock is "", " FOR SHARE" or " FOR UPDATE", a constant of this package. A missing
// row is pgx.ErrNoRows. The caller validates the key.
func selectRow(ctx context.Context, tx pgx.Tx, kind store.Kind, id, lock string) (store.Row, error) {
	r := store.Row{Kind: kind, ID: id}
	err := tx.QueryRow(ctx,
		`SELECT repo, version, current_revision, approved_revision, schema_version, payload FROM ONLY state_rows WHERE kind = $1 AND id = $2`+lock,
		string(kind), id).Scan(&r.Repo, &r.Version, &r.CurrentRevision, &r.ApprovedRevision, &r.SchemaVersion, &r.Payload)
	return r, err
}

// getRow reads one row; lock is "", " FOR SHARE" or " FOR UPDATE", a constant of this package.
func (t *txn) getRow(ctx context.Context, kind store.Kind, id, lock string) (store.Row, error) {
	if err := t.check(ctx); err != nil {
		return store.Row{}, err
	}
	if err := store.ValidateRowKey(kind, id); err != nil {
		return store.Row{}, err
	}
	r, err := selectRow(ctx, t.tx, kind, id, lock)
	if errors.Is(err, pgx.ErrNoRows) {
		return store.Row{}, store.ErrNotFound
	}
	if err != nil {
		return store.Row{}, mapErr("get row", err)
	}
	return r, nil
}

func (t *txn) Put(ctx context.Context, row store.Row, expect store.Version, expectRevision string) (store.Version, error) {
	if err := t.check(ctx); err != nil {
		return 0, err
	}
	if err := row.Validate(); err != nil {
		return 0, err
	}
	if expect < 0 {
		return 0, fmt.Errorf("%w: expected version %d", store.ErrInvalid, expect)
	}
	if expect == 0 && expectRevision != "" {
		return 0, fmt.Errorf("%w: an expected revision with a create", store.ErrInvalid)
	}
	if expectRevision != "" {
		if err := (store.Row{Kind: store.KindIssue, ID: "x", Repo: "x", CurrentRevision: expectRevision, SchemaVersion: 1, Payload: []byte(`{}`)}).Validate(); err != nil {
			return 0, fmt.Errorf("%w: expected revision is not a digest", store.ErrInvalid)
		}
	}
	var v store.Version
	var err error
	if expect == 0 {
		err = t.tx.QueryRow(ctx,
			`INSERT INTO state_rows (kind, id, repo, version, current_revision, approved_revision, schema_version, payload)
			 VALUES ($1, $2, $3, 1, $4, $5, $6, $7) ON CONFLICT (kind, id) DO NOTHING RETURNING version`,
			string(row.Kind), row.ID, row.Repo, row.CurrentRevision, row.ApprovedRevision, row.SchemaVersion, []byte(row.Payload)).Scan(&v)
	} else {
		err = t.tx.QueryRow(ctx,
			`UPDATE ONLY state_rows SET repo = $3, version = version + 1, current_revision = $4, approved_revision = $5, schema_version = $6, payload = $7
			 WHERE kind = $1 AND id = $2 AND version = $8 AND current_revision = $9 RETURNING version`,
			string(row.Kind), row.ID, row.Repo, row.CurrentRevision, row.ApprovedRevision, row.SchemaVersion, []byte(row.Payload), int64(expect), expectRevision).Scan(&v)
	}
	if errors.Is(err, pgx.ErrNoRows) {
		return 0, store.ErrConflict
	}
	if err != nil {
		return 0, mapErr("put row", err)
	}
	return v, nil
}

func (t *txn) Enqueue(ctx context.Context, w store.WorkItem) error {
	if err := t.check(ctx); err != nil {
		return err
	}
	if err := w.Validate(); err != nil {
		return err
	}
	return enqueue(ctx, t.tx, w)
}

const subjectCols = `forge, repo, subject_type, subject_id, version, wanted, done, allocated, outstanding`

func scanSubject(row pgx.Row) (store.Subject, error) {
	var s store.Subject
	err := row.Scan(&s.Key.Forge, &s.Key.Repo, &s.Key.Type, &s.Key.ID, &s.Version, &s.Wanted, &s.Done, &s.Allocated, &s.Outstanding)
	return s, err
}

// GetSubject implements [store.Txn].
func (t *txn) GetSubject(ctx context.Context, key store.SubjectKey) (store.Subject, error) {
	if err := t.check(ctx); err != nil {
		return store.Subject{}, err
	}
	if err := key.Validate(); err != nil {
		return store.Subject{}, err
	}
	s, err := scanSubject(t.tx.QueryRow(ctx,
		`SELECT `+subjectCols+` FROM ONLY subject_sched WHERE forge = $1 AND repo = $2 AND subject_type = $3 AND subject_id = $4`,
		key.Forge, key.Repo, key.Type, key.ID))
	if errors.Is(err, pgx.ErrNoRows) {
		return store.Subject{}, store.ErrNotFound
	}
	if err != nil {
		return store.Subject{}, mapErr("get subject", err)
	}
	return s, nil
}

// PutSubject implements [store.Txn]. An update is conditional on the version and on no counter moving backwards.
func (t *txn) PutSubject(ctx context.Context, s store.Subject, expect store.Version) (store.Version, error) {
	if err := t.check(ctx); err != nil {
		return 0, err
	}
	if err := s.Validate(); err != nil {
		return 0, err
	}
	if expect < 0 {
		return 0, fmt.Errorf("%w: expected version %d", store.ErrInvalid, expect)
	}
	var v store.Version
	var err error
	if expect == 0 {
		err = t.tx.QueryRow(ctx,
			`INSERT INTO subject_sched (`+subjectCols+`) VALUES ($1, $2, $3, $4, 1, $5, $6, $7, $8)
			 ON CONFLICT (forge, repo, subject_type, subject_id) DO NOTHING RETURNING version`,
			s.Key.Forge, s.Key.Repo, s.Key.Type, s.Key.ID, s.Wanted, s.Done, s.Allocated, s.Outstanding).Scan(&v)
	} else {
		err = t.tx.QueryRow(ctx,
			`UPDATE ONLY subject_sched SET version = version + 1, wanted = $6, done = $7, allocated = $8, outstanding = $9
			 WHERE forge = $1 AND repo = $2 AND subject_type = $3 AND subject_id = $4 AND version = $5
			   AND wanted <= $6 AND done <= $7 AND allocated <= $8 RETURNING version`,
			s.Key.Forge, s.Key.Repo, s.Key.Type, s.Key.ID, int64(expect), s.Wanted, s.Done, s.Allocated, s.Outstanding).Scan(&v)
		if errors.Is(err, pgx.ErrNoRows) {
			// Tell a lost race from a write that moves a counter backwards.
			have, gerr := t.GetSubject(ctx, s.Key)
			if gerr == nil && have.Version == expect {
				return 0, fmt.Errorf("%w: subject counters moved backwards", store.ErrInvalid)
			}
		}
	}
	if errors.Is(err, pgx.ErrNoRows) {
		return 0, store.ErrConflict
	}
	if err != nil {
		return 0, mapErr("put subject", err)
	}
	return v, nil
}

// keyCols is the subject key as the scan's order and cursor see it: byte order, which the partial indexes use.
func keyCols(alias string) string {
	return alias + `forge COLLATE "C", ` + alias + `repo COLLATE "C", ` + alias + `subject_type COLLATE "C", ` + alias + `subject_id COLLATE "C"`
}

// dirtySubjectsQuery is the repair scan. Its first arm walks the partial index of dirty subjects with nothing
// outstanding; its second walks the subjects that have something outstanding (all in-flight work) and probes each one's work item for a dead letter. Each
// arm is ordered and limited by the key, so neither reads more than a batch, and a keyset cursor pages through them.
// $1 is the limit and $2..$5 the key to start after.
func dirtySubjectsQuery() string {
	const cursor = ` > ($2::text COLLATE "C", $3::text COLLATE "C", $4::text COLLATE "C", $5::text COLLATE "C")`
	return `SELECT ` + subjectCols + ` FROM (
  (SELECT ` + subjectCols + ` FROM ONLY subject_sched
     WHERE wanted > done AND outstanding = '' AND (` + keyCols("") + `)` + cursor + `
     ORDER BY ` + keyCols("") + ` LIMIT $1)
  UNION ALL
  (SELECT s.forge, s.repo, s.subject_type, s.subject_id, s.version, s.wanted, s.done, s.allocated, s.outstanding
     FROM ONLY work_items w JOIN ONLY subject_sched s ON s.outstanding = w.key
     WHERE w.dead AND s.wanted > s.done AND s.outstanding <> '' AND (` + keyCols("s.") + `)` + cursor + `
     ORDER BY ` + keyCols("s.") + ` LIMIT $1)
) u ORDER BY ` + keyCols("") + ` LIMIT $1`
}

// DirtySubjects implements [store.Txn].
func (t *txn) DirtySubjects(ctx context.Context, after store.SubjectKey, limit int) ([]store.Subject, error) {
	if err := t.check(ctx); err != nil {
		return nil, err
	}
	if err := store.ValidateSubjectLimit(limit); err != nil {
		return nil, err
	}
	rows, err := t.tx.Query(ctx, dirtySubjectsQuery(), limit, after.Forge, after.Repo, after.Type, after.ID)
	if err != nil {
		return nil, mapErr("list dirty subjects", err)
	}
	defer rows.Close()
	var out []store.Subject
	for rows.Next() {
		s, err := scanSubject(rows)
		if err != nil {
			return nil, mapErr("scan subject", err)
		}
		out = append(out, s)
	}
	if err := rows.Err(); err != nil {
		return nil, mapErr("list dirty subjects", err)
	}
	return out, nil
}

// enqueue inserts the work item. A duplicate key is [store.ErrDuplicateWork].
func enqueue(ctx context.Context, q queryer, w store.WorkItem) error {
	payload := []byte(w.Payload)
	if len(payload) == 0 {
		payload = []byte(`{}`)
	}
	tag, err := q.Exec(ctx,
		`INSERT INTO work_items (key, kind, payload) VALUES ($1, $2, $3) ON CONFLICT (key) DO NOTHING`,
		w.Key, w.Kind, payload)
	if err != nil {
		return mapErr("enqueue work", err)
	}
	if tag.RowsAffected() == 0 {
		return store.ErrDuplicateWork
	}
	return nil
}

// fence is the condition every lease-holder operation must satisfy: the current generation, not finished, and
// not expired by the store's own clock.
const fence = `key = $1 AND generation = $2 AND NOT completed AND NOT dead AND leased_until > $3`

func (t *txn) fenced(ctx context.Context, l store.Lease, set string, args ...any) error {
	if err := t.check(ctx); err != nil {
		return err
	}
	if err := store.ValidateKey("lease key", l.Key); err != nil {
		return err
	}
	if l.Generation < 1 {
		return store.ErrLeaseLost
	}
	args = append([]any{l.Key, l.Generation, t.s.now()}, args...)
	tag, err := t.tx.Exec(ctx, `UPDATE ONLY work_items SET `+set+` WHERE `+fence, args...)
	if err != nil {
		return mapErr("update work item", err)
	}
	if tag.RowsAffected() == 0 {
		return store.ErrLeaseLost
	}
	return nil
}

func (t *txn) Complete(ctx context.Context, l store.Lease) error {
	return t.fenced(ctx, l, `completed = true, leased_until = NULL`)
}

func (t *txn) Reschedule(ctx context.Context, l store.Lease, notBefore time.Time) error {
	if err := store.ValidateTime("reschedule time", notBefore); err != nil {
		return err
	}
	return t.fenced(ctx, l, `attempts = attempts + 1, not_before = $4, leased_until = NULL, owner = ''`, notBefore.UTC().Truncate(time.Microsecond))
}

func (t *txn) Defer(ctx context.Context, l store.Lease, notBefore time.Time) error {
	if err := store.ValidateTime("defer time", notBefore); err != nil {
		return err
	}
	return t.fenced(ctx, l, `not_before = $4, leased_until = NULL, owner = ''`, notBefore.UTC().Truncate(time.Microsecond))
}

func (t *txn) DeadLetter(ctx context.Context, l store.Lease, reason string) error {
	if err := store.ValidateKey("dead letter reason", reason); err != nil {
		return err
	}
	return t.fenced(ctx, l, `dead = true, dead_reason = $4, leased_until = NULL`, reason)
}

// mapErr classifies a database error. A refusal of the value itself becomes [store.ErrInvalid], as a backstop for
// what the store's own validation should already have rejected: an unsupported escape or surrogate in jsonb
// (22P05, 22P02), invalid UTF-8 (22021) and numeric overflow (22003). A deadlock victim (40P01), a serialization
// failure (40001) and a lock timeout (55P03) become [store.ErrRetry]. Anything else is wrapped unchanged.
func mapErr(what string, err error) error {
	var pe *pgconn.PgError
	if errors.As(err, &pe) {
		switch pe.Code {
		case "22P05", "22P02", "22021", "22003":
			return fmt.Errorf("%w: %s: %s", store.ErrInvalid, what, pe.Message)
		case sqlDeadlock, sqlSerialization, sqlLockTimeout:
			return fmt.Errorf("%w: %s: %w", store.ErrRetry, what, err)
		}
	}
	return fmt.Errorf("%s: %w", what, err)
}
