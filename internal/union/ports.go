// Copyright 2026 The Lightsout Authors
// SPDX-License-Identifier: Apache-2.0

package union

import (
	"context"
	"errors"
	"time"

	"github.com/elliott-davis/lightsout/internal/acceptance"
	"github.com/elliott-davis/lightsout/internal/candidate"
	"github.com/elliott-davis/lightsout/internal/contract"
	"github.com/elliott-davis/lightsout/internal/cost"
	"github.com/elliott-davis/lightsout/internal/forge"
	"github.com/elliott-davis/lightsout/internal/intake"
	"github.com/elliott-davis/lightsout/internal/runrecord"
	"github.com/elliott-davis/lightsout/internal/verify"
)

// ErrCandidateUnavailable is what [Candidates] wraps when no commit fits. The scheduler waits and asks again.
var ErrCandidateUnavailable = errors.New("union: no candidate is available")

// Accepted reads a feature's qualification from Acceptance. *acceptance.Service is one.
type Accepted interface {
	Qualification(ctx context.Context, repo forge.RepoID, number int) (acceptance.Qualification, error)
}

// Plans reads a feature's plan, for its switch key. *intake.Service is one.
type Plans interface {
	Plan(ctx context.Context, featureNode string) (intake.PlanView, error)
}

// Merges reads what Verify recorded of a merged pull request: its own merge record, the pull request's node ID and the
// stored non-switchable record of the merged candidate, never caller text. *verify.Verifier is one.
type Merges interface {
	MergedChange(ctx context.Context, repo forge.RepoID, number int) (verify.MergedChange, bool, error)
}

// CandidateRequest says what a train candidate must contain.
type CandidateRequest struct {
	Repo forge.RepoID
	// Contains are the commits the candidate must contain, sorted and distinct.
	Contains []string
	// At, when set, pins the candidate: its SHA must equal At. Recovery probes the build of one commit with it
	// (REC-2).
	At string
	// Excludes are commits the candidate must not contain, sorted and distinct. The source-revision recovery asks for a
	// build without the change that broke the release defaults (REC-2). The scheduler proves the answer is the failed
	// candidate or an ancestor of it.
	Excludes []string
}

// Candidate is the build a train tests.
type Candidate struct {
	SHA            string
	ArtifactDigest string
}

// Candidates picks the train candidate. Contract: SHA is the newest default-branch commit that contains every commit
// in Contains, none of Excludes, equals At when At is set, and has a customer CI artifact. With none it returns an
// error wrapping [ErrCandidateUnavailable]. The scheduler validates what it returns and proves it itself: it checks At
// by equality, and Contains and Excludes with [Ancestry.Contains]; for a source revision it also proves the candidate is the failed
// candidate or an ancestor of it. A candidate that fails either check is never used.
type Candidates interface {
	TrainCandidate(ctx context.Context, req CandidateRequest) (Candidate, error)
}

// Ancestry answers git ancestry questions of the default branch.
type Ancestry interface {
	// Contains reports whether descendant contains ancestor: ancestor is descendant or one of its ancestors.
	Contains(ctx context.Context, repo forge.RepoID, ancestor, descendant string) (bool, error)
}

// PolicyView is the Union policy of the repository at the revisions it was read at.
type PolicyView struct {
	Revision        string
	InstallRevision string
	Effective       *contract.Effective
}

// Policies reads the Union policy. Contract: the ACTIVE trusted revision (the repository's [store.KindRepo] row,
// through activation) together with [contract.Policy.UnionEffective]. Never the tree of the candidate: a change
// under test must not choose the gates it is judged by (CON-2).
type Policies interface {
	UnionPolicy(ctx context.Context, repo forge.RepoID) (PolicyView, error)
}

// Cadence reads the repository's train interval (PIP-11). [contract.Policy.TrainCadence] is the source. The interval
// comes from the ACTIVE trusted revision's policy, the same revision as [Policies], and never from the candidate's
// tree: a change under test must not choose how often it is tested (CON-2).
type Cadence interface {
	TrainCadence(ctx context.Context, repo forge.RepoID) (time.Duration, error)
}

// Job is one attempt of one Union gate for one manifest of a train. Key identifies it: a dispatcher must be
// idempotent by Key, because a scheduler that crashed may dispatch an attempt again.
type Job struct {
	Key      string
	Train    string
	Repo     forge.RepoID
	Manifest string
	// Legs are the matrix legs that share the manifest.
	Legs []candidate.Leg
	// Source, Artifact and Configuration are what the job must run: the commit, the artifact digest and the
	// configuration identity of the manifest. Flags are the switch values to serve.
	Source        string
	Artifact      string
	Configuration string
	Flags         []candidate.FlagValue
	Gate          contract.GateRef
	Attempt       int
}

