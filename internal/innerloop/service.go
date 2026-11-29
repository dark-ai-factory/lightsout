// Copyright 2026 The Lightsout Authors
// SPDX-License-Identifier: Apache-2.0

package innerloop

import (
	"context"
	"encoding/json/v2"
	"errors"
	"fmt"
	"strconv"
	"time"

	"github.com/elliott-davis/lightsout/internal/audit"
	"github.com/elliott-davis/lightsout/internal/forge"
	"github.com/elliott-davis/lightsout/internal/store"
)

// Errors. Callers branch on them with errors.Is.
var (
	// ErrExists means a recipe is already accepted for the repository. Flag it before proposing another.
	ErrExists = errors.New("innerloop: an accepted recipe exists")
	// ErrNotAccepted means the evidence does not support accepting the recipe. The record is unchanged.
	ErrNotAccepted = errors.New("innerloop: recipe not accepted")
	// ErrStale means the recipe, its digest or its generation is not the current one.
	ErrStale = errors.New("innerloop: stale recipe")
	// ErrNotGreen is what a [CIResults] returns when the SHA has no green run.
	ErrNotGreen = errors.New("innerloop: no green CI run")
)

// GreenRun is a completed, green CI run of a SHA.
type GreenRun struct {
	SHA         string
	Branch      string
	RunRef      string
	CompletedAt time.Time
}

// CIResults reads the CI results of record. The production reader must be the gate-of-record evaluation, where a
// foreign check with the same name never counts (WI-32): a recipe is accepted only on a result the factory itself would
// merge on. Green returns [ErrNotGreen] for a SHA without a green run.
type CIResults interface {
	Green(ctx context.Context, repo forge.RepoID, sha string) (GreenRun, error)
}

// State is where a recipe is in its life.
type State string

// Recipe states.
const (
	StateProposed State = "proposed"
	StateAccepted State = "accepted"
	StateFlagged  State = "flagged"
)

// Reproduction is the evidence that a session ran the recipe at a SHA.
type Reproduction struct {
	RecipeDigest string
	SHA          string
	GreenRunRef  string
	Session      string
	Passed       bool
}

// Mode is how a coder is told to work.
type Mode string

// Guidance modes.
const (
	ModeRecipe Mode = "recipe"
	ModeCI     Mode = "ci"
)

// Guidance is what a coder is told about the inner loop of a repository.
type Guidance struct {
	Mode       Mode
	Recipe     *Recipe
	Digest     string
	Generation int
}

// Deps are the service's dependencies. All are required.
type Deps struct {
	Store store.Store
	CI    CIResults
	Now   func() time.Time
	// Identity is the factory's own workload identity, the actor of its audit entries.
	Identity string
	// BuildVersion is the factory build version, the template version of those entries.
	BuildVersion string
}

// Config configures the service.
type Config struct {
	// MaxGreenAge is how old the green run of an accepted recipe may be. The default is 14 days.
	MaxGreenAge time.Duration
}

const (
	defaultMaxGreenAge = 14 * 24 * time.Hour
	schemaVersion      = 1
	payloadVersion     = 1
)

// Service keeps the recipes. It is safe for concurrent use.
type Service struct {
	d   Deps
	cfg Config
}

// New returns a service.
func New(d Deps, cfg Config) (*Service, error) {
	switch {
	case d.Store == nil:
		return nil, errors.New("new innerloop service: nil store")
	case d.CI == nil:
		return nil, errors.New("new innerloop service: nil CI results")
	case d.Now == nil:
		return nil, errors.New("new innerloop service: nil clock")
	case d.Identity == "" || d.BuildVersion == "":
		return nil, errors.New("new innerloop service: empty identity or build version")
	case cfg.MaxGreenAge < 0:
		return nil, errors.New("new innerloop service: negative max green age")
	}
	if cfg.MaxGreenAge == 0 {
		cfg.MaxGreenAge = defaultMaxGreenAge
	}
	return &Service{d: d, cfg: cfg}, nil
}

