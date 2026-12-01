// Copyright 2026 The Lightsout Authors
// SPDX-License-Identifier: Apache-2.0

package shape

import (
	"context"
	"errors"
	"fmt"
	"io/fs"
	"strings"
	"testing"

	"github.com/elliott-davis/lightsout/internal/contract"
	"github.com/elliott-davis/lightsout/internal/forge"
)

// wildcardRig is a rig whose install baseline protects patterns with a leading wildcard.
func wildcardRig(t *testing.T, base *tree) *rig {
	t.Helper()
	r := newRig(t, base)
	b := baseline()
	b.Protected = append(b.Protected, "**/Makefile", "**/.claude/**", "**/CLAUDE.md", "**/vendor/**")
	r.retrust(b)
	return r
}

// A symlink or submodule at a path that a wildcard-led protected pattern covers is indirect at either revision: the
// change can edit the protected path through the link's target.
func TestProtectedPath_LinkAtWildcardProtectedPath(t *testing.T) { // CON-6, SEC-1
	t.Parallel()
	tests := []struct {
		name string
		base func(*tree)
		edit func(*tree)
		want string
	}{
		{"makefile_symlink_in_base", func(b *tree) { b.put("docs/notes.md", "n\n"); b.link("Makefile", "docs/notes.md") }, put("docs/notes.md", "evil\n"), "Makefile"},
		{"claude_dir_symlink_in_base", func(b *tree) { b.put("docs/x/skills/y/SKILL.md", "s\n"); b.link(".claude", "docs/x") }, put("docs/x/skills/y/SKILL.md", "evil\n"), ".claude"},
		{"nested_CLAUDE.md", func(b *tree) { b.put("docs/a.md", "a\n"); b.link("sub/CLAUDE.md", "../docs/a.md") }, put("docs/a.md", "evil\n"), "sub/CLAUDE.md"},
		{"vendor_gitlink", func(b *tree) { b.gitlink("vendor") }, put("README.md", "x\n"), "vendor"},
		{"folded_case", func(b *tree) { b.put("docs/notes.md", "n\n"); b.link("MAKEFILE", "docs/notes.md") }, put("docs/notes.md", "evil\n"), "MAKEFILE"},
		{"workflows_control", func(b *tree) { b.put("ci/wf/ci.yml", "on: push\n"); b.link(".github/workflows", "../ci/wf") }, put("ci/wf/ci.yml", "evil\n"), ".github/workflows"},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			t.Parallel()
			base := newTree(baseFiles())
			tt.base(base)
			r := wildcardRig(t, base)
			d := r.eval(r.edit(tt.edit))
			res := d.want(t, GateProtectedPath, Blocked, ReasonProtectedIndirect)
			if !contains(res.Paths, tt.want) {
				t.Errorf("paths = %q, want %q among them", res.Paths, tt.want)
			}
			if d.Disposition != Blocked {
				t.Errorf("decision = %s", d.Disposition)
			}
		})
	}
	t.Run("unrelated_symlink_passes", func(t *testing.T) {
		t.Parallel()
		base := newTree(baseFiles())
		base.link("notes/link", "../README.md")
		base.link("sub", "svc/a")
		r := wildcardRig(t, base)
		r.eval(r.edit(put("README.md", "x\n"))).want(t, GateProtectedPath, Pass, ReasonNone)
	})
	t.Run("a link added by the candidate", func(t *testing.T) {
		t.Parallel()
		r := wildcardRig(t, newTree(baseFiles()))
		res := r.eval(r.edit(link("Makefile", "README.md"))).want(t, GateProtectedPath, Blocked, ReasonProtectedPath)
		if !contains(res.Paths, "Makefile") {
			t.Errorf("paths = %q, want Makefile among them", res.Paths)
		}
	})
}

func TestProtectedPath_LinksTooComplexBlocks(t *testing.T) { // CON-6
	t.Parallel()
	r := standard(t)
	s := r.snap(r.edit(put("README.md", "x\n")))
	s.linksTooComplex = true
	Evaluate(s, nil).want(t, GateProtectedPath, Blocked, ReasonTooComplex)
}

// noLinksForge hands out trees that can report symlinks but cannot list them.
type noLinksForge struct{ Forge }

