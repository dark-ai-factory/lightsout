// Copyright 2026 The Lightsout Authors
// SPDX-License-Identifier: Apache-2.0

package shape

import (
	"context"
	"errors"
	"fmt"
	"io/fs"
	"path"
	"regexp"
	"slices"
	"strings"

	"github.com/elliott-davis/lightsout/internal/codeowners"
	"github.com/elliott-davis/lightsout/internal/contract"
	"github.com/elliott-davis/lightsout/internal/forge"
	"github.com/elliott-davis/lightsout/internal/forge/gittree"
	"github.com/elliott-davis/lightsout/internal/pathglob"
)

// limits bound the work of a collection. Tests lower them.
type limits struct {
	maxBlob      int64 // a blob over this is never read: its lines are bounded by its size
	maxAttrBytes int64 // a .gitattributes over this is never read
	maxAttrLines int
	fileWork     int   // diff steps for one file
	totalWork    int   // diff and attribute-matching steps for one snapshot
	maxReads     int   // blob and directory reads for one snapshot
	maxBytes     int64 // bytes of blobs read for one snapshot
}

func defaultLimits() limits {
	return limits{
		maxBlob: 1 << 20, maxAttrBytes: 64 << 10, maxAttrLines: 2048, fileWork: 4_000_000, totalWork: 40_000_000,
		maxReads: 300, maxBytes: 256 << 20,
	}
}

var fullSHA = regexp.MustCompile(`^([0-9a-f]{40}|[0-9a-f]{64})$`)

func invalid(format string, args ...any) error {
	return fmt.Errorf("%w: %s", ErrInvalidInput, fmt.Sprintf(format, args...))
}

// Collect reads everything the gates need for the pull request's member of the live merge group, from the forge and
// the trusted policy. It does all the I/O, and [Evaluate] none.
//
// It returns an error, never a partial snapshot, when the input is invalid ([ErrInvalidInput]), when the candidate is
// not the member's merge commit ([ErrNotMember]) and when the forge fails: a forge error is wrapped and a retry may
// clear it. A path that cannot be resolved (invalid, too complex, or an empty diff) is a policy outcome and is
// recorded in the snapshot, where [Evaluate] blocks it.
func Collect(ctx context.Context, f Forge, in Input, tr Trusted) (*Snapshot, error) {
	return collect(ctx, f, in, tr, defaultLimits())
}

func collect(ctx context.Context, f Forge, in Input, tr Trusted, lim limits) (*Snapshot, error) {
	if f == nil {
		return nil, invalid("nil forge")
	}
	if err := validate(in, tr); err != nil {
		return nil, err
	}
	baseline, member, idx, err := locate(in)
	if err != nil {
		return nil, err
	}
	pol := tr.Policy
	s := &Snapshot{
		forge: in.Forge, repo: in.Repo, change: in.Change, pr: in.PR,
		prHead: member.HeadSHA, baseline: baseline, candidate: member.CandidateSHA,
		policyRevision: pol.Revision(), ownersErr: tr.OwnersErr != nil,
	}
	if tr.Owners != nil {
		s.ownersRevision = tr.Owners.Revision()
	}
	err = fill(ctx, f, in, tr, lim, s, idx)
	if failure := permanentFailure(err); failure != resolveOK {
		// The forge says the answer is too big or the repository has an entry that cannot be handled, and a retry
		// will not change it: a policy outcome. Nothing gathered so far is kept.
		out := &Snapshot{
			forge: s.forge, repo: s.repo, change: s.change, pr: s.pr, prHead: s.prHead, baseline: s.baseline,
			candidate: s.candidate, policyRevision: s.policyRevision, ownersErr: s.ownersErr, ownersRevision: s.ownersRevision,
			resolveErr: failure,
		}
		return out, nil
	}
	if err != nil {
		return nil, err
	}
	return s, nil
}

// permanentFailure maps an error that no retry will clear to the outcome that blocks the change: a size the forge will
// not serve, and a tracked name that cannot be a path. Anything else, [forge.ErrIncomplete] included, is resolveOK.
func permanentFailure(err error) resolveFailure {
	switch {
	case errors.Is(err, forge.ErrTooLarge):
		return resolveTooComplex
	case errors.Is(err, gittree.ErrInvalidEntry):
		return resolveInvalidPath
	}
	return resolveOK
}

