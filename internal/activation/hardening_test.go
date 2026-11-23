// Copyright 2026 The Lightsout Authors
// SPDX-License-Identifier: Apache-2.0

package activation_test

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io/fs"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/elliott-davis/lightsout/internal/activation"
	"github.com/elliott-davis/lightsout/internal/forge"
	"github.com/elliott-davis/lightsout/internal/forge/fake"
	"github.com/elliott-davis/lightsout/internal/forge/gittree"
	"github.com/elliott-davis/lightsout/internal/loop"
	"github.com/elliott-davis/lightsout/internal/store"
)

// spyForge counts every call the activator makes and can fail or rewrite reads, as a misbehaving forge or a hostile
// repository would.
type spyForge struct {
	*fake.Forge

	mu    sync.Mutex
	calls int
	trees map[string]int // repo@sha
	files map[string]int // forge.ReadFile calls, repo@sha:path (the activator must make none)
	// treeFiles counts file reads inside returned trees, repo@sha:path.
	treeFiles map[string]int

	treeErr    func(sha string) error
	fileErr    func(sha, path string) error
	compareErr func() error
	commitsErr func() error
	comment    func(forge.Comment) forge.Comment
}

func (s *spyForge) count() int {
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.calls
}

func (s *spyForge) reset() {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.calls, s.trees, s.files, s.treeFiles = 0, map[string]int{}, map[string]int{}, map[string]int{}
}

func (s *spyForge) hit() {
	s.mu.Lock()
	s.calls++
	s.mu.Unlock()
}

func (s *spyForge) GetPullRequest(ctx context.Context, repo forge.RepoID, n int) (forge.PullRequest, error) {
	s.hit()
	return s.Forge.GetPullRequest(ctx, repo, n)
}

func (s *spyForge) GetIssue(ctx context.Context, repo forge.RepoID, n int) (forge.Issue, error) {
	s.hit()
	return s.Forge.GetIssue(ctx, repo, n)
}

func (s *spyForge) GetComment(ctx context.Context, repo forge.RepoID, id string) (forge.Comment, error) {
	s.hit()
	c, err := s.Forge.GetComment(ctx, repo, id)
	if err == nil && s.comment != nil {
		c = s.comment(c)
	}
	return c, err
}

func (s *spyForge) ResolveRef(ctx context.Context, repo forge.RepoID, ref string) (string, error) {
	s.hit()
	return s.Forge.ResolveRef(ctx, repo, ref)
}

func (s *spyForge) Tree(ctx context.Context, repo forge.RepoID, sha string) (fs.FS, error) {
	s.hit()
	s.mu.Lock()
	s.trees[string(repo)+"@"+sha]++
	s.mu.Unlock()
	if s.treeErr != nil {
		if err := s.treeErr(sha); err != nil {
			return nil, err
		}
	}
	t, err := s.Forge.Tree(ctx, repo, sha)
	if err != nil {
		return nil, err
	}
	return &faultTree{FS: t, spy: s, sha: sha, repo: repo}, nil
}

// faultTree is a tree whose file reads are counted and can fail through spy.fileErr, as a read through the real
// adapter's tree would. Every other method is the underlying tree's.
type faultTree struct {
	fs.FS

	spy  *spyForge
	sha  string
	repo forge.RepoID
}

func (t *faultTree) fault(name string) error {
	if t.spy.fileErr == nil {
		return nil
	}
	return t.spy.fileErr(t.sha, name)
}

func (t *faultTree) Open(name string) (fs.File, error) {
	if err := t.fault(name); err != nil {
		return nil, &fs.PathError{Op: "open", Path: name, Err: err}
	}
	return t.FS.Open(name)
}

func (t *faultTree) ReadFile(name string) ([]byte, error) {
	t.spy.mu.Lock()
	t.spy.treeFiles[string(t.repo)+"@"+t.sha+":"+name]++
	t.spy.mu.Unlock()
	if err := t.fault(name); err != nil {
		return nil, &fs.PathError{Op: "read", Path: name, Err: err}
	}
	return fs.ReadFile(t.FS, name)
}

