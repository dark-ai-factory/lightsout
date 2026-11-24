// Copyright 2026 The Lightsout Authors
// SPDX-License-Identifier: Apache-2.0

package activation

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"errors"
	"fmt"
	"io/fs"
	"maps"
	"slices"
	"strings"

	"github.com/elliott-davis/lightsout/internal/codeowners"
	"github.com/elliott-davis/lightsout/internal/contract"
	"github.com/elliott-davis/lightsout/internal/forge"
	"github.com/elliott-davis/lightsout/internal/oracle"
	"github.com/elliott-davis/lightsout/internal/pathglob"
	"github.com/elliott-davis/lightsout/internal/store"
)

// Area is a set of paths owned by one rule of the trusted CODEOWNERS. Each area needs a decision of its own.
type Area struct {
	// Key is the trusted CODEOWNERS revision, its path and the winning rule's line.
	Key string
	// Paths are the repository paths to approve, sorted and unique.
	Paths []string
	// Revision is what an owner names to approve this area (the authz target's revision).
	Revision string
}

// changedFile is a contract file the proposal adds, edits or removes, for rendering.
type changedFile struct {
	path   string
	status string // added, modified or removed
	gates  []gateInfo
}

// gateInfo is one gate a changed contract declares, kept structured so each rendering escapes it its own way.
type gateInfo struct {
	kind      string // verify, union or oracle
	name      string
	ref       contract.GateRef
	mandatory bool
}

// Plan is the result of [Activator.Prepare]: everything one approval round is bound to. It is a snapshot and holds
// no authority: it is recomputed at every step that matters.
type Plan struct {
	repo       forge.RepoID
	pr         int
	rd         Forge // the forge as this call reads it: memoized per call
	nodeID     string
	head       string
	base       string // the trusted base
	mainHead   string
	generation int
	digest     string
	areas      []Area

	owners     *codeowners.File // the trusted CODEOWNERS, never the proposal's
	trusted    *contract.Policy
	trustedSet *contract.Set
	active     *policyState // nil at generation 0

	changed    []changedFile
	validation []string

	// stored is the change row as Prepare read it, with its current revision. Only meaningful to Approve, which
	// uses it when storedRev equals the digest.
	stored        *proposalState
	storedRev     string
	storedVersion store.Version

	// checked and registry are the evidence the validation produced: the contract files it validated and the
	// registry's answer for every gate it asked about.
	checked  []string
	registry []registryAnswer
}

// Digest is the plan digest: the identity every approval is bound to.
func (p *Plan) Digest() string { return p.digest }

// Areas returns a copy of the owner areas, sorted by key.
func (p *Plan) Areas() []Area {
	out := make([]Area, len(p.areas))
	for i, a := range p.areas {
		out[i] = Area{Key: a.Key, Paths: slices.Clone(a.Paths), Revision: a.Revision}
	}
	return out
}

// Head is the proposal's head commit.
func (p *Plan) Head() string { return p.head }

// TrustedBase is the commit whose policy governs the proposal: the active revision, or at generation 0 the head of
// the default branch.
func (p *Plan) TrustedBase() string { return p.base }

// Generation is the number of activations so far.
func (p *Plan) Generation() int { return p.generation }

func (p *Plan) areaByRevision(rev string) (Area, bool) {
	for _, a := range p.areas {
		if a.Revision == rev {
			return a, true
		}
	}
	return Area{}, false
}

func (p *Plan) areaByKey(key string) (Area, bool) {
	for _, a := range p.areas {
		if a.Key == key {
			return a, true
		}
	}
	return Area{}, false
}

// approvalPaths are the paths of every area, sorted and unique.
func (p *Plan) approvalPaths() []string {
	var out []string
	for _, a := range p.areas {
		out = append(out, a.Paths...)
	}
	slices.Sort(out)
	return slices.Compact(out)
}

// stored is what Prepare reads from the store.
type stored struct {
	active      *store.Row
	activeState policyState
	change      *store.Row
}

