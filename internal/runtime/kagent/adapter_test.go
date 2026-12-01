// Copyright 2026 The Lightsout Authors
// SPDX-License-Identifier: Apache-2.0

package kagent

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"os"
	"strconv"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/elliott-davis/lightsout/internal/catalog/catalogtest"

	"github.com/google/go-cmp/cmp"

	"github.com/elliott-davis/lightsout/internal/audit"
	"github.com/elliott-davis/lightsout/internal/harness"
	"github.com/elliott-davis/lightsout/internal/harness/harnesstest"
	"github.com/elliott-davis/lightsout/internal/install"
	"github.com/elliott-davis/lightsout/internal/install/installtest"
	"github.com/elliott-davis/lightsout/internal/runtime"
)

const (
	testNS    = "agents"
	testUID   = "0b7f3a52-1c1e-4a55-9a43-0c6f2b9d1e11"
	otherUID  = "9d2c1f00-aaaa-4bbb-8ccc-123456789abc"
	goodImage = "registry.internal/agent@sha256:2222222222222222222222222222222222222222222222222222222222222222"
)

// world is the kagent state the fake API serves. Tests change it between calls through hooks.
type world struct {
	agentUID   string
	harness    string
	pool       string
	image      string
	classes    []string
	rawAgent   string // if set, the agent resource JSON instead of the generated one
	rawHarness string
	rawPool    string

	// Optional hooks that reshape what the fake serves, applied under the lock: a duplicate or another agent.
	harnesses func([]Harness) []Harness
	pools     func([]WorkerPool) []WorkerPool
	agentRef  *ResourceReference

	// resourceVersions the fake serves, as kagent does under metadata.resourceVersion. Bump one whenever an object changes.
	agentRV, harnessRV, poolRV int
}

type fakeAPI struct {
	mu sync.Mutex
	w  world

	creates     []CreateSessionRequest
	deletes     []DeleteSessionRequest
	getAgents   int
	afterGet    func(n int, w *world) // runs after the nth GetAgent, under the lock
	afterCreate func(w *world)        // runs at the end of CreateSession, under the lock
	identity    func(Session) ResolvedIdentity
	session     func(CreateSessionRequest) Session
	createErr   error
	deleteErr   error
	wire        []WireEvent
	wireErr     error
	streamedID  string

	// staged are the StageHarness requests, stageErr fails them, and calls is the order of the calls that matter.
	staged   []StageHarnessRequest
	stageErr error
	calls    []string
}

func newWorld() world {
	return world{agentUID: testUID, harness: "coder-harness", pool: "pool-a", image: goodImage, classes: []string{"gvisor"}, agentRV: 1, harnessRV: 1, poolRV: 1}
}

func newFake() *fakeAPI { return &fakeAPI{w: newWorld()} }

func mustJSON(v any) []byte {
	b, err := json.Marshal(v)
	if err != nil {
		panic(err)
	}
	return b
}

func (f *fakeAPI) StageHarness(_ context.Context, req StageHarnessRequest) error {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.calls = append(f.calls, "StageHarness")
	if f.stageErr != nil {
		return f.stageErr
	}
	f.staged = append(f.staged, req)
	return nil
}

func (f *fakeAPI) order() []string {
	f.mu.Lock()
	defer f.mu.Unlock()
	return append([]string(nil), f.calls...)
}

func (f *fakeAPI) CreateSession(_ context.Context, req CreateSessionRequest) (Session, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.calls = append(f.calls, "CreateSession")
	f.creates = append(f.creates, req)
	if f.createErr != nil {
		return Session{}, f.createErr
	}
	s := Session{ID: "sess-1", Agent: AgentProvenance{Ref: req.Agent, UID: f.w.agentUID}, State: "RUNNING"}
	if f.afterCreate != nil {
		defer f.afterCreate(&f.w)
	}
	if f.session != nil {
		s = f.session(req)
	}
	return s, nil
}

func (f *fakeAPI) DeleteSession(_ context.Context, req DeleteSessionRequest) error {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.calls = append(f.calls, "DeleteSession")
	f.deletes = append(f.deletes, req)
	return f.deleteErr
}

func (f *fakeAPI) ResolveAgentIdentity(_ context.Context, sessionID string) (ResolvedIdentity, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	s := Session{ID: sessionID}
	if f.identity != nil {
		return f.identity(s), nil
	}
	return ResolvedIdentity{
		Agent:           AgentIdentity{Namespace: testNS, Name: "coder", UID: f.w.agentUID},
		SessionID:       sessionID,
		RuntimeRevision: "rev-7",
	}, nil
}

func (f *fakeAPI) GetAgent(_ context.Context, ref ResourceReference) (Agent, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.getAgents++
	f.calls = append(f.calls, "GetAgent")
	val := f.w.rawAgent
	if val == "" {
		val = string(mustJSON(map[string]any{
			"metadata": map[string]any{"uid": f.w.agentUID, "name": ref.Name, "resourceVersion": strconv.Itoa(f.w.agentRV)},
			"spec":     map[string]any{"harnessRef": map[string]any{"name": f.w.harness}},
		}))
	}
	if f.w.agentRef != nil {
		ref = *f.w.agentRef
	}
	a := Agent{Ref: ref, Resource: StructuredObject{APIVersion: "kagent.dev/v1alpha3", Kind: "Agent", Value: []byte(val)}}
	if f.afterGet != nil {
		defer f.afterGet(f.getAgents, &f.w)
	}
	return a, nil
}

func (f *fakeAPI) ListHarnesses(_ context.Context, namespace string) ([]Harness, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	val := f.w.rawHarness
	if val == "" {
		val = string(mustJSON(map[string]any{
			"metadata": map[string]any{"resourceVersion": strconv.Itoa(f.w.harnessRV)},
			"spec":     map[string]any{"substrate": map[string]any{"workerPoolRef": map[string]any{"name": f.w.pool}}},
		}))
	}
	served := []Harness{
		{Ref: ResourceReference{Namespace: namespace, Name: "unrelated"}, WorkloadImage: "x", Resource: StructuredObject{Value: []byte(`{}`)}},
		{Ref: ResourceReference{Namespace: namespace, Name: f.w.harness}, Runtime: "claude", WorkloadImage: f.w.image, Resource: StructuredObject{Value: []byte(val)}},
	}
	if f.w.harnesses != nil {
		return f.w.harnesses(served), nil
	}
	return served, nil
}

