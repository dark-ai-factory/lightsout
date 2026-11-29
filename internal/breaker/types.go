// Copyright 2026 The Lightsout Authors
// SPDX-License-Identifier: Apache-2.0

package breaker

import (
	"context"
	"errors"
	"fmt"
	"math"
	"time"

	"github.com/elliott-davis/lightsout/internal/audit"
	"github.com/elliott-davis/lightsout/internal/contract"
	"github.com/elliott-davis/lightsout/internal/cost"
	"github.com/elliott-davis/lightsout/internal/forge"
	"github.com/elliott-davis/lightsout/internal/gate"
	"github.com/elliott-davis/lightsout/internal/install"
	"github.com/elliott-davis/lightsout/internal/intake"
	"github.com/elliott-davis/lightsout/internal/runrecord"
)

// Errors.
var (
	// ErrTripped means the change's breaker has tripped. It is wrapped by [TrippedError].
	ErrTripped = errors.New("breaker: change tripped")
	// ErrInvalid is wrapped by every input validation failure.
	ErrInvalid = errors.New("breaker: invalid input")
	// ErrNotBound means the change is not bound to its pull request in the feature's plan.
	ErrNotBound = errors.New("breaker: change is not bound to the plan")
	// ErrCorrupt means a stored breaker row does not decode. Nothing acts on it.
	ErrCorrupt = errors.New("breaker: corrupt state")
	// ErrStateFull means the state would outgrow its bounds (a payload over 1 MiB).
	ErrStateFull = errors.New("breaker: state full")
)

// Change names the change a breaker guards.
type Change struct {
	Repo forge.RepoID
	// Node is the pull request's node ID. It is the audit subject ID.
	Node   string
	Number int
	// Feature is the node ID of the feature issue.
	Feature string
	// PlanPR is the plan's pull request ID (intake Binding.PR).
	PlanPR string
}

const (
	maxNodeBytes   = 256
	maxPlanPRBytes = 64
	maxRepoBytes   = 256
)

// Validate checks the change. The error wraps [ErrInvalid].
func (c Change) Validate() error {
	switch {
	case c.Repo == "" || len(c.Repo) > maxRepoBytes || !printable(string(c.Repo), true):
		return fmt.Errorf("%w: repo", ErrInvalid)
	case c.Node == "" || len(c.Node) > maxNodeBytes || !printable(c.Node, false):
		return fmt.Errorf("%w: node", ErrInvalid)
	case c.Feature == "" || len(c.Feature) > maxNodeBytes || !printable(c.Feature, false):
		return fmt.Errorf("%w: feature", ErrInvalid)
	case c.PlanPR == "" || len(c.PlanPR) > maxPlanPRBytes || !printable(c.PlanPR, false):
		return fmt.Errorf("%w: plan pull request", ErrInvalid)
	case c.Number < 1 || c.Number > math.MaxInt32:
		return fmt.Errorf("%w: number %d", ErrInvalid, c.Number)
	}
	return nil
}

// printable reports whether s is printable ASCII, with spaces only if allowSpace.
func printable(s string, allowSpace bool) bool {
	for i := range len(s) {
		c := s[i]
		if c > 0x7e || c < 0x20 || c == ' ' && !allowSpace {
			return false
		}
	}
	return true
}

// Observation is a gate decision for a change.
type Observation struct {
	Change
	Gate gate.Decision
	// HeadSeq orders the change's heads. It is a per-change monotonic head generation, at least 1, that the caller
	// raises on every head change, including a force-push back to an earlier commit. The breaker cannot tell a
	// force-push back to a seen commit from a stale decision without it. It must advance only when the change's head
	// changes, including a force-push back to an earlier commit: a dedicated head-generation counter, never a general
	// row version such as the Verify PR row, which is rewritten on approvals, member updates and check publishing.
	HeadSeq uint64
}

// Reason says why a change tripped. The order of the constants is the precedence order.
type Reason string

// Reasons.
const (
	ReasonSameGate   Reason = "same-gate-failures"
	ReasonNoProgress Reason = "no-progress"
	// ReasonCapacity says the state ran out of room for failure evidence. The breaker never drops evidence, so it trips.
	ReasonCapacity Reason = "state-capacity"
	ReasonSpend    Reason = "spend-over-estimate"
)

