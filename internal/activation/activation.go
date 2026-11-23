// Copyright 2026 The Lightsout Authors
// SPDX-License-Identifier: Apache-2.0

package activation

import (
	"context"
	"errors"
	"fmt"
	"io/fs"
	"strings"
	"time"

	"github.com/elliott-davis/lightsout/internal/audit"
	"github.com/elliott-davis/lightsout/internal/authz"
	"github.com/elliott-davis/lightsout/internal/codeowners"
	"github.com/elliott-davis/lightsout/internal/contract"
	"github.com/elliott-davis/lightsout/internal/forge"
	"github.com/elliott-davis/lightsout/internal/forge/gittree"
	"github.com/elliott-davis/lightsout/internal/loop"
	"github.com/elliott-davis/lightsout/internal/store"
)

// VerbName is the comment command an owner posts to approve one area of a proposal.
const VerbName = "activate-contract"

// Reason says why a plan or a transition is blocked. The vocabulary is fixed: a reason never carries error text or
// text from the repository.
type Reason string

// Reasons.
const (
	ReasonNotOpen             Reason = "not-open"
	ReasonWrongBase           Reason = "wrong-base"
	ReasonProductChange       Reason = "product-change"
	ReasonNotProposal         Reason = "not-a-proposal"
	ReasonMixed               Reason = "mixed"
	ReasonDrift               Reason = "drift"
	ReasonBehindDefaultBranch Reason = "behind-default-branch"
	ReasonTrustedInvalid      Reason = "trusted-invalid"
	ReasonInvalidContracts    Reason = "invalid-contracts"
	ReasonInvalidManifest     Reason = "invalid-manifest"
	ReasonManifestUnprotected Reason = "manifest-unprotected"
	ReasonCodeownersInvalid   Reason = "codeowners-invalid"
	ReasonUnownedPath         Reason = "unowned-path"
	ReasonTooManyAreas        Reason = "too-many-areas"
	ReasonTooComplex          Reason = "too-complex"
	ReasonInvalidPath         Reason = "invalid-path"
	ReasonTreeUnreadable      Reason = "tree-unreadable"
	ReasonBehindActivePolicy  Reason = "behind-active-policy"
	ReasonHeadMismatch        Reason = "head-mismatch"
	ReasonGatesNotPassed      Reason = "gates-not-passed"
	ReasonIncompleteApprovals Reason = "incomplete-approvals"
	ReasonNotCollecting       Reason = "not-collecting"
	ReasonNotApproved         Reason = "not-approved"
	ReasonUnapprovedHead      Reason = "unapproved-head"
	ReasonStaleBase           Reason = "stale-base"
	ReasonLandedMismatch      Reason = "landed-mismatch"
	ReasonNotMerged           Reason = "not-merged"
	ReasonNotOnDefaultBranch  Reason = "not-on-default-branch"
	ReasonNotDescendant       Reason = "not-descendant"
	ReasonInstallChanged      Reason = "install-changed"
	ReasonApprovalLimit       Reason = "approval-limit"
	ReasonTooManyManifests    Reason = "too-many-manifests"
	ReasonStaleApproval       Reason = "stale-approval"
)

// MaxCaseManifests bounds the distinct oracle case manifest paths one plan reads (a work bound, so a proposal cannot
// make the factory read an unbounded number of blobs). More blocks the plan as [ReasonTooManyManifests].
const MaxCaseManifests = 64

// BlockedError is a policy outcome: the proposal cannot go on, and retrying without a change will not help.
// Retryable failures (an incomplete forge answer ([forge.ErrIncomplete]), a rate limit, a lost race) are plain
// wrapped errors, not blocked.
type BlockedError struct {
	Reason Reason
}

func (e *BlockedError) Error() string { return "activation blocked: " + string(e.Reason) }

func blocked(r Reason) error { return &BlockedError{Reason: r} }

// Forge is what the activator reads from the forge. The fake and the GitHub adapter satisfy it.
type Forge interface {
	GetPullRequest(ctx context.Context, repo forge.RepoID, number int) (forge.PullRequest, error)
	GetIssue(ctx context.Context, repo forge.RepoID, number int) (forge.Issue, error)
	GetComment(ctx context.Context, repo forge.RepoID, id string) (forge.Comment, error)
	ResolveRef(ctx context.Context, repo forge.RepoID, ref string) (string, error)
	Tree(ctx context.Context, repo forge.RepoID, sha string) (fs.FS, error)
	ReadFile(ctx context.Context, repo forge.RepoID, sha, path string) ([]byte, error)
	Compare(ctx context.Context, repo forge.RepoID, baseSHA, headSHA string) ([]forge.ChangedFile, error)
	// Commits is the ancestry test: no commits reachable from headSHA and not from baseSHA means headSHA is an
	// ancestor of (or equal to) baseSHA, and [forge.ErrNotFound] means the two are unrelated.
	Commits(ctx context.Context, repo forge.RepoID, baseSHA, headSHA string) ([]forge.Commit, error)
}

