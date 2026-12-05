// Copyright 2026 The Lightsout Authors
// SPDX-License-Identifier: Apache-2.0

package holdouttest

import (
	"fmt"
	"go/ast"
	"go/parser"
	"go/token"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/google/go-cmp/cmp"
)

func TestBackendHolders_RefusesNestedAndRepeatedOpens(t *testing.T) { // INT-6, SEC-11 (keeps the PostgreSQL run of the suite from hanging)
	t.Parallel()
	tests := []struct {
		name       string
		held       []string
		release    []string
		open       string
		wantHolder string // "" means allowed
	}{
		{name: "same test twice", held: []string{"Suite/A"}, open: "Suite/A", wantHolder: "Suite/A"},
		{name: "subtest of a holder", held: []string{"Suite/A"}, open: "Suite/A/sub", wantHolder: "Suite/A"},
		{name: "deep subtest of a holder", held: []string{"Suite/A"}, open: "Suite/A/sub/x", wantHolder: "Suite/A"},
		{name: "name prefix is not an ancestor", held: []string{"Suite/A"}, open: "Suite/AB"},
		{name: "sibling", held: []string{"Suite/A"}, open: "Suite/B"},
		{name: "subtest after the holder's release", held: []string{"Suite/A"}, release: []string{"Suite/A"}, open: "Suite/A/sub"},
	}
	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			h := &backendHolders{names: map[string]bool{}}
			for _, n := range tc.held {
				if holder, ok := h.acquire(n); !ok {
					t.Fatalf("setup: acquire(%q) refused by %q", n, holder)
				}
			}
			for _, n := range tc.release {
				h.release(n)
			}
			holder, ok := h.acquire(tc.open)
			if ok != (tc.wantHolder == "") || holder != tc.wantHolder {
				t.Errorf("acquire(%q) = %q, %v; want holder %q", tc.open, holder, ok, tc.wantHolder)
			}
		})
	}
	t.Run("guard calls the factory once for an allowed test", func(t *testing.T) {
		t.Parallel()
		h := &backendHolders{names: map[string]bool{}}
		calls := 0
		g := h.guard(func(*testing.T, func() time.Time) Backend {
			calls++
			return Backend{}
		})
		t.Run("A", func(t *testing.T) {
			g(t, time.Now)
			if calls != 1 {
				t.Errorf("factory calls = %d, want 1", calls)
			}
			if _, ok := h.acquire(t.Name()); ok {
				t.Errorf("%s is not recorded as a holder", t.Name())
			}
		})
		if _, ok := h.acquire(t.Name() + "/A"); !ok {
			t.Errorf("holder not released when its test ended")
		}
	})
}

type fakeTB struct {
	name     string
	fatals   []string
	cleanups int
}

func (f *fakeTB) Helper()        {}
func (f *fakeTB) Name() string   { return f.name }
func (f *fakeTB) Cleanup(func()) { f.cleanups++ }
func (f *fakeTB) Fatalf(format string, args ...any) {
	f.fatals = append(f.fatals, fmt.Sprintf(format, args...))
}

func TestBackendHolders_OpenRefusesWithoutCallingTheFactory(t *testing.T) { // INT-6, SEC-11 (negative)
	t.Parallel()
	tests := []struct{ name, open string }{
		{"ancestor holds", "Suite/A/sub"},
		{"repeated open by the same test", "Suite/A"},
	}
	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			h := &backendHolders{names: map[string]bool{}}
			if _, ok := h.acquire("Suite/A"); !ok {
				t.Fatal("setup: acquire refused")
			}
			calls := 0
			tb := &fakeTB{name: tc.open}
			got := h.open(tb, func() Backend {
				calls++
				return Backend{Backend: nil, TxAuditor: true}
			})
			if len(tb.fatals) != 1 {
				t.Errorf("Fatalf calls = %d (%q), want 1", len(tb.fatals), tb.fatals)
			}
			if calls != 0 {
				t.Errorf("factory calls = %d, want 0", calls)
			}
			if tb.cleanups != 0 {
				t.Errorf("cleanups registered = %d, want 0", tb.cleanups)
			}
			if diff := cmp.Diff(Backend{}, got); diff != "" {
				t.Errorf("returned Backend (-want +got):\n%s", diff)
			}
		})
	}
}