// fill gathers everything into s.
func fill(ctx context.Context, f Forge, in Input, tr Trusted, lim limits, s *Snapshot, idx int) error {
	pol := tr.Policy
	member := in.Group.Members[idx]
	// The whole chain from the group's base, not only this member's merge: an earlier candidate that is not built on
	// the merged base would put unreviewed content under this member's baseline (SEC-10).
	commits, err := f.Commits(ctx, in.Repo, in.Group.BaseSHA, member.CandidateSHA)
	if errors.Is(err, forge.ErrNotFound) {
		return fmt.Errorf("%w: %w", ErrNotMember, err)
	}
	if err != nil {
		return fmt.Errorf("list commits of the merge group: %w", err)
	}
	if verr := verifyChain(commits, in.Group, idx); verr != nil {
		return verr
	}
	files, err := f.Compare(ctx, in.Repo, s.baseline, s.candidate)
	if err != nil {
		return fmt.Errorf("compare %s and %s: %w", s.baseline, s.candidate, err)
	}
	// Generated evidence comes from the merged default-branch commit the group is built on, never from the member
	// baseline: that is the previous member's candidate, which holds changes nobody has merged or reviewed yet.
	c := &collector{
		f: f, repo: in.Repo, baseline: s.baseline, candidate: s.candidate, evidence: in.Group.BaseSHA, lim: lim,
		trees: map[string]fs.FS{}, attrs: map[string]*attrFile{}, dirs: map[string]map[string][]string{}, segKeys: map[string]string{},
	}

	paths := changedPaths(files)
	s.touched = paths
	changed, indirect, linksTooComplex, err := c.probe(ctx, pol, paths)
	if err != nil {
		return err
	}
	s.protectedChanges, s.indirect, s.linksTooComplex = changed, indirect, linksTooComplex

	eff, failure, err := resolve(pol, paths)
	if err != nil {
		return err
	}
	s.eff, s.resolveErr = eff, failure
	if eff == nil {
		// Blocked anyway: do no per-path work for a change that could not be resolved (it may have 200k paths).
		s.protectedChanges = sortedUnique(s.protectedChanges)
		return nil
	}
	for _, p := range paths {
		if err = ctx.Err(); err != nil {
			return fmt.Errorf("check the changed paths: %w", err)
		}
		if pol.ProtectedAncestor(p) {
			s.protectedChanges = append(s.protectedChanges, p)
		}
	}
	s.protectedChanges = sortedUnique(s.protectedChanges)
	s.installRevision = eff.InstallRevision
	s.budget, s.budgetFrom = smallestBudget(eff)
	if !s.ownersErr {
		if oerr := s.collectOwnership(ctx, eff, tr.Owners); oerr != nil {
			return oerr
		}
	}
	if s.collided, err = c.collisions(ctx, eff); err != nil {
		return err
	}
	if ferr := c.collectFiles(ctx, s, eff, files); ferr != nil {
		return ferr
	}
	s.uncertain, s.work = c.uncertain, c.work
	return nil
}

func validate(in Input, tr Trusted) error {
	switch {
	case in.Forge == "":
		return invalid("empty forge")
	case in.Repo == "":
		return invalid("empty repository")
	case in.Change == "":
		return invalid("empty change ID")
	case in.PR < 1:
		return invalid("pull request number %d", in.PR)
	case in.Group.Repo != in.Repo:
		return invalid("merge group is for another repository")
	case !fullSHA.MatchString(in.Group.BaseSHA):
		return invalid("group base is not a full lowercase SHA")
	case !fullSHA.MatchString(in.Group.CandidateSHA):
		return invalid("group candidate is not a full lowercase SHA")
	case tr.Policy == nil:
		return invalid("no trusted policy")
	case (tr.Owners == nil) == (tr.OwnersErr == nil):
		return invalid("exactly one of the trusted CODEOWNERS and its error must be set")
	case tr.Owners != nil && tr.Owners.Revision() != tr.Policy.Revision():
		return invalid("CODEOWNERS and policy are at different revisions")
	case tr.Owners != nil && tr.Owners.Repo() != in.Repo:
		return invalid("CODEOWNERS was loaded from another repository")
	}
	// A policy that leaves a CODEOWNERS location unprotected would let a product change add an ownership file that
	// outranks the governing one (CON-2).
	for _, loc := range codeowners.Locations() {
		pp, err := tr.Policy.ForPath(loc)
		switch {
		case err != nil:
			return invalid("policy cannot classify the CODEOWNERS location %s: %v", loc, err)
		case !pp.Protected:
			return invalid("policy does not protect the CODEOWNERS location %s", loc)
		}
	}
	return nil
}

// locate finds the one member for the pull request and the baseline of its candidate: the previous member's
// candidate, or the group's base for the first member.
func locate(in Input) (baseline string, m forge.QueueMember, idx int, err error) {
	idx = -1
	for i, mem := range in.Group.Members {
		if !fullSHA.MatchString(mem.HeadSHA) || !fullSHA.MatchString(mem.CandidateSHA) {
			return "", m, 0, invalid("member %d has a SHA that is not a full lowercase SHA", mem.PR)
		}
		if mem.PR != in.PR {
			continue
		}
		if idx >= 0 {
			return "", m, 0, invalid("pull request %d is in the merge group twice", in.PR)
		}
		idx = i
	}
	if idx < 0 {
		return "", m, 0, invalid("pull request %d is not in the merge group", in.PR)
	}
	members := in.Group.Members
	if members[len(members)-1].CandidateSHA != in.Group.CandidateSHA {
		return "", m, 0, invalid("group candidate is not its last member's candidate")
	}
	baseline = in.Group.BaseSHA
	if idx > 0 {
		baseline = members[idx-1].CandidateSHA
	}
	return baseline, members[idx], idx, nil
}

// verifyChain requires every candidate up to member idx to be the two-parent merge the queue builds: the first has
// parents [group base, head], and each later one [previous candidate, head]. commits are those reachable from this
// member's candidate and not from the group base. Any break is [ErrNotMember].
func verifyChain(commits []forge.Commit, g forge.MergeGroup, idx int) error {
	byID := make(map[string]*forge.Commit, len(commits))
	for i := range commits {
		byID[commits[i].SHA] = &commits[i]
	}
	prev := g.BaseSHA
	for i := 0; i <= idx; i++ {
		m := g.Members[i]
		c, ok := byID[m.CandidateSHA]
		if !ok || !slices.Equal(c.Parents, []string{prev, m.HeadSHA}) {
			return fmt.Errorf("%w: %s is not the merge of %s and %s", ErrNotMember, m.CandidateSHA, prev, m.HeadSHA)
		}
		prev = m.CandidateSHA
	}
	return nil
}

// changedPaths are the paths of the change: Path and every non-empty PreviousPath, sorted and unique. A removal
// already names the old path, and a rename or copy names both.
func changedPaths(files []forge.ChangedFile) []string {
	var out []string
	for i := range files {
		out = append(out, files[i].Path)
		if files[i].PreviousPath != "" {
			out = append(out, files[i].PreviousPath)
		}
	}
	return sortedUnique(out)
}

func sortedUnique(in []string) []string {
	if len(in) == 0 {
		return nil
	}
	out := slices.Clone(in)
	slices.Sort(out)
	return slices.Compact(out)
}

