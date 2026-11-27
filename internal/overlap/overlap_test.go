// Copyright 2026 The Lightsout Authors
// SPDX-License-Identifier: Apache-2.0

package overlap_test

import (
	"errors"
	"fmt"
	"strings"
	"testing"

	"github.com/google/go-cmp/cmp"

	"github.com/elliott-davis/lightsout/internal/overlap"
)

func fp(t *testing.T, change string, paths ...string) overlap.Footprint {
	t.Helper()
	var cs []overlap.Change
	for _, p := range paths {
		cs = append(cs, overlap.Change{Path: p})
	}
	f, err := overlap.Classify(change, "feature-"+change, cs, nil, nil)
	if err != nil {
		t.Fatalf("Classify: %v", err)
	}
	return f
}

func TestOverlap_SharedHandWrittenFile(t *testing.T) { // PIP-10
	t.Parallel()
	a := fp(t, "a", "svc/api/handler.go", "svc/api/other.go")
	b := fp(t, "b", "svc/api/handler.go", "docs/readme.md")
	c := overlap.Overlap(a, b)
	if diff := cmp.Diff([]string{"svc/api/handler.go"}, c.Files); diff != "" || !c.Any() {
		t.Errorf("Files (-want +got):\n%s\nAny = %v", diff, c.Any())
	}
	if c2 := overlap.Overlap(b, a); !c2.Any() {
		t.Error("overlap is not symmetric")
	}
	// A case, Unicode normalization or trailing-dot variant of the name is the same file.
	for _, variant := range []string{"SVC/API/Handler.go", "svc/api/handler.go.", "svc/a\u200bpi/handler.go", "svc/api/handler\u0301.go"} {
		d := fp(t, "d", variant)
		if got := overlap.Overlap(a, d); !got.Any() {
			t.Errorf("%q does not collide with svc/api/handler.go", variant)
		}
	}
	if overlap.Overlap(a, fp(t, "e", "svc/api/handler.gx")).Any() {
		t.Error("distinct files collide")
	}
}

func TestOverlap_SameChangeNeverOverlaps(t *testing.T) { // PIP-10
	t.Parallel()
	a := fp(t, "a", "x.go", "go.mod")
	if overlap.Overlap(a, a).Any() {
		t.Error("a change overlaps itself")
	}
	b := a
	b.Feature = "other-feature"
	if overlap.Overlap(a, b).Any() {
		t.Error("a change overlaps its own other footprint")
	}
	// Two changes of one feature are two changes.
	c := fp(t, "c", "x.go")
	c.Feature = a.Feature
	if !overlap.Overlap(a, c).Any() {
		t.Error("two changes of one feature that share a file do not overlap")
	}
}

func TestOverlap_RenameOverlapsOldPath(t *testing.T) { // PIP-10
	t.Parallel()
	renamed, err := overlap.Classify("r", "f", []overlap.Change{{Path: "new/place.go", PreviousPath: "old/place.go"}}, nil, nil)
	if err != nil {
		t.Fatal(err)
	}
	if diff := cmp.Diff([]string{"new/place.go", "old/place.go"}, renamed.Files); diff != "" {
		t.Errorf("Files (-want +got):\n%s", diff)
	}
	if c := overlap.Overlap(renamed, fp(t, "e", "old/place.go")); !c.Any() {
		t.Error("an edit of the old path does not overlap the rename")
	}
	if c := overlap.Overlap(renamed, fp(t, "e", "new/place.go")); !c.Any() {
		t.Error("an edit of the new path does not overlap the rename")
	}
	// Two renames of one file overlap on the file they both leave.
	other, _ := overlap.Classify("s", "f", []overlap.Change{{Path: "else/place.go", PreviousPath: "old/place.go"}}, nil, nil)
	if !overlap.Overlap(renamed, other).Any() {
		t.Error("two renames of the same source do not overlap")
	}
}

