// Copyright 2026 The Lightsout Authors
// SPDX-License-Identifier: Apache-2.0

package pgstore_test

import (
	"testing"
	"time"

	"github.com/elliott-davis/lightsout/internal/audit"
	"github.com/elliott-davis/lightsout/internal/holdout/holdouttest"
	"github.com/elliott-davis/lightsout/internal/store/pgstore"
)

// TestHoldoutStoreSuite_PG runs the holdout Store scenarios over the PostgreSQL backend under the runtime role. The
// write transaction is an Auditor and a RowsTx, so success entries of an update land on the decision chain with the
// state and denials, refusals and read-path entries on the denial chain.
func TestHoldoutStoreSuite_PG(t *testing.T) { // INT-6, INT-9, SEC-11, NFR-4
	baseURL(t)
	live := make(chan struct{}, 3) // at most this many stores are open at once
	holdouttest.Run(t, func(t *testing.T, clock func() time.Time) holdouttest.Backend {
		t.Helper()
		live <- struct{}{}
		t.Cleanup(func() { <-live })
		owner := newSchema(t)
		st := openAsRole(t, owner, newRole(t, -1), clock, func(c *pgstore.Config) {
			c.MaxConns, c.ReservedConns, c.HoldoutConns = 6, 1, 3
		})
		log, err := audit.New(st.Denials(), clock)
		if err != nil {
			t.Fatal(err)
		}
		return holdouttest.Backend{
			Backend: st.Holdouts(),
			Audit:   log,
			// The write transaction is an Auditor: success entries commit with the state.
			TxAuditor: true,
			Entries: func(t *testing.T) []audit.Entry {
				t.Helper()
				return append(chain(t, st.Denials(), clock), chain(t, st.Decisions(), clock)...)
			},
		}
	})
}
