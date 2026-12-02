// Copyright 2026 The Lightsout Authors
// SPDX-License-Identifier: Apache-2.0

package holdouttest

import (
	"context"
	"fmt"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/elliott-davis/lightsout/internal/audit"
	"github.com/elliott-davis/lightsout/internal/holdout"
	"github.com/elliott-davis/lightsout/internal/store"
)

// TestFlushProbe_FlagsWorkAfterFlush proves the flush-last check can fail: work after the first audit append is a
// problem, and the same work before it is not.
func TestFlushProbe_FlagsWorkAfterFlush(t *testing.T) { // NFR-4
	t.Parallel()
	rec := flushRec
	run := func(t *testing.T, fn func(p *flushProbe, st *holdout.State, tx holdout.WriteTx)) ([]string, map[string]bool) {
		t.Helper()
		return runProbed(t, false, fn)
	}
	appendRec := appendFlushRec
	t.Run("a transaction call after the flush", func(t *testing.T) {
		t.Parallel()
		problems, targets := run(t, func(_ *flushProbe, _ *holdout.State, tx holdout.WriteTx) {
			appendRec(t, tx)
			tx.RunSuite("run-x")
		})
		if !mentions(problems, "RunSuite") {
			t.Errorf("problems = %v, want one naming RunSuite", problems)
		}
		if !targets[rec.Target] {
			t.Errorf("targets = %v, want the flushed target", targets)
		}
	})
	t.Run("a state change after the flush", func(t *testing.T) {
		t.Parallel()
		problems, _ := run(t, func(_ *flushProbe, st *holdout.State, tx holdout.WriteTx) {
			appendRec(t, tx)
			st.Head = holdout.Revision("sha256:" + strings.Repeat("1", 64))
		})
		if !mentions(problems, "state changed after the flush") {
			t.Errorf("problems = %v, want a state change", problems)
		}
	})
	t.Run("an intent lookup after the flush", func(t *testing.T) {
		t.Parallel()
		problems, _ := run(t, func(p *flushProbe, _ *holdout.State, tx holdout.WriteTx) {
			in := probeIntents{inner: &fakeIntents{st: approved(intentV1)}, p: p}
			appendRec(t, tx)
			if _, err := in.Current(t.Context(), suite); err != nil {
				t.Error(err)
			}
		})
		if !mentions(problems, "IntentSource.Current") {
			t.Errorf("problems = %v, want one naming IntentSource.Current", problems)
		}
	})
	t.Run("reads and changes before the flush are fine", func(t *testing.T) {
		t.Parallel()
		problems, targets := run(t, func(p *flushProbe, st *holdout.State, tx holdout.WriteTx) {
			in := probeIntents{inner: &fakeIntents{st: approved(intentV1)}, p: p}
			tx.RunSuite("run-x")
			tx.Files("rev")
			if _, err := in.Current(t.Context(), suite); err != nil {
				t.Error(err)
			}
			st.Head = holdout.Revision("sha256:" + strings.Repeat("1", 64))
			appendRec(t, tx)
		})
		if len(problems) != 0 {
			t.Errorf("problems = %v, want none", problems)
		}
		if !targets[rec.Target] {
			t.Errorf("targets = %v, want the flushed target", targets)
		}
	})
}

var flushRec = audit.Record{
	Actor:           audit.Actor{Kind: audit.ActorFactory, ID: "workload:test"},
	TemplateVersion: "test",
	Subject:         audit.Subject{Kind: audit.SubjectInstall, ID: "install-1"},
	Action:          audit.ActionAdmin,
	Target:          "holdout.test-flush",
	Outcome:         "ok",
}

// runProbed drives one write function over a probed miniBackend, whose transaction offers Rows when rows is set, and
// returns the probe's problems and the targets the function flushed.
func runProbed(t *testing.T, rows bool, fn func(p *flushProbe, st *holdout.State, tx holdout.WriteTx)) ([]string, map[string]bool) {
	t.Helper()
	log, err := audit.New(audit.NewMemory(), func() time.Time { return time.Date(2026, 12, 2, 0, 0, 0, 0, time.UTC) })
	if err != nil {
		t.Fatal(err)
	}
	p := newFlushProbe()
	var inner holdout.Backend = newMiniBackend(log, false)
	if rows {
		inner = miniRowsBackend{inner}
	}
	be := flushLastBackend{Backend: inner, p: p}
	err = be.Update(t.Context(), suite, func(st *holdout.State, tx holdout.WriteTx) error {
		fn(p, st, tx)
		return nil
	})
	if err != nil {
		t.Fatal(err)
	}
	targets := map[string]bool{}
	for _, c := range p.takeCalls() {
		for _, tg := range c {
			targets[tg] = true
		}
	}
	return p.seen(), targets
}

