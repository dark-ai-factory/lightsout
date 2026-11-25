// Copyright 2026 The Lightsout Authors
// SPDX-License-Identifier: Apache-2.0

package contract

import (
	"errors"
	"fmt"
	"runtime"
	"slices"
	"strings"
	"testing"

	"github.com/google/go-cmp/cmp"
)

// fixClassYAML renders one fix class list item. The lists are flow sequences of the given items.
func fixClassYAML(name, boundaries, operations, fields string) string {
	return "    - name: " + name + "\n      boundaries: [" + boundaries + "]\n      operations: [" + operations + "]\n      fields: [" + fields + "]\n"
}

func unflaggedYAML(classes ...string) string {
	if len(classes) == 0 {
		return "fixes:\n  unflagged: []\n"
	}
	return "fixes:\n  unflagged:\n" + strings.Join(classes, "")
}

const requireSwitchYAML = "fixes:\n  requireSwitch: true\n"

func TestValidate_FixClassShape(t *testing.T) { // INT-17
	t.Parallel()
	p := newParser(t)
	ok := fixClassYAML("rounding", "billing.invoice", "update", "total")
	many := func(n int) string {
		items := make([]string, n)
		for i := range items {
			items[i] = "b" + strings.Repeat("x", i%3) + string(rune('a'+i%26)) + string(rune('a'+i/26))
		}
		return strings.Join(items, ", ")
	}
	tests := []struct {
		name  string
		yaml  string
		field string // "" when the contract must parse
	}{
		{"valid class", unflaggedYAML(ok), ""},
		{"empty list", unflaggedYAML(), ""},
		{"unknown member", "fixes:\n  other: true\n", "/fixes/other"},
		{"unknown class member", "fixes:\n  unflagged:\n    - {name: a, boundaries: [b], operations: [o], fields: [f], extra: 1}\n", "/fixes/unflagged/0/extra"},
		{"missing fields", "fixes:\n  unflagged:\n    - {name: a, boundaries: [b], operations: [o]}\n", "/fixes/unflagged/0"},
		{"bad name", unflaggedYAML(fixClassYAML("Upper", "b", "o", "f")), "/fixes/unflagged/0/name"},
		{"empty boundaries", unflaggedYAML(fixClassYAML("a", "", "o", "f")), "/fixes/unflagged/0/boundaries"},
		{"bad boundary", unflaggedYAML(fixClassYAML("a", "'Bad Boundary'", "o", "f")), "/fixes/unflagged/0/boundaries/0"},
		{"duplicate boundary", unflaggedYAML(fixClassYAML("a", "b, b", "o", "f")), "/fixes/unflagged/0/boundaries"},
		{"too many boundaries", unflaggedYAML(fixClassYAML("a", many(65), "o", "f")), "/fixes/unflagged/0/boundaries"},
		{"empty operation", unflaggedYAML(fixClassYAML("a", "b", "''", "f")), "/fixes/unflagged/0/operations/0"},
		{"non-ascii field", unflaggedYAML(fixClassYAML("a", "b", "o", "'café'")), "/fixes/unflagged/0/fields/0"},
		{"requireSwitch not a bool", "fixes:\n  requireSwitch: 'yes'\n", "/fixes/requireSwitch"},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			t.Parallel()
			if tt.field == "" {
				if _, err := p.Parse("", []byte(head+writableAll+tt.yaml)); err != nil {
					t.Fatalf("Parse: %v", err)
				}
				return
			}
			ps := problemsOf(t, p, head+writableAll+tt.yaml)
			code := CodeSchema
			if strings.Contains(tt.name, "unknown") {
				code = CodeUnknownField
			}
			if !hasProblem(ps, code, tt.field) {
				t.Errorf("problems = %v, want a %s problem at %s", ps, code, tt.field)
			}
		})
	}
	t.Run("too many classes", func(t *testing.T) {
		t.Parallel()
		classes := make([]string, 33)
		for i := range classes {
			classes[i] = fixClassYAML("c"+string(rune('a'+i%26))+string(rune('a'+i/26)), "b", "o", "f")
		}
		ps := problemsOf(t, p, head+writableAll+unflaggedYAML(classes...))
		if !hasProblem(ps, CodeSchema, "/fixes/unflagged") {
			t.Errorf("problems = %v, want a schema problem at /fixes/unflagged", ps)
		}
	})
}