func (f *fakeAPI) ListWorkerPools(_ context.Context, namespace string) ([]WorkerPool, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	val := f.w.rawPool
	if val == "" {
		var classes []map[string]string
		for _, c := range f.w.classes {
			classes = append(classes, map[string]string{"name": c})
		}
		val = string(mustJSON(map[string]any{
			"metadata": map[string]any{"resourceVersion": strconv.Itoa(f.w.poolRV)},
			"spec":     map[string]any{"sandboxClasses": classes},
		}))
	}
	served := []WorkerPool{
		{Ref: ResourceReference{Namespace: namespace, Name: "other-pool"}, Resource: StructuredObject{Value: []byte(`{"metadata":{"resourceVersion":"1"},"spec":{"sandboxClasses":[{"name":"runc"}]}}`)}},
		{Ref: ResourceReference{Namespace: namespace, Name: f.w.pool}, Resource: StructuredObject{Value: []byte(val)}},
	}
	if f.w.pools != nil {
		return f.w.pools(served), nil
	}
	return served, nil
}

func (f *fakeAPI) StreamEvents(_ context.Context, sessionID string) (WireStream, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.streamedID = sessionID
	return &wireStream{events: append([]WireEvent(nil), f.wire...), err: f.wireErr}, nil
}

type wireStream struct {
	events []WireEvent
	err    error
	closed bool
}

func (s *wireStream) Next(context.Context) (WireEvent, error) {
	if len(s.events) == 0 {
		if s.err != nil {
			return WireEvent{}, s.err
		}
		return WireEvent{}, io.EOF
	}
	e := s.events[0]
	s.events = s.events[1:]
	return e, nil
}

func (s *wireStream) Close() error { s.closed = true; return nil }

func (f *fakeAPI) numCreates() int {
	f.mu.Lock()
	defer f.mu.Unlock()
	return len(f.creates)
}

func (f *fakeAPI) deleted() []DeleteSessionRequest {
	f.mu.Lock()
	defer f.mu.Unlock()
	return append([]DeleteSessionRequest(nil), f.deletes...)
}

func loadCoder(t *testing.T) (*install.Config, install.RoleProfile) {
	t.Helper()
	data, err := os.ReadFile("../../install/testdata/valid.yaml")
	if err != nil {
		t.Fatal(err)
	}
	cfg, err := install.Parse(data)
	if err != nil {
		t.Fatal(err)
	}
	p, _ := cfg.Role("coder")
	return cfg, p
}

func newAdapter(t *testing.T, f *fakeAPI) *Adapter {
	t.Helper()
	a, err := New(f, Config{Namespace: testNS, Agents: map[string]string{"coder": "coder", "pr-reviewer": "reviewer"}})
	if err != nil {
		t.Fatal(err)
	}
	return a
}

func coderSpec(t *testing.T) runtime.Spec {
	t.Helper()
	_, p := loadCoder(t)
	if p.Profile.Runtime.Image != goodImage {
		t.Fatalf("fixture image = %q", p.Profile.Runtime.Image)
	}
	b, err := harness.Build(p, harnesstest.Task(), harnesstest.Sandbox(t))
	if err != nil {
		t.Fatal(err)
	}
	return runtime.Spec{RequestID: "req-1", Role: "coder", Profile: p, Harness: &b}
}

func TestAdapter_StartMapsRoleToAgent(t *testing.T) { // RUN-8
	t.Parallel()
	f := newFake()
	a := newAdapter(t, f)
	got, err := a.Start(t.Context(), coderSpec(t))
	if err != nil {
		t.Fatal(err)
	}
	want := runtime.Started{
		ID:              "sess-1",
		Principal:       "kagent:agents/coder/" + testUID,
		Image:           goodImage,
		RuntimeRevision: "rev-7",
		Isolation:       runtime.IsolationGVisor,
	}
	if diff := cmp.Diff(want, got); diff != "" {
		t.Errorf("Started (-want +got):\n%s", diff)
	}
	wantReq := CreateSessionRequest{Agent: ResourceReference{Namespace: testNS, Name: "coder"}, RequestID: "req-1", Name: "req-1"}
	if len(f.creates) != 1 || f.creates[0] != wantReq {
		t.Errorf("CreateSession calls = %+v, want %+v", f.creates, wantReq)
	}
	if len(f.deleted()) != 0 {
		t.Error("a good session was deleted")
	}
	if len(got.Principal) > 128 {
		t.Errorf("principal is %d bytes", len(got.Principal))
	}
}

func TestAdapter_RefusesBeforeCreate(t *testing.T) { // RUN-2
	t.Parallel()
	tests := map[string]struct {
		mutate func(*world)
		want   error
	}{
		"runc pool":               {func(w *world) { w.classes = []string{"runc"} }, runtime.ErrNotSandboxed},
		"empty class":             {func(w *world) { w.classes = []string{""} }, runtime.ErrNotSandboxed},
		"no classes":              {func(w *world) { w.classes = nil }, runtime.ErrNotSandboxed},
		"one plain class of two":  {func(w *world) { w.classes = []string{"gvisor", "container"} }, runtime.ErrNotSandboxed},
		"case-variant class":      {func(w *world) { w.classes = []string{"GVisor"} }, runtime.ErrNotSandboxed},
		"different harness image": {func(w *world) { w.image = "registry.internal/agent@sha256:" + strings.Repeat("3", 64) }, runtime.ErrImageMismatch},
		"unpinned harness image":  {func(w *world) { w.image = "" }, runtime.ErrImageMismatch},
		"tag instead of digest":   {func(w *world) { w.image = "registry.internal/agent:latest" }, runtime.ErrImageMismatch},
	}
	for name, tt := range tests {
		t.Run(name, func(t *testing.T) {
			t.Parallel()
			f := newFake()
			tt.mutate(&f.w)
			_, err := newAdapter(t, f).Start(t.Context(), coderSpec(t))
			if !errors.Is(err, tt.want) {
				t.Fatalf("Start = %v, want %v", err, tt.want)
			}
			if n := f.numCreates(); n != 0 {
				t.Errorf("CreateSession called %d times", n)
			}
		})
	}
}

