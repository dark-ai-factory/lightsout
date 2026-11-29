// Copyright 2026 The Lightsout Authors
// SPDX-License-Identifier: Apache-2.0

// Package kagent is the adapter from [runtime.Runtime] to kagent (RUN-8). It is the only package that knows kagent,
// and it knows it only through the narrow [API] seam in this file, which mirrors the kagent.api.v1 gRPC API pinned at
// github.com/kagent-dev/kagent/go@v0.0.0-20261120214327-dedcef228d06 (api/gen/kagent/api/v1). The adapter does not
// import the kagent module: the module is large and needs replace directives, and a hand-written mirror of the few
// messages used is checked against the pinned generated code indirectly: TestAPIMirror_MatchesPinnedKagentWire
// checks the hand-maintained `mirrored` table in wire_test.go against the pinned golden, and a field added to this
// file must be added to that table.
//
// The production transport that implements [API] over gRPC is a later work item (WI-28a). Until then the adapter is
// exercised through a fake [API] in its tests.
package kagent

import (
	"context"
	"errors"

	"github.com/elliott-davis/lightsout/internal/harness"
)

// ErrNotFound is the error a transport wraps when kagent answers gRPC NotFound, so the adapter can tell a missing
// object from a failure.
var ErrNotFound = errors.New("kagent: not found")

// ResourceReference mirrors the proto message kagent.api.v1.ResourceReference (common.proto).
type ResourceReference struct {
	Namespace string // namespace = 1
	Name      string // name = 2
}

// StructuredObject mirrors kagent.api.v1.StructuredObject (common.proto): a Kubernetes object carried as JSON.
type StructuredObject struct {
	APIVersion string // api_version = 1
	Kind       string // kind = 2
	// Value is the object as JSON. It is the google.protobuf.Struct of the wire message, re-encoded.
	Value []byte // value = 3
}

// AgentProvenance mirrors kagent.api.v1.AgentProvenance (sessions.proto): the Agent identity captured from a
// Session's pinned revision.
type AgentProvenance struct {
	Ref ResourceReference // ref = 1
	UID string            // uid = 2
}

// Session mirrors kagent.api.v1.Session (sessions.proto), reduced to the fields the adapter uses. It is what
// SessionService.CreateSession returns in CreateSessionResponse.session.
type Session struct {
	ID               string          // id = 1
	Agent            AgentProvenance // agent = 15
	PreparedRevision string          // prepared_revision = 5
	State            string          // state = 7 (RuntimeState, by name)
}

// CreateSessionRequest mirrors kagent.api.v1.CreateSessionRequest (sessions.proto), the request of
// SessionService.CreateSession.
type CreateSessionRequest struct {
	Agent     ResourceReference // agent = 5
	RequestID string            // request_id = 3, makes a retry idempotent
	Name      string            // name = 4
}

// DeleteSessionRequest mirrors kagent.api.v1.DeleteSessionRequest (sessions.proto), the request of
// SessionService.DeleteSession.
type DeleteSessionRequest struct {
	SessionID string // session_id = 1
	// Force terminates ongoing turns instead of rejecting the deletion while they are active (force = 2).
	Force bool
}

// AgentIdentity mirrors kagent.api.v1.AgentIdentity (agent_identity.proto).
type AgentIdentity struct {
	Namespace string // namespace = 1
	Name      string // name = 2
	UID       string // uid = 3
}

// ResolvedIdentity mirrors kagent.api.v1.ResolveAgentIdentityResponse (agent_identity.proto), what
// AgentIdentityService.ResolveAgentIdentity returns.
type ResolvedIdentity struct {
	Agent           AgentIdentity // agent = 1
	SessionID       string        // session_id = 2, the Session bound to the authenticated actor
	RuntimeRevision string        // runtime_revision = 3, the immutable revision pinned to that Session
}

// Agent mirrors kagent.api.v1.Agent (agents.proto), what AgentService.GetAgent returns in GetAgentResponse.agent.
type Agent struct {
	Ref      ResourceReference // ref = 1
	Resource StructuredObject  // resource = 2, the complete Agent CR
}

