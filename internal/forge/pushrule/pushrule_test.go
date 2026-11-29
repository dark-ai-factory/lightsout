// Copyright 2026 The Lightsout Authors
// SPDX-License-Identifier: Apache-2.0

package pushrule_test

import (
	"errors"
	"strings"
	"testing"

	"github.com/google/go-cmp/cmp"

	"github.com/elliott-davis/lightsout/internal/forge"
	"github.com/elliott-davis/lightsout/internal/forge/gittree"
	"github.com/elliott-davis/lightsout/internal/forge/pushrule"
)

func TestHasDotGit(t *testing.T) { // SEC-1
	t.Parallel()
	for _, p := range []string{
		".git/config", "a/.git/hooks/x", ".GIT/x", ".Git", "git~1/x", "GIT~1", ".git./x", ".git /x", ".git::$INDEX_ALLOCATION/x",
		".g\u200cit/x", ".gi\ufefft", "a/.git",
	} {
		if !pushrule.HasDotGit(p) {
			t.Errorf("HasDotGit(%q) = false", p)
		}
	}
	for _, p := range []string{".gitignore", "a/.github/x", "git/x", ".gitattributes", "x.git", "gitx~1"} {
		if pushrule.HasDotGit(p) {
			t.Errorf("HasDotGit(%q) = true", p)
		}
	}
}

func TestIsWorkflowPath(t *testing.T) { // SEC-3
	t.Parallel()
	for _, p := range []string{".github/workflows/x", ".GitHub/Workflows/x", "github~1/workfl~1/x", ".github./workflows/x", ".github /workflows /x", ".github/workflows"} {
		if !pushrule.IsWorkflowPath(p) {
			t.Errorf("IsWorkflowPath(%q) = false", p)
		}
	}
	for _, p := range []string{".github/x", "github/workflows/x", "a/.github/workflows/x", ".github"} {
		if pushrule.IsWorkflowPath(p) {
			t.Errorf("IsWorkflowPath(%q) = true", p)
		}
	}
}

func TestCheckPath(t *testing.T) { // SEC-3
	t.Parallel()
	deny := func(p string) bool { return p == "secret" }
	if err := pushrule.CheckPath(".github/workflows/x", forge.PushPolicy{Deny: deny}); !errors.Is(err, forge.ErrForbidden) {
		t.Fatalf("workflow: %v", err)
	}
	if err := pushrule.CheckPath(".github/workflows/x", forge.PushPolicy{Deny: deny, Workflows: true}); err != nil {
		t.Fatalf("workflow allowed: %v", err)
	}
	if err := pushrule.CheckPath("secret", forge.PushPolicy{Deny: deny, Workflows: true}); !errors.Is(err, forge.ErrForbidden) {
		t.Fatalf("deny: %v", err)
	}
	if err := pushrule.CheckPath("ok", forge.PushPolicy{Deny: deny}); err != nil {
		t.Fatalf("ok: %v", err)
	}
}

func TestChangeIDFromRef(t *testing.T) { // SEC-2
	t.Parallel()
	good := map[string]string{"refs/heads/factory/x": "x", "refs/heads/factory/a.b-c_d": "a.b-c_d", "refs/heads/factory/" + strings.Repeat("a", 100): strings.Repeat("a", 100)}
	for ref, want := range good {
		if got, ok := pushrule.ChangeIDFromRef(ref); !ok || got != want {
			t.Errorf("ChangeIDFromRef(%q) = %q, %v", ref, got, ok)
		}
	}
	for _, ref := range []string{"refs/heads/main", "refs/heads/factory/", "refs/tags/factory/x", "factory/x", "refs/heads/factory/a..b", "refs/heads/factory/x.lock", "refs/heads/factory/x.", "refs/heads/factory/" + strings.Repeat("a", 101), "refs/heads/factory/-x", "refs/heads/factory/a/b"} {
		if _, ok := pushrule.ChangeIDFromRef(ref); ok {
			t.Errorf("ChangeIDFromRef(%q) ok", ref)
		}
	}
}

func file(p, data string) gittree.Entry {
	return gittree.Entry{Path: p, Mode: gittree.ModeBlob, Data: []byte(data), Size: len(data)}
}