// resolve resolves paths in one call. A path that cannot be resolved is a policy outcome, not an error.
func resolve(pol *contract.Policy, paths []string) (*contract.Effective, resolveFailure, error) {
	if len(paths) == 0 {
		return nil, resolveEmpty, nil
	}
	eff, err := pol.Resolve(paths)
	switch {
	case errors.Is(err, pathglob.ErrInvalidPath):
		return nil, resolveInvalidPath, nil
	case errors.Is(err, contract.ErrTooComplex):
		return nil, resolveTooComplex, nil
	case err != nil:
		return nil, resolveOK, fmt.Errorf("resolve the changed paths: %w", err)
	}
	return eff, resolveOK, nil
}

// smallestBudget is the smallest review budget over the resolved paths, and where it came from. The first path in
// order wins a tie.
func smallestBudget(eff *contract.Effective) (lines int, source string) {
	for i := range eff.Paths {
		b := eff.Paths[i].ReviewBudgetLines
		if i == 0 || b.Value < lines {
			lines, source = b.Value, b.Source
		}
	}
	return lines, source
}

// hasOwner reports whether a rule has an owner that can approve. An email owner grants nothing.
func hasOwner(owners []codeowners.Owner) bool {
	return slices.ContainsFunc(owners, func(o codeowners.Owner) bool {
		return o.Kind == codeowners.OwnerUser || o.Kind == codeowners.OwnerTeam
	})
}

// ruleKey is the key of the CODEOWNERS rule that decides p, and whether it has an owner.
func ruleKey(ctx context.Context, owners *codeowners.File, p string) (key string, owned bool, err error) {
	os, rule, err := owners.Owners(ctx, p)
	if err != nil {
		return "", false, fmt.Errorf("find the owners of %q: %w", p, err)
	}
	if !hasOwner(os) {
		return "", false, nil
	}
	return fmt.Sprintf("rule:%d", rule.Line), true, nil
}

// collectOwnership groups the change by the trusted CODEOWNERS: owner areas (INT-18) by the rule that owns each
// touched leaf contract, and path-exception groups (CON-7) by the rule that owns each read-only path itself.
func (s *Snapshot) collectOwnership(ctx context.Context, eff *contract.Effective, owners *codeowners.File) error {
	areas := map[string]*ownerArea{}
	groups := map[string]*exceptionGroup{}
	leafKey := map[string]string{}
	var unowned []string
	for i := range eff.Paths {
		pp := &eff.Paths[i]
		if pp.Covered {
			leaf := pp.Stack[len(pp.Stack)-1]
			key, ok := leafKey[leaf]
			if !ok {
				k, owned, err := ruleKey(ctx, owners, leaf)
				if err != nil {
					return err
				}
				key = k
				if !owned {
					key = "unowned:" + leaf
				}
				leafKey[leaf] = key
			}
			a := areas[key]
			if a == nil {
				a = &ownerArea{key: key}
				areas[key] = a
			}
			a.contracts = append(a.contracts, leaf)
			a.paths = append(a.paths, pp.Path)
		}
		if pp.Access != contract.AccessReadOnly || pp.Protected {
			continue
		}
		key, owned, err := ruleKey(ctx, owners, pp.Path)
		if err != nil {
			return err
		}
		if !owned {
			unowned = append(unowned, pp.Path)
			continue
		}
		g := groups[key]
		if g == nil {
			g = &exceptionGroup{key: key}
			groups[key] = g
		}
		g.paths = append(g.paths, pp.Path)
	}
	for _, a := range areas {
		a.contracts, a.paths = sortedUnique(a.contracts), sortedUnique(a.paths)
		s.areas = append(s.areas, *a)
	}
	slices.SortFunc(s.areas, func(x, y ownerArea) int { return strings.Compare(x.key, y.key) })
	for _, g := range groups {
		g.paths = sortedUnique(g.paths)
		s.groups = append(s.groups, *g)
	}
	slices.SortFunc(s.groups, func(x, y exceptionGroup) int { return strings.Compare(x.key, y.key) })
	s.unowned = sortedUnique(unowned)
	return nil
}

// collector reads trees and blobs for one collection. It remembers every tree and .gitattributes it has read: a
// commit SHA names immutable content, and a collection reads the forge afresh.
//
// Its work is bounded. Diff steps and attribute-matching steps share one budget (limits.totalWork), blob reads are
// limited in number and bytes, and a blob or .gitattributes over its size limit is never read, only measured. When a
// budget is spent the collector reads nothing more: attributes stop matching (a path is then not generated), and a
// file's lines are bounded by its size in bytes. Every such fallback sets uncertain, and only ever raises the count.
type collector struct {
	f        Forge
	repo     forge.RepoID
	baseline string // the member's baseline: what its line counts are against
	// candidate is the member's candidate.
	candidate string
	// evidence is the group's base, the merged commit: attributes and "generated" headers count only from here.
	evidence  string
	lim       limits
	trees     map[string]fs.FS
	attrs     map[string]*attrFile           // by directory; nil for none, ignored or unreadable
	dirs      map[string]map[string][]string // directory listings by SegmentKey, by commit and directory
	segKeys   map[string]string
	keys      int // SegmentKey computations, for tests
	lookups   int // sibling lookups, for tests
	work      int
	reads     int
	bytes     int64
	uncertain bool
}

// spent reports whether the work budget is gone.
func (c *collector) spent() bool { return c.work > c.lim.totalWork }

// charge adds n steps of work and reports whether the budget still holds.
func (c *collector) charge(n int) bool {
	c.work += n
	return !c.spent()
}

