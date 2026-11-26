// Copyright 2026 The Lightsout Authors
// SPDX-License-Identifier: Apache-2.0

package memrecord_test

import (
	"testing"

	"github.com/elliott-davis/lightsout/internal/runrecord"
	"github.com/elliott-davis/lightsout/internal/runrecord/ledgertest"
	"github.com/elliott-davis/lightsout/internal/runrecord/memrecord"
)

func TestLedger(t *testing.T) { // COST-5
	t.Parallel()
	ledgertest.Run(t, func(*testing.T) runrecord.Ledger { return memrecord.New() })
}
