// Copyright 2026 The Lightsout Authors
// SPDX-License-Identifier: Apache-2.0

// Package coder starts the coding sessions of the factory: one session per ready pull request of an approved plan, under
// the quota, in a factory-only harness, and records what each session cost when it ends (INT-5, INT-14, AGT-1, SEC-9).
//
// A coder is told how to work by an advisory inner-loop recipe or by the CI fallback. Neither is a gate: the package
// imports innerloop, never the gate, and the boundary test enforces it.
package coder

import (
	"context"
	"crypto/sha256"
	_ "embed" // the coder instructions
	"encoding/hex"
	"errors"
	"fmt"
	"log/slog"
	"slices"
	"strconv"
	"sync"
	"time"

	"golang.org/x/sync/errgroup"

	"github.com/elliott-davis/lightsout/internal/audit"
	"github.com/elliott-davis/lightsout/internal/cost"
	"github.com/elliott-davis/lightsout/internal/forge"
	"github.com/elliott-davis/lightsout/internal/harness"
	"github.com/elliott-davis/lightsout/internal/innerloop"
	"github.com/elliott-davis/lightsout/internal/intake"
	"github.com/elliott-davis/lightsout/internal/quota"
	"github.com/elliott-davis/lightsout/internal/runrecord"
	"github.com/elliott-davis/lightsout/internal/runtime"
	"github.com/elliott-davis/lightsout/internal/specplan"
)

//go:embed instructions/coder.md
var coderInstructions []byte

// Errors. Callers branch on them with errors.Is.
var (
	// ErrNotHandedOff means the feature is not coding ready: its plan does not stand, is not planned, or its current
	// revision has no committed spec (INT-5).
	ErrNotHandedOff = errors.New("coder: the feature is not handed off")
	// ErrUnknownPR means the pull request is not in the plan.
	ErrUnknownPR = errors.New("coder: pull request is not in the plan")
	// ErrNotReady means a dependency of the pull request has not merged, or the pull request already merged (INT-14).
	ErrNotReady = errors.New("coder: pull request is not ready")
	// ErrNotRunning means [Coder.Run] is not serving, or is shutting down.
	ErrNotRunning = errors.New("coder: not running")
	// ErrInvalid means the assignment is malformed.
	ErrInvalid = errors.New("coder: invalid assignment")
)

// Plans reads the plan of a feature.
type Plans interface {
	Plan(ctx context.Context, featureNode string) (intake.PlanView, error)
}

// Merges says which pull requests of the feature merged, by plan ID.
type Merges interface {
	Merged(ctx context.Context, featureNode string) (map[string]bool, error)
}

// Sessions starts a session under the quota. *quota.Scheduler implements it. A request over its team's quota returns an
// error that wraps [quota.ErrQueued], which a caller retries later with the same assignment.
type Sessions interface {
	Start(ctx context.Context, req runtime.StartRequest) (*quota.Running, error)
}

// Recipes tells a coder how to work in a repository. *innerloop.Service implements it.
type Recipes interface {
	ForCoder(ctx context.Context, repo forge.RepoID) (innerloop.Guidance, error)
}

// Usage reads what a session consumed from the trusted meter, outside the sandbox (WI-30).
type Usage interface {
	SessionTotals(ctx context.Context, requestID string) (tokens, gpuSeconds int64, err error)
}

// Meter records what a session cost. *cost.Meter implements it.
type Meter interface {
	RecordSession(ctx context.Context, a cost.Attribution, end cost.SessionEnd) (cost.Recorded, error)
}

// Notifier posts the cost notice of a charge. *notify.Notifier implements it.
type Notifier interface {
	Notify(ctx context.Context, node string, c cost.Charge) error
}

// Deps are the coder's dependencies. All are required.
type Deps struct {
	Plans    Plans
	Merges   Merges
	Sessions Sessions
	Recipes  Recipes
	Usage    Usage
	Meter    Meter
	Notifier Notifier
	Clock    func() time.Time
	Logger   *slog.Logger
}

// Config configures the coder.
type Config struct {
	// Role is the install role the sessions run as. The default is "coder".
	Role string
	// MCPServers are the factory's MCP servers every session is given.
	MCPServers []harness.MCPServer
	// DetachTimeout bounds what must finish after a caller's or Run's context is gone: reading usage, recording the
	// session and posting notices, and the wait for a session that could not be handed over. The default is 30s.
	DetachTimeout time.Duration
}

const (
	defaultRole          = "coder"
	defaultDetachTimeout = 30 * time.Second
)

// Assignment is one pull request of one feature to code, and which try it is.
type Assignment struct {
	// Feature is the issue node ID of the feature.
	Feature string
	// PR is the ID of the pull request in the plan.
	PR string
	// Attempt distinguishes a second session for the same pull request and plan revision. It is part of the request
	// ID, so a retry of the same attempt is the same request.
	Attempt int
}

