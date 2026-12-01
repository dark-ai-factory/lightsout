// Copyright 2026 The Lightsout Authors
// SPDX-License-Identifier: Apache-2.0

package catalog_test

import (
	"os"
	"slices"
	"strings"
	"testing"

	"github.com/google/go-cmp/cmp"

	"github.com/elliott-davis/lightsout/internal/catalog"
	"github.com/elliott-davis/lightsout/internal/install"
)

const fixtureRevision = "d4d4d4d4d4d4d4d4d4d4d4d4d4d4d4d4d4d4d4d4"

func fixtureDoc(t *testing.T) string {
	t.Helper()
	data, err := os.ReadFile("../install/testdata/valid.yaml")
	if err != nil {
		t.Fatal(err)
	}
	return string(data)
}

func parseDoc(t *testing.T, doc string) *install.Config {
	t.Helper()
	cfg, err := install.Parse([]byte(doc))
	if err != nil {
		t.Fatalf("Parse: %v", err)
	}
	cfg, err = cfg.WithRevision(fixtureRevision)
	if err != nil {
		t.Fatal(err)
	}
	return cfg
}

// pinRole rewrites the template digest of role in the fixture to digest, and accepts a suite for it when the fixture
// does not, so that only the check under test reports a problem.
func pinRole(t *testing.T, doc, role, digest string) string {
	t.Helper()
	cfg := parseDoc(t, doc)
	p, ok := cfg.Role(role)
	if !ok {
		t.Fatalf("no role %s", role)
	}
	start := strings.Index(doc, "\n  "+role+":\n")
	if start < 0 {
		t.Fatalf("no block for role %s in the fixture", role)
	}
	old := p.Profile.Template.Digest
	i := strings.Index(doc[start:], old)
	if i < 0 {
		t.Fatalf("the block of %s does not hold its template digest", role)
	}
	i += start
	doc = doc[:i] + digest + doc[i+len(old):]
	if !strings.Contains(doc, `{ template: "`+digest+`"`) {
		const head = "\nqualificationSuites:\n"
		at := strings.Index(doc, head)
		if at < 0 {
			t.Fatal("no qualificationSuites in the fixture")
		}
		at += len(head)
		doc = doc[:at] + `  - { template: "` + digest + `", revision: "` + strings.Repeat("5a", 32) + `" }` + "\n" + doc[at:]
	}
	return doc
}

func digestOf(t *testing.T, name string) string {
	t.Helper()
	tmpl, ok := newCatalog(t).ByName(name)
	if !ok {
		t.Fatalf("no template %s", name)
	}
	return tmpl.Digest()
}

// sourceFunc adapts a function to catalog.Source.
type sourceFunc func(digest string) (catalog.Template, bool)

func (f sourceFunc) Template(digest string) (catalog.Template, bool) { return f(digest) }

func codes(ps []catalog.Problem) []string {
	var out []string
	for _, p := range ps {
		out = append(out, p.Role+":"+p.Code)
	}
	return out
}

func TestCheckInstall_ProductionDigests(t *testing.T) { // AGD-1
	t.Parallel()
	cfg := parseDoc(t, fixtureDoc(t))
	ps, err := catalog.CheckInstall(cfg, newCatalog(t))
	if err != nil {
		t.Fatal(err)
	}
	if len(ps) != 0 {
		t.Errorf("the fixture has problems: %v", ps)
	}
}

func TestCheck_Arguments(t *testing.T) { // AGD-1
	t.Parallel()
	cfg := parseDoc(t, fixtureDoc(t))
	c := newCatalog(t)
	for name, f := range map[string]func() error{
		"nil config role": func() error { _, err := catalog.CheckRole(nil, "coder", c); return err },
		"nil source role": func() error { _, err := catalog.CheckRole(cfg, "coder", nil); return err },
		"nil config inst": func() error { _, err := catalog.CheckInstall(nil, c); return err },
		"nil source inst": func() error { _, err := catalog.CheckInstall(cfg, nil); return err },
	} {
		if f() == nil {
			t.Errorf("%s: no error", name)
		}
	}
}

