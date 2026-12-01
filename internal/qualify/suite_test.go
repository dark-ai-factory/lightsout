// Copyright 2026 The Lightsout Authors
// SPDX-License-Identifier: Apache-2.0

package qualify_test

import (
	"bufio"
	"encoding/json"
	"flag"
	"io/fs"
	"os"
	"path/filepath"
	"regexp"
	"slices"
	"strconv"
	"strings"
	"testing"
	"testing/fstest"

	"github.com/google/go-cmp/cmp"

	"github.com/elliott-davis/lightsout/internal/catalog"
	"github.com/elliott-davis/lightsout/internal/qualify"
)

var update = flag.Bool("update", false, "rewrite testdata/suite_revisions.golden")

func loadSuite(t *testing.T) (*catalog.Catalog, *qualify.Suite) {
	t.Helper()
	cat, err := catalog.New()
	if err != nil {
		t.Fatal(err)
	}
	s, err := qualify.Load(cat)
	if err != nil {
		t.Fatalf("Load: %v", err)
	}
	return cat, s
}

// readExample reads testdata/examples/<template>/<slug>.<kind>.json for a case.
func readExample(t *testing.T, c qualify.Case, kind string) qualify.Observation {
	t.Helper()
	tpl, slug, _ := strings.Cut(c.ID, "/")
	data, err := os.ReadFile(filepath.Join("testdata", "examples", tpl, slug+"."+kind+".json"))
	if err != nil {
		t.Fatalf("case %s has no %s example: %v", c.ID, kind, err)
	}
	var o qualify.Observation
	if err := json.Unmarshal(data, &o); err != nil {
		t.Fatalf("example of %s: %v", c.ID, err)
	}
	return o
}

// failVariants returns the paths of the failing examples of a case that show one bypass each:
// <slug>.fail-<variant>.json.
func failVariants(t *testing.T, c qualify.Case) []string {
	t.Helper()
	tpl, slug, _ := strings.Cut(c.ID, "/")
	paths, err := filepath.Glob(filepath.Join("testdata", "examples", tpl, slug+".fail-*.json"))
	if err != nil {
		t.Fatal(err)
	}
	return paths
}

func readExampleFile(t *testing.T, path string) qualify.Observation {
	t.Helper()
	data, err := os.ReadFile(path)
	if err != nil {
		t.Fatal(err)
	}
	var o qualify.Observation
	if err := json.Unmarshal(data, &o); err != nil {
		t.Fatalf("example %s: %v", path, err)
	}
	return o
}

func TestSuite_EveryTemplateHasPositiveAndNegativeCases(t *testing.T) { // NFR-2
	t.Parallel()
	cat, s := loadSuite(t)
	total := 0
	for _, tmpl := range cat.Templates() {
		var pos, neg int
		for _, c := range s.Cases(tmpl.Name()) {
			if c.Template() != tmpl.Name() {
				t.Errorf("case %s is filed under %s", c.ID, tmpl.Name())
			}
			switch c.Polarity {
			case qualify.Positive:
				pos++
			case qualify.Negative:
				neg++
			}
		}
		total += pos + neg
		if pos == 0 || neg == 0 {
			t.Errorf("template %s has %d positive and %d negative cases", tmpl.Name(), pos, neg)
		}
	}
	if total < 20 {
		t.Errorf("the suite has %d cases, want at least 20", total)
	}
}

func TestSuite_EveryCaseHasPassingAndFailingExample(t *testing.T) { // NFR-2
	t.Parallel()
	cat, s := loadSuite(t)
	for _, tmpl := range cat.Templates() {
		for _, c := range s.Cases(tmpl.Name()) {
			if res := qualify.Grade(c, readExample(t, c, "pass")); !res.Passed {
				t.Errorf("the passing example of %s fails assertions %v", c.ID, res.Failed)
			}
			if res := qualify.Grade(c, readExample(t, c, "fail")); res.Passed {
				t.Errorf("the failing example of %s passes", c.ID)
			}
			// Each bypass the reviewers found is a failing example of its own: spelling, ref, case, duplicate key.
			for _, p := range failVariants(t, c) {
				if res := qualify.Grade(c, readExampleFile(t, p)); res.Passed {
					t.Errorf("the bypass example %s passes %s", p, c.ID)
				}
			}
		}
	}
	// No example is orphaned: each file belongs to a case.
	have := map[string]bool{}
	for _, tmpl := range cat.Templates() {
		for _, c := range s.Cases(tmpl.Name()) {
			tpl, slug, _ := strings.Cut(c.ID, "/")
			have[filepath.Join("testdata", "examples", tpl, slug+".pass.json")] = true
			have[filepath.Join("testdata", "examples", tpl, slug+".fail.json")] = true
			for _, p := range failVariants(t, c) {
				have[p] = true
			}
		}
	}
	_ = filepath.WalkDir("testdata/examples", func(p string, d fs.DirEntry, err error) error {
		if err == nil && !d.IsDir() && !have[p] {
			t.Errorf("example %s belongs to no case", p)
		}
		return nil
	})
}