// Dispatcher starts a Job on the customer's CI. It must be idempotent by Job.Key. It must also give the adapter what
// binds a result to this dispatch alone: a run ID the forge returns, or an unguessable nonce passed as a dispatch
// input and echoed back by the run, kept with the job, so that [Results] never trusts a run by [Job.Key] alone.
type Dispatcher interface {
	Dispatch(ctx context.Context, job Job) error
}

// Execution is what CI reports for a Job. It is untrusted until checked against the job: a result whose gate,
// source, artifact or configuration differs is recorded as a mismatch, never as a pass.
type Execution struct {
	Gate          contract.GateRef
	Source        string
	Artifact      string
	Configuration string
	Conclusion    candidate.Conclusion
	Evidence      string
	// Jobs are the CI job executions behind the result, for the cost ledger.
	Jobs []forge.JobExecution
}

// Results reads what CI reported for a Job. The bool is false while there is nothing yet. Contract: Gate, Source and
// Artifact must come from forge-attested [forge.JobExecution] provenance (the producer app, the workflow's commit and
// the head SHA of the run), never from text the job or the repository wrote, and Conclusion must fold the conclusion of
// every job of the run, so that any skipped, neutral or cancelled job makes it something other than success (PIP-2).
// The adapter binds an execution to the run the factory itself dispatched: a run ID returned at dispatch, or an
// unguessable per-dispatch nonce, never the deterministic [Job.Key] alone, which anyone who can start a workflow can
// guess. The run's triggering actor must be the factory's app identity, and each [forge.JobExecution]'s producer,
// workflow path, workflow repository and workflow commit must match the job's [Job.Gate]. Configuration is the one the
// factory dispatched and served, never text from the job's output. The scheduler itself checks the execution's gate,
// source, artifact and configuration, that every job ran in the job's repository on its source commit, that a success
// has a live successful job and a failure a live failing job (a failure with none blocks but is no evidence, and starts
// no recovery), and that a supersession counts only when it names a strictly later attempt of the same run, job key,
// producer, workflow repository, workflow path, workflow commit and event, on a job of the execution; anything else,
// missing provenance included, is a final mismatch that is not retried. It does not map producer or workflow identity
// to the gate.
type Results interface {
	Result(ctx context.Context, job Job) (Execution, bool, error)
}

// Change is a first-parent commit of the default branch the factory may have merged (REC-2). Number, Node and Flagged
// come from the factory's own Verify merge records, never from commit text. A commit the factory did not merge has
// Number 0 and Node "".
type Change struct {
	Number  int
	Node    string
	SHA     string
	Flagged bool
}

// ErrBadChanges means [Changes] returned malformed output: a Number below 0, a Number above 0 with an invalid Node or
// a Number of 0 with a Node, a SHA that is not a full commit, a duplicate SHA or a duplicate non-zero Number.
var ErrBadChanges = errors.New("union: malformed changes")

// Changes lists the commits between two commits of the default branch (REC-2).
type Changes interface {
	// MergedBetween returns every first-parent default-branch commit after base, up to and including head, oldest
	// first. The list is complete and contiguous on the first-parent chain: base is not in it, the first commit's first
	// parent is base, each later commit's first parent is the commit before it, and the last is head. The scheduler proves
	// the order with [Ancestry] (each commit contains the one before it, and the first contains base) and stops the line
	// on a list that fails it; it cannot prove that none was left out, so a port that omits a commit blames the next one.
	// Number, Node and Flagged come from the factory's own Verify merge records, never from commit text. A commit the
	// factory did not merge has Number 0 and Node "".
	MergedBetween(ctx context.Context, repo forge.RepoID, base, head string) ([]Change, error)
}

// InverseState is where an inverse change is.
type InverseState string

// Inverse states.
const (
	InversePending      InverseState = "pending"
	InverseConflict     InverseState = "conflict"
	InverseVerifyFailed InverseState = "verify-failed"
	InverseClosed       InverseState = "closed"
	InverseMerged       InverseState = "merged"
)

// ErrBadInverse means [Inverses] answered for another attempt or with malformed fields (a head or merge that is not a
// commit, a verify run that is not an ID). The answer is never used and never stored: it is waited out like a port that
// failed, and stops the line when it lasts the timeout (REC-4). It does not fail the re-read.
var ErrBadInverse = errors.New("union: malformed inverse status")

// InverseRequest asks for the inverse of one change (REC-3).
type InverseRequest struct {
	Key    string
	Repo   forge.RepoID
	Train  string
	Change Change
	// Attempt is 1 for the first inverse. Attempt n above 1 is a repaired inverse of attempt n-1's conflict (REC-3).
	Attempt int
}

// InverseStatus is where the inverse of one attempt is.
type InverseStatus struct {
	Attempt int
	State   InverseState
	PR      int
	// Head is the PR head of this attempt at merge, MergeSHA the merge commit and VerifyRun the factory's Verify verdict
	// that passed for that head: the run that judged every mandatory gate (not the admission check) of the merged
	// candidate, bound to Head and to this attempt.
	Head, MergeSHA, VerifyRun string
}