func TestAdapter_MissingFieldsFailClosed(t *testing.T) { // RUN-2
	t.Parallel()
	tests := map[string]func(*world){
		"agent without uid": func(w *world) { w.rawAgent = `{"metadata":{},"spec":{"harnessRef":{"name":"coder-harness"}}}` },
		"agent with malformed uid": func(w *world) {
			w.rawAgent = `{"metadata":{"uid":"nope","resourceVersion":"1"},"spec":{"harnessRef":{"name":"coder-harness"}}}`
		},
		"agent without harnessRef": func(w *world) { w.rawAgent = `{"metadata":{"uid":"` + testUID + `","resourceVersion":"1"},"spec":{}}` },
		"agent not JSON":           func(w *world) { w.rawAgent = `[` },
		"agent without resourceVersion": func(w *world) {
			w.rawAgent = `{"metadata":{"uid":"` + testUID + `"},"spec":{"harnessRef":{"name":"coder-harness"}}}`
		},
		"agent with empty resourceVersion": func(w *world) {
			w.rawAgent = `{"metadata":{"uid":"` + testUID + `","resourceVersion":""},"spec":{"harnessRef":{"name":"coder-harness"}}}`
		},
		"harness without resourceVersion": func(w *world) {
			w.rawHarness = `{"spec":{"substrate":{"workerPoolRef":{"name":"pool-a"}}}}`
		},
		"harness with empty resourceVersion": func(w *world) {
			w.rawHarness = `{"metadata":{"resourceVersion":""},"spec":{"substrate":{"workerPoolRef":{"name":"pool-a"}}}}`
		},
		"pool without resourceVersion": func(w *world) { w.rawPool = `{"spec":{"sandboxClasses":[{"name":"gvisor"}]}}` },
		"pool with empty resourceVersion": func(w *world) {
			w.rawPool = `{"metadata":{"resourceVersion":""},"spec":{"sandboxClasses":[{"name":"gvisor"}]}}`
		},
		"harness without substrate": func(w *world) { w.rawHarness = `{"metadata":{"resourceVersion":"1"},"spec":{}}` },
		"harness without pool name": func(w *world) {
			w.rawHarness = `{"metadata":{"resourceVersion":"1"},"spec":{"substrate":{"workerPoolRef":{}}}}`
		},
		"harness unknown pool": func(w *world) {
			w.rawHarness = `{"metadata":{"resourceVersion":"1"},"spec":{"substrate":{"workerPoolRef":{"name":"ghost"}}}}`
		},
		"pool without spec":          func(w *world) { w.rawPool = `{"metadata":{"resourceVersion":"1"}}` },
		"pool with other class path": func(w *world) { w.rawPool = `{"metadata":{"resourceVersion":"1"},"spec":{"sandboxClass":"gvisor"}}` },
		"pool not JSON":              func(w *world) { w.rawPool = ``; w.pool = "pool-a"; w.rawPool = `{` },
	}
	for name, mutate := range tests {
		t.Run(name, func(t *testing.T) {
			t.Parallel()
			f := newFake()
			mutate(&f.w)
			if _, err := newAdapter(t, f).Start(t.Context(), coderSpec(t)); err == nil {
				t.Fatal("Start succeeded with a missing field")
			}
			if n := f.numCreates(); n != 0 {
				t.Errorf("CreateSession called %d times", n)
			}
		})
	}
}

func TestAdapter_IsolationFromWorkerPool(t *testing.T) { // RUN-2
	t.Parallel()
	for _, class := range []string{"gvisor", "microvm"} {
		t.Run(class, func(t *testing.T) {
			t.Parallel()
			f := newFake()
			f.w.classes = []string{class}
			got, err := newAdapter(t, f).Start(t.Context(), coderSpec(t))
			if err != nil || got.Isolation != runtime.Isolation(class) || !got.Isolation.Sandboxed() {
				t.Fatalf("Start = %+v, %v", got, err)
			}
		})
	}
}

func TestAdapter_ClassChangeBetweenInspections(t *testing.T) { // RUN-2
	t.Parallel()
	for name, tt := range map[string]struct {
		to   string
		want error
	}{
		"to runc":              {"runc", runtime.ErrNotSandboxed},
		"to the other sandbox": {"microvm", ErrConfigChanged},
	} {
		t.Run(name, func(t *testing.T) {
			t.Parallel()
			f := newFake()
			f.afterGet = func(n int, w *world) {
				if n == 2 { // the re-inspection
					w.classes = []string{tt.to}
				}
			}
			_, err := newAdapter(t, f).Start(t.Context(), coderSpec(t))
			if !errors.Is(err, tt.want) {
				t.Errorf("err = %v, want %v", err, tt.want)
			}
			if d := f.deleted(); len(d) != 1 || d[0] != (DeleteSessionRequest{SessionID: "sess-1", Force: true}) {
				t.Errorf("deletes = %+v", d)
			}
		})
	}
}

func TestAdapter_ABAChangeBetweenInspections(t *testing.T) { // RUN-2, RUN-6, SEC-11
	t.Parallel()
	otherImage := "registry.internal/agent@sha256:" + strings.Repeat("4", 64)
	tests := map[string]func(w *world){
		"harness": func(w *world) {
			w.image = otherImage
			w.harnessRV++
			w.image = goodImage
			w.harnessRV++
		},
		"worker pool": func(w *world) {
			w.classes = []string{"runc"}
			w.poolRV++
			w.classes = []string{"gvisor"}
			w.poolRV++
		},
		"agent": func(w *world) {
			w.harness = "other-harness"
			w.agentRV++
			w.harness = "coder-harness"
			w.agentRV++
		},
	}
	for name, mutate := range tests {
		t.Run(name, func(t *testing.T) {
			t.Parallel()
			f := newFake()
			f.afterCreate = mutate
			_, err := newAdapter(t, f).Start(t.Context(), coderSpec(t))
			if !errors.Is(err, ErrConfigChanged) {
				t.Fatalf("Start = %v, want ErrConfigChanged", err)
			}
			want := []DeleteSessionRequest{{SessionID: "sess-1", Force: true}}
			if diff := cmp.Diff(want, f.deleted()); diff != "" {
				t.Errorf("deletes (-want +got):\n%s", diff)
			}
		})
	}
}

func TestAdapter_ImageChangeBetweenInspections(t *testing.T) { // RUN-6
	t.Parallel()
	f := newFake()
	f.afterGet = func(n int, w *world) {
		if n == 2 { // the re-inspection
			w.image = "registry.internal/agent@sha256:" + strings.Repeat("4", 64)
		}
	}
	_, err := newAdapter(t, f).Start(t.Context(), coderSpec(t))
	if !errors.Is(err, runtime.ErrImageMismatch) || len(f.deleted()) != 1 {
		t.Errorf("err = %v, deletes = %v", err, f.deleted())
	}
}