func (t *faultTree) Stat(name string) (fs.FileInfo, error) {
	if err := t.fault(name); err != nil {
		return nil, &fs.PathError{Op: "stat", Path: name, Err: err}
	}
	return fs.Stat(t.FS, name)
}

func (t *faultTree) Lstat(name string) (fs.FileInfo, error) {
	if err := t.fault(name); err != nil {
		return nil, &fs.PathError{Op: "lstat", Path: name, Err: err}
	}
	return fs.Lstat(t.FS, name)
}

func (t *faultTree) ReadLink(name string) (string, error) { return fs.ReadLink(t.FS, name) }

func (s *spyForge) ReadFile(ctx context.Context, repo forge.RepoID, sha, path string) ([]byte, error) {
	s.hit()
	s.mu.Lock()
	s.files[string(repo)+"@"+sha+":"+path]++
	s.mu.Unlock()
	if s.fileErr != nil {
		if err := s.fileErr(sha, path); err != nil {
			return nil, err
		}
	}
	return s.Forge.ReadFile(ctx, repo, sha, path)
}

func (s *spyForge) Compare(ctx context.Context, repo forge.RepoID, base, head string) ([]forge.ChangedFile, error) {
	s.hit()
	if s.compareErr != nil {
		if err := s.compareErr(); err != nil {
			return nil, err
		}
	}
	return s.Forge.Compare(ctx, repo, base, head)
}

func (s *spyForge) Commits(ctx context.Context, repo forge.RepoID, base, head string) ([]forge.Commit, error) {
	s.hit()
	if s.commitsErr != nil {
		if err := s.commitsErr(); err != nil {
			return nil, err
		}
	}
	return s.Forge.Commits(ctx, repo, base, head)
}

// newSpyRig is a rig whose activator reads through a spyForge.
func newSpyRig(t *testing.T, mk storeMaker, mod ...func(*rigOpts)) (*rig, *spyForge) {
	t.Helper()
	spy := &spyForge{trees: map[string]int{}, files: map[string]int{}, treeFiles: map[string]int{}}
	mod = append(mod, func(o *rigOpts) {
		o.wrap = func(f *fake.Forge) activation.Forge { spy.Forge = f; return spy }
	})
	return newRig(t, mk, mod...), spy
}

// requireRefusedAndAudited runs a command through the router and requires a refusal with exactly one new denial.
func (r *rig) requireRefusedAndAudited(pr int, author forge.Actor, body string) {
	r.t.Helper()
	before := len(r.denialReasons())
	code, err := r.say(pr, author, body)
	if code != "" || !errors.Is(err, loop.ErrRefused) {
		r.t.Fatalf("say = (%q, %v), want a refusal", code, err)
	}
	if got := len(r.denialReasons()) - before; got != 1 {
		r.t.Fatalf("denial records = %d, want exactly 1", got)
	}
}

func (r *rig) setHead(pr int, tree map[string]string) string {
	r.t.Helper()
	sha := r.commit(r.mainSHA(), tree)
	if err := r.fg.SetPullRequestHead(r.t.Context(), r.repo, pr, sha); err != nil {
		r.t.Fatal(err)
	}
	return sha
}

const anyRevision = "0123456789abcdef0123456789abcdef0123456789abcdef0123456789abcdef"

