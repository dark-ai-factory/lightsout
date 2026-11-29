// Copyright 2026 The Lightsout Authors
// SPDX-License-Identifier: Apache-2.0

package github

import (
	"bytes"
	"context"
	"crypto/sha1" //nolint:gosec // git object IDs are SHA-1; the digest names a blob locally, it is not a security hash
	"crypto/sha256"
	"encoding/base64"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"hash"
	"io"
	"maps"
	"net/http"
	"net/url"
	"slices"
	"strconv"
	"strings"
	"time"

	"github.com/elliott-davis/lightsout/internal/forge"
	"github.com/elliott-davis/lightsout/internal/forge/gittree"
	"github.com/elliott-davis/lightsout/internal/forge/pushrule"
)

var _ forge.BranchPusher = (*Pusher)(nil)

const (
	// updateRefsMutation moves one ref as a compare-and-swap: GitHub applies it only when the ref is at beforeOid, and
	// the zero OID means "must not exist". It is the only atomic ref update GitHub offers, because the REST routes
	// create or fast-forward without a precondition (SEC-2).
	updateRefsMutation = `mutation($r:ID!,$u:[RefUpdate!]!){updateRefs(input:{repositoryId:$r,refUpdates:$u}){clientMutationId}}`
	// updateRefsAccept is the preview media type of updateRefs. WI-40 confirms whether GA GitHub still needs it.
	updateRefsAccept = "application/vnd.github.update-refs-preview+json"
	gqlUnprocessable = "UNPROCESSABLE"
	// refReadTimeout bounds the one ref read that sorts a refused mutation, which runs after the caller's context.
	refReadTimeout = 30 * time.Second
	gitModeBlob    = "100644"
	gitModeExec    = "100755"
	// maxMutationAnswer caps the updateRefs answer. A longer one is unresolved: the mutation may have been applied.
	maxMutationAnswer = 16 << 20
)

// PushBinding is what a [Pusher] is bound to: one repository, one factory ref and one trusted base, with the push
// policy and the control plane's check of the assignment.
type PushBinding struct {
	Repo forge.RepoID
	// Ref is refs/heads/factory/<change-id>. The default branch is refused.
	Ref string
	// TrustedBase is the full SHA the control plane chose for this change, normally the head of the base branch. Every
	// parent must descend from it, and the policy is judged over everything that differs from it.
	TrustedBase string
	// Policy bounds what the branch may differ in from the trusted base. Deny is required, and Workflows must be
	// false: the push token never holds the workflows permission (SEC-3).
	Policy forge.PushPolicy
	// Authorize is the control plane's live check that the principal this pusher acts for may still push this change.
	// The client must carry a [PushPermissions] token, which never leaves the control plane. Authorize rechecks the
	// same principal, installation, repo, ref, trusted base and assignment revision: a reassignment, even to the same
	// coder on a new base, makes it fail. It runs at bind, at the start of each Push and immediately before the ref
	// mutation. The window that remains after the last call is the caller's to serialize (WI-30).
	Authorize func(ctx context.Context) error
}

// Pusher implements [forge.BranchPusher] for one ref on GitHub. It has no merge, enqueue, check or issue methods.
// It is safe for concurrent use.
type Pusher struct {
	c      *Client
	repo   forge.RepoID
	rp     string
	ref    string
	base   string
	policy forge.PushPolicy
	auth   func(ctx context.Context) error
	nodeID string
}

