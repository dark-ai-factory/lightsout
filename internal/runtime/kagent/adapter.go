// Copyright 2026 The Lightsout Authors
// SPDX-License-Identifier: Apache-2.0

package kagent

import (
	"context"
	"encoding/json/v2"
	"errors"
	"fmt"
	"regexp"
	"time"

	"github.com/elliott-davis/lightsout/internal/runtime"
	"github.com/elliott-davis/lightsout/internal/yamlsafe"
)

// Errors of the adapter. Refusals about the image, the sandbox and the identity wrap the runtime package's sentinels
// instead.
var (
	// ErrUnknownRole means the adapter has no kagent Agent configured for the role.
	ErrUnknownRole = errors.New("kagent: no agent configured for role")
	// ErrConfigChanged means the Agent, its Harness or its WorkerPool changed while the session was being created.
	ErrConfigChanged = errors.New("kagent: configuration changed while the session was created")
)

const (
	principalPrefix = "kagent:"
	uidLength       = 36
	// maxPrincipal is the longest workload identity the factory accepts (the intake identity cap).
	maxPrincipal = 128
	// deleteTimeout bounds the DeleteSession that cleans up a refused session after the caller's context ended.
	deleteTimeout = 5 * time.Second
)

var (
	dns1123Label = regexp.MustCompile(`^[a-z0-9]([-a-z0-9]{0,61}[a-z0-9])?$`)
	uidPattern   = regexp.MustCompile(`^[0-9a-f-]{36}$`)
)

// Config configures an [Adapter].
type Config struct {
	// Namespace is the Kubernetes namespace of the Agents, Harnesses and WorkerPools.
	Namespace string
	// Agents maps an install role name to the name of the kagent Agent that runs it. Every role has its own Agent:
	// two roles never share one, so the holdout reviewer and the coder cannot share a workload identity.
	Agents map[string]string
}

// Adapter implements [runtime.Runtime] over kagent. It is safe for concurrent use.
type Adapter struct {
	api API
	cfg Config
}

var _ runtime.Runtime = (*Adapter)(nil)

// New returns an adapter over api. It rejects a configuration whose names are not DNS-1123 labels, whose Agents are
// not distinct across roles, or whose workload identity would not fit the 128-byte identity cap.
func New(api API, cfg Config) (*Adapter, error) {
	if api == nil {
		return nil, errors.New("new kagent adapter: nil api")
	}
	if !dns1123Label.MatchString(cfg.Namespace) {
		return nil, fmt.Errorf("new kagent adapter: namespace %s is not a DNS-1123 label", yamlsafe.Quote(cfg.Namespace))
	}
	if len(cfg.Agents) == 0 {
		return nil, errors.New("new kagent adapter: no roles configured")
	}
	seen := map[string]string{}
	agents := make(map[string]string, len(cfg.Agents))
	for role, agent := range cfg.Agents {
		if role == "" {
			return nil, errors.New("new kagent adapter: empty role name")
		}
		if !dns1123Label.MatchString(agent) {
			return nil, fmt.Errorf("new kagent adapter: agent %s of role %s is not a DNS-1123 label", yamlsafe.Quote(agent), yamlsafe.Quote(role))
		}
		if n := len(principalPrefix) + len(cfg.Namespace) + 1 + len(agent) + 1 + uidLength; n > maxPrincipal {
			return nil, fmt.Errorf("new kagent adapter: the workload identity of agent %s would be %d bytes, the limit is %d", yamlsafe.Quote(agent), n, maxPrincipal)
		}
		if other, dup := seen[agent]; dup {
			return nil, fmt.Errorf("new kagent adapter: roles %s and %s share agent %s", yamlsafe.Quote(other), yamlsafe.Quote(role), yamlsafe.Quote(agent))
		}
		seen[agent] = role
		agents[role] = agent
	}
	cfg.Agents = agents
	return &Adapter{api: api, cfg: cfg}, nil
}

