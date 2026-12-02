// Copyright 2026 The Lightsout Authors
// SPDX-License-Identifier: Apache-2.0

package holdouttest

import (
	"errors"
	"testing"

	"github.com/elliott-davis/lightsout/internal/forge"
	"github.com/elliott-davis/lightsout/internal/holdout"
)

var errProbe = errors.New("probe: nothing is stored")

// txAudits reports whether b's write transaction is a [holdout.Auditor], that is, whether it commits audit entries
// with the state. It opens an Update on a suite no scenario uses and aborts it, so nothing is stored. Call it on the
// harness backend, not on a counting wrapper, so it does not count as a backend read.
func txAudits(t *testing.T, b holdout.Backend) bool {
	t.Helper()
	var audits bool
	err := b.Update(t.Context(), holdout.SuiteID{Repo: forge.RepoID("github:1"), Issue: 999}, func(_ *holdout.State, tx holdout.WriteTx) error {
		_, audits = tx.(holdout.Auditor)
		return errProbe
	})
	if !errors.Is(err, errProbe) {
		t.Fatalf("probe update: %v, want the probe error", err)
	}
	return audits
}