// A forge failure that no retry can clear (an oversized or malformed tree, a symlink) blocks the plan, so the
// command is refused through one audited denial on the first attempt instead of failing and being retried
// unanswered and unaudited. An incomplete answer or a rate limit stays retryable. SEC-10, NFR-5.
func TestIntake_PermanentForgeFailureIsRefusedAndAudited_SEC10(t *testing.T) {
	t.Parallel()
	forEachStore(t, func(t *testing.T, mk storeMaker) {
		t.Helper()
		permanent := map[string]error{
			"oversized blob":  fmt.Errorf("github: build tree: gittree: \"oracle/big.bin\" has 10485761 bytes: %w", forge.ErrTooLarge),
			"invalid entry":   fmt.Errorf("%w: \"x\": bad mode", gittree.ErrInvalidEntry),
			"symlink":         fmt.Errorf("open: %w", forge.ErrSymlink),
			"unsupported":     fmt.Errorf("gitlink: %w", forge.ErrUnsupported),
			"invalid request": fmt.Errorf("compare: %w", forge.ErrInvalid),
		}
		for name, ferr := range permanent {
			t.Run(name, func(t *testing.T) {
				r, spy := newSpyRig(t, mk)
				pr, head := r.pr(r.dave, r.edit(map[string]*string{"oracle/big.bin": s("x")}))
				spy.treeErr = func(sha string) error {
					if sha == head {
						return ferr
					}
					return nil
				}
				if _, err := r.act.Prepare(t.Context(), r.repo, pr); blockedReason(err) != activation.ReasonInvalidContracts {
					t.Fatalf("Prepare = %v, want invalid-contracts", err)
				}
				r.requireRefusedAndAudited(pr, r.dave, command(anyRevision))
				if _, ok := r.changeRow(pr); ok {
					t.Error("a refused command left a change row")
				}
			})
		}
	})
}

// An incomplete answer or a rate limit is not a policy outcome: the command fails plainly, with no denial, and a
// retry may clear it. SEC-10, NFR-5.
func TestIntake_RetryableForgeFailureStaysRetryable_SEC10(t *testing.T) {
	t.Parallel()
	forEachStore(t, func(t *testing.T, mk storeMaker) {
		t.Helper()
		retryable := map[string]error{
			"incomplete":   fmt.Errorf("tree: %w", forge.ErrIncomplete),
			"rate limited": &forge.RateLimitError{RetryAfter: time.Second},
		}
		for name, ferr := range retryable {
			t.Run(name, func(t *testing.T) {
				r, spy := newSpyRig(t, mk)
				pr, head := r.pr(r.dave, r.edit(map[string]*string{"oracle/big.bin": s("x")}))
				spy.treeErr = func(sha string) error {
					if sha == head {
						return ferr
					}
					return nil
				}
				before := len(r.denialReasons())
				_, err := r.say(pr, r.dave, command(anyRevision))
				if err == nil || errors.Is(err, loop.ErrRefused) || blockedReason(err) != "" || !errors.Is(err, ferr) {
					t.Fatalf("say = %v, want a plain retryable error wrapping %v", err, ferr)
				}
				if got := len(r.denialReasons()) - before; got != 0 {
					t.Errorf("denial records = %d, want none for a retry", got)
				}
			})
		}
	})
}

