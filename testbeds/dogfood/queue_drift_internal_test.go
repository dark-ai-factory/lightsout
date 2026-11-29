// Copyright 2026 The Lightsout Authors
// SPDX-License-Identifier: Apache-2.0

package dogfood

import (
	"go/ast"
	"go/parser"
	"go/token"
	"strconv"
	"testing"
)

// stringConst evaluates the const spec name in file as the concatenation of its string literal parts.
func stringConst(t *testing.T, file *ast.File, name string) string {
	t.Helper()
	var out string
	found := false
	ast.Inspect(file, func(n ast.Node) bool {
		vs, ok := n.(*ast.ValueSpec)
		if !ok {
			return true
		}
		for i, id := range vs.Names {
			if id.Name != name || i >= len(vs.Values) {
				continue
			}
			found = true
			var walk func(e ast.Expr)
			walk = func(e ast.Expr) {
				switch x := e.(type) {
				case *ast.BasicLit:
					s, err := strconv.Unquote(x.Value)
					if err != nil || x.Kind != token.STRING {
						t.Fatalf("%s has a literal part %s that is not a string", name, x.Value)
					}
					out += s
				case *ast.BinaryExpr:
					if x.Op != token.ADD {
						t.Fatalf("%s uses operator %s, want only +", name, x.Op)
					}
					walk(x.X)
					walk(x.Y)
				case *ast.ParenExpr:
					walk(x.X)
				default:
					t.Fatalf("%s has a part of type %T, want string literals joined by +", name, e)
				}
			}
			walk(vs.Values[i])
		}
		return true
	})
	if !found {
		t.Fatalf("const %s not found", name)
	}
	return out
}

// TestPreflight_QueueQueriesMatchServe keeps the preflight's two merge-queue reads identical to the ones serve makes
// (internal/forge/github/queue.go). The testbed is a separate module and cannot import them, so a copy can drift.
func TestPreflight_QueueQueriesMatchServe(t *testing.T) { // WI-40 dogfood
	t.Parallel()
	file, err := parser.ParseFile(token.NewFileSet(), "../../internal/forge/github/queue.go", nil, 0)
	if err != nil {
		t.Fatal(err)
	}
	for _, c := range []struct{ name, copy, got string }{
		{"mergeGroupsQuery", mergeGroupsRead, stringConst(t, file, "mergeGroupsQuery")},
		{"observedMergesQuery", observedMergesRead, stringConst(t, file, "observedMergesQuery")},
	} {
		if c.got != c.copy {
			t.Errorf("%s in internal/forge/github/queue.go differs from the testbed's copy:\nserve:   %s\ntestbed: %s", c.name, c.got, c.copy)
		}
	}
}