type evidence struct {
	GreenRunRef       string    `json:"green_run_ref,omitzero"`
	GreenSHA          string    `json:"green_sha,omitzero"`
	GreenBranch       string    `json:"green_branch,omitzero"`
	GreenCompletedAt  time.Time `json:"green_completed_at,omitzero"`
	ReproSession      string    `json:"repro_session,omitzero"`
	ReproSHA          string    `json:"repro_sha,omitzero"`
	ReproRecipeDigest string    `json:"repro_recipe_digest,omitzero"`
	AcceptedAt        time.Time `json:"accepted_at,omitzero"`
}

type record struct {
	V                 int      `json:"v"`
	State             State    `json:"state"`
	Recipe            Recipe   `json:"recipe"`
	Digest            string   `json:"digest"`
	Generation        int      `json:"generation"`
	Evidence          evidence `json:"evidence"`
	FlagReason        string   `json:"flag_reason,omitzero"`
	FlaggedGeneration int      `json:"flagged_generation,omitzero"`
}

func decode(row store.Row) (record, error) {
	var rec record
	if row.Kind != store.KindRecipe || row.SchemaVersion != schemaVersion {
		return rec, fmt.Errorf("decode recipe row: kind %q schema %d", string(row.Kind), row.SchemaVersion)
	}
	if err := json.Unmarshal(row.Payload, &rec); err != nil {
		return record{}, fmt.Errorf("decode recipe row: %w", err)
	}
	if rec.V != payloadVersion || rec.Digest != rec.Recipe.Digest() || rec.Digest != row.CurrentRevision || string(rec.Recipe.Repo) != row.ID {
		return record{}, errors.New("decode recipe row: payload does not match its row")
	}
	return rec, nil
}

func (s *Service) put(ctx context.Context, tx store.Txn, repo forge.RepoID, rec *record, version store.Version, prevRevision string) error {
	rec.V = payloadVersion
	payload, err := json.Marshal(rec)
	if err != nil {
		return fmt.Errorf("encode recipe row: %w", err)
	}
	row := store.Row{
		Kind: store.KindRecipe, ID: string(repo), Repo: string(repo), CurrentRevision: rec.Digest,
		SchemaVersion: schemaVersion, Payload: payload,
	}
	if _, err = tx.Put(ctx, row, version, prevRevision); err != nil {
		return fmt.Errorf("put recipe row: %w", err)
	}
	return nil
}

// appendAudit records a transition in the decision chain, in the transaction that makes it (NFR-4).
func (s *Service) appendAudit(ctx context.Context, tx store.Txn, rec *record) error {
	attrs := map[string]string{
		"digest":     rec.Digest,
		"generation": strconv.Itoa(rec.Generation),
	}
	for k, v := range map[string]string{"sha": rec.Evidence.ReproSHA, "run_ref": rec.Evidence.GreenRunRef, "session": rec.Evidence.ReproSession} {
		if v != "" {
			attrs[k] = v
		}
	}
	if rec.State == StateFlagged {
		attrs["flagged_generation"] = strconv.Itoa(rec.FlaggedGeneration)
	}
	_, err := tx.Append(ctx, audit.Record{
		Actor:           audit.Actor{Kind: audit.ActorFactory, ID: s.d.Identity},
		TemplateVersion: s.d.BuildVersion,
		Subject:         audit.Subject{Kind: audit.SubjectRepo, Repo: string(rec.Recipe.Repo), ID: rec.Recipe.Branch},
		Action:          audit.ActionStateTransition,
		Target:          "recipe:" + string(rec.State),
		Outcome:         "ok",
		Attrs:           attrs,
	})
	if err != nil {
		return fmt.Errorf("append recipe audit entry: %w", err)
	}
	return nil
}

// current reads the recipe row under an update lock. A missing row returns found false.
func (s *Service) current(ctx context.Context, tx store.Txn, repo forge.RepoID) (rec record, row store.Row, found bool, err error) {
	row, err = tx.GetForUpdate(ctx, store.KindRecipe, string(repo))
	if errors.Is(err, store.ErrNotFound) {
		return record{}, store.Row{}, false, nil
	}
	if err != nil {
		return record{}, store.Row{}, false, fmt.Errorf("get recipe row: %w", err)
	}
	rec, err = decode(row)
	return rec, row, err == nil, err
}