func TestAdapter_IdentityMismatchDeletesSession(t *testing.T) { // RUN-5, SEC-1
	t.Parallel()
	good := func(s Session) ResolvedIdentity {
		return ResolvedIdentity{Agent: AgentIdentity{Namespace: testNS, Name: "coder", UID: testUID}, SessionID: s.ID}
	}
	tests := map[string]struct {
		identity func(Session) ResolvedIdentity
		session  func(CreateSessionRequest) Session
	}{
		"wrong session id": {identity: func(s Session) ResolvedIdentity { r := good(s); r.SessionID = "sess-2"; return r }},
		"wrong name":       {identity: func(s Session) ResolvedIdentity { r := good(s); r.Agent.Name = "reviewer"; return r }},
		"wrong namespace":  {identity: func(s Session) ResolvedIdentity { r := good(s); r.Agent.Namespace = "kube-system"; return r }},
		"empty uid":        {identity: func(s Session) ResolvedIdentity { r := good(s); r.Agent.UID = ""; return r }},
		"malformed uid":    {identity: func(s Session) ResolvedIdentity { r := good(s); r.Agent.UID = "not a uid\n"; return r }},
		"uppercase uid":    {identity: func(s Session) ResolvedIdentity { r := good(s); r.Agent.UID = strings.ToUpper(testUID); return r }},
		"uid differs from the agent's": {identity: func(s Session) ResolvedIdentity {
			r := good(s)
			r.Agent.UID = otherUID
			return r
		}},
		"uid differs from provenance": {session: func(req CreateSessionRequest) Session {
			return Session{ID: "sess-1", Agent: AgentProvenance{Ref: req.Agent, UID: otherUID}}
		}},
		"provenance names another agent": {session: func(CreateSessionRequest) Session {
			return Session{ID: "sess-1", Agent: AgentProvenance{Ref: ResourceReference{Namespace: testNS, Name: "reviewer"}, UID: testUID}}
		}},
	}
	for name, tt := range tests {
		t.Run(name, func(t *testing.T) {
			t.Parallel()
			f := newFake()
			f.identity, f.session = tt.identity, tt.session
			_, err := newAdapter(t, f).Start(t.Context(), coderSpec(t))
			if !errors.Is(err, runtime.ErrInvalidIdentity) {
				t.Fatalf("Start = %v, want ErrInvalidIdentity", err)
			}
			if d := f.deleted(); len(d) != 1 || d[0] != (DeleteSessionRequest{SessionID: "sess-1", Force: true}) {
				t.Errorf("deletes = %+v, want one forced delete of the session", d)
			}
		})
	}
	t.Run("delete failure is joined", func(t *testing.T) {
		t.Parallel()
		f := newFake()
		f.identity = func(s Session) ResolvedIdentity { r := good(s); r.Agent.UID = ""; return r }
		boom := errors.New("api down")
		f.deleteErr = boom
		_, err := newAdapter(t, f).Start(t.Context(), coderSpec(t))
		if !errors.Is(err, runtime.ErrInvalidIdentity) || !errors.Is(err, boom) {
			t.Errorf("err = %v", err)
		}
	})
	t.Run("agent uid changed between GetAgent and the session", func(t *testing.T) {
		t.Parallel()
		f := newFake()
		f.afterGet = func(n int, w *world) {
			if n == 1 {
				w.agentUID = otherUID // the Agent was recreated; the session pins the new one
			}
		}
		_, err := newAdapter(t, f).Start(t.Context(), coderSpec(t))
		if !errors.Is(err, runtime.ErrInvalidIdentity) || len(f.deleted()) != 1 {
			t.Errorf("err = %v, deletes = %v", err, f.deleted())
		}
	})
}

func TestAdapter_CreateSessionFailure(t *testing.T) {
	t.Parallel()
	f := newFake()
	f.createErr = errors.New("quota")
	if _, err := newAdapter(t, f).Start(t.Context(), coderSpec(t)); !errors.Is(err, f.createErr) {
		t.Fatalf("Start = %v", err)
	}
	if len(f.deleted()) != 0 {
		t.Error("deleted a session that was never created")
	}
}

func TestAdapter_UnknownRole(t *testing.T) {
	t.Parallel()
	f := newFake()
	spec := coderSpec(t)
	spec.Role = "ghost"
	_, err := newAdapter(t, f).Start(t.Context(), spec)
	if !errors.Is(err, ErrUnknownRole) {
		t.Fatalf("Start = %v", err)
	}
	if f.getAgents != 0 || f.numCreates() != 0 {
		t.Error("an unknown role reached the API")
	}
}

func TestAdapter_EventMapping(t *testing.T) { // AGT-6
	t.Parallel()
	f := newFake()
	f.wire = []WireEvent{
		{Kind: "function_call", ID: "c-1", Name: "git"},
		{Kind: "function_response", ID: "c-1", Name: "git"},
		{Kind: "function_call", ID: "c-2", Name: "go"},
		{Kind: "function_response", ID: "c-2", Name: "go", Error: true},
		{Kind: "model_usage", Model: "model-a"},
		{Kind: "repo_write", Ref: "refs/heads/x"},
		{Kind: "repo_write", Ref: "r", Error: true},
		{Kind: "model_usage", Model: "m", Error: true},
	}
	st, err := newAdapter(t, f).Events(t.Context(), "sess-9")
	if err != nil {
		t.Fatal(err)
	}
	if f.streamedID != "sess-9" {
		t.Errorf("streamed %q", f.streamedID)
	}
	var got []runtime.Event
	for {
		ev, err := st.Next(t.Context())
		if errors.Is(err, io.EOF) {
			break
		}
		if err != nil {
			t.Fatal(err)
		}
		got = append(got, ev)
	}
	want := []runtime.Event{
		{Kind: runtime.ToolCall, Target: "git", Outcome: "started", CallID: "c-1"},
		{Kind: runtime.ToolCall, Target: "git", Outcome: "ok", CallID: "c-1"},
		{Kind: runtime.ToolCall, Target: "go", Outcome: "started", CallID: "c-2"},
		{Kind: runtime.ToolCall, Target: "go", Outcome: "error", CallID: "c-2"},
		{Kind: runtime.ModelCall, Target: "model-a", Outcome: "ok"},
		{Kind: runtime.RepoWrite, Target: "refs/heads/x", Outcome: "ok"},
		{Kind: runtime.RepoWrite, Target: "r", Outcome: "error"},
		{Kind: runtime.ModelCall, Target: "m", Outcome: "error"},
	}
	if diff := cmp.Diff(want, got); diff != "" {
		t.Errorf("events (-want +got):\n%s", diff)
	}
	if err := st.Close(); err != nil {
		t.Error(err)
	}
}

