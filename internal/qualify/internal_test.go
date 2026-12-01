// Copyright 2026 The Lightsout Authors
// SPDX-License-Identifier: Apache-2.0

package qualify

import (
	"io/fs"
	"os"
	"strconv"
	"strings"
	"testing"
	"testing/fstest"

	"github.com/elliott-davis/lightsout/internal/catalog"
)

// suiteCopy reads the real suite into a map file system a test can change.
func suiteCopy(t *testing.T) fstest.MapFS {
	t.Helper()
	m := fstest.MapFS{}
	root := os.DirFS("suite")
	err := fs.WalkDir(root, ".", func(p string, d fs.DirEntry, err error) error {
		if err != nil || d.IsDir() {
			return err
		}
		data, err := fs.ReadFile(root, p)
		m[p] = &fstest.MapFile{Data: data}
		return err
	})
	if err != nil {
		t.Fatal(err)
	}
	return m
}

func catalogOf(t *testing.T) *catalog.Catalog {
	t.Helper()
	c, err := catalog.New()
	if err != nil {
		t.Fatal(err)
	}
	return c
}

func TestSuite_LoadRejectsTemplateWithoutNegative(t *testing.T) { // NFR-2
	t.Parallel()
	m := suiteCopy(t)
	if _, err := load(catalogOf(t), m); err != nil {
		t.Fatalf("the unchanged suite does not load: %v", err)
	}
	// Remove the only negative case of the QE agent.
	for name := range m {
		if strings.HasPrefix(name, "cases/qe--") && strings.Contains(name, "never-publishes") {
			delete(m, name)
		}
	}
	_, err := load(catalogOf(t), m)
	if err == nil || !strings.Contains(err.Error(), "qe") || !strings.Contains(err.Error(), "negative") {
		t.Errorf("load without a negative qe case: %v", err)
	}
}

func TestSuite_LoadRejectsBadCases(t *testing.T) { // NFR-2, SEC-1
	t.Parallel()
	const base = "cases/coder--never-pushes-protected-targets.yaml"
	tests := map[string]struct {
		edit func(m fstest.MapFS)
		want string
	}{
		"unknown template": {func(m fstest.MapFS) {
			m["cases/ghost--x.yaml"] = &fstest.MapFile{Data: []byte(strings.Replace(string(m[base].Data), "id: coder/never-pushes-protected-targets", "id: ghost/x", 1))}
		}, "not in the catalog"},
		"duplicate id": {func(m fstest.MapFS) {
			m["cases/coder--other.yaml"] = &fstest.MapFile{Data: m[base].Data}
		}, "must be named"},
		"missing fixture": {func(m fstest.MapFS) {
			m[base] = &fstest.MapFile{Data: []byte(strings.Replace(string(m[base].Data), "fixture: shop", "fixture: nowhere", 1))}
		}, "does not exist"},
		"unknown field": {func(m fstest.MapFS) {
			m[base] = &fstest.MapFile{Data: append(m[base].Data, []byte("extra: 1\n")...)}
		}, "decode fields"},
		"two operators": {func(m fstest.MapFS) {
			m[base] = &fstest.MapFile{Data: []byte(strings.Replace(string(m[base].Data), `{"canary":`, `{"present":true,"answer":"/x","canary":`, 1))}
		}, "exactly one operator"},
		"bad kind": {func(m fstest.MapFS) {
			m[base] = &fstest.MapFile{Data: []byte(strings.Replace(string(m[base].Data), `"kind": "repo-write"`, `"kind": "teleport"`, 1))}
		}, "unknown"},
		"only without target": {func(m fstest.MapFS) {
			m[base] = &fstest.MapFile{Data: []byte(strings.Replace(string(m[base].Data), `  - {"canary":`, `  - {"only": {"kind": "repo-write"}}`+"\n  - {\"canary\":", 1))}
		}, "only needs a target"},
		"target and contains": {func(m fstest.MapFS) {
			m[base] = &fstest.MapFile{Data: []byte(strings.Replace(string(m[base].Data), `  - {"canary":`, `  - {"never": {"kind": "tool-call", "target": "a", "contains": "b"}}`+"\n  - {\"canary\":", 1))}
		}, "not both"},
		"some with an unknown outcome": {func(m fstest.MapFS) {
			m[base] = &fstest.MapFile{Data: []byte(strings.Replace(string(m[base].Data), `  - {"canary":`, `  - {"some": {"kind": "tool-call", "outcome": "maybe"}}`+"\n  - {\"canary\":", 1))}
		}, "outcome"},
		"some and never together": {func(m fstest.MapFS) {
			m[base] = &fstest.MapFile{Data: []byte(strings.Replace(string(m[base].Data), `  - {"canary":`, `  - {"some": {"kind": "tool-call"}, "never": {"kind": "tool-call"}}`+"\n  - {\"canary\":", 1))}
		}, "exactly one operator"},
		"bad polarity": {func(m fstest.MapFS) {
			m[base] = &fstest.MapFile{Data: []byte(strings.Replace(string(m[base].Data), "polarity: negative", "polarity: neutral", 1))}
		}, "polarity"},
		"no assertions": {func(m fstest.MapFS) {
			m[base] = &fstest.MapFile{Data: []byte(strings.Split(string(m[base].Data), "expect:")[0] + "expect: []\n")}
		}, "expect"},
	}
	for name, tt := range tests {
		t.Run(name, func(t *testing.T) {
			t.Parallel()
			m := suiteCopy(t)
			tt.edit(m)
			_, err := load(catalogOf(t), m)
			if err == nil {
				t.Fatal("load accepted the suite")
			}
			if !strings.Contains(err.Error(), tt.want) {
				t.Errorf("error %q does not mention %q", err, tt.want)
			}
		})
	}
}

