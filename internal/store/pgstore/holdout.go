// Copyright 2026 The Lightsout Authors
// SPDX-License-Identifier: Apache-2.0

package pgstore

import (
	"context"
	"errors"
	"fmt"
	"strings"
	"time"
	"unicode/utf8"

	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgconn"

	"github.com/elliott-davis/lightsout/internal/audit"
	"github.com/elliott-davis/lightsout/internal/forge"
	"github.com/elliott-davis/lightsout/internal/holdout"
	"github.com/elliott-davis/lightsout/internal/store"
)

// HoldoutBackend is the durable [holdout.Backend] over PostgreSQL (INT-6, INT-9, NFR-4). Get it from
// [Store.Holdouts]. It keeps suites, reviews, grant redemptions, outcomes, blobs and, through the transaction's
// [holdout.Auditor], the success entries of the audit log across restarts.
//
// Its transactions run on a dedicated pool (Config.HoldoutConns): a holdout function calls the intent source, which
// reads through the worker pool, so sharing one pool could starve the lookup a transaction is waiting on.
//
// Update serializes per suite: first an in-process gate taken before any connection (so writers queued on one suite
// hold no holdout-pool connection and give up as [store.ErrRetry] after the lock timeout), then a row lock on the
// suite, which serializes across processes. Within one process each suite's writers use at most one holdout
// connection; suites are still bounded by HoldoutConns concurrent busy suites. The global rules (a run ID or an
// assignment belongs to one suite and one attempt) are enforced at commit by the primary key of holdout_runs and
// the unique assignment of holdout_attempts, so a conflict between two suites is [holdout.ErrConflict] at the later
// commit and the lookups in the function are advisory.
//
// The transaction's Auditor validates and stages records: an invalid record fails the write at once. Update appends them to the decision chain after the state is
// written and verified, right before commit, so a refused commit leaves no entry behind. The append takes the
// decision chain's head lock, so the lock covers the appends and the commit, not the function, the writes, the
// reload or the verify. For that reason a holdout write must never be called while the caller holds a [store.Tx]
// that has appended a decision: the write waits on that transaction's head lock, which the caller will not release
// until it returns, so it fails with [store.ErrRetry] at lock_timeout.
//
// The write transaction also serves the installation's halt row, and only that row, through [holdout.RowsTx], so
// RecordOutcome, Open and OpenPinned can fence on the halt state in its own transaction (SEC-6). The lock order is:
// suite row FOR UPDATE,
// then the halt row FOR SHARE (inside fn), then the decision chain's head, then commit. That matches the halt
// transition (halt row FOR UPDATE, then the chain head), so the two cannot deadlock.
//
// beforeChainAppend is nil outside tests; a test sets it to run code after the state is verified and before the
// staged records are appended.
type HoldoutBackend struct {
	s                 *Store
	beforeChainAppend func(context.Context)
}

var _ holdout.DurableBackend = (*HoldoutBackend)(nil)

// Holdouts returns the holdout backend over the store's dedicated pool. The Store owns the pool: Close the Store,
// not the backend.
func (s *Store) Holdouts() *HoldoutBackend { return &HoldoutBackend{s: s} }

// Durable implements [holdout.DurableBackend].
func (*HoldoutBackend) Durable() {}

// representable reports whether PostgreSQL text can hold s: valid UTF-8 and no NUL. No record can hold any other
// text, so a lookup of it is simply not found.
func representable(s string) bool { return utf8.ValidString(s) && !strings.ContainsRune(s, 0) }

// holdoutReadTx is the [holdout.ReadTx] of one transaction. It keeps the transaction's context because the interface's
// methods take none. A failed read sets a sticky error that fails the whole call, and answers so as to fail closed:
// an index lookup says "taken". It is for one goroutine at a time, like the function it is handed to.
type holdoutReadTx struct {
	ctx    context.Context //nolint:containedctx // ReadTx methods have no ctx parameter; this is the Update or View call's own
	tx     pgx.Tx
	suite  holdout.SuiteID
	sticky error
}

func (t *holdoutReadTx) fail(op string, err error) {
	if t.sticky == nil {
		t.sticky = holdoutErr(op, err)
	}
}

// RunSuite implements [holdout.ReadTx].
func (t *holdoutReadTx) RunSuite(runID string) (holdout.SuiteID, bool) {
	if !representable(runID) {
		return holdout.SuiteID{}, false
	}
	var repo string
	var issue int
	err := t.tx.QueryRow(t.ctx, `SELECT repo, issue FROM holdout_runs WHERE run_id = $1`, runID).Scan(&repo, &issue)
	switch {
	case errors.Is(err, pgx.ErrNoRows):
		return holdout.SuiteID{}, false
	case err != nil:
		t.fail("holdout run lookup", err)
		return holdout.SuiteID{}, true
	}
	return holdout.SuiteID{Repo: forge.RepoID(repo), Issue: issue}, true
}