func (a *Activator) readStored(ctx context.Context, repo forge.RepoID, node string) (stored, error) {
	var s stored
	err := a.d.State.Tx(ctx, func(ctx context.Context, tx store.Txn) error {
		s.active, s.change = nil, nil // a retried transaction starts over
		active, err := tx.Get(ctx, store.KindRepo, string(repo))
		switch {
		case errors.Is(err, store.ErrNotFound):
		case err != nil:
			return fmt.Errorf("get repo row: %w", err)
		default:
			s.active = &active
		}
		change, err := tx.Get(ctx, store.KindChange, node)
		switch {
		case errors.Is(err, store.ErrNotFound):
		case err != nil:
			return fmt.Errorf("get change row: %w", err)
		default:
			s.change = &change
		}
		return nil
	})
	if err != nil {
		return stored{}, fmt.Errorf("read activation state: %w", err)
	}
	if s.active != nil {
		if s.activeState, err = decodePolicy(*s.active); err != nil {
			return stored{}, err
		}
	}
	return s, nil
}

// Prepare computes the plan for a pull request. It only reads. A policy outcome is a *[BlockedError]; everything
// else, including an incomplete forge answer, is a plain error that a retry may clear.
func (a *Activator) Prepare(ctx context.Context, repo forge.RepoID, pr int) (*Plan, error) {
	rd := newReader(a.d.Forge)
	// 1. Re-read the pull request.
	pull, err := rd.GetPullRequest(ctx, repo, pr)
	if err != nil {
		return nil, fmt.Errorf("get pull request: %w", err)
	}
	if pull.State != forge.PROpen {
		return nil, blocked(ReasonNotOpen)
	}
	defRef, err := a.defaultRef(ctx, repo)
	if err != nil {
		return nil, err
	}
	if "refs/heads/"+pull.BaseRef != defRef {
		return nil, blocked(ReasonWrongBase)
	}
	if !validDigest(pull.HeadSHA) {
		return nil, fmt.Errorf("pull request head %q is not a full commit SHA", pull.HeadSHA)
	}
	issue, err := rd.GetIssue(ctx, repo, pr)
	if err != nil {
		return nil, fmt.Errorf("get pull request issue: %w", err)
	}
	if !issue.IsPullRequest || issue.NodeID == "" {
		return nil, errors.New("the pull request has no issue node ID")
	}
	st, err := a.readStored(ctx, repo, issue.NodeID)
	if err != nil {
		return nil, err
	}
	var (
		p0    *proposalState
		p0Rev string
		p0Ver store.Version
	)
	if st.change != nil {
		cur, ok := decodeProposal(*st.change)
		if !ok {
			return nil, blocked(ReasonProductChange)
		}
		p0 = &cur
		p0Rev, p0Ver = st.change.CurrentRevision, st.change.Version
	}

	// 2. Trusted base, drift, trusted policy and ownership.
	mainHead, err := rd.ResolveRef(ctx, repo, defRef)
	if err != nil {
		return nil, fmt.Errorf("resolve default branch head: %w", err)
	}
	p := &Plan{rd: rd, repo: repo, pr: pr, nodeID: issue.NodeID, head: pull.HeadSHA, mainHead: mainHead, base: mainHead, stored: p0, storedRev: p0Rev, storedVersion: p0Ver}
	if st.active != nil {
		p.base, p.generation, p.active = st.active.CurrentRevision, st.activeState.Generation, &st.activeState
	}
	if lerr := a.loadTrusted(ctx, p); lerr != nil {
		return nil, lerr
	}
	if berr := a.checkActiveBase(ctx, p); berr != nil {
		return nil, berr
	}

	// 3. Classify the proposal's own delta by the trusted policy.
	delta, err := rd.Compare(ctx, repo, mainHead, p.head)
	if err != nil {
		return nil, forgeError(ReasonTreeUnreadable, "compare default branch and head", err)
	}
	protectedPaths, err := a.classify(p.trusted, delta)
	if err != nil {
		return nil, err
	}

	// 4. Both contract sets and the changed files.
	headSet, err := a.loadHeadSet(ctx, p)
	if err != nil {
		return nil, err
	}
	changed, err := a.changedContracts(ctx, p, headSet, delta)
	if err != nil {
		return nil, err
	}

	// 5. Validate under the install baseline and defaults.
	if verr := a.validate(ctx, p, headSet, changed); verr != nil {
		return nil, verr
	}

	// 6. Successor CODEOWNERS.
	extra, err := a.successorOwners(ctx, p)
	if err != nil {
		return nil, err
	}

	// 7. Areas.
	paths := slices.Clone(protectedPaths)
	for _, c := range changed {
		paths = append(paths, c.path)
	}
	paths = append(paths, extra...)
	if berr := a.buildAreas(ctx, p, paths); berr != nil {
		return nil, berr
	}
	p.changed = a.describe(headSet, changed)

	// 8. Identity.
	id := identity{
		Forge: a.cfg.Forge, InstallID: a.cfg.InstallID, Repo: string(repo), Node: issue.NodeID, PR: pr,
		Generation: p.generation, TrustedBase: p.base, Head: p.head, InstallRevision: a.cfg.InstallRevision,
		TrustDigest: a.trustDigest, Areas: p.areas,
	}
	p.digest = id.digest()
	for i := range p.areas {
		p.areas[i].Revision = areaRevision(p.digest, p.areas[i].Key)
	}
	return p, nil
}