func (c *collector) tree(ctx context.Context, sha string) (fs.FS, error) {
	if err := ctx.Err(); err != nil {
		return nil, fmt.Errorf("read tree %s: %w", sha, err)
	}
	if t, ok := c.trees[sha]; ok {
		return t, nil
	}
	t, err := c.f.Tree(ctx, c.repo, sha)
	if err != nil {
		return nil, fmt.Errorf("read tree %s: %w", sha, err)
	}
	if _, ok := t.(fs.ReadLinkFS); !ok {
		return nil, fmt.Errorf("read tree %s: the tree cannot report symlinks (no Lstat): %w", sha, forge.ErrUnsupported)
	}
	if _, ok := t.(linkLister); !ok {
		return nil, fmt.Errorf("read tree %s: the tree cannot list its links: %w", sha, forge.ErrUnsupported)
	}
	if _, ok := t.(gitlinkReader); !ok {
		return nil, fmt.Errorf("read tree %s: the tree cannot report submodule commits: %w", sha, forge.ErrUnsupported)
	}
	c.trees[sha] = t
	return t, nil
}

// linkLister is a tree that lists its symlink and gitlink entries without reading content.
type linkLister interface{ Links() []string }

// gitlinkReader is a tree that reports the commit a gitlink (submodule) entry records.
type gitlinkReader interface {
	GitlinkCommit(name string) (string, error)
}

// entry is what is at a protected location in one tree.
type entry struct {
	kind string
	// dir, absent and indirect are the states the probe tells apart. Anything else present is a file of some kind.
	dir, absent bool
	// indirect means the location is a symlink or a submodule, or lies below one.
	indirect bool
}

func (c *collector) entry(ctx context.Context, sha, loc string) (entry, error) {
	t, err := c.tree(ctx, sha)
	if err != nil {
		return entry{}, err
	}
	info, err := fs.Lstat(t, loc)
	switch {
	case err == nil:
		m := info.Mode()
		return entry{kind: "mode:" + m.String(), dir: m.IsDir(), indirect: m&(fs.ModeSymlink|fs.ModeIrregular) != 0}, nil
	case errors.Is(err, fs.ErrNotExist):
		return entry{kind: "absent", absent: true}, nil
	case errors.Is(err, forge.ErrSymlink):
		return entry{kind: "below-symlink", indirect: true}, nil
	case errors.Is(err, forge.ErrUnsupported):
		return entry{kind: "below-submodule", indirect: true}, nil
	}
	return entry{}, fmt.Errorf("stat %q at %s: %w", loc, sha, err)
}

// probe compares what is at each protected location at the baseline and at the candidate (CON-6). A comparison lists
// files, never directories, so an empty directory appearing at a CODEOWNERS location, or a directory replaced by a
// symlink, would otherwise go unseen.
//
// For a leaf location (a protected file path) any difference in kind or mode is a change. For a directory that only
// holds protected paths, going from absent to a directory or back is harmless (what is under it is matched by the
// patterns and by the leaf probes), and only a change involving something that is not a directory is one.
//
// A location that is a symlink or a submodule, or below one, at either revision is indirect even when nothing changed:
// a symlinked ".github/workflows" lets a change edit the real workflows through another path. So is a symlink or a
// submodule at a path that a wildcard-led protected pattern covers ("Makefile" for "**/Makefile"): every link of
// either tree goes through [contract.Policy.ProtectedLinks]. When that runs out of budget, tooComplex is set and the
// gate fails closed.
//
// That check skips a leading "**" run, which is sound only for a symlink whose target resolves inside the tree
// without passing through, landing on or containing another link. A changed symlink that fails that test is a
// protected change, and an unchanged one is pinned by the baseline. That includes a target with a ".." after a normal
// segment, a segment that folds to nothing and a target that is not valid UTF-8 or longer than PATH_MAX, so an
// accepted, unchanged link stays pinned: a later link insertion on its path is itself a checked change. Every changed gitlink blocks: every compiled
// policy protects "**/.factory.yaml" and "**/.factory.yml" (contract.compileProtected), so a protected pattern can
// always match below a gitlink through its leading "**", and a changed gitlink changes content the gate cannot see.
// That is CON-6 read literally. Any gitlink that differs between the trees (added, removed, replaced, or re-pointed
// at another commit) is a protected change wherever it sits. An unchanged gitlink is pinned.
func (c *collector) probe(ctx context.Context, pol *contract.Policy, paths []string) (changed, indirect []string, tooComplex bool, err error) {
	leaves := map[string]bool{}
	for _, l := range pol.ProtectedLeafLocations() {
		leaves[l] = true
	}
	for _, loc := range pol.ProtectedLocations() {
		if err = ctx.Err(); err != nil {
			return nil, nil, false, fmt.Errorf("probe protected locations: %w", err)
		}
		var before, after entry
		if before, err = c.entry(ctx, c.baseline, loc); err != nil {
			return nil, nil, false, err
		}
		if after, err = c.entry(ctx, c.candidate, loc); err != nil {
			return nil, nil, false, err
		}
		if before.indirect || after.indirect {
			indirect = append(indirect, loc)
		}
		differs := before.kind != after.kind
		someFile := (!before.absent && !before.dir) || (!after.absent && !after.dir)
		if differs && (leaves[loc] || someFile) {
			changed = append(changed, loc)
		}
	}
	links, gitlinks, err := c.collectLinks(ctx)
	if err != nil {
		return nil, nil, false, err
	}
	// A gitlink's content lives in another repository, so a change to one is a change to unseen content wherever it
	// sits: added, removed, replaced or re-pointed at another commit (CON-6, SEC-1). The trees are compared directly.
	// A side where the path is not a gitlink has the zero state, so any other kind there differs.
	for p, pair := range gitlinks {
		if pair[0] != pair[1] {
			changed = append(changed, p)
		}
	}
	// A changed symlink's target is read, because the leading-"**" exemption below does not hold for one that points
	// out of the tree or through another link. An unchanged symlink is pinned by the baseline and is never read.
	escaping, overBudget, err := c.escapingSymlinks(ctx, paths, links)
	if err != nil {
		return nil, nil, false, err
	}
	changed = append(changed, escaping...)
	tooComplex = overBudget
	if len(links) > 0 {
		found, err := pol.ProtectedLinks(sortedUnique(links))
		switch {
		case errors.Is(err, contract.ErrTooComplex):
			tooComplex = true
		case err != nil:
			return nil, nil, false, fmt.Errorf("probe protected links: %w", err)
		default:
			indirect = append(indirect, found...)
		}
	}
	return sortedUnique(changed), sortedUnique(indirect), tooComplex, nil
}