// inspection is what the adapter read about an Agent before and after it created a session.
type inspection struct {
	agentUID    string
	harness     string
	workerPool  string
	image       string
	isolation   runtime.Isolation
	classListed string // every class the pool lists, for the equality check

	// The resourceVersion of each object read, so that a change and a revert between the two inspections (A to B and
	// back to A) still differs (RUN-2, RUN-6, SEC-11).
	agentRV, harnessRV, poolRV string
}

// Start creates a session for the role's Agent and checks, before and after, that it will run the admitted image in a
// gVisor or microVM sandbox under the Agent's workload identity (RUN-2, RUN-5, RUN-6). Everything that can be checked
// without a session is checked before CreateSession. A session that fails a check afterwards is deleted.
//
// Between the first inspection and CreateSession it stages the harness bundle of the spec through [API.StageHarness]
// (SEC-9): the session must run exactly that bundle, in force before the harness's first process starts. A spec
// without a bundle is refused with [runtime.ErrHarnessUndeliverable], and a transport that fails to stage it creates
// nothing either, so there is no session to delete. The transport's error is returned as it is: the transport wraps
// [runtime.ErrHarnessUndeliverable] when it really cannot guarantee delivery, and a timeout stays a timeout.
//
// Only the image and the sandbox class are verified against the profile. The model, tools and egress of the profile
// are not (WI-28a).
func (a *Adapter) Start(ctx context.Context, spec runtime.Spec) (runtime.Started, error) {
	if spec.Harness == nil {
		return runtime.Started{}, fmt.Errorf("start kagent session: %w: the spec has no harness bundle", runtime.ErrHarnessUndeliverable)
	}
	agent, ok := a.cfg.Agents[spec.Role]
	if !ok {
		return runtime.Started{}, fmt.Errorf("start kagent session: %w: %s", ErrUnknownRole, yamlsafe.Quote(spec.Role))
	}
	ref := ResourceReference{Namespace: a.cfg.Namespace, Name: agent}
	image := spec.Profile.Profile.Runtime.Image

	before, err := a.inspect(ctx, ref, image)
	if err != nil {
		return runtime.Started{}, fmt.Errorf("start kagent session: inspect agent: %w", err)
	}
	if err = a.api.StageHarness(ctx, StageHarnessRequest{Agent: ref, RequestID: spec.RequestID, Bundle: *spec.Harness}); err != nil {
		return runtime.Started{}, fmt.Errorf("start kagent session: stage harness: %w", err)
	}
	sess, err := a.api.CreateSession(ctx, CreateSessionRequest{Agent: ref, RequestID: spec.RequestID, Name: spec.RequestID})
	if err != nil {
		return runtime.Started{}, fmt.Errorf("start kagent session: create session: %w", err)
	}
	if sess.ID == "" {
		return runtime.Started{}, fmt.Errorf("start kagent session: %w: kagent returned a session without an ID", runtime.ErrInvalidIdentity)
	}
	fail := func(err error) (runtime.Started, error) {
		dctx, cancel := context.WithTimeout(context.WithoutCancel(ctx), deleteTimeout)
		defer cancel()
		derr := a.api.DeleteSession(dctx, DeleteSessionRequest{SessionID: sess.ID, Force: true})
		if derr != nil {
			derr = fmt.Errorf("delete refused session: %w", derr)
		}
		return runtime.Started{}, errors.Join(fmt.Errorf("start kagent session: %w", err), derr)
	}

	id, err := a.api.ResolveAgentIdentity(ctx, sess.ID)
	if err != nil {
		return fail(fmt.Errorf("resolve agent identity: %w", err))
	}
	if err = checkIdentity(sess, id, ref, before.agentUID); err != nil {
		return fail(err)
	}

	after, err := a.inspect(ctx, ref, image)
	if err != nil {
		return fail(fmt.Errorf("re-inspect agent: %w", err))
	}
	if after != before {
		return fail(ErrConfigChanged)
	}
	return runtime.Started{
		ID:              runtime.SessionID(sess.ID),
		Principal:       principalPrefix + ref.Namespace + "/" + ref.Name + "/" + id.Agent.UID,
		Image:           after.image,
		RuntimeRevision: id.RuntimeRevision,
		Isolation:       after.isolation,
	}, nil
}

