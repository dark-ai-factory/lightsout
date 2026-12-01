// Copyright 2026 The Lightsout Authors
// SPDX-License-Identifier: Apache-2.0

package acceptance

import (
	"context"
	"errors"
	"time"

	"github.com/elliott-davis/lightsout/internal/forge"
	"github.com/elliott-davis/lightsout/internal/holdout"
	"github.com/elliott-davis/lightsout/internal/intake"
	"github.com/elliott-davis/lightsout/internal/loop"
	"github.com/elliott-davis/lightsout/internal/store"
	"github.com/elliott-davis/lightsout/internal/verify"
)

// Plans reads the plan of a feature. *intake.Service is one.
type Plans interface {
	Plan(ctx context.Context, featureNode string) (intake.PlanView, error)
}

// Intents reports an issue's live scenario intent: the rule intake applies to Handoff, IssueGrant and Open. *intake.Service is one.
type Intents interface {
	Current(ctx context.Context, suite holdout.SuiteID) (holdout.IntentState, error)
}

// Merges reads what verify recorded of a merged pull request. *verify.Verifier is one.
type Merges interface {
	MergedPullRequest(ctx context.Context, repo forge.RepoID, number int) (verify.MergeRecord, bool, error)
}

// Holdouts is the part of the holdout store the scheduler calls. *holdout.Store is one.
type Holdouts interface {
	Status(ctx context.Context, cred holdout.Credential, suite holdout.SuiteID) (holdout.SuiteStatus, error)
	IssueGrant(ctx context.Context, cred holdout.Credential, rr holdout.RunRecord) (holdout.Grant, error)
	RunResult(ctx context.Context, cred holdout.Credential, runID string) (holdout.RunResult, error)
	SettleRun(ctx context.Context, cred holdout.Credential, runID string) (holdout.RunResult, error)
}

// Credentials issues the scheduler's credential for a repository.
type Credentials interface {
	SchedulerCredential(ctx context.Context, repo forge.RepoID) (holdout.Credential, error)
}

// RunnerCredentials issues the credential of one runner assignment. Each credential's Session must be unique to its
// assignment: the holdout store refuses a session that opened an earlier attempt of the run, so a session shared
// across attempts would stop a retry from opening (WI-24b).
type RunnerCredentials interface {
	RunnerCredential(ctx context.Context, repo forge.RepoID, assignment string) (holdout.Credential, error)
}

// CandidateRequest says what a candidate must contain.
type CandidateRequest struct {
	Repo forge.RepoID
	// Contains are the merged commits the candidate must contain, sorted.
	Contains  []string
	SwitchKey string
}

// Candidate is the exact build to run Acceptance against.
type Candidate struct {
	SHA            string
	ArtifactDigest string
	// SwitchConfigDigest must equal [SwitchConfigDigest] of SwitchConfig. The scheduler refuses a candidate whose
	// text does not hash to it, or whose text does not parse, name SHA and serve the request's SwitchKey.
	SwitchConfigDigest string
	// SwitchConfig is the canonical switch configuration text ([SwitchConfig.Canonical]). The holdout store persists it
	// with the run (PIP-3).
	SwitchConfig string
}

// PassObservation says a feature's acceptance passed for good: the run is final, for the current plan and intent,
// with no repair left to merge. It carries public pins only.
type PassObservation struct {
	Repo   forge.RepoID
	Node   string
	Number int
	RunID  string
	// CandidateSHA is the commit the run passed on.
	CandidateSHA   string
	PlanRevision   string
	IntentRevision string
}

// ErrObserverDeferred is wrapped by a [PassObserver] error that means "not now, try again": the pass is not
// committed, the loop defers the re-read without counting an attempt, and the next re-read commits the pass without
// repeating its effects (WI-26).
var ErrObserverDeferred = errors.New("acceptance: pass observer deferred")