// collectLinks lists every symlink and gitlink path of the baseline and candidate trees, and the gitlinks'
// states there (index 0 the baseline, 1 the candidate).
func (c *collector) collectLinks(ctx context.Context) (links []string, gitlinks map[string][2]gitlinkState, err error) {
	gitlinks = map[string][2]gitlinkState{}
	for i, sha := range []string{c.baseline, c.candidate} {
		t, err := c.tree(ctx, sha)
		if err != nil {
			return nil, nil, err
		}
		l, ok := t.(linkLister)
		if !ok { // tree() already refused such a tree
			return nil, nil, fmt.Errorf("probe protected links at %s: the tree cannot list its links: %w", sha, forge.ErrUnsupported)
		}
		for _, p := range l.Links() {
			links = append(links, p)
			st, err := gitlinkAt(t, p)
			if err != nil {
				return nil, nil, fmt.Errorf("probe gitlink %q at %s: %w", p, sha, err)
			}
			if st.present {
				pair := gitlinks[p]
				pair[i] = st
				gitlinks[p] = pair
			}
		}
	}
	return links, gitlinks, nil
}

// gitlinkState is whether a path is a gitlink in a tree and the commit it records.
type gitlinkState struct {
	present bool
	commit  string
}

// gitlinkAt reports the gitlink at p, or a zero state when p is another kind of entry or absent. A path that is
// absent or another kind compares unequal to a gitlink.
func gitlinkAt(t fs.FS, p string) (gitlinkState, error) {
	info, err := fs.Lstat(t, p)
	if err != nil {
		if errors.Is(err, fs.ErrNotExist) {
			return gitlinkState{}, nil
		}
		return gitlinkState{}, err
	}
	if info.Mode()&fs.ModeIrregular == 0 {
		return gitlinkState{}, nil
	}
	g, ok := t.(gitlinkReader)
	if !ok {
		return gitlinkState{}, forge.ErrUnsupported
	}
	commit, err := g.GitlinkCommit(p)
	if err != nil {
		return gitlinkState{}, err
	}
	if commit == "" { // never fail open on a tree that reports no commit
		return gitlinkState{}, fmt.Errorf("gitlink %q records no commit: %w", p, forge.ErrIncomplete)
	}
	return gitlinkState{present: true, commit: commit}, nil
}

// blob is one side of a changed file.
type blob struct {
	present bool // something is at the path
	special bool // not a regular file: a symlink, a submodule or a directory
	big     bool // over the size limit: never read, so no data
	unread  bool // not read because a budget is spent: no data
	size    int64
	data    []byte // the whole content, only when read in full
	head    []byte // the first binaryProbe bytes, when read
}

func (b blob) generated() bool { return b.present && !b.special && hasGeneratedHeader(b.head) }

// stat measures the entry without reading it.
func (c *collector) stat(ctx context.Context, sha, p string) (blob, error) {
	if err := ctx.Err(); err != nil {
		return blob{}, fmt.Errorf("stat %q at %s: %w", p, sha, err)
	}
	t, err := c.tree(ctx, sha)
	if err != nil {
		return blob{}, err
	}
	info, err := fs.Lstat(t, p)
	switch {
	case errors.Is(err, fs.ErrNotExist):
		return blob{}, nil
	case errors.Is(err, forge.ErrSymlink), errors.Is(err, forge.ErrUnsupported):
		return blob{present: true, special: true}, nil
	case err != nil:
		return blob{}, fmt.Errorf("stat %q at %s: %w", p, sha, err)
	case !info.Mode().IsRegular():
		return blob{present: true, special: true}, nil
	}
	return blob{present: true, size: info.Size()}, nil
}

// canRead reports whether a blob of size bytes may be read now, and charges the read to the budgets if so.
func (c *collector) canRead(size int64) bool {
	if c.spent() || c.reads >= c.lim.maxReads || c.bytes+size > c.lim.maxBytes {
		return false
	}
	c.reads++
	c.bytes += size
	return true
}

// blob stats and, within the limits, reads one side of a file. wholeFile false reads only the leading bytes.
func (c *collector) blob(ctx context.Context, sha, p string, wholeFile bool) (blob, error) {
	b, err := c.stat(ctx, sha, p)
	if err != nil || !b.present || b.special {
		return b, err
	}
	switch {
	case b.size > c.lim.maxBlob:
		b.big = true
		return b, nil
	case !c.canRead(b.size):
		b.unread = true
		return b, nil
	}
	t, err := c.tree(ctx, sha)
	if err != nil {
		return blob{}, err
	}
	data, err := fs.ReadFile(t, p)
	if err != nil {
		return blob{}, fmt.Errorf("read %q at %s: %w", p, sha, err)
	}
	b.head = data[:min(len(data), binaryProbe)]
	if wholeFile {
		b.data = data
	}
	return b, nil
}