func TestAdapter_EventMapping_RefusesUnknownKinds(t *testing.T) { // AGT-6, SEC-1
	t.Parallel()
	for _, kind := range []string{"", "network", "FUNCTION_CALL", "function_call\n"} {
		f := newFake()
		f.wire = []WireEvent{{Kind: kind, Name: "x"}}
		st, _ := newAdapter(t, f).Events(t.Context(), "s")
		if _, err := st.Next(t.Context()); !errors.Is(err, runtime.ErrMalformedEvent) {
			t.Errorf("kind %q: Next = %v, want ErrMalformedEvent", kind, err)
		}
	}
	boom := errors.New("reset")
	f := newFake()
	f.wireErr = boom
	st, _ := newAdapter(t, f).Events(t.Context(), "s")
	if _, err := st.Next(t.Context()); !errors.Is(err, boom) {
		t.Errorf("a transport error = %v", err)
	}
}

func TestAdapter_StopForceDeletes(t *testing.T) {
	t.Parallel()
	f := newFake()
	if err := newAdapter(t, f).Stop(t.Context(), "sess-3"); err != nil {
		t.Fatal(err)
	}
	if d := f.deleted(); len(d) != 1 || d[0] != (DeleteSessionRequest{SessionID: "sess-3", Force: true}) {
		t.Errorf("deletes = %+v", d)
	}
	f.deleteErr = errors.New("gone")
	if err := newAdapter(t, f).Stop(t.Context(), "sess-3"); !errors.Is(err, f.deleteErr) {
		t.Errorf("Stop = %v", err)
	}
}

func TestAdapter_StopNotFoundIsStopped(t *testing.T) { // RUN-2
	t.Parallel()
	f := newFake()
	f.deleteErr = fmt.Errorf("x: %w", ErrNotFound)
	if err := newAdapter(t, f).Stop(t.Context(), "sess-3"); err != nil {
		t.Errorf("Stop of a session kagent no longer has = %v, want nil", err)
	}
	other := errors.New("unavailable")
	f.deleteErr = fmt.Errorf("rpc: %w", other)
	err := newAdapter(t, f).Stop(t.Context(), "sess-3")
	if !errors.Is(err, other) || errors.Is(err, ErrNotFound) {
		t.Errorf("Stop = %v, want the wrapped error", err)
	}
}

func TestAdapter_StrictResourceDecoding(t *testing.T) { // RUN-2, SEC-1
	t.Parallel()
	tests := map[string]struct {
		mutate func(*world)
		want   error // nil: any error
	}{
		"pool with case-variant sandboxClasses": {func(w *world) {
			w.rawPool = `{"metadata":{"resourceVersion":"1"},"spec":{"sandboxClasses":[{"name":"runc"}],"SandboxClasses":[{"name":"gvisor"}]}}`
		}, runtime.ErrNotSandboxed},
		"pool with case-variant class name": {func(w *world) {
			w.rawPool = `{"metadata":{"resourceVersion":"1"},"spec":{"sandboxClasses":[{"name":"runc","NAME":"gvisor"}]}}`
		}, runtime.ErrNotSandboxed},
		"pool with duplicate key": {func(w *world) {
			w.rawPool = `{"metadata":{"resourceVersion":"1"},"spec":{"sandboxClasses":[{"name":"gvisor","name":"gvisor"}]}}`
		}, nil},
		"agent with case-variant metadata": {func(w *world) {
			w.rawAgent = `{"metadata":{"uid":"bad","resourceVersion":"1"},"Metadata":{"UID":"` + testUID + `"},"spec":{"harnessRef":{"name":"coder-harness"}}}`
		}, nil},
		"harness with case-variant workerPoolRef": {func(w *world) {
			w.rawHarness = `{"metadata":{"resourceVersion":"1"},"spec":{"substrate":{"workerPoolRef":{"name":"other-pool"},"WorkerPoolRef":{"name":"pool-a"}}}}`
		}, runtime.ErrNotSandboxed},
		"harness workerPoolRef in another namespace": {func(w *world) {
			w.rawHarness = `{"metadata":{"resourceVersion":"1"},"spec":{"substrate":{"workerPoolRef":{"name":"pool-a","namespace":"other"}}}}`
		}, nil},
		"harness workerPoolRef with empty namespace": {func(w *world) {
			w.rawHarness = `{"metadata":{"resourceVersion":"1"},"spec":{"substrate":{"workerPoolRef":{"name":"pool-a","namespace":""}}}}`
		}, nil},
		"agent harnessRef in another namespace": {func(w *world) {
			w.rawAgent = `{"metadata":{"uid":"` + testUID + `","resourceVersion":"1"},"spec":{"harnessRef":{"name":"coder-harness","namespace":"other"}}}`
		}, nil},
	}
	for name, tt := range tests {
		t.Run(name, func(t *testing.T) {
			t.Parallel()
			f := newFake()
			tt.mutate(&f.w)
			_, err := newAdapter(t, f).Start(t.Context(), coderSpec(t))
			if err == nil || (tt.want != nil && !errors.Is(err, tt.want)) {
				t.Fatalf("Start = %v, want %v", err, tt.want)
			}
			if n := f.numCreates(); n != 0 {
				t.Errorf("CreateSession called %d times", n)
			}
		})
	}
	t.Run("a ref in the adapter's own namespace starts", func(t *testing.T) {
		t.Parallel()
		f := newFake()
		f.w.rawAgent = `{"metadata":{"uid":"` + testUID + `","resourceVersion":"1"},"spec":{"harnessRef":{"name":"coder-harness","namespace":"` + testNS + `"}}}`
		f.w.rawHarness = `{"metadata":{"resourceVersion":"1"},"spec":{"substrate":{"workerPoolRef":{"name":"pool-a","namespace":"` + testNS + `"}}}}`
		if _, err := newAdapter(t, f).Start(t.Context(), coderSpec(t)); err != nil {
			t.Fatalf("Start = %v", err)
		}
	})
}

