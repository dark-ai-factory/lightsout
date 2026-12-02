// Copyright 2026 The Lightsout Authors
// SPDX-License-Identifier: Apache-2.0

package holdout_test

import (
	"testing"

	"github.com/elliott-davis/lightsout/internal/holdout"
)

func TestReleaseCause_Valid(t *testing.T) { // PIP-15
	t.Parallel()
	for c, want := range map[holdout.ReleaseCause]bool{
		holdout.ReleaseFenced: true, holdout.ReleaseUnavailable: true, holdout.ReleasePins: true, "": false, "other": false,
	} {
		if c.Valid() != want {
			t.Errorf("%q.Valid() = %v, want %v", c, c.Valid(), want)
		}
	}
}