func TestOverlap_RootLockfileOverlapsEverything(t *testing.T) { // PIP-10
	t.Parallel()
	for _, name := range []string{
		"go.mod", "go.sum", "go.work", "go.work.sum", "package.json", "package-lock.json", "npm-shrinkwrap.json", "yarn.lock",
		"pnpm-lock.yaml", "Cargo.toml", "Cargo.lock", "Gemfile", "Gemfile.lock", "poetry.lock", "Pipfile.lock", "composer.json", "composer.lock",
		"gradle.lockfile", "requirements.txt", "requirements-dev.txt",
	} {
		root := fp(t, "root", name)
		if !root.Global {
			t.Errorf("%s at the root is not global", name)
		}
		c := overlap.Overlap(root, fp(t, "x", "some/deep/file.go"))
		if !c.Global || !c.Any() {
			t.Errorf("%s at the root does not overlap an unrelated file: %+v", name, c)
		}
		if !overlap.Overlap(fp(t, "x", "some/deep/file.go"), root).Global {
			t.Errorf("%s: overlap is not symmetric", name)
		}
	}
	if fp(t, "x", "requirements.md", "my-requirements.txt").Global {
		t.Error("a file that merely looks like a requirements file is global")
	}
}

func TestOverlap_BuildAndPythonManifestsAreDependencyFiles(t *testing.T) { // PIP-10
	t.Parallel()
	for _, name := range []string{
		"pom.xml", "build.gradle", "build.gradle.kts", "settings.gradle", "settings.gradle.kts", "pyproject.toml", "Pipfile",
		"setup.py", "setup.cfg", "uv.lock", "bun.lock", "bun.lockb",
	} {
		t.Run(name, func(t *testing.T) {
			t.Parallel()
			if root := fp(t, "root", name); !root.Global {
				t.Errorf("%s at the root is not global", name)
			}
			nested := fp(t, "nested", "services/billing/"+name)
			if nested.Global || len(nested.Scopes) != 1 || nested.Scopes[0] != "services/billing" {
				t.Errorf("%s nested footprint = %+v, want the scope services/billing", name, nested)
			}
		})
	}
}

func TestOverlap_NestedManifestScopedToItsModule(t *testing.T) { // PIP-10
	t.Parallel()
	mod := fp(t, "mod", "services/billing/go.mod")
	if mod.Global || len(mod.Scopes) != 1 || mod.Scopes[0] != "services/billing" {
		t.Fatalf("footprint = %+v", mod)
	}
	for path, want := range map[string]bool{
		"services/billing/internal/x.go": true,
		"services/billing/main.go":       true,
		"SERVICES/Billing/main.go":       true,
		"services/billing2/main.go":      false,
		"services/users/main.go":         false,
		"services/main.go":               false,
		"main.go":                        false,
	} {
		c := overlap.Overlap(mod, fp(t, "o", path))
		if c.Any() != want {
			t.Errorf("%s: overlap = %+v, want %v", path, c, want)
		}
		if want && len(c.Scopes) == 0 {
			t.Errorf("%s: no scope reported", path)
		}
	}
	// Two manifests of one module overlap on the scope; sibling modules do not.
	if c := overlap.Overlap(mod, fp(t, "o", "services/billing/go.sum")); !c.Any() {
		t.Error("two lock files of one module do not overlap")
	}
	if overlap.Overlap(mod, fp(t, "o", "services/users/go.mod")).Any() {
		t.Error("sibling modules overlap")
	}
	// A manifest higher up covers the module below it.
	if c := overlap.Overlap(mod, fp(t, "o", "services/package.json")); !c.Any() {
		t.Error("a manifest above a module does not cover it")
	}
}

func TestOverlap_GeneratedWithoutEvidenceIsHandWritten(t *testing.T) { // PIP-10
	t.Parallel()
	// Nothing says the file is generated, however it is named.
	a, err := overlap.Classify("a", "f", []overlap.Change{{Path: "gen/api.pb.go"}, {Path: "zz_generated.deepcopy.go"}}, nil, nil)
	if err != nil {
		t.Fatal(err)
	}
	if len(a.Generated) != 0 || len(a.Files) != 2 {
		t.Fatalf("footprint = %+v", a)
	}
	if !overlap.Overlap(a, fp(t, "b", "gen/api.pb.go")).Any() {
		t.Error("a path with no generated evidence is not compared as hand-written")
	}
	// A generated function that says false for it is the same.
	b, _ := overlap.Classify("b", "f", []overlap.Change{{Path: "gen/api.pb.go"}}, func(string) bool { return false }, nil)
	if len(b.Generated) != 0 {
		t.Error("a false generated function made a generated file")
	}
}

