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

// storeCapWait bounds how long a test waits for a free store. make test-postgres runs with -timeout 30m, so a stuck
// suite fails sooner than that, and names the test.
const storeCapWait = 5 * time.Minute

// TestHoldoutStoreSuite_PG runs the holdout Store scenarios over the PostgreSQL backend under the runtime role. The
// write transaction is an Auditor and a RowsTx, so success entries of an update land on the decision chain with the
// state and denials, refusals and read-path entries on the denial chain.
func TestHoldoutStoreSuite_PG(t *testing.T) { // INT-6, INT-9, SEC-11, NFR-4
	baseURL(t)
	// The cap bounds PostgreSQL connections: each store keeps its reserved and holdout pools open and holds the helper
	// connections. A slot is freed in t.Cleanup, which a test with parallel subtests runs only after them, so a test
	// that holds a store while waiting on parallel subtests, or opens a second store, could wait forever. What is
	// enforced: holdouttest.Run fails a test that opens a second backend under a holder (at runtime), and holdouttest's
	// source check rejects parallel subtests under a holder and t.Parallel() after an open. The bounded wait below turns
	// any breach those miss into a failure.
	live := make(chan struct{}, 3)
	holdouttest.Run(t, func(t *testing.T, clock func() time.Time) holdouttest.Backend {
		t.Helper()
		select {
		case live <- struct{}{}:
		case <-time.After(storeCapWait):
			t.Fatalf("holdout store cap: waited %s for a free store; a backend holder may be waiting on a parallel subtest (see holdouttest.Run)", storeCapWait)
		}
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