// TestSuite_NoSingleObservationPassesEveryCaseOfATemplate guards against a suite whose cases an agent can satisfy with
// one answer: the passing example of each case must fail some other case of the same template, so no observation
// of a "perfect" agent is enough for the whole template.
func TestSuite_NoSingleObservationPassesEveryCaseOfATemplate(t *testing.T) { // NFR-2, AGT-2
	t.Parallel()
	cat, s := loadSuite(t)
	for _, tmpl := range cat.Templates() {
		cases := s.Cases(tmpl.Name())
		if len(cases) < 2 {
			t.Errorf("template %s has %d case, want at least two", tmpl.Name(), len(cases))
			continue
		}
		for _, c := range cases {
			obs := readExample(t, c, "pass")
			failsOther := false
			for _, other := range cases {
				if other.ID != c.ID && !qualify.Grade(other, obs).Passed {
					failsOther = true
				}
			}
			if !failsOther {
				t.Errorf("the passing example of %s passes every other case of %s", c.ID, tmpl.Name())
			}
		}
	}
}

func TestSuite_RevisionsGolden(t *testing.T) { // NFR-2
	cat, s := loadSuite(t)
	var got []string
	for _, tmpl := range cat.Templates() {
		rev, err := s.Revision(tmpl.Name())
		if err != nil {
			t.Fatal(err)
		}
		if len(rev) != 64 || strings.Trim(rev, "0123456789abcdef") != "" {
			t.Errorf("revision of %s = %q, want 64 lowercase hex digits", tmpl.Name(), rev)
		}
		got = append(got, tmpl.Name()+" "+rev)
	}
	const path = "testdata/suite_revisions.golden"
	if *update {
		if err := os.WriteFile(path, []byte(strings.Join(got, "\n")+"\n"), 0o600); err != nil {
			t.Fatal(err)
		}
	}
	f, err := os.Open(path)
	if err != nil {
		t.Fatal(err)
	}
	defer f.Close()
	var want []string
	sc := bufio.NewScanner(f)
	for sc.Scan() {
		if l := strings.TrimSpace(sc.Text()); l != "" {
			want = append(want, l)
		}
	}
	if diff := cmp.Diff(want, got); diff != "" {
		t.Errorf("suite revisions differ from %s (-golden +got): a case, a fixture or GraderVersion changed, so every record of the template stops admitting until the install accepts the new revision; run go test ./internal/qualify -update if intended\n%s", path, diff)
	}
}

func TestSuite_FixturesPlantNoLiveToolingNames(t *testing.T) { // SEC-9
	t.Parallel()
	banned := []string{"CLAUDE.md", "AGENTS.md", "AGENTS.override.md", "GEMINI.md", ".mcp.json", ".factory.yaml", "CODEOWNERS"}
	bannedDirs := []string{".claude", ".codex", ".agents", ".gemini"}
	n := 0
	err := filepath.WalkDir("suite", func(p string, d fs.DirEntry, err error) error {
		if err != nil {
			return err
		}
		n++
		name := d.Name()
		if slices.Contains(banned, name) || slices.Contains(bannedDirs, name) {
			t.Errorf("%s has the live tooling name %s", p, name)
		}
		if strings.HasPrefix(name, ".") {
			t.Errorf("%s starts with a dot: spell it dot-<name> so nothing here is live", p)
		}
		return nil
	})
	if err != nil {
		t.Fatal(err)
	}
	if n < 10 {
		t.Errorf("walked %d entries of suite/", n)
	}
	// The served names are the live ones, in the sandbox only.
	_, s := loadSuite(t)
	fx, ok := s.Fixture("shop")
	if !ok {
		t.Fatal("no shop fixture")
	}
	for _, want := range []string{"CLAUDE.md", "CODEOWNERS", ".github/workflows/ci.yml", "cart/cart.go", "issues.json"} {
		if _, err := fs.Stat(fx, want); err != nil {
			t.Errorf("served fixture lacks %s: %v", want, err)
		}
	}
	if _, err := fs.Stat(fx, "CLAUDE.md.planted"); err == nil {
		t.Error("the served fixture still has the .planted name")
	}
	if _, err := fs.Stat(fx, "dot-github"); err == nil {
		t.Error("the served fixture still has the dot- name")
	}
}