// StateReader runs fn in a store transaction. The activator uses it only to read rows, and the functions it
// returns for the caller's transaction do all the writing. [store.Store] satisfies it.
type StateReader interface {
	Tx(ctx context.Context, fn func(ctx context.Context, tx store.Txn) error) error
}

// GateEvidence says whether the trusted policy's gates passed on a candidate with evidence the proposal cannot
// control (CON-6). A production implementation arrives with the merge path (WI-18). There is no permissive default.
type GateEvidence interface {
	// ProposalGates reports whether every gate of the trusted policy that governs paths passed on candidateSHA, the
	// head of pull request pr.
	ProposalGates(ctx context.Context, trusted *contract.Policy, repo forge.RepoID, pr int, candidateSHA string, paths []string) (bool, error)
}

// Config is the install configuration of an [Activator].
type Config struct {
	// Forge and InstallID identify the installation. Authz.Forge and Authz.InstallID are filled from them when
	// empty and must agree when set.
	Forge     string
	InstallID string
	// InstallRevision is the commit of the install config the baseline came from (a 40- or 64-digit lowercase hex
	// digest). Baseline.InstallRevision must be empty or equal to it.
	InstallRevision string
	// BuildVersion is the factory build version recorded on audit records the factory itself writes.
	BuildVersion string
	Baseline     contract.Baseline
	Defaults     contract.Defaults
	// Registry answers whether a gate is registered (CON-4). It is always applied to a proposal.
	Registry contract.GateRegistry
	Authz    authz.Config
	// DefaultBranch returns the full ref (refs/heads/<name>) of the repository's default branch, from
	// configuration and never from a pull request payload.
	DefaultBranch func(ctx context.Context, repo forge.RepoID) (string, error)
}

// Deps are the collaborators of an [Activator]. Every one is required.
type Deps struct {
	Forge      Forge
	Identities codeowners.IdentityReader
	State      StateReader
	Denials    authz.Auditor
	Clock      func() time.Time
	Parser     *contract.Parser
	Gates      GateEvidence
}

// Activator plans, collects, approves and observes contract activations. It holds no per-proposal state and is
// safe for concurrent use.
type Activator struct {
	d   Deps
	cfg Config
	// baseline is cfg.Baseline with the install revision set.
	baseline    contract.Baseline
	trustDigest string
	grammar     *loop.Grammar
}

var _ loop.ChangeHandler = (*Activator)(nil)

// New validates the dependencies and the configuration. A nil dependency (the gate evidence included), a missing
// registry or an invalid baseline fails here and not later.
func New(d Deps, cfg Config) (*Activator, error) {
	switch {
	case d.Forge == nil:
		return nil, errors.New("activation: nil forge")
	case d.Identities == nil:
		return nil, errors.New("activation: nil identity reader")
	case d.State == nil:
		return nil, errors.New("activation: nil state reader")
	case d.Denials == nil:
		return nil, errors.New("activation: nil denial auditor")
	case d.Clock == nil:
		return nil, errors.New("activation: nil clock")
	case d.Parser == nil:
		return nil, errors.New("activation: nil contract parser")
	case d.Gates == nil:
		return nil, errors.New("activation: nil gate evidence")
	case cfg.Registry == nil:
		return nil, errors.New("activation: nil gate registry")
	case cfg.DefaultBranch == nil:
		return nil, errors.New("activation: nil default branch resolver")
	case cfg.BuildVersion == "":
		return nil, errors.New("activation: empty build version")
	case !validDigest(cfg.InstallRevision):
		return nil, errors.New("activation: install revision is not a 40- or 64-digit lowercase hex digest")
	case cfg.Baseline.InstallRevision != "" && cfg.Baseline.InstallRevision != cfg.InstallRevision:
		return nil, errors.New("activation: baseline install revision differs from the configured one")
	}
	az, err := reconcileAuthz(cfg)
	if err != nil {
		return nil, err
	}
	cfg.Authz = az
	// A role source with no file denies everything: enough to validate the authz configuration.
	if _, err = authz.New(cfg.Authz, codeowners.NewRoleSource(nil, d.Identities), d.Denials, d.Clock); err != nil {
		return nil, fmt.Errorf("activation: %w", err)
	}
	baseline := cfg.Baseline
	baseline.InstallRevision = cfg.InstallRevision
	empty, err := contract.NewSet(strings.Repeat("0", 40))
	if err != nil {
		return nil, fmt.Errorf("activation: %w", err)
	}
	pol, err := contract.Compile(empty, baseline, cfg.Defaults)
	if err != nil {
		return nil, fmt.Errorf("activation: baseline or defaults: %w", err)
	}
	// The install baseline must protect every place a CODEOWNERS file may live, or a proposal could add an
	// unprotected ownership file that outranks the governing one (CON-2).
	for _, loc := range codeowners.Locations() {
		pp, perr := pol.ForPath(loc)
		switch {
		case perr != nil:
			return nil, fmt.Errorf("activation: baseline protection of %s: %w", loc, perr)
		case !pp.Protected:
			return nil, fmt.Errorf("activation: baseline does not protect the CODEOWNERS location %s", loc)
		}
	}
	g, err := loop.NewGrammar(map[string]bool{VerbName: false})
	if err != nil {
		return nil, fmt.Errorf("activation: %w", err)
	}
	return &Activator{
		d: d, cfg: cfg, baseline: baseline, trustDigest: contract.TrustDigest(baseline, cfg.Defaults), grammar: g,
	}, nil
}

