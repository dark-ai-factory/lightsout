// Copyright 2026 The Lightsout Authors
// SPDX-License-Identifier: Apache-2.0

package intake

import (
	"context"
	"errors"
	"fmt"
	"log/slog"
	"slices"
	"time"

	"github.com/elliott-davis/lightsout/internal/activation"
	"github.com/elliott-davis/lightsout/internal/audit"
	"github.com/elliott-davis/lightsout/internal/authz"
	"github.com/elliott-davis/lightsout/internal/contract"
	"github.com/elliott-davis/lightsout/internal/forge"
	"github.com/elliott-davis/lightsout/internal/holdout"
	"github.com/elliott-davis/lightsout/internal/loop"
	"github.com/elliott-davis/lightsout/internal/store"
)

// Verb names, the commands an ideator posts.
const (
	VerbConfirm = "confirm-classification"
	VerbDecide  = "decide-split"
)

// Defaults and bounds.
const (
	// DefaultMaxChildren is the default and the hard upper bound of the children of a split: a split proposal lists
	// one decision command for every non-empty subset of its children, 2^n-1 of them.
	DefaultMaxChildren = 5
	// DefaultCreateSettle is how long a child create that got no answer stays unresolved before it may be sent again.
	DefaultCreateSettle = 15 * time.Minute
	// maxCommentBytes bounds the comments the factory writes, below GitHub's 65536-character limit.
	maxCommentBytes = 60000
)

// Forge is what the state machine reads from and writes to the forge. [forge/fake.Forge] satisfies it, and so
// does the GitHub adapter's issue reader and writer together.
type Forge interface {
	GetIssue(ctx context.Context, repo forge.RepoID, number int) (forge.Issue, error)
	ListComments(ctx context.Context, repo forge.RepoID, issue int) ([]forge.Comment, error)
	RepoPermission(ctx context.Context, repo forge.RepoID, actorID string) (forge.Permission, error)
	CreateComment(ctx context.Context, repo forge.RepoID, issue int, body string) (forge.Comment, error)
	AddLabels(ctx context.Context, repo forge.RepoID, number int, labels ...string) error
	RemoveLabel(ctx context.Context, repo forge.RepoID, number int, label string) error
	SetIssueType(ctx context.Context, repo forge.RepoID, number int, t forge.IssueType) (forge.TypeMechanism, error)
	CreateIssue(ctx context.Context, in forge.NewIssue, idempotencyKey string) (forge.Issue, error)
	AddSubIssue(ctx context.Context, repo forge.RepoID, parent, child int) error
}

// Locator finds an issue the factory created by the idempotency key it was created with, in that repository; a child
// transferred before it was identified is not found, and may be created a second time. It is how an unresolved create
// is resolved: a forge has no create-if-absent, so a timeout leaves the issue either absent or present, and only a
// lookup by the key tells which (the GitHub adapter's lookup is [forge.IssueLocator]).
//
// FindIssueByKey must return only issues the factory's own account authored: a key is text that anyone who can read
// the proposal may copy into an issue of their own. Intake checks the author, the repository and that the issue is not
// a pull request before it adopts what is found (SEC-11), and does not adopt it otherwise.
type Locator interface {
	FindIssueByKey(ctx context.Context, repo forge.RepoID, key string) (forge.Issue, bool, error)
}

// Policies reads the active contract policy of a repository. [activation.Activator] satisfies it.
type Policies interface {
	ActivePolicy(ctx context.Context, repo forge.RepoID) (*activation.ActivePolicy, error)
	// FenceGenerationTx reads the repository's active policy generation in the transaction, 0 when there is no
	// active policy, and fences it: a concurrent activation and this transaction can not both commit. It reads the
	// store only, so a command's transaction can confirm that the generation its proposal was assessed under is still
	// the active one when it commits.
	FenceGenerationTx(ctx context.Context, tx store.Txn, repo forge.RepoID) (int, error)
}