// Started is a session that was started and handed to its owner.
type Started struct {
	RequestID string
	Branch    string
	Session   runtime.SessionID
	// PlanRevision is the plan revision the session started from. The caller that binds the pull request the session
	// opens passes it to [intake.Service.BindPullRequest], so a replan in between cannot attach the work to the new plan.
	PlanRevision string
}

// job is a session the coder owns the accounting of.
type job struct {
	run       *quota.Running
	requestID string
	attr      cost.Attribution
	node      string
	started   time.Time
}

// Coder starts coding sessions. It is safe for concurrent use.
type Coder struct {
	d   Deps
	cfg Config

	mu       sync.Mutex
	idle     *sync.Cond // signalled when inFlight drops
	ran      bool
	running  bool
	closed   chan struct{}
	inFlight int
	adopt    chan job // unbuffered: a send completes only when the owner took the job
}

// New returns a coder.
func New(d Deps, cfg Config) (*Coder, error) {
	switch {
	case d.Plans == nil || d.Merges == nil || d.Sessions == nil || d.Recipes == nil:
		return nil, errors.New("new coder: nil plans, merges, sessions or recipes")
	case d.Usage == nil || d.Meter == nil || d.Notifier == nil:
		return nil, errors.New("new coder: nil usage, meter or notifier")
	case d.Clock == nil:
		return nil, errors.New("new coder: nil clock")
	case d.Logger == nil:
		return nil, errors.New("new coder: nil logger")
	case cfg.DetachTimeout < 0:
		return nil, errors.New("new coder: negative detach timeout")
	}
	if cfg.Role == "" {
		cfg.Role = defaultRole
	}
	if cfg.DetachTimeout == 0 {
		cfg.DetachTimeout = defaultDetachTimeout
	}
	cfg.MCPServers = slices.Clone(cfg.MCPServers)
	c := &Coder{d: d, cfg: cfg, closed: make(chan struct{}), adopt: make(chan job)}
	c.idle = sync.NewCond(&c.mu)
	return c, nil
}

// requestID is the request ID of an assignment: stable for the same feature, pull request, plan revision and attempt.
func requestID(a Assignment, revision string) string {
	h := sha256.New()
	for _, part := range []string{a.Feature, a.PR, revision, strconv.Itoa(a.Attempt)} {
		h.Write([]byte(part))
		h.Write([]byte{0})
	}
	return "coder." + hex.EncodeToString(h.Sum(nil))[:32]
}

func validLine(s string, limit int) bool {
	if s == "" || len(s) > limit {
		return false
	}
	for i := range len(s) {
		if s[i] < 0x20 || s[i] == 0x7f {
			return false
		}
	}
	return true
}

// StartPR starts the coding session of one pull request of the plan of a feature. It refuses, before it takes a quota
// slot or touches the runtime, a feature whose current plan revision has no committed spec ([ErrNotHandedOff], INT-5),
// a pull request that is not in the plan ([ErrUnknownPR]) and one whose dependencies have not all merged
// ([ErrNotReady], INT-14). The session starts only through [Sessions], so the quota, the halt fence and the audit
// apply. StartPR needs [Coder.Run] to be serving: it returns [ErrNotRunning] otherwise.
func (c *Coder) StartPR(ctx context.Context, a Assignment) (Started, error) {
	if !validLine(a.Feature, 256) || !validLine(a.PR, 64) || a.Attempt < 0 {
		return Started{}, fmt.Errorf("start pull request: %w", ErrInvalid)
	}
	c.mu.Lock()
	if !c.running {
		c.mu.Unlock()
		return Started{}, ErrNotRunning
	}
	c.inFlight++
	c.mu.Unlock()
	defer func() {
		c.mu.Lock()
		c.inFlight--
		c.idle.Broadcast()
		c.mu.Unlock()
	}()

	view, err := c.d.Plans.Plan(ctx, a.Feature)
	if err != nil {
		return Started{}, fmt.Errorf("start pull request: read plan: %w", err)
	}
	if !view.CodingReady() {
		return Started{}, fmt.Errorf("start pull request: %w", ErrNotHandedOff)
	}
	pr := view.Plan.PR(a.PR)
	if pr == nil {
		return Started{}, fmt.Errorf("start pull request: %w", ErrUnknownPR)
	}
	merged, err := c.d.Merges.Merged(ctx, a.Feature)
	if err != nil {
		return Started{}, fmt.Errorf("start pull request: read merges: %w", err)
	}
	if !slices.Contains(specplan.Ready(view.Plan, merged), a.PR) {
		return Started{}, fmt.Errorf("start pull request: %w", ErrNotReady)
	}
	guidance, err := c.d.Recipes.ForCoder(ctx, view.Repo)
	if err != nil {
		return Started{}, fmt.Errorf("start pull request: read inner-loop guidance: %w", err)
	}
	branch := specplan.BranchName(view.Key, a.PR)
	task := harness.Task{
		Instructions: slices.Clone(coderInstructions),
		Prompt:       []byte(renderPRPrompt(promptInput{PR: pr, Branch: branch, Revision: view.Revision, Spec: *view.Committed, Guidance: guidance})),
		MCPServers:   slices.Clone(c.cfg.MCPServers),
		Source:       &harness.Source{Repo: string(view.Repo), Ref: view.Committed.Ref, SHA: view.Committed.SHA, Branch: branch},
	}
	rid := requestID(a, view.Revision)
	run, err := c.d.Sessions.Start(ctx, runtime.StartRequest{
		RequestID: rid, Role: c.cfg.Role, Task: &task,
		Subject: audit.Subject{Kind: audit.SubjectIssue, Repo: string(view.Repo), ID: a.Feature},
	})
	if err != nil {
		return Started{}, fmt.Errorf("start pull request: %w", err)
	}
	j := job{
		run: run, requestID: rid, node: a.Feature, started: c.d.Clock(),
		attr: cost.Attribution{Repo: view.Repo, Feature: a.Feature, PlanRevision: view.Revision, Role: c.cfg.Role},
	}
	out := Started{RequestID: rid, Branch: branch, Session: run.ID(), PlanRevision: view.Revision}
	select {
	case c.adopt <- j:
		return out, nil
	case <-c.closed:
	}
	// Run is shutting down and nobody took the session. Stop it, wait for the scheduler to confirm, and do the
	// accounting here, so the session is not left unrecorded.
	run.Stop()
	dctx, cancel := context.WithTimeout(context.WithoutCancel(ctx), c.cfg.DetachTimeout)
	defer cancel()
	select {
	case <-run.Done():
		// finish has already logged an accounting failure, so it is not returned or logged again here.
		_ = c.finish(dctx, j)
	case <-dctx.Done():
		c.d.Logger.ErrorContext(ctx, "coder_handoff_wait_expired", "request_id", rid)
	}
	return Started{}, ErrNotRunning
}

