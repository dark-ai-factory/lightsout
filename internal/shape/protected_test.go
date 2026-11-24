// Copyright 2026 The Lightsout Authors
// SPDX-License-Identifier: Apache-2.0

package shape

import (
	"testing"
)

func TestProtectedPath_ProductChangeFails(t *testing.T) { // CON-6
	t.Parallel()
	tests := []struct {
		name string
		mod  func(*tree)
		want []string // the protected paths named
	}{
		{"edit a contract", put("svc/a/.factory.yaml", contractHead+"paths:\n  writable: ['**']\n# x\n"), []string{"svc/a/.factory.yaml"}},
		{"add a contract", put("svc/d/.factory.yaml", rootContract), []string{"svc/d/.factory.yaml"}},
		{"misnamed contract", put("svc/a/.factory.yml", "x"), []string{"svc/a/.factory.yml"}},
		{"case variant of the contract name", put("svc/a/.Factory.yaml", "x"), []string{"svc/a/.Factory.yaml"}},
		{"workflow", put(".github/workflows/x.yml", "on: push\n"), []string{".github/workflows/x.yml"}},
		{"action", put(".github/actions/a/action.yml", "x"), []string{".github/actions/a/action.yml"}},
		{"CODEOWNERS", put("CODEOWNERS", "* @mallory\n"), []string{"CODEOWNERS"}},
		{"github CODEOWNERS", put(".github/CODEOWNERS", "* @mallory\n"), []string{".github/CODEOWNERS"}},
		{"docs CODEOWNERS", put("docs/CODEOWNERS", "* @mallory\n"), []string{"docs/CODEOWNERS"}},
		{"remove a contract", rm("svc/c/.factory.yaml"), []string{"svc/c/.factory.yaml"}},
		{"remove CODEOWNERS", rm("CODEOWNERS"), []string{"CODEOWNERS"}},
		{"case variant of workflows", put(".GitHub/Workflows/x.yml", "x"), []string{".GitHub/Workflows/x.yml"}},
		{"lowercase github CODEOWNERS", put(".github/codeowners", "* @mallory\n"), []string{".github/codeowners"}},
		{"lowercase CODEOWNERS", put("codeowners", "* @mallory\n"), []string{"codeowners"}},
		{"case variant of docs CODEOWNERS", put("Docs/CODEOWNERS", "* @mallory\n"), []string{"Docs/CODEOWNERS"}},
		{"CODEOWNERS replaced by a symlink", func(t *tree) { t.rm("CODEOWNERS"); t.link("CODEOWNERS", "x") }, []string{"CODEOWNERS"}},
		{"github CODEOWNERS added as a symlink", link(".github/CODEOWNERS", "../CODEOWNERS"), []string{".github/CODEOWNERS"}},
		{"upper case contract extension", put("svc/a/.FACTORY.YML", "x"), []string{"svc/a/.FACTORY.YML"}},
		{"zero-width space in the contract name", put("svc/a/.fac\u200btory.yaml", "x"), []string{"svc/a/.fac\u200btory.yaml"}},
		{"zero-width space after CODEOWNERS", put("CODEOWNERS\u200b", "* @mallory\n"), []string{"CODEOWNERS\u200b"}},
		{"combining mark variant of docs", put("Do\u0302cs/CODEOWNERS", "* @mallory\n"), []string{"Do\u0302cs/CODEOWNERS"}},
		{"trailing dot after CODEOWNERS", put("CODEOWNERS.", "* @mallory\n"), []string{"CODEOWNERS."}},
		{"submodule at .github", func(t *tree) { t.gitlink(".github") }, []string{".github"}},
		{"submodule at .github/workflows", func(t *tree) { t.gitlink(".github/workflows") }, []string{".github/workflows"}},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			t.Parallel()
			r := standard(t)
			d := r.eval(r.edit(tt.mod))
			res := d.want(t, GateProtectedPath, Blocked, ReasonProtectedPath)
			for _, p := range tt.want {
				if !contains(res.Paths, p) {
					t.Errorf("paths %q lack %q", res.Paths, p)
				}
			}
			if d.Disposition != Blocked && d.Disposition != Error {
				t.Errorf("decision = %s, want blocked", d.Disposition)
			}
		})
	}
}

func TestProtectedPath_OnlyProtectedStillFails(t *testing.T) { // CON-6
	t.Parallel()
	r := standard(t)
	d := r.eval(r.edit(put("svc/a/.factory.yaml", contractHead+"paths:\n  writable: ['**']\n# x\n")))
	d.want(t, GateProtectedPath, Blocked, ReasonProtectedPath)
	if d.Disposition != Blocked {
		t.Errorf("a PR that touches only protected paths = %s, want blocked: only an identified proposal goes to activation", d.Disposition)
	}
}

