// Copyright 2026 The Lightsout Authors
// SPDX-License-Identifier: Apache-2.0

package store_test

import (
	"context"
	"encoding/json"
	"errors"
	"strings"
	"testing"
	"time"
	"unicode"

	"golang.org/x/text/cases"
	"golang.org/x/text/unicode/norm"

	"github.com/elliott-davis/lightsout/internal/store"
	"github.com/elliott-davis/lightsout/internal/store/memstore"
)

func TestRowValidate(t *testing.T) { // SEC-1
	t.Parallel()
	ok := store.Row{Kind: store.KindTrain, ID: "t1", Repo: "r", SchemaVersion: 1, Payload: []byte(`{}`)}
	if err := ok.Validate(); err != nil {
		t.Fatal(err)
	}
	for name, mut := range map[string]func(*store.Row){
		"uppercase approved revision": func(r *store.Row) { r.ApprovedRevision = "ABCDEF" },
		"short current revision":      func(r *store.Row) { r.CurrentRevision = "abc" },
		"unknown kind":                func(r *store.Row) { r.Kind = "x" },
		"oversized id":                func(r *store.Row) { r.ID = strings.Repeat("a", store.MaxKeyBytes+1) },
		"oversized payload": func(r *store.Row) {
			r.Payload = json.RawMessage(`{"a":"` + strings.Repeat("a", store.MaxPayloadBytes) + `"}`)
		},
	} {
		r := ok
		mut(&r)
		if err := r.Validate(); !errors.Is(err, store.ErrInvalid) {
			t.Errorf("%s: err = %v, want ErrInvalid", name, err)
		}
	}
}

func TestRepoRowValidate(t *testing.T) { // CON-2
	t.Parallel()
	ok := store.Row{Kind: store.KindRepo, ID: "R_kgDOabc", Repo: "R_kgDOabc", SchemaVersion: 1, Payload: []byte(`{}`)}
	if err := ok.Validate(); err != nil {
		t.Fatal(err)
	}
	if err := store.ValidateRowKey(store.KindRepo, ok.ID); err != nil {
		t.Errorf("ValidateRowKey: %v", err)
	}
	bad := ok
	bad.Repo = "R_kgDOother"
	if err := bad.Validate(); !errors.Is(err, store.ErrInvalid) {
		t.Errorf("Repo != ID: err = %v, want ErrInvalid", err)
	}
}

func TestWorkItemValidate(t *testing.T) { // SEC-1
	t.Parallel()
	if err := (store.WorkItem{Key: "k", Kind: "x", Payload: []byte(`null`)}).Validate(); !errors.Is(err, store.ErrInvalid) {
		t.Errorf("null payload: %v", err)
	}
	if err := (store.WorkItem{Key: "k", Kind: "x"}).Validate(); err != nil {
		t.Errorf("empty payload: %v", err)
	}
}

// TestUnicodeTablesAgree // SEC-5: internal/contract folds and normalizes names with x/text's cases and norm
// packages and the standard library's unicode. Their tables must come from one Unicode version, or the same name
// could fold differently in two places. A dependency bump (pgx pulled x/text forward) that moves them apart fails
// here, loudly.
func TestUnicodeTablesAgree(t *testing.T) {
	t.Parallel()
	versions := map[string]string{"x/text/unicode/norm": norm.Version, "x/text/cases": cases.UnicodeVersion, "unicode": unicode.Version}
	for pkg, v := range versions {
		if v != norm.Version {
			t.Errorf("Unicode versions differ: %v", versions)
			t.Fatalf("%s has %s, norm has %s", pkg, v, norm.Version)
		}
	}
}

func TestSwitchRowValidate(t *testing.T) { // FLG-1
	t.Parallel()
	ok := store.Row{Kind: store.KindSwitch, ID: "R_kgDOabc/dark-mode", Repo: "R_kgDOabc", SchemaVersion: 1, Payload: []byte(`{}`)}
	if err := ok.Validate(); err != nil {
		t.Fatal(err)
	}
	bad := ok
	bad.Kind = "switches"
	if err := bad.Validate(); !errors.Is(err, store.ErrInvalid) {
		t.Errorf("unknown kind: err = %v, want ErrInvalid", err)
	}
}

func TestQuotaRowValidate(t *testing.T) { // COST-2
	t.Parallel()
	ok := store.Row{Kind: store.KindQuota, ID: "github:team:42", Repo: "github:team:42", SchemaVersion: 1, Payload: []byte(`{}`)}
	if err := ok.Validate(); err != nil {
		t.Fatal(err)
	}
	if err := store.ValidateRowKey(store.KindQuota, ok.ID); err != nil {
		t.Fatal(err)
	}
	bad := ok
	bad.Kind = "quotas"
	if err := bad.Validate(); !errors.Is(err, store.ErrInvalid) {
		t.Errorf("unknown kind: err = %v, want ErrInvalid", err)
	}
}

func TestCIRateRowValidate(t *testing.T) { // COST-3
	t.Parallel()
	ok := store.Row{Kind: store.KindCIRate, ID: "ci:00ff", Repo: "R_kgDOabc", SchemaVersion: 1, Payload: []byte(`{}`)}
	if err := ok.Validate(); err != nil {
		t.Fatal(err)
	}
	if err := store.ValidateRowKey(store.KindCIRate, ok.ID); err != nil {
		t.Fatal(err)
	}
	bad := ok
	bad.Kind = "ci_rate"
	if err := bad.Validate(); !errors.Is(err, store.ErrInvalid) {
		t.Errorf("unknown kind: err = %v, want ErrInvalid", err)
	}
}

func TestValidatePayload_MatchesPut(t *testing.T) { // NFR-4
	t.Parallel()
	st, err := memstore.New(time.Now)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = st.Close() })
	if err := store.ValidatePayload(json.RawMessage(`{"a":1}`)); err != nil {
		t.Fatalf("a valid payload: %v", err)
	}
	tests := map[string]json.RawMessage{
		"oversize":      json.RawMessage(`{"a":"` + strings.Repeat("a", store.MaxPayloadBytes) + `"}`),
		"NUL":           json.RawMessage(`{"a":"x\u0000y"}`),
		"invalid UTF-8": json.RawMessage("{\"a\":\"\xff\"}"),
		"not an object": json.RawMessage(`["a"]`),
		"empty":         nil,
		"a bare string": json.RawMessage(`"a"`),
	}
	for name, p := range tests {
		t.Run(name, func(t *testing.T) {
			t.Parallel()
			if err := store.ValidatePayload(p); !errors.Is(err, store.ErrInvalid) {
				t.Errorf("ValidatePayload err = %v, want ErrInvalid", err)
			}
			row := store.Row{Kind: store.KindTrain, ID: "t-" + strings.ReplaceAll(name, " ", "-"), Repo: "r", SchemaVersion: 1, Payload: p}
			err := st.Tx(t.Context(), func(ctx context.Context, tx store.Txn) error {
				_, err := tx.Put(ctx, row, 0, "")
				return err
			})
			if !errors.Is(err, store.ErrInvalid) {
				t.Errorf("Put err = %v, want ErrInvalid", err)
			}
		})
	}
}