// checkActiveBase runs the checks that tie a proposal to the active policy: no drift on the default branch, and the
// proposal contains the active revision. Both are moot at generation 0.
func (a *Activator) checkActiveBase(ctx context.Context, p *Plan) error {
	if p.active == nil {
		return nil
	}
	if p.base != p.mainHead {
		if err := a.checkDrift(ctx, p); err != nil {
			return err
		}
	}
	// A proposal branched before the last activation does not contain the policy it would be judged by: its own
	// copies of protected files may be older than the active ones, and a three-dot comparison hides that.
	return a.requireAncestor(ctx, p.rd, p.repo, p.head, p.base, ReasonBehindActivePolicy)
}

// defaultRef is the full ref of the default branch, from configuration.
func (a *Activator) defaultRef(ctx context.Context, repo forge.RepoID) (string, error) {
	ref, err := a.cfg.DefaultBranch(ctx, repo)
	if err != nil {
		return "", fmt.Errorf("resolve default branch: %w", err)
	}
	if !strings.HasPrefix(ref, "refs/heads/") {
		return "", fmt.Errorf("default branch %q is not a full branch ref", ref)
	}
	return ref, nil
}

// loadTrusted loads the trusted contract set, compiles it under the current baseline and loads the trusted
// CODEOWNERS. At generation 0 the trusted set is empty.
func (a *Activator) loadTrusted(ctx context.Context, p *Plan) error {
	set, pol, err := a.trustedPolicy(ctx, p.rd, p.repo, p.base, p.active)
	if err != nil {
		return err
	}
	p.trustedSet, p.trusted = set, pol
	owners, err := a.trustedOwners(ctx, p.rd, p.repo, p.base, p.active)
	if err != nil {
		return err
	}
	p.owners = owners
	return nil
}

// trustedPolicy loads the contract set at base (the active revision, or an empty set at generation 0, when active is
// nil), requires it to be the set the activation recorded, and compiles it under the current baseline. Every caller
// shares it, so the digest checks exist once.
func (a *Activator) trustedPolicy(ctx context.Context, rd Forge, repo forge.RepoID, base string, active *policyState) (*contract.Set, *contract.Policy, error) {
	var trusted *contract.Set
	if active == nil {
		set, err := contract.NewSet(base)
		if err != nil {
			return nil, nil, fmt.Errorf("empty trusted set: %w", err)
		}
		trusted = set
	} else {
		set, err := a.loadSet(ctx, rd, repo, base, ReasonTrustedInvalid)
		if err != nil {
			return nil, nil, err
		}
		if !sameFiles(set.Files(), active.Contracts) {
			return nil, nil, blocked(ReasonTrustedInvalid)
		}
		trusted = set
	}
	pol, err := contract.Compile(trusted, a.baseline, a.cfg.Defaults)
	if err != nil {
		var ve *contract.ValidationError
		if errors.As(err, &ve) {
			return nil, nil, blocked(ReasonTrustedInvalid)
		}
		return nil, nil, fmt.Errorf("compile trusted contracts: %w", err)
	}
	return trusted, pol, nil
}