// checkIdentity requires that the identity kagent resolved for the session is the configured Agent's, under the UID
// the Agent had before the session existed (RUN-5). A mismatch means the session is not what the factory asked for.
func checkIdentity(sess Session, id ResolvedIdentity, ref ResourceReference, agentUID string) error {
	bad := func(format string, args ...any) error {
		return fmt.Errorf("%w: %s", runtime.ErrInvalidIdentity, fmt.Sprintf(format, args...))
	}
	switch {
	case id.SessionID != sess.ID:
		return bad("identity is for session %s, not %s", yamlsafe.Quote(id.SessionID), yamlsafe.Quote(sess.ID))
	case id.Agent.Namespace != ref.Namespace || id.Agent.Name != ref.Name:
		return bad("identity is for agent %s/%s", yamlsafe.Quote(id.Agent.Namespace), yamlsafe.Quote(id.Agent.Name))
	case !uidPattern.MatchString(id.Agent.UID):
		return bad("agent UID %s is not a UID", yamlsafe.Quote(id.Agent.UID))
	case sess.Agent.Ref != ref:
		return bad("session provenance names agent %s/%s", yamlsafe.Quote(sess.Agent.Ref.Namespace), yamlsafe.Quote(sess.Agent.Ref.Name))
	case sess.Agent.UID != id.Agent.UID:
		return bad("session provenance UID %s differs from the resolved UID", yamlsafe.Quote(sess.Agent.UID))
	case agentUID != id.Agent.UID:
		return bad("the agent had UID %s before the session was created", yamlsafe.Quote(agentUID))
	}
	return nil
}

// inspect reads the Agent, its Harness and the Harness's WorkerPool, and refuses an image other than wantImage
// ([runtime.ErrImageMismatch]) and a pool without an explicit gVisor or microVM class ([runtime.ErrNotSandboxed]).
// A missing field is an error: nothing defaults.
//
// The resources are decoded with encoding/json/v2: names match case-sensitively, a duplicate name or invalid UTF-8 is
// an error, and unknown members are ignored, so a case-variant member cannot shadow the one read.
//
// The JSON paths read, in the CR as kagent serves it:
//
//	Agent        metadata.uid, metadata.resourceVersion, spec.harnessRef.name         (api/v1alpha3/agent_types.go)
//	Harness      metadata.resourceVersion, spec.substrate.workerPoolRef.name          (api/v1alpha3/harness_types.go, runtime_types.go)
//	WorkerPool   metadata.resourceVersion, spec.sandboxClasses[].name                 (ate.dev/v1 WorkerPoolSpec.SandboxClasses)
//
// A missing or empty resourceVersion fails closed.
//
// The Harness's image is the denormalised workload_image of the Harness message (spec.workload.image).
// inspect walks to the WorkerPool, refuses an image other than wantImage ([runtime.ErrImageMismatch]) and a pool
// without an explicit gVisor or microVM class ([runtime.ErrNotSandboxed]).
func (a *Adapter) inspect(ctx context.Context, ref ResourceReference, wantImage string) (inspection, error) {
	in, pool, err := a.walk(ctx, ref, &wantImage)
	if err != nil {
		return in, err
	}
	if err := decodePool(pool, in.workerPool, &in); err != nil {
		return in, err
	}
	return in, nil
}

