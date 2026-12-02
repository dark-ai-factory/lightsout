// Copyright 2026 The Lightsout Authors
// SPDX-License-Identifier: Apache-2.0

package holdouttest

import (
	"context"
	"errors"
	"testing"

	"github.com/google/go-cmp/cmp"

	"github.com/elliott-davis/lightsout/internal/audit"
	"github.com/elliott-davis/lightsout/internal/holdout"
	"github.com/elliott-davis/lightsout/internal/store"
)

// fakeTx is the plainest WriteTx. The variants add the capabilities a backend's transaction may have.
type fakeTx struct{}

func (fakeTx) RunSuite(string) (holdout.SuiteID, bool) { return holdout.SuiteID{Issue: 1}, true }
func (fakeTx) AssignmentBound(string) bool             { return true }
func (fakeTx) Files(holdout.Revision) ([]holdout.File, bool) {
	return []holdout.File{{Path: "inner"}}, true
}
func (fakeTx) PutFiles(holdout.Revision, []holdout.File) error { return nil }

type fakeAuditTx struct{ fakeTx }

func (fakeAuditTx) Append(context.Context, audit.Record) (audit.Entry, error) {
	return audit.Entry{Seq: 7}, nil
}

type fakeRowsTx struct{ fakeTx }

func (fakeRowsTx) Rows() store.SharedReader { return nil }

type fakeBothTx struct {
	fakeAuditTx
}

func (fakeBothTx) Rows() store.SharedReader { return nil }

type fakeBackend struct{}

func (fakeBackend) View(context.Context, holdout.SuiteID, func(*holdout.State, holdout.ReadTx) error) error {
	return nil
}

func (fakeBackend) Update(context.Context, holdout.SuiteID, func(*holdout.State, holdout.WriteTx) error) error {
	return nil
}

func (fakeBackend) SuiteOfRun(context.Context, string) (holdout.SuiteID, bool, error) {
	return holdout.SuiteID{}, false, nil
}

type fakeDurable struct{ fakeBackend }

func (fakeDurable) Durable() {}

func TestWrapPreservesCapabilities(t *testing.T) { // INT-6, NFR-4
	t.Parallel()
	for name, c := range map[string]struct {
		inner   holdout.WriteTx
		auditor bool
		rows    bool
	}{
		"plain":            {inner: fakeTx{}},
		"auditor":          {inner: fakeAuditTx{}, auditor: true},
		"rows":             {inner: fakeRowsTx{}, rows: true},
		"auditor and rows": {inner: fakeBothTx{}, auditor: true, rows: true},
	} {
		t.Run(name, func(t *testing.T) {
			t.Parallel()
			w := wrapTx(c.inner, txHooks{})
			if _, ok := w.(holdout.Auditor); ok != c.auditor {
				t.Errorf("no hooks: wrapped tx is Auditor = %v, want %v", ok, c.auditor)
			}
			if _, ok := w.(holdout.RowsTx); ok != c.rows {
				t.Errorf("no hooks: wrapped tx is RowsTx = %v, want %v", ok, c.rows)
			}
			wantPassThrough(t, w)

			h := wrapTx(c.inner, testHooks)
			if _, ok := h.(holdout.Auditor); ok != c.auditor {
				t.Errorf("hooks: wrapped tx is Auditor = %v, want %v", ok, c.auditor)
			}
			if _, ok := h.(holdout.RowsTx); ok != c.rows {
				t.Errorf("hooks: wrapped tx is RowsTx = %v, want %v", ok, c.rows)
			}
			wantHooked(t, h)
		})
	}

	t.Run("a backend", func(t *testing.T) {
		t.Parallel()
		for name, c := range map[string]struct {
			inner   holdout.Backend
			durable bool
		}{
			"non-durable": {inner: fakeBackend{}},
			"durable":     {inner: fakeDurable{}, durable: true},
		} {
			// The wrapper is a plain struct over the inner backend, as every wrapper in the suite is.
			w := wrapBackend(c.inner, plainBackend{Backend: c.inner})
			if _, ok := w.(holdout.DurableBackend); ok != c.durable {
				t.Errorf("%s: wrapped backend is durable = %v, want %v", name, ok, c.durable)
			}
		}
	})

	t.Run("a view transaction", func(t *testing.T) {
		t.Parallel()
		if got := wrapReadTx(fakeTx{}, nil); got != holdout.ReadTx(fakeTx{}) {
			t.Error("a nil hook should pass the transaction through")
		}
		rt := wrapReadTx(fakeTx{}, testHooks.files)
		if _, ok := rt.Files("rev"); ok {
			t.Error("the Files hook did not run")
		}
	})
}