// Pusher binds a pusher to b. It refuses a binding that is malformed, whose ref is the default branch or not a
// factory ref, whose trusted base is not a commit of the repository, or that Authorize refuses.
func (c *Client) Pusher(ctx context.Context, b PushBinding) (*Pusher, error) {
	switch {
	case b.Policy.Deny == nil || b.Authorize == nil:
		return nil, fmt.Errorf("github: bind pusher: a push policy needs a Deny function and a binding needs Authorize: %w", forge.ErrInvalid)
	case b.Policy.Workflows:
		return nil, fmt.Errorf("github: bind pusher: the push token never holds workflows: %w", forge.ErrUnsupported)
	}
	if _, ok := pushrule.ChangeIDFromRef(b.Ref); !ok {
		return nil, fmt.Errorf("github: bind pusher: ref is not %s<change-id>: %w", pushrule.FactoryRefPrefix, forge.ErrForbidden)
	}
	if !isFullSHA(b.TrustedBase) || allZero(b.TrustedBase) {
		return nil, fmt.Errorf("github: bind pusher: the trusted base is not a full commit SHA: %w", forge.ErrInvalid)
	}
	rp, err := repoPath(b.Repo)
	if err != nil {
		return nil, refusal("bind", err)
	}
	r, err := c.pushRepo(ctx, rp, b.Repo)
	if err != nil {
		return nil, refusal("bind", err)
	}
	if "refs/heads/"+r.DefaultBranch == b.Ref {
		return nil, fmt.Errorf("github: bind pusher: ref is the default branch: %w", forge.ErrForbidden)
	}
	ok, err := c.CommitExists(ctx, b.Repo, b.TrustedBase)
	if err != nil {
		return nil, refusal("bind", err)
	}
	if !ok {
		return nil, fmt.Errorf("github: bind pusher: the trusted base is not a commit of the repository: %w", forge.ErrInvalid)
	}
	if err := b.Authorize(ctx); err != nil {
		return nil, authError(ctx, "github: bind pusher: authorize", err)
	}
	return &Pusher{c: c, repo: b.Repo, rp: rp, ref: b.Ref, base: b.TrustedBase, policy: b.Policy, auth: b.Authorize, nodeID: r.NodeID}, nil
}

// pushRepo reads the repository and checks that the answer is the one asked for and carries the node ID that
// updateRefs needs.
func (c *Client) pushRepo(ctx context.Context, rp string, repo forge.RepoID) (*repoDTO, error) {
	var r repoDTO
	if _, err := c.get(ctx, "get repo", rp, nil, &r); err != nil {
		return nil, err
	}
	if strconv.FormatInt(r.ID, 10) != string(repo) || r.NodeID == "" || r.DefaultBranch == "" {
		return nil, fmt.Errorf("github: get repo %s: malformed answer: %w", repo, forge.ErrIncomplete)
	}
	return &r, nil
}

func allZero(s string) bool { return strings.Trim(s, "0") == "" }

// refusalSentinels are the sentinels of a definitive refusal, in the order a flattened error picks them.
var refusalSentinels = []error{forge.ErrConflict, forge.ErrForbidden, forge.ErrInvalid, forge.ErrTooLarge, forge.ErrSymlink, forge.ErrNotFound, forge.ErrUnsupported}

// refusal shapes an error from before the ref mutation, where nothing has moved the ref. A context error, a rate
// limit and an incomplete answer pass through (wrapped once), so they are never refusals. An error that matches a
// refusal sentinel becomes a single chain to that sentinel, which flattens the mapper's two-verb 404 and 422 errors.
// Anything else is ErrIncomplete: the adapter does not know what it was.
func refusal(op string, err error) error {
	var rl *forge.RateLimitError
	switch {
	case errors.Is(err, context.Canceled), errors.Is(err, context.DeadlineExceeded), errors.Is(err, forge.ErrIncomplete), errors.As(err, &rl):
		return fmt.Errorf("github: push: %s: %w", op, err)
	}
	var te *tokenError
	if errors.As(err, &te) {
		return fmt.Errorf("github: push: %s: the push token is unavailable: %w", op, forge.ErrIncomplete)
	}
	for _, s := range refusalSentinels {
		if errors.Is(err, s) {
			return fmt.Errorf("github: push: %s: %s: %w", op, err.Error(), s)
		}
	}
	return fmt.Errorf("github: push: %s: %s: %w", op, err.Error(), forge.ErrIncomplete)
}

