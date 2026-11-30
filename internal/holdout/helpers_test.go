// Copyright 2026 The Lightsout Authors
// SPDX-License-Identifier: Apache-2.0

package holdout_test

import (
	"context"
	"crypto/sha256"
	"encoding/hex"

	"github.com/elliott-davis/lightsout/internal/holdout"
	"github.com/elliott-davis/lightsout/internal/store"
)

// running is a halt state that is never halted.
type running struct{}

func (running) HaltedShared(context.Context, store.SharedReader) (bool, error) { return false, nil }
func (running) HaltedNow(context.Context) (bool, error)                        { return false, nil }

// failOut is a failing outcome for the given public scenario IDs, each with the mismatch symptom (PIP-15).
func failOut(ids []string) holdout.Outcome {
	o := holdout.Outcome{FailedScenarios: ids, Symptoms: map[string]holdout.Symptom{}}
	for _, id := range ids {
		o.Symptoms[id] = holdout.SymptomMismatch
	}
	return o
}

func sha256Hex(b []byte) string {
	s := sha256.Sum256(b)
	return hex.EncodeToString(s[:])
}