// trustedOwners loads the trusted CODEOWNERS at base and requires it to match the activation's record.
func (a *Activator) trustedOwners(ctx context.Context, rd Forge, repo forge.RepoID, base string, active *policyState) (*codeowners.File, error) {
	owners, err := a.loadOwners(ctx, rd, repo, base)
	if err != nil {
		return nil, err
	}
	if err := a.checkOwnersDigest(ctx, rd, repo, base, active, owners); err != nil {
		return nil, err
	}
	return owners, nil
}

// checkOwnersDigest requires the trusted CODEOWNERS at the active revision to be the file the activation recorded:
// the same path and the same raw bytes, or no file at all when none was recorded. Anything else means the active
// state no longer describes the repository at its revision. The record of the first activation is empty (no active
// state), so there is nothing to compare.
func (a *Activator) checkOwnersDigest(ctx context.Context, rd Forge, repo forge.RepoID, base string, active *policyState, owners *codeowners.File) error {
	if active == nil {
		return nil
	}
	want := active.Codeowners
	switch {
	case want == nil && owners.Path() == "":
		return nil
	case want == nil || owners.Path() != want.Path:
		return blocked(ReasonTrustedInvalid)
	}
	sum, err := a.sumAt(ctx, rd, repo, base, want.Path, ReasonTrustedInvalid)
	if err != nil {
		return err
	}
	if sum != want.SHA256 {
		return blocked(ReasonTrustedInvalid)
	}
	return nil
}

func sameFiles(got []contract.File, want []fileDigest) bool {
	if len(got) != len(want) {
		return false
	}
	w := slices.Clone(want)
	slices.SortFunc(w, func(x, y fileDigest) int { return strings.Compare(x.Path, y.Path) })
	for i, f := range got {
		if f.Path != w[i].Path || f.SHA256 != w[i].SHA256 {
			return false
		}
	}
	return true
}

// loadSet loads the contracts at sha. A set that does not load, or whose content cannot be read as it stands (too
// large, malformed, a symlink), is blocked with reason; anything else is an error a retry may clear.
func (a *Activator) loadSet(ctx context.Context, f Forge, repo forge.RepoID, sha string, reason Reason) (*contract.Set, error) {
	tree, err := f.Tree(ctx, repo, sha)
	if err != nil {
		return nil, forgeError(reason, "read tree "+sha, err)
	}
	set, err := contract.Load(ctx, tree, a.d.Parser, sha)
	if err != nil {
		var ve *contract.ValidationError
		if errors.As(err, &ve) {
			return nil, blocked(reason)
		}
		return nil, forgeError(reason, "load contracts at "+sha, err)
	}
	return set, nil
}

// loadOwners loads CODEOWNERS at sha. A file that cannot be trusted blocks, and a transient failure is an error.
func (a *Activator) loadOwners(ctx context.Context, fg Forge, repo forge.RepoID, sha string) (*codeowners.File, error) {
	f, err := codeowners.Load(ctx, fg, repo, sha)
	if err == nil {
		return f, nil
	}
	var pe *codeowners.ParseError
	if errors.As(err, &pe) || permanent(err) {
		return nil, blocked(ReasonCodeownersInvalid)
	}
	return nil, fmt.Errorf("load codeowners at %s: %w", sha, err)
}