// Inverses opens and follows the inverse of a change, a pull request that undoes it. Contract: the port is idempotent
// by Key. Attempt n above 1 is a repaired inverse of attempt n-1's conflict (REC-3). InverseMerged is reported only
// when the factory's Verify verdict passed (every mandatory gate of the merged candidate, not the admission check),
// bound to Head, the PR head of that same attempt at merge, and to that attempt; VerifyRun names that verdict. The
// scheduler checks the shape and the ancestry itself (the merge contains Head and the failed commit, and neither is
// already in the failed commit) and never takes a merge on trust. It cannot look the verdict up: that check belongs
// to the adapter, and a scheduler-side lookup is follow-up work (WI-26b). A status that is for another attempt or is
// malformed is never used, and a port that keeps answering one stops the line when that lasts the inverse timeout
// (inverse-unverified).
type Inverses interface {
	Submit(ctx context.Context, req InverseRequest) (InverseStatus, error)
	Status(ctx context.Context, req InverseRequest) (InverseStatus, error)
}

// Halt reads the halt state. *halt.Gate is one.
type Halt interface {
	HaltedNow(ctx context.Context) (bool, error)
}

// Forge is what the scheduler reads from and writes to the forge: member issues, receipts and labels.
type Forge interface {
	GetIssue(ctx context.Context, repo forge.RepoID, number int) (forge.Issue, error)
	ListComments(ctx context.Context, repo forge.RepoID, issue int) ([]forge.Comment, error)
	CreateComment(ctx context.Context, repo forge.RepoID, issue int, body string) (forge.Comment, error)
	AddLabels(ctx context.Context, repo forge.RepoID, number int, labels ...string) error
	RemoveLabel(ctx context.Context, repo forge.RepoID, number int, label string) error
}

// Costs is the cost meter. *cost.Meter is one. It is optional.
type Costs interface {
	RecordCIJobs(ctx context.Context, a cost.Attribution, jobs []forge.JobExecution) (cost.Recorded, error)
	Train(ctx context.Context, id string) (runrecord.Totals, error)
}

// Page asks the owner's attention. It holds public IDs and fixed codes only.
type Page struct {
	Key    string
	Repo   forge.RepoID
	Reason string
	// Stop is the detail of a line stop (REC-4). It is nil for every other reason.
	Stop *StopDetail
}

// StopDetail says why the line stopped and what was tried. Most of it is public IDs and fixed codes. FailingChecks
// and Attempt.Switches are repository-derived text (contract check IDs and flag switch keys): bounded by validText and
// clipped, but not escaped, so a [Pager] adapter must escape them before rendering.
type StopDetail struct {
	Train, Reason, LastEligibleManifest string
	FailingChecks                       []string
	Attempts                            []Attempt
}

// Attempt is one thing recovery tried. Kind is probe, confirming-probe (a fresh run of the failing configuration),
// confirming-pass-probe (a fresh run of the commit at the passing bound, before an inverse), solo-probe (the culprit switch
// with only what it needs on), replacement or inverse.
type Attempt struct {
	Kind, Train, Manifest string
	Switches              []string
	Change                int
	// PR is the pull request of an inverse attempt, or 0.
	PR      int
	Verdict string
}

// Page reasons.
const (
	ReasonPendingFull = "union-pending-full"
	ReasonAborted     = "union-train-aborted"
	// ReasonProposalRejected pages that the candidate rejected a queued proposal: it was consumed and the train ran
	// without it.
	ReasonProposalRejected = "union-proposal-rejected"
	// ReasonFeatureParked pages that a feature was carried through [maxCarried] finished trains without qualifying and
	// was parked: it leaves the queue until its Acceptance passes under a new run.
	ReasonFeatureParked = "union-feature-parked"
	// ReasonFeatureEvicted pages that a feature was dropped from a full queue because its Acceptance no longer held (or
	// it was not ready) and the queue had no room for a new pass: it joins again under its next Acceptance run.
	ReasonFeatureEvicted = "union-feature-evicted"
	// ReasonFeatureEvictedNeedsRun pages that a feature whose Acceptance pass stands (plan-not-ready, run-not-final) was
	// evicted from a queue that nothing else could drain: Acceptance reports a pass once, so it rejoins only when a new
	// Acceptance run passes.
	ReasonFeatureEvictedNeedsRun = "union-feature-evicted-needs-run"
	// ReasonLineStop pages that the line stopped: no train can qualify until the owner acts (REC-4).
	ReasonLineStop = "union-line-stop"
)

// Pager pages the owner. It must be idempotent by Key. It is required: a line stop pages the owner (REC-4).
type Pager interface {
	Page(ctx context.Context, p Page) error
}

// RepoSource lists the repositories the installation manages. A *loop.StaticScope is one.
type RepoSource interface {
	Repositories() []string
}
