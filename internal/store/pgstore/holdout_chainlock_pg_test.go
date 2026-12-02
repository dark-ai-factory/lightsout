// Copyright 2026 The Lightsout Authors
// SPDX-License-Identifier: Apache-2.0

package pgstore_test

import (
	"context"
	"errors"
	"fmt"
	"strings"
	"testing"
	"time"

	"github.com/google/go-cmp/cmp"

	"github.com/elliott-davis/lightsout/internal/audit"
	"github.com/elliott-davis/lightsout/internal/holdout"
	"github.com/elliott-davis/lightsout/internal/store"
	"github.com/elliott-davis/lightsout/internal/store/pgstore"
)

// hoStage stages a record through the transaction's Auditor.
func hoStage(t *testing.T, ctx context.Context, tx holdout.WriteTx, target string) audit.Entry { //nolint:revive // t first is the repo's helper style
	t.Helper()
	a, ok := tx.(holdout.Auditor)
	if !ok {
		t.Fatal("the transaction is not an Auditor")
	}
	e, err := a.Append(ctx, hoRecord(target))
	if err != nil {
		t.Fatalf("stage %s: %v", target, err)
	}
	return e
}

func hoAddRun(st *holdout.State, suite holdout.SuiteID) {
	const id, assignment = "r", "asg-a"
	if st.Runs == nil {
		st.Runs = map[string]*holdout.RunState{}
	}
	st.Runs[id] = &holdout.RunState{
		Record:   holdout.RunRecord{RunID: id, Suite: suite},
		Attempts: []holdout.AttemptState{{Number: 1, Assignment: assignment}},
	}
}

func decisionTargets(entries []audit.Entry) []string {
	var out []string
	for i := range entries {
		out = append(out, entries[i].Target)
	}
	return out
}

func TestHoldoutChainLockNotHeldAcrossReadback_PG(t *testing.T) { // NFR-4, SEC-1 (#84 chain-lock-held-across-readback)
	baseURL(t)
	t.Run("another writer appends before the staged record", func(t *testing.T) {
		e := newHoEnv(t, func(c *pgstore.Config) { c.LockTimeout = 300 * time.Millisecond })
		ctx := t.Context()
		var calls int
		var hookErr error
		b := e.st.Holdouts().WithBeforeChainAppend(func(ctx context.Context) {
			calls++
			hookErr = e.st.Tx(ctx, func(ctx context.Context, tx store.Txn) error {
				_, err := tx.Append(ctx, hoRecord("holdout.test-other"))
				return err
			})
		})
		err := b.Update(ctx, hoSuite(1), func(st *holdout.State, tx holdout.WriteTx) error {
			hoStage(t, ctx, tx, "holdout.test-staged")
			hoAddRun(st, hoSuite(1))
			return nil
		})
		if err != nil {
			t.Fatalf("update: %v", err)
		}
		if calls != 1 || hookErr != nil {
			t.Fatalf("hook ran %d times, error %v; want once and nil (the head lock was held across the readback)", calls, hookErr)
		}
		got := decisionTargets(chain(t, e.st.Decisions(), e.clock.Now))
		if diff := cmp.Diff([]string{"holdout.test-other", "holdout.test-staged"}, got); diff != "" {
			t.Errorf("decision chain (-want +got):\n%s", diff)
		}
	})
	t.Run("the state writes run before the chain step", func(t *testing.T) { // NFR-4, SEC-1 (#84 chain-lock-held-across-readback: writes, reload and verify run before the head lock)
		// The probe needs its own holdout connection while the outer transaction holds one.
		e := newHoEnv(t, func(c *pgstore.Config) { c.LockTimeout, c.HoldoutConns = 300*time.Millisecond, 2 })
		ctx := t.Context()
		var calls int
		var probeErr error
		// The probe inserts run "r" (the global primary key of holdout_runs) on another suite, so it waits on the
		// outer transaction's uncommitted row and hits lock_timeout only if the diff writes already ran.
		b := e.st.Holdouts().WithBeforeChainAppend(func(ctx context.Context) {
			calls++
			probeErr = e.st.Holdouts().Update(ctx, hoSuite(2), func(st *holdout.State, _ holdout.WriteTx) error {
				hoAddRun(st, hoSuite(2))
				return nil
			})
		})
		err := b.Update(ctx, hoSuite(1), func(st *holdout.State, tx holdout.WriteTx) error {
			hoStage(t, ctx, tx, "holdout.test-staged")
			hoAddRun(st, hoSuite(1))
			return nil
		})
		if err != nil {
			t.Fatalf("update: %v", err)
		}
		if calls != 1 {
			t.Fatalf("hook ran %d times, want 1", calls)
		}
		if !errors.Is(probeErr, store.ErrRetry) {
			t.Errorf("probe error = %v, want ErrRetry (the diff writes did not run before the chain step)", probeErr)
		}
		verr := b.View(ctx, hoSuite(1), func(st *holdout.State, _ holdout.ReadTx) error {
			if st.Runs["r"] == nil {
				t.Error("the state change was not stored")
			}
			return nil
		})
		if verr != nil {
			t.Fatal(verr)
		}
		if n := countEntries(chain(t, e.st.Decisions(), e.clock.Now), "holdout.test-staged", "ok"); n != 1 {
			t.Errorf("committed entries = %d, want 1", n)
		}
	})
}