// Propose records r as proposed and returns its digest. It returns [ErrExists] while an accepted recipe exists. It is
// allowed when no recipe exists, when one is proposed (the new proposal replaces it, and the same recipe again is a
// no-op) and when the current one is flagged; the generation is carried forward, so a later acceptance moves it on.
func (s *Service) Propose(ctx context.Context, r Recipe) (string, error) {
	if err := r.Validate(); err != nil {
		return "", err
	}
	r = r.clone()
	digest := r.Digest()
	err := s.d.Store.Tx(ctx, func(ctx context.Context, tx store.Txn) error {
		cur, row, found, err := s.current(ctx, tx, r.Repo)
		if err != nil {
			return err
		}
		next := record{State: StateProposed, Recipe: r, Digest: digest}
		var version store.Version
		var prevRev string
		if found {
			switch {
			case cur.State == StateAccepted:
				return ErrExists
			case cur.State == StateProposed && cur.Digest == digest:
				return nil
			}
			next.Generation = cur.Generation
			version, prevRev = row.Version, row.CurrentRevision
		}
		if perr := s.put(ctx, tx, r.Repo, &next, version, prevRev); perr != nil {
			return perr
		}
		return s.appendAudit(ctx, tx, &next)
	})
	if err != nil {
		return "", fmt.Errorf("propose recipe: %w", err)
	}
	return digest, nil
}

func notAccepted(cause error) error { return fmt.Errorf("%w: %w", ErrNotAccepted, cause) }

// checkAccept checks what needs only the record and the reproduction.
func checkAccept(rec record, digest string, repro Reproduction) error {
	switch {
	case rec.State != StateProposed:
		return fmt.Errorf("the recipe is %s, not proposed", rec.State)
	case rec.Digest != digest:
		return errors.New("the recipe is not the one proposed")
	case repro.RecipeDigest != digest:
		return errors.New("the reproduction ran another recipe")
	case !repro.Passed:
		return errors.New("the reproduction failed")
	case !validForgeKey(repro.Session) || !validForgeKey(repro.GreenRunRef):
		return errors.New("the reproduction names no session or run")
	}
	return nil
}

// checkGreen checks the green run read now against the reproduction and the recipe.
func (s *Service) checkGreen(g GreenRun, rec record, repro Reproduction, now time.Time) error {
	switch {
	case g.SHA != repro.SHA:
		return errors.New("the green run is for another SHA than the reproduction's")
	case g.RunRef != repro.GreenRunRef:
		return errors.New("the green run is not the one the reproduction named")
	case g.Branch != rec.Recipe.Branch:
		return errors.New("the green run is not on the recipe's branch")
	case g.CompletedAt.IsZero() || g.CompletedAt.After(now):
		return errors.New("the green run has no valid completion time")
	case now.Sub(g.CompletedAt) > s.cfg.MaxGreenAge:
		return errors.New("the green run is too old")
	}
	return nil
}

