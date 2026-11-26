// Copyright 2026 The Lightsout Authors
// SPDX-License-Identifier: Apache-2.0

package halt

import (
	"context"
	"errors"
	"fmt"
	"io"
	"log/slog"
	"sync"
	"time"

	"github.com/elliott-davis/lightsout/internal/audit"
	"github.com/elliott-davis/lightsout/internal/authz"
	"github.com/elliott-davis/lightsout/internal/forge"
	"github.com/elliott-davis/lightsout/internal/install"
	"github.com/elliott-davis/lightsout/internal/loop"
	"github.com/elliott-davis/lightsout/internal/store"
)

// The command verbs, which are also the names of the commands in the notice.
const (
	verbHalt   = "halt"
	verbResume = "resume"
)

// InstallSource supplies the current install config. The config is read at every execution, never cached, so an
// admin removed from the install config cannot halt or resume after the next revision (SEC-10).
type InstallSource interface {
	Current(ctx context.Context) (*install.Config, error)
}

// CommentReader re-reads a comment, to check that the notice is still the factory's own, unedited one.
type CommentReader interface {
	GetComment(ctx context.Context, repo forge.RepoID, id string) (forge.Comment, error)
}

// CommentPoster posts a comment as the factory.
type CommentPoster interface {
	CreateComment(ctx context.Context, repo forge.RepoID, issue int, body string) (forge.Comment, error)
}

// Deps are the service's dependencies. All are required except Fencers.
type Deps struct {
	Gate    *Gate
	Store   store.Store
	Install InstallSource
	// Denials records denials outside the loop's transaction.
	Denials  authz.Auditor
	Comments CommentReader
	Poster   CommentPoster
	// Fencers are stopped by [Service.FenceTask] while the installation is halted.
	Fencers []Fencer
	Now     func() time.Time
	// Rand is the source of the epoch of a new halt row.
	Rand   io.Reader
	Logger *slog.Logger
}

// Config configures the service.
type Config struct {
	// InstallID is this installation's ID. Required. The install config must carry the same one.
	InstallID string
	// Forge is the installation's forge. Required.
	Forge string
	// FactoryActorID is the forge ID of the factory's own identity, which must be the author of the notice.
	// Required.
	FactoryActorID string
	// WatchEvery is how often [Service.Task] checks the notice. Default 5 seconds.
	WatchEvery time.Duration
	// FenceEvery is how often [Service.FenceTask] calls the fencers while halted. Default 2 seconds.
	FenceEvery time.Duration
	// NoticeCheckEvery is how often [Service.Task] re-reads the recorded notice comment from the forge, to see that it
	// is still the factory's own and unedited. The task itself runs every WatchEvery and reads the store only; a state
	// that moved posts its new notice at once, with no forge read. Default 5 minutes.
	NoticeCheckEvery time.Duration
}

// Service handles the halt and resume commands and keeps the control-issue notice (SEC-6).
type Service struct {
	d   Deps
	cfg Config

	mu sync.Mutex
	// noticeChecked is when the recorded notice was last posted or re-read; the zero time means not yet.
	noticeChecked time.Time
}

// New returns a service.
func New(d Deps, cfg Config) (*Service, error) {
	switch {
	case d.Gate == nil:
		return nil, errors.New("halt: nil gate")
	case d.Store == nil:
		return nil, errors.New("halt: nil store")
	case d.Install == nil:
		return nil, errors.New("halt: nil install source")
	case d.Denials == nil:
		return nil, errors.New("halt: nil denial auditor")
	case d.Comments == nil:
		return nil, errors.New("halt: nil comment reader")
	case d.Poster == nil:
		return nil, errors.New("halt: nil comment poster")
	case d.Now == nil:
		return nil, errors.New("halt: nil clock")
	case d.Rand == nil:
		return nil, errors.New("halt: nil random source")
	case d.Logger == nil:
		return nil, errors.New("halt: nil logger")
	case !validInstallID(cfg.InstallID):
		return nil, errors.New("halt: invalid install ID")
	case cfg.Forge == "" || cfg.FactoryActorID == "":
		return nil, errors.New("halt: a forge and the factory actor ID are required")
	case cfg.WatchEvery < 0 || cfg.FenceEvery < 0 || cfg.NoticeCheckEvery < 0:
		return nil, errors.New("halt: negative interval")
	}
	if cfg.WatchEvery == 0 {
		cfg.WatchEvery = 5 * time.Second
	}
	if cfg.FenceEvery == 0 {
		cfg.FenceEvery = 2 * time.Second
	}
	if cfg.NoticeCheckEvery == 0 {
		cfg.NoticeCheckEvery = 5 * time.Minute
	}
	d.Fencers = append([]Fencer(nil), d.Fencers...)
	return &Service{d: d, cfg: cfg}, nil
}

