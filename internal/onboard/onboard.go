// Copyright 2026 The Lightsout Authors
// SPDX-License-Identifier: Apache-2.0

package onboard

import (
	"context"
	"errors"
	"fmt"
	"io/fs"

	"github.com/elliott-davis/lightsout/internal/codeowners"
	"github.com/elliott-davis/lightsout/internal/contract"
	"github.com/elliott-davis/lightsout/internal/forge"
	"github.com/elliott-davis/lightsout/internal/yamlsafe"
)

// TreeReader reads the tracked tree of a repository at a commit. It is the shape [codeowners.TreeReader] has.
type TreeReader interface {
	Tree(ctx context.Context, repo forge.RepoID, sha string) (fs.FS, error)
}

// RepoResolver turns the "owner/name" of a reusable workflow's repository into the forge's stable repository ID, as
// the forge reports it now. A repository it does not know is [forge.ErrNotFound]. The production adapter is a
// follow-up (docs/design/onboard.md). The fullName comes from untrusted repository content: the onboarder validates it
// as owner/name (a GitHub owner and repository name) before the call, but the resolver must not trust it further.
type RepoResolver interface {
	RepoID(ctx context.Context, fullName string) (forge.RepoID, error)
}

// Request asks for a draft of one repository's first contract.
type Request struct {
	Repo forge.RepoID
	// SHA is the full commit SHA the repository is read at. It is checked before anything is read.
	SHA string
	// Gates is the install's gate registry (install.Config.RegisteredGates): the only source of a gate's producer,
	// workflow ID, revision and check ID.
	Gates    []contract.GateRef
	Baseline contract.Baseline
	Defaults contract.Defaults
}

// Status says how a job of a workflow was classified.
type Status string

// Statuses of a [Mapping].
const (
	StatusMapped         Status = "mapped"           // a pinned reusable workflow whose checks are registered: drafted
	StatusInRepoUnpinned Status = "in-repo-unpinned" // registered, but an in-repo workflow runs at the candidate and never matches a pin
	StatusUnregistered   Status = "unregistered"     // no registered gate matches
	StatusAmbiguous      Status = "ambiguous"        // two registered gates have the same check ID
	StatusUnsuitable     Status = "unsuitable"       // a shape that cannot be a gate
	StatusUnparseable    Status = "unparseable"      // the workflow did not parse
)

// Mapping is what the onboarder decided about one job.
type Mapping struct {
	Workflow string // the workflow file, repository-relative
	Job      string // the job's key, escaped
	Uses     string // the reusable workflow the job calls, escaped; empty for a job with steps
	Status   Status
	// Gates are the registered gates a mapped job maps to, sorted by check ID.
	Gates  []contract.GateRef
	Reason string // escaped and bounded
}

// Blocker codes. A blocker means there is no draft.
const (
	BlockerCodeownersInvalid = "codeowners-invalid"
	BlockerNoOwners          = "no-owners"
	BlockerContractExists    = "contract-exists"
	BlockerNoGates           = "no-gates"
)

// Blocker is a reason there is no draft.
type Blocker struct {
	Code   string
	Detail string // escaped and bounded
}

// Result is what [Prepare] found.
type Result struct {
	// Contract is the draft .factory.yaml, nil when there is a blocker.
	Contract []byte
	Mappings []Mapping
	Blockers []Blocker
	// Owners are the owners of .factory.yaml: the people who could sponsor the draft.
	Owners []codeowners.Owner
	// Generated and Skipped are the patterns of .gitattributes marked linguist-generated: those that pass the glob
	// validation (and go in the draft) and those that do not (escaped).
	Generated, Skipped []string
}

const (
	maxDetail = 300
	maxName   = 128
)