// Every read of Prepare and Observe that can hit a permanent forge failure maps it to a reason of its own, chosen by
// the caller: the trusted tree, the comparison, the case manifest and the CODEOWNERS digest of the landed commit.
// SEC-10, CON-2.
func TestPrepareObserve_PermanentForgeFailureBlocksWithTheCallersReason_SEC10(t *testing.T) {
	t.Parallel()
	forEachScenario(t,
		scenario{"trusted tree", func(t *testing.T, mk storeMaker) {
			t.Helper()
			r, spy := newSpyRig(t, mk)
			m := r.bootstrap()
			pr, _ := r.pr(r.carol, r.edit(map[string]*string{"svc-a/.factory.yaml": lint()}))
			spy.treeErr = func(sha string) error {
				if sha == m.MergedCommit {
					return forge.ErrTooLarge
				}
				return nil
			}
			if _, err := r.act.Prepare(t.Context(), r.repo, pr); blockedReason(err) != activation.ReasonTrustedInvalid {
				t.Fatalf("Prepare = %v, want trusted-invalid", err)
			}
		}},
		scenario{"comparison", func(t *testing.T, mk storeMaker) {
			t.Helper()
			r, spy := newSpyRig(t, mk)
			pr, _ := r.pr(r.dave, r.edit(map[string]*string{"oracle/x": s("x")}))
			spy.compareErr = func() error { return fmt.Errorf("compare: %w", forge.ErrTooLarge) }
			if _, err := r.act.Prepare(t.Context(), r.repo, pr); blockedReason(err) != activation.ReasonTreeUnreadable {
				t.Fatalf("Prepare = %v, want tree-unreadable", err)
			}
		}},
		scenario{"case manifest", func(t *testing.T, mk storeMaker) {
			t.Helper()
			r, spy := newSpyRig(t, mk, func(o *rigOpts) { o.extra = map[string]string{"oracle/cases.yaml": manifestJSON} })
			pr, _ := r.pr(r.onboarder, r.edit(map[string]*string{"svc-a/.factory.yaml": s(contractYAML(oracleGate("oracle/cases.yaml", sum(manifestJSON))))}))
			spy.fileErr = func(_, path string) error {
				if path == "oracle/cases.yaml" {
					return forge.ErrTooLarge
				}
				return nil
			}
			if _, err := r.act.Prepare(t.Context(), r.repo, pr); blockedReason(err) != activation.ReasonInvalidManifest {
				t.Fatalf("Prepare = %v, want invalid-manifest", err)
			}
		}},
		scenario{"landed CODEOWNERS digest", func(t *testing.T, mk storeMaker) {
			t.Helper()
			r, spy := newSpyRig(t, mk)
			tree := r.edit(map[string]*string{".factory.yaml": s(contractYAML(""))})
			pr, head := r.pr(r.onboarder, tree)
			r.approveArea(pr, r.carol, ".factory.yaml")
			if err := r.approve(pr, head); err != nil {
				t.Fatal(err)
			}
			m := r.merge(pr, head, tree)
			// CODEOWNERS loads first (the load reads it once); the digest read that follows is the one that fails.
			loads := 0
			spy.fileErr = func(sha, path string) error {
				if sha == m.MergedCommit && path == "CODEOWNERS" {
					loads++
					if loads > 2 {
						return forge.ErrSymlink
					}
				}
				return nil
			}
			// Not the default-branch reason: the file is the landed commit's, not the default branch's.
			if err := r.observe(m); blockedReason(err) != activation.ReasonLandedMismatch {
				t.Fatalf("Observe = %v, want landed-mismatch", err)
			}
			if _, ok := r.repoRow(); ok {
				t.Error("a failed observation activated a policy")
			}
		}},
	)
}

// An approved proposal is in the merge queue. A later comment must not erase its approval while the pull request
// head is still the approved one, even when the plan has moved (a commit landing on the default branch changes the
// plan at generation 0): the command is refused with one audited denial, and the approved head still activates when
// it merges. A head that moved away from the intent starts over. SEC-10, CON-2.
func TestIntake_ApprovedProposalIsNotReset_SEC10(t *testing.T) {
	t.Parallel()
	forEachScenario(t,
		scenario{"the plan moves, the head does not", func(t *testing.T, mk storeMaker) {
			t.Helper()
			r := newRig(t, mk)
			tree := r.edit(map[string]*string{".factory.yaml": s(contractYAML(""))})
			pr, head := r.pr(r.onboarder, tree)
			r.approveArea(pr, r.carol, ".factory.yaml")
			if err := r.approve(pr, head); err != nil {
				t.Fatalf("approve: %v", err)
			}
			approved, _ := r.changeRow(pr)

			r.main["README.md"] = "hello again\n"
			r.setMain(r.commit(r.mainSHA(), r.main))
			rev := areaOf(t, r.prepare(pr), ".factory.yaml").Revision
			r.requireRefusedAndAudited(pr, r.carol, command(rev))

			row, _ := r.changeRow(pr)
			if row.CurrentRevision != approved.CurrentRevision || row.ApprovedRevision != approved.ApprovedRevision || string(row.Payload) != string(approved.Payload) {
				t.Errorf("the approved row changed: %s", row.Payload)
			}
			merged := clone(tree)
			merged["README.md"] = "hello again\n"
			if err := r.observe(r.merge(pr, head, merged)); err != nil {
				t.Fatalf("Observe of the approved head: %v", err)
			}
			if _, active := r.repoRow(); !active {
				t.Error("the approved head merged and nothing activated")
			}
		}},
		scenario{"the same plan", func(t *testing.T, mk storeMaker) {
			t.Helper()
			r := newRig(t, mk)
			pr, head := r.pr(r.onboarder, r.edit(map[string]*string{".factory.yaml": s(contractYAML(""))}))
			r.approveArea(pr, r.carol, ".factory.yaml")
			if err := r.approve(pr, head); err != nil {
				t.Fatalf("approve: %v", err)
			}
			rev := areaOf(t, r.prepare(pr), ".factory.yaml").Revision
			r.requireRefusedAndAudited(pr, r.carol, command(rev))
		}},
		scenario{"the head moved away from the intent", func(t *testing.T, mk storeMaker) {
			t.Helper()
			r := newRig(t, mk)
			pr, head := r.pr(r.onboarder, r.edit(map[string]*string{".factory.yaml": s(contractYAML(""))}))
			r.approveArea(pr, r.carol, ".factory.yaml")
			if err := r.approve(pr, head); err != nil {
				t.Fatalf("approve: %v", err)
			}
			moved := r.setHead(pr, r.edit(map[string]*string{".factory.yaml": s(contractYAML(withGates(verifyGate("lint", false))))}))
			r.approveArea(pr, r.carol, ".factory.yaml")
			row, _ := r.changeRow(pr)
			cp := decode[changePayload](t, row)
			if cp.State != "collecting" || cp.MergeIntent != nil || row.ApprovedRevision != "" || len(cp.Pending) != 1 {
				t.Errorf("after the head moved to %s the row is %s, approved %q, intent %v, pending %d",
					moved, cp.State, row.ApprovedRevision, cp.MergeIntent, len(cp.Pending))
			}
		}},
	)
}

