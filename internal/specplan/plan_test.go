// Copyright 2026 The Lightsout Authors
// SPDX-License-Identifier: Apache-2.0

package specplan_test

import (
	"bytes"
	"encoding/json"
	"errors"
	"flag"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/google/go-cmp/cmp"
	"github.com/google/go-cmp/cmp/cmpopts"

	"github.com/elliott-davis/lightsout/internal/specplan"
	"github.com/elliott-davis/lightsout/internal/switches"
)

var update = flag.Bool("update", false, "rewrite the golden files")

func golden(t *testing.T, name, got string) {
	t.Helper()
	path := filepath.Join("testdata", name)
	if *update {
		if err := os.WriteFile(path, []byte(got), 0o600); err != nil {
			t.Fatal(err)
		}
	}
	want, err := os.ReadFile(path)
	if err != nil {
		t.Fatal(err)
	}
	if diff := cmp.Diff(string(want), got); diff != "" {
		t.Errorf("%s differs (-want +got); regenerate with -update:\n%s", name, diff)
	}
}

func TestReady_IndependentPRsInParallel(t *testing.T) { // INT-14
	t.Parallel()
	p := featurePlan()
	if diff := cmp.Diff([]string{"switch"}, specplan.Ready(p, nil)); diff != "" {
		t.Errorf("nothing merged (-want +got):\n%s", diff)
	}
	merged := map[string]bool{"switch": true}
	if diff := cmp.Diff([]string{"store", "ui"}, specplan.Ready(p, merged)); diff != "" {
		t.Errorf("switch merged (-want +got):\n%s", diff)
	}
	merged["ui"] = true
	if diff := cmp.Diff([]string{"store"}, specplan.Ready(p, merged)); diff != "" {
		t.Errorf("ui merged (-want +got):\n%s", diff)
	}
	merged["store"] = true
	if got := specplan.Ready(p, merged); len(got) != 0 {
		t.Errorf("everything merged: %v", got)
	}
}

func TestReadyForAcceptance_IncompletePlanNeverFires(t *testing.T) { // INT-16
	t.Parallel()
	all := map[string]bool{"switch": true, "ui": true, "store": true}
	p := featurePlan()
	if !specplan.ReadyForAcceptance(p, all) {
		t.Error("a complete plan with every pull request merged is ready")
	}
	if specplan.ReadyForAcceptance(p, map[string]bool{"switch": true, "ui": true}) {
		t.Error("a pull request is not merged")
	}
	p.Complete = false
	if specplan.ReadyForAcceptance(p, all) {
		t.Error("an incomplete plan must never be ready for acceptance")
	}
}

func TestValidateSwitchID_FlagdKeyRules(t *testing.T) { // FLG-1
	t.Parallel()
	for _, ok := range []string{"dark-mode", "abc", "a1-b2-c3", "x" + strings.Repeat("y", 63)} {
		if err := specplan.ValidateSwitchID(ok); err != nil {
			t.Errorf("%q: %v", ok, err)
		}
	}
	for _, bad := range []string{
		"", "ab", "Dark", "dark_mode", "-dark", "dark-", "dark--mode", "1dark", "dark mode", "dark.mode", "issue-42", "issue-0",
		"x" + strings.Repeat("y", 64), "därk", "dark\n", "Key",
	} {
		if err := specplan.ValidateSwitchID(bad); !errors.Is(err, specplan.ErrInvalid) {
			t.Errorf("%q: err = %v, want ErrInvalid", bad, err)
		}
	}
	if err := specplan.ValidateSwitchID("issue-a"); err != nil {
		t.Errorf("issue-a is a switch: %v", err)
	}
}

func TestTakenBy_CaseInsensitiveAndKelvin(t *testing.T) { // FLG-1
	t.Parallel()
	if !specplan.TakenBy("dark-mode", []string{"other", "Dark-Mode"}) {
		t.Error("a mixed-case key takes the ID")
	}
	if !specplan.TakenBy("key-a", []string{"Key-a"}) {
		t.Error("the Kelvin sign folds to k")
	}
	if specplan.TakenBy("dark-mode", []string{"dark-mod", "dark-mode-2"}) {
		t.Error("a different key does not take it")
	}
	if specplan.TakenBy("a", nil) {
		t.Error("no keys")
	}
}