func TestOverlap_GeneratedWithEvidenceRidesWithSource(t *testing.T) { // PIP-10
	t.Parallel()
	isGen := func(p string) bool { return strings.HasSuffix(p, ".pb.go") }
	a, err := overlap.Classify("a", "f", []overlap.Change{{Path: "api/service.proto"}, {Path: "api/service.pb.go"}}, isGen, nil)
	if err != nil {
		t.Fatal(err)
	}
	b, _ := overlap.Classify("b", "f", []overlap.Change{{Path: "api/service.pb.go"}}, isGen, nil)
	if diff := cmp.Diff([]string{"api/service.pb.go"}, a.Generated); diff != "" || len(a.Files) != 1 {
		t.Fatalf("footprint = %+v", a)
	}
	if overlap.Overlap(a, b).Any() {
		t.Error("two changes that regenerate the same file overlap on the generated file alone")
	}
	// Their sources do overlap.
	c, _ := overlap.Classify("c", "f", []overlap.Change{{Path: "api/service.proto"}, {Path: "api/service.pb.go"}}, isGen, nil)
	if got := overlap.Overlap(a, c); !got.Any() || len(got.Files) != 1 || got.Files[0] != "api/service.proto" {
		t.Errorf("conflict = %+v, want the source", got)
	}
	// A generated file does not cover a dependency scope as a file either.
	m, _ := overlap.Classify("m", "f", []overlap.Change{{Path: "api/go.mod"}}, nil, nil)
	if overlap.Overlap(m, b).Any() {
		t.Error("a scope is covered by a generated file")
	}
}

func TestOverlap_DeclaredNonSwitchablePathsCaseFolded(t *testing.T) { // PIP-10
	t.Parallel()
	decl, err := overlap.Classify("d", "f", []overlap.Change{{Path: "docs/x.md"}}, nil, []string{"db/migrations/**", "ops/*.yaml"})
	if err != nil {
		t.Fatal(err)
	}
	for path, want := range map[string]bool{
		"db/migrations/001_init.sql":    true,
		"DB/Migrations/002.sql":         true,
		"db/migrations/deep/er/003.sql": true,
		"ops/deploy.yaml":               true,
		"OPS/Deploy.YAML":               true,
		"ops/sub/deploy.yaml":           false,
		"db/queries/001.sql":            false,
	} {
		o := fp(t, "o", path)
		for _, c := range []overlap.Conflict{overlap.Overlap(decl, o), overlap.Overlap(o, decl)} {
			if c.Any() != want {
				t.Errorf("%s: %+v, want overlap %v", path, c, want)
			}
		}
	}
	if _, err = overlap.Classify("d", "f", nil, nil, []string{"/abs", "a/[x]"}); !errors.Is(err, overlap.ErrInvalid) {
		t.Errorf("an invalid pattern: %v", err)
	}
	many := make([]string, overlap.MaxDeclared+1)
	for i := range many {
		many[i] = fmt.Sprintf("p%d/**", i)
	}
	if _, err = overlap.Classify("d", "f", nil, nil, many); !errors.Is(err, overlap.ErrInvalid) {
		t.Errorf("too many patterns: %v", err)
	}
}

func TestOverlap_DeclaredPatternVsPattern(t *testing.T) { // PIP-10
	t.Parallel()
	mk := func(change string, patterns ...string) overlap.Footprint {
		f, err := overlap.Classify(change, "f", nil, nil, patterns)
		if err != nil {
			t.Fatal(err)
		}
		return f
	}
	tests := []struct {
		name string
		a, b []string
		want bool
	}{
		{"nested trees", []string{"svc/**"}, []string{"svc/db/**"}, true},
		{"same tree", []string{"svc/db/**"}, []string{"svc/db/**"}, true},
		{"sibling trees", []string{"svc/api/**"}, []string{"svc/db/**"}, false},
		{"a literal inside a tree", []string{"svc/db/**"}, []string{"svc/db/schema.sql"}, true},
		{"folded", []string{"SVC/db/**"}, []string{"svc/DB/x/**"}, true},
		{"a wildcard first segment reaches everything", []string{"**/migrations/*.sql"}, []string{"svc/db/**"}, true},
		{"a glob segment stops the prefix", []string{"svc/a*/x"}, []string{"svc/b/x"}, true},
		{"different roots", []string{"svc/**"}, []string{"lib/**"}, false},
		{"a longer literal against a shorter one", []string{"svc/db/schema.sql"}, []string{"svc/db/data.sql"}, false},
	}
	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			a, b := mk("a", tc.a...), mk("b", tc.b...)
			if got := overlap.Overlap(a, b); got.Any() != tc.want || got.Any() != overlap.Overlap(b, a).Any() {
				t.Errorf("Overlap = %+v, want %v", got, tc.want)
			}
		})
	}
}