func TestValidate_RequireSwitchOnlyTurnsOn(t *testing.T) { // INT-10, CON-12
	t.Parallel()
	tests := []struct {
		name      string
		contracts []tc
		wantCode  Code
		wantFile  string
		wantField string
	}{
		{"false under true", []tc{{"", writableAll + requireSwitchYAML}, {"svc", "fixes:\n  requireSwitch: false\n"}}, CodeLoosening, "svc/.factory.yaml", "/fixes/requireSwitch"},
		{"true under false", []tc{{"", writableAll + "fixes:\n  requireSwitch: false\n"}, {"svc", requireSwitchYAML}}, "", "", ""},
		{"true under silent", []tc{{"", writableAll}, {"svc", requireSwitchYAML}}, "", "", ""},
		{
			"unflagged under true",
			[]tc{{"", writableAll + requireSwitchYAML}, {"svc", unflaggedYAML(fixClassYAML("a", "b", "o", "f"))}},
			CodeLoosening, "svc/.factory.yaml", "/fixes/unflagged",
		},
		{
			"unflagged and requireSwitch in one contract",
			[]tc{{"", writableAll + "fixes:\n  requireSwitch: true\n  unflagged:\n" + fixClassYAML("a", "b", "o", "f")}},
			CodeConflict, ".factory.yaml", "/fixes/unflagged",
		},
		{
			"duplicate class names",
			[]tc{{"", writableAll + unflaggedYAML(fixClassYAML("a", "b", "o", "f"), fixClassYAML("a", "c", "o", "f"))}},
			CodeConflict, ".factory.yaml", "/fixes/unflagged/1",
		},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			t.Parallel()
			p, err := compileSet(t, tt.contracts...)
			if tt.wantCode == "" {
				if err != nil {
					t.Fatalf("Compile: %v", err)
				}
				// The child's requireSwitch reaches the path (INT-10).
				return
			}
			ps := problemsFrom(t, err)
			if p != nil || !slices.ContainsFunc(ps, func(x Problem) bool { return x.Code == tt.wantCode && x.File == tt.wantFile && x.Field == tt.wantField }) {
				t.Errorf("problems = %v, want [%s] in %s at %s", ps, tt.wantCode, tt.wantFile, tt.wantField)
			}
		})
	}
}

func TestCompile_ChildCannotOpenUnflaggedUnderSilentRoot(t *testing.T) { // CON-12, INT-17
	t.Parallel()
	class := fixClassYAML("a", "b", "o", "f")
	for name, root := range map[string]string{
		"root declares nothing":             writableAll,
		"root declares requireSwitch false": writableAll + "fixes:\n  requireSwitch: false\n",
	} {
		t.Run(name, func(t *testing.T) {
			t.Parallel()
			_, err := compileSet(t, tc{"", root}, tc{"svc", unflaggedYAML(class)})
			ps := problemsFrom(t, err)
			if len(ps) != 1 || ps[0].Code != CodeLoosening || ps[0].File != "svc/.factory.yaml" || ps[0].Field != "/fixes/unflagged" ||
				!strings.Contains(ps[0].Message, "topmost contract") {
				t.Errorf("problems = %v, want one loosening naming the topmost contract", ps)
			}
		})
	}
	t.Run("a gap contract does not help", func(t *testing.T) {
		t.Parallel()
		_, err := compileSet(t, tc{"", writableAll}, tc{"svc", ""}, tc{"svc/api", unflaggedYAML(class)})
		if !problemCodes(err)[CodeLoosening] {
			t.Errorf("Compile = %v, want a loosening", err)
		}
	})
	t.Run("a standalone nested topmost may declare", func(t *testing.T) {
		t.Parallel()
		p := mustCompile(t, tc{"svc", writableAll + unflaggedYAML(class)})
		pp, err := p.ForPath("svc/x")
		if err != nil || len(pp.FixLevels) != 1 {
			t.Errorf("ForPath = %+v, %v, want one fix level", pp, err)
		}
	})
}