var errHookRan = errors.New("hook ran")

// testHooks answer every call differently from fakeTx.
var testHooks = txHooks{
	files: func(holdout.Revision, []holdout.File, bool) ([]holdout.File, bool) { return nil, false },
	append: func(context.Context, audit.Record, func(context.Context, audit.Record) (audit.Entry, error)) (audit.Entry, error) {
		return audit.Entry{}, errHookRan
	},
	runSuite: func(string) (holdout.SuiteID, bool) { return holdout.SuiteID{}, false },
	bound:    func(string) bool { return false },
}

// wantPassThrough checks w answers like the inner fakeTx: a nil hook passes through.
func wantPassThrough(t *testing.T, w holdout.WriteTx) {
	t.Helper()
	_, files := w.Files("rev")
	_, runOK := w.RunSuite("run")
	if !files || !runOK || !w.AssignmentBound("asg") {
		t.Error("no hooks: the wrapper changed what the inner transaction answers")
	}
	if a, ok := w.(holdout.Auditor); ok {
		if en, err := a.Append(t.Context(), audit.Record{}); err != nil || en.Seq != 7 {
			t.Errorf("no hooks: Append = %+v, %v, want the inner entry", en, err)
		}
	}
}

// wantHooked checks every hook ran.
func wantHooked(t *testing.T, w holdout.WriteTx) {
	t.Helper()
	_, files := w.Files("rev")
	_, runOK := w.RunSuite("run")
	if files || runOK || w.AssignmentBound("asg") {
		t.Error("hooks: Files, RunSuite or AssignmentBound ignored its hook")
	}
	if a, ok := w.(holdout.Auditor); ok {
		if _, err := a.Append(t.Context(), audit.Record{}); !errors.Is(err, errHookRan) {
			t.Errorf("hooks: Append = %v, want the hook's error", err)
		}
	}
}

func TestWrapObserveSeesEveryMethod(t *testing.T) { // NFR-4
	t.Parallel()
	for name, c := range map[string]struct {
		inner holdout.WriteTx
		want  []string
	}{
		"plain":            {fakeTx{}, []string{"RunSuite", "AssignmentBound", "PutFiles", "Files"}},
		"auditor":          {fakeAuditTx{}, []string{"RunSuite", "AssignmentBound", "PutFiles", "Files", "Append"}},
		"rows":             {fakeRowsTx{}, []string{"RunSuite", "AssignmentBound", "PutFiles", "Files", "Rows"}},
		"auditor and rows": {fakeBothTx{}, []string{"RunSuite", "AssignmentBound", "PutFiles", "Files", "Append", "Rows"}},
	} {
		t.Run(name, func(t *testing.T) {
			t.Parallel()
			var got []string
			w := wrapTx(c.inner, txHooks{observe: func(m string) { got = append(got, m) }})
			w.RunSuite("r")
			w.AssignmentBound("a")
			_ = w.PutFiles("rev", nil)
			w.Files("rev")
			if a, ok := w.(holdout.Auditor); ok {
				if _, err := a.Append(t.Context(), audit.Record{}); err != nil {
					t.Fatal(err)
				}
			}
			if r, ok := w.(holdout.RowsTx); ok {
				r.Rows()
			}
			if diff := cmp.Diff(c.want, got); diff != "" {
				t.Errorf("observed methods (-want +got):\n%s", diff)
			}
		})
	}
}

func TestWrapNilRowsStaysNil(t *testing.T) { // NFR-4
	t.Parallel()
	for name, inner := range map[string]holdout.WriteTx{"rows": fakeRowsTx{}, "auditor and rows": fakeBothTx{}} {
		w, ok := wrapTx(inner, txHooks{observe: func(string) {}}).(holdout.RowsTx)
		if !ok {
			t.Fatalf("%s: wrapped tx is not a RowsTx", name)
		}
		if r := w.Rows(); r != nil {
			t.Errorf("%s: Rows() = %v, want nil for a nil inner reader", name, r)
		}
	}
}
