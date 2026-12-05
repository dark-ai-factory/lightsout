// Copyright 2026 The Lightsout Authors
// SPDX-License-Identifier: Apache-2.0

package verify

import (
	"context"
	"errors"
	"fmt"
	"io/fs"
	"log/slog"
	"time"

	"github.com/elliott-davis/lightsout/internal/activation"
	"github.com/elliott-davis/lightsout/internal/authz"
	"github.com/elliott-davis/lightsout/internal/codeowners"
	"github.com/elliott-davis/lightsout/internal/contract"
	"github.com/elliott-davis/lightsout/internal/forge"
	"github.com/elliott-davis/lightsout/internal/gate"
	"github.com/elliott-davis/lightsout/internal/intake"
	"github.com/elliott-davis/lightsout/internal/loop"
	"github.com/elliott-davis/lightsout/internal/nonswitch"
	"github.com/elliott-davis/lightsout/internal/oracle"
	"github.com/elliott-davis/lightsout/internal/review"
	"github.com/elliott-davis/lightsout/internal/store"
)

// Forge is what the verifier reads from, and the little it writes to, the forge. The fake and the GitHub adapter
// satisfy it. The only writes are the factory's own check run (created, and an unfinished one completed as cancelled), labels and, for a factory pull request of a plan, the
// merge queue entry.
type Forge interface {
	GetRepo(ctx context.Context, repo forge.RepoID) (forge.Repo, error)
	GetPullRequest(ctx context.Context, repo forge.RepoID, number int) (forge.PullRequest, error)
	GetIssue(ctx context.Context, repo forge.RepoID, number int) (forge.Issue, error)
	GetComment(ctx context.Context, repo forge.RepoID, id string) (forge.Comment, error)
	Compare(ctx context.Context, repo forge.RepoID, baseSHA, headSHA string) ([]forge.ChangedFile, error)
	Commits(ctx context.Context, repo forge.RepoID, baseSHA, headSHA string) ([]forge.Commit, error)
	Tree(ctx context.Context, repo forge.RepoID, sha string) (fs.FS, error)
	ReadFile(ctx context.Context, repo forge.RepoID, sha, path string) ([]byte, error)
	ListJobExecutions(ctx context.Context, repo forge.RepoID, sha string) ([]forge.JobExecution, error)
	ListCheckRuns(ctx context.Context, repo forge.RepoID, sha string) ([]forge.CheckRun, error)
	CreateCheckRun(ctx context.Context, repo forge.RepoID, in forge.CheckRunInput) (forge.CheckRun, error)
	UpdateCheckRun(ctx context.Context, repo forge.RepoID, id string, status forge.CheckStatus, conclusion forge.CheckConclusion, out *forge.CheckOutput) (forge.CheckRun, error)
	MergeGroups(ctx context.Context, repo forge.RepoID) ([]forge.MergeGroup, error)
	QueueEntries(ctx context.Context, repo forge.RepoID) ([]forge.QueueEntry, error)
	ObservedMerges(ctx context.Context, repo forge.RepoID) ([]forge.ObservedMerge, error)
	Enqueue(ctx context.Context, repo forge.RepoID, pr int, expectedHeadSHA string) (forge.QueueEntry, error)
	AddLabels(ctx context.Context, repo forge.RepoID, number int, labels ...string) error
	RemoveLabel(ctx context.Context, repo forge.RepoID, number int, label string) error
}

// RulesReader reads the branch rules with the bypass list when it is the ruleset auditor (#25).
type RulesReader = forge.RulesReader

// PolicySource is the repository's active policy, read fresh at the trusted revision. *activation.Activator is one.
type PolicySource interface {
	Active(ctx context.Context, repo forge.RepoID) (*activation.Active, error)
}

// InstallSource is the active install configuration's revision for a repository.
type InstallSource interface {
	InstallRevision(ctx context.Context, repo forge.RepoID) (string, error)
}

// PlanSource says whether a pull request is a factory pull request of a recorded plan. *intake.Service is one.
type PlanSource interface {
	PullRequestPlan(ctx context.Context, repo forge.RepoID, pr forge.PullRequest) (intake.PlanView, string, bool, error)
}