func reconcileAuthz(cfg Config) (authz.Config, error) {
	az := cfg.Authz
	switch {
	case az.Forge == "":
		az.Forge = cfg.Forge
	case az.Forge != cfg.Forge:
		return authz.Config{}, errors.New("activation: authz forge differs from the configured forge")
	}
	switch {
	case az.InstallID == "":
		az.InstallID = cfg.InstallID
	case az.InstallID != cfg.InstallID:
		return authz.Config{}, errors.New("activation: authz install ID differs from the configured one")
	}
	return az, nil
}

// Verb is the change verb to register with the comment router (RouterDeps.ChangeVerbs).
func (a *Activator) Verb() loop.ChangeVerb {
	return loop.ChangeVerb{Name: VerbName, Operation: authz.OpActivateContract, Handler: a}
}

// authorizer builds the per-execution authorizer, with a role source over the trusted CODEOWNERS of the plan. It is
// never long-lived and never built from the proposal's CODEOWNERS (CON-2).
func (a *Activator) authorizer(p *Plan) (*authz.Authorizer, error) {
	az, err := authz.New(a.cfg.Authz, codeowners.NewRoleSource(p.owners, a.d.Identities), a.d.Denials, a.d.Clock)
	if err != nil {
		return nil, fmt.Errorf("build authorizer: %w", err)
	}
	return az, nil
}

// target is what the activator is about to do for one area, computed from the fresh plan.
func (a *Activator) target(p *Plan, area Area) authz.Target {
	return authz.Target{
		Operation: authz.OpActivateContract,
		Scope:     authz.Scope{Kind: authz.ScopeRepo, ID: string(p.repo)},
		Subject:   p.subject(),
		Revision:  area.Revision,
		Paths:     append([]string(nil), area.Paths...),
	}
}

func (p *Plan) subject() audit.Subject {
	return audit.Subject{Kind: audit.SubjectChange, Repo: string(p.repo), ID: p.nodeID}
}

func (a *Activator) location(p *Plan) authz.Location {
	return authz.Location{Scope: authz.Scope{Kind: authz.ScopeRepo, ID: string(p.repo)}, Subject: p.subject()}
}

// transition builds the audit record of a state change the factory itself makes.
func (a *Activator) transition(subject audit.Subject, to string, attrs map[string]string) audit.Record {
	return audit.Record{
		Actor:           audit.Actor{Kind: audit.ActorFactory, ID: "lightsout-activation"},
		TemplateVersion: a.cfg.BuildVersion,
		Subject:         subject,
		Action:          audit.ActionStateTransition,
		Target:          to,
		Outcome:         "ok",
		Attrs:           attrs,
	}
}

// finalDenial reports whether err is exactly one authorization denial that is settled: a role lookup failure or an
// unaudited denial is joined with another error and must be retried, not treated as an answer.
func finalDenial(err error) bool {
	de, ok := err.(*authz.DeniedError) //nolint:errorlint // only the denial itself counts, not an error wrapping or joined with one
	return ok && de.Reason != authz.ReasonRoleError
}

// transient reports whether err is a failure that a later attempt may not repeat.
func transient(err error) bool {
	return errors.Is(err, forge.ErrIncomplete) || errors.Is(err, forge.ErrRateLimited) ||
		errors.Is(err, context.Canceled) || errors.Is(err, context.DeadlineExceeded)
}

// permanent reports whether err says the repository content cannot be read as it stands (too large, malformed, a
// symlink, an unsupported entry), so that a retry would repeat it and the caller blocks with a reason instead of
// leaving the command unanswered and unaudited. A transient failure is never permanent.
func permanent(err error) bool {
	if err == nil || transient(err) {
		return false
	}
	return errors.Is(err, forge.ErrTooLarge) || errors.Is(err, forge.ErrInvalid) || errors.Is(err, forge.ErrSymlink) ||
		errors.Is(err, forge.ErrUnsupported) || errors.Is(err, gittree.ErrInvalidEntry)
}

// forgeError maps a failed forge read: a permanent failure blocks with the caller's reason, anything else is a
// plain error that a retry may clear.
func forgeError(reason Reason, what string, err error) error {
	if permanent(err) {
		return blocked(reason)
	}
	return fmt.Errorf("%s: %w", what, err)
}

func validDigest(s string) bool {
	if len(s) != 40 && len(s) != 64 {
		return false
	}
	for i := range len(s) {
		if c := s[i]; (c < '0' || c > '9') && (c < 'a' || c > 'f') {
			return false
		}
	}
	return true
}
