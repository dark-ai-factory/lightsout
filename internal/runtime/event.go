// Copyright 2026 The Lightsout Authors
// SPDX-License-Identifier: Apache-2.0

package runtime

import (
	"crypto/sha256"
	"encoding/hex"
	"fmt"

	"github.com/elliott-davis/lightsout/internal/audit"
	"github.com/elliott-davis/lightsout/internal/yamlsafe"
)

// maxTarget bounds the stored target of an event. A longer or unprintable target is escaped and cut, and the digest of
// the original goes in the entry.
const maxTarget = 256

// auditAction maps an event kind to its audit action. ok is false outside the closed set.
func auditAction(k ActionKind) (audit.Action, bool) {
	switch k {
	case ToolCall:
		return audit.ActionToolCall, true
	case ModelCall:
		return audit.ActionModelCall, true
	case RepoWrite:
		return audit.ActionRepoWrite, true
	}
	return "", false
}

func validOutcome(o string) bool {
	switch o {
	case OutcomeStarted, OutcomeOK, OutcomeError, OutcomeDenied:
		return true
	}
	return false
}

// validateEvent checks ev against the closed sets. The error wraps [ErrMalformedEvent] and quotes only bounded text.
func validateEvent(ev Event) (audit.Action, error) {
	action, ok := auditAction(ev.Kind)
	switch {
	case !ok:
		return "", fmt.Errorf("%w: kind %s", ErrMalformedEvent, yamlsafe.Quote(string(ev.Kind)))
	case !validOutcome(ev.Outcome):
		return "", fmt.Errorf("%w: outcome %s", ErrMalformedEvent, yamlsafe.Quote(ev.Outcome))
	case ev.CallID != "" && !callIDPattern.MatchString(ev.CallID):
		return "", fmt.Errorf("%w: call id %s", ErrMalformedEvent, yamlsafe.Quote(ev.CallID))
	case ev.Target == "":
		return "", fmt.Errorf("%w: empty target", ErrMalformedEvent)
	}
	return action, nil
}

// storedTarget returns the target as stored and, if that differs from the raw target, the hex SHA-256 of the raw
// bytes, so the original can be matched without being kept (SEC-1).
func storedTarget(raw string) (stored, digest string) {
	stored = yamlsafe.Escape(raw, maxTarget)
	if stored == raw {
		return stored, ""
	}
	sum := sha256.Sum256([]byte(raw))
	return stored, hex.EncodeToString(sum[:])
}