func TestOverlap_DisjointFilesDoNotOverlap(t *testing.T) { // PIP-10
	t.Parallel()
	a := fp(t, "a", "svc/a/x.go", "svc/a/y.go", "svc/a/go.mod")
	b := fp(t, "b", "svc/b/x.go", "svc/b/go.mod", "README.md")
	if c := overlap.Overlap(a, b); c.Any() {
		t.Errorf("disjoint changes overlap: %+v", c)
	}
	var zero overlap.Conflict
	if zero.Any() {
		t.Error("the zero conflict is an overlap")
	}
}

func TestOverlap_TooManyFilesFailsClosed(t *testing.T) {
	t.Parallel()
	var cs []overlap.Change
	for i := range overlap.MaxFiles + 1 {
		cs = append(cs, overlap.Change{Path: fmt.Sprintf("bulk/f%05d.go", i)})
	}
	big, err := overlap.Classify("big", "f", cs, nil, nil)
	if err != nil {
		t.Fatal(err)
	}
	if !big.Global || len(big.Files) != 0 {
		t.Fatalf("footprint: global %v, %d files", big.Global, len(big.Files))
	}
	if c := overlap.Overlap(big, fp(t, "x", "unrelated.go")); !c.Global {
		t.Error("a change of too many files does not overlap")
	}
	// Exactly the limit is listed.
	ok, err := overlap.Classify("ok", "f", cs[:overlap.MaxFiles], nil, nil)
	if err != nil || ok.Global || len(ok.Files) != overlap.MaxFiles {
		t.Errorf("at the limit: global %v, %d files, %v", ok.Global, len(ok.Files), err)
	}
	// Renames count both sides toward the limit.
	var renames []overlap.Change
	for i := range overlap.MaxFiles/2 + 1 {
		renames = append(renames, overlap.Change{Path: fmt.Sprintf("new/f%05d.go", i), PreviousPath: fmt.Sprintf("old/f%05d.go", i)})
	}
	if r, _ := overlap.Classify("r", "f", renames, nil, nil); !r.Global {
		t.Error("renames did not count on both sides")
	}
}

func TestClassify_InvalidPathsAreErrors(t *testing.T) { // SEC-1
	t.Parallel()
	for _, bad := range []string{"", "/abs/path", "a/../b", "a//b", "a/./b", "nul\x00byte", "bad\xffutf8", strings.Repeat("a/", 300) + "x", strings.Repeat("x", 300)} {
		if _, err := overlap.Classify("c", "f", []overlap.Change{{Path: bad}}, nil, nil); !errors.Is(err, overlap.ErrInvalid) {
			t.Errorf("Path %q: %v", bad, err)
		}
		if _, err := overlap.Classify("c", "f", []overlap.Change{{Path: "ok.go", PreviousPath: bad}}, nil, nil); bad != "" && !errors.Is(err, overlap.ErrInvalid) {
			t.Errorf("PreviousPath %q: %v", bad, err)
		}
	}
}

func TestOverlap_DeclaredPatternFoldsLikeFiles(t *testing.T) { // PIP-10
	t.Parallel()
	decl, err := overlap.Classify("d", "f", nil, nil, []string{"migrations./**", "Db/Data./**", "api/Proto/**", "schema/donnees/**", "db/strasse/**"})
	if err != nil {
		t.Fatal(err)
	}
	for _, file := range []string{
		"migrations./x.sql", "migrations/x.sql", "db/data/a.sql", "DB/Data./a.sql", "db/d\u200bata/a.sql",
		"api/proto/x.proto", "schema/données/a.sql", "schema/donne\u0301es/a.sql", "db/Straße/a.sql", "db/STRASSE/a.sql",
	} {
		o := fp(t, "o", file)
		for _, c := range []overlap.Conflict{overlap.Overlap(decl, o), overlap.Overlap(o, decl)} {
			if !c.Any() {
				t.Errorf("declared patterns do not cover the file %q: %+v", file, c)
			}
		}
	}
	if overlap.Overlap(decl, fp(t, "o", "migrationz/x.sql")).Any() {
		t.Error("a pattern covers an unrelated file")
	}
	// Non-ASCII declared patterns are rejected up front rather than failing open later.
	for _, bad := range []string{"schema/données/**", "db/Straße/**"} {
		if _, err = overlap.Classify("d", "f", nil, nil, []string{bad}); !errors.Is(err, overlap.ErrInvalid) {
			t.Errorf("non-ASCII pattern %q: err = %v, want ErrInvalid", bad, err)
		}
	}
}