func TestNew_RejectsBadConfig(t *testing.T) {
	t.Parallel()
	long := strings.Repeat("a", 60)
	tests := map[string]Config{
		"empty namespace":    {Agents: map[string]string{"coder": "coder"}},
		"uppercase ns":       {Namespace: "Agents", Agents: map[string]string{"coder": "coder"}},
		"ns with dot":        {Namespace: "a.b", Agents: map[string]string{"coder": "coder"}},
		"no agents":          {Namespace: testNS},
		"bad agent name":     {Namespace: testNS, Agents: map[string]string{"coder": "Coder_1"}},
		"empty agent name":   {Namespace: testNS, Agents: map[string]string{"coder": ""}},
		"agent with slash":   {Namespace: testNS, Agents: map[string]string{"coder": "a/b"}},
		"duplicate agent":    {Namespace: testNS, Agents: map[string]string{"coder": "shared", "pr-reviewer": "shared"}},
		"over-long identity": {Namespace: long, Agents: map[string]string{"coder": long}},
		"empty role":         {Namespace: testNS, Agents: map[string]string{"": "coder"}},
	}
	for name, cfg := range tests {
		t.Run(name, func(t *testing.T) {
			t.Parallel()
			if _, err := New(newFake(), cfg); err == nil {
				t.Error("New accepted the config")
			}
		})
	}
	if _, err := New(nil, Config{Namespace: testNS, Agents: map[string]string{"coder": "coder"}}); err == nil {
		t.Error("New accepted a nil API")
	}
	// The longest identity that fits: 7 + ns + 1 + agent + 1 + 36 = 128.
	ns, agent := strings.Repeat("n", 40), strings.Repeat("a", 43)
	if _, err := New(newFake(), Config{Namespace: ns, Agents: map[string]string{"coder": agent}}); err != nil {
		t.Errorf("the longest fitting identity was rejected: %v", err)
	}
	if _, err := New(newFake(), Config{Namespace: ns, Agents: map[string]string{"coder": agent + "a"}}); err == nil {
		t.Error("an identity of 129 bytes was accepted")
	}
}

type staticInstall struct{ cfg *install.Config }

func (s staticInstall) Current(context.Context) (*install.Config, error) { return s.cfg, nil }

// launcherOver builds a Launcher over the adapter, with a genuine qualification store and a real audit log.
func launcherOver(t *testing.T, a *Adapter) (*runtime.Launcher, *audit.Log) {
	t.Helper()
	cfg, _ := loadCoder(t)
	cfg, err := cfg.WithRevision(strings.Repeat("a", 40))
	if err != nil {
		t.Fatal(err)
	}
	signer := installtest.NewSigner("q1", "fixture")
	store := installtest.NewStore()
	for _, role := range cfg.Roles() {
		p, _ := cfg.Role(role)
		data, _ := installtest.Encode(signer.Record(p.TupleDigest(), install.ResultPass))
		store.Put(data)
	}
	log, err := audit.New(audit.NewMemory(), time.Now)
	if err != nil {
		t.Fatal(err)
	}
	l, err := runtime.NewLauncher(runtime.Config{
		Templates: catalogtest.Source(t),
		Runtime:   a, Install: staticInstall{cfg}, Qualifications: store, Audit: log,
		Identity: "factory", BuildVersion: "test", Harness: harnesstest.Sandbox(t),
	})
	if err != nil {
		t.Fatal(err)
	}
	return l, log
}

var launchRequest = runtime.StartRequest{
	RequestID: "req-1", Role: "coder",
	Subject: audit.Subject{Kind: audit.SubjectIssue, Repo: "acme/widgets", ID: "1"},
	Task:    harnesstest.TaskPtr(),
}

func TestAdapter_ThroughLauncher(t *testing.T) { // RUN-2, RUN-5, RUN-8
	t.Parallel()
	t.Run("a sandboxed session runs", func(t *testing.T) {
		t.Parallel()
		f := newFake()
		l, log := launcherOver(t, newAdapter(t, f))
		s, err := l.Start(t.Context(), launchRequest)
		if err != nil {
			t.Fatal(err)
		}
		if s.Principal() != "kagent:agents/coder/"+testUID || s.ID() != "sess-1" {
			t.Errorf("session = %s %s", s.ID(), s.Principal())
		}
		es, _ := log.Read(t.Context(), 1, 10)
		if len(es) != 2 || es[1].Attrs["isolation"] != "gvisor" || es[1].Attrs["workload_identity"] != s.Principal() {
			t.Errorf("entries = %v", es)
		}
	})
	t.Run("a pool that stops being a sandbox mid-start", func(t *testing.T) {
		t.Parallel()
		f := newFake()
		f.afterGet = func(n int, w *world) {
			if n == 2 {
				w.classes = []string{"runc"}
			}
		}
		l, log := launcherOver(t, newAdapter(t, f))
		s, err := l.Start(t.Context(), launchRequest)
		if !errors.Is(err, runtime.ErrNotSandboxed) || s != nil {
			t.Fatalf("Start = %v, %v", s, err)
		}
		if d := f.deleted(); len(d) != 1 {
			t.Errorf("deletes = %v", d)
		}
		es, _ := log.Read(t.Context(), 1, 10)
		for _, e := range es {
			if e.Target == "session-started" {
				t.Errorf("a refused session was audited as started: %v", e)
			}
		}
	})
}

func TestAdapter_ThroughLauncher_AgentEntryIdentity(t *testing.T) { // RUN-5, AGT-6
	t.Parallel()
	f := newFake()
	f.wire = []WireEvent{{Kind: "function_call", ID: "c-1", Name: "git"}}
	l, log := launcherOver(t, newAdapter(t, f))
	s, err := l.Start(t.Context(), launchRequest)
	if err != nil {
		t.Fatal(err)
	}
	if err := s.Pump(t.Context()); err != nil {
		t.Fatalf("Pump = %v", err)
	}
	cfg, _ := loadCoder(t)
	role, _ := cfg.Role("coder")
	es, _ := log.Read(t.Context(), 1, 20)
	var calls, stopped []audit.Entry
	for _, e := range es {
		switch e.Target {
		case "git":
			calls = append(calls, e)
		case "session-stopped":
			stopped = append(stopped, e)
		}
	}
	if len(calls) != 1 {
		t.Fatalf("tool-call entries = %v", calls)
	}
	if want := "kagent:" + testNS + "/coder/" + testUID; calls[0].Actor.ID != want || calls[0].Actor.Kind != audit.ActorAgent {
		t.Errorf("actor = %+v, want agent %s", calls[0].Actor, want)
	}
	if calls[0].TemplateVersion != role.Profile.Template.Digest {
		t.Errorf("template = %q, want %q", calls[0].TemplateVersion, role.Profile.Template.Digest)
	}
	if len(stopped) != 1 || stopped[0].Attrs["reason"] != "stream-ended" || stopped[0].Outcome != "ok" {
		t.Errorf("session-stopped entries = %v", stopped)
	}
}

