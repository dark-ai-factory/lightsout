// Copyright 2026 The Lightsout Authors
// SPDX-License-Identifier: Apache-2.0

package install_test

import (
	"strconv"
	"testing"

	"github.com/elliott-davis/lightsout/internal/install"
)

// TestParse_InverseRetriesBound rejects more retries than the recovery row remembers and accepts the most it does.
func TestParse_InverseRetriesBound(t *testing.T) { // REC-3
	t.Parallel()
	withRetries := func(n int) string {
		return replaceOnce(t, validYAML(t), "timers:\n  reviewRounds: 3\n", "timers:\n  reviewRounds: 3\n  inverseRetries: "+strconv.Itoa(n)+"\n")
	}
	for _, n := range []int{install.MaxInverseRetries + 1, 1000} {
		ps := problemsOf(t, withRetries(n))
		if !has(ps, install.CodeSchema, "/timers/inverseRetries") && !has(ps, install.CodeInvalid, "/timers/inverseRetries") {
			t.Errorf("inverseRetries %d accepted: problems = %v", n, ps)
		}
	}
	cfg := mustParse(t, withRetries(install.MaxInverseRetries))
	if got := cfg.Timers().InverseRetries; got != 7 {
		t.Errorf("InverseRetries = %d, want 7", got)
	}
}