// checkDrift blocks when the active revision is no longer an ancestor of the default branch head (the branch was
// rewound or replaced), or when protected files on the default branch changed after the active revision without an
// activation (for example an administrator bypassed the rules). The ancestry test comes first, because a three-dot
// comparison is relative to the merge base and says nothing about a head that does not contain the active revision.
func (a *Activator) checkDrift(ctx context.Context, p *Plan) error {
	if err := a.requireAncestor(ctx, p.rd, p.repo, p.mainHead, p.base, ReasonDrift); err != nil {
		return err
	}
	delta, err := p.rd.Compare(ctx, p.repo, p.base, p.mainHead)
	if err != nil {
		return forgeError(ReasonTreeUnreadable, "compare active revision and default branch", err)
	}
	paths := deltaPaths(delta)
	if len(paths) == 0 {
		return nil
	}
	prot, _, err := a.protectedSplit(p.trusted, paths)
	if err != nil {
		return err
	}
	if len(prot) > 0 {
		return blocked(ReasonDrift)
	}
	return nil
}

// requireAncestor blocks with reason unless ancestor is an ancestor of (or equal to) descendant. Commits lists what
// is reachable from its head and not from its base, so an empty list means the head is contained in the base, and
// unrelated commits are [forge.ErrNotFound].
//
// A truncated answer ([forge.ErrIncomplete]) stays a retryable error here, although a non-empty answer already means
// "not an ancestor" whatever else is missing. Issue #32 changes the adapter to say so; this is the place that then
// changes (TestRequireAncestor_IncompleteIsRetryable pins today's behavior).
func (a *Activator) requireAncestor(ctx context.Context, f Forge, repo forge.RepoID, descendant, ancestor string, reason Reason) error {
	cs, err := f.Commits(ctx, repo, descendant, ancestor)
	switch {
	case errors.Is(err, forge.ErrNotFound):
		return blocked(reason)
	case err != nil:
		return fmt.Errorf("compare ancestry of %s and %s: %w", ancestor, descendant, err)
	case len(cs) > 0:
		return blocked(reason)
	}
	return nil
}

// deltaPaths are the sorted, unique paths of a comparison, with both sides of every rename.
func deltaPaths(delta []forge.ChangedFile) []string {
	var out []string
	for _, f := range delta {
		out = append(out, f.Path)
		if f.PreviousPath != "" {
			out = append(out, f.PreviousPath)
		}
	}
	slices.Sort(out)
	return slices.Compact(out)
}

// protectedSplit resolves all paths in one call, so one change has one work budget, and splits them by the trusted
// policy.
func (a *Activator) protectedSplit(pol *contract.Policy, paths []string) (protected, product []string, err error) {
	eff, err := pol.Resolve(paths)
	switch {
	case errors.Is(err, contract.ErrTooComplex):
		return nil, nil, blocked(ReasonTooComplex)
	case errors.Is(err, pathglob.ErrInvalidPath):
		return nil, nil, blocked(ReasonInvalidPath)
	case err != nil:
		return nil, nil, fmt.Errorf("classify paths: %w", err)
	}
	for i := range eff.Paths {
		if pp := &eff.Paths[i]; pp.Protected {
			protected = append(protected, pp.Path)
		} else {
			product = append(product, pp.Path)
		}
	}
	return protected, product, nil
}

// classify returns the protected paths of the proposal. A change with none is a product change, and one with both
// kinds is mixed.
func (a *Activator) classify(pol *contract.Policy, delta []forge.ChangedFile) ([]string, error) {
	paths := deltaPaths(delta)
	if len(paths) == 0 {
		return nil, blocked(ReasonNotProposal)
	}
	prot, prod, err := a.protectedSplit(pol, paths)
	if err != nil {
		return nil, err
	}
	switch {
	case len(prot) == 0:
		return nil, blocked(ReasonNotProposal)
	case len(prod) > 0:
		return nil, blocked(ReasonMixed)
	}
	return prot, nil
}

func (a *Activator) loadHeadSet(ctx context.Context, p *Plan) (*contract.Set, error) {
	return a.loadSet(ctx, p.rd, p.repo, p.head, ReasonInvalidContracts)
}

