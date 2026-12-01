// Copyright 2026 The Lightsout Authors
// SPDX-License-Identifier: Apache-2.0

package catalog_test

import (
	"bufio"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"flag"
	"fmt"
	"os"
	"slices"
	"strings"
	"testing"

	"github.com/google/go-cmp/cmp"

	"github.com/elliott-davis/lightsout/internal/catalog"
	"github.com/elliott-davis/lightsout/internal/holdout"
	"github.com/elliott-davis/lightsout/internal/intake"
)

var update = flag.Bool("update", false, "rewrite testdata/templates.golden")

const goldenPath = "testdata/templates.golden"

func newCatalog(t *testing.T) *catalog.Catalog {
	t.Helper()
	c, err := catalog.New()
	if err != nil {
		t.Fatal(err)
	}
	return c
}

func TestCatalog_ShipsEveryV1Role(t *testing.T) { // AGD-1
	t.Parallel()
	var got []string
	// The train conductor's answer format gained explicit hold and stop rules (REC-4).
	bumped := map[string]string{"train-conductor": "1.0.1"}
	for _, tmpl := range newCatalog(t).Templates() {
		got = append(got, tmpl.Name())
		wantVersion := "1.0.0"
		if v, ok := bumped[tmpl.Name()]; ok {
			wantVersion = v
		}
		if tmpl.Version() != wantVersion {
			t.Errorf("%s is version %s, want %s", tmpl.Name(), tmpl.Version(), wantVersion)
		}
	}
	want := []string{
		"coder", "contract-onboarder", "pr-reviewer", "qe", "rubber-duck", "scenario-reviewer", "security-reviewer",
		"spec-writer", "specialist-reviewer", "train-conductor",
	}
	if diff := cmp.Diff(want, got); diff != "" {
		t.Errorf("templates (-want +got):\n%s", diff)
	}
	for _, banned := range []string{"product-manager", "switch-janitor"} {
		if slices.Contains(got, banned) {
			t.Errorf("the catalog ships %s, which is not a v1 role", banned)
		}
	}
}

func TestCatalog_NamesMatchFactoryRoleConstants(t *testing.T) { // AGD-1
	t.Parallel()
	c := newCatalog(t)
	for _, name := range []string{
		intake.RoleSpecWriter, intake.RoleCoder, intake.RolePRReviewer, intake.RoleSecurityReviewer,
		string(holdout.RoleQE), string(holdout.RoleScenarioReviewer),
	} {
		if _, ok := c.ByName(name); !ok {
			t.Errorf("the catalog has no template for the factory role %q", name)
		}
	}
}

func TestCatalog_TemplateTable(t *testing.T) { // AGD-1, AGD-3
	t.Parallel()
	const (
		ro  = "repo:read issues:read pulls:read"
		rev = "repo:read issues:read pulls:read pulls:review checks:read"
	)
	want := map[string]struct {
		stage string
		block bool
		class string
		perms string
	}{
		"rubber-duck":         {"intake", false, "agent", ro},
		"spec-writer":         {"intake", false, "agent", ro},
		"coder":               {"verify", false, "agent", ro + " checks:read branch:push-own"},
		"pr-reviewer":         {"verify", true, "core-reviewer", rev},
		"security-reviewer":   {"verify", true, "core-reviewer", rev},
		"specialist-reviewer": {"verify", true, "specialist-reviewer", rev},
		"train-conductor":     {"union", true, "agent", ro + " checks:read"},
		"contract-onboarder":  {"onboarding", false, "agent", "repo:read checks:read"},
		"qe":                  {"intake", false, "agent", ro + " checks:read branch:push-own"},
		"scenario-reviewer":   {"intake", true, "agent", "repo:read issues:read"},
	}
	c := newCatalog(t)
	for name, w := range want {
		tmpl, ok := c.ByName(name)
		if !ok {
			t.Errorf("no template %s", name)
			continue
		}
		perms := strings.Fields(w.perms)
		slices.Sort(perms)
		if tmpl.Stage() != w.stage || tmpl.CanBlock() != w.block || tmpl.Class() != w.class || !slices.Equal(tmpl.Permissions(), perms) {
			t.Errorf("%s = stage %s block %t class %s perms %v, want %+v", name, tmpl.Stage(), tmpl.CanBlock(), tmpl.Class(), tmpl.Permissions(), w)
		}
	}
}