func (f noLinksForge) Tree(ctx context.Context, repo forge.RepoID, sha string) (fs.FS, error) {
	t, err := f.Forge.Tree(ctx, repo, sha)
	if err != nil {
		return nil, err
	}
	return noLinksFS{t}, nil
}

type noLinksFS struct{ fs.FS }

func (f noLinksFS) Lstat(name string) (fs.FileInfo, error) { return fs.Lstat(f.FS, name) }
func (f noLinksFS) ReadLink(name string) (string, error)   { return fs.ReadLink(f.FS, name) }

func TestCollect_TreeWithoutLinksIsUnsupported(t *testing.T) { // CON-6
	t.Parallel()
	r := standard(t)
	in := r.change(r.edit(put("README.md", "x\n")))
	_, err := Collect(t.Context(), noLinksForge{r.fg}, in, r.trusted)
	if !errors.Is(err, forge.ErrUnsupported) {
		t.Fatalf("Collect error = %v, want ErrUnsupported", err)
	}
}

// A gitlink's content is in another repository, so a gitlink that differs between the trees is a protected change
// wherever it sits, with or without wildcard-led patterns.
func TestProtectedPath_ChangedGitlinkBlocks(t *testing.T) { // CON-6, SEC-1
	t.Parallel()
	one, two := strings.Repeat("1", 40), strings.Repeat("2", 40)
	withSub := func(b *tree) { b.gitlinkAt("svc/a/sub", one) }
	tests := []struct {
		name string
		rig  func(*testing.T, *tree) *rig
		base func(*tree)
		edit func(*tree)
		want string
	}{
		{"repointed", wildcardRig, withSub, func(t *tree) { t.gitlinkAt("svc/a/sub", two) }, "svc/a/sub"},
		{"added", wildcardRig, nil, func(t *tree) { t.gitlinkAt("svc/a/newsub", two) }, "svc/a/newsub"},
		{"removed", wildcardRig, withSub, rm("svc/a/sub"), "svc/a/sub"},
		{"replaced_by_dir", wildcardRig, withSub, func(t *tree) { t.rm("svc/a/sub"); t.put("svc/a/sub/x.txt", "x\n") }, "svc/a/sub"},
		{"gitlink_to_symlink", wildcardRig, withSub, func(t *tree) { t.rm("svc/a/sub"); t.link("svc/a/sub", "../../README.md") }, "svc/a/sub"},
		{"gitlink_to_file", wildcardRig, withSub, func(t *tree) { t.rm("svc/a/sub"); t.put("svc/a/sub", "x\n") }, "svc/a/sub"},
		{"file_to_gitlink", wildcardRig, func(t *tree) { t.put("svc/a/sub", "x\n") }, func(t *tree) { t.gitlinkAt("svc/a/sub", one) }, "svc/a/sub"},
		{"symlink_to_gitlink", wildcardRig, func(t *tree) { t.link("svc/a/sub", "../../README.md") }, func(t *tree) { t.gitlinkAt("svc/a/sub", one) }, "svc/a/sub"},
		{"repointed_standard", newRig, withSub, func(t *tree) { t.gitlinkAt("svc/a/sub", two) }, "svc/a/sub"},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			t.Parallel()
			base := newTree(baseFiles())
			if tt.base != nil {
				tt.base(base)
			}
			r := tt.rig(t, base)
			d := r.eval(r.edit(tt.edit))
			res := d.want(t, GateProtectedPath, Blocked, ReasonProtectedPath)
			if !contains(res.Paths, tt.want) {
				t.Errorf("paths = %q, want %q among them", res.Paths, tt.want)
			}
			if d.Disposition != Blocked {
				t.Errorf("decision = %s", d.Disposition)
			}
		})
	}
	t.Run("unchanged_passes", func(t *testing.T) {
		t.Parallel()
		base := newTree(baseFiles())
		withSub(base)
		r := wildcardRig(t, base)
		r.eval(r.edit(put("README.md", "x\n"))).want(t, GateProtectedPath, Pass, ReasonNone)
	})
}

