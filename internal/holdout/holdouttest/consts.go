// Copyright 2026 The Lightsout Authors
// SPDX-License-Identifier: Apache-2.0

package holdouttest

import "github.com/elliott-davis/lightsout/internal/holdout"

// Credentials the scenarios present, keyed to the workloads in env.go.
const (
	credRunnerA          = "runner-a"
	credRunnerB          = "runner-b"
	credRunnerOther      = "runner-o"
	credReviewer         = "reviewer"
	credReviewer8        = "reviewer-8"
	credScheduler        = "scheduler"
	credQE8              = "qe-8"
	credQESibling        = "qe-sibling"
	credQEOther          = "qe-other"
	credQE2              = "qe2"
	credCoder            = "coder"
	credPRReviewer       = "pr-review"
	credHuman            = "human"
	credSpec             = "spec"
	credRevSameSession   = "rev-sameS"
	credRevSamePrincipal = "rev-sameP"
	credUnknown          = "unknown-credential"
	credRevOther         = "rev-other"
	credSchedOther       = "sched-other"

	// Workloads whose repo or template version cannot be named in an audit record, so they are unverified.
	credQEBadRepo        = "qe-b-r"
	credReviewerBadRepo  = "reviewer-bad-repo"
	credSchedulerBadRepo = "scheduler-bad-repo"
	credQEBadTemplate    = "qe-b-t"
)

// Principals and sessions of the workloads.
const (
	principalRunner   = "runner"
	principalQE       = "qe-agent"
	principalReviewer = "rev-agent"
	principalSched    = "sched"
	sessionRev        = "s-rev"
	sessionR1         = "s-r1"
	sessionQE         = "s-qe"
	sessionSched      = "s-sch"
)

// Runs, assignments and scenario bindings.
const (
	run1   = "run-1"
	run2   = "run-2"
	asg1   = "asg-1"
	asg2   = "asg-2"
	sc1    = "SC-1"
	sc2    = "SC-2"
	caseA  = "case-a"
	caseA2 = "case-a2"
	caseB  = "case-b"
)

// Layers the bundles bind.
const (
	layerGoIntegration = "go-integration"
	layerCypress       = "cypress"
)

// Audit outcomes, targets and the refusal reasons the Store records.
const (
	outcomeDenied     = "denied"
	targetSettleRun   = "settle-run"
	targetRunResult   = "run-result"
	reasonSession     = "session"
	reasonUnusable    = "unusable"
	reasonUnknown     = "unknown"
	reasonReused      = "reused"
	reasonRetry       = "retry"
	reasonReleased    = "released"
	reasonPins        = "pins"
	reasonPending     = "pending"
	reasonHalted      = "halted"
	reasonFenced      = "fenced"
	reasonExpired     = "expired"
	reasonAssignment  = "assignment"
	reasonLate        = "late"
	reasonHaltUnknown = "halt-unknown"
	reasonError       = "error"
	reasonAudit       = "audit"
)

// Scenario text.
const (
	nameUnknownRun       = "unknown run"
	namePlainError       = "plain error"
	namePass             = "pass"
	correctionReason     = "fix"
	reasonInvalid        = "invalid"
	reasonAssertionWrong = "assertion was wrong"
	callOpenPinned       = "OpenPinned"
	callOpen             = "Open"
	okFile               = "ok.go"
	publicFile           = "a.go"
	shortNameLong        = "tests/LONGNA~2.go"
	shortNameGit         = "GIT~1/config"
	shortNameTest        = "v~2_test.go"
)

// Roles the verifier maps to workloads outside the holdout roles.
const (
	roleCoder     = "coder"
	principalSpec = "spec"
	roleHuman     = "human"
)

// LayerCaps returns the scenario caps per layer the scenarios use, for a [holdout.Config]: every layer a test binds
// may take up to [holdout.MaxScenarios] scenarios (PIP-15).
func LayerCaps() holdout.LayerCaps {
	return holdout.LayerCaps{"go": holdout.MaxScenarios, layerGoIntegration: holdout.MaxScenarios, layerCypress: holdout.MaxScenarios}
}