// A command from a principal that cannot be an approver (a bot, an app, someone without write access) is refused
// with one audited denial before the factory reads anything about the proposal. SEC-10, SEC-1.
func TestIntake_NonApproverCostsNoForgeWork_SEC10(t *testing.T) {
	t.Parallel()
	forEachStore(t, func(t *testing.T, mk storeMaker) {
		t.Helper()
		r, spy := newSpyRig(t, mk)
		r.bootstrap()
		pr, _ := r.pr(r.carol, r.edit(map[string]*string{"svc-a/.factory.yaml": lint()}))
		rev := areaOf(t, r.prepare(pr), "svc-a/.factory.yaml").Revision
		stranger, err := r.fg.AddActor(t.Context(), "stranger", forge.ActorUser) // no repository permission
		if err != nil {
			t.Fatal(err)
		}
		reader, err := r.fg.AddActor(t.Context(), "reader", forge.ActorUser)
		if err != nil {
			t.Fatal(err)
		}
		if err = r.fg.SetRepoPermission(t.Context(), r.repo, reader.ID, forge.PermRead); err != nil {
			t.Fatal(err)
		}
		for _, who := range []forge.Actor{stranger, reader, r.bot} {
			t.Run(who.Login, func(t *testing.T) {
				spy.reset()
				r.requireRefusedAndAudited(pr, who, command(rev))
				if n := spy.count(); n != 0 {
					t.Errorf("%d forge calls before the command was refused, want 0", n)
				}
				if _, ok := r.changeRow(pr); ok {
					t.Error("a refused command left a change row")
				}
			})
		}
		// The owner still goes through.
		r.approveArea(pr, r.alice, "svc-a/.factory.yaml")
	})
}