func TestProtectedPath_RenameOutOfProtectedPath(t *testing.T) { // CON-6
	t.Parallel()
	r := standard(t)
	tr := r.edit(rm(".github"), rm("svc/c/.factory.yaml"), put("svc/c/renamed.yaml", rootContract))
	in := r.change(tr)
	head := in.Group.Members[0].HeadSHA
	cand := in.Group.Members[0].CandidateSHA
	for _, sha := range []string{head, cand} {
		if err := r.fg.DeclareRename(t.Context(), r.repo, sha, "svc/c/.factory.yaml", "svc/c/renamed.yaml"); err != nil {
			t.Fatal(err)
		}
	}
	s, err := r.collect(in)
	if err != nil {
		t.Fatal(err)
	}
	if !contains(s.touched, "svc/c/.factory.yaml") || !contains(s.touched, "svc/c/renamed.yaml") {
		t.Fatalf("touched = %q, want both sides of the rename", s.touched)
	}
	d := Evaluate(s, nil)
	res := d.want(t, GateProtectedPath, Blocked, ReasonProtectedPath)
	if !contains(res.Paths, "svc/c/.factory.yaml") {
		t.Errorf("the old side of the rename is the protected one, got %q", res.Paths)
	}
}

func TestProtectedPath_ModeOnlyChange(t *testing.T) { // CON-6
	t.Parallel()
	r := standard(t)
	tr := r.edit(func(t *tree) { t.exec("svc/c/.factory.yaml", string(t.m["svc/c/.factory.yaml"].Data)) })
	d := r.eval(tr)
	res := d.want(t, GateProtectedPath, Blocked, ReasonProtectedPath)
	if !contains(res.Paths, "svc/c/.factory.yaml") {
		t.Errorf("paths = %q", res.Paths)
	}
}

func TestProtectedPath_AncestorReplacedBySymlink(t *testing.T) { // CON-6
	t.Parallel()
	base := baseFiles()
	base[".github/workflows/ci.yml"] = "on: push\n"
	base[".github/actions/a/action.yml"] = "x\n"
	tests := []struct {
		name string
		mod  func(*tree)
		want string
	}{
		{".github replaced by a symlink", func(t *tree) { t.rm(".github"); t.link(".github", "elsewhere") }, ".github"},
		{".GitHub added as a symlink", link(".GitHub", "elsewhere"), ".GitHub"},
		{".github/workflows replaced by a symlink", func(t *tree) { t.rm(".github/workflows"); t.link(".github/workflows", "x") }, ".github/workflows"},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			t.Parallel()
			r := newRig(t, newTree(base))
			d := r.eval(r.edit(tt.mod))
			res := d.want(t, GateProtectedPath, Blocked, ReasonProtectedPath)
			if !contains(res.Paths, tt.want) {
				t.Errorf("paths = %q, want %q among them", res.Paths, tt.want)
			}
		})
	}
}

func TestProtectedPath_EmptyDirectoryAtCodeownersLocation(t *testing.T) { // CON-6
	t.Parallel()
	r := standard(t)
	tr := r.edit(mkdir(".github/CODEOWNERS"))
	// The comparison lists files, never directories: it sees nothing.
	in := r.change(tr)
	files, err := r.fg.Compare(t.Context(), r.repo, in.Group.BaseSHA, in.Group.CandidateSHA)
	if err != nil {
		t.Fatal(err)
	}
	for _, f := range files {
		if f.Path == ".github/CODEOWNERS" {
			t.Fatalf("Compare listed the directory: %+v", f)
		}
	}
	s, err := r.collect(in)
	if err != nil {
		t.Fatal(err)
	}
	d := Evaluate(s, nil)
	res := d.want(t, GateProtectedPath, Blocked, ReasonProtectedPath)
	if !contains(res.Paths, ".github/CODEOWNERS") {
		t.Errorf("paths = %q: the tree probe must see the directory", res.Paths)
	}
	// The change has no file at all, so the access gate cannot tell either: the probe is what stops it.
	d.want(t, GatePathAccess, Blocked, ReasonEmptyChange)
}

func TestProtectedPath_UnrelatedSiblingPasses(t *testing.T) { // CON-6
	t.Parallel()
	r := standard(t)
	d := r.eval(r.edit(put(".githubx/foo", "x"), put(".github-notes/x", "x")))
	d.want(t, GateProtectedPath, Pass, ReasonNone)
	d.want(t, GatePathAccess, Pass, ReasonNone)
	if d.Disposition != Pass {
		t.Errorf("decision = %s, want pass: %+v", d.Disposition, d.Results)
	}
}