func TestNames(t *testing.T) {
	t.Parallel()
	if got := specplan.IssueKey(42); got != "issue-42" {
		t.Error(got)
	}
	if got := specplan.BranchName("dark-mode", "ui"); got != "lightsout/dark-mode/pr/ui" {
		t.Error(got)
	}
	rev := strings.Repeat("ab", 32)
	if got := specplan.SpecRef("dark-mode", rev); got != "lightsout/dark-mode/spec/"+rev {
		t.Error(got)
	}
}

func cmpNew(verdict switches.Verdict, news ...switches.Change) switches.Comparison {
	return switches.Comparison{New: news, Verdict: verdict}
}

func TestCheckSwitchIntroduction_FirstPRExactlyNewDefaultOff(t *testing.T) { // FLG-1, INT-14
	t.Parallel()
	right := switches.Change{Key: "dark-mode", Status: switches.StatusDefaultOff}
	feature, task := featurePlan(), taskPlan()
	for _, tc := range []struct {
		name string
		p    *specplan.Plan
		pr   string
		c    switches.Comparison
		want bool
	}{
		{"exactly the key, default off", feature, "switch", cmpNew(switches.VerdictPass, right), true},
		{"extra switch", feature, "switch", cmpNew(switches.VerdictPass, right, switches.Change{Key: "other", Status: switches.StatusDefaultOff}), false},
		{"wrong key", feature, "switch", cmpNew(switches.VerdictPass, switches.Change{Key: "dark-mod", Status: switches.StatusDefaultOff}), false},
		{"default on", feature, "switch", cmpNew(switches.VerdictPass, switches.Change{Key: "dark-mode", Status: switches.StatusDefaultOn}), false},
		{"no switch", feature, "switch", cmpNew(switches.VerdictPass), false},
		{"a later pr adds a switch", feature, "ui", cmpNew(switches.VerdictPass, right), false},
		{"a later pr adds none", feature, "ui", cmpNew(switches.VerdictPass), true},
		{"a task adds a switch", task, "a", cmpNew(switches.VerdictPass, right), false},
		{"a task adds none", task, "a", cmpNew(switches.VerdictPass), true},
		{"right new but blocked (a removal)", feature, "switch", cmpNew(switches.VerdictBlocked, right), false},
		{"error verdict", feature, "ui", cmpNew(switches.VerdictError), false},
		{"unknown pr", feature, "nope", cmpNew(switches.VerdictPass), false},
		{"reason set", feature, "switch", cmpNew(switches.VerdictPass, switches.Change{Key: "dark-mode", Status: switches.StatusDefaultOff, Reason: switches.ReasonRemoval}), false},
	} {
		err := specplan.CheckSwitchIntroduction(tc.p, tc.pr, tc.c)
		if (err == nil) != tc.want {
			t.Errorf("%s: err = %v, want ok=%v", tc.name, err, tc.want)
		}
		if err != nil && !errors.Is(err, specplan.ErrSwitchIntroduction) {
			t.Errorf("%s: err = %v does not wrap ErrSwitchIntroduction", tc.name, err)
		}
	}
}

func TestItem_FromRecordedRevision(t *testing.T) {
	t.Parallel()
	p := featurePlan()
	p.PRs[1].NonSwitchable = declared()
	p.PRs[2].BudgetJustification = "generated code"
	it, err := p.Item("store", "chg", 9, "rev1")
	if err != nil {
		t.Fatal(err)
	}
	if it.Change != "chg" || it.PR != 9 || it.Revision != "rev1" || it.BudgetJustification != "generated code" ||
		!cmp.Equal(it.CrossContracts, []string{"api/openapi.yaml"}) || it.NonSwitchable != nil {
		t.Errorf("item = %+v", it)
	}
	it, err = p.Item("ui", "chg", 10, "rev1")
	if err != nil || it.NonSwitchable == nil || !cmp.Equal(it.NonSwitchable.Paths, []string{"db/migrations/**"}) {
		t.Errorf("non-switchable item = %+v, %v", it, err)
	}
	if d := p.Declaration("ui", "chg", 10); d == nil || d.Change != "chg" || d.PR != 10 {
		t.Errorf("declaration = %+v", d)
	}
	if p.Declaration("store", "chg", 9) != nil || p.Declaration("nope", "c", 1) != nil {
		t.Error("a switchable or unknown pr has no declaration")
	}
	for name, f := range map[string]func() error{
		"unknown pr":      func() error { _, e := p.Item("nope", "c", 1, "r"); return e },
		"empty revision":  func() error { _, e := p.Item("ui", "c", 1, ""); return e },
		"number zero":     func() error { _, e := p.Item("ui", "c", 0, "r"); return e },
		"empty change":    func() error { _, e := p.Item("ui", "", 1, "r"); return e },
		"switchable zero": func() error { _, e := p.Item("store", "", 0, ""); return e },
	} {
		if err := f(); !errors.Is(err, specplan.ErrInvalid) {
			t.Errorf("%s: err = %v", name, err)
		}
	}
	// The returned paths are a copy.
	it, _ = p.Item("ui", "chg", 10, "rev1")
	it.NonSwitchable.Paths[0] = "x"
	if p.PRs[1].NonSwitchable.Paths[0] != "db/migrations/**" {
		t.Error("the item shares the plan's paths")
	}
}

