// Copyright 2026 The Lightsout Authors
// SPDX-License-Identifier: Apache-2.0

package innerloop_test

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
	innerloopDir = "internal/innerloop"
	coderDir     = "internal/coder"
)

// forbiddenForInner are the packages the inner loop and the coder must never import: the gate, the verifiers, the
// union of check results and the GitHub adapter. An inner-loop result is advisory and must not be able to become a
// check, a status or gate evidence (AGT-1).
var forbiddenForInner = []string{"internal/gate", "internal/verify", "internal/forge/github", "internal/union"}

func inDir(dir, p string) bool { return dir == p || strings.HasPrefix(p, dir+"/") }

// The direct-only rule for internal/coder is deliberate: the coder legitimately reaches the gate and verify packages
// through acceptance and intake (it renders repair feedback and reads the committed spec), so only a direct import of
// a forbidden package by the coder is a violation. The inner loop itself is held to the transitive rule below.

// importViolations returns the violations among the imports of the file p, given as its parsed imports.
func importViolations(p string, imports []string, modulePath string) []string {
	dir := path.Dir(p)
	inner, coder, cmd := inDir(innerloopDir, dir), inDir(coderDir, dir), inDir("cmd", dir)
	isTest := strings.HasSuffix(p, "_test.go")
	var out []string
	for _, ip := range imports {
		rel, ok := strings.CutPrefix(ip, modulePath+"/")
		if !ok {
			continue
		}
		switch {
		case inDir(innerloopDir, rel) && !isTest && !inner && !coder && !cmd:
			out = append(out, p+" imports "+ip)
		case (inner || coder) && slices.ContainsFunc(forbiddenForInner, func(f string) bool { return inDir(f, rel) }):
			out = append(out, p+" imports "+ip)
		}
	}
	return out
}

// fileImports parses only the import clauses of the file p.
func fileImports(fsys fs.FS, p string) ([]string, error) {
	data, err := fs.ReadFile(fsys, p)
	if err != nil {
		return nil, err
	}
	f, err := parser.ParseFile(token.NewFileSet(), p, data, parser.ImportsOnly)
	if err != nil {
		return nil, err
	}
	var out []string
	for _, imp := range f.Imports {
		ip, uerr := strconv.Unquote(imp.Path.Value)
		if uerr != nil {
			return nil, uerr
		}
		out = append(out, ip)
	}
	return out, nil
}

// innerLoopViolations walks the module in fsys, reading only import clauses, and returns:
//   - the non-test files outside internal/coder, internal/innerloop and cmd/ that import internal/innerloop, and
//   - the files of internal/innerloop and internal/coder that import a forbidden package.
func innerLoopViolations(t *testing.T, fsys fs.FS, modulePath string) []string {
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
		imports, err := fileImports(fsys, p)
		out = append(out, importViolations(p, imports, modulePath)...)
		return err
	})
	if err != nil {
		t.Fatal(err)
	}
	slices.Sort(out)
	return out
}

// packageGraph maps each package directory of the non-test files of the module in fsys to the module-local package
// directories it imports. A directory with only test files has no entry.
func packageGraph(fsys fs.FS, modulePath string) (map[string][]string, error) {
	graph := map[string][]string{}
	err := fs.WalkDir(fsys, ".", func(p string, d fs.DirEntry, err error) error {
		if err != nil {
			return err
		}
		if d.IsDir() {
			return skipDir(fsys, p, d.Name())
		}
		if !strings.HasSuffix(p, ".go") || strings.HasSuffix(p, "_test.go") {
			return nil
		}
		imports, err := fileImports(fsys, p)
		if err != nil {
			return err
		}
		dir := path.Dir(p)
		if _, ok := graph[dir]; !ok {
			graph[dir] = nil
		}
		for _, ip := range imports {
			if rel, ok := strings.CutPrefix(ip, modulePath+"/"); ok && !slices.Contains(graph[dir], rel) {
				graph[dir] = append(graph[dir], rel)
			}
		}
		return nil
	})
	for _, deps := range graph {
		slices.Sort(deps)
	}
	return graph, err
}

// reaches returns the shortest chain of packages from from to the first package that match accepts, or nil.
func reaches(graph map[string][]string, from string, match func(string) bool) []string {
	prev := map[string]string{from: ""}
	queue := []string{from}
	for len(queue) > 0 {
		cur := queue[0]
		queue = queue[1:]
		for _, dep := range graph[cur] {
			if _, seen := prev[dep]; seen {
				continue
			}
			prev[dep] = cur
			if match(dep) {
				chain := []string{dep}
				for p := cur; p != ""; p = prev[p] {
					chain = append([]string{p}, chain...)
				}
				return chain
			}
			queue = append(queue, dep)
		}
	}
	return nil
}

// transitiveViolations walks the import graph of the non-test packages of the module in fsys and returns:
//   - the packages outside internal/innerloop, internal/coder and cmd/ that depend, however indirectly, on
//     internal/innerloop (a package that imports the coder counts, because the coder exposes inner-loop types), and
//   - the packages of internal/innerloop that depend, however indirectly, on a forbiddenForInner package.
func transitiveViolations(t *testing.T, fsys fs.FS, modulePath string) []string {
	t.Helper()
	graph, err := packageGraph(fsys, modulePath)
	if err != nil {
		t.Fatal(err)
	}
	var out []string
	for pkg := range graph {
		switch {
		case inDir(innerloopDir, pkg):
			chain := reaches(graph, pkg, func(p string) bool {
				return slices.ContainsFunc(forbiddenForInner, func(f string) bool { return inDir(f, p) })
			})
			if chain != nil {
				out = append(out, pkg+" depends on "+chain[len(chain)-1]+" via "+strings.Join(chain, " -> "))
			}
		case inDir(coderDir, pkg) || inDir("cmd", pkg):
		default:
			if chain := reaches(graph, pkg, func(p string) bool { return inDir(innerloopDir, p) }); chain != nil {
				out = append(out, pkg+" depends on "+chain[len(chain)-1]+" via "+strings.Join(chain, " -> "))
			}
		}
	}
	slices.Sort(out)
	return out
}