// A call reads each tree and each file at most once, however many steps need it. SEC-10, NFR-5.
func TestPrepareApproveObserve_ReadEachTreeAndFileOnce_SEC10(t *testing.T) {
	t.Parallel()
	forEachStore(t, func(t *testing.T, mk storeMaker) {
		t.Helper()
		r, spy := newSpyRig(t, mk)
		assertOnce := func(what string) {
			t.Helper()
			spy.mu.Lock()
			defer spy.mu.Unlock()
			if len(spy.trees) == 0 {
				t.Errorf("%s: no tree was read, the test measures nothing", what)
			}
			for k, n := range spy.trees {
				if n > 1 {
					t.Errorf("%s: tree %s read %d times", what, k, n)
				}
			}
			if len(spy.files) != 0 {
				t.Errorf("%s: the forge's own ReadFile was called: %v", what, spy.files)
			}
		}
		tree := r.edit(map[string]*string{
			".factory.yaml":       s(contractYAML(withGates(verifyGate("build", true)))),
			"svc-a/.factory.yaml": s(contractYAML("")),
			"svc-b/.factory.yaml": s(contractYAML("")),
		})
		pr, head := r.pr(r.onboarder, tree)
		spy.reset()
		r.prepare(pr)
		assertOnce("Prepare at generation 0")
		r.approveArea(pr, r.carol, ".factory.yaml")
		r.approveArea(pr, r.alice, "svc-a/.factory.yaml")
		r.approveArea(pr, r.bob, "svc-b/.factory.yaml")
		spy.reset()
		if err := r.approve(pr, head); err != nil {
			t.Fatal(err)
		}
		assertOnce("Approve")
		m := r.merge(pr, head, tree)
		spy.reset()
		if err := r.observe(m); err != nil {
			t.Fatal(err)
		}
		assertOnce("Observe")
	})
}

// A proposal branched before the last activation does not contain the active revision: it is blocked, even when its
// own delta looks clean. CON-6, CON-2.
func TestPrepare_ProposalBranchedBeforeTheLastActivationIsBlocked_CON6(t *testing.T) {
	t.Parallel()
	forEachStore(t, func(t *testing.T, mk storeMaker) {
		t.Helper()
		r := newRig(t, mk)
		r.bootstrap()
		// Both branch from the generation 1 commit. The first activates, which moves the active revision.
		stale, _ := r.pr(r.carol, r.edit(map[string]*string{"oracle/other.txt": s("2\n")}))
		first := r.edit(map[string]*string{"oracle/data.txt": s("1\n")})
		pr1, head1 := r.pr(r.carol, first)
		if _, err := r.act.Prepare(t.Context(), r.repo, stale); err != nil {
			t.Fatalf("Prepare of the second proposal before the activation: %v", err)
		}
		r.approveArea(pr1, r.carol, "oracle/data.txt")
		if err := r.approve(pr1, head1); err != nil {
			t.Fatal(err)
		}
		if err := r.observe(r.merge(pr1, head1, first)); err != nil {
			t.Fatalf("Observe: %v", err)
		}
		if _, err := r.act.Prepare(t.Context(), r.repo, stale); blockedReason(err) != activation.ReasonBehindActivePolicy {
			t.Fatalf("Prepare = %v, want behind-active-policy", err)
		}
		r.requireRefusedAndAudited(stale, r.carol, command(anyRevision))
	})
}

// The CODEOWNERS digest the repo row records is checked against the file at the active revision, path and raw bytes.
// CON-2.
func TestPrepare_TamperedActiveCodeownersDigestIsTrustedInvalid_CON2(t *testing.T) {
	t.Parallel()
	forEachScenario(t,
		scenario{"wrong digest", func(t *testing.T, mk storeMaker) {
			t.Helper()
			tamperCodeowners(t, mk, func(co map[string]any) any { co["sha256"] = strings.Repeat("0", 64); return co })
		}},
		scenario{"other path", func(t *testing.T, mk storeMaker) {
			t.Helper()
			tamperCodeowners(t, mk, func(co map[string]any) any { co["path"] = "docs/CODEOWNERS"; return co })
		}},
		scenario{"recorded as absent", func(t *testing.T, mk storeMaker) {
			t.Helper()
			tamperCodeowners(t, mk, func(map[string]any) any { return nil })
		}},
	)
}