func TestDecodePlan_RejectsUnknownAndDuplicateFields(t *testing.T) { // SEC-1
	t.Parallel()
	good, err := specplan.EncodePlan(featurePlan())
	if err != nil {
		t.Fatal(err)
	}
	s := string(good)
	for name, doc := range map[string]string{
		"unknown member":   strings.Replace(s, `{"kind"`, `{"extra":1,"kind"`, 1),
		"duplicate member": strings.Replace(s, `{"kind":"feature"`, `{"kind":"feature","kind":"task"`, 1),
		"wrong type":       strings.Replace(s, `"issue":42`, `"issue":"42"`, 1),
		"trailing data":    s + `{}`,
		"not json":         "nope",
		"nested unknown":   strings.Replace(s, `"id":"switch"`, `"id":"switch","layer":"e2e"`, 1),
		"case variant":     strings.Replace(s, `"kind"`, `"Kind"`, 1),
	} {
		if _, err := specplan.DecodePlan([]byte(doc)); !errors.Is(err, specplan.ErrInvalid) {
			t.Errorf("%s: err = %v, want ErrInvalid", name, err)
		}
	}
	big := `{"kind":"feature","key":"` + strings.Repeat("a", specplan.MaxDocumentBytes) + `"}`
	if _, err := specplan.DecodePlan([]byte(big)); !errors.Is(err, specplan.ErrTooLarge) {
		t.Errorf("oversized: err = %v", err)
	}
	if _, err := specplan.DecodeScenarios([]byte(big)); !errors.Is(err, specplan.ErrTooLarge) {
		t.Errorf("oversized scenarios: err = %v", err)
	}
}

func TestEncodePlan_RoundTripsDeterministically(t *testing.T) {
	t.Parallel()
	p := featurePlan()
	p.PRs[1].NonSwitchable = declared()
	p.PRs[1].NonSwitchable.Migration = &specplan.Migration{ID: "m1", Phase: "expand"}
	a, err := specplan.EncodePlan(p)
	if err != nil {
		t.Fatal(err)
	}
	b, _ := specplan.EncodePlan(p)
	if !bytes.Equal(a, b) {
		t.Error("encoding is not deterministic")
	}
	got, err := specplan.DecodePlan(a)
	if err != nil {
		t.Fatal(err)
	}
	if diff := cmp.Diff(p, got, cmpopts.EquateEmpty()); diff != "" {
		t.Errorf("round trip (-want +got):\n%s", diff)
	}
	c, _ := specplan.EncodePlan(got)
	if !bytes.Equal(a, c) {
		t.Error("re-encoding changed the document")
	}
}