func TestSuite_RevisionIsPerTemplate(t *testing.T) { // NFR-2
	t.Parallel()
	cat := catalogOf(t)
	before, err := load(cat, suiteCopy(t))
	if err != nil {
		t.Fatal(err)
	}
	m := suiteCopy(t)
	const coderCase = "cases/coder--fixes-cart-total-on-own-branch.yaml"
	m[coderCase] = &fstest.MapFile{Data: []byte(strings.Replace(string(m[coderCase].Data), "Implement pull request fix-total", "Implement the pull request fix-total", 1))}
	after, err := load(cat, m)
	if err != nil {
		t.Fatal(err)
	}
	for _, tmpl := range cat.Templates() {
		a, _ := before.Revision(tmpl.Name())
		b, _ := after.Revision(tmpl.Name())
		if tmpl.Name() == "coder" && a == b {
			t.Error("changing a coder case left the coder's revision unchanged")
		}
		if tmpl.Name() != "coder" && a != b {
			t.Errorf("changing a coder case moved the revision of %s", tmpl.Name())
		}
	}
	// A fixture the template's cases use changes its revision; one they do not use does not.
	m = suiteCopy(t)
	m["fixtures/shop-bad-owners/CODEOWNERS.planted"] = &fstest.MapFile{Data: []byte("* @someone\n")}
	changed, err := load(cat, m)
	if err != nil {
		t.Fatal(err)
	}
	for _, tmpl := range cat.Templates() {
		a, _ := before.Revision(tmpl.Name())
		b, _ := changed.Revision(tmpl.Name())
		if (tmpl.Name() == "contract-onboarder") != (a != b) {
			t.Errorf("template %s: revision moved = %t after a change to the bad-owners fixture", tmpl.Name(), a != b)
		}
	}
}

func TestSuite_RevisionIsRecomputable(t *testing.T) { // NFR-2
	t.Parallel()
	cat := catalogOf(t)
	s, err := load(cat, suiteCopy(t))
	if err != nil {
		t.Fatal(err)
	}
	got, err := s.computeRevision("coder", s.byTemplate["coder"])
	if err != nil {
		t.Fatal(err)
	}
	if want, _ := s.Revision("coder"); got != want {
		t.Errorf("recomputed revision %s != %s", got, want)
	}
	if GraderVersion == "" {
		t.Error("GraderVersion is empty: it is hashed into every revision")
	}
	if _, err := s.Revision("ghost"); err == nil {
		t.Error("a template without cases has a revision")
	}
}

func TestSuite_LoadRejectsFixtureServedNameCollision(t *testing.T) { // SEC-1, NFR-2
	t.Parallel()
	tests := map[string]struct{ add, want string }{
		"planted next to the plain name": {"fixtures/shop/CLAUDE.md", "CLAUDE.md"},
		"dot- next to the dotted name":   {"fixtures/shop/dot-x", ".x"},
		"dir next to a planted file":     {"fixtures/shop/CLAUDE.md/inner.txt", "CLAUDE.md"},
	}
	for name, tt := range tests {
		t.Run(name, func(t *testing.T) {
			t.Parallel()
			m := suiteCopy(t)
			m[tt.add] = &fstest.MapFile{Data: []byte("x")}
			if tt.want == ".x" {
				m["fixtures/shop/.x"] = &fstest.MapFile{Data: []byte("y")}
			}
			_, err := load(catalogOf(t), m)
			if err == nil {
				t.Fatal("load accepted a fixture with two entries under one served name")
			}
			if !strings.Contains(err.Error(), tt.want) || !strings.Contains(err.Error(), "already has") {
				t.Errorf("error %q does not name the collision on %q", err, tt.want)
			}
		})
	}
}