func (r Reason) known() bool {
	return r == ReasonSameGate || r == ReasonNoProgress || r == ReasonCapacity || r == ReasonSpend
}

// Limits are the install's breaker settings.
type Limits struct {
	SameGateFailures        int // N, COST-4
	NoProgressIterations    int // K, COST-7
	SpendOverEstimateFactor int // F, COST-7
}

// LimitsFrom takes the breaker limits from the install timers.
func LimitsFrom(t install.Timers) Limits {
	return Limits{
		SameGateFailures:        t.SameGateFailures,
		NoProgressIterations:    t.NoProgressIterations,
		SpendOverEstimateFactor: t.SpendOverEstimateFactor,
	}
}

func (l Limits) valid() bool {
	return l.SameGateFailures >= 1 && l.NoProgressIterations >= 1 && l.SpendOverEstimateFactor >= 1
}

// Trip says why and when a change tripped.
type Trip struct {
	// Reasons are every reason that held when it tripped, in precedence order. The first is the primary reason.
	Reasons []Reason
	At      time.Time
	// Head is the head the change was on.
	Head string
	// Gate is the failing gate of a same-gate trip.
	Gate *contract.GateKey
	// Count and Limit are the primary reason's count and its limit.
	Count, Limit int
	// Over are the dimensions past the factor, for a spend trip.
	Over         []cost.Dimension
	PlanRevision string
	Factor       int
}

// GateStatus is what the breaker knows of one mandatory gate.
type GateStatus struct {
	Key    contract.GateKey
	Passed bool
	// Streak is the number of distinct failed executions counted since the last effective pass.
	Streak int
	Flakes int
}

// Status is a copy of a change's breaker state. The zero state of a change is its zero Status.
type Status struct {
	Change
	Iterations int
	NoProgress int
	Gates      []GateStatus
	Trip       *Trip
	// Stopped says the change's agent work was stopped. Escalated says the owner was paged.
	Stopped, Escalated bool
}

// Tripped reports whether the breaker has tripped.
func (s Status) Tripped() bool { return s.Trip != nil }

// TrippedError is returned by [Breaker.Allow] for a tripped change. It wraps [ErrTripped].
type TrippedError struct{ Status Status }

// Error implements error.
func (e *TrippedError) Error() string {
	reason := Reason("")
	if e.Status.Trip != nil && len(e.Status.Trip.Reasons) > 0 {
		reason = e.Status.Trip.Reasons[0]
	}
	return fmt.Sprintf("%s: %s#%d (%s)", ErrTripped.Error(), e.Status.Repo, e.Status.Number, reason)
}

// Unwrap returns [ErrTripped].
func (e *TrippedError) Unwrap() error { return ErrTripped }

// Page asks the owner to look at a tripped change. A [Pager] must deliver it at most once per Key.
type Page struct {
	Key     string
	Repo    forge.RepoID
	Change  string
	Feature string
	PR      int
	Reason  Reason
}

// StopRequest asks for the change's agent work to stop. A [Stopper] must act at most once per Key.
type StopRequest struct {
	Key     string
	Subject audit.Subject
	Reason  Reason
}

// InstallSource returns the current install config. It is read on every call, never cached.
type InstallSource interface {
	Current(ctx context.Context) (*install.Config, error)
}

// Plans reads the plan of a feature. *intake.Service is one.
type Plans interface {
	Plan(ctx context.Context, featureNode string) (intake.PlanView, error)
}

// Spend totals a feature's spend, failed attempts included. *cost.Meter is one.
type Spend interface {
	Feature(ctx context.Context, node string) (runrecord.Totals, error)
}

// Halt reads the halt state. *halt.Gate is one.
type Halt interface {
	HaltedNow(ctx context.Context) (bool, error)
}

// Pager pages the owner. It must be idempotent by Key.
type Pager interface {
	Page(ctx context.Context, p Page) error
}

// Stopper stops a change's agent work, for example by cancelling its sessions and refusing new ones. It must be
// idempotent by Key.
type Stopper interface {
	StopChange(ctx context.Context, req StopRequest) error
}