func (a *Adapter) walk(ctx context.Context, ref ResourceReference, wantImage *string) (inspection, WorkerPool, error) {
	var in inspection
	agent, err := a.api.GetAgent(ctx, ref)
	if err != nil {
		return in, WorkerPool{}, fmt.Errorf("get agent: %w", err)
	}
	if agent.Ref != ref {
		return in, WorkerPool{}, fmt.Errorf("get agent: kagent returned agent %s/%s", yamlsafe.Quote(agent.Ref.Namespace), yamlsafe.Quote(agent.Ref.Name))
	}
	var agentDoc struct {
		Metadata *struct {
			UID             *string `json:"uid"`
			ResourceVersion *string `json:"resourceVersion"`
		} `json:"metadata"`
		Spec *struct {
			HarnessRef *struct {
				Namespace *string `json:"namespace"`
				Name      *string `json:"name"`
			} `json:"harnessRef"`
		} `json:"spec"`
	}
	if err = json.Unmarshal(agent.Resource.Value, &agentDoc); err != nil {
		return in, WorkerPool{}, fmt.Errorf("decode agent resource: %w", err)
	}
	if agentDoc.Metadata == nil || agentDoc.Metadata.UID == nil || !uidPattern.MatchString(*agentDoc.Metadata.UID) {
		return in, WorkerPool{}, errors.New("agent resource has no valid metadata.uid")
	}
	if agentDoc.Metadata.ResourceVersion == nil || *agentDoc.Metadata.ResourceVersion == "" {
		return in, WorkerPool{}, errors.New("agent resource has no metadata.resourceVersion")
	}
	in.agentRV = *agentDoc.Metadata.ResourceVersion
	if agentDoc.Spec == nil || agentDoc.Spec.HarnessRef == nil || agentDoc.Spec.HarnessRef.Name == nil || *agentDoc.Spec.HarnessRef.Name == "" {
		return in, WorkerPool{}, errors.New("agent resource has no spec.harnessRef.name")
	}
	if nerr := sameNamespace("spec.harnessRef", agentDoc.Spec.HarnessRef.Namespace, ref.Namespace); nerr != nil {
		return in, WorkerPool{}, nerr
	}
	in.agentUID, in.harness = *agentDoc.Metadata.UID, *agentDoc.Spec.HarnessRef.Name

	harnesses, err := a.api.ListHarnesses(ctx, ref.Namespace)
	if err != nil {
		return in, WorkerPool{}, fmt.Errorf("list harnesses: %w", err)
	}
	harness, err := findOne(harnesses, "harness", ResourceReference{Namespace: ref.Namespace, Name: in.harness}, func(h Harness) ResourceReference { return h.Ref })
	if err != nil {
		return in, WorkerPool{}, err
	}
	if wantImage != nil && harness.WorkloadImage != *wantImage {
		return in, WorkerPool{}, fmt.Errorf("%w: harness %s runs %s", runtime.ErrImageMismatch, yamlsafe.Quote(in.harness), yamlsafe.Quote(harness.WorkloadImage))
	}
	in.image = harness.WorkloadImage
	var harnessDoc struct {
		Metadata *struct {
			ResourceVersion *string `json:"resourceVersion"`
		} `json:"metadata"`
		Spec *struct {
			Substrate *struct {
				WorkerPoolRef *struct {
					Namespace *string `json:"namespace"`
					Name      *string `json:"name"`
				} `json:"workerPoolRef"`
			} `json:"substrate"`
		} `json:"spec"`
	}
	if err = json.Unmarshal(harness.Resource.Value, &harnessDoc); err != nil {
		return in, WorkerPool{}, fmt.Errorf("decode harness resource: %w", err)
	}
	if harnessDoc.Metadata == nil || harnessDoc.Metadata.ResourceVersion == nil || *harnessDoc.Metadata.ResourceVersion == "" {
		return in, WorkerPool{}, errors.New("harness resource has no metadata.resourceVersion")
	}
	in.harnessRV = *harnessDoc.Metadata.ResourceVersion
	if harnessDoc.Spec == nil || harnessDoc.Spec.Substrate == nil || harnessDoc.Spec.Substrate.WorkerPoolRef == nil ||
		harnessDoc.Spec.Substrate.WorkerPoolRef.Name == nil || *harnessDoc.Spec.Substrate.WorkerPoolRef.Name == "" {
		return in, WorkerPool{}, errors.New("harness resource has no spec.substrate.workerPoolRef.name")
	}
	if nerr := sameNamespace("spec.substrate.workerPoolRef", harnessDoc.Spec.Substrate.WorkerPoolRef.Namespace, ref.Namespace); nerr != nil {
		return in, WorkerPool{}, nerr
	}
	in.workerPool = *harnessDoc.Spec.Substrate.WorkerPoolRef.Name

	pools, err := a.api.ListWorkerPools(ctx, ref.Namespace)
	if err != nil {
		return in, WorkerPool{}, fmt.Errorf("list worker pools: %w", err)
	}
	pool, err := findOne(pools, "worker pool", ResourceReference{Namespace: ref.Namespace, Name: in.workerPool}, func(p WorkerPool) ResourceReference { return p.Ref })
	if err != nil {
		return in, WorkerPool{}, err
	}
	return in, pool, nil
}