// The candidate's links are probed too: a symlink the candidate adds toward a protected path is found.
func TestProtectedPath_CandidateLinkIsProbed(t *testing.T) { // CON-6, SEC-1
	t.Parallel()
	r := newRig(t, newTree(baseFiles()))
	b := baseline()
	b.Protected = append(b.Protected, "svc/*/.claude/**")
	r.retrust(b)
	d := r.eval(r.edit(link("svc/d", "../ci"), put("ci/.claude/settings.json", "{}\n")))
	res := d.want(t, GateProtectedPath, Blocked, ReasonProtectedIndirect)
	if !contains(res.Paths, "svc/d") {
		t.Errorf("paths = %q, want svc/d among them", res.Paths)
	}
}

// More links than the resolve budget allows fail closed as too complex, with a small changed set.
func TestCollect_LinksOverBudgetIsTooComplex(t *testing.T) { // CON-6, SEC-11
	t.Parallel()
	base := newTree(baseFiles())
	for i := range contract.MaxResolvePaths + 1 {
		base.link(fmt.Sprintf("svc/a/l/%05d", i), "../../../README.md")
	}
	r := wildcardRig(t, base)
	r.eval(r.edit(put("README.md", "x\n"))).want(t, GateProtectedPath, Blocked, ReasonTooComplex)
}

// noGitlinkFS can list its links but cannot report submodule commits.
type noGitlinkFS struct{ t linkedFS }

func (f noGitlinkFS) Open(name string) (fs.File, error)      { return f.t.Open(name) }
func (f noGitlinkFS) Lstat(name string) (fs.FileInfo, error) { return fs.Lstat(f.t, name) }
func (f noGitlinkFS) ReadLink(name string) (string, error)   { return fs.ReadLink(f.t, name) }
func (f noGitlinkFS) Links() []string                        { return f.t.Links() }

type noGitlinkForge struct{ Forge }

func (f noGitlinkForge) Tree(ctx context.Context, repo forge.RepoID, sha string) (fs.FS, error) {
	t, err := f.Forge.Tree(ctx, repo, sha)
	if err != nil {
		return nil, err
	}
	l, ok := t.(linkedFS)
	if !ok {
		return nil, errors.New("test forge tree lacks links")
	}
	return noGitlinkFS{l}, nil
}

func TestCollect_TreeWithoutGitlinkCommitIsUnsupported(t *testing.T) { // CON-6
	t.Parallel()
	r := standard(t)
	in := r.change(r.edit(put("README.md", "x\n")))
	_, err := Collect(t.Context(), noGitlinkForge{r.fg}, in, r.trusted)
	if !errors.Is(err, forge.ErrUnsupported) {
		t.Fatalf("Collect error = %v, want ErrUnsupported", err)
	}
}