func TestCheckRole_UnknownTemplate(t *testing.T) { // AGD-1
	t.Parallel()
	cfg := parseDoc(t, fixtureDoc(t))
	empty := sourceFunc(func(string) (catalog.Template, bool) { return catalog.Template{}, false })
	ps, err := catalog.CheckRole(cfg, "coder", empty)
	if err != nil {
		t.Fatal(err)
	}
	if diff := cmp.Diff([]string{"coder:template-unknown"}, codes(ps)); diff != "" {
		t.Errorf("problems (-want +got):\n%s", diff)
	}
	// A role the install does not enable has no template either.
	ps, _ = catalog.CheckRole(cfg, "nobody", newCatalog(t))
	if diff := cmp.Diff([]string{"nobody:template-unknown"}, codes(ps)); diff != "" {
		t.Errorf("problems (-want +got):\n%s", diff)
	}
}

func TestCheckRole_SourceReturnsWrongTemplate(t *testing.T) { // NFR-2, SEC-9
	t.Parallel()
	cfg := parseDoc(t, fixtureDoc(t))
	c := newCatalog(t)
	coder, _ := c.ByName("coder")
	// A hostile source that answers every digest with the coder's template, whose own digest is genuine.
	liar := sourceFunc(func(string) (catalog.Template, bool) { return coder, true })
	ps, err := catalog.CheckRole(cfg, "pr-reviewer", liar)
	if err != nil {
		t.Fatal(err)
	}
	if diff := cmp.Diff([]string{"pr-reviewer:template-digest-mismatch"}, codes(ps)); diff != "" {
		t.Errorf("problems (-want +got):\n%s", diff)
	}
	// The zero template does not verify either.
	zero := sourceFunc(func(string) (catalog.Template, bool) { return catalog.Template{}, true })
	ps, _ = catalog.CheckRole(cfg, "coder", zero)
	if diff := cmp.Diff([]string{"coder:template-digest-mismatch"}, codes(ps)); diff != "" {
		t.Errorf("zero template problems (-want +got):\n%s", diff)
	}
}

func TestCheckRole_RoleOnAnotherRolesTemplate(t *testing.T) { // AGD-1
	t.Parallel()
	doc := pinRole(t, fixtureDoc(t), "coder", digestOf(t, "qe"))
	ps, err := catalog.CheckRole(parseDoc(t, doc), "coder", newCatalog(t))
	if err != nil {
		t.Fatal(err)
	}
	if diff := cmp.Diff([]string{"coder:template-role"}, codes(ps)); diff != "" {
		t.Errorf("problems (-want +got):\n%s", diff)
	}
}

func TestCheckRole_SpecialistOutsideKnownAgents(t *testing.T) { // AGD-3
	t.Parallel()
	doc := pinRole(t, fixtureDoc(t), "coder", digestOf(t, "specialist-reviewer"))
	ps, err := catalog.CheckRole(parseDoc(t, doc), "coder", newCatalog(t))
	if err != nil {
		t.Fatal(err)
	}
	// The coder also holds branch:push-own, which the reviewer template does not allow.
	if diff := cmp.Diff([]string{"coder:permission-exceeds", "coder:template-role"}, codes(ps)); diff != "" {
		t.Errorf("problems (-want +got):\n%s", diff)
	}
}

func TestCheckRole_KnownAgentOnNonSpecialistTemplate(t *testing.T) { // AGD-3
	t.Parallel()
	tests := []struct {
		name  string
		role  string
		build func(t *testing.T) string
	}{
		{"scenario-reviewer", "scenario-reviewer", func(t *testing.T) string {
			t.Helper()
			doc := strings.ReplaceAll(fixtureDoc(t), "payments-specialist", "scenario-reviewer")
			return pinRole(t, doc, "scenario-reviewer", digestOf(t, "scenario-reviewer"))
		}},
		{"pr-reviewer", "pr-reviewer", func(t *testing.T) string {
			t.Helper()
			return strings.Replace(fixtureDoc(t), "knownAgents: [payments-specialist]", "knownAgents: [pr-reviewer]", 1)
		}},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			t.Parallel()
			cfg := parseDoc(t, tt.build(t))
			baseline, err := cfg.Baseline()
			if err != nil {
				t.Fatal(err)
			}
			if !slices.Contains(baseline.KnownAgents, tt.role) {
				t.Fatalf("%s is not a known agent: %v", tt.role, baseline.KnownAgents)
			}
			ps, err := catalog.CheckRole(cfg, tt.role, newCatalog(t))
			if err != nil {
				t.Fatal(err)
			}
			if !slices.Contains(codes(ps), tt.role+":template-role") {
				t.Errorf("problems = %v, want template-role", codes(ps))
			}
		})
	}
}