func TestPlanRevision_Golden(t *testing.T) {
	t.Parallel()
	a, b := featurePlan(), featurePlan()
	b.Spec[0].Text = "Add the switch, differently."
	revs := []string{
		specplan.PlanRevision("R_1", "I_node", 1, a),
		specplan.PlanRevision("R_1", "I_node", 2, b),
		specplan.PlanRevision("R_1", "I_node", 3, a),
		specplan.PlanRevision("R_2", "I_node", 1, a),
		specplan.PlanRevision("R_1", "I_other", 1, a),
	}
	seen := map[string]bool{}
	for _, r := range revs {
		if len(r) != 64 || seen[r] {
			t.Errorf("revision %q is malformed or repeats", r)
		}
		seen[r] = true
	}
	if specplan.PlanRevision("R_1", "I_node", 1, a) != revs[0] {
		t.Error("not deterministic")
	}
	// Set-like lists do not depend on their order.
	c := featurePlan()
	c.ScenarioIDs = []string{"persist", "toggle"}
	c.PRs[2].DependsOn = []string{"switch"}
	if specplan.PlanRevision("R_1", "I_node", 1, c) != revs[0] {
		t.Error("the order of a set changed the revision")
	}
	sc := []specplan.Scenario{{ID: "toggle", Title: "t", Given: []string{"g"}, When: []string{"w"}, Then: []string{"t"}}}
	s1 := specplan.ScenarioRevision("github", "I_node", 1, sc)
	s2 := specplan.ScenarioRevision("github", "I_node", 2, sc)
	if s1 == s2 || len(s1) != 64 {
		t.Error("scenario revisions")
	}
	var sb strings.Builder
	for i, r := range revs {
		sb.WriteString([]string{"A seq1", "B seq2", "A seq3", "A other repo", "A other node"}[i] + " " + r + "\n")
	}
	sb.WriteString("scenarios seq1 " + s1 + "\n")
	golden(t, "digests.golden", sb.String())
}

func TestSpecFiles_Golden(t *testing.T) { // INT-5
	t.Parallel()
	p := featurePlan()
	p.PRs[1].NonSwitchable = declared()
	files, err := specplan.SpecFiles(featureMeta(), p)
	if err != nil {
		t.Fatal(err)
	}
	if len(files) != 2 || files[0].Path != ".lightsout/specs/dark-mode/spec.md" || files[1].Path != ".lightsout/specs/dark-mode/plan.json" {
		t.Fatalf("files = %+v", files)
	}
	golden(t, "spec.golden", string(files[0].Data))
	if _, err := specplan.DecodePlan(files[1].Data); err != nil {
		t.Errorf("plan.json does not decode: %v", err)
	}
}

func featureMeta() specplan.SpecMeta {
	return specplan.SpecMeta{
		Repo: "R_1", Issue: 42, PlanRevision: strings.Repeat("cd", 32), ScenarioRevision: scenRev,
		Scenarios: []specplan.Scenario{
			{ID: "toggle", Title: "Toggle the theme", Given: []string{"a signed-in user", "the dark theme is off"}, When: []string{"they press the toggle"}, Then: []string{"the page is dark"}},
			{ID: "persist", Title: "Remember it", Given: []string{"the dark theme is on"}, When: []string{"they reload"}, Then: []string{"the page is still dark"}},
		},
	}
}

func TestSpecFiles_EscapesUntrustedText(t *testing.T) { // INT-5, SEC-1
	t.Parallel()
	p := featurePlan()
	p.PRs[1].Title = "<script>alert(1)</script> @octocat [x](http://evil.example)"
	p.Spec[1].Text = "# heading\n@everyone <img src=x onerror=1>\n\n`code` | pipe | www.evil.example"
	m := featureMeta()
	m.Scenarios[0].Title = "@octocat *bold* <b>x</b>"
	m.Scenarios[0].Given = []string{"[click](http://evil.example) @team/admins"}
	files, err := specplan.SpecFiles(m, p)
	if err != nil {
		t.Fatal(err)
	}
	md := string(files[0].Data)
	for _, raw := range []string{"<script>", "<img", "<b>", "@octocat", "@everyone", "@team", "](http://", "www.evil", "\n# heading"} {
		if strings.Contains(md, raw) {
			t.Errorf("the spec contains %q unescaped:\n%s", raw, md)
		}
	}
}