func TestBackendHolders_HolderOutlivesTheFactoryCleanups(t *testing.T) { // INT-6, SEC-11
	t.Parallel()
	t.Run("cleanup order", func(t *testing.T) {
		t.Parallel()
		h := &backendHolders{names: map[string]bool{}}
		var ran, refused bool
		g := h.guard(func(t *testing.T, _ func() time.Time) Backend {
			t.Helper()
			t.Cleanup(func() {
				ran = true
				_, ok := h.acquire(t.Name())
				refused = !ok
			})
			return Backend{}
		})
		var name string
		t.Run("A", func(t *testing.T) {
			name = t.Name()
			g(t, time.Now)
		})
		if !ran {
			t.Fatal("the factory's cleanup did not run")
		}
		if !refused {
			t.Errorf("%s was already released while the factory's cleanups ran", name)
		}
		if _, ok := h.acquire(name); !ok {
			t.Errorf("%s is still recorded after its test returned", name)
		}
	})
}

func TestNoParallelSubtestUnderABackendHolder(t *testing.T) { // INT-6, SEC-11
	t.Parallel()
	names, err := filepath.Glob("*.go")
	if err != nil {
		t.Fatal(err)
	}
	fset := token.NewFileSet()
	var files []*ast.File
	for _, n := range names {
		// holders.go holds the registry, not scenarios. Its guard calls next(t, clock), which the opener rule would
		// otherwise read as an open, making guard an opener and Run a holder.
		if strings.HasSuffix(n, "_test.go") || n == "holders.go" {
			continue
		}
		f, err := parser.ParseFile(fset, n, nil, parser.SkipObjectResolution)
		if err != nil {
			t.Fatal(err)
		}
		files = append(files, f)
	}
	if len(files) == 0 {
		t.Fatal("no source files found")
	}
	for _, v := range holderViolations(fset, files) {
		t.Errorf("backend holder rule broken: %s", v)
	}
}

