// Copyright 2026 The Lightsout Authors
// SPDX-License-Identifier: Apache-2.0

package runtime_test

import (
	"bufio"
	"go/parser"
	"go/token"
	"io/fs"
	"os"
	"path"
	"path/filepath"
	"slices"
	"strconv"
	"strings"
	"testing"
	"testing/fstest"

	"github.com/google/go-cmp/cmp"
)

const (
	kagentModulePrefix = "github.com/kagent-dev/"
	adapterDir         = "internal/runtime/kagent"
)

// kagentViolations returns the files of the module in fsys that import kagent outside the adapter, or import the
// adapter outside the adapter and cmd/ (RUN-8). It reads only the import clauses. It skips .git, testdata and
// nested modules.
func kagentViolations(t *testing.T, fsys fs.FS, modulePath string) []string {
	t.Helper()
	var out []string
	err := fs.WalkDir(fsys, ".", func(p string, d fs.DirEntry, err error) error {
		if err != nil {
			return err
		}
		if d.IsDir() {
			return skipDir(fsys, p, d.Name())
		}
		if !strings.HasSuffix(p, ".go") {
			return nil
		}
		bad, err := fileViolations(fsys, p, modulePath)
		out = append(out, bad...)
		return err
	})
	if err != nil {
		t.Fatal(err)
	}
	slices.Sort(out)
	return out
}

// skipDir returns fs.SkipDir for a directory the walk must not enter.
func skipDir(fsys fs.FS, p, name string) error {
	if name == ".git" || name == "testdata" {
		return fs.SkipDir
	}
	if p != "." {
		if _, err := fs.Stat(fsys, path.Join(p, "go.mod")); err == nil {
			return fs.SkipDir // a nested module
		}
	}
	return nil
}

// fileViolations returns the violations among the imports of the file p.
func fileViolations(fsys fs.FS, p, modulePath string) ([]string, error) {
	data, err := fs.ReadFile(fsys, p)
	if err != nil {
		return nil, err
	}
	f, err := parser.ParseFile(token.NewFileSet(), p, data, parser.ImportsOnly)
	if err != nil {
		return nil, err
	}
	adapterImport := modulePath + "/" + adapterDir
	dir := path.Dir(p)
	inAdapter := dir == adapterDir || strings.HasPrefix(dir, adapterDir+"/")
	inCmd := dir == "cmd" || strings.HasPrefix(dir, "cmd/")
	var out []string
	for _, imp := range f.Imports {
		ip, err := strconv.Unquote(imp.Path.Value)
		if err != nil {
			return nil, err
		}
		switch {
		case strings.HasPrefix(ip, kagentModulePrefix) && !inAdapter:
			out = append(out, p+" imports "+ip)
		case (ip == adapterImport || strings.HasPrefix(ip, adapterImport+"/")) && !inAdapter && !inCmd:
			out = append(out, p+" imports "+ip)
		}
	}
	return out, nil
}

// modulePathOf returns the module path in the go.mod at file, or false if there is no such file.
func modulePathOf(t *testing.T, file string) (string, bool) {
	t.Helper()
	f, err := os.Open(file)
	if err != nil {
		return "", false
	}
	defer f.Close()
	sc := bufio.NewScanner(f)
	for sc.Scan() {
		if mod, ok := strings.CutPrefix(sc.Text(), "module "); ok {
			return strings.TrimSpace(mod), true
		}
	}
	t.Fatalf("%s has no module line", file)
	return "", false
}

// moduleRoot finds the directory with the module's go.mod and returns it with the module path.
func moduleRoot(t *testing.T) (string, string) {
	t.Helper()
	dir, err := os.Getwd()
	if err != nil {
		t.Fatal(err)
	}
	for {
		if mod, ok := modulePathOf(t, filepath.Join(dir, "go.mod")); ok {
			return dir, mod
		}
		parent := filepath.Dir(dir)
		if parent == dir {
			t.Fatal("no go.mod above the test directory")
		}
		dir = parent
	}
}

func TestKagentOnlyInAdapter(t *testing.T) { // RUN-8
	t.Parallel()
	root, mod := moduleRoot(t)
	if got := kagentViolations(t, os.DirFS(root), mod); len(got) != 0 {
		t.Errorf("kagent leaks out of %s:\n%s", adapterDir, strings.Join(got, "\n"))
	}
}