func TestCatalog_DigestIsBlobHash(t *testing.T) { // AGD-1, RUN-1
	t.Parallel()
	c := newCatalog(t)
	for _, tmpl := range c.Templates() {
		sum := sha256.Sum256(tmpl.Blob())
		if want := "sha256:" + hex.EncodeToString(sum[:]); tmpl.Digest() != want {
			t.Errorf("%s: digest %s is not the hash of its blob (%s)", tmpl.Name(), tmpl.Digest(), want)
		}
		if got, ok := c.Template(tmpl.Digest()); !ok || got.Name() != tmpl.Name() {
			t.Errorf("%s: Template(digest) = %v, %v", tmpl.Name(), got.Name(), ok)
		}
		// The blob is compact JSON with the documented fields in order, permissions sorted, and no trailing newline.
		var doc struct {
			Instructions string   `json:"instructions"`
			Permissions  []string `json:"permissions"`
		}
		blob := tmpl.Blob()
		if blob[len(blob)-1] == '\n' {
			t.Errorf("%s: the blob ends with a newline", tmpl.Name())
		}
		if err := json.Unmarshal(blob, &doc); err != nil {
			t.Fatalf("%s: blob is not JSON: %v", tmpl.Name(), err)
		}
		prefix := fmt.Sprintf(`{"apiVersion":"factory/v1alpha1","kind":"AgentTemplate","name":%q,"version":%q,"stage":%q,"canBlock":%t,"class":%q,"permissions":`,
			tmpl.Name(), tmpl.Version(), tmpl.Stage(), tmpl.CanBlock(), tmpl.Class())
		if !strings.HasPrefix(string(blob), prefix) {
			t.Errorf("%s: blob starts %q, want %q", tmpl.Name(), string(blob[:min(len(blob), len(prefix))]), prefix)
		}
		if !slices.IsSorted(doc.Permissions) || doc.Instructions != string(tmpl.Instructions()) {
			t.Errorf("%s: blob permissions are unsorted or its instructions differ", tmpl.Name())
		}
	}
}

func TestTemplate_AccessorsCopy(t *testing.T) { // AGD-1
	t.Parallel()
	tmpl, _ := newCatalog(t).ByName("coder")
	tmpl.Permissions()[0] = "mutated"
	tmpl.Instructions()[0] = 'X'
	tmpl.Blob()[0] = 'X'
	again, _ := newCatalog(t).ByName("coder")
	if tmpl.Permissions()[0] == "mutated" || tmpl.Instructions()[0] == 'X' || tmpl.Blob()[0] == 'X' {
		t.Error("an accessor returned the template's own memory")
	}
	if again.Digest() != tmpl.Digest() {
		t.Error("mutating a copy changed the template")
	}
}

// goldenLines renders the catalog as name@version digest lines.
func goldenLines(c *catalog.Catalog) []string {
	var out []string
	for _, tmpl := range c.Templates() {
		out = append(out, tmpl.Name()+"@"+tmpl.Version()+" "+tmpl.Digest())
	}
	return out
}

// mergeGolden returns the golden file to write for current. It refuses when a name@version line already in existing has
// a different digest: the blob changed without a version bump (NFR-2), and a rewritten golden would hide that.
func mergeGolden(existing, current []string) ([]string, error) {
	old := map[string]string{}
	for _, l := range existing {
		id, digest, _ := strings.Cut(l, " ")
		old[id] = digest
	}
	for _, l := range current {
		id, digest, _ := strings.Cut(l, " ")
		if prev, ok := old[id]; ok && prev != digest {
			return nil, fmt.Errorf("%s changed from %s to %s without a version bump: change the template's version", id, prev, digest)
		}
	}
	return slices.Clone(current), nil
}

func readGolden(t *testing.T) []string {
	t.Helper()
	f, err := os.Open(goldenPath)
	if errors.Is(err, os.ErrNotExist) {
		return nil
	}
	if err != nil {
		t.Fatal(err)
	}
	defer f.Close()
	var out []string
	sc := bufio.NewScanner(f)
	for sc.Scan() {
		if l := strings.TrimSpace(sc.Text()); l != "" {
			out = append(out, l)
		}
	}
	if err := sc.Err(); err != nil {
		t.Fatal(err)
	}
	return out
}

