// Copyright 2026 The Lightsout Authors
// SPDX-License-Identifier: Apache-2.0

package kagent

import (
	"context"
	"fmt"

	"github.com/elliott-davis/lightsout/internal/runtime"
	"github.com/elliott-davis/lightsout/internal/yamlsafe"
)

// Wire event kinds.
const (
	kindFunctionCall     = "function_call"
	kindFunctionResponse = "function_response"
	kindModelUsage       = "model_usage"
	kindRepoWrite        = "repo_write"
)

// eventStream maps a [WireStream] to the runtime's events.
type eventStream struct {
	ws WireStream
}

// Next returns the next mapped event. io.EOF passes through, and so does any transport error. A wire event of another
// kind is an error wrapping [runtime.ErrMalformedEvent], so the Session stops rather than skip what it cannot audit.
func (s *eventStream) Next(ctx context.Context) (runtime.Event, error) {
	w, err := s.ws.Next(ctx)
	if err != nil {
		return runtime.Event{}, err
	}
	return mapEvent(w)
}

// Close closes the wire stream.
func (s *eventStream) Close() error { return s.ws.Close() }

// mapEvent maps one wire event. model_usage and repo_write are placeholders: kagent has no wire form for them yet.
// WI-28a maps the A2A events that exist, and the gateway reports model calls (WI-30).
func mapEvent(w WireEvent) (runtime.Event, error) {
	switch w.Kind {
	case kindFunctionCall:
		return runtime.Event{Kind: runtime.ToolCall, Target: w.Name, Outcome: runtime.OutcomeStarted, CallID: w.ID}, nil
	case kindFunctionResponse:
		return runtime.Event{Kind: runtime.ToolCall, Target: w.Name, Outcome: wireOutcome(w), CallID: w.ID}, nil
	case kindModelUsage:
		return runtime.Event{Kind: runtime.ModelCall, Target: w.Model, Outcome: wireOutcome(w)}, nil
	case kindRepoWrite:
		return runtime.Event{Kind: runtime.RepoWrite, Target: w.Ref, Outcome: wireOutcome(w)}, nil
	}
	return runtime.Event{}, fmt.Errorf("%w: wire event kind %s", runtime.ErrMalformedEvent, yamlsafe.Quote(w.Kind))
}

// wireOutcome is the outcome of a result event: error when the wire event says it failed, ok otherwise.
func wireOutcome(w WireEvent) string {
	if w.Error {
		return runtime.OutcomeError
	}
	return runtime.OutcomeOK
}