// currentConfig reads the install config and fails closed unless it is this installation's: not nil, with a revision,
// and with the same install ID and forge. Every use of the config goes through it.
func (s *Service) currentConfig(ctx context.Context) (*install.Config, error) {
	cfg, err := s.d.Install.Current(ctx)
	if err != nil {
		return nil, fmt.Errorf("read install config: %w", err)
	}
	if cfg == nil || cfg.Revision() == "" || cfg.Installation().ID != s.cfg.InstallID || cfg.Installation().Forge != s.cfg.Forge {
		return nil, errors.New("halt: install config is not this installation's")
	}
	return cfg, nil
}

// exemptFromRepoBucket is the verbs' [loop.IssueVerb.Exempt]: the repository's rate-limit bucket is skipped only for
// a comment on the control issue (the control repository and number; a pull request has no issue's number). An
// error reading the config is returned, not turned into "not exempt": the router retries the command without charging
// it, so an outage cannot get a control command refused or deferred by the repository bucket (SEC-6, SEC-11).
func (s *Service) exemptFromRepoBucket(ctx context.Context, c forge.Comment) (bool, error) {
	cfg, err := s.currentConfig(ctx)
	if err != nil {
		return false, err
	}
	ctl, ok := cfg.ControlIssue()
	return ok && string(c.Repo) == ctl.Repo && c.Issue == ctl.Number, nil
}

// Verbs returns the halt and resume commands for the router's IssueVerbs. Both are control verbs: they run while the
// installation is halted.
func (s *Service) Verbs() []loop.IssueVerb {
	return []loop.IssueVerb{
		{Name: verbHalt, Operation: authz.OpHalt, Control: true, Exempt: s.exemptFromRepoBucket, Handler: s},
		{Name: verbResume, Operation: authz.OpResume, Control: true, Exempt: s.exemptFromRepoBucket, Handler: s},
	}
}

// HandleIssueCommand implements [loop.IssueHandler] for both verbs.
//
// The install config is read now, and the authorizer is built from it, so the admin list is the current one. The
// command's location becomes the installation only if the comment is on the configured control issue (not a pull
// request, in the control repository, at the control number); anywhere else it keeps its repository location and
// authz denies it as wrong-place and audits it.
//
// The transaction function reads the state, and aims the authorization at the current revision only if the command
// fits the state (a halt while running, a resume while halted). Otherwise it aims at a revision no state has, so the
// command is denied as stale and audited, for an admin and a non-admin alike. Only a grant writes, and the write is a
// compare-and-swap on the row's version and revision, so two commands that both fit commit once: the loser rolls
// back with its grant and is denied on its retry.
func (s *Service) HandleIssueCommand(ctx context.Context, cmd loop.IssueCommand) (func(ctx context.Context, tx store.Txn) error, error) {
	d := cmd.Decision
	if d.Operation != authz.OpHalt && d.Operation != authz.OpResume {
		return nil, fmt.Errorf("halt: unexpected operation %q", d.Operation)
	}
	cfg, err := s.currentConfig(ctx)
	if err != nil {
		return nil, err
	}
	az, err := authz.New(cfg.AuthzConfig(), cfg.RoleSource(), s.d.Denials, s.d.Now)
	if err != nil {
		return nil, fmt.Errorf("build authorizer: %w", err)
	}
	if ctl, ok := cfg.ControlIssue(); ok && s.onControlIssue(cmd, ctl) {
		d.Location = authz.Location{
			Scope:   authz.Scope{Kind: authz.ScopeInstall, ID: s.cfg.InstallID},
			Subject: audit.Subject{Kind: audit.SubjectInstall, ID: s.cfg.InstallID},
		}
	}
	installRevision := cfg.Revision()
	return func(ctx context.Context, tx store.Txn) error {
		return s.transition(ctx, tx, az, d, installRevision)
	}, nil
}