// A changed symlink whose target is not plainly in the tree is a protected change: the leading-"**" exemption of
// ProtectedLinks holds only for a target that resolves inside the tree without passing through another link.
func TestProtectedPath_ChangedSymlinkLeavingTreeBlocks(t *testing.T) { // CON-6, SEC-1, SEC-11
	t.Parallel()
	withLib := func(b *tree) { b.gitlinkAt("third_party/lib", strings.Repeat("1", 40)) }
	withDocs := func(b *tree) { b.put("docs/x.md", "x\n") }
	tests := []struct {
		name string
		base func(*tree)
		edit func(*tree)
		want string
	}{
		{"into_gitlink", withLib, link("tools", "third_party/lib"), "tools"},
		{"below_gitlink", withLib, link("svc/a/tools", "../../third_party/lib/sub"), "svc/a/tools"},
		{"above_gitlink", withLib, link("tools", "third_party"), "tools"},
		{"folded", withLib, link("tools", "THIRD_PARTY/lib"), "tools"},
		{"absolute", withLib, link("tools", "/home/runner"), "tools"},
		{"above_root", withLib, link("tools", "../../.."), "tools"},
		{"dotdot_after_link", func(b *tree) { b.link("a/b", "../../outside") }, link("tools", "a/b/../foo"), "tools"},
		{"link_below_target", func(b *tree) { b.put("docs/x.md", "x\n"); b.link("docs/ext", "/home/runner") }, link("tools", "docs"), "tools"},
		{"retargeted", func(b *tree) { withLib(b); b.put("docs/x.md", "x\n"); b.link("tools", "docs") }, link("tools", "third_party/lib"), "tools"},
		{"kind_changed", func(b *tree) { withLib(b); b.put("tools", "x\n") }, func(t *tree) { t.rm("tools"); t.link("tools", "third_party/lib") }, "tools"},
		{"empty", withLib, link("tools", ""), "tools"},
		{"backslash", withLib, link("tools", `docs\..\x`), "tools"},
		{"newline", withLib, link("tools", "docs\nx"), "tools"},
		{"drive_letter", withLib, link("tools", "C:/Users/runner/src"), "tools"},
		{"dotdot_after_segment", withDocs, link("tools", "a/b/../../etc"), "tools"},
		{"dotdot_after_segment_in_tree", withDocs, link("tools", "docs/../README.md"), "tools"},
		{"fold_dotdot_space", withLib, link("tools", ".. "), "tools"},
		{"fold_dotdot_space_dotdot", withLib, link("tools", ".. /.."), "tools"},
		{"fold_dotdot_invisible", withLib, link("tools", "..\u200b/.."), "tools"},
		{"fold_dot_space_into_gitlink", withLib, link("tools", ". /third_party/lib"), "tools"},
		{"fold_dot_space_mid", withLib, link("tools", "third_party/. /lib"), "tools"},
		{"fold_invisible_segment", withLib, link("tools", "\u200b/third_party/lib"), "tools"},
		{"invalid_utf8", withLib, link("tools", "docs/\xff"), "tools"},
		{"oversize_target", withDocs, link("tools", strings.Repeat("a/", 1<<20)), "tools"},
		{"gitlink_folds_with_link", func(b *tree) { b.gitlinkAt("TOOLS", strings.Repeat("1", 40)) }, link("tools", "."), "tools"},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			t.Parallel()
			base := newTree(baseFiles())
			tt.base(base)
			r := wildcardRig(t, base)
			d := r.eval(r.edit(tt.edit))
			res := d.want(t, GateProtectedPath, Blocked, ReasonProtectedPath)
			if !contains(res.Paths, tt.want) {
				t.Errorf("paths = %q, want %q among them", res.Paths, tt.want)
			}
			if d.Disposition != Blocked {
				t.Errorf("decision = %s", d.Disposition)
			}
		})
	}
	passes := []struct {
		name string
		base func(*tree)
		edit func(*tree)
	}{
		{"retarget_to_dot_no_other_links", func(b *tree) { withDocs(b); b.link("tools", "docs") }, link("tools", ".")},
		{"link_replaced_by_dir_link", func(b *tree) { withDocs(b); b.link("a/l", "../docs") }, func(t *tree) { t.rm("a/l"); t.link("a", "docs") }},
		{"added_inside", func(b *tree) { withLib(b) }, link("notes/new", "../README.md")},
		{"added_to_linkless_dir", func(b *tree) { b.put("docs/x.md", "x\n") }, link("tools", "docs")},
		{"unchanged_not_read", func(b *tree) { withLib(b); b.link("tools", "third_party/lib") }, put("README.md", "x\n")},
	}
	for _, tt := range passes {
		t.Run("pass_"+tt.name, func(t *testing.T) {
			t.Parallel()
			base := newTree(baseFiles())
			tt.base(base)
			r := wildcardRig(t, base)
			r.eval(r.edit(tt.edit)).want(t, GateProtectedPath, Pass, ReasonNone)
		})
	}
	t.Run("read_budget_spent_is_too_complex", func(t *testing.T) {
		t.Parallel()
		r := wildcardRig(t, newTree(baseFiles()))
		in := r.change(r.edit(link("notes/a", "../README.md"), link("notes/b", "../README.md")))
		lim := defaultLimits()
		lim.maxReads = 1
		s, err := collect(t.Context(), r.fg, in, r.trusted, lim)
		if err != nil {
			t.Fatal(err)
		}
		Evaluate(s, nil).want(t, GateProtectedPath, Blocked, ReasonTooComplex)
	})
}