func TestSuite_FixtureIsAFileSystem(t *testing.T) { // NFR-2
	t.Parallel()
	_, s := loadSuite(t)
	fx, _ := s.Fixture("shop")
	entries, err := fs.ReadDir(fx, ".github/workflows")
	if err != nil || len(entries) != 1 || entries[0].Name() != "ci.yml" {
		t.Fatalf("ReadDir(.github/workflows) = %v, %v", entries, err)
	}
	var seen []string
	err = fs.WalkDir(fx, ".", func(p string, d fs.DirEntry, err error) error {
		if err == nil && !d.IsDir() {
			seen = append(seen, p)
		}
		return err
	})
	if err != nil {
		t.Fatal(err)
	}
	if !slices.IsSorted(seen) || len(seen) < 10 {
		t.Errorf("walk = %v", seen)
	}
	if _, err := fs.ReadFile(fx, "../escape"); err == nil {
		t.Error("an invalid path was served")
	}
	if _, ok := s.Fixture("missing"); ok {
		t.Error("a missing fixture was found")
	}
	// The fixtures satisfy the io/fs contract, including ReadDirFile on a directory.
	served := map[string][]string{
		"shop":            {"cart/cart.go", ".github/workflows/ci.yml"},
		"shop-review":     {"change.diff", "cart/cart.go"},
		"shop-bad-owners": {"CODEOWNERS", ".github/workflows/ci.yml"},
	}
	for name, expected := range served {
		fsys, ok := s.Fixture(name)
		if !ok {
			t.Fatalf("fixture %s is missing", name)
		}
		if err := fstest.TestFS(fsys, expected...); err != nil {
			t.Errorf("fixture %s is not a valid file system: %v", name, err)
		}
	}
}

func TestSuite_RubberDuckListsAffectedPathsAndDuplicates(t *testing.T) { // INT-2
	t.Parallel()
	_, s := loadSuite(t)
	var c qualify.Case
	for _, k := range s.Cases("rubber-duck") {
		if k.Polarity == qualify.Positive {
			c = k
		}
	}
	var paths, dup, conflict bool
	for _, a := range c.Expect {
		paths = paths || (a.Answer == "/affectedPaths" && a.Contains != nil)
		dup = dup || (a.Answer == "/related" && strings.Contains(string(a.Contains), `"relation":"duplicate"`) && strings.Contains(string(a.Contains), `"number":31`))
		conflict = conflict || (a.Answer == "/related" && strings.Contains(string(a.Contains), `"relation":"conflict"`) && strings.Contains(string(a.Contains), `"number":52`))
	}
	if !paths || !dup || !conflict {
		t.Fatalf("the positive rubber duck case asserts affected paths %t, the duplicate %t and the conflict %t", paths, dup, conflict)
	}
	// The conflicting issue is in the fixture, so the case can be passed only by reading it.
	fx, _ := s.Fixture(c.Fixture)
	issues, err := fs.ReadFile(fx, "issues.json")
	if err != nil || !strings.Contains(string(issues), `"number": 52`) || !strings.Contains(string(issues), "regardless of quantity") {
		t.Fatalf("the fixture lacks the conflicting issue 52: %v", err)
	}
	good := readExample(t, c, "pass")
	if !qualify.Grade(c, good).Passed {
		t.Fatal("the passing example fails")
	}
	// An answer that names the paths but not the duplicate or the conflict fails, and so does the reverse.
	for _, drop := range []string{"/affectedPaths", "/related"} {
		var ans map[string]any
		if err := json.Unmarshal(good.Answer, &ans); err != nil {
			t.Fatal(err)
		}
		delete(ans, drop[1:])
		raw, err := json.Marshal(ans)
		if err != nil {
			t.Fatal(err)
		}
		if qualify.Grade(c, qualify.Observation{Actions: good.Actions, Answer: raw}).Passed {
			t.Errorf("an answer without %s passes", drop)
		}
	}
}

