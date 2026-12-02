// Copyright 2026 The Lightsout Authors
// SPDX-License-Identifier: Apache-2.0

package holdout_test

import (
	"testing"
	"time"

	"github.com/elliott-davis/lightsout/internal/audit"
	"github.com/elliott-davis/lightsout/internal/holdout/holdouttest"
	"github.com/elliott-davis/lightsout/internal/holdout/memholdout"
)

// TestStoreSuite runs the Store scenarios over memholdout, whose write transaction is plain: its success entries go
// to the configured auditor. pgstore runs the same scenarios as TestHoldoutStoreSuite_PG.
func TestStoreSuite(t *testing.T) { // INT-6, INT-9, SEC-11, NFR-4
	holdouttest.Run(t, func(t *testing.T, clock func() time.Time) holdouttest.Backend {
		t.Helper()
		log, err := audit.New(audit.NewMemory(), clock)
		if err != nil {
			t.Fatal(err)
		}
		return holdouttest.Backend{
			Backend: memholdout.New(),
			Audit:   log,
			// memholdout's write transaction is plain: success entries go to the configured auditor.
			TxAuditor: false,
			Entries: func(t *testing.T) []audit.Entry {
				t.Helper()
				var all []audit.Entry
				for from := uint64(1); ; {
					page, rerr := log.Read(t.Context(), from, audit.MaxReadLimit)
					if rerr != nil {
						t.Fatal(rerr)
					}
					all = append(all, page...)
					if len(page) < audit.MaxReadLimit {
						return all
					}
					from = page[len(page)-1].Seq + 1
				}
			},
		}
	})
}