// sentinelErr is a single-chain refusal with a fixed text.
func sentinelErr(sentinel error, format string, args ...any) error {
	return fmt.Errorf("github: push: "+format+": %w", append(args, sentinel)...)
}

func (p *Pusher) authorize(ctx context.Context) error {
	if err := p.auth(ctx); err != nil {
		return authError(ctx, "github: push: authorize", err)
	}
	return nil
}

// authError shapes a failed Authorize. A cancellation or deadline is not the control plane's answer, so it never
// becomes ErrForbidden and is not a refusal: the chain holds only the context error. Any other failure is a refusal.
func authError(ctx context.Context, op string, err error) error {
	switch {
	case errors.Is(err, context.Canceled):
		return fmt.Errorf("%s: %w", op, context.Canceled)
	case errors.Is(err, context.DeadlineExceeded):
		return fmt.Errorf("%s: %w", op, context.DeadlineExceeded)
	case ctx.Err() != nil:
		return fmt.Errorf("%s: %s: %w", op, err.Error(), ctx.Err())
	}
	return fmt.Errorf("%s: %s: %w", op, err.Error(), forge.ErrForbidden)
}

type refAnswer struct {
	Ref    string `json:"ref"`
	Object struct {
		Type string `json:"type"`
		SHA  string `json:"sha"`
	} `json:"object"`
}

// readRef reads the bound ref exactly, with the singular git/ref route. A 404 is "absent".
func (p *Pusher) readRef(ctx context.Context) (sha string, exists bool, err error) {
	rpath, err := refPath(strings.TrimPrefix(p.ref, "refs/"))
	if err != nil {
		return "", false, err
	}
	var a refAnswer
	if _, err := p.c.get(ctx, "get ref", p.rp+"/git/ref/"+rpath, nil, &a); err != nil {
		if isNotFound(err) {
			return "", false, nil
		}
		return "", false, err
	}
	if a.Ref != p.ref || a.Object.Type != typeCommit || !isFullSHA(a.Object.SHA) {
		return "", false, fmt.Errorf("github: get ref: not the exact commit ref asked for: %w", forge.ErrIncomplete)
	}
	return a.Object.SHA, true, nil
}

// blobID is the git object ID of a blob, SHA-1 or SHA-256 to match the repository's object format.
func blobID(sha256Repo bool, data []byte) string {
	var h hash.Hash
	if sha256Repo {
		h = sha256.New()
	} else {
		h = sha1.New() //nolint:gosec // see the import
	}
	_, _ = h.Write([]byte("blob " + strconv.Itoa(len(data)) + "\x00"))
	_, _ = h.Write(data)
	return hex.EncodeToString(h.Sum(nil))
}

// modeStrings are a tree entry's git mode and object type.
func modeStrings(m gittree.EntryMode) (mode, typ string) {
	switch m { //nolint:exhaustive // every other mode is a regular file here
	case gittree.ModeExecutable:
		return gitModeExec, typeBlob
	case gittree.ModeSymlink:
		return "120000", typeBlob
	case gittree.ModeGitlink:
		return "160000", typeCommit
	case gittree.ModeTree:
		return "040000", typeTree
	}
	return gitModeBlob, typeBlob
}

func noLoad(string, int) ([]byte, error) {
	return nil, fmt.Errorf("github: push: the validation tree reads no content: %w", forge.ErrIncomplete)
}

func nonTree(entries []gittree.Entry) []gittree.Entry {
	return slices.DeleteFunc(slices.Clone(entries), func(e gittree.Entry) bool { return e.Mode == gittree.ModeTree })
}

type createdObject struct {
	SHA string `json:"sha"`
}

type createdCommit struct {
	SHA  string `json:"sha"`
	Tree struct {
		SHA string `json:"sha"`
	} `json:"tree"`
	Parents []struct {
		SHA string `json:"sha"`
	} `json:"parents"`
}

func (c *createdCommit) matches(tree, parent string) bool {
	return c.Tree.SHA == tree && len(c.Parents) == 1 && c.Parents[0].SHA == parent
}