// attributesIn returns the supported part of the .gitattributes in directory dir at the evidence commit, or nil. A
// file that is not a regular file, is over the byte or line limit, cannot be read within the budgets or cannot be
// understood is ignored, and the ignored file makes the result uncertain, because lines it would have excluded are
// counted.
func (c *collector) attributesIn(ctx context.Context, dir string) (*attrFile, error) {
	if f, ok := c.attrs[dir]; ok {
		return f, nil
	}
	name := path.Join(dir, ".gitattributes")
	b, err := c.stat(ctx, c.evidence, name)
	if err != nil {
		return nil, err
	}
	var out *attrFile
	switch {
	case !b.present:
	case b.special || b.size > c.lim.maxAttrBytes || !c.canRead(b.size):
		c.uncertain = true
	default:
		data, rerr := c.read(ctx, c.evidence, name)
		if rerr != nil {
			return nil, rerr
		}
		c.charge(len(data))
		f, ok := parseAttributes(data, c.lim.maxAttrLines)
		if !ok {
			c.uncertain = true
			break
		}
		out = &f
	}
	c.attrs[dir] = out
	return out, nil
}

func (c *collector) read(ctx context.Context, sha, p string) ([]byte, error) {
	t, err := c.tree(ctx, sha)
	if err != nil {
		return nil, err
	}
	data, err := fs.ReadFile(t, p)
	if err != nil {
		return nil, fmt.Errorf("read %q at %s: %w", p, sha, err)
	}
	return data, nil
}

// linguistGenerated evaluates linguist-generated for p over the evidence commit's .gitattributes files, root first: a
// deeper file overrides a shallower one, and within a file the last matching line wins. Neither the change's own
// .gitattributes nor an earlier member's is ever read. Matching is charged to the work budget. When the budget runs out
// the answer is "not generated" and the result is uncertain.
func (c *collector) linguistGenerated(ctx context.Context, p string) (bool, error) {
	state := attrUnspecified
	dir := ""
	for {
		if err := ctx.Err(); err != nil {
			return false, fmt.Errorf("read attributes of %q: %w", p, err)
		}
		if c.spent() {
			c.uncertain = true
			return false, nil
		}
		f, err := c.attributesIn(ctx, dir)
		if err != nil {
			return false, err
		}
		rest := strings.TrimPrefix(strings.TrimPrefix(p, dir), "/")
		if f != nil {
			var ok bool
			if state, ok = f.apply(rest, state, c.charge); !ok {
				c.uncertain = true
				return false, nil
			}
		}
		i := strings.IndexByte(rest, '/')
		if i < 0 {
			return state == attrTrue, nil
		}
		dir = path.Join(dir, rest[:i])
	}
}

var lockfiles = map[string]bool{
	"go.sum": true, "go.work.sum": true, "package-lock.json": true, "npm-shrinkwrap.json": true, "yarn.lock": true,
	"pnpm-lock.yaml": true, "bun.lockb": true, "Cargo.lock": true, "poetry.lock": true, "Pipfile.lock": true,
	"uv.lock": true, "Gemfile.lock": true, "composer.lock": true, "mix.lock": true, "pubspec.lock": true,
	"Podfile.lock": true, "packages.lock.json": true, "gradle.lockfile": true, "flake.lock": true,
}

// A fixture is test data, not code the change adds, and only data files can be one: a name alone must not hide code.
// Under testdata, which Go never builds, a Go file is a fixture too. A file with no extension never is. A binary
// blob is excluded by its content instead (see hasBinaryMagic).
var fixtureDirs = map[string]bool{"fixtures": true, "__fixtures__": true, "__snapshots__": true}

var dataExts = map[string]bool{
	".json": true, ".jsonl": true, ".ndjson": true, ".yaml": true, ".yml": true, ".toml": true, ".txt": true,
	".csv": true, ".tsv": true, ".xml": true, ".golden": true, ".snap": true, ".md": true, ".svg": true,
	".html": true, ".htm": true, ".ini": true, ".bin": true, ".dat": true, ".png": true, ".jpg": true, ".jpeg": true,
	".gif": true, ".webp": true, ".ico": true, ".pdf": true, ".gz": true, ".zip": true, ".tar": true, ".wasm": true,
}

func isLockfile(p string) bool { return lockfiles[path.Base(p)] }

func inFixtureDir(p string) bool {
	dir, _ := path.Split(p)
	segs := strings.Split(strings.TrimSuffix(dir, "/"), "/")
	ext := strings.ToLower(path.Ext(p))
	if slices.Contains(segs, "testdata") && (ext == ".go" || dataExts[ext]) {
		return true
	}
	return slices.ContainsFunc(segs, func(seg string) bool { return fixtureDirs[seg] }) && dataExts[ext]
}