func TestHoldoutChainLockFreeDuringFn_PG(t *testing.T) { // NFR-4, SEC-1 (#84 chain-lock-held-across-readback)
	baseURL(t)
	e := newHoEnv(t, func(c *pgstore.Config) { c.LockTimeout = 300 * time.Millisecond })
	ctx := t.Context()
	var otherErr error
	err := e.st.Holdouts().Update(ctx, hoSuite(1), func(st *holdout.State, tx holdout.WriteTx) error {
		hoStage(t, ctx, tx, "holdout.test-staged")
		// Before WI-21d, staging locked the chain head inside this transaction, so this append timed out with ErrRetry.
		otherErr = e.st.Tx(ctx, func(ctx context.Context, tx store.Txn) error {
			_, err := tx.Append(ctx, hoRecord("holdout.test-other"))
			return err
		})
		hoAddRun(st, hoSuite(1))
		return nil
	})
	if err != nil {
		t.Fatalf("update: %v", err)
	}
	if otherErr != nil {
		t.Fatalf("append from another transaction while fn ran: %v (the head lock was held during fn)", otherErr)
	}
	got := decisionTargets(chain(t, e.st.Decisions(), e.clock.Now))
	if diff := cmp.Diff([]string{"holdout.test-other", "holdout.test-staged"}, got); diff != "" {
		t.Errorf("decision chain (-want +got):\n%s", diff)
	}
}

func TestHoldoutStagedAuditOrderAndCommit_PG(t *testing.T) { // NFR-4
	baseURL(t)
	e := newHoEnv(t, nil)
	ctx := t.Context()
	b := e.st.Holdouts()
	err := b.Update(ctx, hoSuite(1), func(st *holdout.State, tx holdout.WriteTx) error {
		for _, name := range []string{"holdout.test-a", "holdout.test-b"} {
			if got := hoStage(t, ctx, tx, name); got.Seq != 0 || got.Hash != (audit.Hash{}) {
				t.Errorf("Append returned a non-zero entry: %+v", got)
			}
		}
		hoAddRun(st, hoSuite(1))
		return nil
	})
	if err != nil {
		t.Fatal(err)
	}
	if diff := cmp.Diff([]string{"holdout.test-a", "holdout.test-b"}, decisionTargets(chain(t, e.st.Decisions(), e.clock.Now))); diff != "" {
		t.Errorf("decision chain (-want +got):\n%s", diff)
	}
	verr := b.View(ctx, hoSuite(1), func(st *holdout.State, _ holdout.ReadTx) error {
		if st.Runs["r"] == nil {
			t.Error("the state change was not stored")
		}
		return nil
	})
	if verr != nil {
		t.Fatal(verr)
	}
}

