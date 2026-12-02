// Copyright 2026 The Lightsout Authors
// SPDX-License-Identifier: Apache-2.0

package acceptance

import (
	"errors"
	"time"

	"github.com/elliott-davis/lightsout/internal/forge"
	"github.com/elliott-davis/lightsout/internal/holdout"
)

// Errors.
var (
	// ErrCandidateUnavailable is what a [Candidates] returns, wrapped, when no default-branch commit contains every
	// merge, has a verified artifact and serves the switch on. The scheduler waits and asks again.
	ErrCandidateUnavailable = errors.New("acceptance: no candidate is available")
	// ErrBadCandidate says a candidate carries a malformed SHA or digest, or a switch config text that does not parse
	// strictly, does not hash to its digest, or does not name the candidate's SHA and the plan's feature key.
	ErrBadCandidate = errors.New("acceptance: malformed candidate")
	// ErrBadReport says a driver's report does not fit the bound scenarios. Nothing was recorded.
	ErrBadReport = errors.New("acceptance: malformed driver report")
	// ErrDriver says the driver failed. It carries no cause: the driver's error text may hold private content.
	ErrDriver = errors.New("acceptance: driver failed")
	// ErrOutcomeUncertain says a record retry was refused after a transient failure, so an earlier attempt may have
	// committed. The scheduler was woken and reads the outcome from the holdout store.
	ErrOutcomeUncertain = errors.New("acceptance: outcome record is uncertain")
	// ErrJobMismatch says the job does not match the run's grant; nothing was recorded.
	ErrJobMismatch = errors.New("acceptance: the job does not match the run's grant; nothing was recorded")
	// ErrDriverUnavailable says the driver could not run the attempt (infrastructure, panic or deadline); nothing was
	// recorded and the attempt is released.
	ErrDriverUnavailable = errors.New("acceptance: the driver could not run the attempt (infrastructure, panic or deadline); nothing was recorded, the attempt is released")
	// ErrReportDeadline is the cause (see [context.Cause]) the [Runner] sets on the driver context's deadline, so a driver
	// can tell its report deadline from a fence, a shutdown or another deadline.
	ErrReportDeadline = errors.New("acceptance: the attempt's report deadline passed")
	// ErrNotAdmitted says the dispatcher cannot start a run now; no grant was issued.
	ErrNotAdmitted = errors.New("acceptance: the dispatcher cannot start a run now; no grant was issued")
	// ErrCorrupt says an acceptance row disagrees with its own inputs.
	ErrCorrupt = errors.New("acceptance: row does not match its inputs")
)

// Job is what the dispatcher hands the runner for one attempt. It holds public data only.
type Job struct {
	RunID              string
	Attempt            int
	Assignment         string
	Repo               forge.RepoID
	Issue              int
	SwitchKey          string
	CandidateSHA       string
	ArtifactDigest     string
	SwitchConfigDigest string
}

// DriverInput is what the driver gets: the job and the private bindings. It is private and stays inside the
// [Runner], which runs outside the candidate's sandbox.
type DriverInput struct {
	Job Job
	// SwitchConfig is the canonical switch configuration text the holdout store pinned for the run (PIP-3). The driver
	// verifies it against the job and the tree; see [Driver].
	SwitchConfig string
	Bindings     []holdout.Binding
	// Deadline is when the driver's ctx ends (the report deadline less the record margin), on the runner's clock.
	Deadline time.Time
}

// Report is a driver's per-scenario result. There is deliberately no free-text field.
type Report struct {
	Scenarios []ScenarioReport
}

// ScenarioReport is one scenario's result in a [Report].
type ScenarioReport struct {
	ScenarioID string
	Passed     bool
	Symptom    holdout.Symptom
}

// ScenarioResult is one scenario's result in the feature row. It holds public data only.
type ScenarioResult struct {
	ScenarioID string          `json:"scenario"`
	Passed     bool            `json:"passed"`
	Symptom    holdout.Symptom `json:"symptom,omitempty"`
}

// Feedback is what the coder gets for one failed scenario (PIP-15): exactly these four fields.
type Feedback struct {
	// ScenarioID is the public scenario ID.
	ScenarioID string
	// Expected is the approved scenario's Then lines: the expected observable outcome.
	Expected []string
	// Symptom is a fixed text for the symptom, never text from the run.
	Symptom string
	// RunRef is the run ID.
	RunRef string
}

// RepairRequest asks for a repair of a failed feature (WI-31).
type RepairRequest struct {
	Key      string
	Repo     forge.RepoID
	Issue    int
	Feature  string
	Round    int
	RunRef   string
	Failures []Feedback
}

// Page reasons.
const (
	ReasonRepairCap         = "acceptance-repair-cap"
	ReasonRunnerUnavailable = "acceptance-runner-unavailable"
	ReasonMergedWithoutPass = "acceptance-merged-without-pass"
	ReasonLedgerFull        = "acceptance-ledger-full"
	// ReasonSuiteCapped: the holdout suite holds its revision limit, no revision awaits review, and the head cannot
	// run, so only an installation admin's raise moves the feature (PIP-15, INT-9, P6).
	ReasonSuiteCapped     = "acceptance-suite-capped"
	ReasonAdmissionWedged = "acceptance-admission-wedged"
	// ReasonCandidateUnavailable: the feature has waited Config.CandidateWait for a candidate. The page does not block
	// the feature (PIP-15, P6).
	ReasonCandidateUnavailable = "acceptance-candidate-unavailable"
)

// PageDetailAllTimeouts is the [Page.Detail] of a repair-cap page whose every failed scenario, in every run that
// counted toward the cap, was a timeout: a stalled test platform looks like that from the candidate's side, so the
// owner should look at the runners before approving the feature again (PIP-15, P6).
const PageDetailAllTimeouts = "every-failure-a-timeout"

// Page asks the owner's attention (WI-20b). It holds public data only.
type Page struct {
	Key     string
	Repo    forge.RepoID
	Issue   int
	Feature string
	Reason  string
	RunRef  string
	// Detail is a fixed public code that refines Reason, or "". It is never text from a run.
	Detail string
}

// Qualification is whether a feature may be enabled, from what Acceptance recorded (PIP-3).
type Qualification struct {
	Passed bool
	// Reason is a fixed code: "qualified", or why not.
	Reason         string
	RunID          string
	CandidateSHA   string
	PlanRevision   string
	IntentRevision string
}

// Qualification reasons.
const (
	QualQualified     = "qualified"
	QualNotFeature    = "not-a-feature"
	QualNoPlan        = "no-plan"
	QualNotPassed     = "not-passed"
	QualPlanChanged   = "plan-changed"
	QualNotReady      = "plan-not-ready"
	QualIntentChanged = "intent-changed"
	QualRunNotFinal   = "run-not-final"
	// QualIssueClosed: the issue is closed.
	QualIssueClosed = "issue-closed"
	// QualUnverifiedMerge: a pull request of the feature merged without a Verify pass.
	QualUnverifiedMerge = "unverified-merge"
	// QualStaleCandidate: a feature merge with a Verify pass is not in the candidate that passed.
	QualStaleCandidate = "stale-candidate"
)