// collectFiles gathers the per-file evidence for the generated-source rule and the budget. A file under a path that
// is protected or not covered is not evaluated: it fails its own gate. Generated evidence never removes a path from
// the protected, access or owner checks, which were computed before.
//
// The work is ordered so that the reads go where the answer is. First every file is classified without a read, by its
// path, its attributes and the contract's flag. Then the files that count are read and diffed. Only then, with what is
// left of the read budget, is header evidence read for files the contract excluded, and only when it could change an
// outcome: the generated-source rule needs every file independent, so one hand-written file makes it moot. Otherwise a
// change that regenerates hundreds of generated files could starve the read of its one hand-written line.
func (c *collector) collectFiles(ctx context.Context, s *Snapshot, eff *contract.Effective, files []forge.ChangedFile) error {
	policies := make(map[string]*contract.PathPolicy, len(eff.Paths))
	for i := range eff.Paths {
		policies[eff.Paths[i].Path] = &eff.Paths[i]
	}
	sorted := slices.Clone(files)
	slices.SortFunc(sorted, func(a, b forge.ChangedFile) int {
		return strings.Compare(a.Path+"\x00"+a.PreviousPath, b.Path+"\x00"+b.PreviousPath)
	})
	var counted, pending []int // indexes into sorted and s.files
	for i := range sorted {
		if err := ctx.Err(); err != nil {
			return fmt.Errorf("collect file evidence: %w", err)
		}
		cf := sorted[i]
		pp, prev := policies[cf.Path], policies[cf.PreviousPath]
		if pp == nil || !pp.Covered || pp.Protected || (cf.PreviousPath != "" && (prev == nil || !prev.Covered || prev.Protected)) {
			s.files = append(s.files, fileShape{path: cf.Path, previous: cf.PreviousPath})
			continue
		}
		fsh, err := c.classify(ctx, cf, pp.Generated.Value)
		if err != nil {
			return err
		}
		s.files = append(s.files, fsh)
		switch {
		case fsh.excluded == "":
			counted = append(counted, i)
		case fsh.excluded == exclContract && !fsh.independent:
			pending = append(pending, i)
		}
	}
	// Pass 2: the files that count. The indexes of s.files and sorted agree: one entry per file, in order.
	for _, i := range counted {
		if err := ctx.Err(); err != nil {
			return fmt.Errorf("collect file evidence: %w", err)
		}
		if err := c.count(ctx, sorted[i], &s.files[i]); err != nil {
			return err
		}
		if s.files[i].excluded == "" {
			s.handWritten += s.files[i].lines
		}
	}
	if !headerEvidenceMatters(s.files) {
		return nil
	}
	for _, i := range pending {
		if err := ctx.Err(); err != nil {
			return fmt.Errorf("collect file evidence: %w", err)
		}
		if err := c.contractEvidence(ctx, sorted[i], &s.files[i]); err != nil {
			return err
		}
	}
	return nil
}

// headerEvidenceMatters reports whether header evidence for contract-excluded files can change an outcome: only if every
// other file is independent evidence already, since the generated-source rule needs them all.
func headerEvidenceMatters(files []fileShape) bool {
	for i := range files {
		if f := &files[i]; !f.independent && (!f.evaluated || f.excluded != exclContract) {
			return false
		}
	}
	return true
}

// classify decides, without reading any blob, whether a file is excluded and whether attributes make it independent
// evidence of generation.
//
// A file's exclusion is decided by its new path and by merged evidence only (SEC-1, INT-19). The old path of a rename
// or copy is never consulted for it, or a change could rename a lockfile or a generated stub into code and keep the
// exclusion. The old path serves only the line count, which diffs the old content against the new.
func (c *collector) classify(ctx context.Context, cf forge.ChangedFile, contractGenerated bool) (fileShape, error) {
	fsh := fileShape{path: cf.Path, previous: cf.PreviousPath, evaluated: true}
	linguist, err := c.linguistGenerated(ctx, cf.Path)
	if err != nil {
		return fsh, err
	}
	fsh.independent = linguist
	switch {
	case contractGenerated:
		fsh.excluded = exclContract
	case linguist:
		fsh.excluded = exclLinguist
	case isLockfile(cf.Path):
		fsh.excluded = exclLockfile
	case inFixtureDir(cf.Path):
		fsh.excluded = exclFixture
	}
	return fsh, nil
}

// contractEvidence reads the headers of a contract-excluded file: it is independent evidence of generation when the
// header is in both the blob at the group's base and the candidate's (a removal needs only the base's).
func (c *collector) contractEvidence(ctx context.Context, cf forge.ChangedFile, fsh *fileShape) error {
	base, err := c.blob(ctx, c.evidence, cf.Path, false)
	if err != nil || !base.generated() {
		return err
	}
	if cf.Status != forge.FileRemoved {
		after, aerr := c.blob(ctx, c.candidate, cf.Path, false)
		if aerr != nil || !after.generated() {
			return aerr
		}
	}
	fsh.independent = true
	return nil
}

// count reads a file that counts and decides its lines, or that it is excluded after all: by a generated header in both
// the blob at the group's base and the candidate's blob (a header only in the candidate is a hint and excludes
// nothing), or because it is binary.
func (c *collector) count(ctx context.Context, cf forge.ChangedFile, fsh *fileShape) error {
	removed := cf.Status == forge.FileRemoved
	oldPath := cf.Path
	if cf.PreviousPath != "" {
		oldPath = cf.PreviousPath
	}
	var before, after blob
	var err error
	if cf.Status != forge.FileAdded {
		if before, err = c.blob(ctx, c.baseline, oldPath, true); err != nil {
			return err
		}
	}
	if !removed {
		if after, err = c.blob(ctx, c.candidate, cf.Path, true); err != nil {
			return err
		}
	}
	// The blob at the group's base for the same path, read only when it can decide something, and shared with the
	// member's baseline blob when they are one commit.
	base := &baseReader{c: c, path: cf.Path, shared: c.evidence == c.baseline && oldPath == cf.Path, before: before}
	if removed || after.generated() {
		ev, eerr := base.get(ctx)
		if eerr != nil {
			return eerr
		}
		if ev.generated() {
			fsh.independent = true
			fsh.excluded = exclHeader
			return nil
		}
	}
	// Binary: a known binary format in the change's blob, or a NUL in the merged base's blob for the path. A NUL in the
	// change's own text proves nothing, since it could hide a script of any extension.
	binary := hasBinaryMagic(after.head)
	if !binary && (hasNUL(before.head) || hasNUL(after.head)) {
		ev, eerr := base.get(ctx)
		if eerr != nil {
			return eerr
		}
		binary = hasNUL(ev.head)
	}
	if binary {
		fsh.excluded = exclBinaryBlob
		return nil
	}
	fsh.lines = c.countLines(before, after)
	return nil
}

// baseReader reads the blob at the group's base for one path, at most once, and shares the member baseline's blob
// when the two are one commit.
type baseReader struct {
	c      *collector
	path   string
	shared bool
	before blob
	done   bool
	blob   blob
}