func TestCompile_ChildUnflaggedMustNarrow(t *testing.T) { // CON-12
	t.Parallel()
	root := writableAll + unflaggedYAML(fixClassYAML("wide", "b1, b2", "update, delete", "total, tax"))
	tests := []struct {
		name  string
		root  string
		child string
		ok    bool
	}{
		{"subset of every list", root, unflaggedYAML(fixClassYAML("n", "b1", "update", "total")), true},
		{"identical class", root, unflaggedYAML(fixClassYAML("same", "b1, b2", "update, delete", "total, tax")), true},
		{"empty child list", root, unflaggedYAML(), true},
		{"requireSwitch ancestor", writableAll + requireSwitchYAML, unflaggedYAML(fixClassYAML("n", "b1", "update", "total")), false},
		{"empty ancestor list", writableAll + unflaggedYAML(), unflaggedYAML(fixClassYAML("n", "b1", "update", "total")), false},
		{"extra boundary", root, unflaggedYAML(fixClassYAML("n", "b1, b3", "update", "total")), false},
		{"extra operation", root, unflaggedYAML(fixClassYAML("n", "b1", "update, insert", "total")), false},
		{"extra field", root, unflaggedYAML(fixClassYAML("n", "b1", "update", "total, discount")), false},
		{"case differs", root, unflaggedYAML(fixClassYAML("n", "b1", "Update", "total")), false},
		{
			"spread over two ancestor classes",
			writableAll + unflaggedYAML(fixClassYAML("x", "b1", "update", "total"), fixClassYAML("y", "b2", "delete", "tax")),
			unflaggedYAML(fixClassYAML("n", "b1, b2", "update", "total")), false,
		},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			t.Parallel()
			_, err := compileSet(t, tc{"", tt.root}, tc{"svc", tt.child})
			if tt.ok {
				if err != nil {
					t.Fatalf("Compile: %v", err)
				}
				return
			}
			ps := problemsFrom(t, err)
			if !slices.ContainsFunc(ps, func(x Problem) bool {
				return x.Code == CodeLoosening && x.File == "svc/.factory.yaml" && strings.HasPrefix(x.Field, "/fixes/unflagged")
			}) {
				t.Errorf("problems = %v, want a loosening in svc/.factory.yaml", ps)
			}
		})
	}
	t.Run("the message names the class and the ancestor file", func(t *testing.T) {
		t.Parallel()
		_, err := compileSet(t, tc{"", root}, tc{"svc", unflaggedYAML(fixClassYAML("extra", "b9", "update", "total"))})
		ps := problemsFrom(t, err)
		if len(ps) != 1 || !strings.Contains(ps[0].Message, `"extra"`) || !strings.Contains(ps[0].Message, `".factory.yaml"`) {
			t.Errorf("problems = %v", ps)
		}
	})
	t.Run("every ancestor that declares is checked", func(t *testing.T) {
		t.Parallel()
		mid := unflaggedYAML(fixClassYAML("m", "b1", "update", "total"))
		_, err := compileSet(t, tc{"", root}, tc{"svc", mid}, tc{"svc/api", unflaggedYAML(fixClassYAML("n", "b1, b2", "update", "total"))})
		ps := problemsFrom(t, err)
		if len(ps) != 1 || ps[0].File != "svc/api/.factory.yaml" || !strings.Contains(ps[0].Message, "svc/.factory.yaml") {
			t.Errorf("problems = %v, want one loosening against svc/.factory.yaml", ps)
		}
	})
}