// Prepare reads the repository at req.SHA and drafts its first contract.
//
// Mappings are always returned, so an owner sees what was considered. The draft is returned only when there is no
// blocker, and only after it has passed the same parse, load and compile the factory applies to a contract; a draft
// that fails them is an error, never a result.
//
// Everything read from the tree is untrusted (SEC-1). A symlink anywhere on the path of a file read, a tree that
// cannot report symlinks, or a workflow count or size over the bounds is an error. A resolver error is an error,
// except [forge.ErrNotFound], which makes that job unregistered.
func Prepare(ctx context.Context, tr TreeReader, rr RepoResolver, req Request) (*Result, error) {
	if tr == nil || rr == nil {
		return nil, errors.New("prepare onboarding: nil tree reader or repository resolver")
	}
	if !fullSHA(req.SHA) {
		return nil, fmt.Errorf("prepare onboarding: %s is not a full commit SHA: %w", yamlsafe.Quote(req.SHA), forge.ErrInvalid)
	}
	if err := ctx.Err(); err != nil {
		return nil, fmt.Errorf("prepare onboarding: %w", err)
	}
	tree, err := tr.Tree(ctx, req.Repo, req.SHA)
	if err != nil {
		return nil, fmt.Errorf("prepare onboarding: read tree at %s: %w", req.SHA, err)
	}
	if _, ok := tree.(fs.ReadLinkFS); !ok {
		return nil, fmt.Errorf("prepare onboarding: tree cannot report symlinks (no Lstat): %w", forge.ErrUnsupported)
	}

	res := &Result{}
	files, err := readWorkflows(tree)
	if err != nil {
		return nil, fmt.Errorf("prepare onboarding: %w", err)
	}
	m := &mapper{rr: rr, req: req, repos: map[string]repoLookup{}}
	m.countNames(files)
	var gates []contract.GateRef
	for _, f := range files {
		ms, merr := m.mapFile(ctx, f)
		if merr != nil {
			return nil, fmt.Errorf("prepare onboarding: %w", merr)
		}
		for _, mp := range ms {
			if mp.Status == StatusMapped {
				gates = append(gates, mp.Gates...)
			}
			res.Mappings = append(res.Mappings, mp)
		}
	}
	gates = dedupeGates(gates)

	if err = checkOwners(ctx, tr, req, res); err != nil {
		return nil, fmt.Errorf("prepare onboarding: %w", err)
	}
	if _, serr := fs.Lstat(tree, contract.FileName); serr == nil {
		res.Blockers = append(res.Blockers, Blocker{Code: BlockerContractExists, Detail: "the repository already has a root " + contract.FileName})
	} else if !errors.Is(serr, fs.ErrNotExist) {
		return nil, fmt.Errorf("prepare onboarding: look for %s: %w", contract.FileName, serr)
	}
	if len(gates) == 0 {
		res.Blockers = append(res.Blockers, Blocker{Code: BlockerNoGates, Detail: "no job of a workflow maps to a registered gate pinned at a full commit SHA"})
	}

	res.Generated, res.Skipped, err = readGenerated(tree)
	if err != nil {
		return nil, fmt.Errorf("prepare onboarding: %w", err)
	}
	if len(res.Blockers) > 0 {
		return res, nil
	}
	data := render(gates, res.Generated)
	if err = selfCheck(ctx, data, req); err != nil {
		return nil, fmt.Errorf("prepare onboarding: the draft does not pass the contract checks: %w", err)
	}
	res.Contract = data
	return res, nil
}

// checkOwners loads CODEOWNERS and records the owners of the contract file, or the blocker that says why there are none.
func checkOwners(ctx context.Context, tr TreeReader, req Request, res *Result) error {
	file, err := codeowners.Load(ctx, tr, req.Repo, req.SHA)
	var pe *codeowners.ParseError
	switch {
	case errors.As(err, &pe):
		res.Blockers = append(res.Blockers, Blocker{Code: BlockerCodeownersInvalid, Detail: yamlsafe.Escape(pe.Error(), maxDetail)})
		return nil
	case err != nil:
		return err
	}
	owners, _, err := file.Owners(ctx, contract.FileName)
	if err != nil {
		return fmt.Errorf("owners of %s: %w", contract.FileName, err)
	}
	if len(owners) == 0 {
		res.Blockers = append(res.Blockers, Blocker{Code: BlockerNoOwners, Detail: "CODEOWNERS names no owner for " + contract.FileName + ", so no one can sponsor a draft"})
		return nil
	}
	res.Owners = owners
	return nil
}

func fullSHA(s string) bool {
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