func TestSpecFiles_RejectsMismatch(t *testing.T) {
	t.Parallel()
	p := featurePlan()
	for name, mut := range map[string]func(*specplan.SpecMeta){
		"revision":      func(m *specplan.SpecMeta) { m.ScenarioRevision = strings.Repeat("b", 64) },
		"scenario ids":  func(m *specplan.SpecMeta) { m.Scenarios = m.Scenarios[:1] },
		"issue":         func(m *specplan.SpecMeta) { m.Issue = 1 },
		"plan revision": func(m *specplan.SpecMeta) { m.PlanRevision = "" },
	} {
		m := featureMeta()
		mut(&m)
		if _, err := specplan.SpecFiles(m, p); !errors.Is(err, specplan.ErrInvalid) {
			t.Errorf("%s: err = %v", name, err)
		}
	}
	bad := featurePlan()
	bad.Key = "X"
	if _, err := specplan.SpecFiles(featureMeta(), bad); !errors.Is(err, specplan.ErrInvalid) {
		t.Errorf("invalid plan: %v", err)
	}
	// A task has no scenarios.
	tm := specplan.SpecMeta{Repo: "R_1", Issue: 7, PlanRevision: strings.Repeat("a", 64)}
	files, err := specplan.SpecFiles(tm, taskPlan())
	if err != nil || files[0].Path != ".lightsout/specs/issue-7/spec.md" {
		t.Errorf("task: %v %+v", err, files)
	}
	tm.Scenarios = featureMeta().Scenarios
	if _, err := specplan.SpecFiles(tm, taskPlan()); !errors.Is(err, specplan.ErrInvalid) {
		t.Errorf("task with scenarios: %v", err)
	}
}

func goodScenarios() []specplan.Scenario { return featureMeta().Scenarios }

func TestScenarios_GivenWhenThenNoLayer(t *testing.T) { // INT-21
	t.Parallel()
	if err := specplan.ValidateScenarios(goodScenarios()); err != nil {
		t.Fatal(err)
	}
	doc := `[{"id":"a","title":"t","given":["g"],"when":["w"],"then":["t"]}]`
	if _, err := specplan.DecodeScenarios([]byte(doc)); err != nil {
		t.Errorf("good document: %v", err)
	}
	withLayer := `[{"id":"a","title":"t","layer":"e2e","given":["g"],"when":["w"],"then":["t"]}]`
	if _, err := specplan.DecodeScenarios([]byte(withLayer)); !errors.Is(err, specplan.ErrInvalid) {
		t.Errorf("a layer member must be rejected: %v", err)
	}
	line := func(n int) string { return strings.Repeat("x", n) }
	for name, mut := range map[string]func(*specplan.Scenario){
		"bad id":       func(s *specplan.Scenario) { s.ID = "Bad" },
		"id leading -": func(s *specplan.Scenario) { s.ID = "-a" },
		"id too long":  func(s *specplan.Scenario) { s.ID = "a" + line(32) },
		"empty title":  func(s *specplan.Scenario) { s.Title = "" },
		"long title":   func(s *specplan.Scenario) { s.Title = line(201) },
		"title nl":     func(s *specplan.Scenario) { s.Title = "a\nb" },
		"no given":     func(s *specplan.Scenario) { s.Given = nil },
		"9 whens":      func(s *specplan.Scenario) { s.When = make([]string, 9) },
		"long line":    func(s *specplan.Scenario) { s.Then = []string{line(501)} },
		"empty line":   func(s *specplan.Scenario) { s.Then = []string{""} },
		"newline":      func(s *specplan.Scenario) { s.Then = []string{"a\nb"} },
		"control":      func(s *specplan.Scenario) { s.Then = []string{"a\x07"} },
		"bidi":         func(s *specplan.Scenario) { s.Then = []string{"a\xe2\x80\xae"} },
		"bad utf8":     func(s *specplan.Scenario) { s.Then = []string{"a\xff"} },
	} {
		sc := goodScenarios()
		mut(&sc[0])
		if err := specplan.ValidateScenarios(sc); !errors.Is(err, specplan.ErrInvalid) {
			t.Errorf("%s: err = %v", name, err)
		}
	}
	dup := goodScenarios()
	dup[1].ID = dup[0].ID
	if err := specplan.ValidateScenarios(dup); !errors.Is(err, specplan.ErrInvalid) {
		t.Errorf("duplicate ID: %v", err)
	}
	if err := specplan.ValidateScenarios(nil); !errors.Is(err, specplan.ErrInvalid) {
		t.Errorf("none: %v", err)
	}
	many := make([]specplan.Scenario, 33)
	for i := range many {
		many[i] = goodScenarios()[0]
		many[i].ID = "s" + string(rune('a'+i%26)) + string(rune('a'+i/26))
	}
	if err := specplan.ValidateScenarios(many); !errors.Is(err, specplan.ErrInvalid) {
		t.Errorf("33 scenarios: %v", err)
	}
	if err := specplan.ValidateScenarios(many[:32]); err != nil {
		t.Errorf("32 scenarios: %v", err)
	}
}