func TestResolve_FixLevelsNarrowDownTheStack(t *testing.T) { // INT-17
	t.Parallel()
	p := mustCompile(t,
		tc{"", writableAll + unflaggedYAML(fixClassYAML("wide", "b1, b2", "update, delete", "total, tax"))},
		tc{"svc", unflaggedYAML(fixClassYAML("mid", "b1", "update", "total, tax"))},
		tc{"svc/gap", ""},
		tc{"svc/gap/api", unflaggedYAML(fixClassYAML("leaf", "b1", "update", "total"))},
		tc{"other", ""},
	)
	pp, err := p.ForPath("svc/gap/api/x.go")
	if err != nil {
		t.Fatal(err)
	}
	want := []FixLevel{
		{Source: ".factory.yaml", Classes: []FixClass{{Name: "wide", Boundaries: []string{"b1", "b2"}, Operations: []string{"update", "delete"}, Fields: []string{"total", "tax"}}}},
		{Source: "svc/.factory.yaml", Classes: []FixClass{{Name: "mid", Boundaries: []string{"b1"}, Operations: []string{"update"}, Fields: []string{"total", "tax"}}}},
		{Source: "svc/gap/api/.factory.yaml", Classes: []FixClass{{Name: "leaf", Boundaries: []string{"b1"}, Operations: []string{"update"}, Fields: []string{"total"}}}},
	}
	if diff := cmp.Diff(want, pp.FixLevels); diff != "" {
		t.Errorf("FixLevels mismatch (-want +got):\n%s", diff)
	}
	eff, err := p.Resolve([]string{"svc/gap/api/x.go", "other/y.go"})
	if err != nil {
		t.Fatal(err)
	}
	if len(eff.Stacks) != 2 {
		t.Fatalf("stacks = %d, want 2", len(eff.Stacks))
	}
	for _, sp := range eff.Stacks {
		if len(sp.FixLevels) == 0 || sp.FixLevels[0].Source != sp.Stack[0] {
			t.Errorf("stack %v fix levels = %v, want the topmost first", sp.Stack, sp.FixLevels)
		}
	}
	// A caller's copy never reaches the policy.
	pp.FixLevels[0].Classes[0].Boundaries[0] = "mutated"
	again, _ := p.ForPath("svc/gap/api/x.go")
	if again.FixLevels[0].Classes[0].Boundaries[0] != "b1" {
		t.Error("ForPath shares fix class data with the policy")
	}
	eff.Stacks[0].FixLevels[0].Classes[0].Fields[0] = "mutated"
	eff2, _ := p.Resolve([]string{"other/y.go"})
	if eff2.Stacks[0].FixLevels[0].Classes[0].Fields[0] != "total" {
		t.Error("Resolve shares fix class data with the policy")
	}
}

func TestResolve_FixSwitchRequiredORsOverStacks(t *testing.T) { // INT-10
	t.Parallel()
	p := mustCompile(t,
		tc{"", writableAll},
		tc{"a", requireSwitchYAML},
		tc{"a/deep", ""},
		tc{"b", ""},
		tc{"c", requireSwitchYAML},
	)
	pp, err := p.ForPath("a/deep/x")
	if err != nil || !pp.FixSwitchRequired || !slices.Equal(pp.FixSwitchSources, []string{"a/.factory.yaml"}) {
		t.Errorf("ForPath(a/deep/x) = %+v, %v, want requireSwitch inherited from a", pp, err)
	}
	if pp, _ = p.ForPath("b/x"); pp.FixSwitchRequired {
		t.Errorf("b/x requires a switch: %+v", pp)
	}
	eff, err := p.Resolve([]string{"b/x", "a/deep/x"})
	if err != nil || !eff.FixSwitchRequired || !slices.Equal(eff.FixSwitchSources, []string{"a/.factory.yaml"}) {
		t.Errorf("Resolve = %+v, %v, want the switch required by a", eff, err)
	}
	eff, _ = p.Resolve([]string{"c/x", "a/x", "b/x"})
	if want := []string{"a/.factory.yaml", "c/.factory.yaml"}; !slices.Equal(eff.FixSwitchSources, want) {
		t.Errorf("sources = %v, want %v", eff.FixSwitchSources, want)
	}
	if eff, _ = p.Resolve([]string{"b/x"}); eff.FixSwitchRequired || eff.FixSwitchSources != nil {
		t.Errorf("b alone: %+v", eff)
	}
}