func TestVerifyRole_ReturnsTheVerifiedTemplate(t *testing.T) { // NFR-2, AGT-7
	t.Parallel()
	cfg := parseDoc(t, fixtureDoc(t))
	tmpl, ps, err := catalog.VerifyRole(cfg, "coder", newCatalog(t))
	if err != nil || len(ps) != 0 {
		t.Fatalf("VerifyRole = %v, %v", ps, err)
	}
	if want := digestOf(t, "coder"); tmpl.Digest() != want {
		t.Errorf("template digest = %s, want %s", tmpl.Digest(), want)
	}
	zero := sourceFunc(func(string) (catalog.Template, bool) { return catalog.Template{}, true })
	if tmpl, _, _ := catalog.VerifyRole(cfg, "coder", zero); tmpl.Digest() != "" {
		t.Errorf("a template that did not verify was returned: %s", tmpl.Digest())
	}
}

func TestVerifyRole_CandidateWithoutRevision(t *testing.T) { // NFR-2, AGT-7
	t.Parallel()
	doc := fixtureDoc(t)
	noRev, err := install.Parse([]byte(doc))
	if err != nil {
		t.Fatal(err)
	}
	withRev := parseDoc(t, doc)
	c := newCatalog(t)
	for _, role := range []string{"coder", "pr-reviewer"} {
		gotT, gotP, err := catalog.VerifyRole(noRev, role, c)
		if err != nil {
			t.Fatalf("%s without a revision: %v", role, err)
		}
		wantT, wantP, err := catalog.VerifyRole(withRev, role, c)
		if err != nil {
			t.Fatal(err)
		}
		if gotT.Digest() != wantT.Digest() || !slices.Equal(codes(gotP), codes(wantP)) {
			t.Errorf("%s: candidate = %s %v, with revision = %s %v", role, gotT.Digest(), codes(gotP), wantT.Digest(), codes(wantP))
		}
	}
}

func TestCheckInstall_KnownAgentNotOnSpecialist(t *testing.T) { // AGD-3
	t.Parallel()
	doc := pinRole(t, fixtureDoc(t), "payments-specialist", digestOf(t, "coder"))
	ps, err := catalog.CheckInstall(parseDoc(t, doc), newCatalog(t))
	if err != nil {
		t.Fatal(err)
	}
	// The specialist also holds pulls:review, which the coder template does not allow.
	if diff := cmp.Diff([]string{"payments-specialist:permission-exceeds", "payments-specialist:template-role"}, codes(ps)); diff != "" {
		t.Errorf("problems (-want +got):\n%s", diff)
	}
}

func TestCheckRole_TemplateWithoutAcceptedSuite(t *testing.T) { // AGD-1, AGT-7
	t.Parallel()
	doc := fixtureDoc(t)
	coder := parseDoc(t, doc)
	p, _ := coder.Role("coder")
	pinned := p.Profile.Template.Digest
	line := `  - { template: "` + pinned + `", revision: "` + strings.Repeat("5a", 32) + `" }` + "\n"
	if !strings.Contains(doc, line) {
		t.Fatal("the fixture does not accept a suite for the coder's template in the expected form")
	}
	ps, err := catalog.CheckRole(parseDoc(t, strings.Replace(doc, line, "", 1)), "coder", newCatalog(t))
	if err != nil {
		t.Fatal(err)
	}
	if diff := cmp.Diff([]string{"coder:suite-missing"}, codes(ps)); diff != "" {
		t.Errorf("problems (-want +got):\n%s", diff)
	}
	// The unmodified fixture accepts a suite for it.
	if ps, _ = catalog.CheckRole(parseDoc(t, doc), "coder", newCatalog(t)); len(ps) != 0 {
		t.Errorf("the fixture's coder has problems: %v", codes(ps))
	}
}