func appendFlushRec(t *testing.T, tx holdout.WriteTx) {
	t.Helper()
	a, ok := tx.(holdout.Auditor)
	if !ok {
		t.Fatal("the probed transaction is not an Auditor")
	}
	if _, err := a.Append(t.Context(), flushRec); err != nil {
		t.Fatal(err)
	}
}

func rowsOf(t *testing.T, tx holdout.WriteTx) store.SharedReader {
	t.Helper()
	r, ok := tx.(holdout.RowsTx)
	if !ok {
		t.Fatal("the probed transaction offers no Rows")
	}
	return r.Rows()
}

func mentions(problems []string, sub string) bool {
	return slices.ContainsFunc(problems, func(p string) bool { return strings.Contains(p, sub) })
}

// TestFlushProbe_ReadersAndPerCallTargets covers reads through a reader taken earlier and the per-call target check.
func TestFlushProbe_ReadersAndPerCallTargets(t *testing.T) { // NFR-4
	t.Parallel()
	rec := flushRec
	appendRec := appendFlushRec
	t.Run("a shared read through a reader taken earlier, after the flush", func(t *testing.T) {
		t.Parallel()
		problems, _ := runProbed(t, true, func(_ *flushProbe, _ *holdout.State, tx holdout.WriteTx) {
			rd := rowsOf(t, tx)
			appendRec(t, tx)
			_, _ = rd.GetForShare(t.Context(), store.KindHalt, "halt")
		})
		if !mentions(problems, "Rows.GetForShare") {
			t.Errorf("problems = %v, want one naming Rows.GetForShare", problems)
		}
	})
	t.Run("a shared read through that reader before the flush is fine", func(t *testing.T) {
		t.Parallel()
		problems, _ := runProbed(t, true, func(_ *flushProbe, _ *holdout.State, tx holdout.WriteTx) {
			rd := rowsOf(t, tx)
			_, _ = rd.GetForShare(t.Context(), store.KindHalt, "halt")
			appendRec(t, tx)
		})
		if len(problems) != 0 {
			t.Errorf("problems = %v, want none", problems)
		}
	})
	t.Run("a write function that flushes nothing fails its own call", func(t *testing.T) {
		t.Parallel()
		log, err := audit.New(audit.NewMemory(), func() time.Time { return time.Date(2026, 12, 2, 0, 0, 0, 0, time.UTC) })
		if err != nil {
			t.Fatal(err)
		}
		p := newFlushProbe()
		be := flushLastBackend{Backend: newMiniBackend(log, false), p: p}
		if err := be.Update(t.Context(), suite, func(_ *holdout.State, tx holdout.WriteTx) error {
			appendRec(t, tx)
			return nil
		}); err != nil {
			t.Fatal(err)
		}
		if missing := missingTargets(p.takeCalls(), []string{rec.Target}); len(missing) != 0 {
			t.Fatalf("the first call missing %v, want none", missing)
		}
		if err := be.Update(t.Context(), suite, func(*holdout.State, holdout.WriteTx) error { return nil }); err != nil {
			t.Fatal(err)
		}
		if missing := missingTargets(p.takeCalls(), []string{rec.Target}); len(missing) != 1 {
			t.Errorf("the second call missing %v, want its target reported even though an earlier call flushed it", missing)
		}
	})
}

// miniRowsBackend gives the write transaction of the backend it wraps a Rows method, which serves no rows.
type miniRowsBackend struct{ holdout.Backend }

func (b miniRowsBackend) Update(ctx context.Context, s holdout.SuiteID, fn func(*holdout.State, holdout.WriteTx) error) error {
	return b.Backend.Update(ctx, s, func(st *holdout.State, tx holdout.WriteTx) error {
		mt, ok := tx.(*miniTx)
		if !ok {
			return fmt.Errorf("unexpected transaction %T", tx)
		}
		return fn(st, miniRowsTx{mt})
	})
}

type miniRowsTx struct{ *miniTx }

func (miniRowsTx) Rows() store.SharedReader { return emptyReader{} }

type emptyReader struct{}

func (emptyReader) GetForShare(context.Context, store.Kind, string) (store.Row, error) {
	return store.Row{}, store.ErrNotFound
}
