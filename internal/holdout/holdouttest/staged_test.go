// Copyright 2026 The Lightsout Authors
// SPDX-License-Identifier: Apache-2.0

package holdouttest

import (
	"context"
	"fmt"
	"slices"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/elliott-davis/lightsout/internal/audit"
	"github.com/elliott-davis/lightsout/internal/holdout"
)

// miniBackend is the smallest backend whose write transaction is an Auditor: one mutex, state per suite, global run
// and assignment indexes checked at commit. A correct one stages the transaction's records and appends them after
// the commit checks; a leaky one appends them straight to the log, so they outlive a commit that fails.
type miniBackend struct {
	mu          sync.Mutex
	log         holdout.Auditor
	leaky       bool
	suites      map[holdout.SuiteID]holdout.State
	blobs       map[holdout.Revision][]holdout.File
	runs        map[string]holdout.SuiteID
	assignments map[string]bool
}

func newMiniBackend(log holdout.Auditor, leaky bool) *miniBackend {
	return &miniBackend{
		log: log, leaky: leaky,
		suites: map[holdout.SuiteID]holdout.State{}, blobs: map[holdout.Revision][]holdout.File{},
		runs: map[string]holdout.SuiteID{}, assignments: map[string]bool{},
	}
}

type miniTx struct {
	b       *miniBackend
	pending map[holdout.Revision][]holdout.File
	staged  []audit.Record
}

func (t *miniTx) RunSuite(id string) (holdout.SuiteID, bool) { s, ok := t.b.runs[id]; return s, ok }
func (t *miniTx) AssignmentBound(a string) bool              { return t.b.assignments[a] }

func (t *miniTx) Files(rev holdout.Revision) ([]holdout.File, bool) {
	if f, ok := t.pending[rev]; ok {
		return f, true
	}
	f, ok := t.b.blobs[rev]
	return f, ok
}

func (t *miniTx) PutFiles(rev holdout.Revision, files []holdout.File) error {
	t.pending[rev] = cloneFiles(files)
	return nil
}

func (t *miniTx) Append(ctx context.Context, r audit.Record) (audit.Entry, error) {
	if t.b.leaky {
		return t.b.log.Append(ctx, r)
	}
	t.staged = append(t.staged, r)
	return audit.Entry{}, nil
}

func (b *miniBackend) View(_ context.Context, s holdout.SuiteID, fn func(*holdout.State, holdout.ReadTx) error) error {
	b.mu.Lock()
	defer b.mu.Unlock()
	st := b.suites[s].Clone()
	return fn(&st, &miniTx{b: b})
}

func (b *miniBackend) Update(ctx context.Context, s holdout.SuiteID, fn func(*holdout.State, holdout.WriteTx) error) error {
	b.mu.Lock()
	defer b.mu.Unlock()
	st := b.suites[s].Clone()
	tx := &miniTx{b: b, pending: map[holdout.Revision][]holdout.File{}}
	if err := fn(&st, tx); err != nil {
		return err
	}
	for id := range st.Runs {
		if owner, ok := b.runs[id]; ok && owner != s {
			return fmt.Errorf("run %q belongs to another suite: %w", id, holdout.ErrConflict)
		}
	}
	for id, run := range st.Runs {
		b.runs[id] = s
		for i := range run.Attempts {
			b.assignments[run.Attempts[i].Assignment] = true
		}
	}
	for rev, f := range tx.pending {
		b.blobs[rev] = f
	}
	b.suites[s] = st
	for i := range tx.staged {
		if _, err := b.log.Append(ctx, tx.staged[i]); err != nil {
			return err
		}
	}
	return nil
}

func (b *miniBackend) SuiteOfRun(_ context.Context, id string) (holdout.SuiteID, bool, error) {
	b.mu.Lock()
	defer b.mu.Unlock()
	s, ok := b.runs[id]
	return s, ok, nil
}

func miniFactory(leaky bool) NewBackend { return miniFactoryDeclaring(leaky, true, false) }

// plainTxBackend hides the Auditor of miniBackend's write transaction, leaving a plain [holdout.WriteTx].
type plainTxBackend struct{ *miniBackend }

func (b plainTxBackend) Update(ctx context.Context, s holdout.SuiteID, fn func(*holdout.State, holdout.WriteTx) error) error {
	return b.miniBackend.Update(ctx, s, func(st *holdout.State, tx holdout.WriteTx) error {
		return fn(st, struct{ holdout.WriteTx }{tx})
	})
}

// miniFactoryDeclaring is miniFactory with the TxAuditor declaration set explicitly, and with the write
// transaction's Auditor hidden when plainTx is set.
func miniFactoryDeclaring(leaky, txAuditor, plainTx bool) NewBackend {
	return func(t *testing.T, clock func() time.Time) Backend {
		t.Helper()
		log, err := audit.New(audit.NewMemory(), clock)
		if err != nil {
			t.Fatal(err)
		}
		var be holdout.Backend = newMiniBackend(log, leaky)
		if plainTx {
			be = plainTxBackend{newMiniBackend(log, leaky)}
		}
		return Backend{
			Backend:   be,
			Audit:     log,
			TxAuditor: txAuditor,
			Entries: func(t *testing.T) []audit.Entry {
				t.Helper()
				en, rerr := log.Read(t.Context(), 1, audit.MaxReadLimit)
				if rerr != nil {
					t.Fatal(rerr)
				}
				return en
			},
		}
	}
}

// TestStagedAuditCheckCatchesLeakyBackend proves the staged-audit check can fail: a transaction auditor that appends
// straight to the log leaves a success entry behind a commit that fails, and the check must say so.
func TestStagedAuditCheckCatchesLeakyBackend(t *testing.T) { // NFR-4 negative
	t.Parallel()
	t.Run("a correct backend has no problems", func(t *testing.T) {
		t.Parallel()
		nb := miniFactory(false)
		if problems := checkStagedAudit(newEnv(t, nb), nb); len(problems) != 0 {
			t.Errorf("problems on a correct backend: %v", problems)
		}
	})
	t.Run("a TxAuditor declaration that is wrong is a problem", func(t *testing.T) {
		t.Parallel()
		// Declares a plain transaction, but the write transaction is an Auditor.
		nb := miniFactoryDeclaring(false, false, false)
		if problems := checkStagedAudit(newEnv(t, nb), nb); !slices.ContainsFunc(problems, func(p string) bool { return strings.Contains(p, "TxAuditor") }) {
			t.Errorf("problems = %v, want one about the TxAuditor declaration", problems)
		}
		// Declares an Auditor, but the write transaction is plain.
		plain := miniFactoryDeclaring(false, true, true)
		if problems := checkStagedAudit(newEnv(t, plain), plain); !slices.ContainsFunc(problems, func(p string) bool { return strings.Contains(p, "TxAuditor") }) {
			t.Errorf("problems = %v, want one about the TxAuditor declaration", problems)
		}
	})
	t.Run("a leaky backend is caught at the commit-time case", func(t *testing.T) {
		t.Parallel()
		nb := miniFactory(true)
		problems := checkStagedAudit(newEnv(t, nb), nb)
		if !slices.ContainsFunc(problems, func(p string) bool { return strings.Contains(p, "suite 8") }) {
			t.Errorf("problems on a leaky backend = %v, want one that names the leaked suite 8 entry", problems)
		}
	})
}