func tamperCodeowners(t *testing.T, mk storeMaker, edit func(map[string]any) any) {
	t.Helper()
	r := newRig(t, mk)
	r.bootstrap()
	pr, _ := r.pr(r.carol, r.edit(map[string]*string{"svc-a/.factory.yaml": lint()}))
	row, _ := r.repoRow()
	var payload map[string]any
	if err := json.Unmarshal(row.Payload, &payload); err != nil {
		t.Fatal(err)
	}
	co, ok := payload["codeowners"].(map[string]any)
	if !ok {
		t.Fatalf("the active state records no CODEOWNERS: %s", row.Payload)
	}
	if v := edit(co); v == nil {
		delete(payload, "codeowners")
	} else {
		payload["codeowners"] = v
	}
	raw, err := json.Marshal(payload)
	if err != nil {
		t.Fatal(err)
	}
	row.Payload = raw
	if err = r.st.Tx(t.Context(), func(ctx context.Context, tx store.Txn) error {
		_, perr := tx.Put(ctx, row, row.Version, row.CurrentRevision)
		return perr
	}); err != nil {
		t.Fatal(err)
	}
	if _, err = r.act.Prepare(t.Context(), r.repo, pr); blockedReason(err) != activation.ReasonTrustedInvalid {
		t.Fatalf("Prepare = %v, want trusted-invalid", err)
	}
}

// A case manifest whose boundaries are not the observables the contract declares, or whose matrix is over the limit,
// is invalid at activation, before CI. PIP-13, CON-2.
func TestPrepare_OracleManifestShape_CON2(t *testing.T) {
	t.Parallel()
	forEachStore(t, func(t *testing.T, mk storeMaker) {
		t.Helper()
		var big strings.Builder
		big.WriteString(`{"schema":"lightsout.oracle-cases/v1","cases":[`)
		for i := range 65 {
			if i > 0 {
				big.WriteString(",")
			}
			fmt.Fprintf(&big, `{"id":"c%d","fixture":"sha256:%s"}`, i, strings.Repeat("a", 64))
		}
		big.WriteString(`],"boundaries":[`)
		for i := range 64 {
			if i > 0 {
				big.WriteString(",")
			}
			fmt.Fprintf(&big, `{"name":"b%d","observable":"writes"}`, i)
		}
		big.WriteString(`],"covers":["**"]}`)
		mismatch := strings.Replace(manifestJSON, `"observable":"writes"`, `"observable":"responses"`, 1)
		for name, manifest := range map[string]string{
			"boundary set differs from the declared observables": mismatch,
			"more observations than the matrix limit":            big.String(),
		} {
			t.Run(name, func(t *testing.T) {
				r := newRig(t, mk, func(o *rigOpts) { o.extra = map[string]string{"oracle/cases.yaml": manifest} })
				pr, _ := r.pr(r.onboarder, r.edit(map[string]*string{"svc-a/.factory.yaml": s(contractYAML(oracleGate("oracle/cases.yaml", sum(manifest))))}))
				if _, err := r.act.Prepare(t.Context(), r.repo, pr); blockedReason(err) != activation.ReasonInvalidManifest {
					t.Fatalf("Prepare = %v, want invalid-manifest", err)
				}
			})
		}
	})
}

// A symlink where a contract or the successor CODEOWNERS should be is a policy outcome: the plan is blocked and the
// command refused and audited, never retried. CON-2, SEC-10.
func TestPrepare_SymlinksBlockAndAreAudited_CON2(t *testing.T) {
	t.Parallel()
	forEachScenario(t,
		scenario{"symlinked contract file", func(t *testing.T, mk storeMaker) {
			t.Helper()
			r := newRig(t, mk)
			pr := r.prWithSymlink(r.dave, r.edit(map[string]*string{".factory.yaml": s(contractYAML(""))}), "svc-a/.factory.yaml", ".factory.yaml")
			if _, err := r.act.Prepare(t.Context(), r.repo, pr); blockedReason(err) != activation.ReasonInvalidContracts {
				t.Fatalf("Prepare = %v, want invalid-contracts", err)
			}
			r.requireRefusedAndAudited(pr, r.dave, command(anyRevision))
		}},
		scenario{"symlinked successor CODEOWNERS", func(t *testing.T, mk storeMaker) {
			t.Helper()
			r := newRig(t, mk)
			r.bootstrap()
			pr := r.prWithSymlink(r.carol, r.edit(nil), ".github/CODEOWNERS", "../CODEOWNERS")
			if _, err := r.act.Prepare(t.Context(), r.repo, pr); blockedReason(err) != activation.ReasonCodeownersInvalid {
				t.Fatalf("Prepare = %v, want codeowners-invalid", err)
			}
			r.requireRefusedAndAudited(pr, r.carol, command(anyRevision))
		}},
	)
}

