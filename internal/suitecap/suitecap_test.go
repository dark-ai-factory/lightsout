// Copyright 2026 The Lightsout Authors
// SPDX-License-Identifier: Apache-2.0

package suitecap_test

import (
	"context"
	"encoding/json"
	"errors"
	"math"
	"strconv"
	"strings"
	"testing"
	"time"

	"github.com/elliott-davis/lightsout/internal/forge"
	"github.com/elliott-davis/lightsout/internal/holdout"
	"github.com/elliott-davis/lightsout/internal/store"
	"github.com/elliott-davis/lightsout/internal/store/memstore"
	"github.com/elliott-davis/lightsout/internal/suitecap"
)

var (
	suite = holdout.SuiteID{Repo: "github:1", Issue: 7}
	t0    = time.Date(2026, 12, 1, 9, 0, 0, 0, time.UTC)
)

func newStore(t *testing.T) store.Store {
	t.Helper()
	st, err := memstore.New(func() time.Time { return t0 })
	if err != nil {
		t.Fatal(err)
	}
	return st
}

func putRaw(t *testing.T, st store.Store, id string, repo forge.RepoID, payload string) {
	t.Helper()
	err := st.Tx(t.Context(), func(ctx context.Context, tx store.Txn) error {
		_, perr := tx.Put(ctx, store.Row{
			Kind: store.KindAcceptance, ID: id, Repo: string(repo), SchemaVersion: 1, Payload: json.RawMessage(payload),
		}, 0, "")
		return perr
	})
	if err != nil {
		t.Fatal(err)
	}
}

func get(t *testing.T, st store.Store, s holdout.SuiteID) (state suitecap.State, v store.Version, err error) {
	t.Helper()
	err = st.Tx(t.Context(), func(ctx context.Context, tx store.Txn) error {
		var gerr error
		state, v, gerr = suitecap.Get(ctx, tx, s)
		return gerr
	})
	return state, v, err
}

func TestRowID_FitsTheKeyBounds(t *testing.T) { // PIP-15
	t.Parallel()
	long := holdout.SuiteID{Repo: forge.RepoID(strings.Repeat("r", store.MaxKeyBytes)), Issue: math.MaxInt32}
	for _, s := range []holdout.SuiteID{suite, long} {
		id := suitecap.RowID(s)
		if len(id) > store.MaxKeyBytes || !strings.HasPrefix(id, "cap:") || len(id) != len("cap:")+64 {
			t.Errorf("RowID = %q (%d bytes)", id, len(id))
		}
		if err := store.ValidateRowKey(store.KindAcceptance, id); err != nil {
			t.Errorf("RowID %q: %v", id, err)
		}
	}
	if suitecap.RowID(suite) == suitecap.RowID(holdout.SuiteID{Repo: suite.Repo, Issue: 8}) {
		t.Error("two suites share a row")
	}
}

func TestRevision_BindsNodeSuiteAndLimit(t *testing.T) { // PIP-15, SEC-10
	t.Parallel()
	base := suitecap.Revision("n1", suite, 32)
	for name, other := range map[string]string{
		"node":  suitecap.Revision("n2", suite, 32),
		"issue": suitecap.Revision("n1", holdout.SuiteID{Repo: suite.Repo, Issue: 8}, 32),
		"repo":  suitecap.Revision("n1", holdout.SuiteID{Repo: "github:2", Issue: 7}, 32),
		"limit": suitecap.Revision("n1", suite, 48),
	} {
		if other == base {
			t.Errorf("%s change left the revision unchanged", name)
		}
	}
	if len(base) != 64 {
		t.Errorf("revision length %d", len(base))
	}
	d := suitecap.DifferentRevision("n1", base)
	if d == base || len(d) != 64 {
		t.Errorf("DifferentRevision = %q", d)
	}
}

func TestGet_MissingRowIsTheBaseLimit(t *testing.T) { // PIP-15
	t.Parallel()
	st, v, err := get(t, newStore(t), suite)
	if err != nil || v != 0 || st.Limit != holdout.BaseRevisionLimit || len(st.Raises) != 0 {
		t.Fatalf("Get = %+v, %d, %v", st, v, err)
	}
}