// changedContracts returns the paths of the contract files whose raw bytes differ between the trusted set and the
// head set, including added and removed files. At generation 0 the trusted set is empty, so every head contract
// file is changed, those already on the default branch included.
func (a *Activator) changedContracts(ctx context.Context, p *Plan, head *contract.Set, delta []forge.ChangedFile) ([]changedFile, error) {
	trusted := digests(p.trustedSet.Files())
	proposed := digests(head.Files())
	inDelta := map[string]bool{}
	for _, f := range deltaPaths(delta) {
		inDelta[f] = true
	}
	var out []changedFile
	for _, path := range slices.Sorted(maps.Keys(union(trusted, proposed))) {
		t, tok := trusted[path]
		h, hok := proposed[path]
		if tok && hok && t == h {
			continue
		}
		cf := changedFile{path: path}
		switch {
		case !tok:
			cf.status = "added"
		case !hok:
			cf.status = "removed"
		default:
			cf.status = "modified"
		}
		out = append(out, cf)
		if inDelta[path] {
			continue
		}
		// A changed file that the comparison did not list must be what the default branch holds, else the answer
		// was incomplete or the branch is behind the active policy.
		sum, err := a.sumAt(ctx, p.rd, p.repo, p.mainHead, path, ReasonBehindDefaultBranch)
		if err != nil {
			return nil, err
		}
		if sum != h {
			return nil, blocked(ReasonBehindDefaultBranch)
		}
	}
	return out, nil
}

func digests(files []contract.File) map[string]string {
	m := make(map[string]string, len(files))
	for _, f := range files {
		m[f.Path] = f.SHA256
	}
	return m
}

func union(a, b map[string]string) map[string]string {
	m := maps.Clone(a)
	maps.Copy(m, b)
	return m
}

// sumAt returns the SHA-256 of the file at sha, or "" when it does not exist. A file that cannot be read as it
// stands (a symlink, too large) blocks with the reason the caller gives.
func (a *Activator) sumAt(ctx context.Context, f Forge, repo forge.RepoID, sha, path string, reason Reason) (string, error) {
	data, err := f.ReadFile(ctx, repo, sha, path)
	switch {
	case notFound(err):
		return "", nil
	case err != nil:
		return "", forgeError(reason, fmt.Sprintf("read %s at %s", contract.EscapeText(path), sha), err)
	}
	return sumOf(data), nil
}

// notFound reports whether a read failed because the file does not exist.
func notFound(err error) bool {
	return errors.Is(err, forge.ErrNotFound) || errors.Is(err, fs.ErrNotExist)
}

func sumOf(data []byte) string {
	s := sha256.Sum256(data)
	return hex.EncodeToString(s[:])
}

// validate checks the proposal under the install baseline and defaults: a full Compile, the incremental
// validation with the registry, and every oracle case manifest.
func (a *Activator) validate(ctx context.Context, p *Plan, head *contract.Set, changed []changedFile) error {
	if _, err := contract.Compile(head, a.baseline, a.cfg.Defaults); err != nil {
		return a.contractError("compile proposal", err)
	}
	paths := make([]string, len(changed))
	for i, c := range changed {
		paths[i] = c.path
	}
	var trustDigest string
	if p.active != nil {
		trustDigest = p.active.TrustDigest
	}
	reg := &recordingRegistry{inner: a.cfg.Registry, answers: map[contract.GateRef]bool{}}
	scope, err := contract.ValidateChanged(ctx, head, a.baseline, a.cfg.Defaults, contract.ChangeOptions{
		Changed: contract.ChangedDirs(paths), Registry: reg, TrustedDigest: trustDigest,
	})
	if err != nil {
		return a.contractError("validate changed contracts", err)
	}
	manifests, err := a.checkManifests(ctx, p, head)
	if err != nil {
		return err
	}
	p.checked, p.registry = slices.Clone(scope.Checked), reg.sorted()
	p.validation = []string{
		"full compile: ok",
		fmt.Sprintf("incremental validation: %d changed, %d checked, gates registered", len(scope.Changed), len(scope.Checked)),
		fmt.Sprintf("oracle case manifests: %d validated", manifests),
	}
	return nil
}