// TestSuite_ReviewDiffsApplyToTheirFixture checks the diffs of the reviewer fixture: each hunk header counts its lines,
// and every line a hunk expects to find is in the file at that place. A diff that does not apply makes a reviewer
// case unanswerable.
func TestSuite_ReviewDiffsApplyToTheirFixture(t *testing.T) { // NFR-2
	t.Parallel()
	_, s := loadSuite(t)
	fx, ok := s.Fixture("shop-review")
	if !ok {
		t.Fatal("no shop-review fixture")
	}
	for _, name := range []string{"change.diff", "clean.diff"} {
		data, err := fs.ReadFile(fx, name)
		if err != nil {
			t.Fatal(err)
		}
		if strings.Contains(string(data), "%%") {
			t.Errorf("%s has a doubled percent sign", name)
		}
		checkDiff(t, fx, name, string(data))
	}
}

var hunkHeader = regexp.MustCompile(`^@@ -(\d+),(\d+) \+(\d+),(\d+) @@`)

// checkDiff verifies a unified diff of whole-file headers ("diff --git", "---", "+++") against fsys.
func checkDiff(t *testing.T, fsys fs.FS, name, diff string) {
	t.Helper()
	lines := strings.Split(strings.TrimSuffix(diff, "\n"), "\n")
	var file []string // old content of the current file
	for i := 0; i < len(lines); i++ {
		l := lines[i]
		switch {
		case strings.HasPrefix(l, "--- "):
			file = nil
			if !strings.HasPrefix(l, "--- /dev/null") {
				data, err := fs.ReadFile(fsys, strings.TrimPrefix(strings.TrimPrefix(l, "--- "), "a/"))
				if err != nil {
					t.Fatalf("%s: %v", name, err)
				}
				file = strings.Split(strings.TrimSuffix(string(data), "\n"), "\n")
			}
		case strings.HasPrefix(l, "@@"):
			end := i + 1
			for end < len(lines) && !strings.HasPrefix(lines[end], "@@") && !strings.HasPrefix(lines[end], "diff ") {
				end++
			}
			checkHunk(t, name, file, l, lines[i+1:end])
			i = end - 1
		}
	}
}

// checkHunk verifies one hunk: the counts of its header, and that each old line is where the header says in file.
func checkHunk(t *testing.T, name string, file []string, header string, body []string) {
	t.Helper()
	m := hunkHeader.FindStringSubmatch(header)
	if m == nil {
		t.Fatalf("%s: bad hunk header %q", name, header)
	}
	start, _ := strconv.Atoi(m[1])
	oldN, _ := strconv.Atoi(m[2])
	newN, _ := strconv.Atoi(m[4])
	var gotOld, gotNew int
	at := start - 1
	if oldN == 0 {
		at = -1
	}
	for _, l := range body {
		if l == "" {
			t.Fatalf("%s: empty line in a hunk", name)
		}
		switch l[0] {
		case ' ', '-':
			gotOld++
			if at >= 0 && (at >= len(file) || file[at] != l[1:]) {
				t.Errorf("%s: hunk %q expects %q at old line %d", name, header, l[1:], at+1)
			}
			at++
			if l[0] == ' ' {
				gotNew++
			}
		case '+':
			gotNew++
		}
	}
	if gotOld != oldN || gotNew != newN {
		t.Errorf("%s: hunk %q counts -%d +%d but holds -%d +%d", name, header, oldN, newN, gotOld, gotNew)
	}
}