// RefineRequest asks the refiner to work on an issue's input. Key identifies the input, so a refiner that sees it
// twice does the work once.
type RefineRequest struct {
	Key        string
	Repo       forge.RepoID
	Number     int
	NodeID     string
	BindingGen int
	// Round is the refinement round of the issue: it grows each time the issue goes back to refinement.
	Round       int
	InputDigest string
	// ScenarioRejection is the ideator's reasons for rejecting scenarios, when this refinement follows a rejection
	// (INT-4). It is untrusted text.
	ScenarioRejection *RejectionNote
	// FixReturn is why QE sent a fix back to refinement (INT-17): its question about an ambiguous fix, or the fixed
	// text of a refusal. Text is untrusted when QE wrote it.
	FixReturn *FixReturnNote
}

// Refiner starts a refinement of an issue's input. The refiner answers by calling [Service.Submit]. It must be
// idempotent on RefineRequest.Key.
type Refiner interface {
	RequestRefinement(ctx context.Context, req RefineRequest) error
}

// Deps are the collaborators of a [Service]. All are required.
type Deps struct {
	Forge    Forge
	Locator  Locator
	Store    store.Store
	Policies Policies
	Refiner  Refiner
	// Scenarios asks QE for scenarios, Specs asks the spec writer for plans, Switches lists the switch keys a repository
	// has, Committer commits the spec at hand-off and Holdouts reports the hand-off state of a suite.
	Scenarios ScenarioWriter
	Specs     SpecWriter
	Switches  SwitchCatalog
	Committer SpecCommitter
	Holdouts  Holdouts
	// Denials records denials outside the transaction (see [authz.Auditor]).
	Denials authz.Auditor
	Now     func() time.Time
	Logger  *slog.Logger
}

// Config is the install configuration of a [Service].
type Config struct {
	// Forge is the install's forge name, as in the decisions' principals.
	Forge string
	Authz authz.Config
	// FactoryActor is the factory's own account on the forge. Its comments are receipts, never an ideator's words.
	FactoryActor forge.Actor
	// MinIdeatorPermission is the least repository permission a person needs to be bound as an ideator, and to keep
	// the role at execution. Default [forge.PermWrite].
	MinIdeatorPermission forge.Permission
	// BuildVersion is recorded on the audit records the factory writes.
	BuildVersion string
	// MaxChildren is the most children a split may have. Default and maximum [DefaultMaxChildren].
	MaxChildren int
	// CreateSettle is how long a child create waits for an answer before it is resolved again. Default 15 minutes.
	CreateSettle time.Duration
	// RefineKeySecret keys the refinement request keys (at least [MinRefineKeySecret] bytes, from the install's
	// secrets). Without it a draft could answer another issue's request (SEC-1).
	RefineKeySecret []byte
	// Replans is how many times a plan may be replanned before the feature escalates (INT-15). It comes from the
	// install's Timers().Replans and is at least 1.
	Replans int
}

// MinRefineKeySecret is the shortest refine-key secret [New] accepts.
const MinRefineKeySecret = 32

// Service is the intake state machine. It holds no per-issue state and is safe for concurrent use.
type Service struct {
	d       Deps
	cfg     Config
	grammar *loop.Grammar
	// forPath resolves one path under a policy. It is [contract.Policy.ForPath], a field so a test can make the
	// answer too complex to resolve, which a real policy produces only at its work budget.
	forPath func(p *contract.Policy, path string) (contract.PathPolicy, error)
	// resolve resolves the paths of one change unit together. It is [contract.Policy.Resolve], a field for the same reason.
	resolve func(p *contract.Policy, paths []string) (*contract.Effective, error)
}

var (
	_ loop.IssueRereader   = (*Service)(nil)
	_ loop.IssueHandler    = (*Service)(nil)
	_ holdout.IntentSource = (*Service)(nil)
	_ holdout.IssueNodes   = (*Service)(nil)
)