func TestHoldoutInvalidStagedRecordFailsAtAppend_PG(t *testing.T) { // NFR-4 negative
	baseURL(t)
	e := newHoEnv(t, nil)
	ctx := t.Context()
	b := e.st.Holdouts()
	err := b.Update(ctx, hoSuite(1), func(st *holdout.State, tx holdout.WriteTx) error {
		a, ok := tx.(holdout.Auditor)
		if !ok {
			t.Fatal("the transaction is not an Auditor")
		}
		if _, aerr := a.Append(ctx, audit.Record{}); !errors.Is(aerr, audit.ErrInvalidRecord) {
			t.Errorf("Append(zero) = %v, want ErrInvalidRecord", aerr)
		}
		// The caller ignores the refusal and carries on; the write must still fail.
		hoAddRun(st, hoSuite(1))
		return nil
	})
	if !errors.Is(err, holdout.ErrAudit) {
		t.Fatalf("got %v, want ErrAudit", err)
	}
	verr := b.View(ctx, hoSuite(1), func(st *holdout.State, _ holdout.ReadTx) error {
		if len(st.Runs) != 0 {
			t.Errorf("the refused write stored a run: %+v", st.Runs)
		}
		return nil
	})
	if verr != nil {
		t.Fatal(verr)
	}
	if n := len(chain(t, e.st.Decisions(), e.clock.Now)); n != 0 {
		t.Errorf("decision chain has %d entries, want 0", n)
	}
}

func hoSuiteRows(t *testing.T, e *hoEnv) int {
	t.Helper()
	var n int
	if err := admin(t, e.owner).QueryRow(t.Context(), `SELECT count(*) FROM holdout_suites WHERE issue = 7`).Scan(&n); err != nil {
		t.Fatal(err)
	}
	return n
}

func hoRefused0(t *testing.T) {
	t.Helper()
	e := newHoEnv(t, nil)
	rr := hoRun(holdout.Revision("sha256:" + strings.Repeat("1", 64)))
	rr.Suite = hoSuite(7)
	_, err := e.hs.IssueGrant(t.Context(), "scheduler", rr)
	if !errors.Is(err, holdout.ErrNotFound) {
		t.Fatalf("got %v, want ErrNotFound", err)
	}
	if n := hoSuiteRows(t, e); n != 0 {
		t.Errorf("%d suite rows, want 0", n)
	}
	// The suite was never proposed, so it has no bound issue node: the refusal is the install decision form (WI-21h).
	if n := countEntries(chain(t, e.st.Denials(), e.clock.Now), opIssueGrnt, "denied"); n != 1 {
		t.Errorf("%d denied entries, want 1", n)
	}
}

func hoRefused1(t *testing.T) {
	t.Helper()
	e := newHoEnv(t, nil)
	if err := e.st.Holdouts().Update(t.Context(), hoSuite(7), func(*holdout.State, holdout.WriteTx) error { return nil }); err != nil {
		t.Fatal(err)
	}
	if n := hoSuiteRows(t, e); n != 0 {
		t.Errorf("%d suite rows, want 0", n)
	}
}

func hoRefused2(t *testing.T) {
	t.Helper()
	e := newHoEnv(t, nil)
	boom := errors.New("boom")
	if err := e.st.Holdouts().Update(t.Context(), hoSuite(7), func(*holdout.State, holdout.WriteTx) error { return boom }); !errors.Is(err, boom) {
		t.Fatalf("got %v", err)
	}
	if n := hoSuiteRows(t, e); n != 0 {
		t.Errorf("%d suite rows, want 0", n)
	}
}

func hoRefused3(t *testing.T) {
	t.Helper()
	e := newHoEnv(t, nil)
	e.active(7, "a")
	b := e.st.Holdouts()
	view := func() holdout.State {
		var out holdout.State
		if err := b.View(t.Context(), hoSuite(7), func(st *holdout.State, _ holdout.ReadTx) error {
			out = st.Clone()
			return nil
		}); err != nil {
			t.Fatal(err)
		}
		return out
	}
	before := view()
	if err := b.Update(t.Context(), hoSuite(7), func(*holdout.State, holdout.WriteTx) error { return nil }); err != nil {
		t.Fatal(err)
	}
	if diff := cmp.Diff(before, view()); diff != "" {
		t.Errorf("state changed (-before +after):\n%s", diff)
	}
	if n := hoSuiteRows(t, e); n != 1 {
		t.Errorf("%d suite rows, want 1", n)
	}
}