// prWithSymlink is r.pr with one more entry in the head tree: a symlink.
func (r *rig) prWithSymlink(author forge.Actor, tree map[string]string, path, target string) int {
	r.t.Helper()
	ctx := r.t.Context()
	r.branch++
	ref := fmt.Sprintf("refs/heads/link%d", r.branch)
	es := append(entries(tree), gittree.Entry{Path: path, Mode: gittree.ModeSymlink, Data: []byte(target)})
	sha, err := r.fg.CommitTree(ctx, r.repo, []string{r.mainSHA()}, "link", es)
	if err != nil {
		r.t.Fatal(err)
	}
	if err = r.fg.SetRef(ctx, r.repo, ref, sha); err != nil {
		r.t.Fatal(err)
	}
	pull, err := r.fg.AddPullRequest(ctx, r.repo, author, r.repo, ref, "main")
	if err != nil {
		r.t.Fatal(err)
	}
	return pull.Number
}

// A pending comment that the forge now reports under another repository, another pull request or another ID does
// not count: Approve finds the area incomplete. SEC-10.
func TestApprove_PendingCommentFromAnotherPlaceDoesNotCount_SEC10(t *testing.T) {
	t.Parallel()
	forEachStore(t, func(t *testing.T, mk storeMaker) {
		t.Helper()
		moves := map[string]func(forge.Comment) forge.Comment{
			"other pull request": func(c forge.Comment) forge.Comment { c.Issue += 100; return c },
			"other repository":   func(c forge.Comment) forge.Comment { c.Repo += "-other"; return c },
			"other ID":           func(c forge.Comment) forge.Comment { c.ID += "9"; return c },
		}
		for name, move := range moves {
			t.Run(name, func(t *testing.T) {
				r, spy := newSpyRig(t, mk)
				pr, head := r.pr(r.onboarder, r.edit(map[string]*string{".factory.yaml": s(contractYAML(""))}))
				r.approveArea(pr, r.carol, ".factory.yaml")
				if err := r.approve(pr, head); err != nil {
					// Control: without the move the same pending comment approves.
					t.Fatalf("control approve: %v", err)
				}
				// A fresh proposal for the move: a second pull request with the same single area.
				pr2, head2 := r.pr(r.onboarder, r.edit(map[string]*string{".factory.yaml": s(contractYAML(withGates(verifyGate("lint", false))))}))
				r.approveArea(pr2, r.carol, ".factory.yaml")
				spy.comment = move
				if err := r.approve(pr2, head2); blockedReason(err) != activation.ReasonIncompleteApprovals {
					t.Fatalf("Approve = %v, want incomplete-approvals", err)
				}
			})
		}
	})
}

// Contracts that pin the same case manifest read it once. SEC-10, NFR-5.
func TestPrepare_SharedManifestIsReadOnce_SEC10(t *testing.T) {
	t.Parallel()
	forEachStore(t, func(t *testing.T, mk storeMaker) {
		t.Helper()
		r, spy := newSpyRig(t, mk, func(o *rigOpts) { o.extra = map[string]string{"oracle/cases.yaml": manifestJSON} })
		yaml := s(contractYAML(oracleGate("oracle/cases.yaml", sum(manifestJSON))))
		pr, head := r.pr(r.onboarder, r.edit(map[string]*string{"svc-a/.factory.yaml": yaml, "svc-b/.factory.yaml": yaml}))
		spy.reset()
		r.prepare(pr)
		spy.mu.Lock()
		defer spy.mu.Unlock()
		key := string(r.repo) + "@" + head + ":oracle/cases.yaml"
		if n := spy.treeFiles[key]; n != 1 {
			t.Errorf("the shared manifest was read %d times, want 1 (reads: %v)", n, spy.treeFiles)
		}
	})
}