func TestHolderViolations_FlagsPlantedSources(t *testing.T) { // INT-6, SEC-11 (negative)
	t.Parallel()
	const header = "package p\ntype scenarios struct{ nb NewBackend }\n"
	tests := []struct {
		name string
		src  string
		want []string
	}{
		{"holder with a parallel subtest", `
func (s scenarios) a(t *testing.T) {
	e := newEnv(t, s.nb)
	_ = e
	t.Run("x", func(t *testing.T) { t.Parallel() })
}`, []string{"a"}},
		{"opens through a scenarios helper", `
func (s scenarios) helper(t *testing.T) *env { return newEnv(t, s.nb) }
func (s scenarios) b(t *testing.T) {
	e := s.helper(t)
	_ = e
	t.Run("x", func(t *testing.T) { t.Parallel() })
}`, []string{"b"}},
		{"parallel under a sequential subtest", `
func (s scenarios) c(t *testing.T) {
	e := newEnv(t, s.nb)
	_ = e
	t.Run("seq", func(t *testing.T) {
		t.Run("x", func(t *testing.T) { t.Parallel() })
	})
}`, []string{"c"}},
		{"holder with only sequential subtests", `
func (s scenarios) d(t *testing.T) {
	t.Parallel()
	e := newEnv(t, s.nb)
	_ = e
	t.Run("x", func(t *testing.T) { _ = 1 })
}`, nil},
		{"parallel subtests that each open", `
func (s scenarios) e(t *testing.T) {
	t.Parallel()
	t.Run("x", func(t *testing.T) {
		t.Parallel()
		e := newEnv(t, s.nb)
		_ = e
	})
}`, nil},
		{"free function taking nb", `
func f(t *testing.T, nb NewBackend) {
	e := newEnv(t, nb)
	_ = e
	t.Run("x", func(t *testing.T) { t.Parallel() })
}`, []string{"f"}},
		{"self parallel after open in a method", `
func (s scenarios) pa(t *testing.T) {
	e := newEnv(t, s.nb)
	t.Parallel()
	_ = e
}`, []string{"pa"}},
		{"self parallel after open in a subtest literal", `
func (s scenarios) pb(t *testing.T) {
	t.Run("x", func(t *testing.T) {
		e := newEnv(t, s.nb)
		t.Parallel()
		_ = e
	})
}`, []string{"pb.func"}},
		{"self parallel before open", `
func (s scenarios) pc(t *testing.T) {
	t.Parallel()
	e := newEnv(t, s.nb)
	_ = e
}`, nil},
		{"direct call of the factory", `
func (s scenarios) o1(t *testing.T, clock func() time.Time) {
	b := s.nb(t, clock)
	_ = b
	t.Run("x", func(t *testing.T) { t.Parallel() })
}`, []string{"o1"}},
		{"factory copied to a variable", `
func (s scenarios) o2(t *testing.T) {
	f := s.nb
	e := newEnv(t, f)
	_ = e
	t.Run("x", func(t *testing.T) { t.Parallel() })
}`, []string{"o2"}},
		{"factory used in a closure", `
func (s scenarios) o3(t *testing.T) {
	open := func() *env { return newEnv(t, s.nb) }
	e := open()
	_ = e
	t.Run("x", func(t *testing.T) { t.Parallel() })
}`, []string{"o3"}},
		{"opens through a method of another type", `
func (e *env) fork() *env { return newEnv(e.t, e.nb) }
func (s scenarios) o4(t *testing.T, e *env) {
	f := e.fork()
	_ = f
	t.Run("x", func(t *testing.T) { t.Parallel() })
}`, []string{"o4"}},
		{"subtest is a method that calls Parallel", `
func (s scenarios) h(t *testing.T) {
	e := newEnv(t, s.nb)
	_ = e
	t.Run("x", s.p)
}
func (s scenarios) p(t *testing.T) { t.Parallel() }`, []string{"h"}},
		{"subtest is a method that stays sequential", `
func (s scenarios) h2(t *testing.T) {
	e := newEnv(t, s.nb)
	_ = e
	t.Run("x", s.q)
}
func (s scenarios) q(t *testing.T) { _ = 1 }`, nil},
		{"helper starts a parallel subtest", `
func helper(t *testing.T, e *env) {
	t.Run("x", func(t *testing.T) { t.Parallel() })
}
func (s scenarios) h3(t *testing.T) {
	e := newEnv(t, s.nb)
	helper(t, e)
}`, []string{"h3"}},
		{"helper two calls away starts a parallel subtest", `
func inner(t *testing.T) { t.Run("x", func(t *testing.T) { t.Parallel() }) }
func outer(t *testing.T) { inner(t) }
func (s scenarios) h4(t *testing.T) {
	e := newEnv(t, s.nb)
	_ = e
	outer(t)
}`, []string{"h4"}},
		{"subtest functions from a table", `
func (s scenarios) h5(t *testing.T, fs []func(*testing.T)) {
	e := newEnv(t, s.nb)
	_ = e
	for _, f := range fs {
		t.Run("x", f)
	}
}`, []string{"h5"}},
		{"open through a table setup, then Parallel", `
func (s scenarios) mk(t *testing.T) *env { return newEnv(t, s.nb) }
func (s scenarios) z(t *testing.T) {
	for _, tc := range []struct{ setup func(*testing.T) *env }{{s.mk}} {
		t.Run("x", func(t *testing.T) {
			e := tc.setup(t)
			t.Parallel()
			_ = e
		})
	}
}`, []string{"z.func"}},
		{"indexed setup (unnamed callee)", `
func (s scenarios) mk(t *testing.T) *env { return newEnv(t, s.nb) }
func (s scenarios) z(t *testing.T) {
	setups := []func(*testing.T) *env{s.mk}
	t.Run("x", func(t *testing.T) {
		e := setups[0](t)
		t.Parallel()
		_ = e
	})
}`, []string{"z.func"}},
		{"parenthesized setup (unnamed callee)", `
func (s scenarios) mk(t *testing.T) *env { return newEnv(t, s.nb) }
func (s scenarios) z(t *testing.T) {
	t.Run("x", func(t *testing.T) {
		e := (s.mk)(t)
		t.Parallel()
		_ = e
	})
}`, []string{"z.func"}},
		{"table field collides with a plain function", `
func (s scenarios) mk(t *testing.T) *env { return newEnv(t, s.nb) }
func setup(t *testing.T) {}
func (s scenarios) z(t *testing.T) {
	for _, tc := range []struct{ setup func(*testing.T) *env }{{s.mk}} {
		t.Run("x", func(t *testing.T) {
			e := tc.setup(t)
			t.Parallel()
			_ = e
		})
	}
}`, []string{"z.func"}},
		{"subtest parameter not named t", `
func (s scenarios) mk(t *testing.T) *env { return newEnv(t, s.nb) }
func (s scenarios) z(t *testing.T) {
	for _, tc := range []struct{ setup func(*testing.T) *env }{{s.mk}} {
		t.Run("x", func(tt *testing.T) {
			e := tc.setup(tt)
			tt.Parallel()
			_ = e
		})
	}
}`, []string{"z.func"}},
		{"open through a method value in a variable", `
func (s scenarios) mk(t *testing.T) *env { return newEnv(t, s.nb) }
func (s scenarios) z2(t *testing.T) {
	open := s.mk
	e := open(t)
	_ = e
	t.Run("x", func(t *testing.T) { t.Parallel() })
}`, []string{"z2"}},
		{"table setup, Parallel first, no subtests", `
func (s scenarios) mk(t *testing.T) *env { return newEnv(t, s.nb) }
func (s scenarios) z(t *testing.T) {
	for _, tc := range []struct{ setup func(*testing.T) *env }{{s.mk}} {
		t.Run("x", func(t *testing.T) {
			t.Parallel()
			e := tc.setup(t)
			_ = e
		})
	}
}`, nil},
		{"named sequential subtest starts a parallel grandchild", `
func (s scenarios) h6(t *testing.T) {
	e := newEnv(t, s.nb)
	_ = e
	t.Run("x", s.q6)
}
func (s scenarios) q6(t *testing.T) {
	t.Run("y", func(t *testing.T) { t.Parallel() })
}`, []string{"h6"}},
		{"table field shares a name with a sequential function", `
func run(t *testing.T) {}
func (s scenarios) h7(t *testing.T, tcs []struct{ run func(*testing.T) }) {
	e := newEnv(t, s.nb)
	_ = e
	for _, tc := range tcs {
		t.Run("x", tc.run)
	}
}`, []string{"h7"}},
		{"holder in a function literal", `
func g(t *testing.T, nb NewBackend) {
	t.Run("holder", func(t *testing.T) {
		e := newEnv(t, nb)
		_ = e
		t.Run("x", func(t *testing.T) { t.Parallel() })
	})
}`, []string{"g.func"}},
	}
	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			fset := token.NewFileSet()
			f, err := parser.ParseFile(fset, "x.go", header+tc.src, parser.SkipObjectResolution)
			if err != nil {
				t.Fatal(err)
			}
			var got []string
			for _, v := range holderViolations(fset, []*ast.File{f}) {
				fields := strings.Fields(v)
				got = append(got, strings.SplitN(fields[len(fields)-1], "@", 2)[0])
			}
			if diff := cmp.Diff(tc.want, got); diff != "" {
				t.Errorf("violations (-want +got):\n%s", diff)
			}
		})
	}
}