func TestOverlap_DependencyFileCaseInsensitive(t *testing.T) { // PIP-10
	t.Parallel()
	for _, name := range []string{"GO.MOD", "Go.Sum", "Package.JSON", "REQUIREMENTS.TXT", "Requirements-Dev.txt", "go.mod."} {
		mod := fp(t, "mod", "services/billing/"+name)
		if len(mod.Scopes) != 1 || mod.Scopes[0] != "services/billing" {
			t.Errorf("%s: footprint = %+v, want a dependency scope", name, mod)
			continue
		}
		if c := overlap.Overlap(mod, fp(t, "o", "services/billing/main.go")); !c.Any() || len(c.Scopes) == 0 {
			t.Errorf("%s does not cover services/billing/main.go: %+v", name, c)
		}
		if !fp(t, "root", name).Global {
			t.Errorf("%s at the root is not global", name)
		}
	}
}

func TestOverlap_ScopeAgainstDeclared(t *testing.T) { // PIP-10
	t.Parallel()
	mod := fp(t, "mod", "services/go.mod")
	decl, err := overlap.Classify("d", "f", nil, nil, []string{"services/billing/**"})
	if err != nil {
		t.Fatal(err)
	}
	for _, c := range []overlap.Conflict{overlap.Overlap(mod, decl), overlap.Overlap(decl, mod)} {
		if !c.Any() || len(c.Scopes) != 1 || c.Scopes[0] != "services" {
			t.Errorf("a manifest above a declared tree does not overlap it: %+v", c)
		}
	}
	// A scope below the declared tree, and a pattern with no literal prefix.
	below := fp(t, "below", "services/billing/api/go.mod")
	if !overlap.Overlap(below, decl).Any() {
		t.Error("a manifest inside a declared tree does not overlap it")
	}
	wild, _ := overlap.Classify("w", "f", nil, nil, []string{"**/schema.sql"})
	if !overlap.Overlap(mod, wild).Any() {
		t.Error("a manifest does not overlap a pattern that can reach anywhere")
	}
	other, _ := overlap.Classify("o", "f", nil, nil, []string{"libs/**"})
	if overlap.Overlap(mod, other).Any() {
		t.Error("a manifest overlaps a pattern in a sibling tree")
	}
}

func TestClassify_GlobalClearsScopes(t *testing.T) { // PIP-10
	t.Parallel()
	cs := []overlap.Change{{Path: "services/billing/go.mod"}}
	for i := range overlap.MaxFiles + 1 {
		cs = append(cs, overlap.Change{Path: fmt.Sprintf("bulk/f%05d.go", i)})
	}
	big, err := overlap.Classify("big", "f", cs, nil, nil)
	if err != nil {
		t.Fatal(err)
	}
	if !big.Global || len(big.Scopes) != 0 || len(big.Files) != 0 {
		t.Errorf("footprint: global %v, scopes %v, %d files", big.Global, big.Scopes, len(big.Files))
	}
}

func TestOverlap_NameFoldingToNothingFailsClosed(t *testing.T) { // PIP-10
	t.Parallel()
	// A segment of invisible characters folds to nothing: it is not told apart from any other name.
	hidden := fp(t, "h", "a/\u200b\u200b/x.go")
	if !overlap.Overlap(hidden, fp(t, "o", "z/y.go")).Any() {
		t.Error("a name that folds to nothing overlaps nothing")
	}
	decl, err := overlap.Classify("d", "f", nil, nil, []string{"a/.../x.go"})
	if err != nil {
		t.Fatal(err)
	}
	if !overlap.Overlap(decl, fp(t, "o", "z/y.go")).Any() {
		t.Error("a pattern with a segment that folds to nothing overlaps nothing")
	}
	// A valid path whose folded segment outgrows NAME_MAX fails closed against declared patterns too.
	expanded := fp(t, "e", strings.Repeat("\u0587", 127))
	star, err := overlap.Classify("s", "f", nil, nil, []string{"**"})
	if err != nil {
		t.Fatal(err)
	}
	for _, c := range []overlap.Conflict{overlap.Overlap(star, expanded), overlap.Overlap(expanded, star)} {
		if !c.Any() {
			t.Errorf("a path whose folded key exceeds the segment limit failed open: %+v", c)
		}
	}
}