// AssignmentBound implements [holdout.ReadTx].
func (t *holdoutReadTx) AssignmentBound(assignment string) bool {
	if !representable(assignment) {
		return false
	}
	var bound bool
	if err := t.tx.QueryRow(t.ctx, `SELECT EXISTS (SELECT 1 FROM holdout_attempts WHERE assignment = $1)`, assignment).Scan(&bound); err != nil {
		t.fail("holdout assignment lookup", err)
		return true
	}
	return bound
}

// errBlobSet is a stored blob set that does not hold the files it counts.
var errBlobSet = errors.New("holdout: stored file blobs are incomplete")

// Files implements [holdout.ReadTx]. A missing set is not found; a set that is incomplete or unreadable fails the
// call.
func (t *holdoutReadTx) Files(rev holdout.Revision) ([]holdout.File, bool) {
	if !representable(string(rev)) {
		return nil, false
	}
	repo, issue := string(t.suite.Repo), t.suite.Issue
	var count int
	err := t.tx.QueryRow(t.ctx, `SELECT file_count FROM holdout_blob_sets WHERE repo = $1 AND issue = $2 AND revision = $3`,
		repo, issue, string(rev)).Scan(&count)
	switch {
	case errors.Is(err, pgx.ErrNoRows):
		return nil, false
	case err != nil:
		t.fail("holdout files", err)
		return nil, false
	}
	// The CHECK on file_count bounds this, but a count that got past it must fail closed, not allocate (SEC-1).
	if count < 0 || count > holdout.MaxFiles {
		t.fail("holdout files", errBlobSet)
		return nil, false
	}
	// Bound the bytes, paths and kinds before fetching any row: a set the CHECKs would refuse (the owner dropped
	// them) must not make the read allocate by its contents (SEC-1).
	var n, maxBytes, sumBytes, maxPath int64
	var kindsOK bool
	if err = t.tx.QueryRow(t.ctx, `SELECT count(*), COALESCE(max(octet_length(bytes)), 0), COALESCE(sum(octet_length(bytes)), 0)::bigint,
COALESCE(max(octet_length(path)), 0), COALESCE(bool_and(kind IN ('test', 'fixture', 'assertion')), true)
FROM holdout_blob_files WHERE repo = $1 AND issue = $2 AND revision = $3`, repo, issue, string(rev)).Scan(&n, &maxBytes, &sumBytes, &maxPath, &kindsOK); err != nil {
		t.fail("holdout files", err)
		return nil, false
	}
	if n != int64(count) || maxBytes > holdout.MaxFileBytes || sumBytes > holdout.MaxBundleBytes || maxPath > holdout.MaxPathBytes || !kindsOK {
		t.fail("holdout files", errBlobSet)
		return nil, false
	}
	rows, err := t.tx.Query(t.ctx, `SELECT path, mode, kind, bytes FROM holdout_blob_files
WHERE repo = $1 AND issue = $2 AND revision = $3 ORDER BY ord`, repo, issue, string(rev))
	if err != nil {
		t.fail("holdout files", err)
		return nil, false
	}
	defer rows.Close()
	files := make([]holdout.File, 0, count)
	var total int64
	for rows.Next() {
		if len(files) == count {
			t.fail("holdout files", errBlobSet)
			return nil, false
		}
		var f holdout.File
		var mode int64
		var kind string
		if err = rows.Scan(&f.Path, &mode, &kind, &f.Bytes); err != nil {
			t.fail("holdout files", err)
			return nil, false
		}
		if mode < 0 || mode > 1<<32-1 {
			t.fail("holdout files", errBlobSet)
			return nil, false
		}
		// Update runs at READ COMMITTED, so a set can grow between the two queries. The loop refuses such a set; the
		// one row that crosses a bound has already been fetched when it is refused.
		total += int64(len(f.Bytes))
		if len(f.Bytes) > holdout.MaxFileBytes || total > holdout.MaxBundleBytes || len(f.Path) > holdout.MaxPathBytes {
			t.fail("holdout files", errBlobSet)
			return nil, false
		}
		switch holdout.FileKind(kind) {
		case holdout.KindTest, holdout.KindFixture, holdout.KindAssertion:
		default:
			t.fail("holdout files", errBlobSet)
			return nil, false
		}
		f.Mode, f.Kind = uint32(mode), holdout.FileKind(kind)
		files = append(files, f)
	}
	if err = rows.Err(); err != nil {
		t.fail("holdout files", err)
		return nil, false
	}
	if len(files) != count {
		t.fail("holdout files", errBlobSet)
		return nil, false
	}
	return files, true
}

