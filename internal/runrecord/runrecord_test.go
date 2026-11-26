// Copyright 2026 The Lightsout Authors
// SPDX-License-Identifier: Apache-2.0

package runrecord_test

import (
	"errors"
	"math"
	"testing"

	"github.com/elliott-davis/lightsout/internal/runrecord"
)

func TestUsageAdd_Overflow(t *testing.T) { // COST-5
	t.Parallel()
	for name, u := range map[string]runrecord.Usage{
		"tokens": {Tokens: math.MaxInt64}, "gpu": {GPUSeconds: math.MaxInt64}, "ci": {CISeconds: math.MaxInt64},
	} {
		if _, err := u.Add(runrecord.Usage{Tokens: 1, GPUSeconds: 1, CISeconds: 1}); !errors.Is(err, runrecord.ErrOverflow) {
			t.Errorf("%s: err = %v, want ErrOverflow", name, err)
		}
	}
	got, err := runrecord.Usage{Tokens: 3, GPUSeconds: 4, CISeconds: 5}.Add(runrecord.Usage{Tokens: 10, GPUSeconds: 20, CISeconds: 30})
	if err != nil || got != (runrecord.Usage{Tokens: 13, GPUSeconds: 24, CISeconds: 35}) {
		t.Errorf("Add = %+v, %v", got, err)
	}
}

func TestTotalsAddRecord_Overflow(t *testing.T) { // COST-5
	t.Parallel()
	tot := runrecord.Totals{All: runrecord.Usage{Tokens: math.MaxInt64}}
	r := runrecord.Record{Usage: runrecord.Usage{Tokens: 1}, Outcome: runrecord.OutcomeFailed}
	if err := tot.AddRecord(r); !errors.Is(err, runrecord.ErrOverflow) {
		t.Errorf("err = %v, want ErrOverflow", err)
	}
	if tot.Records != 0 || tot.Failed.Tokens != 0 {
		t.Errorf("a refused add changed the totals: %+v", tot)
	}
}