// ProposalSource says whether a change is a protected contract proposal, which activation owns (CON-6).
// *activation.Activator is one.
type ProposalSource interface {
	IsProposal(ctx context.Context, repo forge.RepoID, prNode string) (bool, error)
}

// ErrNoReviews is returned by a [ReviewSource] when reviewers were not dispatched for the change yet. The verdict is
// then pending with reviewers-not-dispatched (WI-18b).
var ErrNoReviews = errors.New("verify: no reviews")

// ReviewRequest names the change a review snapshot is for.
type ReviewRequest struct {
	Target review.Target
	Policy *contract.Effective
	Gate   gate.Decision
	// Changed are the change's files, old paths of renames included.
	Changed []review.ChangedPath
}

// ReviewInputs are the factory's review evidence for one change and the limits and keys to judge it by.
type ReviewInputs struct {
	Snapshot review.Snapshot
	Config   review.Config
	Keys     review.Keys
}

// ReviewSource supplies the review evidence of a change. The verifier fills in the changed paths, the owner areas,
// the approval data and the gate decision itself.
type ReviewSource interface {
	ReviewInputs(ctx context.Context, req ReviewRequest) (ReviewInputs, error)
}

// OracleRequest names what an oracle's evidence is wanted for.
type OracleRequest struct {
	Target      gate.Target
	BaselineSHA string
	Kind        oracle.Kind
	Issue       int
}

// OracleInputs are the harness keys and the reports of a change, as [oracle.Input] takes them.
type OracleInputs struct {
	ReleaseDefaults string
	HarnessKeys     map[string]oracle.HarnessKey
	Reports         map[contract.GateRef]oracle.Report
	Fix             *oracle.FixAuthorization
}

// OracleSource supplies the oracle evidence. It is optional: without it, a change that needs the oracle blocks.
type OracleSource interface {
	OracleInputs(ctx context.Context, req OracleRequest) (OracleInputs, error)
}

// NonswitchRequest names what the non-switchable evidence is wanted for.
//
// Declaration and the expand key (ExpandPR, ExpandChange) come from the pull request's own approved plan, chosen by
// Verify, never by the source. They are the only values an adapter may pass to union.AssignContractTrain and
// union.ExpandEvidence: an expand pull request the adapter picks itself is not evidence of this change (PIP-9, SEC-1).
type NonswitchRequest struct {
	Target      gate.Target
	BaselineSHA string
	// Change is the node ID of the pull request's change.
	Change string
	// Declaration is a copy of the approved plan's declaration of the pull request, nil when it is switchable.
	Declaration *nonswitch.Declaration
	// ExpandPR and ExpandChange name the expand change of a contract-phase pull request as the contract's own plan
	// binds it, or are zero when the plan names none, or more than one, or it is not bound yet.
	ExpandPR     int
	ExpandChange string
}

// NonswitchInputs is the evidence [nonswitch.Evaluate] takes besides the plan's declaration and the gate and oracle
// decisions.
type NonswitchInputs struct {
	Detection       *nonswitch.Detection
	Isolation       *nonswitch.IsolationEvidence
	Expand          *nonswitch.ExpandEvidence
	Contract        *nonswitch.ContractAssignment
	AuthorizationID string
}

// NonswitchSource supplies the non-switchable evidence. It is optional.
type NonswitchSource interface {
	NonswitchInputs(ctx context.Context, req NonswitchRequest) (NonswitchInputs, error)
}

// Identities is what the owner role lookup reads. A [codeowners.IdentityReader].
type Identities = codeowners.IdentityReader

// Denials records authorization denials outside the caller's transaction. *audit.Log is one.
type Denials = authz.Auditor

// HaltState reads the halt state from the store alone, for [Verifier.RevokeHalted] and for the writes of a success and of
// a queue entry (SEC-6).
type HaltState interface {
	HaltedNow(ctx context.Context) (bool, error)
	// StateNow is HaltedNow with the revision of the halt state, which changes on every transition.
	StateNow(ctx context.Context) (halted bool, revision string, err error)
}