type treeItem struct {
	Path string  `json:"path"`
	Mode string  `json:"mode"`
	Type string  `json:"type"`
	SHA  *string `json:"sha"`
}

// pushPlan is the tree a push will create, worked out locally before anything is uploaded.
type pushPlan struct {
	parent        string
	before        string // the beforeOid of the mutation
	parentTree    string
	baseEntries   []gittree.Entry
	parentEntries []gittree.Entry
	applied       []gittree.Entry // non-tree entries carry their blob ID
	blobs         map[string][]byte
	byPath        map[string]int
}

// Push implements [forge.BranchPusher]. Everything before the ref mutation only creates objects, and every refusal it
// returns satisfies [forge.IsPushRefusal]. The mutation is one updateRefs compare-and-swap whose outcome is never
// proved by reading the ref: a result the pusher cannot show is a [*forge.UnresolvedPushError].
func (p *Pusher) Push(ctx context.Context, expectedParentSHA string, change forge.Change) (string, error) {
	if err := p.recheck(ctx, expectedParentSHA); err != nil {
		return "", err
	}
	plan := &pushPlan{parent: expectedParentSHA}
	if err := p.fence(ctx, plan); err != nil {
		return "", err
	}
	if err := p.checkAncestry(ctx, plan); err != nil {
		return "", err
	}
	if err := p.buildTree(ctx, plan, change); err != nil {
		return "", err
	}
	// 5. Policy, before any upload.
	if err := p.checkPolicy(plan.baseEntries, plan.applied); err != nil {
		return "", err
	}
	if err := p.checkUploadCap(plan); err != nil {
		return "", err
	}
	newSHA, tree, err := p.writeObjects(ctx, plan, change)
	if err != nil {
		return "", err
	}
	if err := p.verify(ctx, plan, newSHA, tree); err != nil {
		return "", err
	}
	// 9 and 10. Move the ref.
	return p.updateRef(ctx, plan.before, newSHA)
}

// recheck is step 1: validate the parent, re-authorize and re-read the repository.
func (p *Pusher) recheck(ctx context.Context, parent string) error {
	if !isFullSHA(parent) || allZero(parent) {
		return sentinelErr(forge.ErrNotFound, "the expected parent is not a full commit SHA")
	}
	if err := p.authorize(ctx); err != nil {
		return err
	}
	r, err := p.c.pushRepo(ctx, p.rp, p.repo)
	if err != nil {
		return refusal("read repo", err)
	}
	if "refs/heads/"+r.DefaultBranch == p.ref {
		return sentinelErr(forge.ErrForbidden, "the ref is the default branch")
	}
	if r.NodeID != p.nodeID {
		return sentinelErr(forge.ErrIncomplete, "the repository's node ID changed")
	}
	return nil
}

// fence is step 2: an exact ref read decides the mutation's beforeOid, and the ref must be at the expected parent.
func (p *Pusher) fence(ctx context.Context, plan *pushPlan) error {
	head, exists, err := p.readRef(ctx)
	if err != nil {
		return refusal("read ref", err)
	}
	plan.before = strings.Repeat("0", len(plan.parent))
	if !exists {
		return nil
	}
	if head != plan.parent {
		return sentinelErr(forge.ErrConflict, "the ref is at %s, not the expected parent", head)
	}
	plan.before = plan.parent
	bpath, err := refPath(strings.TrimPrefix(p.ref, "refs/heads/"))
	if err != nil {
		return refusal("protection", err)
	}
	var br struct {
		Name      string `json:"name"`
		Protected *bool  `json:"protected"`
	}
	if _, err := p.c.get(ctx, "get branch", p.rp+"/branches/"+bpath, nil, &br); err != nil {
		return refusal("read branch", err)
	}
	if br.Name != strings.TrimPrefix(p.ref, "refs/heads/") || br.Protected == nil {
		return sentinelErr(forge.ErrIncomplete, "GitHub answered a branch that is not the one asked for")
	}
	if *br.Protected {
		return sentinelErr(forge.ErrForbidden, "the ref is protected")
	}
	return nil
}