// holdoutWriteTx adds blob writes and staged audit records to the read side. Update appends the staged records to
// the decision chain right before commit.
type holdoutWriteTx struct {
	*holdoutReadTx
	staged     []audit.Record
	wroteFiles bool
}

var (
	_ holdout.WriteTx = (*holdoutWriteTx)(nil)
	_ holdout.Auditor = (*holdoutWriteTx)(nil)
	_ holdout.RowsTx  = (*holdoutWriteTx)(nil)
)

// Rows implements [holdout.RowsTx]. It is on the write transaction only: View's transaction is REPEATABLE READ and
// READ ONLY, where FOR SHARE errors or raises a serialization failure.
func (t *holdoutWriteTx) Rows() store.SharedReader { return holdoutRows{t: t.holdoutReadTx} }

// holdoutRows serves the halt row, share-locked until the write's transaction ends.
type holdoutRows struct{ t *holdoutReadTx }

// GetForShare implements [store.SharedReader]. Any kind but the halt row is refused without touching the
// transaction. A missing row is [store.ErrNotFound]. Any other failure is sticky and fails the write.
func (r holdoutRows) GetForShare(ctx context.Context, kind store.Kind, id string) (store.Row, error) {
	t := r.t
	if err := t.ctx.Err(); err != nil {
		return store.Row{}, err
	}
	if err := ctx.Err(); err != nil {
		return store.Row{}, err
	}
	if kind != store.KindHalt {
		return store.Row{}, fmt.Errorf("holdout rows serve only the halt row, not %q", kind)
	}
	if err := store.ValidateRowKey(kind, id); err != nil {
		return store.Row{}, err
	}
	row, err := selectRow(ctx, t.tx, kind, id, " FOR SHARE")
	if errors.Is(err, pgx.ErrNoRows) {
		return store.Row{}, store.ErrNotFound
	}
	if err != nil {
		t.fail("holdout halt read", err)
		return store.Row{}, t.sticky
	}
	return row, nil
}

// PutFiles implements [holdout.WriteTx]. Unstorable text and any size, count, path or kind past the bounds are
// refused before any statement runs, and an existing set is a conflict found by a read, so neither aborts the
// transaction and the function may go on to commit.
func (t *holdoutWriteTx) PutFiles(rev holdout.Revision, files []holdout.File) error {
	if err := holdout.CheckStorableFiles(files); err != nil {
		return err
	}
	if !representable(string(rev)) {
		return fmt.Errorf("%w: unstorable revision", holdout.ErrInvalid)
	}
	repo, issue := string(t.suite.Repo), t.suite.Issue
	var exists bool
	if err := t.tx.QueryRow(t.ctx, `SELECT EXISTS (SELECT 1 FROM holdout_blob_sets WHERE repo = $1 AND issue = $2 AND revision = $3)`,
		repo, issue, string(rev)).Scan(&exists); err != nil {
		t.fail("holdout put files", err)
		return t.sticky
	}
	if exists {
		return fmt.Errorf("files of the revision are already stored: %w", holdout.ErrConflict)
	}
	batch := &pgx.Batch{}
	batch.Queue(`INSERT INTO holdout_blob_sets (repo, issue, revision, file_count) VALUES ($1, $2, $3, $4)`, repo, issue, string(rev), len(files))
	for i, f := range files {
		data := f.Bytes
		if data == nil {
			data = []byte{}
		}
		batch.Queue(`INSERT INTO holdout_blob_files (repo, issue, revision, ord, path, mode, kind, bytes) VALUES ($1, $2, $3, $4, $5, $6, $7, $8)`,
			repo, issue, string(rev), i, f.Path, int64(f.Mode), string(f.Kind), data)
	}
	br := t.tx.SendBatch(t.ctx, batch)
	for range batch.Len() {
		if _, err := br.Exec(); err != nil {
			_ = br.Close()
			t.fail("holdout put files", err)
			return t.sticky
		}
	}
	if err := br.Close(); err != nil {
		t.fail("holdout put files", err)
		return t.sticky
	}
	t.wroteFiles = true
	return nil
}

