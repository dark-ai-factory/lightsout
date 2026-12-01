// Copyright 2026 The Lightsout Authors
// SPDX-License-Identifier: Apache-2.0

package candidates

import (
	"context"
	"errors"
	"fmt"
	"io/fs"
	"log/slog"
	"slices"

	"github.com/elliott-davis/lightsout/internal/acceptance"
	"github.com/elliott-davis/lightsout/internal/candidate"
	"github.com/elliott-davis/lightsout/internal/forge"
)

// Forge is what the picker reads from the forge.
type Forge interface {
	GetRepo(ctx context.Context, repo forge.RepoID) (forge.Repo, error)
	ResolveRef(ctx context.Context, repo forge.RepoID, ref string) (string, error)
	Commits(ctx context.Context, repo forge.RepoID, base, head string) ([]forge.Commit, error)
	Tree(ctx context.Context, repo forge.RepoID, sha string) (fs.FS, error)
}

// Artifacts says which artifact digest CI claims to have built from a commit. The claim is untrusted until the
// [candidate.ArtifactVerifier] checks it. The WI-25b gate-of-record reader is the production one.
type Artifacts interface {
	ClaimedArtifact(ctx context.Context, repo forge.RepoID, sha string) (digest string, ok bool, err error)
}

// Deps are the picker's collaborators. All are required.
type Deps struct {
	Forge     Forge
	Artifacts Artifacts
	Verifier  candidate.ArtifactVerifier
	// ForgeName is the forge name in an artifact claim, such as "github".
	ForgeName string
	Logger    *slog.Logger
}

// Config configures a [Picker].
type Config struct {
	// MaxWalk bounds how many commits one pick qualifies. Default 32; below 2 is an error.
	MaxWalk int
	// AncestryCache is how many ancestry answers the picker remembers. 0 means the default (4096); negative is an error.
	AncestryCache int
}

const (
	defaultMaxWalk       = 32
	defaultAncestryCache = 4096
)

// ErrBadRequest says a [acceptance.CandidateRequest] is malformed. It is not [acceptance.ErrCandidateUnavailable]:
// waiting cannot fix it.
var ErrBadRequest = errors.New("candidates: malformed candidate request")

// Picker implements [acceptance.Candidates] (PIP-3).
type Picker struct {
	d       Deps
	maxWalk int
	anc     Ancestry
}

var _ acceptance.Candidates = (*Picker)(nil)

// New returns a picker.
func New(d Deps, cfg Config) (*Picker, error) {
	switch {
	case d.Forge == nil:
		return nil, errors.New("candidates: nil forge")
	case d.Artifacts == nil:
		return nil, errors.New("candidates: nil artifacts")
	case d.Verifier == nil:
		return nil, errors.New("candidates: nil verifier")
	case d.ForgeName == "":
		return nil, errors.New("candidates: empty forge name")
	case d.Logger == nil:
		return nil, errors.New("candidates: nil logger")
	case cfg.MaxWalk < 0 || cfg.MaxWalk == 1:
		return nil, errors.New("candidates: MaxWalk must be at least 2")
	case cfg.AncestryCache < 0:
		return nil, errors.New("candidates: AncestryCache must not be negative")
	}
	if cfg.MaxWalk == 0 {
		cfg.MaxWalk = defaultMaxWalk
	}
	if cfg.AncestryCache == 0 {
		cfg.AncestryCache = defaultAncestryCache
	}
	return &Picker{d: d, maxWalk: cfg.MaxWalk, anc: Ancestry{Forge: d.Forge, Cache: NewAncestryCache(cfg.AncestryCache)}}, nil
}

// Candidate picks the earliest commit on the default branch's first-parent line, at or after the newest merge, that
// contains every merge, has a verified artifact and serves the switch on (PIP-3, PIP-14).
//
// The newest merge S is found by a tournament over the merges, which must be linear (each contains the one before);
// every merge must be contained in S and S in the default branch's head. The commits tried are S and then the
// first-parent commits after it, oldest first, ending with the head; when the forge cannot list them completely, or S
// is not on the head's first-parent line, only the head is tried. A walk longer than MaxWalk tries its first
// MaxWalk-1 commits and the head. When none qualifies the error wraps [acceptance.ErrCandidateUnavailable]; a failed
// read does not.
func (p *Picker) Candidate(ctx context.Context, req acceptance.CandidateRequest) (acceptance.Candidate, error) {
	if err := validate(req); err != nil {
		return acceptance.Candidate{}, err
	}
	repo, err := p.d.Forge.GetRepo(ctx, req.Repo)
	if err != nil {
		return acceptance.Candidate{}, fmt.Errorf("read the repository: %w", err)
	}
	head, err := p.d.Forge.ResolveRef(ctx, req.Repo, "refs/heads/"+repo.DefaultBranch)
	if err != nil {
		return acceptance.Candidate{}, fmt.Errorf("resolve the default branch: %w", err)
	}
	if !fullSHA.MatchString(head) {
		return acceptance.Candidate{}, errors.New("candidates: the default branch head is not a full SHA")
	}
	newest, err := p.newestMerge(ctx, req.Repo, req.Contains, head)
	if err != nil {
		return acceptance.Candidate{}, err
	}
	list, err := p.toTry(ctx, req.Repo, newest, head)
	if err != nil {
		return acceptance.Candidate{}, err
	}
	for _, sha := range list {
		cand, ok, qerr := p.qualify(ctx, req, sha)
		if qerr != nil {
			return acceptance.Candidate{}, qerr
		}
		if ok {
			return cand, nil
		}
	}
	return acceptance.Candidate{}, fmt.Errorf("%w: no commit qualifies", acceptance.ErrCandidateUnavailable)
}