// onControlIssue reports whether the comment is on the control issue: every repository the command names is the
// control repository, every issue number is the control number, and it is an issue, not a pull request. The
// decision's own subject repository is what the router derived from the delivery's hint, so a hint that disagrees
// with the re-read comment fails here too.
func (s *Service) onControlIssue(cmd loop.IssueCommand, ctl install.ControlIssue) bool {
	return string(cmd.Comment.Repo) == ctl.Repo && string(cmd.Issue.Repo) == ctl.Repo &&
		cmd.Decision.Location.Subject.Repo == ctl.Repo &&
		cmd.Comment.Issue == ctl.Number && cmd.Issue.Number == ctl.Number && !cmd.Issue.IsPullRequest
}

func (s *Service) transition(ctx context.Context, tx store.Txn, az *authz.Authorizer, d authz.Decision, installRevision string) error {
	// A command that will be denied must not hold the row's lock: Authorize writes its denial synchronously, and every
	// fenced transaction share-locks this row. So the row is read without a lock first and Check runs the binding and
	// role checks and audits a denial, without consuming or writing anything in tx.
	st, row0, err := Load(ctx, tx, s.cfg.InstallID)
	if err != nil {
		return err
	}
	_, _, target := s.target(d, st, row0)
	err = az.Check(ctx, d, target)
	if err != nil {
		return err
	}
	// The row's lock comes before Authorize writes anything: fenced transactions share-lock this row before they
	// write, so the same order on both sides cannot deadlock. The state may have moved since the read above, so it
	// is read again under the lock; a command that no longer fits is denied as stale by Authorize.
	st, row0, err = loadForUpdate(ctx, tx, s.cfg.InstallID)
	if err != nil {
		return err
	}
	rev, fits, target := s.target(d, st, row0)
	g, err := az.Authorize(ctx, tx, d, target)
	if err != nil {
		return err
	}
	if !fits {
		return errors.New("halt: authorization granted a command that does not fit the state") // unreachable: the target revision matches no state
	}
	next := st
	next.Generation++
	next.Halted = !st.Halted
	next.By = s.cfg.Forge + ":" + d.Principal.ID
	next.Decision = g.DecisionID
	next.At = s.d.Now()
	next.InstallRevision = installRevision
	nrow, err := row(s.cfg.InstallID, next, rev, row0.Version)
	if err != nil {
		return err
	}
	if _, err := tx.Put(ctx, nrow, row0.Version, rev); err != nil {
		return fmt.Errorf("write halt state: %w", err)
	}
	return nil
}

// target is what the command is authorized against for state st: the row's current revision if the command fits the
// state, and a synthesized unreachable revision if it does not.
func (s *Service) target(d authz.Decision, st State, row0 store.Row) (rev string, fits bool, target authz.Target) {
	fits = (d.Operation == authz.OpHalt && !st.Halted) || (d.Operation == authz.OpResume && st.Halted)
	rev = row0.CurrentRevision
	if !fits {
		rev = unreachableRevision(s.cfg.InstallID, d.Revision)
	}
	return rev, fits, authz.Target{
		Operation: d.Operation,
		Scope:     authz.Scope{Kind: authz.ScopeInstall, ID: s.cfg.InstallID},
		Subject:   audit.Subject{Kind: audit.SubjectInstall, ID: s.cfg.InstallID},
		Revision:  rev,
	}
}
