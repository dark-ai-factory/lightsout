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

// CandidateRequest says what a train candidate must contain.
type CandidateRequest struct {
	Repo forge.RepoID
	// Contains are the commits the candidate must contain, sorted and distinct.
	Contains []string
}

// Candidate is the build a train tests.
type Candidate struct {
	SHA            string
	ArtifactDigest string
}

// Candidates picks the train candidate. Contract: SHA is the newest default-branch commit that contains every commit
// in Contains and has a customer CI artifact. With none it returns an error wrapping [ErrCandidateUnavailable]. The
// scheduler validates what it returns and proves containment itself.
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
// has a live successful job, and that every supersession names a job of the execution; it does not map producer or
// workflow identity.
type Results interface {
	Result(ctx context.Context, job Job) (Execution, bool, error)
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

// Page asks the owner's attention. It holds public data only.
type Page struct {
	Key    string
	Repo   forge.RepoID
	Reason string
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
)

// Pager pages the owner. It must be idempotent by Key. It is optional.
type Pager interface {
	Page(ctx context.Context, p Page) error
}

// RepoSource lists the repositories the installation manages. A *loop.StaticScope is one.
type RepoSource interface {
	Repositories() []string
}