func hoRefused4(t *testing.T) {
	t.Helper()
	e := newHoEnv(t, nil)
	ctx := t.Context()
	err := e.st.Holdouts().Update(ctx, hoSuite(7), func(_ *holdout.State, tx holdout.WriteTx) error {
		hoStage(t, ctx, tx, "holdout.test-staged")
		return nil
	})
	if err != nil {
		t.Fatal(err)
	}
	if n := countEntries(chain(t, e.st.Decisions(), e.clock.Now), "holdout.test-staged", "ok"); n != 1 {
		t.Errorf("%d staged entries, want 1", n)
	}
}

func hoRefused5(t *testing.T) {
	t.Helper()
	e := newHoEnv(t, nil)
	if err := e.st.Holdouts().Update(t.Context(), hoSuite(7), func(*holdout.State, holdout.WriteTx) error { return errors.New("no") }); err == nil {
		t.Fatal("want an error")
	}
	if _, err := e.propose(7, hoBundle(7, "", "x")); err != nil {
		t.Fatalf("propose: %v", err)
	}
	if n := hoSuiteRows(t, e); n != 1 {
		t.Errorf("%d suite rows, want 1", n)
	}
}

func TestHoldoutRefusedWriteCreatesNoSuiteRow_PG(t *testing.T) { // INT-6, NFR-4 (#84 refused-write-creates-suite-row)
	baseURL(t)
	for _, c := range []struct {
		name string
		run  func(*testing.T)
	}{
		{"a grant on a suite never proposed", hoRefused0},
		{"an update that changes nothing", hoRefused1},
		{"an update that fails", hoRefused2},
		{"a no-op update leaves an existing suite unchanged", hoRefused3},
		{"a staged record on a new suite is not lost", hoRefused4},
		{"a propose after a refused call succeeds", hoRefused5},
	} {
		t.Run(c.name, c.run)
	}
}

const hoStagedTarget = "holdout.test-staged"

func hoStagedCount(t *testing.T, e *hoEnv) int {
	t.Helper()
	return countEntries(chain(t, e.st.Decisions(), e.clock.Now), hoStagedTarget, "ok")
}

// hoRetryCommitsOne proves the rollback left nothing behind: a later write that stages one record on the same suite
// commits exactly one entry.
func hoRetryCommitsOne(t *testing.T, e *hoEnv, suite holdout.SuiteID) {
	t.Helper()
	err := e.st.Holdouts().Update(t.Context(), suite, func(_ *holdout.State, tx holdout.WriteTx) error {
		hoStage(t, t.Context(), tx, hoStagedTarget)
		return nil
	})
	if err != nil {
		t.Fatalf("later valid write: %v", err)
	}
	if n := hoStagedCount(t, e); n != 1 {
		t.Errorf("after the later write the chain holds %d %s entries, want 1", n, hoStagedTarget)
	}
}

// hoHasRun reports whether the suite stores the run hoAddRun adds.
func hoHasRun(t *testing.T, e *hoEnv, suite holdout.SuiteID) bool {
	t.Helper()
	var found bool
	err := e.st.Holdouts().View(t.Context(), suite, func(st *holdout.State, _ holdout.ReadTx) error {
		_, found = st.Runs["r"]
		return nil
	})
	if err != nil {
		t.Fatal(err)
	}
	return found
}

// TestHoldoutStagedThenFailedWriteLeavesNoEntry_PG: a write that staged a valid record first and then failed by any
// path commits neither the record nor the state change, and leaves the suite writable.
func TestHoldoutStagedThenFailedWriteLeavesNoEntry_PG(t *testing.T) { // NFR-4, INT-6 negative
	baseURL(t)
	t.Run("sticky read failure", hoStagedStickyRead)
	t.Run("sticky read failure then audit-wrapped append", hoStagedStickyReadThenAppend)
	t.Run("fn error", hoStagedFnError)
	t.Run("unstorable state (CheckStorable)", hoStagedUnstorable)
	t.Run("history rewrite (CheckAppendOnly)", hoStagedHistoryRewrite)
	t.Run("diff-write conflict", hoStagedDiffWriteConflict)
}

// hoRunCount returns how many runs the suite stores.
func hoRunCount(t *testing.T, e *hoEnv, suite holdout.SuiteID) int {
	t.Helper()
	var n int
	err := e.st.Holdouts().View(t.Context(), suite, func(st *holdout.State, _ holdout.ReadTx) error {
		n = len(st.Runs)
		return nil
	})
	if err != nil {
		t.Fatal(err)
	}
	return n
}