// checkAncestry is step 3: the parent must exist and descend from the trusted base.
func (p *Pusher) checkAncestry(ctx context.Context, plan *pushPlan) error {
	ok, err := p.c.CommitExists(ctx, p.repo, plan.parent)
	if err != nil {
		return refusal("read parent", err)
	}
	if !ok {
		return sentinelErr(forge.ErrNotFound, "the expected parent is not a commit of the repository")
	}
	// SEC-2, SEC-3: a new factory ref starts at the trusted base, never at a descendant someone else made.
	if allZero(plan.before) && plan.parent != p.base {
		return sentinelErr(forge.ErrForbidden, "a new factory ref must start at the trusted base")
	}
	cmp, err := p.c.compare(ctx, p.rp, p.base, plan.parent)
	switch {
	case isNotFound(err):
		return sentinelErr(forge.ErrForbidden, "the parent does not descend from the trusted base")
	case err != nil:
		return refusal("compare", err)
	case cmp.MergeBase.SHA != p.base:
		return sentinelErr(forge.ErrForbidden, "the parent does not descend from the trusted base")
	}
	return nil
}

// buildTree is step 4: list the base and the parent, apply the change locally and validate the result.
func (p *Pusher) buildTree(ctx context.Context, plan *pushPlan, change forge.Change) error {
	baseTree, err := p.c.rootTree(ctx, p.rp, p.base)
	if err != nil {
		return refusal("read base commit", err)
	}
	if plan.parentTree, err = p.c.rootTree(ctx, p.rp, plan.parent); err != nil {
		return refusal("read parent commit", err)
	}
	if plan.baseEntries, err = p.c.listTree(ctx, p.rp, baseTree); err != nil {
		return refusal("list base tree", err)
	}
	if plan.parentEntries, err = p.c.listTree(ctx, p.rp, plan.parentTree); err != nil {
		return refusal("list parent tree", err)
	}
	if plan.applied, err = pushrule.Apply(plan.parentEntries, change); err != nil {
		return err
	}
	if _, err = gittree.NewLazy(plan.applied, p.c.cfg.TreeLimits, noLoad); err != nil {
		return pushrule.TreeError(err)
	}
	for _, e := range plan.applied {
		if pushrule.HasDotGit(e.Path) {
			return sentinelErr(forge.ErrForbidden, "path %q has a .git segment", e.Path)
		}
	}
	sha256Repo := len(plan.parent) == 64
	plan.blobs = map[string][]byte{} // blob ID to bytes, one upload per distinct content
	plan.byPath = make(map[string]int, len(plan.applied))
	for i := range plan.applied {
		e := &plan.applied[i]
		plan.byPath[e.Path] = i
		if e.Mode != gittree.ModeTree && e.SHA == "" {
			e.SHA = blobID(sha256Repo, e.Data)
			plan.blobs[e.SHA] = e.Data
		}
	}
	return nil
}

// checkPolicy refuses a symlink or gitlink anywhere in what differs (SEC-3), a workflow path without the permission
// and any path Deny reports, over everything that differs.
func (p *Pusher) checkPolicy(from, to []gittree.Entry) error {
	if err := pushrule.CheckModes(from, to); err != nil {
		return err
	}
	for _, path := range pushrule.Diff(from, to) {
		if err := pushrule.CheckPath(path, p.policy); err != nil {
			return err
		}
	}
	return nil
}

// checkUploadCap refuses a push that would upload more distinct new blobs, or more bytes of them, than the
// configured cap (SEC-1, COST-3). Identical contents share one blob ID and count once.
func (p *Pusher) checkUploadCap(plan *pushPlan) error {
	var total int64
	for _, b := range plan.blobs {
		total += int64(len(b))
	}
	if len(plan.blobs) > p.c.cfg.MaxPushBlobs {
		return sentinelErr(forge.ErrTooLarge, "the push uploads %d new blobs, more than the %d allowed", len(plan.blobs), p.c.cfg.MaxPushBlobs)
	}
	if total > p.c.cfg.MaxPushBytes {
		return sentinelErr(forge.ErrTooLarge, "the push uploads %d bytes of new blobs, more than the %d allowed", total, p.c.cfg.MaxPushBytes)
	}
	return nil
}