// PassObserver is told of a pass inside the transaction that records it, so what it keeps cannot disagree with the
// feature row (PIP-3, PIP-11). It must do no external I/O and must be idempotent by (Node, RunID): a pass whose
// transaction fails is observed again. An error rolls the transaction back.
type PassObserver interface {
	FeaturePassed(ctx context.Context, tx store.Txn, p PassObservation) error
}

// Candidates picks the candidate. Contract: SHA is a default-branch commit that contains every commit in Contains,
// with a verified artifact and the switch served on; prefer the earliest such commit. When there is none it returns an
// error wrapping [ErrCandidateUnavailable]. The scheduler validates what it returns.
type Candidates interface {
	Candidate(ctx context.Context, req CandidateRequest) (Candidate, error)
}

// Dispatcher starts a runner for a job. It must be idempotent by (RunID, Attempt): the scheduler dispatches an
// unopened current attempt again on every pass, because a queue does not survive a fence, the end of the pool's run
// or a restart (PIP-15, P6). The production dispatcher is a halt.Fencer (WI-24c).
type Dispatcher interface {
	Dispatch(ctx context.Context, job Job) error
}

// Admission says whether a run could start now. A nil error means a job dispatched now would start promptly, and the
// caller owns one reservation: it must call release exactly once when its pass ends, whatever the outcome, and
// Dispatch does not consume it. release is idempotent and safe after a fence or the reservation's TTL, which is only a
// backstop for a crashed caller. Any error means do not issue a grant (P6), and there is nothing to release. The
// scheduler asks before it issues a grant, so a grant never waits for a free runner and expires unopened, and
// concurrent admissions cannot oversubscribe the runners.
type Admission interface {
	Admit(ctx context.Context) (release func(), err error)
}

// Repairs asks for a repair of a failed feature. It must be idempotent by Key.
type Repairs interface {
	RequestRepair(ctx context.Context, req RepairRequest) error
}

// Pager pages the owner. It must be idempotent by Key.
type Pager interface {
	Page(ctx context.Context, p Page) error
}

// Halt reads the halt state. *halt.Gate is one.
type Halt interface {
	HaltedNow(ctx context.Context) (bool, error)
}

// HaltState reads the halt state with a revision. *halt.Gate is one. The revision changes on every halt or resume
// transition, so a pass that read one revision when it granted an attempt and another later knows a halt overlapped
// the attempt, even a halt that was lifted again (PIP-15, SEC-6).
type HaltState interface {
	StateNow(ctx context.Context) (halted bool, revision string, err error)
}

// Forge is what the scheduler reads from and writes to the forge: the feature issue, its receipts and its label.
type Forge interface {
	GetIssue(ctx context.Context, repo forge.RepoID, number int) (forge.Issue, error)
	// GetRepo names the old repository in the transferred receipt.
	GetRepo(ctx context.Context, repo forge.RepoID) (forge.Repo, error)
	ListComments(ctx context.Context, repo forge.RepoID, issue int) ([]forge.Comment, error)
	CreateComment(ctx context.Context, repo forge.RepoID, issue int, body string) (forge.Comment, error)
	AddLabels(ctx context.Context, repo forge.RepoID, number int, labels ...string) error
	RemoveLabel(ctx context.Context, repo forge.RepoID, number int, label string) error
}

// RunnerHealth is the scheduler's evidence that the runner works again after a runner-unavailable block (PIP-15, P6).
// RecordedSince says whether a job that started after since ran to a recorded outcome: a job that started before since
// is not evidence, even if it finished later. A *dispatch.Pool is one. Its clock must be the same source as the holdout
// store's, because since is a holdout ReleasedAt, ReportBy or ExpiresAt. An error is returned by the scheduler and
// nothing is written.
type RunnerHealth interface {
	RecordedSince(ctx context.Context, since time.Time) (bool, error)
}

// RepoSource lists the repositories the installation manages. A *loop.StaticScope is one.
type RepoSource interface {
	Repositories() []string
}