func hoStagedStickyRead(t *testing.T) {
	e := newHoEnv(t, nil)
	seedHoldout(t, e.st)
	rev := holdout.Revision("sha256:" + strings.Repeat("1", 64))
	rc := admin(t, e.runURL)
	mustExec(t, rc, `INSERT INTO holdout_blob_files (repo, issue, revision, ord, path, mode, kind, bytes)
		VALUES ('github:1', 5, '`+string(rev)+`', 1, 'extra_test.go', 420, 'test', '\x78')`)
	err := e.st.Holdouts().Update(t.Context(), hoSuite(5), func(st *holdout.State, tx holdout.WriteTx) error {
		hoStage(t, t.Context(), tx, hoStagedTarget)
		hoAddRun(st, hoSuite(5))
		if _, ok := tx.Files(rev); ok {
			t.Error("Files returned a set with more rows than its count")
		}
		return nil // the miss is ignored on purpose: the sticky check must refuse the write
	})
	if err == nil {
		t.Fatal("a write that ignored a failed read succeeded")
	}
	if n := hoStagedCount(t, e); n != 0 {
		t.Errorf("chain holds %d staged entries, want 0", n)
	}
	if hoHasRun(t, e, hoSuite(5)) {
		t.Error("the refused write stored its run")
	}
	// The extra row fails every later read of that revision, but a write that does not read it commits.
	hoRetryCommitsOne(t, e, hoSuite(5))
}

// hoStagedStickyReadThenAppend fails a read, then appends and returns the Append error wrapped in ErrAudit the way
// Store.flush does. The read failure must come back as itself, not as an audit failure.
func hoStagedStickyReadThenAppend(t *testing.T) {
	e := newHoEnv(t, nil)
	seedHoldout(t, e.st)
	rev := holdout.Revision("sha256:" + strings.Repeat("1", 64))
	rc := admin(t, e.runURL)
	mustExec(t, rc, `INSERT INTO holdout_blob_files (repo, issue, revision, ord, path, mode, kind, bytes)
		VALUES ('github:1', 5, '`+string(rev)+`', 1, 'extra_test.go', 420, 'test', '\x78')`)
	before := hoRunCount(t, e, hoSuite(5))
	var readErr error
	err := e.st.Holdouts().Update(t.Context(), hoSuite(5), func(st *holdout.State, tx holdout.WriteTx) error {
		hoAddRun(st, hoSuite(5))
		if _, ok := tx.Files(rev); ok {
			t.Error("Files returned a set with more rows than its count")
		}
		a, ok := tx.(holdout.Auditor)
		if !ok {
			t.Fatal("the transaction is not an Auditor")
		}
		_, aerr := a.Append(t.Context(), hoRecord(hoStagedTarget))
		if aerr == nil {
			t.Error("Append succeeded on a transaction with a failed read")
			return nil
		}
		readErr = aerr
		return fmt.Errorf("%w: %w", holdout.ErrAudit, aerr)
	})
	if err == nil {
		t.Fatal("a write that failed a read then appended succeeded")
	}
	if readErr == nil || !errors.Is(err, readErr) {
		t.Errorf("got %v, want the read failure %v", err, readErr)
	}
	if errors.Is(err, holdout.ErrAudit) {
		t.Errorf("got %v, want the read failure, not an audit failure", err)
	}
	if n := hoStagedCount(t, e); n != 0 {
		t.Errorf("chain holds %d staged entries, want 0", n)
	}
	if n := hoRunCount(t, e, hoSuite(5)); n != before {
		t.Errorf("the refused write left %d runs, want %d", n, before)
	}
}

func hoStagedFnError(t *testing.T) {
	e := newHoEnv(t, nil)
	boom := errors.New("boom")
	err := e.st.Holdouts().Update(t.Context(), hoSuite(1), func(st *holdout.State, tx holdout.WriteTx) error {
		hoStage(t, t.Context(), tx, hoStagedTarget)
		hoAddRun(st, hoSuite(1))
		return boom
	})
	if !errors.Is(err, boom) {
		t.Fatalf("got %v, want boom", err)
	}
	if n := hoStagedCount(t, e); n != 0 {
		t.Errorf("chain holds %d staged entries, want 0", n)
	}
	if hoHasRun(t, e, hoSuite(1)) {
		t.Error("the failed write stored its run")
	}
	hoRetryCommitsOne(t, e, hoSuite(1))
}