// RepoSource lists the repositories the installation manages. A *loop.StaticScope is one.
type RepoSource interface {
	Repositories() []string
}

// MergeObservation is a merge the forge performed, with the factory pull request it was, when it was one (#96).
type MergeObservation struct {
	Merge forge.ObservedMerge
	// Feature is the feature issue's node ID and number, and PlanPR the plan pull request, for a bound factory pull
	// request. They are empty for any other.
	Feature       string
	FeatureNumber int
	PlanPR        string
	// HadPass says the factory had published its pass for the merged candidate.
	HadPass bool
}

// MergeObserver is told about every merge. It must be idempotent by (repo, pull request, merged commit): a merge is
// reported again when a later step failed.
type MergeObserver interface {
	MergeObserved(ctx context.Context, repo forge.RepoID, m MergeObservation) error
}

// RunCompletion is a CI run of a candidate that is done (#115).
type RunCompletion struct {
	Repo         forge.RepoID
	PR           int
	HeadSHA      string
	CandidateSHA string
	RunID        string
	RunAttempt   string
}

// RunObserver is told that the runs of a candidate completed. It must be idempotent by (RunID, RunAttempt): a
// completion is reported again when a later step failed.
type RunObserver interface {
	RunCompleted(ctx context.Context, run RunCompletion) error
}

// Config configures a [Verifier].
type Config struct {
	// Forge is the forge name, such as "github".
	Forge string
	// FactoryAppID is the factory App's ID, which must produce the required check, and FactoryActorID is the
	// factory's workload identity in audit records.
	FactoryAppID   string
	FactoryActorID string
	// TemplateVersion is the build version audit records carry for the factory actor.
	TemplateVersion string
	// RulesAudited says the rules reader is the ruleset auditor (#25): its reads are audited and its bypass lists
	// are shown. Without it the factory treats every bypass list as unknown, whatever the reader showed, and every merge
	// needs lights-on.
	RulesAudited bool
	// AdvisoryRepos are the repositories the install config lists as advisory (verify.advisoryRepos): the install check
	// does not refuse them for lightsout/verify not being a required check, and the rules mode is [RulesAdvisory].
	AdvisoryRepos []forge.RepoID
	// WatchFrom is when the factory started. The first watch cutoff of a repository is no later than it (less a skew
	// margin), so a merge that landed while the factory was starting is not taken for history (SEC-2). Zero means the
	// start of the first pass.
	WatchFrom time.Time
	// Authz is the install's authorization configuration.
	Authz authz.Config
	// PendingTimeout is how long a gate may stay pending. Default 2 hours.
	PendingTimeout time.Duration
	// RevokeEvery is how often [Verifier.RevokeHalted] should run: the same as the halt fence's period. Default 2 seconds.
	RevokeEvery time.Duration
	// DepartedEvery is how often [Verifier.SettleDeparted] runs: the drain of the departed list, which cancels the
	// run of a candidate that left the merge queue even when no repository pass follows. Default 1 minute.
	DepartedEvery time.Duration
}

// Deps are the verifier's dependencies. Required unless marked optional.
type Deps struct {
	Store     store.Store
	Forge     Forge
	Rules     RulesReader
	Policy    PolicySource
	Install   InstallSource
	Plans     PlanSource
	Proposals ProposalSource
	Reviews   ReviewSource
	Oracle    OracleSource    // optional
	Nonswitch NonswitchSource // optional
	// Identities and Denials build the per-execution authorizer.
	Identities Identities
	Denials    Denials
	// Halt is the halt state: read before every write of a success and of a queue entry, and by RevokeHalted (SEC-6).
	Halt  HaltState
	Repos RepoSource // used by RevokeHalted
	// MergeObservers and RunObservers are optional.
	MergeObservers []MergeObserver
	RunObservers   []RunObserver
	Clock          func() time.Time
	Logger         *slog.Logger
}

// Verifier is the verify orchestrator. It is safe for concurrent use.
type Verifier struct {
	cfg Config
	d   Deps
	// rules reads the branch rules, auditing each read when the reader is the ruleset auditor.
	rules RulesReader
	// advisory is [Config.AdvisoryRepos] as a set.
	advisory map[forge.RepoID]bool
	// grammar parses an approval comment again, as the router does.
	grammar *loop.Grammar
	// revokePace paces [Verifier.RevokeHalted]. The mutex is never held across store or forge I/O.
	revokePace revokePace
}