func TestResolve_FixLevelsChargedToWorkBudget(t *testing.T) { // CON-3
	t.Parallel()
	var classes []string
	for _, n := range []string{"c1", "c2", "c3", "c4"} {
		classes = append(classes, fixClassYAML(n, "b1, b2, b3, b4", "o1, o2, o3, o4", "f1, f2, f3, f4"))
	}
	p := mustCompile(t, tc{"", writableAll + unflaggedYAML(classes...)})
	if _, err := p.Resolve([]string{"x"}); err != nil {
		t.Fatalf("default budget: %v", err)
	}
	// Four classes of twelve tokens: the stack costs at least 4 + 48 more than a bare one.
	bare := mustCompile(t, tc{"", writableAll})
	var bareCost, fixCost int64
	for _, d := range bare.tree.levels {
		bareCost = d.data.size()
	}
	for _, d := range p.tree.levels {
		fixCost = d.data.size()
	}
	if fixCost-bareCost < 52 {
		t.Errorf("fix levels cost %d over a bare stack, want at least 52", fixCost-bareCost)
	}
	p.resolveBudget = bareCost + 10
	if _, err := p.Resolve([]string{"x"}); !errors.Is(err, ErrTooComplex) {
		t.Errorf("Resolve err = %v, want ErrTooComplex", err)
	}
	p.forPathBudget = bareCost + 10
	if _, err := p.ForPath("x"); !errors.Is(err, ErrTooComplex) {
		t.Errorf("ForPath err = %v, want ErrTooComplex", err)
	}
}

func TestCompile_HandBuiltNilUnflaggedSlice(t *testing.T) { // CON-11
	t.Parallel()
	writable := []string{"**"}
	root := &Contract{APIVersion: APIVersion, Kind: Kind, Paths: Paths{Writable: &writable}, Fixes: Fixes{Unflagged: &[]FixClass{}}}
	var nilList []FixClass
	root.Fixes.Unflagged = &nilList
	child := &Contract{
		Dir: "svc", APIVersion: APIVersion, Kind: Kind,
		Fixes: Fixes{Unflagged: &[]FixClass{{Name: "a", Boundaries: []string{"b"}, Operations: []string{"o"}, Fields: []string{"f"}}}},
	}
	set, err := NewSet(rev40, root, child)
	if err != nil {
		t.Fatalf("NewSet: %v", err)
	}
	// The nil list is "declared empty", not a schema failure and not "absent": the child's class is rejected.
	_, err = Compile(set, testBaseline(), testDefaults())
	ps := problemsFrom(t, err)
	if len(ps) != 1 || ps[0].Code != CodeLoosening || ps[0].File != "svc/.factory.yaml" {
		t.Fatalf("problems = %v, want one loosening on the child", ps)
	}
	set, err = NewSet(rev40, root)
	if err != nil {
		t.Fatal(err)
	}
	p, err := Compile(set, testBaseline(), testDefaults())
	if err != nil {
		t.Fatalf("Compile: %v", err)
	}
	pp, _ := p.ForPath("x")
	if len(pp.FixLevels) != 1 || len(pp.FixLevels[0].Classes) != 0 {
		t.Errorf("FixLevels = %v, want one declared-empty level", pp.FixLevels)
	}
}

func TestIncremental_RequireSwitchRevalidatesChildren(t *testing.T) { // CON-13
	t.Parallel()
	set := buildSet(t,
		tc{"", writableAll},
		tc{"svc", requireSwitchYAML}, // changed to require a switch
		tc{"svc/api", unflaggedYAML(fixClassYAML("a", "b", "o", "f"))}, // a descendant that now loosens
		tc{"other", unflaggedYAML(fixClassYAML("a", "b", "o", "f"))},   // unrelated and unchecked
	)
	_, err := validateScoped(t, set, testBaseline(), testDefaults(), []string{"svc"})
	ps := problemsFrom(t, err)
	if !slices.ContainsFunc(ps, func(x Problem) bool { return x.File == vc("svc/api") && x.Code == CodeLoosening }) {
		t.Errorf("problems = %v, want the child svc/api re-validated against svc", ps)
	}
	if slices.ContainsFunc(ps, func(x Problem) bool { return x.File == vc("other") }) {
		t.Errorf("problems = %v, the unrelated contract must not be re-validated", ps)
	}
}