func hoStagedUnstorable(t *testing.T) {
	e := newHoEnv(t, nil)
	for name, id := range map[string]string{"NUL": "r\x00x", "invalid UTF-8": "r\xffx"} {
		err := e.st.Holdouts().Update(t.Context(), hoSuite(1), func(st *holdout.State, tx holdout.WriteTx) error {
			hoStage(t, t.Context(), tx, hoStagedTarget)
			st.Runs = map[string]*holdout.RunState{id: {
				Record:   holdout.RunRecord{RunID: id, Suite: hoSuite(1)},
				Attempts: []holdout.AttemptState{{Number: 1, Assignment: "asg-a"}},
			}}
			return nil
		})
		if !errors.Is(err, holdout.ErrInvalid) {
			t.Fatalf("%s: got %v, want ErrInvalid", name, err)
		}
		if n := hoStagedCount(t, e); n != 0 {
			t.Errorf("%s: chain holds %d staged entries, want 0", name, n)
		}
	}
	if n := hoRunCount(t, e, hoSuite(1)); n != 0 {
		t.Errorf("the refused write stored %d runs, want 0", n)
	}
	hoRetryCommitsOne(t, e, hoSuite(1))
}

func hoStagedHistoryRewrite(t *testing.T) {
	e := newHoEnv(t, nil)
	rev := e.active(7, "a")
	before := hoStagedCount(t, e)
	rewrites := map[string]func(st *holdout.State){
		"delete a revision": func(st *holdout.State) { delete(st.Revisions, rev) },
		"add a revision born active": func(st *holdout.State) {
			other := holdout.Revision("sha256:" + strings.Repeat("7", 64))
			st.Revisions[other] = &holdout.RevisionRecord{Revision: other, Status: holdout.StatusActive, Bundle: st.Revisions[rev].Bundle}
		},
	}
	for name, rewrite := range rewrites {
		err := e.st.Holdouts().Update(t.Context(), hoSuite(7), func(st *holdout.State, tx holdout.WriteTx) error {
			hoStage(t, t.Context(), tx, hoStagedTarget)
			rewrite(st)
			return nil
		})
		if !errors.Is(err, holdout.ErrConflict) {
			t.Fatalf("%s: got %v, want ErrConflict", name, err)
		}
		if n := hoStagedCount(t, e); n != before {
			t.Errorf("%s: chain holds %d staged entries, want %d", name, n, before)
		}
		verr := e.st.Holdouts().View(t.Context(), hoSuite(7), func(st *holdout.State, _ holdout.ReadTx) error {
			if rec := st.Revisions[rev]; len(st.Revisions) != 1 || rec == nil || rec.Status != holdout.StatusActive {
				t.Errorf("%s: the stored state changed: %+v", name, st.Revisions)
			}
			return nil
		})
		if verr != nil {
			t.Fatal(verr)
		}
	}
	hoRetryCommitsOne(t, e, hoSuite(7))
}

func hoStagedDiffWriteConflict(t *testing.T) {
	e := newHoEnv(t, nil)
	if err := e.st.Holdouts().Update(t.Context(), hoSuite(2), func(st *holdout.State, _ holdout.WriteTx) error {
		hoAddRun(st, hoSuite(2))
		return nil
	}); err != nil {
		t.Fatal(err)
	}
	err := e.st.Holdouts().Update(t.Context(), hoSuite(1), func(st *holdout.State, tx holdout.WriteTx) error {
		hoStage(t, t.Context(), tx, hoStagedTarget)
		hoAddRun(st, hoSuite(1))
		return nil
	})
	if !errors.Is(err, holdout.ErrConflict) {
		t.Fatalf("got %v, want ErrConflict", err)
	}
	if n := hoStagedCount(t, e); n != 0 {
		t.Errorf("chain holds %d staged entries, want 0", n)
	}
	if hoHasRun(t, e, hoSuite(1)) {
		t.Error("the conflicting write stored its run on suite 1")
	}
	if !hoHasRun(t, e, hoSuite(2)) {
		t.Error("the first run is gone from suite 2")
	}
	hoRetryCommitsOne(t, e, hoSuite(1))
}