// RunnerStore is the part of the holdout store the runner calls. *holdout.Store is one. The runner opens through
// OpenPinned so the store refuses a job that is not the grant, and ends the attempt early, before it is opened.
// RecordOutcome may return [holdout.ErrHalted]: the store saw a halt (or could not read the halt state) in the write's
// transaction and recorded nothing (SEC-6). An attempt the runner will record nothing for is ended with
// ReleaseAttempt, so it stops holding the run, the successor's approval and the time to page (PIP-15, P6).
type RunnerStore interface {
	OpenPinned(ctx context.Context, cred holdout.Credential, runID string, attempt int, want holdout.JobPins) (*holdout.Reader, error)
	RecordOutcome(ctx context.Context, cred holdout.Credential, runID string, attempt int, out holdout.Outcome) error
	ReleaseAttempt(ctx context.Context, cred holdout.Credential, runID string, attempt int, cause holdout.ReleaseCause) error
}

// Driver runs the private tests for one attempt against the candidate and reports a verdict per scenario. It runs
// outside the candidate's sandbox and sees private bindings and files through rd. A report holds scenario IDs, pass
// flags and symptoms only; an error is never echoed (it may hold private text).
//
// Job.SwitchKey is pinned by the holdout store, like every other job field, and DriverInput.SwitchConfig is the
// store's pinned canonical text. A Driver must check that text against the job: its digest must equal
// Job.SwitchConfigDigest, and it must parse with Job.CandidateSHA and Job.SwitchKey. It must then re-derive the
// configuration from the tree at the pinned SHA and require the same bytes, so what it serves is what the tree defines.
// On any mismatch, or for a switch that cannot be served on, it returns [ErrJobMismatch].
//
// The error contract: a report's per-scenario symptoms are the candidate's failures. [ErrDriverUnavailable],
// [ErrJobMismatch], [ErrBadReport] (a report the driver itself found malformed, such as a scenario outside its
// layer), a panic, an error returned after the deadline, a halt and a cancellation all record nothing, and the runner releases the
// attempt so the scheduler need not wait for its deadline. Any other error
// records every scenario as "unexpected-error"; that path exists for drivers that cannot classify a failure, and the
// production driver always classifies.
//
// The ctx ends with cause [ErrReportDeadline] at in.Deadline. A nil-error report is the candidate's verdict and is
// recorded even after the driver's deadline; the holdout store refuses it as "late" past ReportBy. A driver error
// after the deadline records nothing (unavailable), unless it is [ErrBadReport] or [ErrJobMismatch], which keep their
// own result and also record nothing.
//
// A non-nil [Cleanup] may come with any error. The runner calls it exactly once, after the outcome was recorded or the
// attempt released and the scheduler woken, on a context detached from the job's. Cleanup must honor ctx and bound
// itself: one that does not holds a pool worker until restart (WI-24ce). A driver may return a nil Cleanup.
type Driver interface {
	Run(ctx context.Context, in DriverInput, rd *holdout.Reader) (Report, Cleanup, error)
}

// Cleanup frees what a driver held for an attempt, such as its environment. See [Driver].
type Cleanup func(ctx context.Context)

// Waker wakes the scheduler after an outcome was recorded.
type Waker interface {
	Wake(ctx context.Context, repo forge.RepoID, issue int) error
}

// StoreWaker wakes the acceptance subject of an issue in the store, in one transaction.
type StoreWaker struct {
	Store store.Store
	Forge string
}

// Wake asks for a re-read of the issue's acceptance.
func (w StoreWaker) Wake(ctx context.Context, repo forge.RepoID, issue int) error {
	return w.Store.Tx(ctx, func(ctx context.Context, tx store.Txn) error {
		return loop.WantReread(ctx, tx, loop.AcceptanceSubject(w.Forge, repo, issue))
	})
}
