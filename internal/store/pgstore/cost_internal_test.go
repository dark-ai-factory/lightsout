// Copyright 2026 The Lightsout Authors
// SPDX-License-Identifier: Apache-2.0

package pgstore

import (
	"errors"
	"testing"

	"github.com/elliott-davis/lightsout/internal/runrecord"
)

func TestNumericToInt64(t *testing.T) { // COST-5
	t.Parallel()
	for in, want := range map[string]int64{"0": 0, "123": 123, "9223372036854775807": 9223372036854775807} {
		if got, err := numericToInt64(in); err != nil || got != want {
			t.Errorf("numericToInt64(%q) = %d, %v; want %d", in, got, err, want)
		}
	}
	for _, in := range []string{"9223372036854775808", "99999999999999999999999"} {
		if _, err := numericToInt64(in); !errors.Is(err, runrecord.ErrOverflow) {
			t.Errorf("numericToInt64(%q): err = %v, want ErrOverflow", in, err)
		}
	}
	for _, in := range []string{"", "-1", "1.5", "x"} {
		if _, err := numericToInt64(in); !errors.Is(err, runrecord.ErrInvalid) {
			t.Errorf("numericToInt64(%q): err = %v, want ErrInvalid", in, err)
		}
	}
}
