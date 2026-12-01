// Copyright 2026 The Lightsout Authors
// SPDX-License-Identifier: Apache-2.0

package shape

import (
	"context"
	"errors"
	"io/fs"

	"github.com/elliott-davis/lightsout/internal/codeowners"
	"github.com/elliott-davis/lightsout/internal/contract"
	"github.com/elliott-davis/lightsout/internal/forge"
)

// ErrInvalidInput is wrapped by the errors [Collect] returns for input it refuses: a malformed identity or SHA, a
// group the pull request is not (exactly once) a member of, or trusted input that does not belong together.
var ErrInvalidInput = errors.New("shape: invalid input")

// ErrNotMember is wrapped by [Collect] errors when the candidate is not the merge commit of the group's chain for the
// member: its parents are not exactly the member's baseline and head, in that order. A wrong but valid ancestor, another
// member's candidate or a rebuilt candidate must never be judged.
var ErrNotMember = errors.New("shape: candidate is not the member's merge commit")

// Forge is what [Collect] reads. The fake and the GitHub adapter satisfy it.
type Forge interface {
	// Compare is the changed-file list of headSHA against the merge base, with renames reporting both paths.
	Compare(ctx context.Context, repo forge.RepoID, baseSHA, headSHA string) ([]forge.ChangedFile, error)
	// Commits lists the commits reachable from headSHA and not from baseSHA, oldest first.
	Commits(ctx context.Context, repo forge.RepoID, baseSHA, headSHA string) ([]forge.Commit, error)
	// Tree is the tracked tree at a full commit SHA. It must report symlinks without following them.
	Tree(ctx context.Context, repo forge.RepoID, sha string) (fs.FS, error)
}

// Trusted is the policy a change is judged by. Every part is read at the active policy revision, never from the
// change (SEC-10): see activation.Active.
type Trusted struct {
	// Policy is compiled at the active policy revision.
	Policy *contract.Policy
	// Owners is the CODEOWNERS at the same revision. It is nil if and only if OwnersErr is set.
	Owners *codeowners.File
	// OwnersErr says the trusted CODEOWNERS could not be loaded or verified. The gates that need ownership fail,
	// and factory/codeowners reports it.
	OwnersErr error
}

// Input identifies the change and the live merge group it is judged in.
type Input struct {
	// Forge is the forge name, such as "github".
	Forge string
	Repo  forge.RepoID
	// Change is the pull request's issue node ID, the audit subject.
	Change string
	PR     int
	// Group is the merge group the caller just read. Its member for PR must be exactly one.
	Group forge.MergeGroup
}

// Snapshot is everything [Evaluate] needs, gathered once by [Collect]. It has no exported fields, and nothing
// outside this package can change it.
type Snapshot struct {
	forge  string
	repo   forge.RepoID
	change string
	pr     int

	prHead, baseline, candidate string
	policyRevision              string
	installRevision             string
	ownersRevision              string
	ownersErr                   bool

	// eff is nil when the paths could not be resolved: resolveErr then says why.
	eff        *contract.Effective
	resolveErr resolveFailure

	touched          []string // every path of the change, both sides of a rename, sorted
	protectedChanges []string // locations that changed without a protected file path showing it, sorted
	collided         []string // read-only paths that have a case or Unicode sibling, sorted
	indirect         []string // protected locations that are, or lie below, a symlink or a submodule, sorted
	linksTooComplex  bool     // the protected-link check ran out of budget: fail closed
	work             int      // diff and attribute-matching steps spent, for tests

	areas       []ownerArea
	groups      []exceptionGroup
	unowned     []string // read-only paths with no owner, sorted
	files       []fileShape
	handWritten int // lines of the files that count against the budget
	uncertain   bool
	budget      int
	budgetFrom  string
}

// resolveFailure says why a change's paths could not be resolved. The zero value means they were.
type resolveFailure string

const (
	resolveOK          resolveFailure = ""
	resolveInvalidPath resolveFailure = "invalid-path"
	resolveTooComplex  resolveFailure = "too-complex"
	resolveEmpty       resolveFailure = "empty-change"
)

// ownerArea is the set of leaf contracts a change touches that one CODEOWNERS rule owns, or one unowned contract.
type ownerArea struct {
	key       string
	contracts []string // sorted
	paths     []string // sorted
}

// exceptionGroup is the read-only paths one CODEOWNERS rule owns.
type exceptionGroup struct {
	key   string
	paths []string // sorted
}

// Reasons why a file does not count against the review budget.
const (
	exclContract   = "contract-generated"
	exclLinguist   = "linguist-generated"
	exclHeader     = "generated-header"
	exclLockfile   = "lockfile"
	exclFixture    = "fixture"
	exclBinaryBlob = "binary"
)

// fileShape is what the budget and the generated-source rule know about one changed file.
type fileShape struct {
	path, previous string
	// independent is evidence of generation that the change cannot supply: linguist-generated at the baseline, or a
	// generated header in the baseline's blob. The contract's own generated flag never counts.
	independent bool
	excluded    string // why the file does not count, or ""
	lines       int    // lines added plus deleted, 0 for an excluded or unevaluated file
	evaluated   bool
}