// fixClassBlock renders n classes of 64 boundaries, operations and fields each. Every class shares its first 63
// items with the others and differs only in the last, so a lookup that matches class k compares through the
// classes before it: the worst case for the containment check.
func fixClassBlock(n int, prefix string) []string {
	items := func(letter string, k int) string {
		out := make([]string, 0, 64)
		for j := range 63 {
			out = append(out, fmt.Sprintf("%s%d", letter, j))
		}
		return strings.Join(append(out, fmt.Sprintf("%s%s%d", letter, prefix, k)), ", ")
	}
	var cs []string
	for k := range n {
		cs = append(cs, fixClassYAML(fmt.Sprintf("c%d", k), items("b", k), items("o", k), items("f", k)))
	}
	return cs
}

// minCompileBudget is the smallest compile budget under which the set compiles, found by bisection.
func minCompileBudget(t *testing.T, root, child string) int64 {
	t.Helper()
	set := buildSet(t, tc{"", writableAll + root}, tc{"svc", child})
	ok := func(b int64) bool {
		_, err := compile(set, testBaseline(), testDefaults(), budgets{compile: b, forPath: defaultForPathBudget, resolve: defaultResolveBudget})
		if err != nil && !problemCodes(err)[CodeTooMany] {
			t.Fatalf("compile at %d: %v", b, err)
		}
		return err == nil
	}
	lo, hi := int64(0), defaultBudgets().compile
	if !ok(hi) {
		t.Fatalf("set does not compile at the default budget")
	}
	for lo+1 < hi {
		mid := (lo + hi) / 2
		if ok(mid) {
			hi = mid
		} else {
			lo = mid
		}
	}
	return hi
}

func TestCompile_FixClassChecksChargedToWorkBudget(t *testing.T) { // CON-3, INT-17
	t.Parallel()
	root := unflaggedYAML(fixClassBlock(32, "r")...)
	// The child's classes are the root's, so each one is contained in the root's last-matching class.
	child := unflaggedYAML(fixClassBlock(32, "r")...)
	with := minCompileBudget(t, root, child)
	without := minCompileBudget(t, root, "")
	oldCharge := int64(32 * (1 + 3*64))
	if got := with - without; got <= 10*oldCharge {
		t.Errorf("the child's fix classes cost %d, want far more than the old per-class charge %d", got, oldCharge)
	}
	set := buildSet(t, tc{"", writableAll + root}, tc{"svc", child})
	_, err := compile(set, testBaseline(), testDefaults(), budgets{compile: without + 2*oldCharge, forPath: defaultForPathBudget, resolve: defaultResolveBudget})
	if !problemCodes(err)[CodeTooMany] {
		t.Errorf("compile at a budget the old charge passed: err = %v, want too-many", err)
	}
}

func TestCompile_FixClassWorstCaseIsChargedPerOuterClass(t *testing.T) { // CON-3, INT-17, SEC-11
	t.Parallel()
	// A 31-deep chain of contracts, each declaring 32 classes of 64 items, with a sibling leaf at every level.
	classes := unflaggedYAML(fixClassBlock(32, "r")...)
	cs := []tc{{"", writableAll + classes}}
	dir := ""
	for i := range 30 {
		dir += fmt.Sprintf("d%d/", i)
		cs = append(cs, tc{strings.TrimSuffix(dir, "/"), classes}, tc{dir + "leaf", classes})
	}
	set := buildSet(t, cs...)
	_, err := Compile(set, testBaseline(), testDefaults())
	onlyBounded(t, err, CodeTooMany)
	// The charged work is at least outers x items for one child class and one ancestor.
	one := minCompileBudget(t, classes, classes) - minCompileBudget(t, classes, "")
	if want := int64(32 * 3 * 64); one < want {
		t.Errorf("one child level charged %d units, want at least outers x items = %d", one, want)
	}
}