// decodePool reads the resourceVersion and sandbox classes of the pool into in.
func decodePool(pool WorkerPool, name string, in *inspection) error {
	var poolDoc struct {
		Metadata *struct {
			ResourceVersion *string `json:"resourceVersion"`
		} `json:"metadata"`
		Spec *struct {
			SandboxClasses []struct {
				Name string `json:"name"`
			} `json:"sandboxClasses"`
		} `json:"spec"`
	}
	if err := json.Unmarshal(pool.Resource.Value, &poolDoc); err != nil {
		return fmt.Errorf("decode worker pool resource: %w", err)
	}
	if poolDoc.Metadata == nil || poolDoc.Metadata.ResourceVersion == nil || *poolDoc.Metadata.ResourceVersion == "" {
		return errors.New("worker pool resource has no metadata.resourceVersion")
	}
	in.poolRV = *poolDoc.Metadata.ResourceVersion
	if poolDoc.Spec == nil {
		return errors.New("worker pool resource has no spec")
	}
	if len(poolDoc.Spec.SandboxClasses) == 0 {
		return fmt.Errorf("%w: worker pool %s lists no sandbox class", runtime.ErrNotSandboxed, yamlsafe.Quote(name))
	}
	// The first class is the pool's default (Spec.DefaultSandboxClass). Every listed class must be a sandbox, so that
	// no placement the pool allows is a plain container.
	for i, c := range poolDoc.Spec.SandboxClasses {
		if !runtime.Isolation(c.Name).Sandboxed() {
			return fmt.Errorf("%w: worker pool %s lists sandbox class %s", runtime.ErrNotSandboxed, yamlsafe.Quote(name), yamlsafe.Quote(c.Name))
		}
		if i == 0 {
			in.isolation = runtime.Isolation(c.Name)
		}
		in.classListed += c.Name + ","
	}
	return nil
}

// sameNamespace refuses a reference that names a namespace other than the adapter's. The lookups below are all in the
// adapter's namespace, so a reference elsewhere would be checked against the wrong object. An absent namespace means
// the object's own; an empty one is present, and differs.
func sameNamespace(field string, got *string, want string) error {
	if got != nil && *got != want {
		return fmt.Errorf("%s names namespace %s, not %s: cross-namespace references are refused", field, yamlsafe.Quote(*got), yamlsafe.Quote(want))
	}
	return nil
}

// findOne returns the one element of items whose reference is want.
func findOne[T any](items []T, what string, want ResourceReference, ref func(T) ResourceReference) (T, error) {
	var found []T
	for _, it := range items {
		if ref(it) == want {
			found = append(found, it)
		}
	}
	if len(found) != 1 {
		var zero T
		return zero, fmt.Errorf("%s %s/%s: found %d, want 1", what, yamlsafe.Quote(want.Namespace), yamlsafe.Quote(want.Name), len(found))
	}
	return found[0], nil
}

// Stop deletes the session, with Force so that ongoing turns end. A session kagent no longer has ([ErrNotFound]) is
// stopped, so a retry after a partial failure succeeds.
func (a *Adapter) Stop(ctx context.Context, id runtime.SessionID) error {
	if err := a.api.DeleteSession(ctx, DeleteSessionRequest{SessionID: string(id), Force: true}); err != nil {
		if errors.Is(err, ErrNotFound) {
			return nil
		}
		return fmt.Errorf("delete kagent session: %w", err)
	}
	return nil
}

// Events streams the session's events, mapped to the runtime's closed set.
func (a *Adapter) Events(ctx context.Context, id runtime.SessionID) (runtime.EventStream, error) {
	ws, err := a.api.StreamEvents(ctx, string(id))
	if err != nil {
		return nil, fmt.Errorf("stream kagent events: %w", err)
	}
	return &eventStream{ws: ws}, nil
}