func TestAdapter_RuncPoolRefusedAndAudited(t *testing.T) { // RUN-2
	t.Parallel()
	f := newFake()
	f.w.classes = []string{"runc"}
	l, log := launcherOver(t, newAdapter(t, f))
	s, err := l.Start(t.Context(), launchRequest)
	if !errors.Is(err, runtime.ErrNotSandboxed) || s != nil {
		t.Fatalf("Start = %v, %v", s, err)
	}
	if n := f.numCreates(); n != 0 {
		t.Errorf("CreateSession called %d times", n)
	}
	es, _ := log.Read(t.Context(), 1, 10)
	var refused []audit.Entry
	for _, e := range es {
		if e.Target == "session-refused" {
			refused = append(refused, e)
		}
	}
	if len(refused) != 1 || refused[0].Outcome != string(audit.VerdictDenied) || refused[0].Attrs["reason"] != "not-sandboxed" {
		t.Errorf("session-refused entries = %v", refused)
	}
}

func TestAdapter_StagesHarnessBeforeCreate(t *testing.T) { // SEC-9, RUN-5
	t.Parallel()
	f := newFake()
	spec := coderSpec(t)
	if _, err := newAdapter(t, f).Start(t.Context(), spec); err != nil {
		t.Fatal(err)
	}
	want := []string{"GetAgent", "StageHarness", "CreateSession", "GetAgent"} // inspect, stage, create, re-inspect
	if diff := cmp.Diff(want, f.order()); diff != "" {
		t.Fatalf("call order (-want +got):\n%s", diff)
	}
	if len(f.staged) != 1 || f.staged[0].RequestID != spec.RequestID || f.staged[0].Agent != (ResourceReference{Namespace: testNS, Name: "coder"}) ||
		f.staged[0].Bundle.Digest() != spec.Harness.Digest() {
		t.Errorf("staged = %+v", f.staged)
	}
}

func TestAdapter_UndeliverableHarnessCreatesNothing(t *testing.T) { // SEC-9
	t.Parallel()
	f := newFake()
	f.stageErr = fmt.Errorf("transport cannot pin the bundle: %w", runtime.ErrHarnessUndeliverable)
	_, err := newAdapter(t, f).Start(t.Context(), coderSpec(t))
	if !errors.Is(err, runtime.ErrHarnessUndeliverable) {
		t.Fatalf("Start = %v", err)
	}
	if f.numCreates() != 0 || len(f.deleted()) != 0 {
		t.Errorf("creates = %d, deletes = %d", f.numCreates(), len(f.deleted()))
	}
}

func TestAdapter_StageTransportErrorIsNotARefusal(t *testing.T) { // SEC-9
	t.Parallel()
	f := newFake()
	f.stageErr = context.DeadlineExceeded
	_, err := newAdapter(t, f).Start(t.Context(), coderSpec(t))
	if !errors.Is(err, context.DeadlineExceeded) || errors.Is(err, runtime.ErrHarnessUndeliverable) {
		t.Fatalf("Start = %v", err)
	}
	if f.numCreates() != 0 {
		t.Errorf("creates = %d", f.numCreates())
	}
}

func TestAdapter_NilHarnessRefused(t *testing.T) { // SEC-9
	t.Parallel()
	f := newFake()
	spec := coderSpec(t)
	spec.Harness = nil
	_, err := newAdapter(t, f).Start(t.Context(), spec)
	if !errors.Is(err, runtime.ErrHarnessUndeliverable) {
		t.Fatalf("Start = %v", err)
	}
	if len(f.order()) != 0 {
		t.Errorf("the API was called: %v", f.order())
	}
}

// duplicateHarness is a second Harness under the served name, with another image and a valid resource.
func duplicateHarness() Harness {
	return Harness{
		Ref:           ResourceReference{Namespace: testNS, Name: "coder-harness"},
		Runtime:       "claude",
		WorkloadImage: "registry.internal/agent@sha256:" + strings.Repeat("3", 64),
		Resource: StructuredObject{Value: []byte(
			`{"metadata":{"resourceVersion":"1"},"spec":{"substrate":{"workerPoolRef":{"name":"pool-a"}}}}`)},
	}
}

// duplicatePool is a second WorkerPool under the served name, with a runc class.
func duplicatePool() WorkerPool {
	return WorkerPool{
		Ref:      ResourceReference{Namespace: testNS, Name: "pool-a"},
		Resource: StructuredObject{Value: []byte(`{"metadata":{"resourceVersion":"1"},"spec":{"sandboxClasses":[{"name":"runc"}]}}`)},
	}
}

func lastHarness(hs []Harness) Harness    { return hs[len(hs)-1] }
func lastPool(ps []WorkerPool) WorkerPool { return ps[len(ps)-1] }