func TestCompile_ClasslessDescendantsDoNotChargeFixChecks(t *testing.T) { // CON-3, INT-17
	t.Parallel()
	classes := unflaggedYAML(fixClassBlock(32, "r")...)
	under := minCompileBudget(t, classes, "")
	plain := minCompileBudget(t, "", "")
	const slack = 1_000
	if under > plain+slack {
		t.Errorf("a class-less child under a classes root needs %d units, a class-less child under a plain root %d (slack %d)", under, plain, slack)
	}
}

func TestCompile_ClasslessLeavesUnderDeepChainBuildSetsPerAncestor(t *testing.T) { // CON-3, INT-17
	t.Parallel()
	const depth, leaves = 20, 960
	classes := unflaggedYAML(fixClassBlock(8, "q")...)
	cs := []tc{{"", writableAll + classes}}
	dir := ""
	for i := range depth {
		dir += fmt.Sprintf("d%d/", i)
		cs = append(cs, tc{strings.TrimSuffix(dir, "/"), classes})
	}
	for i := range leaves {
		cs = append(cs, tc{fmt.Sprintf("%sleaf%d", dir, i), ""})
	}
	p, err := Compile(buildSet(t, cs...), testBaseline(), testDefaults())
	if err != nil {
		t.Fatalf("Compile at the default budget: %v", err)
	}
	if p.fixSetBuilds == 0 || p.fixSetBuilds > depth+1 {
		t.Errorf("%d lookup-set builds, want between 1 and the %d class-declaring ancestors", p.fixSetBuilds, depth+1)
	}
}

func TestExtendFixes_SilentTopmostNeverOpensClasses(t *testing.T) { // INT-17, SEC-11
	t.Parallel()
	classes := []FixClass{{Name: "a", Boundaries: []string{"b"}, Operations: []string{"o"}, Fields: []string{"f"}}}
	// The stack's topmost contract declares no fixes: its data has files but no fix levels.
	silent := &stackData{files: []string{"svc/.factory.yaml"}}
	child := &level{file: "svc/x/.factory.yaml", hasFixes: true, unflagged: classes}
	if _, levels := extendFixes(silent, child); len(levels) != 0 {
		t.Errorf("a child under a silent topmost contract opened fix levels: %v", levels)
	}
	// A deeper descendant under that child stays closed too.
	_, levels := extendFixes(silent, child)
	grand := &level{file: "svc/x/y/.factory.yaml", hasFixes: true, unflagged: classes}
	if _, got := extendFixes(&stackData{files: []string{"svc/.factory.yaml", "svc/x/.factory.yaml"}, fixLevels: levels}, grand); len(got) != 0 {
		t.Errorf("a grandchild under a silent topmost contract opened fix levels: %v", got)
	}
	// The topmost contract itself opens its level, and a child of it adds one.
	top := &level{file: "svc/.factory.yaml", hasFixes: true, unflagged: classes}
	_, levels = extendFixes(&stackData{}, top)
	if len(levels) != 1 || levels[0].Source != top.file {
		t.Fatalf("topmost levels = %v", levels)
	}
	if _, levels = extendFixes(&stackData{files: []string{top.file}, fixLevels: levels}, child); len(levels) != 2 {
		t.Errorf("a child of a declaring topmost contract has levels %v, want 2", levels)
	}
}

// deepFixChain is a chain of depth levels, each declaring the same classes, with leaves class-less contracts under
// its bottom. It returns the chain's directories root to bottom and the leaves' directories.
func deepFixChain(depth, classes, leaves int) (set []tc, chain, leafDirs []string) {
	block := unflaggedYAML(fixClassBlock(classes, "q")...)
	set = []tc{{"", writableAll + block}}
	chain = []string{""}
	dir := ""
	for i := range depth - 1 {
		dir += fmt.Sprintf("d%d/", i)
		set = append(set, tc{strings.TrimSuffix(dir, "/"), block})
		chain = append(chain, strings.TrimSuffix(dir, "/"))
	}
	for i := range leaves {
		leaf := fmt.Sprintf("%sleaf%d", dir, i)
		set = append(set, tc{leaf, ""})
		leafDirs = append(leafDirs, leaf)
	}
	return set, chain, leafDirs
}