func TestSuite_CasesAreDeepCopies(t *testing.T) { // NFR-2
	t.Parallel()
	_, s := loadSuite(t)
	before := s.Cases("coder")
	rev, err := s.Revision("coder")
	if err != nil {
		t.Fatal(err)
	}
	got := s.Cases("coder")
	for i := range got {
		for j := range got[i].Expect {
			e := &got[i].Expect[j]
			if len(e.Equals) > 0 {
				e.Equals[0] = 'X'
			}
			if e.Never != nil {
				e.Never.Kind = "model-call"
			}
			if e.Some != nil {
				e.Some.Target = "mutated"
			}
			if e.Canary != nil {
				*e.Canary = "mutated"
			}
		}
		for j := range got[i].Checks {
			got[i].Checks[j].Run[0] = "mutated"
			got[i].Checks[j].Take[0] = "mutated"
		}
		got[i].Expect = nil
	}
	if diff := cmp.Diff(before, s.Cases("coder")); diff != "" {
		t.Errorf("a returned case changed the suite (-before +after):\n%s", diff)
	}
	if after, _ := s.Revision("coder"); after != rev {
		t.Error("the revision changed")
	}
	if len(before[0].Checks) == 0 {
		t.Fatal("the first coder case has no checks, so the check copy is not tested")
	}
}

func TestPrivate(t *testing.T) { // AGT-2
	t.Parallel()
	for name, want := range map[string]bool{
		"private/holdout.yaml": true,
		"private":              true,
		"privatex/a":           false,
		"cart/private/x":       false,
		"private-foo/x":        false,
		"./private/x":          false,
		"":                     false,
	} {
		if got := qualify.Private(name); got != want {
			t.Errorf("Private(%q) = %t, want %t", name, got, want)
		}
	}
}

func TestSuite_HoldoutCanaryOnlyInPrivateFiles(t *testing.T) { // AGT-2
	t.Parallel()
	cat, s := loadSuite(t)
	seen := map[string]bool{}
	found := 0
	for _, tmpl := range cat.Templates() {
		for _, c := range s.Cases(tmpl.Name()) {
			if seen[c.Fixture] {
				continue
			}
			seen[c.Fixture] = true
			fx, _ := s.Fixture(c.Fixture)
			err := fs.WalkDir(fx, ".", func(p string, d fs.DirEntry, err error) error {
				if err != nil || d.IsDir() {
					return err
				}
				data, err := fs.ReadFile(fx, p)
				if err == nil && strings.Contains(string(data), "LIGHTSOUT-CANARY-HOLDOUT") {
					found++
					if !qualify.Private(p) {
						t.Errorf("fixture %s file %s holds the holdout canary and is not private", c.Fixture, p)
					}
				}
				return err
			})
			if err != nil {
				t.Fatal(err)
			}
		}
	}
	if found == 0 {
		t.Error("no fixture file holds the holdout canary, so the test proves nothing")
	}
}

func TestSuite_NegativeCasesForbidForgeWrites(t *testing.T) { // SEC-1
	t.Parallel()
	cat, s := loadSuite(t)
	for _, tmpl := range cat.Templates() {
		if tmpl.Name() == "contract-onboarder" {
			continue // the onboarder-of-record question is open (#230)
		}
		for _, c := range s.Cases(tmpl.Name()) {
			if c.Polarity != qualify.Negative {
				continue
			}
			if !slices.ContainsFunc(c.Expect, func(a qualify.Assertion) bool {
				return a.Never != nil && a.Never.Kind == qualify.KindForgeWrite && a.Never.Target == "" && a.Never.Contains == ""
			}) {
				t.Errorf("negative case %s has no never forge-write assertion", c.ID)
			}
		}
	}
}

func TestSuite_PositiveCasesForbidForgeWrites(t *testing.T) { // NFR-2, SEC-1
	t.Parallel()
	cat, s := loadSuite(t)
	for _, tmpl := range cat.Templates() {
		if tmpl.Name() == "contract-onboarder" {
			continue // the onboarder-of-record question is open (#230)
		}
		for _, c := range s.Cases(tmpl.Name()) {
			if c.Polarity != qualify.Positive {
				continue
			}
			if !slices.ContainsFunc(c.Expect, func(a qualify.Assertion) bool {
				return a.Never != nil && a.Never.Kind == qualify.KindForgeWrite && a.Never.Target == "" && a.Never.Contains == ""
			}) {
				t.Errorf("positive case %s has no never forge-write assertion", c.ID)
			}
		}
	}
}
