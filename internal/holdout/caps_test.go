// Copyright 2026 The Lightsout Authors
// SPDX-License-Identifier: Apache-2.0

package holdout_test

import (
	"errors"
	"strings"
	"testing"
	"time"

	"github.com/elliott-davis/lightsout/internal/holdout"
	"github.com/elliott-davis/lightsout/internal/holdout/holdouttest"
	"github.com/elliott-davis/lightsout/internal/holdout/memholdout"
)

func TestLayerCaps_Validate(t *testing.T) { // PIP-15
	t.Parallel()
	for name, tc := range map[string]struct {
		caps holdout.LayerCaps
		ok   bool
	}{
		"nil":             {nil, false},
		"empty":           {holdout.LayerCaps{}, false},
		"zero":            {holdout.LayerCaps{"go": 0}, false},
		"negative":        {holdout.LayerCaps{"go": -1}, false},
		"over the max":    {holdout.LayerCaps{"go": holdout.MaxScenarios + 1}, false},
		"bad name":        {holdout.LayerCaps{"go integration": 1}, false},
		"empty name":      {holdout.LayerCaps{"": 1}, false},
		"long name":       {holdout.LayerCaps{strings.Repeat("a", 33): 1}, false},
		"one bad of many": {holdout.LayerCaps{"go": 1, "cypress": 0}, false},
		"at the max":      {holdout.LayerCaps{"go": holdout.MaxScenarios}, true},
		"valid":           {holdout.LayerCaps{"go": 3, "go-integration": 1, "cypress": 256}, true},
	} {
		t.Run(name, func(t *testing.T) {
			t.Parallel()
			err := tc.caps.Validate()
			if tc.ok && err != nil {
				t.Errorf("Validate = %v, want nil", err)
			}
			if !tc.ok && !errors.Is(err, holdout.ErrInvalid) {
				t.Errorf("Validate = %v, want ErrInvalid", err)
			}
		})
	}
}

func capsConfig(caps holdout.LayerCaps) holdout.Config {
	return holdout.Config{
		AllowNonDurable: true,
		LayerCaps:       caps, Limits: holdouttest.FixedLimits(holdout.BaseRevisionLimit), Halt: running{}, Backend: memholdout.New(), Verifier: fakeVerifier{m: workloads},
		Intents: &fakeIntents{}, Issues: &holdouttest.Issues{}, Audit: &recordingAudit{}, Clock: time.Now, MaxRunDuration: time.Minute,
	}
}

func TestNew_RequiresValidLayerCaps(t *testing.T) { // PIP-15
	t.Parallel()
	for name, caps := range map[string]holdout.LayerCaps{
		"missing":  nil,
		"zero cap": {"go": 0},
		"bad name": {"a b": 1},
	} {
		if _, err := holdout.New(capsConfig(caps)); !errors.Is(err, holdout.ErrInvalid) {
			t.Errorf("%s: New = %v, want an error wrapping ErrInvalid", name, err)
		}
	}
	if _, err := holdout.New(capsConfig(holdout.LayerCaps{"go": 1})); err != nil {
		t.Errorf("valid caps: %v", err)
	}
}

func TestNew_ClonesLayerCaps(t *testing.T) { // PIP-15
	t.Parallel()
	caps := holdout.LayerCaps{"go-integration": 1, "cypress": 1}
	st, err := holdout.New(capsConfig(caps))
	if err != nil {
		t.Fatal(err)
	}
	caps["go-integration"] = holdout.MaxScenarios // the caller raises its own map afterwards
	caps["go"] = 1
	b := bundle()
	b.Scenarios = append(b.Scenarios, holdout.Binding{ScenarioID: "SC-3", Layer: "go-integration", Entry: "case-c"})
	if _, err = st.Propose(t.Context(), "qe", b); !errors.Is(err, holdout.ErrInvalid) {
		t.Fatalf("propose over the original cap: %v, want ErrInvalid", err)
	}
	b = bundle()
	b.Scenarios[0].Layer = "go"
	if _, err = st.Propose(t.Context(), "qe", b); !errors.Is(err, holdout.ErrInvalid) {
		t.Fatalf("propose to a layer added to the caller's map: %v, want ErrInvalid", err)
	}
	if _, err = st.Propose(t.Context(), "qe", bundle()); err != nil {
		t.Fatalf("propose within the original caps: %v", err)
	}
}
