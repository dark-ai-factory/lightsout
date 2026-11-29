// Copyright 2026 The Lightsout Authors
// SPDX-License-Identifier: Apache-2.0

package runtime

import (
	"context"
	"errors"

	"github.com/elliott-davis/lightsout/internal/audit"
	"github.com/elliott-davis/lightsout/internal/harness"
	"github.com/elliott-davis/lightsout/internal/install"
)

// Errors. Callers branch on them with errors.Is.
var (
	// ErrInvalidRequest means a start or bind request is malformed. Nothing was started or audited.
	ErrInvalidRequest = errors.New("runtime: invalid request")
	// ErrNotSandboxed means the session is not isolated by gVisor or a microVM (RUN-2).
	ErrNotSandboxed = errors.New("runtime: session is not sandboxed")
	// ErrImageMismatch means the session runs another image than the admitted profile pins (RUN-6).
	ErrImageMismatch = errors.New("runtime: session image differs from the admitted profile")
	// ErrInvalidIdentity means the runtime did not report a usable workload identity (RUN-5).
	ErrInvalidIdentity = errors.New("runtime: invalid workload identity")
	// ErrHarnessUnsupported means the admitted profile names a harness the factory cannot confine (SEC-9). Nothing was
	// started.
	ErrHarnessUnsupported = errors.New("runtime: unsupported harness")
	// ErrHarnessUndeliverable means the runtime cannot guarantee that the session runs exactly the harness bundle of
	// the Spec, in force before the harness's first process starts (SEC-9). No session was created.
	ErrHarnessUndeliverable = errors.New("runtime: harness bundle cannot be delivered")
	// ErrMalformedEvent means the runtime reported an event outside the closed set (SEC-1, AGT-6).
	ErrMalformedEvent = errors.New("runtime: malformed event")
	// ErrSubjectBound means the session already works on another change.
	ErrSubjectBound = errors.New("runtime: session is bound to another change")
	// ErrPumpStarted means Pump already ran for the session. A Pump is single-use.
	ErrPumpStarted = errors.New("runtime: session events are already pumped")
)

// SessionID names one session to its runtime.
type SessionID string

// Isolation is how the runtime isolates a session.
type Isolation string

// Sandbox classes. Nothing else counts as a sandbox (RUN-2): a plain container, runc and a shared-kernel runtime
// are refused.
const (
	IsolationGVisor  Isolation = "gvisor"
	IsolationMicroVM Isolation = "microvm"
)

// Sandboxed reports whether the isolation is one of the two sandbox classes. The comparison is exact, so "GVISOR"
// is not a sandbox.
func (i Isolation) Sandboxed() bool { return i == IsolationGVisor || i == IsolationMicroVM }

// Spec is what the Launcher asks a [Runtime] to start. The profile is the admitted profile of the role, so an adapter
// can verify what it is about to run against it.
type Spec struct {
	RequestID string
	Role      string
	Profile   install.RoleProfile
	// Harness is the bundle the session must run: the exact files, arguments and environment of the coding harness,
	// rendered from Profile by [harness.Build] (SEC-9). A runtime that cannot deliver it exactly, before the harness's
	// first process starts, refuses with [ErrHarnessUndeliverable].
	Harness *harness.Bundle
}

// Started is what a [Runtime] reports about a session it started. The Launcher validates every field before it
// trusts the session.
type Started struct {
	ID SessionID
	// Principal is the workload identity of the session (RUN-5), at most 128 bytes.
	Principal string
	// Image is the image the session runs, compared byte for byte with the profile's runtime image.
	Image string
	// RuntimeRevision is the runtime's immutable revision of the session, if it has one.
	RuntimeRevision string
	Isolation       Isolation
}

// ActionKind is the closed set of actions a session reports. Each maps to one audit action (AGT-6).
type ActionKind string

// Action kinds.
const (
	ToolCall  ActionKind = "tool-call"
	ModelCall ActionKind = "model-call"
	RepoWrite ActionKind = "repo-write"
)

// Event outcomes. The set is closed: a "started" event is the call going out, the others are its result.
const (
	OutcomeStarted = "started"
	OutcomeOK      = "ok"
	OutcomeError   = "error"
	OutcomeDenied  = "denied"
)

// Event is one action a session took, as its runtime reports it.
//
// An Event deliberately has no identity, subject or template version. Those come from the launch and the Session, so
// text from inside the sandbox cannot make an entry claim to be another actor, change or template (RUN-5, SEC-1).
// Target and CallID are untrusted: the Session escapes and bounds them.
type Event struct {
	Kind   ActionKind
	Target string // the tool, model or ref
	// Outcome is one of the Outcome constants.
	Outcome string
	// CallID pairs the "started" event of a call with its result. It may be empty.
	CallID string
}

// Runtime starts, stops and observes sessions. The kagent adapter implements it, and so does the fake.
type Runtime interface {
	// Start starts a session for spec. It must refuse, before anything runs, what it can see is wrong with the spec.
	Start(ctx context.Context, spec Spec) (Started, error)
	// Stop ends the session and releases what it holds. Stopping a session that is gone is not an error.
	Stop(ctx context.Context, id SessionID) error
	// Events returns the session's events: every event since the session was created, in order, and then live
	// events as they happen. A caller that opens the stream late therefore misses nothing (AGT-6).
	Events(ctx context.Context, id SessionID) (EventStream, error)
}

// EventStream is a sequence of events.
type EventStream interface {
	// Next blocks for the next event. It returns [io.EOF] at the end of the session and honours ctx.
	Next(ctx context.Context) (Event, error)
	// Close releases the stream.
	Close() error
}

// Placement is where a runtime says it places a role's sessions: the namespace and worker pool, and the sandbox
// classes the pool offers, in the order the runtime lists them (the first is the default). It is the runtime's own
// report, untrusted (SEC-1): the adapter that reads it does not judge it, preflight compares it with the deployment
// manifest (RUN-2, RUN-9).
type Placement struct {
	Namespace, Pool string
	Classes         []PlacementClass
}

// PlacementClass is one sandbox class of a worker pool as the runtime reports it: the class name and the RuntimeClass
// that implements it.
type PlacementClass struct {
	Name, RuntimeClassName string
}

// InstallSource gives the Launcher the current install config. The Launcher asks on every start, so a started session
// is never admitted against a stale config.
type InstallSource interface {
	Current(ctx context.Context) (*install.Config, error)
}

// Auditor appends to the audit log. *audit.Log implements it.
type Auditor interface {
	Append(ctx context.Context, r audit.Record) (audit.Entry, error)
}