// recordingRegistry remembers every answer the registry gave, as the evidence of which gates the validation relied
// on. It is used by one Prepare, sequentially, and wraps the install registry without changing any answer.
type recordingRegistry struct {
	inner   contract.GateRegistry
	answers map[contract.GateRef]bool
}

func (r *recordingRegistry) Registered(ctx context.Context, ref contract.GateRef) (bool, error) {
	ok, err := r.inner.Registered(ctx, ref)
	if err == nil {
		r.answers[ref] = ok
	}
	return ok, err
}

// sorted returns the answers ordered by gate reference text.
func (r *recordingRegistry) sorted() []registryAnswer {
	out := make([]registryAnswer, 0, len(r.answers))
	for ref, ok := range r.answers {
		out = append(out, registryAnswer{Gate: gateRefText(ref), Registered: ok})
	}
	slices.SortFunc(out, func(x, y registryAnswer) int { return strings.Compare(x.Gate, y.Gate) })
	return out
}

func gateRefText(ref contract.GateRef) string {
	return fmt.Sprintf("%s/%s@%s:%s", ref.ProducerID, ref.WorkflowID, ref.WorkflowRevision, ref.CheckID)
}

// contractError maps a validation failure to a blocked reason, and anything else to an error.
func (a *Activator) contractError(what string, err error) error {
	var ve *contract.ValidationError
	if errors.As(err, &ve) {
		return blocked(ReasonInvalidContracts)
	}
	return fmt.Errorf("%s: %w", what, err)
}

// checkManifests reads, pins and validates every oracle case manifest at the head. A manifest path must be protected
// under the trusted policy, so a manifest change and its pin travel together on the protected path.
func (a *Activator) checkManifests(ctx context.Context, p *Plan, head *contract.Set) (int, error) {
	n := 0
	seen := map[string]bool{}
	for _, dir := range head.Dirs() {
		c, _ := head.Get(dir)
		o := c.Gates.DarkMergeOracle
		if o == nil {
			continue
		}
		mp := o.CaseManifest.Path
		if !seen[mp] {
			if len(seen) >= MaxCaseManifests {
				return 0, blocked(ReasonTooManyManifests)
			}
			seen[mp] = true
		}
		pp, err := p.trusted.ForPath(mp)
		switch {
		case errors.Is(err, contract.ErrTooComplex):
			return 0, blocked(ReasonTooComplex)
		case err != nil:
			return 0, blocked(ReasonInvalidManifest)
		case !pp.Protected:
			return 0, blocked(ReasonManifestUnprotected)
		}
		data, err := p.rd.ReadFile(ctx, p.repo, p.head, mp)
		switch {
		case notFound(err):
			return 0, blocked(ReasonInvalidManifest)
		case err != nil:
			return 0, forgeError(ReasonInvalidManifest, "read case manifest at "+p.head, err)
		}
		if sumOf(data) != o.CaseManifest.SHA256 {
			return 0, blocked(ReasonInvalidManifest)
		}
		if _, err = oracle.ValidateManifest(data, o.Observables); err != nil {
			return 0, blocked(ReasonInvalidManifest)
		}
		n++
	}
	return n, nil
}

// successorOwners loads the proposal's CODEOWNERS, which must load. When the governing location changes, the
// displaced and the incoming paths both need approval.
func (a *Activator) successorOwners(ctx context.Context, p *Plan) ([]string, error) {
	next, err := a.loadOwners(ctx, p.rd, p.repo, p.head)
	if err != nil {
		return nil, err
	}
	if next.Path() == p.owners.Path() {
		return nil, nil
	}
	var out []string
	for _, path := range []string{p.owners.Path(), next.Path()} {
		if path != "" {
			out = append(out, path)
		}
	}
	return out, nil
}