func TestCheckRole_PermissionExceedsTemplate(t *testing.T) { // AGD-1, SEC-3
	t.Parallel()
	doc := fixtureDoc(t)
	// issues:comment is in the install vocabulary but in no template.
	doc = strings.Replace(doc, `{ name: go, version: "1.27", permissions: ["repo:read"] }`, `{ name: go, version: "1.27", permissions: ["repo:read", "issues:comment"] }`, 1)
	ps, err := catalog.CheckRole(parseDoc(t, doc), "coder", newCatalog(t))
	if err != nil {
		t.Fatal(err)
	}
	if diff := cmp.Diff([]string{"coder:permission-exceeds"}, codes(ps)); diff != "" {
		t.Errorf("problems (-want +got):\n%s", diff)
	}
	// A reviewer template does not allow pushing, even though the install would allow the role to hold it.
	doc = fixtureDoc(t)
	rev := strings.Index(doc, "\n  pr-reviewer:\n")
	doc = doc[:rev] + strings.Replace(doc[rev:], `permissions: ["repo:read"] }`, `permissions: ["repo:read", "issues:comment"] }`, 1)
	ps, _ = catalog.CheckRole(parseDoc(t, doc), "pr-reviewer", newCatalog(t))
	if diff := cmp.Diff([]string{"pr-reviewer:permission-exceeds"}, codes(ps)); diff != "" {
		t.Errorf("reviewer problems (-want +got):\n%s", diff)
	}
}

func TestCheckRole_CoreReviewersDistinctFromCoder(t *testing.T) { // AGD-3, AGT-2
	t.Parallel()
	for _, role := range []string{"pr-reviewer", "security-reviewer"} {
		doc := pinRole(t, fixtureDoc(t), role, digestOf(t, "coder"))
		ps, err := catalog.CheckRole(parseDoc(t, doc), role, newCatalog(t))
		if err != nil {
			t.Fatal(err)
		}
		if diff := cmp.Diff([]string{role + ":reviewer-template", role + ":template-role"}, codes(ps)); diff != "" {
			t.Errorf("%s problems (-want +got):\n%s", role, diff)
		}
	}
	// The security reviewer on the PR reviewer's template is wrong too.
	doc := pinRole(t, fixtureDoc(t), "security-reviewer", digestOf(t, "pr-reviewer"))
	ps, _ := catalog.CheckRole(parseDoc(t, doc), "security-reviewer", newCatalog(t))
	if diff := cmp.Diff([]string{"security-reviewer:reviewer-template", "security-reviewer:template-role"}, codes(ps)); diff != "" {
		t.Errorf("problems (-want +got):\n%s", diff)
	}
}

func TestCheckRole_BadSpecialistDoesNotAffectCoder(t *testing.T) { // AGD-1
	t.Parallel()
	doc := pinRole(t, fixtureDoc(t), "payments-specialist", "sha256:"+strings.Repeat("9", 64))
	cfg := parseDoc(t, doc)
	c := newCatalog(t)
	if ps, err := catalog.CheckRole(cfg, "coder", c); err != nil || len(ps) != 0 {
		t.Errorf("the coder has problems %v, %v because of the specialist", ps, err)
	}
	ps, err := catalog.CheckInstall(cfg, c)
	if err != nil {
		t.Fatal(err)
	}
	if diff := cmp.Diff([]string{"payments-specialist:template-unknown"}, codes(ps)); diff != "" {
		t.Errorf("problems (-want +got):\n%s", diff)
	}
}

func TestCheckInstall_ProblemsAreSorted(t *testing.T) { // AGD-1
	t.Parallel()
	doc := pinRole(t, fixtureDoc(t), "coder", digestOf(t, "qe"))
	doc = pinRole(t, doc, "security-reviewer", digestOf(t, "coder"))
	ps, err := catalog.CheckInstall(parseDoc(t, doc), newCatalog(t))
	if err != nil {
		t.Fatal(err)
	}
	want := []string{"coder:template-role", "security-reviewer:reviewer-template", "security-reviewer:template-role"}
	if diff := cmp.Diff(want, codes(ps)); diff != "" {
		t.Errorf("problems (-want +got):\n%s", diff)
	}
}