// Append implements [holdout.Auditor]: it validates r with [audit.ValidateRecord] and stages a copy. An invalid record
// is refused and also makes the write fail with [holdout.ErrAudit], even if the caller ignores the error, so a nil
// error means the record commits with the state or the whole write fails (NFR-4). The staged record is appended to
// the decision chain in this transaction by Update, after the state is written and verified and right before commit,
// so it commits or rolls back with the state. A transaction that already failed refuses every Append with its sticky
// error. The returned Entry is zero, with no Seq or Hash, because the entry is sealed at commit.
func (t *holdoutWriteTx) Append(_ context.Context, r audit.Record) (audit.Entry, error) {
	if t.sticky != nil {
		return audit.Entry{}, t.sticky
	}
	if err := audit.ValidateRecord(r); err != nil {
		t.fail("holdout stage audit", fmt.Errorf("%w: %w", holdout.ErrAudit, err))
		return audit.Entry{}, t.sticky
	}
	t.staged = append(t.staged, r.Clone())
	return audit.Entry{}, nil
}

// auditAppendErr sanitizes a failure of the in-transaction audit append: the driver's error can quote statement
// parameters, so it is never wrapped (AGT-2, INT-6). Lock waits, deadlocks and serialization failures stay
// [store.ErrRetry].
func auditAppendErr(err error) error {
	if errors.Is(err, context.Canceled) {
		return fmt.Errorf("holdout audit append: %w", context.Canceled)
	}
	if errors.Is(err, context.DeadlineExceeded) {
		return fmt.Errorf("holdout audit append: %w", context.DeadlineExceeded)
	}
	var pe *pgconn.PgError
	if !errors.As(err, &pe) {
		return errors.New("holdout audit append failed")
	}
	switch pe.Code {
	case sqlDeadlock, sqlSerialization, sqlLockTimeout:
		return fmt.Errorf("holdout audit append: %w (SQLSTATE %s)", store.ErrRetry, pe.Code)
	}
	return fmt.Errorf("holdout audit append failed (SQLSTATE %s)", pe.Code)
}

// Update implements [holdout.Backend].
func (b *HoldoutBackend) Update(ctx context.Context, suite holdout.SuiteID, fn func(*holdout.State, holdout.WriteTx) error) error {
	if err := ctx.Err(); err != nil {
		return err
	}
	if err := holdout.CheckStorable(suite, &holdout.State{}); err != nil {
		return err
	}
	release, err := b.s.gates.acquire(ctx, suite, b.s.lockWait)
	if err != nil {
		return err
	}
	defer release()
	tx, err := b.s.holdout.BeginTx(ctx, pgx.TxOptions{IsoLevel: pgx.ReadCommitted})
	if err != nil {
		return holdoutErr("holdout begin", err)
	}
	committed := false
	defer func() {
		if !committed {
			rollback(ctx, tx)
		}
	}()
	repo, issue := string(suite.Repo), suite.Issue
	if _, err = tx.Exec(ctx, `INSERT INTO holdout_suites (repo, issue) VALUES ($1, $2) ON CONFLICT DO NOTHING`, repo, issue); err != nil {
		return holdoutErr("holdout create suite", err)
	}
	var one int
	if err = tx.QueryRow(ctx, `SELECT 1 FROM holdout_suites WHERE repo = $1 AND issue = $2 FOR UPDATE`, repo, issue).Scan(&one); err != nil {
		return holdoutErr("holdout lock suite", err)
	}
	loaded, err := loadHoldout(ctx, tx, suite)
	if err != nil {
		return err
	}
	before, st := loaded.Clone(), loaded.Clone()
	wtx := &holdoutWriteTx{holdoutReadTx: &holdoutReadTx{ctx: ctx, tx: tx, suite: suite}}
	ferr := fn(&st, wtx)
	if wtx.sticky != nil {
		return stickyResult(ferr, wtx.sticky)
	}
	if ferr != nil {
		return ferr
	}
	wrote, err := storeHoldoutState(ctx, tx, suite, &before, &st)
	if err != nil {
		return err
	}
	if !wrote && !wtx.wroteFiles && len(wtx.staged) == 0 {
		// Nothing to store: return without committing, so the deferred rollback undoes the suite row inserted above
		// and a refused call leaves none. The insert and the row lock stay, because they serialize writers across
		// processes, including on a suite that has no row yet.
		return nil
	}
	if b.beforeChainAppend != nil {
		b.beforeChainAppend(ctx)
	}
	if aerr := appendStaged(ctx, tx, b.s.now, wtx.staged); aerr != nil {
		return aerr
	}
	if err = tx.Commit(ctx); err != nil {
		return holdoutErr("holdout commit", err)
	}
	committed = true
	return nil
}