// sourceIndex holds what the holder check resolves by name across the parsed files. Names are matched without
// regard to the receiver type, so a method and a function of the same name can collide. A collision can make the
// check stricter (a name is an opener or starter because another declaration of it is) or less strict (a
// declaration that is not one hides another of the same name).
type sourceIndex struct {
	decls   map[string][]*ast.FuncDecl
	runLits map[*ast.FuncLit]bool // function literals passed as the second argument of a .Run(name, fn) call
	// openers are the functions and methods that open a Backend, directly or through another opener.
	openers map[string]bool
	// starters are the functions and methods that start a parallel subtest, directly or through another starter.
	starters map[string]bool
	// tParams are the names the package gives a *testing.T parameter, plus t.
	tParams map[string]bool
}

func newSourceIndex(files []*ast.File) *sourceIndex {
	ix := &sourceIndex{
		decls:    map[string][]*ast.FuncDecl{},
		runLits:  map[*ast.FuncLit]bool{},
		openers:  map[string]bool{},
		starters: map[string]bool{},
		tParams:  map[string]bool{"t": true},
	}
	for _, f := range files {
		ast.Inspect(f, func(n ast.Node) bool {
			switch n := n.(type) {
			case *ast.FuncDecl:
				if n.Body != nil {
					ix.decls[n.Name.Name] = append(ix.decls[n.Name.Name], n)
				}
			case *ast.Field:
				ix.recordTParams(n)
			case *ast.CallExpr:
				if sel, ok := n.Fun.(*ast.SelectorExpr); ok && sel.Sel.Name == "Run" && len(n.Args) == 2 {
					if lit, ok := n.Args[1].(*ast.FuncLit); ok {
						ix.runLits[lit] = true
					}
				}
			}
			return true
		})
	}
	for ix.grow() {
	}
	return ix
}