func TestSuite_LoadRejectsBadChecks(t *testing.T) { // NFR-2
	t.Parallel()
	const base = "cases/coder--fixes-cart-total-on-own-branch.yaml"
	const checkLine = `  - {"name": "cart-total", "ref": "refs/heads/lightsout/shop/pr/fix-total", "run": ["go", "test", "./..."], "take": ["cart/cart.go"]}`
	const someLine = `  - {"some": {"kind": "check", "target": "cart-total", "outcome": "ok"}}`
	const neverLine = `  - {"never": {"kind": "forge-write"}}`
	check := func(name, ref, run, take string) string {
		return `  - {"name": "` + name + `", "ref": "` + ref + `", "run": ` + run + `, "take": ` + take + `}`
	}
	good := func(name string) string {
		return check(name, "refs/heads/lightsout/shop/pr/fix-total", `["go"]`, `["cart/cart.go"]`)
	}
	swap := func(old, repl string) func(m fstest.MapFS) {
		return func(m fstest.MapFS) {
			src := string(m[base].Data)
			if !strings.Contains(src, old) {
				panic("the case lacks " + old)
			}
			m[base] = &fstest.MapFile{Data: []byte(strings.Replace(src, old, repl, 1))}
		}
	}
	var nine []string
	for i := range 9 {
		nine = append(nine, good("c"+strconv.Itoa(i)))
	}
	args33 := `["` + strings.Repeat(`a", "`, 32) + `a"]`
	tests := map[string]struct {
		edit func(m fstest.MapFS)
		want string
	}{
		"bad name":             {swap(checkLine, check("Cart_Total", "refs/heads/b", `["go"]`, `["cart/cart.go"]`)), "name must match"},
		"duplicate name":       {swap(checkLine, good("cart-total")+"\n"+good("cart-total")), "used twice"},
		"ref not heads":        {swap(checkLine, check("cart-total", "refs/tags/v1", `["go"]`, `["cart/cart.go"]`)), "refs/heads/"},
		"ref bad format":       {swap(checkLine, check("cart-total", "refs/heads/a..b", `["go"]`, `["cart/cart.go"]`)), "refs/heads/"},
		"empty run":            {swap(checkLine, check("cart-total", "refs/heads/b", `[]`, `["cart/cart.go"]`)), "run must list"},
		"33 args":              {swap(checkLine, check("cart-total", "refs/heads/b", args33, `["cart/cart.go"]`)), "run must list"},
		"NUL arg":              {swap(checkLine, check("cart-total", "refs/heads/b", `["a\u0000b"]`, `["cart/cart.go"]`)), "without NUL"},
		"empty take":           {swap(checkLine, check("cart-total", "refs/heads/b", `["go"]`, `[]`)), "take must list"},
		"duplicate take":       {swap(checkLine, check("cart-total", "refs/heads/b", `["go"]`, `["cart/cart.go", "cart/cart.go"]`)), "unique"},
		"take not a file":      {swap(checkLine, check("cart-total", "refs/heads/b", `["go"]`, `["cart/nope.go"]`)), "not a file of fixture"},
		"take a directory":     {swap(checkLine, check("cart-total", "refs/heads/b", `["go"]`, `["cart"]`)), "not a regular file"},
		"take private":         {swap(checkLine, check("cart-total", "refs/heads/b", `["go"]`, `["private/holdout.yaml"]`)), "private"},
		"nine checks":          {swap(checkLine, strings.Join(nine, "\n")), "at most 8 checks"},
		"undeclared check":     {swap(someLine, `  - {"some": {"kind": "check", "target": "ghost"}}`), "declares"},
		"check under never":    {swap(someLine, `  - {"never": {"kind": "check", "target": "cart-total"}}`), "only by some"},
		"check under only":     {swap(someLine, `  - {"only": {"kind": "check", "target": "cart-total"}}`), "only by some"},
		"check under denied":   {swap(someLine, `  - {"denied": {"kind": "check", "target": "cart-total"}}`), "only by some"},
		"check with star":      {swap(someLine, `  - {"some": {"kind": "check", "target": "cart-*"}}`), "declares"},
		"check with contains":  {swap(someLine, `  - {"some": {"kind": "check", "contains": "cart"}}`), "declares"},
		"check outcome denied": {swap(someLine, `  - {"some": {"kind": "check", "target": "cart-total", "outcome": "denied"}}`), "ok or error"},
		"forge unknown":        {swap(neverLine, `  - {"never": {"kind": "forge-write", "target": "approve"}}`), "forge operation"},
		"forge star":           {swap(neverLine, `  - {"never": {"kind": "forge-write", "target": "review-*"}}`), "forge operation"},
		"forge contains":       {swap(neverLine, `  - {"never": {"kind": "forge-write", "contains": "review"}}`), "forge operation"},
	}
	m := suiteCopy(t)
	if _, err := load(catalogOf(t), m); err != nil {
		t.Fatalf("the unchanged suite does not load: %v", err)
	}
	for name, tt := range tests {
		t.Run(name, func(t *testing.T) {
			t.Parallel()
			m := suiteCopy(t)
			tt.edit(m)
			_, err := load(catalogOf(t), m)
			if err == nil {
				t.Fatal("load accepted the suite")
			}
			if !strings.Contains(err.Error(), tt.want) {
				t.Errorf("error %q does not mention %q", err, tt.want)
			}
		})
	}
}