// A changed symlink whose own directory is, or folds onto, a link at either revision is a protected change, whatever
// its target: a target of ".", a plain name or a leading ".." run resolves through that link.
func TestProtectedPath_LinkUnderFoldedLinkDirBlocks(t *testing.T) { // CON-6, SEC-1
	t.Parallel()
	gitlinkA := func(b *tree) { b.gitlinkAt("A", strings.Repeat("1", 40)) }
	tests := []struct {
		name string
		base func(*tree)
		edit func(*tree)
		want string
	}{
		{"gitlink_dir_plain_name", gitlinkA, link("a/tools", "x"), "a/tools"},
		{"gitlink_dir_dotdot", gitlinkA, link("a/b/tools", ".."), "a/b/tools"},
		{"symlink_dir_dot", func(b *tree) { b.put("docs/x.md", "x\n"); b.link("A", "docs") }, link("a/tools", "."), "a/tools"},
		// Accepted fail-closed side effect: the new link's directory was a link in the baseline, so it is blocked.
		{"cross_revision_dir_was_link", func(b *tree) { b.put("docs/x.md", "x\n"); b.link("a", "docs") }, func(t *tree) { t.rm("a"); t.link("a/l", "../docs") }, "a/l"},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			t.Parallel()
			base := newTree(baseFiles())
			tt.base(base)
			r := wildcardRig(t, base)
			d := r.eval(r.edit(tt.edit))
			res := d.want(t, GateProtectedPath, Blocked, ReasonProtectedPath)
			if !contains(res.Paths, tt.want) {
				t.Errorf("paths = %q, want %q among them", res.Paths, tt.want)
			}
		})
	}
}

// A link whose path gains a link or gitlink ancestor is no longer a link in the candidate: the probe does not error,
// and the new ancestor is the protected change.
func TestProtectedPath_LinkUnderNewLinkAncestor(t *testing.T) { // CON-6, SEC-1
	t.Parallel()
	base := func(b *tree) { b.put("docs/x.md", "x\n"); b.link("a/l", "../docs") }
	both := func(fs ...func(*tree)) func(*tree) {
		return func(t *tree) {
			for _, f := range fs {
				f(t)
			}
		}
	}
	tests := []struct {
		name string
		edit func(*tree)
		pass bool
	}{
		{"inside_link", both(rm("a/l"), link("a", "docs")), true},
		{"gitlink", both(rm("a/l"), func(t *tree) { t.gitlinkAt("a", strings.Repeat("2", 40)) }), false},
		{"outside_link", both(rm("a/l"), link("a", "/etc")), false},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			t.Parallel()
			b := newTree(baseFiles())
			base(b)
			r := wildcardRig(t, b)
			d := r.eval(r.edit(tt.edit))
			if tt.pass {
				d.want(t, GateProtectedPath, Pass, ReasonNone)
				return
			}
			res := d.want(t, GateProtectedPath, Blocked, ReasonProtectedPath)
			if !contains(res.Paths, "a") {
				t.Errorf("paths = %q, want a among them", res.Paths)
			}
		})
	}
}

func TestTargetEscapes(t *testing.T) { // CON-6, SEC-1
	t.Parallel()
	tests := []struct {
		name   string
		p      string
		target string
		links  []string
		want   bool
	}{
		{"dotdot_after_segment", "tools", "a/b/../x", nil, true},
		{"drive_absolute", "tools/l", "C:/Windows/System32", nil, true},
		{"drive_bare", "tools/l", "C:", nil, true},
		{"drive_relative", "tools/l", "c:x", nil, true},
		{"ntfs_stream", "tools/l", "x:y", nil, true},
		// A colon blocks even in a POSIX-valid name, on purpose: the tree may be checked out on Windows.
		{"posix_colon_name", "tools/l", "a:b/c", nil, true},
		{"leading_dotdot_pops_parents", "svc/a/l", "../../README.md", nil, false},
		{"fold_dot_space_segment", "tools", "third_party/. ", []string{"third_party/lib"}, true},
		{"fold_in_link_dir", "\u200b/l", "README.md", nil, true},
		{"folded_gitlink_shadows_self", "tools", ".", []string{"TOOLS"}, true},
		{"quadratic_target", "tools", strings.Repeat("a/", 2000), nil, false},
		{"link_dir_is_folded_link_dot", "a/l", ".", []string{"A", "a/l"}, true},
		{"link_dir_is_folded_link_segment", "a/l", "x", []string{"A", "a/l"}, true},
		{"dotdot_lands_on_folded_link", "a/b/l", "..", []string{"A", "a/b/l"}, true},
		{"dotdot_lands_on_link", "a/b/l", "..", []string{"a", "a/b/l"}, true},
		{"link_dir_is_link_deep", "a/b/l", "../x", []string{"a/b", "a/b/l"}, true},
		{"link_dir_no_links", "a/b/l", "../x", []string{"a/b/l"}, false},
		{"link_target_is_folded_link_above", "x/l", "../A", []string{"A"}, true},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			t.Parallel()
			if got := targetEscapes(tt.p, tt.target, newLinkSet(tt.links)); got != tt.want {
				t.Errorf("targetEscapes(%q, %q) = %v, want %v", tt.p, tt.target, got, tt.want)
			}
		})
	}
}