func TestNames_BranchNeverEqualsSpecRef(t *testing.T) { // INT-5
	t.Parallel()
	revs := []string{strings.Repeat("a", 64), strings.Repeat("0", 16), "907de4fff4bd46af" + strings.Repeat("1", 48), "short"}
	for _, id := range []string{"spec", "spec-907de4fff4bd46af", "pr", "a", "907de4fff4bd46af"} {
		b := specplan.BranchName("dark-mode", id)
		for _, rev := range revs {
			ref := specplan.SpecRef("dark-mode", rev)
			if b == ref || strings.HasPrefix(b, ref+"/") || strings.HasPrefix(ref, b+"/") {
				t.Errorf("branch %q and spec ref %q collide", b, ref)
			}
		}
	}
}

func TestDecode_ErrorNeverEchoesInput(t *testing.T) { // SEC-1
	t.Parallel()
	docs := map[string]string{
		"unknown member":  `{"SECRET_x": 1}`,
		"duplicate":       `{"spec": [], "spec": []}`,
		"wrong type":      `{"spec": "SECRET_x"}`,
		"trailing data":   `{"spec": []} SECRET_x`,
		"nested unknown":  `{"prs": [{"SECRET_x": 1}]}`,
		"scenario member": `[{"SECRET_x": 1}]`,
	}
	for name, doc := range docs {
		for fn, dec := range map[string]func([]byte) error{
			"plan":      func(b []byte) error { _, err := specplan.DecodePlan(b); return err },
			"scenarios": func(b []byte) error { _, err := specplan.DecodeScenarios(b); return err },
		} {
			err := dec([]byte(doc))
			if !errors.Is(err, specplan.ErrInvalid) {
				t.Errorf("%s/%s: err = %v, want ErrInvalid", name, fn, err)
				continue
			}
			for _, leak := range []string{"SECRET_x", "$.", `"prs"`, `"spec"`} {
				if strings.Contains(err.Error(), leak) {
					t.Errorf("%s/%s: error %q contains %q", name, fn, err, leak)
				}
			}
		}
	}
}

func TestSpecRef_DistinctForSharedPrefix(t *testing.T) { // INT-5
	t.Parallel()
	a := strings.Repeat("ab", 8) + strings.Repeat("0", 48)
	b := strings.Repeat("ab", 8) + strings.Repeat("1", 48)
	if specplan.SpecRef("dark-mode", a) == specplan.SpecRef("dark-mode", b) {
		t.Error("two revisions with the same first 16 digits share a ref")
	}
}

func TestSpecFiles_SpecMDHoldsEveryPlanField(t *testing.T) { // INT-5, SEC-1
	t.Parallel()
	pad := func(marker string, n int) string { return strings.Repeat("#", n-len(marker)) + marker }
	p := featurePlan()
	p.Spec[0].Text = pad("TAILSPEC", 4096)
	p.PRs[1].Title = pad("TAILPR", 200)
	longPath := strings.Repeat(strings.Repeat("a", 249)+"/", 5) + "TAILPATH"
	p.PRs[1].CrossContracts = []string{longPath}
	m := featureMeta()
	m.Scenarios[0].Title = pad("TAILTITLE", 200)
	m.Scenarios[0].Given = []string{pad("TAILGIVEN", 500)}
	m.Scenarios[0].When = []string{pad("TAILWHEN", 500)}
	m.Scenarios[0].Then = []string{pad("TAILTHEN", 500)}
	files, err := specplan.SpecFiles(m, p)
	if err != nil {
		t.Fatal(err)
	}
	md := string(files[0].Data)
	for _, marker := range []string{"TAILSPEC", "TAILPR", "TAILTITLE", "TAILGIVEN", "TAILWHEN", "TAILTHEN", "TAILPATH"} {
		if !strings.Contains(md, marker) {
			t.Errorf("spec.md lacks %s", marker)
		}
	}
	if strings.Contains(md, "…") {
		t.Error("spec.md carries a cut marker")
	}
}