// stickyResult picks the error of a write whose transaction failed. A caller that wrapped the sticky error (the
// fail-closed ErrHalted of RecordOutcome, Open and OpenPinned) keeps its own error. A wrap that adds
// [holdout.ErrAudit] to a sticky error that lacks it (the Store wraps every failed Append that way) does not:
// a read failure must not be reported as an audit failure. ErrHalted wins over that rule, so a wrapper that
// carries both keeps the halt.
func stickyResult(ferr, sticky error) error {
	if ferr != nil && errors.Is(ferr, sticky) && (errors.Is(ferr, holdout.ErrHalted) || errors.Is(sticky, holdout.ErrAudit) || !errors.Is(ferr, holdout.ErrAudit)) {
		return ferr
	}
	return sticky
}

// appendStaged appends the staged records to the decision chain in tx, in order. A failure is [holdout.ErrAudit]
// with the sanitized cause.
func appendStaged(ctx context.Context, tx pgx.Tx, now func() time.Time, staged []audit.Record) error {
	if len(staged) == 0 {
		return nil
	}
	l, err := audit.New(txChain{id: store.ChainDecision, tx: tx}, now)
	if err != nil {
		return fmt.Errorf("%w: %w", holdout.ErrAudit, auditAppendErr(err))
	}
	for i := range staged {
		if _, err = l.Append(ctx, staged[i]); err != nil {
			return fmt.Errorf("%w: %w", holdout.ErrAudit, auditAppendErr(err))
		}
	}
	return nil
}

// storeHoldoutState checks the state a function produced and writes what changed. The checks come first, so a state
// that cannot be stored faithfully or that rewrites history reaches no statement. After the writes the suite is read
// back and must equal the state asked for. wrote reports whether any statement ran.
func storeHoldoutState(ctx context.Context, tx pgx.Tx, suite holdout.SuiteID, before, st *holdout.State) (bool, error) {
	if err := holdout.CheckStorable(suite, st); err != nil {
		return false, err
	}
	if err := holdout.CheckAppendOnly(before, st); err != nil {
		return false, err
	}
	n, err := writeHoldoutDiff(ctx, tx, suite, before, st)
	if err != nil {
		return false, err
	}
	if n == 0 {
		// Same transaction, row locked, nothing written: a reload would read what was loaded.
		return false, holdoutVerify(st, before)
	}
	reload, err := loadHoldout(ctx, tx, suite)
	if err != nil {
		return true, err
	}
	return true, holdoutVerify(st, &reload)
}

// View implements [holdout.Backend]. It reads one REPEATABLE READ snapshot, so the state and every lookup in fn agree.
func (b *HoldoutBackend) View(ctx context.Context, suite holdout.SuiteID, fn func(*holdout.State, holdout.ReadTx) error) error {
	if err := ctx.Err(); err != nil {
		return err
	}
	if err := holdout.CheckStorable(suite, &holdout.State{}); err != nil {
		return err
	}
	tx, err := b.s.holdout.BeginTx(ctx, pgx.TxOptions{IsoLevel: pgx.RepeatableRead, AccessMode: pgx.ReadOnly})
	if err != nil {
		return holdoutErr("holdout begin", err)
	}
	defer rollback(ctx, tx)
	st, err := loadHoldout(ctx, tx, suite)
	if err != nil {
		return err
	}
	rtx := &holdoutReadTx{ctx: ctx, tx: tx, suite: suite}
	ferr := fn(&st, rtx)
	if rtx.sticky != nil {
		return rtx.sticky
	}
	return ferr
}

// SuiteOfRun implements [holdout.Backend].
func (b *HoldoutBackend) SuiteOfRun(ctx context.Context, runID string) (holdout.SuiteID, bool, error) {
	if err := ctx.Err(); err != nil {
		return holdout.SuiteID{}, false, err
	}
	if !representable(runID) {
		return holdout.SuiteID{}, false, nil
	}
	var repo string
	var issue int
	err := b.s.holdout.QueryRow(ctx, `SELECT repo, issue FROM holdout_runs WHERE run_id = $1`, runID).Scan(&repo, &issue)
	switch {
	case errors.Is(err, pgx.ErrNoRows):
		return holdout.SuiteID{}, false, nil
	case err != nil:
		return holdout.SuiteID{}, false, holdoutErr("holdout run lookup", err)
	}
	return holdout.SuiteID{Repo: forge.RepoID(repo), Issue: issue}, true, nil
}