func TestApply(t *testing.T) { // SEC-1, INTG-1
	t.Parallel()
	base := []gittree.Entry{
		file("a", "1"),
		{Path: "link", Mode: gittree.ModeSymlink, Data: []byte("a"), Size: 1},
		{Path: "kept", Mode: gittree.ModeBlob, SHA: "deadbeef", Size: 9},
		{Path: "d", Mode: gittree.ModeTree},
		file("d/f", "x"),
	}
	tests := []struct {
		name   string
		change forge.Change
		want   error
	}{
		{"empty", forge.Change{}, forge.ErrInvalid},
		{"duplicate", forge.Change{Writes: []forge.FileWrite{{Path: "x"}, {Path: "x"}}}, forge.ErrInvalid},
		{"delete missing", forge.Change{Deletes: []string{"nope"}}, forge.ErrInvalid},
		{"delete dir", forge.Change{Deletes: []string{"d"}}, forge.ErrInvalid},
		{"write x while x/y survives", forge.Change{Writes: []forge.FileWrite{{Path: "d"}}, Deletes: []string{"a"}}, forge.ErrInvalid},
		{"bad path", forge.Change{Writes: []forge.FileWrite{{Path: "/x"}}}, forge.ErrInvalid},
		{"below file", forge.Change{Writes: []forge.FileWrite{{Path: "a/b"}}}, forge.ErrInvalid},
		{"over dir", forge.Change{Writes: []forge.FileWrite{{Path: "d"}}}, forge.ErrInvalid},
		{"below symlink", forge.Change{Writes: []forge.FileWrite{{Path: "link/b"}}}, forge.ErrSymlink},
		{"dot git", forge.Change{Writes: []forge.FileWrite{{Path: ".git/x"}}}, forge.ErrForbidden},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			t.Parallel()
			_, err := pushrule.Apply(base, tt.change)
			if !errors.Is(err, tt.want) || !forge.IsPushRefusal(err) {
				t.Fatalf("err = %v, want single chain to %v", err, tt.want)
			}
		})
	}
	got, err := pushrule.Apply(base, forge.Change{
		Writes:  []forge.FileWrite{{Path: "z/new", Data: []byte("hi"), Executable: true}, {Path: "b", Data: []byte("2")}},
		Deletes: []string{"a"},
	})
	if err != nil {
		t.Fatal(err)
	}
	want := []gittree.Entry{
		{Path: "b", Mode: gittree.ModeBlob, Data: []byte("2"), Size: 1},
		{Path: "d/f", Mode: gittree.ModeBlob, Data: []byte("x"), Size: 1},
		{Path: "kept", Mode: gittree.ModeBlob, SHA: "deadbeef", Size: 9},
		{Path: "link", Mode: gittree.ModeSymlink, Data: []byte("a"), Size: 1},
		{Path: "z/new", Mode: gittree.ModeExecutable, Data: []byte("hi"), Size: 2},
	}
	if diff := cmp.Diff(want, got); diff != "" {
		t.Fatalf("Apply mismatch (-want +got):\n%s", diff)
	}
}

func TestApply_DirectoryEntriesNotKept(t *testing.T) { // INTG-1
	t.Parallel()
	base := []gittree.Entry{
		{Path: "x", Mode: gittree.ModeTree},
		{Path: "x/y", Mode: gittree.ModeBlob, SHA: "aa", Size: 1},
		{Path: "link", Mode: gittree.ModeSymlink, Data: []byte("a"), Size: 1},
	}
	t.Run("directory replaced by a file", func(t *testing.T) {
		t.Parallel()
		got, err := pushrule.Apply(base, forge.Change{Deletes: []string{"x/y"}, Writes: []forge.FileWrite{{Path: "x", Data: []byte("1")}}})
		if err != nil {
			t.Fatal(err)
		}
		want := []gittree.Entry{
			{Path: "link", Mode: gittree.ModeSymlink, Data: []byte("a"), Size: 1},
			{Path: "x", Mode: gittree.ModeBlob, Data: []byte("1"), Size: 1},
		}
		if diff := cmp.Diff(want, got); diff != "" {
			t.Fatalf("Apply mismatch (-want +got):\n%s", diff)
		}
	})
	t.Run("last file deleted leaves no tree entry", func(t *testing.T) {
		t.Parallel()
		got, err := pushrule.Apply(base, forge.Change{Deletes: []string{"x/y"}})
		if err != nil {
			t.Fatal(err)
		}
		for _, e := range got {
			if e.Mode == gittree.ModeTree {
				t.Errorf("output holds tree entry %q", e.Path)
			}
		}
	})
	t.Run("write over a surviving directory", func(t *testing.T) {
		t.Parallel()
		_, err := pushrule.Apply(base, forge.Change{Writes: []forge.FileWrite{{Path: "x", Data: []byte("1")}}})
		if !errors.Is(err, forge.ErrInvalid) || !forge.IsPushRefusal(err) {
			t.Fatalf("err = %v, want ErrInvalid", err)
		}
	})
	t.Run("write below a symlink", func(t *testing.T) {
		t.Parallel()
		_, err := pushrule.Apply(base, forge.Change{Writes: []forge.FileWrite{{Path: "link/b"}}})
		if !errors.Is(err, forge.ErrSymlink) {
			t.Fatalf("err = %v, want ErrSymlink", err)
		}
	})
}