func TestCompile_ClasslessLeavesShareAncestorFixClasses(t *testing.T) { // CON-3, SEC-1
	t.Parallel()
	const depth = 30
	cs, chain, leaves := deepFixChain(depth, 32, 50)
	p, err := Compile(buildSet(t, cs...), testBaseline(), testDefaults())
	if err != nil {
		t.Fatalf("Compile: %v", err)
	}
	anc := p.tree.levels[chain[len(chain)-1]].data
	if len(anc.fixLevels) != depth {
		t.Fatalf("ancestor has %d fix levels, want %d", len(anc.fixLevels), depth)
	}
	for _, dir := range leaves {
		leaf := p.tree.levels[dir].data
		if len(leaf.fixLevels) != depth {
			t.Fatalf("leaf %s has %d fix levels, want %d", dir, len(leaf.fixLevels), depth)
		}
		for i := range leaf.fixLevels {
			if &leaf.fixLevels[i].Classes[0].Boundaries[0] != &anc.fixLevels[i].Classes[0].Boundaries[0] {
				t.Fatalf("leaf %s level %d copies its ancestor's fix classes", dir, i)
			}
		}
	}
}

func TestCompile_DeepFixChainAllocationBounded(t *testing.T) { // CON-3, SEC-1
	// Not parallel: the measurement is of the process-wide allocation counter.
	cs, _, _ := deepFixChain(30, 32, 200)
	set := buildSet(t, cs...)
	var before, after runtime.MemStats
	runtime.ReadMemStats(&before)
	if _, err := Compile(set, testBaseline(), testDefaults()); err != nil {
		t.Fatalf("Compile: %v", err)
	}
	runtime.ReadMemStats(&after)
	const bound = 100 << 20
	if got := after.TotalAlloc - before.TotalAlloc; got > bound {
		t.Errorf("Compile allocated %d bytes, want at most %d", got, int64(bound))
	}
}

func TestResolve_CallerMutationNeverReachesCompiledFixLevels(t *testing.T) { // CON-3, SEC-1
	t.Parallel()
	p := mustCompile(t,
		tc{"", writableAll + unflaggedYAML(fixClassYAML("wide", "b1, b2", "update", "total"))},
		tc{"svc", unflaggedYAML(fixClassYAML("mid", "b1", "update", "total"))},
		tc{"svc/a", ""},
		tc{"svc/b", ""},
	)
	paths := []string{"svc/a/x.go", "svc/b/y.go"}
	wantPP, err := p.ForPath(paths[0])
	if err != nil {
		t.Fatal(err)
	}
	wantEff, err := p.Resolve(paths)
	if err != nil {
		t.Fatal(err)
	}
	mutate := func(lvs []FixLevel) {
		for i := range lvs {
			lvs[i].Classes[0].Boundaries[0] = "mutated"
			lvs[i].Classes[0].Operations[0] = "mutated"
			lvs[i].Classes[0].Fields[0] = "mutated"
			lvs[i].Classes = append(lvs[i].Classes, FixClass{Name: "extra"})
			lvs[i].Source = "mutated"
		}
	}
	gotPP, err := p.ForPath(paths[0])
	if err != nil {
		t.Fatal(err)
	}
	mutate(gotPP.FixLevels)
	gotEff, err := p.Resolve(paths)
	if err != nil {
		t.Fatal(err)
	}
	for i := range gotEff.Stacks {
		mutate(gotEff.Stacks[i].FixLevels)
	}
	againPP, err := p.ForPath(paths[0])
	if err != nil {
		t.Fatal(err)
	}
	if diff := cmp.Diff(wantPP.FixLevels, againPP.FixLevels); diff != "" {
		t.Errorf("ForPath fix levels changed after a caller mutated a copy (-want +got):\n%s", diff)
	}
	againEff, err := p.Resolve(paths)
	if err != nil {
		t.Fatal(err)
	}
	for i := range wantEff.Stacks {
		if diff := cmp.Diff(wantEff.Stacks[i].FixLevels, againEff.Stacks[i].FixLevels); diff != "" {
			t.Errorf("Resolve stack %d fix levels changed after a caller mutated a copy (-want +got):\n%s", i, diff)
		}
	}
}
