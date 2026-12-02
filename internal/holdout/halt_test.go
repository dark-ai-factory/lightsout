// Copyright 2026 The Lightsout Authors
// SPDX-License-Identifier: Apache-2.0

package holdout_test

import (
	"testing"
	"time"

	"github.com/elliott-davis/lightsout/internal/holdout"
	"github.com/elliott-davis/lightsout/internal/holdout/holdouttest"
	"github.com/elliott-davis/lightsout/internal/holdout/memholdout"
)

func TestNew_RequiresHalt(t *testing.T) { // SEC-6
	t.Parallel()
	cfg := holdout.Config{
		AllowNonDurable: true,
		LayerCaps:       holdouttest.LayerCaps(), Limits: holdouttest.FixedLimits(holdout.BaseRevisionLimit), Backend: memholdout.New(), Verifier: fakeVerifier{m: workloads}, Intents: &fakeIntents{}, Issues: &holdouttest.Issues{}, Audit: &recordingAudit{},
		Clock: time.Now, MaxRunDuration: time.Minute,
	}
	if _, err := holdout.New(cfg); err == nil {
		t.Fatal("New without a halt state succeeded")
	}
	cfg.Halt = running{}
	if _, err := holdout.New(cfg); err != nil {
		t.Fatalf("New with a halt state: %v", err)
	}
}