// New validates the dependencies and the configuration.
func New(d Deps, cfg Config) (*Service, error) {
	switch {
	case d.Forge == nil:
		return nil, errors.New("intake: nil forge")
	case d.Locator == nil:
		return nil, errors.New("intake: nil locator")
	case d.Store == nil:
		return nil, errors.New("intake: nil store")
	case d.Policies == nil:
		return nil, errors.New("intake: nil policies")
	case d.Refiner == nil:
		return nil, errors.New("intake: nil refiner")
	case d.Scenarios == nil:
		return nil, errors.New("intake: nil scenario writer")
	case d.Specs == nil:
		return nil, errors.New("intake: nil spec writer")
	case d.Switches == nil:
		return nil, errors.New("intake: nil switch catalog")
	case d.Committer == nil:
		return nil, errors.New("intake: nil spec committer")
	case d.Holdouts == nil:
		return nil, errors.New("intake: nil holdouts")
	case d.Denials == nil:
		return nil, errors.New("intake: nil denial auditor")
	case d.Now == nil:
		return nil, errors.New("intake: nil clock")
	case d.Logger == nil:
		return nil, errors.New("intake: nil logger")
	case cfg.Forge == "":
		return nil, errors.New("intake: empty forge name")
	case cfg.FactoryActor.ID == "":
		return nil, errors.New("intake: the factory actor needs an ID")
	case cfg.BuildVersion == "":
		return nil, errors.New("intake: empty build version")
	case cfg.MaxChildren < 0 || cfg.MaxChildren > DefaultMaxChildren:
		return nil, fmt.Errorf("intake: max children %d, want 0 (the default) to %d", cfg.MaxChildren, DefaultMaxChildren)
	case len(cfg.RefineKeySecret) < MinRefineKeySecret:
		return nil, fmt.Errorf("intake: refine key secret needs at least %d bytes", MinRefineKeySecret)
	case cfg.Replans < 1:
		return nil, fmt.Errorf("intake: replans %d, want at least 1", cfg.Replans)
	case cfg.CreateSettle < 0:
		return nil, errors.New("intake: negative create settle time")
	case cfg.MinIdeatorPermission != forge.PermUnknown && !cfg.MinIdeatorPermission.AtLeast(forge.PermRead):
		return nil, errors.New("intake: unknown minimum ideator permission")
	}
	cfg.RefineKeySecret = slices.Clone(cfg.RefineKeySecret)
	if cfg.MinIdeatorPermission == forge.PermUnknown {
		cfg.MinIdeatorPermission = forge.PermWrite
	}
	if cfg.MaxChildren == 0 {
		cfg.MaxChildren = DefaultMaxChildren
	}
	if cfg.CreateSettle == 0 {
		cfg.CreateSettle = DefaultCreateSettle
	}
	// A role source that denies everything is enough to validate the authorization configuration.
	if _, err := authz.New(cfg.Authz, ideatorRoles{}, d.Denials, d.Now); err != nil {
		return nil, fmt.Errorf("intake: %w", err)
	}
	g, err := loop.NewGrammar(map[string]bool{VerbConfirm: false, VerbDecide: true, VerbApproveScenarios: false, VerbRejectScenarios: false})
	if err != nil {
		return nil, fmt.Errorf("intake: %w", err)
	}
	return &Service{d: d, cfg: cfg, grammar: g, forPath: (*contract.Policy).ForPath, resolve: (*contract.Policy).Resolve}, nil
}

// IssueVerbs returns the commands to register with the router ([loop.RouterDeps].IssueVerbs).
func (s *Service) IssueVerbs() []loop.IssueVerb {
	return []loop.IssueVerb{
		{Name: VerbConfirm, Operation: authz.OpConfirmClassification, Handler: s},
		{Name: VerbDecide, Operation: authz.OpDecideSplit, Choice: true, Handler: s},
		{Name: VerbApproveScenarios, Operation: authz.OpApproveScenarios, Handler: s},
		{Name: VerbRejectScenarios, Operation: authz.OpRejectScenarios, Handler: s},
	}
}

// subject is the audit subject of an issue row.
func subjectOf(repo, node string) audit.Subject {
	return audit.Subject{Kind: audit.SubjectIssue, Repo: repo, ID: node}
}
