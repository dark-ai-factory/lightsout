// Copyright 2026 The Lightsout Authors
// SPDX-License-Identifier: Apache-2.0

package halt_test

import (
	"context"
	"encoding/json"
	"errors"
	"strings"
	"testing"

	"github.com/elliott-davis/lightsout/internal/halt"
	"github.com/elliott-davis/lightsout/internal/holdout"
	"github.com/elliott-davis/lightsout/internal/store"
)

// putHaltRow writes a halt row directly, as a corrupt or foreign writer would.
func putHaltRow(t *testing.T, st store.Store, rev, payload string) {
	t.Helper()
	row := store.Row{Kind: store.KindHalt, ID: installID, Repo: installID, CurrentRevision: rev, SchemaVersion: 1, Payload: json.RawMessage(payload)}
	if err := st.Tx(t.Context(), func(ctx context.Context, tx store.Txn) error {
		_, err := tx.Put(ctx, row, 0, "")
		return err
	}); err != nil {
		t.Fatal(err)
	}
}

func TestGate_CheckAndHalted(t *testing.T) { // SEC-6
	t.Parallel()
	epoch := strings.Repeat("ab", 32)
	revOf := func(g uint64) string {
		r, err := halt.Revision(installID, epoch, g)
		if err != nil {
			t.Fatal(err)
		}
		return r
	}
	body := func(extra, generation, halted string) string {
		return `{"v":1,"epoch":"` + epoch + `","generation":` + generation + `,"halted":` + halted + `,"by":"","decision":"","at":"2026-11-25T12:00:00Z","installRevision":"",` +
			`"notice":{"revision":"","comment":""}` + extra + `}`
	}
	tests := []struct {
		name    string
		payload string
		rev     string
		want    error // nil: running
	}{
		{"running", body("", "0", "false"), revOf(0), nil},
		{"halted", body("", "1", "true"), revOf(1), halt.ErrHalted},
		{"running after a resume", body("", "2", "false"), revOf(2), nil},
		{"corrupt payload", `{"v":1}`, revOf(0), halt.ErrState},
		{"unknown member", body(`,"extra":1`, "0", "false"), revOf(0), halt.ErrState},
		{"bad version", strings.Replace(body("", "0", "false"), `"v":1`, `"v":2`, 1), revOf(0), halt.ErrState},
		{"halted at an even generation", body("", "0", "true"), revOf(0), halt.ErrState},
		{"running at an odd generation", body("", "1", "false"), revOf(1), halt.ErrState},
		{"wrong revision", body("", "1", "true"), revOf(3), halt.ErrState},
		{"revision of another epoch", body("", "0", "false"), strings.Repeat("cd", 32), halt.ErrState},
		{"short epoch", strings.Replace(body("", "0", "false"), epoch, "abab", 1), revOf(0), halt.ErrState},
	}
	check := func(t *testing.T, g *halt.Gate, st store.Store, want error) {
		t.Helper()
		err := g.Check(t.Context())
		switch {
		case want == nil && err != nil:
			t.Fatalf("Check = %v, want nil", err)
		case want != nil && !errors.Is(err, want):
			t.Fatalf("Check = %v, want %v", err, want)
		}
		halted, herr := g.HaltedNow(t.Context())
		if want == nil && (herr != nil || halted) || errors.Is(want, halt.ErrHalted) && (herr != nil || !halted) {
			t.Errorf("HaltedNow = %v, %v", halted, herr)
		}
		if errors.Is(want, halt.ErrState) && !errors.Is(herr, halt.ErrState) {
			t.Errorf("HaltedNow error = %v, want ErrState", herr)
		}
		var inTx bool
		terr := st.Tx(t.Context(), func(ctx context.Context, tx store.Txn) error {
			var err error
			inTx, err = g.Halted(ctx, tx)
			return err
		})
		if errors.Is(want, halt.ErrState) != errors.Is(terr, halt.ErrState) || (want == nil && inTx) || (errors.Is(want, halt.ErrHalted) && !inTx) {
			t.Errorf("Halted(tx) = %v, %v", inTx, terr)
		}
	}
	t.Run("missing", func(t *testing.T) {
		t.Parallel()
		st := memStore(t, newClockFunc())
		g := halt.NewGate(st, installID)
		if err := g.Check(t.Context()); !errors.Is(err, halt.ErrNoState) {
			t.Fatalf("Check = %v, want ErrNoState", err)
		}
		if halted, err := g.HaltedNow(t.Context()); halted || !errors.Is(err, halt.ErrNoState) {
			t.Errorf("HaltedNow = %v, %v", halted, err)
		}
	})
	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			st := memStore(t, newClockFunc())
			putHaltRow(t, st, tc.rev, tc.payload)
			check(t, halt.NewGate(st, installID), st, tc.want)
		})
	}
	t.Run("a row of another install is not this one's", func(t *testing.T) {
		t.Parallel()
		st := memStore(t, newClockFunc())
		putHaltRow(t, st, revOf(0), body("", "0", "false"))
		if err := halt.NewGate(st, "other-install").Check(t.Context()); !errors.Is(err, halt.ErrNoState) {
			t.Errorf("Check of another install = %v, want ErrNoState", err)
		}
	})
}

var _ holdout.HaltState = (*halt.Gate)(nil)

// HaltedShared through a plain transaction answers exactly what Halted does, including the errors.
func TestGate_HaltedSharedMatchesHalted(t *testing.T) { // SEC-6
	t.Parallel()
	epoch := strings.Repeat("ab", 32)
	body := func(generation, halted string) string {
		return `{"v":1,"epoch":"` + epoch + `","generation":` + generation + `,"halted":` + halted + `,"by":"","decision":"","at":"2026-11-25T12:00:00Z","installRevision":"",` +
			`"notice":{"revision":"","comment":""}}`
	}
	for _, tc := range []struct {
		name       string
		seed       bool
		gen        uint64
		generation string
		halted     string
		want       bool
		wantErr    error
	}{
		{"running", true, 0, "0", "false", false, nil},
		{"halted", true, 1, "1", "true", true, nil},
		{"missing row", false, 0, "", "", false, halt.ErrNoState},
	} {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			st := memStore(t, newClockFunc())
			if tc.seed {
				rev, err := halt.Revision(installID, epoch, tc.gen)
				if err != nil {
					t.Fatal(err)
				}
				putHaltRow(t, st, rev, body(tc.generation, tc.halted))
			}
			g := halt.NewGate(st, installID)
			var viaHalted, viaShared bool
			var errHalted, errShared error
			if err := st.Tx(t.Context(), func(ctx context.Context, tx store.Txn) error {
				viaHalted, errHalted = g.Halted(ctx, tx)
				viaShared, errShared = g.HaltedShared(ctx, tx)
				return nil
			}); err != nil {
				t.Fatal(err)
			}
			if viaHalted != tc.want || viaShared != tc.want {
				t.Errorf("Halted = %v, HaltedShared = %v, want %v", viaHalted, viaShared, tc.want)
			}
			if tc.wantErr != nil && (!errors.Is(errHalted, tc.wantErr) || !errors.Is(errShared, tc.wantErr)) {
				t.Errorf("errors = %v, %v, want %v", errHalted, errShared, tc.wantErr)
			}
			if tc.wantErr == nil && (errHalted != nil || errShared != nil) {
				t.Errorf("errors = %v, %v", errHalted, errShared)
			}
		})
	}
}