func (b *baseReader) get(ctx context.Context) (blob, error) {
	if b.done {
		return b.blob, nil
	}
	b.done = true
	if b.shared {
		b.blob = b.before
		return b.blob, nil
	}
	var err error
	b.blob, err = b.c.blob(ctx, b.c.evidence, b.path, false)
	return b.blob, err
}

// collisions returns the read-only paths that have a sibling with a different name that folds to the same name, in the
// member's baseline or its candidate, at any level of the path (CON-7). Such a path matches the contract as written, yet
// collides with the sibling on a case-insensitive or normalizing checkout, and CODEOWNERS, which does not fold, would
// ask the owner of the catch-all rule rather than the owner of the sibling. When the work budget is spent the answer is
// unknown and counts as a collision: absence cannot be shown.
func (c *collector) collisions(ctx context.Context, eff *contract.Effective) ([]string, error) {
	var out []string
	for i := range eff.Paths {
		if err := ctx.Err(); err != nil {
			return nil, fmt.Errorf("check for folded siblings: %w", err)
		}
		pp := &eff.Paths[i]
		if pp.Access != contract.AccessReadOnly || pp.Protected || !pp.Covered {
			continue
		}
		hit, err := c.collides(ctx, pp.Path)
		if err != nil {
			return nil, err
		}
		if hit {
			out = append(out, pp.Path)
		}
	}
	return sortedUnique(out), nil
}

// segKey is [contract.SegmentKey], memoized and charged to the work budget. ok is false when the budget is spent.
func (c *collector) segKey(seg string) (key string, ok bool) {
	if k, hit := c.segKeys[seg]; hit {
		return k, true
	}
	if !c.charge(32 + 4*len(seg)) {
		c.uncertain = true
		return "", false
	}
	c.keys++
	k := contract.SegmentKey(seg)
	c.segKeys[seg] = k
	return k, true
}

func (c *collector) collides(ctx context.Context, p string) (bool, error) {
	segs := strings.Split(p, "/")
	for i, seg := range segs {
		if err := ctx.Err(); err != nil {
			return false, fmt.Errorf("check for folded siblings: %w", err)
		}
		key, ok := c.segKey(seg)
		if !ok {
			return true, nil
		}
		parent := strings.Join(segs[:i], "/")
		for _, sha := range []string{c.baseline, c.candidate} {
			idx, ok, err := c.index(ctx, sha, parent)
			if err != nil {
				return false, err
			}
			if !ok {
				return true, nil
			}
			c.lookups++
			if slices.ContainsFunc(idx[key], func(n string) bool { return n != seg }) {
				return true, nil
			}
		}
	}
	return false, nil
}

// index returns the names in a directory of a commit by their [contract.SegmentKey], built once. The listing is
// in-memory work on a tree already fetched, so it is charged to the work budget and not to the read cap. ok is false
// when the budget is gone. A directory that is absent, is a file, or is reached through a symlink or a submodule has no
// names.
func (c *collector) index(ctx context.Context, sha, dir string) (idx map[string][]string, ok bool, err error) {
	if err = ctx.Err(); err != nil {
		return nil, false, fmt.Errorf("list %q at %s: %w", dir, sha, err)
	}
	key := sha + "\x00" + dir
	if idx, ok = c.dirs[key]; ok {
		return idx, true, nil
	}
	if c.spent() {
		c.uncertain = true
		return nil, false, nil
	}
	t, err := c.tree(ctx, sha)
	if err != nil {
		return nil, false, err
	}
	name := dir
	if name == "" {
		name = "."
	}
	idx = map[string][]string{}
	info, err := fs.Lstat(t, name)
	switch {
	case errors.Is(err, fs.ErrNotExist), errors.Is(err, forge.ErrSymlink), errors.Is(err, forge.ErrUnsupported):
		c.dirs[key] = idx
		return idx, true, nil
	case err != nil:
		return nil, false, fmt.Errorf("stat %q at %s: %w", dir, sha, err)
	case !info.IsDir():
		c.dirs[key] = idx
		return idx, true, nil
	}
	entries, err := fs.ReadDir(t, name)
	if err != nil {
		return nil, false, fmt.Errorf("list %q at %s: %w", dir, sha, err)
	}
	for i, e := range entries {
		if i%256 == 0 {
			if err = ctx.Err(); err != nil {
				return nil, false, fmt.Errorf("list %q at %s: %w", dir, sha, err)
			}
		}
		k, kok := c.segKey(e.Name())
		if !kok {
			return nil, false, nil
		}
		idx[k] = append(idx[k], e.Name())
	}
	if err = ctx.Err(); err != nil {
		return nil, false, fmt.Errorf("list %q at %s: %w", dir, sha, err)
	}
	c.dirs[key] = idx
	return idx, true, nil
}

// countLines is the lines added plus deleted between two blobs. An absent side has none, and a side that is not a
// regular file counts as one line. A side that was not read (over the size limit, or a budget was spent) is bounded by
// its size in bytes, and one that the diff gave up on by its lines. Any fallback marks the count uncertain and is an
// upper bound.
func (c *collector) countLines(before, after blob) int {
	bound := func(b blob) int {
		switch {
		case !b.present:
			return 0
		case b.special:
			return 1
		case b.big || b.unread:
			return int(min(b.size, 1<<30))
		}
		return countLines(b.data)
	}
	if before.big || after.big || before.unread || after.unread {
		c.uncertain = true
		return bound(before) + bound(after)
	}
	if before.special || after.special {
		return bound(before) + bound(after)
	}
	budget := min(c.lim.fileWork, c.lim.totalWork-c.work)
	n, spent, ok := changedLines(before.data, after.data, budget)
	c.work += spent
	if !ok {
		c.uncertain = true
		return bound(before) + bound(after)
	}
	return n
}