// skipDir returns fs.SkipDir for a directory the walk must not enter: .git, testdata and nested modules.
func skipDir(fsys fs.FS, p, name string) error {
	if name == ".git" || name == "testdata" {
		return fs.SkipDir
	}
	if p != "." {
		if _, err := fs.Stat(fsys, path.Join(p, "go.mod")); err == nil {
			return fs.SkipDir
		}
	}
	return nil
}

func moduleRoot(t *testing.T) (dir, modulePath string) {
	t.Helper()
	dir, err := os.Getwd()
	if err != nil {
		t.Fatal(err)
	}
	for {
		if f, oerr := os.Open(filepath.Join(dir, "go.mod")); oerr == nil {
			sc := bufio.NewScanner(f)
			for sc.Scan() {
				if mod, ok := strings.CutPrefix(sc.Text(), "module "); ok {
					_ = f.Close()
					return dir, strings.TrimSpace(mod)
				}
			}
			_ = f.Close()
			t.Fatal("go.mod has no module line")
		}
		parent := filepath.Dir(dir)
		if parent == dir {
			t.Fatal("no go.mod above the test directory")
		}
		dir = parent
	}
}

func TestInnerLoopNeverAGate(t *testing.T) { // AGT-1
	t.Parallel()
	root, mod := moduleRoot(t)
	if got := innerLoopViolations(t, os.DirFS(root), mod); len(got) != 0 {
		t.Errorf("the inner loop leaks toward a gate:\n%s", strings.Join(got, "\n"))
	}
	if got := transitiveViolations(t, os.DirFS(root), mod); len(got) != 0 {
		t.Errorf("the inner loop leaks toward a gate transitively:\n%s", strings.Join(got, "\n"))
	}
}

func TestInnerLoopBoundaryCheck_FlagsViolations(t *testing.T) { // AGT-1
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
		"internal/coder/ok.go":                src(mod+"/internal/innerloop", mod+"/internal/runtime"),
		"cmd/factory/main.go":                 src(mod + "/internal/innerloop"),
		"internal/gate/leak.go":               src(mod + "/internal/innerloop"),
		"internal/verify/leak.go":             src(mod + "/internal/innerloop/sub"),
		"internal/gate/leak_test.go":          src(mod + "/internal/innerloop"),
		"internal/innerloop/gate.go":          src(mod + "/internal/gate"),
		"internal/innerloop/sub/verify.go":    src(mod + "/internal/verify/deep"),
		"internal/coder/union.go":             src(mod + "/internal/union"),
		"internal/coder/github_test.go":       src(mod + "/internal/forge/github"),
		"internal/coder/forge.go":             src(mod+"/internal/forge", "github.com/google/go-github/v70/github"),
		"internal/innerloop/testdata/skip.go": src(mod + "/internal/gate"),
		"tools/go.mod":                        &fstest.MapFile{Data: []byte("module tools\n")},
		"tools/x.go":                          src(mod + "/internal/innerloop"),
		"internal/clean/clean.go":             src("fmt"),
	}
	want := []string{
		"internal/coder/github_test.go imports example.com/m/internal/forge/github",
		"internal/coder/union.go imports example.com/m/internal/union",
		"internal/gate/leak.go imports example.com/m/internal/innerloop",
		"internal/innerloop/gate.go imports example.com/m/internal/gate",
		"internal/innerloop/sub/verify.go imports example.com/m/internal/verify/deep",
		"internal/verify/leak.go imports example.com/m/internal/innerloop/sub",
	}
	if diff := cmp.Diff(want, innerLoopViolations(t, fsys, mod)); diff != "" {
		t.Errorf("violations (-want +got):\n%s", diff)
	}
}

func TestInnerLoopBoundaryCheck_FlagsTransitiveViolations(t *testing.T) { // AGT-1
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
		// gate reaches innerloop through the coder, which exposes inner-loop types.
		"internal/gate/x.go":               src(mod + "/internal/coder"),
		"internal/coder/c.go":              src(mod + "/internal/innerloop"),
		"cmd/factory/main.go":              src(mod + "/internal/coder"),
		"internal/innerloop/a.go":          src(mod + "/internal/store"),
		"internal/store/s.go":              src(mod + "/internal/union"),
		"internal/clean/clean.go":          src(mod+"/internal/store", "fmt"),
		"internal/other/o_test.go":         src(mod + "/internal/coder"),
		"internal/coder/ok.go":             src(mod + "/internal/acceptance"),
		"internal/acceptance/a.go":         src(mod + "/internal/gate"),
		"internal/innerloop/testdata/x.go": src(mod + "/internal/verify"),
	}
	want := []string{
		"internal/gate depends on internal/innerloop via internal/gate -> internal/coder -> internal/innerloop",
		"internal/acceptance depends on internal/innerloop via internal/acceptance -> internal/gate -> internal/coder -> internal/innerloop",
		"internal/innerloop depends on internal/union via internal/innerloop -> internal/store -> internal/union",
	}
	slices.Sort(want)
	if diff := cmp.Diff(want, transitiveViolations(t, fsys, mod)); diff != "" {
		t.Errorf("violations (-want +got):\n%s", diff)
	}
}