func TestGet_Codec(t *testing.T) { // PIP-15, SEC-1
	t.Parallel()
	const at = `"2026-12-01T09:00:00Z"`
	raise := func(from int) string {
		return `{"decision_id":"d","grant_seq":1,"from":` + itoa(from) + `,"to":` + itoa(from+16) + `,"at":` + at + `}`
	}
	head := `{"v":1,"repo":"github:1","issue":7,`
	for name, tc := range map[string]struct {
		repo    forge.RepoID
		payload string
		want    int
		ok      bool
	}{
		"one raise":          {"github:1", head + `"limit":48,"raises":[` + raise(32) + `]}`, 48, true},
		"two raises":         {"github:1", head + `"limit":64,"raises":[` + raise(32) + `,` + raise(48) + `]}`, 64, true},
		"no raises":          {"github:1", head + `"limit":32,"raises":[]}`, 32, true},
		"unknown field":      {"github:1", head + `"limit":32,"raises":[],"x":1}`, 0, false},
		"version":            {"github:1", `{"v":2,"repo":"github:1","issue":7,"limit":32,"raises":[]}`, 0, false},
		"other issue":        {"github:1", `{"v":1,"repo":"github:1","issue":8,"limit":32,"raises":[]}`, 0, false},
		"other payload repo": {"github:1", `{"v":1,"repo":"github:2","issue":7,"limit":32,"raises":[]}`, 0, false},
		"other row repo":     {"github:2", head + `"limit":32,"raises":[]}`, 0, false},
		"limit not matching": {"github:1", head + `"limit":48,"raises":[]}`, 0, false},
		"over the ceiling":   {"github:1", head + `"limit":80,"raises":[` + raise(32) + `,` + raise(48) + `,` + raise(64) + `]}`, 0, false},
		"raise out of order": {"github:1", head + `"limit":48,"raises":[` + raise(48) + `]}`, 0, false},
		"bad step":           {"github:1", head + `"limit":48,"raises":[{"decision_id":"d","grant_seq":1,"from":32,"to":47,"at":` + at + `}]}`, 0, false},
		"bad time":           {"github:1", head + `"limit":48,"raises":[{"decision_id":"d","grant_seq":1,"from":32,"to":48,"at":"yesterday"}]}`, 0, false},
	} {
		t.Run(name, func(t *testing.T) {
			t.Parallel()
			st := newStore(t)
			putRaw(t, st, suitecap.RowID(suite), tc.repo, tc.payload)
			got, v, err := get(t, st, suite)
			if tc.ok {
				if err != nil || got.Limit != tc.want || v == 0 {
					t.Fatalf("Get = %+v, %d, %v; want limit %d", got, v, err, tc.want)
				}
				return
			}
			if err == nil {
				t.Fatalf("Get accepted %s: %+v", tc.payload, got)
			}
		})
	}
}

func itoa(n int) string { return strconv.Itoa(n) }

func TestRaised_StepsToTheCeilingAndNoFurther(t *testing.T) { // PIP-15
	t.Parallel()
	st := suitecap.Base()
	for i, want := range []int{48, 64} {
		var err error
		if st, err = st.Raised("d", uint64(i+1), t0); err != nil || st.Limit != want || len(st.Raises) != i+1 {
			t.Fatalf("raise %d: %+v, %v", i, st, err)
		}
	}
	if _, err := st.Raised("d", 3, t0); !errors.Is(err, suitecap.ErrRaiseCeiling) {
		t.Fatalf("raise at the ceiling: %v, want ErrRaiseCeiling", err)
	}
	if got := suitecap.Base(); len(got.Raises) != 0 {
		t.Error("Raised changed the base state")
	}
}

func TestLimits_ReadsWhatPutWrote(t *testing.T) { // PIP-15
	t.Parallel()
	st := newStore(t)
	lim, err := suitecap.NewLimits(st)
	if err != nil {
		t.Fatal(err)
	}
	if n, lerr := lim.Limit(t.Context(), suite); lerr != nil || n != holdout.BaseRevisionLimit {
		t.Fatalf("before a raise: %d, %v", n, lerr)
	}
	raise := func(held store.Version) error {
		return st.Tx(t.Context(), func(ctx context.Context, tx store.Txn) error {
			cur, _, gerr := suitecap.Get(ctx, tx, suite)
			if gerr != nil {
				return gerr
			}
			next, rerr := cur.Raised("d", 1, t0)
			if rerr != nil {
				return rerr
			}
			return suitecap.Put(ctx, tx, suite, next, held)
		})
	}
	if err = raise(0); err != nil {
		t.Fatal(err)
	}
	if n, lerr := lim.Limit(t.Context(), suite); lerr != nil || n != 48 {
		t.Fatalf("after a raise: %d, %v", n, lerr)
	}
	if n, lerr := lim.Limit(t.Context(), holdout.SuiteID{Repo: suite.Repo, Issue: 8}); lerr != nil || n != holdout.BaseRevisionLimit {
		t.Fatalf("another suite: %d, %v", n, lerr)
	}
	// A second raise that still holds version 0 (a lost race) cannot commit.
	if err = raise(0); !errors.Is(err, store.ErrConflict) {
		t.Fatalf("stale put: %v, want ErrConflict", err)
	}
	if _, err = suitecap.NewLimits(nil); err == nil {
		t.Error("NewLimits(nil) succeeded")
	}
}

func TestLimits_CorruptRowIsAnError(t *testing.T) { // SEC-1
	t.Parallel()
	st := newStore(t)
	putRaw(t, st, suitecap.RowID(suite), suite.Repo, `{"v":1,"repo":"github:1","issue":7,"limit":999,"raises":[]}`)
	lim, _ := suitecap.NewLimits(st)
	if n, err := lim.Limit(t.Context(), suite); err == nil {
		t.Fatalf("Limit = %d, nil; want an error", n)
	}
}