func TestKagentBoundaryCheck_FlagsViolations(t *testing.T) { // RUN-8
	t.Parallel()
	const mod = "example.com/m"
	src := func(imports ...string) *fstest.MapFile {
		var b strings.Builder
		b.WriteString("package x\n\nimport (\n")
		for _, i := range imports {
			b.WriteString("\t_ \"" + i + "\"\n")
		}
		b.WriteString(")\n")
		return &fstest.MapFile{Data: []byte(b.String())}
	}
	fsys := fstest.MapFS{
		"internal/runtime/kagent/ok.go":        src("github.com/kagent-dev/kagent/go/api/gen/kagent/api/v1"),
		"internal/runtime/kagent/sub/ok.go":    src("github.com/kagent-dev/kagent/go/x"),
		"cmd/factory/main.go":                  src(mod + "/internal/runtime/kagent"),
		"internal/loop/leak.go":                src("github.com/kagent-dev/kagent/go/api/v1alpha3"),
		"internal/loop/adapter.go":             src(mod + "/internal/runtime/kagent"),
		"internal/forge/x_test.go":             src(mod+"/internal/runtime/kagent", "fmt"),
		"internal/runtime/session.go":          src("github.com/kagent-dev/kagent/go/pkg"),
		"internal/runtime/testdata/ignored.go": src("github.com/kagent-dev/kagent/go/pkg"),
		"tools/go.mod":                         &fstest.MapFile{Data: []byte("module tools\n")},
		"tools/x.go":                           src("github.com/kagent-dev/kagent/go/pkg"),
		".git/hooks/x.go":                      src("github.com/kagent-dev/kagent/go/pkg"),
		"internal/clean/clean.go":              src("fmt"),
	}
	want := []string{
		"internal/forge/x_test.go imports example.com/m/internal/runtime/kagent",
		"internal/loop/adapter.go imports example.com/m/internal/runtime/kagent",
		"internal/loop/leak.go imports github.com/kagent-dev/kagent/go/api/v1alpha3",
		"internal/runtime/session.go imports github.com/kagent-dev/kagent/go/pkg",
	}
	if diff := cmp.Diff(want, kagentViolations(t, fsys, mod)); diff != "" {
		t.Errorf("violations (-want +got):\n%s", diff)
	}
}

// isSeparateCheckout reports whether directory p is .git or a nested checkout (a file or directory named .git inside
// it). The root is exempt from the nested test: in a worktree its .git is a regular file.
func isSeparateCheckout(fsys fs.FS, p string, d fs.DirEntry) bool {
	if d.Name() == ".git" {
		return true
	}
	if p == "." {
		return false
	}
	_, err := fs.Stat(fsys, path.Join(p, ".git"))
	return err == nil
}

// fakeViolations returns the non-test .go files of fsys that import a package with a "fake" path segment, outside
// a directory that itself has a "fake" segment. It reads only the import clauses. It skips .git and any nested
// checkout (a directory below the root with its own .git entry, such as .claude/worktrees/x), because a checkout is
// scanned by its own copy of this test. It does walk testdata, dot and underscore directories, and nested modules such
// as testbeds/: the go tool skips them only when it expands ./..., but it still builds an explicit import of a package
// inside them, so a fake could be linked into a binary that way. A file under a fake directory is exempt unless it is
// package main or sits below a cmd directory, because a fake's own binary is still a binary. Helper packages such as
// internal/store/storetest are not exempt either.
//
// The rule is transitive: only tests and other fakes can import a fake, so no production import chain reaches
// one. A depguard rule would need a human-approved .golangci.yml change.
func fakeViolations(t *testing.T, fsys fs.FS) []string {
	t.Helper()
	hasFake := func(p string) bool { return slices.Contains(strings.Split(p, "/"), "fake") }
	hasCmd := func(p string) bool { return slices.Contains(strings.Split(p, "/"), "cmd") }
	var out []string
	err := fs.WalkDir(fsys, ".", func(p string, d fs.DirEntry, err error) error {
		if err != nil {
			return err
		}
		if d.IsDir() {
			if isSeparateCheckout(fsys, p, d) {
				return fs.SkipDir
			}
			return nil
		}
		if !strings.HasSuffix(p, ".go") || strings.HasSuffix(p, "_test.go") {
			return nil
		}
		data, err := fs.ReadFile(fsys, p)
		if err != nil {
			return err
		}
		f, err := parser.ParseFile(token.NewFileSet(), p, data, parser.ImportsOnly)
		if err != nil {
			return err
		}
		if hasFake(path.Dir(p)) && f.Name.Name != "main" && !hasCmd(p) {
			return nil
		}
		for _, imp := range f.Imports {
			ip, err := strconv.Unquote(imp.Path.Value)
			if err != nil {
				return err
			}
			if hasFake(ip) {
				out = append(out, p+" imports "+ip)
			}
		}
		return nil
	})
	if err != nil {
		t.Fatal(err)
	}
	slices.Sort(out)
	return out
}

func TestFakesOnlyInTests(t *testing.T) { // RUN-2, SEC-11
	t.Parallel()
	root, _ := moduleRoot(t)
	if got := fakeViolations(t, os.DirFS(root)); len(got) != 0 {
		t.Errorf("a fake is linked into non-test code:\n%s", strings.Join(got, "\n"))
	}
}