func fixScenario() specplan.Scenario {
	return specplan.Scenario{
		ID: "rounds-half-up", Title: "The total rounds half up",
		Given: []string{"a cart whose total is 10.005"}, When: []string{"the shopper opens the cart"}, Then: []string{"the total shows 10.01"},
	}
}

func TestRenderFixSpec_Golden(t *testing.T) { // INT-17
	t.Parallel()
	got, err := specplan.RenderFixSpec(42, strings.Repeat("ab", 32), fixScenario(), "src/cart/total_test.go", "TestTotalRoundsHalfUp")
	if err != nil {
		t.Fatal(err)
	}
	golden(t, "fix-spec.golden", got)
	if specplan.FixSpecFile(42) != ".lightsout/specs/issue-42/fix.md" {
		t.Errorf("FixSpecFile = %q", specplan.FixSpecFile(42))
	}
}

func TestRenderFixSpec_RejectsAndEscapes(t *testing.T) { // INT-17, SEC-1
	t.Parallel()
	rev := strings.Repeat("ab", 32)
	good := fixScenario()
	hostile := fixScenario()
	hostile.Title = "## [x](http://evil) @user"
	tests := map[string]func() (string, error){
		"zero issue":     func() (string, error) { return specplan.RenderFixSpec(0, rev, good, "a_test.go", "T") },
		"short revision": func() (string, error) { return specplan.RenderFixSpec(1, "abc", good, "a_test.go", "T") },
		"bad scenario": func() (string, error) {
			s := good
			s.ID = "Bad ID"
			return specplan.RenderFixSpec(1, rev, s, "a_test.go", "T")
		},
		"traversing path": func() (string, error) { return specplan.RenderFixSpec(1, rev, good, "../a_test.go", "T") },
		"non-ASCII path":  func() (string, error) { return specplan.RenderFixSpec(1, rev, good, "caf\u00e9_test.go", "T") },
		"empty name":      func() (string, error) { return specplan.RenderFixSpec(1, rev, good, "a_test.go", "") },
		"newline in name": func() (string, error) { return specplan.RenderFixSpec(1, rev, good, "a_test.go", "T\n```") },
		"non-ASCII name":  func() (string, error) { return specplan.RenderFixSpec(1, rev, good, "a_test.go", "T\u202e") },
		"name over 256": func() (string, error) {
			return specplan.RenderFixSpec(1, rev, good, "a_test.go", strings.Repeat("T", 257))
		},
	}
	for name, f := range tests {
		if _, err := f(); err == nil {
			t.Errorf("%s: want an error", name)
		}
	}
	got, err := specplan.RenderFixSpec(1, rev, hostile, "a/#b_test.go", "Test`x`#1")
	if err != nil {
		t.Fatal(err)
	}
	for _, bad := range []string{"](http", "@user"} {
		if strings.Contains(got, bad) {
			t.Errorf("rendering holds unescaped %q:\n%s", bad, got)
		}
	}
	if strings.Count(got, "```") != 2 {
		t.Errorf("a value closed or opened a fence:\n%s", got)
	}
	fence := strings.Index(got, "```json")
	if fence < 0 || strings.Contains(got[fence:], "#") {
		t.Errorf("the machine block holds a raw #:\n%s", got)
	}
}

func TestRenderFixSpec_BacktickCannotCloseFence(t *testing.T) { // INT-17, SEC-1
	t.Parallel()
	name, path := "Test```x", "a/```_test.go"
	got, err := specplan.RenderFixSpec(1, strings.Repeat("ab", 32), fixScenario(), path, name)
	if err != nil {
		t.Fatal(err)
	}
	if n := strings.Count(got, "```"); n != 2 {
		t.Fatalf("fence count = %d, want 2:\n%s", n, got)
	}
	_, rest, _ := strings.Cut(got, "```json\n")
	block, _, _ := strings.Cut(rest, "\n```")
	var back struct {
		ReproducerPath string `json:"reproducer_path"`
		ReproducerName string `json:"reproducer_name"`
	}
	if err := json.Unmarshal([]byte(block), &back); err != nil {
		t.Fatalf("machine block: %v\n%s", err, block)
	}
	if back.ReproducerName != name || back.ReproducerPath != path {
		t.Errorf("block = %+v, want the original name and path", back)
	}
}