func validate(req acceptance.CandidateRequest) error {
	switch {
	case req.Repo == "":
		return fmt.Errorf("%w: no repository", ErrBadRequest)
	case !acceptance.ValidSwitchText(req.SwitchKey):
		// The same predicate as the configuration's, so the picker never builds a config the holdout store rejects.
		return fmt.Errorf("%w: the switch key is not valid text", ErrBadRequest)
	case len(req.Contains) == 0:
		return fmt.Errorf("%w: no merges", ErrBadRequest)
	}
	for i, sha := range req.Contains {
		switch {
		case !fullSHA.MatchString(sha):
			return fmt.Errorf("%w: a merge is not a full SHA", ErrBadRequest)
		case i > 0 && sha <= req.Contains[i-1]:
			return fmt.Errorf("%w: merges are not sorted and distinct", ErrBadRequest)
		}
	}
	return nil
}

// newestMerge finds the merge that contains all the others, and proves that every merge is on the head's history.
func (p *Picker) newestMerge(ctx context.Context, repo forge.RepoID, merges []string, head string) (string, error) {
	s := merges[0]
	for _, m := range merges[1:] {
		newer, err := p.anc.Contains(ctx, repo, s, m)
		if err != nil {
			return "", err
		}
		if newer {
			s = m
			continue
		}
		older, err := p.anc.Contains(ctx, repo, m, s)
		if err != nil {
			return "", err
		}
		if !older {
			return "", fmt.Errorf("%w: the merges are not linear", acceptance.ErrCandidateUnavailable)
		}
	}
	for _, m := range merges {
		ok, err := p.anc.Contains(ctx, repo, m, s)
		if err != nil {
			return "", err
		}
		if !ok {
			return "", fmt.Errorf("%w: a merge is not contained in the newest merge", acceptance.ErrCandidateUnavailable)
		}
	}
	ok, err := p.anc.Contains(ctx, repo, s, head)
	if err != nil {
		return "", err
	}
	if !ok {
		return "", fmt.Errorf("%w: the newest merge is not on the default branch", acceptance.ErrCandidateUnavailable)
	}
	return s, nil
}

// toTry lists the commits to qualify, in order.
func (p *Picker) toTry(ctx context.Context, repo forge.RepoID, s, head string) ([]string, error) {
	if s == head {
		return []string{head}, nil
	}
	cs, err := p.d.Forge.Commits(ctx, repo, s, head)
	if errors.Is(err, forge.ErrIncomplete) {
		return []string{head}, nil
	}
	if err != nil {
		return nil, fmt.Errorf("list commits after the newest merge: %w", err)
	}
	bySHA := make(map[string]forge.Commit, len(cs))
	for i := range cs {
		bySHA[cs[i].SHA] = cs[i]
	}
	// Walk the first-parent line back from the head. Only a line that reaches S counts: a merge that came in through a
	// second parent has no first-parent commits to try.
	var walked []string
	reached := false
	for cur, ok := bySHA[head]; ok; cur, ok = bySHA[cur.Parents[0]] {
		walked = append(walked, cur.SHA)
		if len(cur.Parents) == 0 || len(walked) > len(bySHA) {
			break
		}
		if cur.Parents[0] == s {
			reached = true
			break
		}
	}
	if !reached {
		return []string{head}, nil
	}
	slices.Reverse(walked)
	list := append([]string{s}, walked...)
	if len(list) > p.maxWalk {
		list = append(list[:p.maxWalk-1:p.maxWalk-1], head)
	}
	return list, nil
}

// qualify checks one commit: a claimed artifact the verifier vouches for, and a switch that can be served on.
func (p *Picker) qualify(ctx context.Context, req acceptance.CandidateRequest, sha string) (acceptance.Candidate, bool, error) {
	digest, ok, err := p.d.Artifacts.ClaimedArtifact(ctx, req.Repo, sha)
	if err != nil {
		return acceptance.Candidate{}, false, fmt.Errorf("read the artifact claim: %w", err)
	}
	if !ok || !sha256Ref.MatchString(digest) {
		p.skip(ctx, sha, "no_artifact")
		return acceptance.Candidate{}, false, nil
	}
	claim := candidate.ArtifactClaim{Forge: p.d.ForgeName, Repo: req.Repo, Source: sha, Digest: digest}
	prov, err := p.d.Verifier.VerifyArtifact(ctx, claim)
	switch {
	case errors.Is(err, candidate.ErrUnverifiedArtifact):
		p.skip(ctx, sha, "artifact_unverified")
		return acceptance.Candidate{}, false, nil
	case err != nil:
		return acceptance.Candidate{}, false, fmt.Errorf("verify the artifact: %w", err)
	case prov.ArtifactClaim != claim:
		p.skip(ctx, sha, "artifact_claim_differs")
		return acceptance.Candidate{}, false, nil
	}
	cfg, err := SwitchConfigAt(ctx, p.d.Forge, req.Repo, sha, req.SwitchKey)
	if errors.Is(err, ErrNotServable) {
		p.skip(ctx, sha, "switch_not_servable")
		return acceptance.Candidate{}, false, nil
	}
	if err != nil {
		return acceptance.Candidate{}, false, err
	}
	text, err := cfg.Canonical()
	if err != nil {
		return acceptance.Candidate{}, false, fmt.Errorf("encode the switch configuration: %w", err)
	}
	return acceptance.Candidate{
		SHA: sha, ArtifactDigest: digest, SwitchConfigDigest: acceptance.SwitchConfigDigest(text), SwitchConfig: text,
	}, true, nil
}

func (p *Picker) skip(ctx context.Context, sha, reason string) {
	p.d.Logger.DebugContext(ctx, "acceptance_candidate_skipped", "sha", sha, "reason", reason)
}