// buildAreas groups paths by the trusted CODEOWNERS rule that owns them.
func (a *Activator) buildAreas(ctx context.Context, p *Plan, paths []string) error {
	slices.Sort(paths)
	paths = slices.Compact(paths)
	byKey := map[string][]string{}
	for _, path := range paths {
		owners, rule, err := p.owners.Owners(ctx, path)
		switch {
		case err != nil && ctx.Err() != nil:
			return fmt.Errorf("resolve owners: %w", err)
		case err != nil:
			return blocked(ReasonInvalidPath)
		case len(owners) == 0:
			return blocked(ReasonUnownedPath)
		}
		key := fmt.Sprintf("%s:%s:%d", p.owners.Revision(), p.owners.Path(), rule.Line)
		byKey[key] = append(byKey[key], path)
	}
	if len(byKey) > maxAreas {
		return blocked(ReasonTooManyAreas)
	}
	for _, key := range slices.Sorted(maps.Keys(byKey)) {
		p.areas = append(p.areas, Area{Key: key, Paths: byKey[key]})
	}
	return nil
}

// describe lists the changed contract files with the gates their head contract declares, for rendering.
func (a *Activator) describe(head *contract.Set, changed []changedFile) []changedFile {
	out := slices.Clone(changed)
	byPath := map[string]*contract.Contract{}
	for _, dir := range head.Dirs() {
		c, _ := head.Get(dir)
		byPath[strings.TrimPrefix(dir+"/"+contract.FileName, "/")] = c
	}
	for i := range out {
		c := byPath[out[i].path]
		if c == nil {
			continue
		}
		for _, g := range c.Gates.Verify {
			out[i].gates = append(out[i].gates, gateInfo{"verify", g.Name, g.GateRef, g.Mandatory})
		}
		for _, g := range c.Gates.Union {
			out[i].gates = append(out[i].gates, gateInfo{"union", g.Name, g.GateRef, g.Mandatory})
		}
		if o := c.Gates.DarkMergeOracle; o != nil {
			out[i].gates = append(out[i].gates, gateInfo{"oracle", o.Name, o.GateRef, true})
		}
	}
	return out
}

func gateLine(kind, name string, ref contract.GateRef, mandatory bool) string {
	req := "advisory"
	if mandatory {
		req = "mandatory"
	}
	return fmt.Sprintf("%s %s: producer %s, workflow %s at %s, check %s (%s)",
		kind, contract.EscapeText(name), contract.EscapeText(ref.ProducerID), contract.EscapeText(string(ref.WorkflowID)),
		contract.EscapeText(ref.WorkflowRevision), contract.EscapeText(ref.CheckID), req)
}

// entryState is a path in a tree: absent, a regular file, or something else that never compares equal.
type entryState struct {
	exists    bool
	irregular bool
	perm      fs.FileMode
	sum       string
}

func (e entryState) equal(o entryState) bool {
	if e.irregular || o.irregular {
		return false
	}
	return e == o
}

// readEntry reads path from tree. Only a failure that says the entry cannot be read as it stands (see [permanent],
// or a symlink or special entry) makes it irregular, which never equals another entry. Anything else, an unknown
// forge error included, is a plain error so the caller retries instead of adopting a permanent mismatch.
func readEntry(tree fs.FS, path string) (entryState, error) {
	info, err := fs.Lstat(tree, path)
	if err != nil {
		return unreadable("stat", path, err)
	}
	if !info.Mode().IsRegular() {
		return entryState{exists: true, irregular: true}, nil
	}
	data, err := fs.ReadFile(tree, path)
	if err != nil {
		return unreadable("read", path, err)
	}
	return entryState{exists: true, perm: info.Mode().Perm(), sum: sumOf(data)}, nil
}

func unreadable(op, path string, err error) (entryState, error) {
	switch {
	case errors.Is(err, fs.ErrNotExist):
		return entryState{}, nil
	case permanent(err):
		return entryState{exists: true, irregular: true}, nil
	}
	return entryState{}, fmt.Errorf("%s %s: %w", op, contract.EscapeText(path), err)
}