func TestAdapter_RefusesDuplicateResources(t *testing.T) { // RUN-2, RUN-6, SEC-11
	t.Parallel()
	tests := map[string]func(w *world){
		"harness duplicate first": func(w *world) {
			w.harnesses = func(hs []Harness) []Harness { return append([]Harness{duplicateHarness()}, hs...) }
		},
		"harness duplicate last": func(w *world) {
			w.harnesses = func(hs []Harness) []Harness { return append(hs, duplicateHarness()) }
		},
		"harness identical duplicate": func(w *world) {
			w.harnesses = func(hs []Harness) []Harness { return append(hs, lastHarness(hs)) }
		},
		"pool duplicate first": func(w *world) {
			w.pools = func(ps []WorkerPool) []WorkerPool { return append([]WorkerPool{duplicatePool()}, ps...) }
		},
		"pool duplicate last": func(w *world) {
			w.pools = func(ps []WorkerPool) []WorkerPool { return append(ps, duplicatePool()) }
		},
		"pool identical duplicate": func(w *world) {
			w.pools = func(ps []WorkerPool) []WorkerPool { return append(ps, lastPool(ps)) }
		},
	}
	for name, mutate := range tests {
		t.Run(name, func(t *testing.T) {
			t.Parallel()
			f := newFake()
			mutate(&f.w)
			_, err := newAdapter(t, f).Start(t.Context(), coderSpec(t))
			if err == nil || !strings.Contains(err.Error(), "found 2, want 1") {
				t.Fatalf("Start = %v, want a found 2, want 1 refusal", err)
			}
			if errors.Is(err, runtime.ErrImageMismatch) || errors.Is(err, runtime.ErrNotSandboxed) {
				t.Errorf("Start = %v: refused through another check, not the duplicate", err)
			}
			if f.numCreates() != 0 {
				t.Error("a session was created")
			}
			for _, c := range f.order() {
				if c == "StageHarness" || c == "CreateSession" {
					t.Errorf("calls = %v, want neither StageHarness nor CreateSession", f.order())
				}
			}
		})
	}

	t.Run("duplicate appears at re-inspection", func(t *testing.T) {
		t.Parallel()
		f := newFake()
		f.afterGet = func(n int, w *world) {
			if n == 2 { // the re-inspection
				w.harnesses = func(hs []Harness) []Harness { return append(hs, duplicateHarness()) }
			}
		}
		_, err := newAdapter(t, f).Start(t.Context(), coderSpec(t))
		if err == nil || !strings.Contains(err.Error(), "found 2, want 1") {
			t.Fatalf("Start = %v, want a found 2, want 1 refusal", err)
		}
		if f.numCreates() != 1 {
			t.Errorf("creates = %d, want 1", f.numCreates())
		}
		want := []DeleteSessionRequest{{SessionID: "sess-1", Force: true}}
		if diff := cmp.Diff(want, f.deleted()); diff != "" {
			t.Errorf("deletes (-want +got):\n%s", diff)
		}
	})
}

func TestAdapter_RefusesForeignAgent(t *testing.T) { // RUN-6, SEC-11
	t.Parallel()
	tests := map[string]ResourceReference{
		"other name":      {Namespace: testNS, Name: "reviewer"},
		"other namespace": {Namespace: "other-ns", Name: "coder"},
	}
	for name, other := range tests {
		t.Run(name, func(t *testing.T) {
			t.Parallel()
			f := newFake()
			f.w.agentRef = &other
			_, err := newAdapter(t, f).Start(t.Context(), coderSpec(t))
			if err == nil || !strings.Contains(err.Error(), "kagent returned agent") {
				t.Fatalf("Start = %v, want a refusal of the foreign agent", err)
			}
			if f.numCreates() != 0 {
				t.Error("a session was created")
			}
			for _, c := range f.order() {
				if c == "StageHarness" || c == "CreateSession" {
					t.Errorf("calls = %v, want neither StageHarness nor CreateSession", f.order())
				}
			}
		})
	}

	t.Run("foreign agent at re-inspection", func(t *testing.T) {
		t.Parallel()
		f := newFake()
		f.afterGet = func(n int, w *world) {
			if n == 1 { // the next GetAgent is the re-inspection
				w.agentRef = &ResourceReference{Namespace: testNS, Name: "reviewer"}
			}
		}
		_, err := newAdapter(t, f).Start(t.Context(), coderSpec(t))
		if err == nil {
			t.Fatal("Start succeeded")
		}
		if !strings.Contains(err.Error(), "kagent returned agent") {
			t.Errorf("Start = %v, want a foreign agent refusal", err)
		}
		if errors.Is(err, ErrConfigChanged) {
			t.Errorf("Start = %v: refused as a config change, not as a foreign agent", err)
		}
		if f.numCreates() != 1 {
			t.Errorf("creates = %d, want 1", f.numCreates())
		}
		want := []DeleteSessionRequest{{SessionID: "sess-1", Force: true}}
		if diff := cmp.Diff(want, f.deleted()); diff != "" {
			t.Errorf("deletes (-want +got):\n%s", diff)
		}
	})
}

// dropHarness and dropPool remove the served resource, so the lookup finds zero.
func dropHarness(hs []Harness) []Harness {
	var out []Harness
	for _, h := range hs {
		if h.Ref.Name != "coder-harness" {
			out = append(out, h)
		}
	}
	return out
}

func dropPool(ps []WorkerPool) []WorkerPool {
	var out []WorkerPool
	for _, p := range ps {
		if p.Ref.Name != "pool-a" {
			out = append(out, p)
		}
	}
	return out
}

func TestAdapter_RefusesZeroMatchResources(t *testing.T) { // RUN-2, RUN-6, SEC-11
	t.Parallel()
	tests := map[string]func(w *world){
		"harness zero match": func(w *world) { w.harnesses = dropHarness },
		"pool zero match":    func(w *world) { w.pools = dropPool },
	}
	for name, mutate := range tests {
		t.Run(name, func(t *testing.T) {
			t.Parallel()
			f := newFake()
			mutate(&f.w)
			_, err := newAdapter(t, f).Start(t.Context(), coderSpec(t))
			if err == nil || !strings.Contains(err.Error(), "found 0, want 1") {
				t.Fatalf("Start = %v, want a found 0, want 1 refusal", err)
			}
			if f.numCreates() != 0 {
				t.Error("a session was created")
			}
			for _, c := range f.order() {
				if c == "StageHarness" || c == "CreateSession" {
					t.Errorf("calls = %v, want neither StageHarness nor CreateSession", f.order())
				}
			}
		})
	}
}

func TestAdapter_RefusesZeroMatchAtReinspection(t *testing.T) { // RUN-2, RUN-6, SEC-11
	t.Parallel()
	tests := map[string]func(w *world){
		"zero match at re-inspection":      func(w *world) { w.harnesses = dropHarness },
		"pool zero match at re-inspection": func(w *world) { w.pools = dropPool },
	}
	for name, mutate := range tests {
		t.Run(name, func(t *testing.T) {
			t.Parallel()
			f := newFake()
			f.afterGet = func(n int, w *world) {
				if n == 2 { // the re-inspection
					mutate(w)
				}
			}
			_, err := newAdapter(t, f).Start(t.Context(), coderSpec(t))
			if err == nil || !strings.Contains(err.Error(), "found 0, want 1") {
				t.Fatalf("Start = %v, want a found 0, want 1 refusal", err)
			}
			if f.numCreates() != 1 {
				t.Errorf("creates = %d, want 1", f.numCreates())
			}
			want := []DeleteSessionRequest{{SessionID: "sess-1", Force: true}}
			if diff := cmp.Diff(want, f.deleted()); diff != "" {
				t.Errorf("deletes (-want +got):\n%s", diff)
			}
		})
	}
}