func TestDiff(t *testing.T) { // SEC-3
	t.Parallel()
	a := []gittree.Entry{file("old", "x"), file("same", "s"), file("mode", "m"), file("gone", "g"), {Path: "dir", Mode: gittree.ModeTree}}
	b := []gittree.Entry{file("new", "x"), file("same", "s"), {Path: "mode", Mode: gittree.ModeExecutable, Data: []byte("m"), Size: 1}, {Path: "dir2", Mode: gittree.ModeTree}}
	want := []string{"gone", "mode", "new", "old"}
	if diff := cmp.Diff(want, pushrule.Diff(a, b)); diff != "" {
		t.Fatalf("Diff (-want +got):\n%s", diff)
	}
	sa := []gittree.Entry{{Path: "f", Mode: gittree.ModeBlob, SHA: "1"}}
	sb := []gittree.Entry{{Path: "f", Mode: gittree.ModeBlob, SHA: "2"}}
	if got := pushrule.Diff(sa, sb); len(got) != 1 {
		t.Fatalf("sha change = %v", got)
	}
	if got := pushrule.Diff(sa, sa); len(got) != 0 {
		t.Fatalf("same sha = %v", got)
	}
}

func TestCheckModes(t *testing.T) { // SEC-3
	t.Parallel()
	link := func(p string) gittree.Entry {
		return gittree.Entry{Path: p, Mode: gittree.ModeSymlink, Data: []byte("/etc/passwd"), Size: 11}
	}
	gl := func(p, sha string) gittree.Entry { return gittree.Entry{Path: p, Mode: gittree.ModeGitlink, SHA: sha} }
	base := []gittree.Entry{file("a", "1"), link("oldlink"), gl("sub", "1111")}
	tests := []struct {
		name string
		next []gittree.Entry
		path string // the path the refusal names, empty when allowed
	}{
		{"symlink added", []gittree.Entry{file("a", "1"), link("oldlink"), gl("sub", "1111"), link("evil")}, "evil"},
		{"gitlink added", []gittree.Entry{file("a", "1"), link("oldlink"), gl("sub", "1111"), gl("mod", "2222")}, "mod"},
		{"gitlink sha changed", []gittree.Entry{file("a", "1"), link("oldlink"), gl("sub", "2222")}, "sub"},
		{".github as symlink", []gittree.Entry{file("a", "1"), link("oldlink"), gl("sub", "1111"), link(".github")}, ".github"},
		{"symlink retargeted", []gittree.Entry{file("a", "1"), {Path: "oldlink", Mode: gittree.ModeSymlink, Data: []byte("x"), Size: 1}, gl("sub", "1111")}, "oldlink"},
		{"base links untouched", []gittree.Entry{file("a", "2"), link("oldlink"), gl("sub", "1111")}, ""},
		{"base links deleted", []gittree.Entry{file("a", "1")}, ""},
		{"regular file over a base symlink", []gittree.Entry{file("a", "1"), file("oldlink", "x"), gl("sub", "1111")}, ""},
		{"executable written", []gittree.Entry{{Path: "a", Mode: gittree.ModeExecutable, Data: []byte("1"), Size: 1}, link("oldlink"), gl("sub", "1111")}, ""},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			t.Parallel()
			err := pushrule.CheckModes(base, tt.next)
			if tt.path == "" {
				if err != nil {
					t.Fatalf("err = %v, want nil", err)
				}
				return
			}
			if !errors.Is(err, forge.ErrForbidden) || !forge.IsPushRefusal(err) {
				t.Fatalf("err = %v, want a refused ErrForbidden", err)
			}
			if !strings.Contains(err.Error(), tt.path) || strings.Contains(err.Error(), "/etc/passwd") {
				t.Errorf("error %q must name %q and not the content", err, tt.path)
			}
		})
	}
}

func TestCheckModes_FileReplacedByDirectory(t *testing.T) { // SEC-3
	t.Parallel()
	base := []gittree.Entry{file("x", "1")}
	dir := gittree.Entry{Path: "x", Mode: gittree.ModeTree, SHA: "1"}
	if err := pushrule.CheckModes(base, []gittree.Entry{dir, file("x/y", "2")}); err != nil {
		t.Errorf("a tree entry over a base file: %v, want nil", err)
	}
	link := gittree.Entry{Path: "x/y", Mode: gittree.ModeSymlink, Data: []byte("t"), Size: 1}
	err := pushrule.CheckModes(base, []gittree.Entry{dir, link})
	if !errors.Is(err, forge.ErrForbidden) || !forge.IsPushRefusal(err) {
		t.Errorf("a symlink below the new directory: %v, want a refused ErrForbidden", err)
	}
}