// Accept accepts the proposed recipe with digest after a session reproduced it (AGT-8). The recipe is accepted only if
// the reproduction passed, ran this recipe at repro.SHA, and CI results of record, read now, show a green run of that
// SHA on the recipe's branch, the run the reproduction named, completed within MaxGreenAge. The generation then moves
// on by one. Any other outcome is [ErrNotAccepted] wrapping the cause, and the record is unchanged.
func (s *Service) Accept(ctx context.Context, repo forge.RepoID, digest string, repro Reproduction) error {
	if !validForgeKey(string(repo)) {
		return fmt.Errorf("accept recipe: %w: repo", ErrInvalid)
	}
	var before record
	var version store.Version
	if err := s.d.Store.Tx(ctx, func(ctx context.Context, tx store.Txn) error {
		rec, row, found, err := s.current(ctx, tx, repo)
		if err != nil {
			return err
		}
		if !found {
			return notAccepted(errors.New("no recipe is proposed"))
		}
		before, version = rec, row.Version
		return nil
	}); err != nil {
		return fmt.Errorf("accept recipe: %w", err)
	}
	if err := checkAccept(before, digest, repro); err != nil {
		return fmt.Errorf("accept recipe: %w", notAccepted(err))
	}
	// CI is read outside the transaction, and the record is re-read and compared below.
	green, err := s.d.CI.Green(ctx, repo, repro.SHA)
	if err != nil {
		return fmt.Errorf("accept recipe: %w", notAccepted(fmt.Errorf("read the green run: %w", err)))
	}
	err = s.d.Store.Tx(ctx, func(ctx context.Context, tx store.Txn) error {
		rec, row, found, cerr := s.current(ctx, tx, repo)
		if cerr != nil {
			return cerr
		}
		if !found || row.Version != version {
			return notAccepted(errors.New("the recipe changed while it was checked"))
		}
		now := s.d.Now()
		if cerr = checkAccept(rec, digest, repro); cerr != nil {
			return notAccepted(cerr)
		}
		if cerr = s.checkGreen(green, rec, repro, now); cerr != nil {
			return notAccepted(cerr)
		}
		next := rec
		next.State = StateAccepted
		next.Generation = rec.Generation + 1
		next.Evidence = evidence{
			GreenRunRef: green.RunRef, GreenSHA: green.SHA, GreenBranch: green.Branch, GreenCompletedAt: green.CompletedAt.UTC(),
			ReproSession: repro.Session, ReproSHA: repro.SHA, ReproRecipeDigest: repro.RecipeDigest, AcceptedAt: now.UTC(),
		}
		if perr := s.put(ctx, tx, repo, &next, row.Version, row.CurrentRevision); perr != nil {
			return perr
		}
		return s.appendAudit(ctx, tx, &next)
	})
	if errors.Is(err, store.ErrConflict) {
		err = notAccepted(err)
	}
	if err != nil {
		return fmt.Errorf("accept recipe: %w", err)
	}
	return nil
}

// Flag marks the accepted recipe with digest and generation as no longer working, so coders fall back to CI (AGT-8). It
// returns [ErrStale], and changes nothing, unless the record is accepted with exactly that digest and generation: a
// report about an earlier generation cannot flag its replacement.
func (s *Service) Flag(ctx context.Context, repo forge.RepoID, digest string, generation int, reason string) error {
	if !validForgeKey(string(repo)) || !validLine(reason, maxReason, false) {
		return fmt.Errorf("flag recipe: %w", ErrInvalid)
	}
	err := s.d.Store.Tx(ctx, func(ctx context.Context, tx store.Txn) error {
		rec, row, found, err := s.current(ctx, tx, repo)
		if err != nil {
			return err
		}
		if !found || rec.State != StateAccepted || rec.Digest != digest || rec.Generation != generation {
			return ErrStale
		}
		next := rec
		next.State = StateFlagged
		next.FlagReason = reason
		next.FlaggedGeneration = generation
		if perr := s.put(ctx, tx, repo, &next, row.Version, row.CurrentRevision); perr != nil {
			return perr
		}
		return s.appendAudit(ctx, tx, &next)
	})
	if err != nil {
		return fmt.Errorf("flag recipe: %w", err)
	}
	return nil
}

// ForCoder says how a coder should work in the repository: with the recipe if one is accepted, and otherwise by pushing
// and waiting for gate-of-record CI.
func (s *Service) ForCoder(ctx context.Context, repo forge.RepoID) (Guidance, error) {
	if !validForgeKey(string(repo)) {
		return Guidance{}, fmt.Errorf("recipe for coder: %w: repo", ErrInvalid)
	}
	g := Guidance{Mode: ModeCI}
	err := s.d.Store.Tx(ctx, func(ctx context.Context, tx store.Txn) error {
		g = Guidance{Mode: ModeCI}
		row, err := tx.Get(ctx, store.KindRecipe, string(repo))
		if errors.Is(err, store.ErrNotFound) {
			return nil
		}
		if err != nil {
			return fmt.Errorf("get recipe row: %w", err)
		}
		rec, err := decode(row)
		if err != nil {
			return err
		}
		if rec.State == StateAccepted {
			r := rec.Recipe.clone()
			g = Guidance{Mode: ModeRecipe, Recipe: &r, Digest: rec.Digest, Generation: rec.Generation}
		}
		return nil
	})
	if err != nil {
		return Guidance{}, fmt.Errorf("recipe for coder: %w", err)
	}
	return g, nil
}