// writeObjects is step 6. It returns the new commit and its tree.
func (p *Pusher) writeObjects(ctx context.Context, plan *pushPlan, change forge.Change) (commitSHA, treeSHA string, err error) {
	for _, id := range slices.Sorted(maps.Keys(plan.blobs)) {
		body := map[string]string{"content": base64.StdEncoding.EncodeToString(plan.blobs[id]), "encoding": "base64"}
		var out createdObject
		if err = p.c.send(ctx, "create blob", http.MethodPost, p.rp+"/git/blobs", body, &out); err != nil {
			return "", "", refusal("create blob", err)
		}
		if out.SHA != id {
			return "", "", sentinelErr(forge.ErrIncomplete, "GitHub stored a blob under another ID")
		}
	}
	items := make([]treeItem, 0, len(change.Writes)+len(change.Deletes))
	// Deletes go first: a file replaced by a directory (or the reverse) deletes the old path and then writes below
	// or at it, and the items apply in order.
	parentMode := make(map[string]gittree.EntryMode, len(plan.parentEntries))
	for _, e := range plan.parentEntries {
		parentMode[e.Path] = e.Mode
	}
	for _, d := range change.Deletes {
		mode, typ := modeStrings(parentMode[d])
		items = append(items, treeItem{Path: d, Mode: mode, Type: typ})
	}
	for _, w := range change.Writes {
		e := plan.applied[plan.byPath[w.Path]]
		mode, typ := modeStrings(e.Mode)
		id := e.SHA
		items = append(items, treeItem{Path: w.Path, Mode: mode, Type: typ, SHA: &id})
	}
	var tree createdObject
	if err = p.c.send(ctx, "create tree", http.MethodPost, p.rp+"/git/trees", map[string]any{"base_tree": plan.parentTree, "tree": items}, &tree); err != nil {
		return "", "", refusal("create tree", err)
	}
	if !isFullSHA(tree.SHA) {
		return "", "", sentinelErr(forge.ErrIncomplete, "GitHub answered a tree without an ID")
	}
	// No author or committer: GitHub signs the commit as the App.
	var commit createdCommit
	if err = p.c.send(ctx, "create commit", http.MethodPost, p.rp+"/git/commits",
		map[string]any{"message": change.Message, "tree": tree.SHA, "parents": []string{plan.parent}}, &commit); err != nil {
		return "", "", refusal("create commit", err)
	}
	if !isFullSHA(commit.SHA) || allZero(commit.SHA) || !commit.matches(tree.SHA, plan.parent) {
		return "", "", sentinelErr(forge.ErrIncomplete, "GitHub answered a commit that is not the one asked for")
	}
	return commit.SHA, tree.SHA, nil
}

// verify is steps 7 and 8: read back what GitHub stored and require exactly what was meant, run the final policy
// checks over what was stored and authorize once more.
func (p *Pusher) verify(ctx context.Context, plan *pushPlan, newSHA, tree string) error {
	var again createdCommit
	if _, err := p.c.get(ctx, "read back commit", p.rp+"/git/commits/"+url.PathEscape(newSHA), nil, &again); err != nil {
		return refusal("read back commit", err)
	}
	if again.SHA != newSHA || !again.matches(tree, plan.parent) {
		return sentinelErr(forge.ErrIncomplete, "the stored commit is not the one created")
	}
	stored, err := p.c.listTree(ctx, p.rp, again.Tree.SHA)
	if err != nil {
		return refusal("list read-back tree", err)
	}
	if err := sameTree(nonTree(plan.applied), nonTree(stored)); err != nil {
		return err
	}
	if err := p.checkPolicy(plan.baseEntries, stored); err != nil {
		return err
	}
	for _, e := range stored {
		if pushrule.HasDotGit(e.Path) {
			return sentinelErr(forge.ErrForbidden, "the stored tree has a .git path")
		}
	}
	return p.authorize(ctx)
}