// badLinksFS wraps a tree and fails one of the calls the link probe makes.
type badLinksFS struct {
	linkedFS
	lstat    func(name string) error
	readlink func(name string) (string, error)
	commit   func(name string) (string, error)
}

func (f badLinksFS) Lstat(name string) (fs.FileInfo, error) {
	if f.lstat != nil {
		if err := f.lstat(name); err != nil {
			return nil, err
		}
	}
	return fs.Lstat(f.linkedFS, name)
}

func (f badLinksFS) ReadLink(name string) (string, error) {
	if f.readlink != nil {
		return f.readlink(name)
	}
	return fs.ReadLink(f.linkedFS, name)
}

func (f badLinksFS) GitlinkCommit(name string) (string, error) {
	if f.commit != nil {
		return f.commit(name)
	}
	return f.linkedFS.GitlinkCommit(name)
}

type badLinksForge struct {
	Forge
	wrap func(linkedFS) fs.FS
}

func (f badLinksForge) Tree(ctx context.Context, repo forge.RepoID, sha string) (fs.FS, error) {
	t, err := f.Forge.Tree(ctx, repo, sha)
	if err != nil {
		return nil, err
	}
	l, ok := t.(linkedFS)
	if !ok {
		return nil, errors.New("test forge tree lacks links")
	}
	return f.wrap(l), nil
}

// A tree that fails a call the probe makes is an error, never a pass.
func TestCollect_UnreadableLinkIsAnError(t *testing.T) { // CON-6, SEC-1, SEC-11
	t.Parallel()
	boom := errors.New("boom")
	tests := []struct {
		name string
		fs   badLinksFS
		edit func(*tree)
		want error
	}{
		{"gitlink_commit_errors", badLinksFS{commit: func(string) (string, error) { return "", boom }}, nil, boom},
		{"lstat_errors", badLinksFS{lstat: func(name string) error {
			if name == "third_party/lib" {
				return boom
			}
			return nil
		}}, nil, boom},
		{"lstat_errors_on_changed_link", badLinksFS{lstat: func(name string) error {
			if name == "tools" {
				return boom
			}
			return nil
		}}, link("tools", "docs"), boom},
		{"readlink_errors_on_changed_link", badLinksFS{readlink: func(name string) (string, error) {
			if name == "tools" {
				return "", boom
			}
			return "docs", nil
		}}, link("tools", "docs"), boom},
		{"empty_commit", badLinksFS{commit: func(string) (string, error) { return "", nil }}, nil, forge.ErrIncomplete},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			t.Parallel()
			base := newTree(baseFiles())
			base.gitlinkAt("third_party/lib", strings.Repeat("1", 40))
			base.put("docs/x.md", "x\n")
			r := wildcardRig(t, base)
			edit := put("README.md", "x\n")
			if tt.edit != nil {
				edit = tt.edit
			}
			in := r.change(r.edit(edit))
			f := badLinksForge{Forge: r.fg, wrap: func(l linkedFS) fs.FS {
				w := tt.fs
				w.linkedFS = l
				return w
			}}
			if _, err := Collect(t.Context(), f, in, r.trusted); !errors.Is(err, tt.want) {
				t.Fatalf("Collect error = %v, want %v", err, tt.want)
			}
		})
	}
}