// recordTParams adds the names of a *testing.T field or parameter to the set of names treated as t.
func (ix *sourceIndex) recordTParams(f *ast.Field) {
	star, ok := f.Type.(*ast.StarExpr)
	if !ok {
		return
	}
	sel, ok := star.X.(*ast.SelectorExpr)
	if !ok || sel.Sel.Name != "T" {
		return
	}
	if x, ok := sel.X.(*ast.Ident); !ok || x.Name != "testing" {
		return
	}
	for _, id := range f.Names {
		ix.tParams[id.Name] = true
	}
}

// grow adds to the opener and starter sets every declaration that qualifies through the current sets, and reports
// whether it added any. The sets only grow, so calling it until it returns false computes the fixpoint.
func (ix *sourceIndex) grow() bool {
	changed := false
	for name, ds := range ix.decls {
		for _, fd := range ds {
			if !ix.openers[name] {
				if _, ok := ix.firstOpen(fd.Body); ok {
					ix.openers[name] = true
					changed = true
				}
			}
			if !ix.starters[name] && ix.startsParallelSubtest(fd.Body) {
				ix.starters[name] = true
				changed = true
			}
		}
	}
	return changed
}

// inspectBody walks root like [ast.Inspect], except that it skips the function literals passed to .Run (they are
// separate test bodies) and the keys of key-value pairs (a composite literal field named nb is not a use of the
// factory).
func (ix *sourceIndex) inspectBody(root ast.Node, fn func(ast.Node) bool) {
	ast.Inspect(root, func(n ast.Node) bool {
		switch n := n.(type) {
		case *ast.FuncLit:
			if ix.runLits[n] {
				return false
			}
		case *ast.KeyValueExpr:
			ix.inspectBody(n.Value, fn)
			return false
		}
		return fn(n)
	})
}

// calleeName returns the name of the function or method a call names. A .Run selector is left out: it is a subtest
// call, handled on its own, not a call of the package's Run.
func calleeName(call *ast.CallExpr) (string, bool) {
	switch f := call.Fun.(type) {
	case *ast.Ident:
		return f.Name, true
	case *ast.SelectorExpr:
		return f.Sel.Name, f.Sel.Name != "Run"
	}
	return "", false
}

// firstOpen returns the position of the first thing in body that opens a Backend: any use of an identifier named nb
// (a bare nb, or the Sel of a .nb selector) or a call of an opener. It looks outside the .Run literals only.
func (ix *sourceIndex) firstOpen(body ast.Node) (token.Pos, bool) {
	var first token.Pos
	ix.inspectBody(body, func(n ast.Node) bool {
		opens := false
		switch n := n.(type) {
		case *ast.Ident:
			opens = n.Name == "nb"
		case *ast.CallExpr:
			name, ok := calleeName(n)
			opens = (ok && ix.openers[name]) || ix.opensThroughValue(n, name, ok)
		}
		if opens && (first == token.NoPos || n.Pos() < first) {
			first = n.Pos()
		}
		return true
	})
	return first, first != token.NoPos
}

// opensThroughValue reports whether call may open a Backend through a function value: it passes a *testing.T
// parameter, it is not a method call on that parameter itself, and its callee resolves to no declaration of the
// same kind (a table field, a variable holding a method value). A selector call resolves only to a method and a
// plain call only to a function, and a callee with no name (setups[i](t), (s.mk)(t)) counts as unresolved. The
// suite's openers all take t, so such a call is treated as an open.
func (ix *sourceIndex) opensThroughValue(call *ast.CallExpr, name string, named bool) bool {
	passesT := false
	for _, a := range call.Args {
		if id, ok := a.(*ast.Ident); ok && ix.tParams[id.Name] {
			passesT = true
		}
	}
	if !passesT {
		return false
	}
	if sel, ok := call.Fun.(*ast.SelectorExpr); ok {
		if x, ok := sel.X.(*ast.Ident); ok && ix.tParams[x.Name] {
			return false
		}
	}
	if !named {
		return true
	}
	_, method := call.Fun.(*ast.SelectorExpr)
	for _, fd := range ix.decls[name] {
		if (fd.Recv != nil) == method {
			return false
		}
	}
	return true
}