// sameTree requires the stored non-tree entries to equal the intended ones: the same paths, modes and blob IDs. The
// error names a path and both modes, never content.
func sameTree(want, got []gittree.Entry) error {
	stored := make(map[string]gittree.Entry, len(got))
	for _, e := range got {
		if _, dup := stored[e.Path]; dup {
			return sentinelErr(forge.ErrIncomplete, "read back: %q is listed twice in the stored tree", e.Path)
		}
		stored[e.Path] = e
	}
	for _, w := range want {
		g, ok := stored[w.Path]
		switch {
		case !ok:
			return sentinelErr(forge.ErrIncomplete, "read back: %q is missing from the stored tree", w.Path)
		case g.Mode != w.Mode:
			return sentinelErr(forge.ErrIncomplete, "read back: %q is stored as %s, meant to be %s", w.Path, g.Mode, w.Mode)
		case g.SHA != w.SHA:
			return sentinelErr(forge.ErrIncomplete, "read back: %q is stored with another blob than meant", w.Path)
		}
	}
	if len(got) != len(want) {
		meant := make(map[string]struct{}, len(want))
		for _, w := range want {
			meant[w.Path] = struct{}{}
		}
		for _, g := range got {
			if _, ok := meant[g.Path]; !ok {
				return sentinelErr(forge.ErrIncomplete, "read back: %q is in the stored tree and was not meant to be", g.Path)
			}
		}
	}
	return nil
}

type updateRefsAnswer struct {
	Data struct {
		UpdateRefs json.RawMessage `json:"updateRefs"`
	} `json:"data"`
	Errors []struct {
		Type string `json:"type"`
		Path []any  `json:"path"`
	} `json:"errors"`
}

func hasKey(m map[string]json.RawMessage, k string) bool {
	_, ok := m[k]
	return ok
}

// rootPath reports whether a GraphQL error path is empty or exactly ["updateRefs"].
func rootPath(path []any) bool {
	if len(path) == 0 {
		return true
	}
	s, ok := path[0].(string)
	return len(path) == 1 && ok && s == "updateRefs"
}

func unresolved(commit, cause string) error {
	return &forge.UnresolvedPushError{Commit: commit, Cause: errors.New(cause)}
}

// updateRef sends the compare-and-swap and sorts how it ended. It never retries and never reads the ref to prove a
// success. The request has a body and no GetBody, so the transport does not replay it after a 401.
func (p *Pusher) updateRef(ctx context.Context, before, newSHA string) (string, error) {
	body, err := json.Marshal(map[string]any{
		gqlQueryKey: updateRefsMutation,
		gqlVariablesKey: map[string]any{
			"r": p.nodeID,
			"u": []map[string]any{{"name": p.ref, "beforeOid": before, "afterOid": newSHA, "force": false}},
		},
	})
	if err != nil {
		return "", sentinelErr(forge.ErrIncomplete, "encode the mutation")
	}
	req, err := http.NewRequestWithContext(ctx, http.MethodPost, p.c.graphqlURL, bytes.NewReader(body))
	if err != nil {
		return "", sentinelErr(forge.ErrIncomplete, "build the mutation")
	}
	req.GetBody = nil // never replayed after a 401: see authTransport.RoundTrip
	req.Header.Set("Content-Type", "application/json")
	req.Header.Set("Accept", updateRefsAccept)
	req.Header.Set("User-Agent", userAgent)
	resp, err := p.c.http.Do(req)
	if err != nil {
		// Anything after the send may have reached GitHub, and the text of a transport error is not ours.
		if ctx.Err() != nil {
			return "", &forge.UnresolvedPushError{Commit: newSHA, Cause: ctx.Err()}
		}
		var te *tokenError
		if errors.As(err, &te) {
			// The token was never obtained, so nothing was sent.
			return "", sentinelErr(forge.ErrIncomplete, "the push token is unavailable")
		}
		return "", unresolved(newSHA, "transport failure")
	}
	data, rerr := io.ReadAll(io.LimitReader(resp.Body, maxMutationAnswer+1))
	_ = resp.Body.Close()
	return p.sortAnswer(ctx, resp, data, rerr, before, newSHA)
}