func TestFakeBoundaryCheck_FlagsViolations(t *testing.T) { // RUN-2, SEC-11
	t.Parallel()
	const mod = "example.com/m"
	pkgSrc := func(pkg string, imports ...string) *fstest.MapFile {
		var b strings.Builder
		b.WriteString("package " + pkg + "\n\nimport (\n")
		for _, i := range imports {
			b.WriteString("\t_ \"" + i + "\"\n")
		}
		b.WriteString(")\n")
		return &fstest.MapFile{Data: []byte(b.String())}
	}
	src := func(imports ...string) *fstest.MapFile { return pkgSrc("x", imports...) }
	mainSrc := func(imports ...string) *fstest.MapFile { return pkgSrc("main", imports...) }
	fsys := fstest.MapFS{
		// Violations.
		"internal/loop/x.go":                  src(mod + "/internal/runtime/fake"),
		"cmd/factory/main.go":                 src(mod + "/internal/forge/fake"),
		"internal/store/storetest/suite.go":   src(mod + "/internal/forge/fake"),
		"internal/svc/k.go":                   src("k8s.io/client-go/kubernetes/fake"),
		"internal/svc/sub.go":                 src(mod + "/internal/runtime/fake/sub"),
		"cmd/fake/main.go":                    mainSrc(mod + "/internal/runtime/fake"),
		"internal/runtime/fake/cmd/x/main.go": mainSrc(mod + "/internal/forge/fake"),
		"testbeds/go.mod":                     &fstest.MapFile{Data: []byte("module example.com/m/testbeds\n")},
		"testbeds/cmd/x/main.go":              mainSrc(mod + "/internal/forge/fake"),
		"tools/go.mod":                        &fstest.MapFile{Data: []byte("module tools\n")},
		"tools/x.go":                          src(mod + "/internal/runtime/fake"),
		"internal/loop/testdata/ignored.go":   src(mod + "/internal/runtime/fake"),
		"_scratch/x.go":                       src(mod + "/internal/runtime/fake"),
		".dshim/x.go":                         src(mod + "/internal/runtime/fake"),
		// Allowed.
		"internal/loop/x_test.go":       src(mod + "/internal/runtime/fake"),
		"internal/runtime/fake/fake.go": src(mod + "/internal/forge/fake"),
		"internal/forge/fake/sub/y.go":  src(mod + "/internal/runtime/fake"),
		"internal/svc/ok.go":            src(mod+"/internal/gofake", mod+"/internal/fakes"),
		// Skipped: .git and nested checkouts, which scan themselves.
		".git/hooks/x.go":                        src(mod + "/internal/runtime/fake"),
		".claude/worktrees/x/.git":               &fstest.MapFile{Data: []byte("gitdir: /elsewhere\n")},
		".claude/worktrees/x/internal/loop/x.go": src(mod + "/internal/runtime/fake"),
		"vendored/clone/.git/HEAD":               &fstest.MapFile{Data: []byte("ref: refs/heads/main\n")},
		"vendored/clone/x.go":                    src(mod + "/internal/runtime/fake"),
	}
	want := []string{
		".dshim/x.go imports example.com/m/internal/runtime/fake",
		"_scratch/x.go imports example.com/m/internal/runtime/fake",
		"cmd/factory/main.go imports example.com/m/internal/forge/fake",
		"cmd/fake/main.go imports example.com/m/internal/runtime/fake",
		"internal/loop/testdata/ignored.go imports example.com/m/internal/runtime/fake",
		"internal/loop/x.go imports example.com/m/internal/runtime/fake",
		"internal/runtime/fake/cmd/x/main.go imports example.com/m/internal/forge/fake",
		"internal/store/storetest/suite.go imports example.com/m/internal/forge/fake",
		"internal/svc/k.go imports k8s.io/client-go/kubernetes/fake",
		"internal/svc/sub.go imports example.com/m/internal/runtime/fake/sub",
		"testbeds/cmd/x/main.go imports example.com/m/internal/forge/fake",
		"tools/x.go imports example.com/m/internal/runtime/fake",
	}
	if diff := cmp.Diff(want, fakeViolations(t, fsys)); diff != "" {
		t.Errorf("violations (-want +got):\n%s", diff)
	}
}

// A linked worktree has a regular .git file at its root. The root must still be walked (RUN-2, SEC-11).
func TestFakeBoundaryCheck_WalksWorktreeRoot(t *testing.T) {
	t.Parallel()
	fsys := fstest.MapFS{
		".git": &fstest.MapFile{Data: []byte("gitdir: /elsewhere\n")},
		"internal/loop/x.go": &fstest.MapFile{Data: []byte(
			"package x\n\nimport _ \"example.com/m/internal/runtime/fake\"\n")},
	}
	want := []string{"internal/loop/x.go imports example.com/m/internal/runtime/fake"}
	if diff := cmp.Diff(want, fakeViolations(t, fsys)); diff != "" {
		t.Errorf("violations (-want +got):\n%s", diff)
	}
}