// startsParallelSubtest reports whether root, at any depth, runs a subtest that may be parallel or calls a function
// that does. For X.Run(name, arg), a function literal is parallel when it calls Parallel(); a name is looked up among
// the package's functions and methods; anything else, such as a variable from a table, counts as parallel.
func (ix *sourceIndex) startsParallelSubtest(root ast.Node) bool {
	found := false
	ast.Inspect(root, func(n ast.Node) bool {
		call, ok := n.(*ast.CallExpr)
		if !ok || found {
			return !found
		}
		if sel, ok := call.Fun.(*ast.SelectorExpr); ok && sel.Sel.Name == "Run" && len(call.Args) == 2 {
			switch arg := call.Args[1].(type) {
			case *ast.FuncLit:
				found = callsParallel(arg.Body)
			case *ast.Ident:
				found = ix.namedCallsParallel(arg.Name, false) || ix.starters[arg.Name]
			case *ast.SelectorExpr:
				found = ix.namedCallsParallel(arg.Sel.Name, true) || ix.starters[arg.Sel.Name]
			default:
				found = true
			}
		} else if name, ok := calleeName(call); ok && ix.starters[name] {
			found = true
		}
		return !found
	})
	return found
}

// namedCallsParallel reports whether a declaration called name calls Parallel(). An identifier argument resolves only
// to plain functions and a selector argument only to methods (method is true). A name with no declaration of the
// matching kind, such as a table field, counts as parallel.
func (ix *sourceIndex) namedCallsParallel(name string, method bool) bool {
	resolved := false
	for _, fd := range ix.decls[name] {
		if (fd.Recv != nil) != method {
			continue
		}
		resolved = true
		if callsParallel(fd.Body) {
			return true
		}
	}
	return !resolved
}

// callsParallel reports whether body, outside nested function literals, calls <id>.Parallel().
func callsParallel(body *ast.BlockStmt) bool {
	found := false
	ast.Inspect(body, func(n ast.Node) bool {
		switch n := n.(type) {
		case *ast.FuncLit:
			return false
		case *ast.CallExpr:
			if sel, ok := n.Fun.(*ast.SelectorExpr); ok && sel.Sel.Name == "Parallel" && len(n.Args) == 0 {
				if _, ok := sel.X.(*ast.Ident); ok {
					found = true
				}
			}
		}
		return !found
	})
	return found
}

// parallelAfter reports whether body, outside the .Run literals, calls Parallel() at a position after pos.
func (ix *sourceIndex) parallelAfter(body ast.Node, pos token.Pos) bool {
	found := false
	ix.inspectBody(body, func(n ast.Node) bool {
		if call, ok := n.(*ast.CallExpr); ok && call.Pos() > pos {
			if sel, ok := call.Fun.(*ast.SelectorExpr); ok && sel.Sel.Name == "Parallel" && len(call.Args) == 0 {
				found = true
			}
		}
		return !found
	})
	return found
}

// holderViolations reports, as "file:line reason name", each test body that opens a Backend and then breaks rule
// (ii), by starting a parallel subtest at any depth ("parallel-subtest"), or rule (iii), by calling Parallel() after
// the open ("parallel-after-open"). A body is a function declaration, or a function literal passed to .Run. The check
// is syntactic and best-effort: see [sourceIndex] and [sourceIndex.firstOpen].
func holderViolations(fset *token.FileSet, files []*ast.File) []string {
	ix := newSourceIndex(files)
	var out []string
	check := func(body *ast.BlockStmt, pos token.Pos, name string) {
		open, ok := ix.firstOpen(body)
		if !ok {
			return
		}
		switch {
		case ix.startsParallelSubtest(body):
			out = append(out, fmt.Sprintf("%s parallel-subtest %s", fset.Position(pos), name))
		case ix.parallelAfter(body, open):
			out = append(out, fmt.Sprintf("%s parallel-after-open %s", fset.Position(pos), name))
		}
	}
	for _, f := range files {
		for _, d := range f.Decls {
			fd, ok := d.(*ast.FuncDecl)
			if !ok || fd.Body == nil {
				continue
			}
			check(fd.Body, fd.Pos(), fd.Name.Name)
			ast.Inspect(fd.Body, func(n ast.Node) bool {
				if lit, ok := n.(*ast.FuncLit); ok && ix.runLits[lit] {
					check(lit.Body, lit.Pos(), fmt.Sprintf("%s.func@%d", fd.Name.Name, fset.Position(lit.Pos()).Line))
				}
				return true
			})
		}
	}
	return out
}