// sortAnswer classifies the mutation's HTTP answer (see the outcome table in docs/design/github.md).
func (p *Pusher) sortAnswer(ctx context.Context, resp *http.Response, data []byte, rerr error, before, newSHA string) (string, error) {
	switch {
	case resp.StatusCode == http.StatusUnauthorized:
		return "", sentinelErr(forge.ErrForbidden, "GitHub refused the token")
	case resp.StatusCode == http.StatusTooManyRequests:
		return "", p.c.rateLimited("push", resp)
	case resp.StatusCode == http.StatusForbidden:
		var msg struct {
			Message string `json:"message"`
		}
		// COST-3: the headers decide whatever the body says.
		if resp.Header.Get("Retry-After") != "" || strings.TrimSpace(resp.Header.Get("X-Ratelimit-Remaining")) == "0" {
			return "", p.c.rateLimited("push", resp)
		}
		if json.Unmarshal(data, &msg) == nil && strings.Contains(strings.ToLower(msg.Message), "rate limit") {
			return "", p.c.rateLimited("push", resp)
		}
		return "", sentinelErr(forge.ErrForbidden, "GitHub answered 403")
	case resp.StatusCode != http.StatusOK:
		return "", unresolved(newSHA, "http status "+strconv.Itoa(resp.StatusCode))
	case rerr != nil:
		// Never ErrTooLarge: the mutation may have been applied before the answer failed.
		return "", unresolved(newSHA, "the answer could not be read")
	case len(data) > maxMutationAnswer:
		return "", unresolved(newSHA, "oversized answer")
	}
	var ans updateRefsAnswer
	if err := json.Unmarshal(data, &ans); err != nil {
		return "", unresolved(newSHA, "malformed answer")
	}
	raw := bytes.TrimSpace(ans.Data.UpdateRefs)
	hasResult := len(raw) != 0 && string(raw) != jsonNull
	if len(ans.Errors) == 0 {
		if !hasResult {
			return "", unresolved(newSHA, "no result and no error")
		}
		var res map[string]json.RawMessage
		if json.Unmarshal(raw, &res) != nil || !hasKey(res, "clientMutationId") {
			return "", unresolved(newSHA, "malformed result")
		}
		return newSHA, nil
	}
	if hasResult {
		return "", unresolved(newSHA, "result and error")
	}
	for _, e := range ans.Errors {
		if e.Type == gqlRateLimited {
			return "", p.c.rateLimited("push", resp)
		}
	}
	typ := ans.Errors[0].Type
	for _, e := range ans.Errors {
		if !rootPath(e.Path) || e.Type != typ || (typ != gqlForbidden && typ != gqlUnprocessable) {
			return "", unresolved(newSHA, "graphql error "+gqlTypeLabel(typ)+" at "+pathLabel(e.Path))
		}
	}
	if typ == gqlForbidden {
		return "", sentinelErr(forge.ErrForbidden, "GitHub refused the ref update")
	}
	// UNPROCESSABLE: the compare-and-swap failed or a rule refused it. Only a read of the ref tells which, and it
	// outlives the caller's context.
	rctx, cancel := context.WithTimeout(context.WithoutCancel(ctx), refReadTimeout)
	defer cancel()
	sha, exists, rderr := p.readRef(rctx)
	if rderr == nil && ((exists && sha == before) || (!exists && allZero(before))) {
		return "", sentinelErr(forge.ErrForbidden, "a protection or ruleset refused the ref update")
	}
	return "", sentinelErr(forge.ErrConflict, "the ref moved: the compare-and-swap lost")
}