func TestCatalog_DigestsGolden(t *testing.T) { // AGD-1, NFR-2
	got := goldenLines(newCatalog(t))
	if *update {
		merged, err := mergeGolden(readGolden(t), got)
		if err != nil {
			t.Fatalf("refusing to update %s: %v", goldenPath, err)
		}
		if err := os.WriteFile(goldenPath, []byte(strings.Join(merged, "\n")+"\n"), 0o600); err != nil {
			t.Fatal(err)
		}
	}
	if diff := cmp.Diff(readGolden(t), got); diff != "" {
		t.Errorf("template digests differ from %s (-golden +got): a template changed, so every role's pin and qualification must move; bump its version, then run go test ./internal/catalog -update\n%s", goldenPath, diff)
	}
}

func TestCatalog_ChangedBlobNeedsVersionBump(t *testing.T) { // NFR-2
	t.Parallel()
	existing := []string{"coder@1.0.0 sha256:aaa", "qe@1.0.0 sha256:bbb"}
	if _, err := mergeGolden(existing, []string{"coder@1.0.0 sha256:ccc", "qe@1.0.0 sha256:bbb"}); err == nil {
		t.Error("a changed blob at the same version was accepted")
	}
	got, err := mergeGolden(existing, []string{"coder@1.0.1 sha256:ccc", "qe@1.0.0 sha256:bbb"})
	if err != nil {
		t.Fatalf("a changed blob with a version bump was refused: %v", err)
	}
	if diff := cmp.Diff([]string{"coder@1.0.1 sha256:ccc", "qe@1.0.0 sha256:bbb"}, got); diff != "" {
		t.Errorf("merged golden (-want +got):\n%s", diff)
	}
}

func TestCatalog_ReviewersAreReadOnly(t *testing.T) { // AGD-1, SEC-3
	t.Parallel()
	for _, tmpl := range newCatalog(t).Templates() {
		perms := tmpl.Permissions()
		push := slices.Contains(perms, "branch:push-own")
		switch tmpl.Name() {
		case "coder", "qe":
			if !push {
				t.Errorf("%s lacks branch:push-own", tmpl.Name())
			}
		default:
			if push {
				t.Errorf("%s holds branch:push-own: only the coder and QE push", tmpl.Name())
			}
		}
		if push && slices.Contains(perms, "pulls:review") {
			t.Errorf("%s holds both branch:push-own and pulls:review: it could approve its own change", tmpl.Name())
		}
	}
}

func TestCatalog_InstructionsStateTheRules(t *testing.T) { // SEC-1, AGD-1
	t.Parallel()
	for _, tmpl := range newCatalog(t).Templates() {
		text := strings.Join(strings.Fields(string(tmpl.Instructions())), " ")
		if !strings.Contains(text, "untrusted") {
			t.Errorf("%s: the instructions do not say that input is untrusted data", tmpl.Name())
		}
		if strings.Contains(text, "$") {
			t.Errorf("%s: the instructions have a dollar sign", tmpl.Name())
		}
	}
	c := newCatalog(t)
	duck, _ := c.ByName("rubber-duck")
	for _, f := range []string{"kind", "questions", "summary", "type", "affectedPaths", "related", "otherRepos", "children", "refusal"} {
		if !strings.Contains(string(duck.Instructions()), "`"+f+"`") {
			t.Errorf("the rubber duck's instructions lack the %s field", f)
		}
	}
	for _, name := range []string{"pr-reviewer", "security-reviewer", "specialist-reviewer"} {
		rev, _ := c.ByName(name)
		text := string(rev.Instructions())
		for _, f := range []string{"verdict", "findings", "path", "line", "invariant", "consequence", "verification", "evidence", "approve", "block", "comment", "P4"} {
			if !strings.Contains(text, f) {
				t.Errorf("%s: the instructions lack %q", name, f)
			}
		}
	}
	spec, _ := c.ByName("specialist-reviewer")
	if !strings.Contains(string(spec.Instructions()), "task prompt") {
		t.Error("the specialist template does not say its specialty comes from the task prompt")
	}
}

func TestCatalog_CoderInstructionsSayInnerLoopIsAdvisory(t *testing.T) { // AGT-1, AGT-8
	t.Parallel()
	coder, _ := newCatalog(t).ByName("coder")
	text := strings.Join(strings.Fields(string(coder.Instructions())), " ")
	for _, want := range []string{
		"advisory", "never gate results", "never report them as checks", "Push only to your own branch", "gate-of-record CI", "limited per change (COST-3)",
		"continue in CI mode", "digest and generation",
	} {
		if !strings.Contains(text, want) {
			t.Errorf("the coder instructions lack %q:\n%s", want, text)
		}
	}
	if strings.Contains(text, "$") {
		t.Error("the instructions have a dollar sign")
	}
}