// New validates the configuration and the dependencies.
func New(d Deps, cfg Config) (*Verifier, error) {
	switch {
	case d.Store == nil:
		return nil, errors.New("verify: nil store")
	case d.Forge == nil:
		return nil, errors.New("verify: nil forge")
	case d.Rules == nil:
		return nil, errors.New("verify: nil rules reader")
	case d.Policy == nil:
		return nil, errors.New("verify: nil policy source")
	case d.Install == nil:
		return nil, errors.New("verify: nil install source")
	case d.Plans == nil:
		return nil, errors.New("verify: nil plan source")
	case d.Proposals == nil:
		return nil, errors.New("verify: nil proposal source")
	case d.Reviews == nil:
		return nil, errors.New("verify: nil review source")
	case d.Halt == nil:
		return nil, errors.New("verify: nil halt state")
	case d.Repos == nil:
		return nil, errors.New("verify: nil repository source")
	case d.Identities == nil:
		return nil, errors.New("verify: nil identity reader")
	case d.Denials == nil:
		return nil, errors.New("verify: nil denial auditor")
	case d.Clock == nil:
		return nil, errors.New("verify: nil clock")
	case d.Logger == nil:
		return nil, errors.New("verify: nil logger")
	case cfg.Forge == "" || cfg.FactoryAppID == "" || cfg.FactoryActorID == "" || cfg.TemplateVersion == "":
		return nil, errors.New("verify: the forge, the factory App ID and actor ID and the build version are required")
	case cfg.PendingTimeout < 0 || cfg.RevokeEvery < 0 || cfg.DepartedEvery < 0:
		return nil, errors.New("verify: negative configuration")
	}
	if _, err := authz.New(cfg.Authz, noRoles{}, d.Denials, d.Clock); err != nil {
		return nil, fmt.Errorf("verify: authorization configuration: %w", err)
	}
	if cfg.PendingTimeout == 0 {
		cfg.PendingTimeout = DefaultPendingTimeout
	}
	if cfg.RevokeEvery == 0 {
		cfg.RevokeEvery = 2 * time.Second
	}
	if cfg.DepartedEvery == 0 {
		cfg.DepartedEvery = time.Minute
	}
	g, err := loop.NewGrammar(map[string]bool{VerbApproveLightsOn: false, VerbApprovePathException: false})
	if err != nil {
		return nil, fmt.Errorf("verify: command grammar: %w", err)
	}
	v := &Verifier{cfg: cfg, d: d, rules: d.Rules, grammar: g, advisory: map[forge.RepoID]bool{}}
	for _, r := range cfg.AdvisoryRepos {
		v.advisory[r] = true
	}
	if cfg.RulesAudited {
		v.rules = &AuditedRules{store: d.Store, inner: d.Rules, actor: cfg.FactoryActorID, template: cfg.TemplateVersion}
	}
	return v, nil
}

// noRoles is a role source that denies, used only to validate the authorization configuration.
type noRoles struct{}

func (noRoles) HasRole(context.Context, authz.Principal, authz.Role, authz.Target) (bool, error) {
	return false, nil
}

// RevokeEvery is how often the revocation task should run.
func (v *Verifier) RevokeEvery() time.Duration { return v.cfg.RevokeEvery }

// stateNow reads the halt state and its revision from the store, bypassing any cache.
func (v *Verifier) stateNow(ctx context.Context) (bool, string, error) {
	halted, rev, err := v.d.Halt.StateNow(ctx)
	if err != nil {
		return false, "", fmt.Errorf("read the halt state: %w", err)
	}
	return halted, rev, nil
}

// haltedNow reads the halt state from the store, bypassing any cache.
func (v *Verifier) haltedNow(ctx context.Context) (bool, error) {
	halted, err := v.d.Halt.HaltedNow(ctx)
	if err != nil {
		return false, fmt.Errorf("read the halt state: %w", err)
	}
	return halted, nil
}