// Harness mirrors kagent.api.v1.Harness (harnesses.proto), an element of HarnessService.ListHarnesses.
type Harness struct {
	Ref      ResourceReference // ref = 1
	Resource StructuredObject  // resource = 2, the whole Harness CR
	// Runtime is the adapter the spec selects: "kagent", "codex", "claude" or "byo" (runtime = 3).
	Runtime string
	// WorkloadImage is spec.workload.image, the digest-pinned runtime image (workload_image = 4). It is empty when the
	// spec leaves it to the controller's release default, which the adapter refuses: the image must be pinned.
	WorkloadImage string
}

// WorkerPool mirrors kagent.api.v1.SubstrateWorkerPool (system.proto), an element of
// SystemService.ListWorkerPools.
type WorkerPool struct {
	Ref      ResourceReference // ref = 5
	Resource StructuredObject  // resource = 6, the whole upstream ate.dev/v1 WorkerPool CR
}

// StageHarnessRequest asks the transport to stage the harness bundle of the session that a later
// [API.CreateSession] with the same RequestID creates.
type StageHarnessRequest struct {
	Agent     ResourceReference
	RequestID string
	Bundle    harness.Bundle
}

// WireEvent is one session event as the transport reports it. A transport maps A2A task activity to these kinds:
//
//	function_call      a tool call goes out (ID, Name)
//	function_response  the result of a tool call (ID, Name, Error)
//	model_usage        a model call (Model)
//	repo_write         a write to the repository (Ref)
//
// Any other Kind is refused by the adapter.
type WireEvent struct {
	Kind  string
	ID    string // the call ID of a function call and its response
	Name  string // the tool name
	Error bool   // a function_response, model_usage or repo_write that failed
	Model string
	Ref   string
}

// WireStream is a sequence of [WireEvent]. Next returns io.EOF at the end of the session.
type WireStream interface {
	Next(ctx context.Context) (WireEvent, error)
	Close() error
}

// API is the part of kagent.api.v1 the adapter uses. A transport implements it over gRPC, and carries the
// authentication the RPCs need (WI-28a).
type API interface {
	// CreateSession is SessionService.CreateSession.
	CreateSession(ctx context.Context, req CreateSessionRequest) (Session, error)
	// DeleteSession is SessionService.DeleteSession.
	DeleteSession(ctx context.Context, req DeleteSessionRequest) error
	// ResolveAgentIdentity is AgentIdentityService.ResolveAgentIdentity. The RPC has an empty request: kagent answers
	// for the Session bound to the authenticated actor, so the transport authenticates as sessionID's actor.
	ResolveAgentIdentity(ctx context.Context, sessionID string) (ResolvedIdentity, error)
	// GetAgent is AgentService.GetAgent.
	GetAgent(ctx context.Context, ref ResourceReference) (Agent, error)
	// ListHarnesses is HarnessService.ListHarnesses.
	ListHarnesses(ctx context.Context, namespace string) ([]Harness, error)
	// ListWorkerPools is SystemService.ListWorkerPools.
	ListWorkerPools(ctx context.Context, namespace string) ([]WorkerPool, error)
	// StreamEvents is NOT a kagent.api.v1 RPC. kagent reports session activity over A2A, which has no v1 gRPC
	// counterpart, so this is the seam over A2A task activity for the transport to fill. Like the runtime contract,
	// it yields every event since the session was created, then live events.
	StreamEvents(ctx context.Context, sessionID string) (WireStream, error)
	// StageHarness is NOT a kagent.api.v1 RPC either, and it is provisional until WI-28a settles how a session gets
	// its harness: a factory BYO harness image that runs [harness.Run] on the bundle, or a workload image override
	// (the stock kagent Claude harness never passes --bare, so it cannot be used as it ships). Like StreamEvents it is
	// a seam for the transport to fill. The adapter calls it after it inspected the Agent and before CreateSession.
	// The contract:
	//
	//   - the session that a later CreateSession with this RequestID creates runs exactly req.Bundle, and the bundle is
	//     in force before the harness's first process starts; if the transport cannot guarantee that it returns an
	//     error wrapping [runtime.ErrHarnessUndeliverable];
	//   - it is idempotent for the same RequestID and bundle digest;
	//   - a different bundle under a RequestID that is already staged is refused (it wraps
	//     [runtime.ErrHarnessUndeliverable]), so a retry can never change what a session runs.
	StageHarness(ctx context.Context, req StageHarnessRequest) error
}