// Run serves until ctx is done: it takes the sessions StartPR starts, waits for each to end and then records its usage
// and posts the notices of its charges. It then waits for every StartPR in flight and for every session it took. A
// second call is an error.
//
// Run waits for the sessions to end, and a session ends when the [quota.Scheduler] that owns it stops it, so Run must
// share its context with the scheduler's Run: cancel both together. A coder whose scheduler keeps running after the coder's
// context is done blocks until its sessions end.
func (c *Coder) Run(ctx context.Context) error {
	c.mu.Lock()
	if c.ran {
		c.mu.Unlock()
		return errors.New("coder: Run was already called")
	}
	c.ran, c.running = true, true
	c.mu.Unlock()

	var g errgroup.Group
	quit := make(chan struct{})
	g.Go(func() error {
		for {
			select {
			case j := <-c.adopt:
				g.Go(func() error {
					// The accounting is logged once inside finish; it never fails the group, so one bad session
					// cannot stop the others from being recorded.
					_ = c.finish(context.WithoutCancel(ctx), j)
					return nil
				})
			case <-quit:
				return nil
			}
		}
	})
	<-ctx.Done()
	c.mu.Lock()
	c.running = false
	close(c.closed)
	for c.inFlight > 0 {
		c.idle.Wait()
	}
	c.mu.Unlock()
	close(quit)
	if err := g.Wait(); err != nil {
		return fmt.Errorf("coder: %w", err)
	}
	return nil
}

// finish waits for the session to end and then does its accounting on a detached, bounded context. Whatever fails is
// joined and logged once.
func (c *Coder) finish(ctx context.Context, j job) error {
	<-j.run.Done()
	dctx, cancel := context.WithTimeout(context.WithoutCancel(ctx), c.cfg.DetachTimeout)
	defer cancel()
	outcome := runrecord.OutcomeSucceeded
	if j.run.Err() != nil {
		outcome = runrecord.OutcomeFailed
	}
	var errs []error
	tokens, gpu, uerr := c.d.Usage.SessionTotals(dctx, j.requestID)
	if uerr != nil {
		// Without the totals a record would be zero, and the first record of a request wins: skip it.
		errs = append(errs, fmt.Errorf("read session usage: %w", uerr))
	} else {
		rec, rerr := c.d.Meter.RecordSession(dctx, j.attr, cost.SessionEnd{RequestID: j.requestID, Outcome: outcome, Tokens: tokens, GPUSeconds: gpu})
		if rerr != nil {
			errs = append(errs, fmt.Errorf("record session: %w", rerr))
		}
		for _, ch := range rec.Charges {
			if nerr := c.d.Notifier.Notify(dctx, j.node, ch); nerr != nil {
				errs = append(errs, fmt.Errorf("notify: %w", nerr))
			}
		}
	}
	err := errors.Join(errs...)
	if err != nil {
		c.d.Logger.ErrorContext(dctx, "coder_session_accounting_failed",
			"request_id", j.requestID, "outcome", string(outcome), "errors", len(errs), "error", err.Error())
	} else {
		c.d.Logger.InfoContext(dctx, "coder_session_recorded",
			"request_id", j.requestID, "outcome", string(outcome), "duration_ms", c.d.Clock().Sub(j.started).Milliseconds())
	}
	return err
}
