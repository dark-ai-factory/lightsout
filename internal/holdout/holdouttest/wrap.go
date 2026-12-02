// Copyright 2026 The Lightsout Authors
// SPDX-License-Identifier: Apache-2.0

package holdouttest

import (
	"context"
	"slices"

	"github.com/elliott-davis/lightsout/internal/audit"
	"github.com/elliott-davis/lightsout/internal/holdout"
	"github.com/elliott-davis/lightsout/internal/store"
)

// filesHook rewrites what a transaction's Files returned. It may modify files, which are the caller's own copy only
// if the hook made them so.
type filesHook func(rev holdout.Revision, files []holdout.File, ok bool) ([]holdout.File, bool)

// appendHook sits in front of the transaction's own Append; next is the inner transaction's.
type appendHook func(ctx context.Context, r audit.Record, next func(context.Context, audit.Record) (audit.Entry, error)) (audit.Entry, error)

// txHooks are the faults and counters a wrapper puts on a transaction. A nil hook passes through.
type txHooks struct {
	files  filesHook
	append appendHook
	// runSuite and bound replace the global run-ID and assignment lookups, for a backend that lies about them.
	runSuite func(runID string) (holdout.SuiteID, bool)
	bound    func(assignment string) bool
	// observe, when set, is called with the method name at the start of every transaction method, including "Append"
	// and "Rows". It is also called with "Rows.GetForShare" for each read through a reader that Rows returned, even
	// after Rows itself has returned. It sees a call before any other hook.
	observe func(method string)
}

func (h txHooks) saw(method string) {
	if h.observe != nil {
		h.observe(method)
	}
}

// wrapTx returns inner behind h. The result implements [holdout.Auditor] exactly when inner does and
// [holdout.RowsTx] exactly when inner does, so a wrapper never changes how the Store routes audit entries or
// reads the halt state. The append hook applies only to a transaction that is an Auditor.
func wrapTx(inner holdout.WriteTx, h txHooks) holdout.WriteTx {
	base := wrapTxBase{inner: inner, h: h}
	aud, auditor := inner.(holdout.Auditor)
	rows, hasRows := inner.(holdout.RowsTx)
	switch {
	case auditor && hasRows:
		return wrapTxBoth{wrapTxBase: base, next: aud, rowsTx: rows}
	case auditor:
		return wrapTxAudit{wrapTxBase: base, next: aud}
	case hasRows:
		return wrapTxRows{wrapTxBase: base, rowsTx: rows}
	default:
		return base
	}
}

type wrapTxBase struct {
	inner holdout.WriteTx
	h     txHooks
}

func (t wrapTxBase) RunSuite(runID string) (holdout.SuiteID, bool) {
	t.h.saw("RunSuite")
	if t.h.runSuite != nil {
		return t.h.runSuite(runID)
	}
	return t.inner.RunSuite(runID)
}

func (t wrapTxBase) AssignmentBound(a string) bool {
	t.h.saw("AssignmentBound")
	if t.h.bound != nil {
		return t.h.bound(a)
	}
	return t.inner.AssignmentBound(a)
}

func (t wrapTxBase) PutFiles(rev holdout.Revision, f []holdout.File) error {
	t.h.saw("PutFiles")
	return t.inner.PutFiles(rev, f)
}

func (t wrapTxBase) Files(rev holdout.Revision) ([]holdout.File, bool) {
	t.h.saw("Files")
	files, ok := t.inner.Files(rev)
	if t.h.files == nil {
		return files, ok
	}
	return t.h.files(rev, cloneFiles(files), ok)
}

func (t wrapTxBase) appendVia(ctx context.Context, r audit.Record, next holdout.Auditor) (audit.Entry, error) {
	t.h.saw("Append")
	if t.h.append == nil {
		return next.Append(ctx, r)
	}
	return t.h.append(ctx, r, next.Append)
}

type wrapTxAudit struct {
	wrapTxBase
	next holdout.Auditor
}

func (t wrapTxAudit) Append(ctx context.Context, r audit.Record) (audit.Entry, error) {
	return t.appendVia(ctx, r, t.next)
}

type wrapTxRows struct {
	wrapTxBase
	rowsTx holdout.RowsTx
}

func (t wrapTxRows) Rows() store.SharedReader {
	t.h.saw("Rows")
	inner := t.rowsTx.Rows()
	if inner == nil {
		return nil
	}
	return observedReader{inner: inner, h: t.h}
}

type wrapTxBoth struct {
	wrapTxBase
	next   holdout.Auditor
	rowsTx holdout.RowsTx
}

func (t wrapTxBoth) Append(ctx context.Context, r audit.Record) (audit.Entry, error) {
	return t.appendVia(ctx, r, t.next)
}

func (t wrapTxBoth) Rows() store.SharedReader {
	t.h.saw("Rows")
	inner := t.rowsTx.Rows()
	if inner == nil {
		return nil
	}
	return observedReader{inner: inner, h: t.h}
}

// observedReader reports its reads to the observe hook, so a read through a reader taken earlier is seen too.
type observedReader struct {
	inner store.SharedReader
	h     txHooks
}

func (r observedReader) GetForShare(ctx context.Context, kind store.Kind, id string) (store.Row, error) {
	r.h.saw("Rows.GetForShare")
	return r.inner.GetForShare(ctx, kind, id)
}

// wrapBackend returns w, which wraps inner, with inner's durability: a [holdout.DurableBackend] when inner is one,
// so a wrapper never hides the marker that makes the Store read the halt state through the write transaction.
func wrapBackend(inner, w holdout.Backend) holdout.Backend {
	if _, ok := inner.(holdout.DurableBackend); ok {
		return durableBackend{w}
	}
	return w
}

type durableBackend struct{ holdout.Backend }

func (durableBackend) Durable() {}

// wrapReadTx returns tx with Files passed through hook. A View transaction offers no Auditor or Rows.
func wrapReadTx(tx holdout.ReadTx, hook filesHook) holdout.ReadTx {
	if hook == nil {
		return tx
	}
	return readFaultTx{ReadTx: tx, hook: hook}
}

type readFaultTx struct {
	holdout.ReadTx
	hook filesHook
}

func (t readFaultTx) Files(rev holdout.Revision) ([]holdout.File, bool) {
	files, ok := t.ReadTx.Files(rev)
	return t.hook(rev, cloneFiles(files), ok)
}

func cloneFiles(files []holdout.File) []holdout.File {
	if files == nil {
		return nil
	}
	out := make([]holdout.File, len(files))
	for i, f := range files {
		f.Bytes = slices.Clone(f.Bytes)
		out[i] = f
	}
	return out
}

// plainBackend hides everything a transaction offers beyond [holdout.WriteTx]: no Auditor and no RowsTx. It is
// not durable either. A scenario uses it to pin the Store's routing for a backend with a plain transaction.
type plainBackend struct{ holdout.Backend }

type plainTx struct{ holdout.WriteTx }

func (b plainBackend) Update(ctx context.Context, s holdout.SuiteID, fn func(*holdout.State, holdout.WriteTx) error) error {
	return b.Backend.Update(ctx, s, func(st *holdout.State, tx holdout.WriteTx) error {
		return fn(st, plainTx{tx})
	})
}
