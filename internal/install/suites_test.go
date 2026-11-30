// Copyright 2026 The Lightsout Authors
// SPDX-License-Identifier: Apache-2.0

package install_test

import (
	"bytes"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"fmt"
	"regexp"
	"slices"
	"strings"
	"testing"

	"github.com/google/go-cmp/cmp"

	"github.com/elliott-davis/lightsout/internal/install"
	"github.com/elliott-davis/lightsout/internal/install/installtest"
)

// v2Tuple is the tuple digest of profile under the v2 encoding: no harness policy and the v2 domain line. It is
// written out here so a record made before v3 can be replayed against the v3 code.
func v2Tuple(t *testing.T, r install.RoleProfile) string {
	t.Helper()
	type tool struct {
		Name        string   `json:"name"`
		Version     string   `json:"version"`
		Permissions []string `json:"permissions"`
	}
	type credential struct {
		Host       string   `json:"host"`
		Name       string   `json:"name"`
		Operations []string `json:"operations"`
	}
	sorted := func(in []string) []string {
		out := slices.Clone(in)
		if out == nil {
			out = []string{}
		}
		slices.Sort(out)
		return out
	}
	var tools []tool
	for _, x := range r.Profile.Tools {
		tools = append(tools, tool{x.Name, x.Version, sorted(x.Permissions)})
	}
	slices.SortFunc(tools, func(a, b tool) int { return strings.Compare(a.Name, b.Name) })
	var creds []credential
	for _, g := range r.GatewayCredentials {
		creds = append(creds, credential{g.Host, g.Name, sorted(g.Operations)})
	}
	if creds == nil {
		creds = []credential{}
	}
	type harness struct {
		Name    string `json:"name"`
		Version string `json:"version"`
		Digest  string `json:"digest"`
	}
	p := r.Profile
	var buf bytes.Buffer
	enc := json.NewEncoder(&buf)
	enc.SetEscapeHTML(false)
	err := enc.Encode(struct {
		Role     string  `json:"role"`
		Manifest string  `json:"manifest"`
		Tmpl     string  `json:"template"`
		Image    string  `json:"image"`
		Harness  harness `json:"harness"`
		Model    struct {
			Name     string `json:"name"`
			Revision string `json:"revision"`
		} `json:"model"`
		Endpoint string       `json:"endpoint"`
		Tools    []tool       `json:"tools"`
		Egress   []string     `json:"egress"`
		Creds    []credential `json:"credentials"`
	}{
		Role: r.Name, Manifest: r.Manifest, Tmpl: p.Template.Digest, Image: p.Runtime.Image,
		Harness: harness{p.Harness.Name, p.Harness.Version, p.Harness.Digest},
		Model: struct {
			Name     string `json:"name"`
			Revision string `json:"revision"`
		}{p.Model.Name, p.Model.Revision},
		Endpoint: p.Endpoint.Digest, Tools: tools, Egress: sorted(r.Egress.Hosts), Creds: creds,
	})
	if err != nil {
		t.Fatal(err)
	}
	sum := sha256.Sum256([]byte("lightsout/qualification-tuple/v2\n" + strings.TrimSuffix(buf.String(), "\n")))
	return "sha256:" + hex.EncodeToString(sum[:])
}

func TestAdmit_V2DomainRecordDenied(t *testing.T) { // NFR-2
	t.Parallel()
	valid := validYAML(t)
	coder, _ := mustParse(t, valid).Role("coder")
	v2 := v2Tuple(t, coder)
	if v2 == coder.TupleDigest() {
		t.Fatal("the v2 and v3 tuple digests of the same profile are equal")
	}
	// A genuine, signed pass over the v2 encoding of the same profile does not admit under v3.
	data, _ := installtest.Encode(qualifier().Record(v2, install.ResultPass))
	c, store := configWithRecord(t, valid, data)
	wantDenied(t, c.Admit(t.Context(), "coder", store), install.ReasonTupleMismatch)
}

func recordWith(tuple, result, suite string) []byte {
	rec := qualifier().Record(tuple, result)
	rec.SuiteRevision = suite
	rec = qualifier().Sign(rec)
	data, _ := installtest.Encode(rec)
	return data
}

const otherSuite = "7c7c7c7c7c7c7c7c7c7c7c7c7c7c7c7c7c7c7c7c7c7c7c7c7c7c7c7c7c7c7c7c"

func TestAdmit_SuiteNotAccepted(t *testing.T) { // NFR-2
	t.Parallel()
	valid := validYAML(t)
	coder, _ := mustParse(t, valid).Role("coder")
	// A genuine, signed pass for the right tuple, from a suite revision the install does not list.
	c, store := configWithRecord(t, valid, recordWith(coder.TupleDigest(), install.ResultPass, otherSuite))
	wantDenied(t, c.Admit(t.Context(), "coder", store), install.ReasonSuiteNotAccepted)
}

func TestAdmit_ReasonOrderStable(t *testing.T) { // NFR-2
	t.Parallel()
	valid := validYAML(t)
	coder, _ := mustParse(t, valid).Role("coder")
	reviewer, _ := mustParse(t, valid).Role("pr-reviewer")
	// The order is: signature, then suite-not-accepted, then failed, then tuple-mismatch. A record that is failed, from
	// an unaccepted suite and for the wrong tuple is therefore suite-not-accepted.
	tests := []struct {
		name                      string
		failed, badSuite, badTupl bool
		want                      install.Reason
	}{
		{"all three", true, true, true, install.ReasonSuiteNotAccepted},
		{"failed and unaccepted suite", true, true, false, install.ReasonSuiteNotAccepted},
		{"unaccepted suite and wrong tuple", false, true, true, install.ReasonSuiteNotAccepted},
		{"failed and wrong tuple", true, false, true, install.ReasonFailed},
		{"failed only", true, false, false, install.ReasonFailed},
		{"unaccepted suite only", false, true, false, install.ReasonSuiteNotAccepted},
		{"wrong tuple only", false, false, true, install.ReasonTupleMismatch},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			t.Parallel()
			tuple, result, suite := coder.TupleDigest(), install.ResultPass, installtest.SuiteRevision
			if tt.badTupl {
				tuple = reviewer.TupleDigest()
			}
			if tt.failed {
				result = install.ResultFail
			}
			if tt.badSuite {
				suite = otherSuite
			}
			c, store := configWithRecord(t, valid, recordWith(tuple, result, suite))
			wantDenied(t, c.Admit(t.Context(), "coder", store), tt.want)
		})
	}
}

func TestAdmit_OldRecordStillAdmits(t *testing.T) { // NFR-2
	t.Parallel()
	valid := validYAML(t)
	coder, _ := mustParse(t, valid).Role("coder")
	rec := qualifier().Record(coder.TupleDigest(), install.ResultPass)
	rec.QualifiedAt = "2001-01-01T00:00:00Z"
	data, _ := installtest.Encode(qualifier().Sign(rec))
	c, store := configWithRecord(t, valid, data)
	if err := c.Admit(t.Context(), "coder", store); err != nil {
		t.Errorf("a pass qualified in 2001 is denied: %v (a record has no expiry)", err)
	}
}

func TestConfig_RegisteredGatesSortedCopy(t *testing.T) { // NFR-2
	t.Parallel()
	cfg := mustParse(t, validYAML(t))
	got := cfg.RegisteredGates()
	if len(got) != 3 {
		t.Fatalf("RegisteredGates has %d entries, want 3", len(got))
	}
	for i := 1; i < len(got); i++ {
		a, b := got[i-1], got[i]
		if a.ProducerID+"|"+string(a.WorkflowID)+"|"+a.CheckID > b.ProducerID+"|"+string(b.WorkflowID)+"|"+b.CheckID {
			t.Errorf("entries %d and %d are out of order", i-1, i)
		}
	}
	got[0].CheckID = "mutated"
	if diff := cmp.Diff(cfg.RegisteredGates()[0].CheckID == "mutated", false); diff != "" {
		t.Error("RegisteredGates returned the registry itself, not a copy")
	}
	suites := cfg.QualificationSuites()
	suites[0].Revision = "mutated"
	if cfg.QualificationSuites()[0].Revision == "mutated" {
		t.Error("QualificationSuites returned the config's own slice")
	}
}

// suitesBlock matches the fixture's qualificationSuites block: a list of flow-style entries.
var suitesBlock = regexp.MustCompile(`(?m)^qualificationSuites:\n( {2}- .*\n)+`)

// withSuites replaces the fixture's qualificationSuites block.
func withSuites(t *testing.T, block string) string {
	t.Helper()
	valid := validYAML(t)
	if !suitesBlock.MatchString(valid) {
		t.Fatal("the fixture lacks the qualificationSuites block")
	}
	return suitesBlock.ReplaceAllLiteralString(valid, block)
}

// suiteEntry is one entry of a qualificationSuites block.
func suiteEntry(template, revision string) string {
	return fmt.Sprintf("  - { template: %q, revision: %q }\n", template, revision)
}

func fieldsOf(ps []install.Problem) string {
	var parts []string
	for _, p := range ps {
		parts = append(parts, fmt.Sprintf("[%s]%s", p.Code, p.Field))
	}
	return strings.Join(parts, " ")
}

func TestParse_QualificationSuitesMissing(t *testing.T) { // NFR-2
	t.Parallel()
	ps := problemsOf(t, withSuites(t, ""))
	if !has(ps, install.CodeSchema, "") && !has(ps, install.CodeSchema, "/") {
		t.Errorf("problems %s lack a schema problem for the missing list", fieldsOf(ps))
	}
}

func TestParse_QualificationSuitesEmpty(t *testing.T) { // NFR-2
	t.Parallel()
	wantProblem(t, withSuites(t, "qualificationSuites: []\n"), install.CodeSchema, "/qualificationSuites")
}

func TestParse_QualificationSuitesDuplicate(t *testing.T) { // NFR-2
	t.Parallel()
	template, _ := coderPins(t)
	entry := suiteEntry(template, installtest.SuiteRevision)
	ps := problemsOf(t, withSuites(t, "qualificationSuites:\n"+entry+entry))
	if !has(ps, install.CodeSchema, "/qualificationSuites") {
		t.Errorf("problems %s lack the schema duplicate problem", fieldsOf(ps))
	}
	// The same revision for another template is not a duplicate.
	other := "sha256:" + strings.Repeat("9", 64)
	if cfg := mustParse(t, withSuites(t, "qualificationSuites:\n"+entry+suiteEntry(other, installtest.SuiteRevision))); len(cfg.QualificationSuites()) != 2 {
		t.Errorf("one revision for two templates parsed to %d entries", len(cfg.QualificationSuites()))
	}
}

func TestParse_QualificationSuitesBadHex(t *testing.T) { // NFR-2
	t.Parallel()
	template, _ := coderPins(t)
	for name, bad := range map[string]string{
		"short":        "abc",
		"uppercase":    strings.Repeat("A", 64),
		"not hex":      strings.Repeat("g", 64),
		"65 digits":    strings.Repeat("a", 65),
		"40 hex (git)": strings.Repeat("a", 40),
	} {
		t.Run(name, func(t *testing.T) {
			t.Parallel()
			wantProblem(t, withSuites(t, "qualificationSuites:\n"+suiteEntry(template, bad)), install.CodeSchema, "/qualificationSuites/0/revision")
		})
	}
}

func TestParse_QualificationSuitesBadTemplate(t *testing.T) { // NFR-2
	t.Parallel()
	for name, bad := range map[string]string{
		"no prefix": strings.Repeat("a", 64),
		"short":     "sha256:abc",
		"empty":     "",
	} {
		t.Run(name, func(t *testing.T) {
			t.Parallel()
			wantProblem(t, withSuites(t, "qualificationSuites:\n"+suiteEntry(bad, installtest.SuiteRevision)), install.CodeSchema, "/qualificationSuites/0/template")
		})
	}
}

func TestParse_QualificationSuitesOldStringForm(t *testing.T) { // NFR-2
	t.Parallel()
	// The pre-binding form, a bare revision, no longer parses.
	ps := problemsOf(t, withSuites(t, "qualificationSuites:\n  - \""+installtest.SuiteRevision+"\"\n"))
	if !has(ps, install.CodeSchema, "/qualificationSuites/0") {
		t.Errorf("problems %s lack a schema problem for a bare revision", fieldsOf(ps))
	}
}

func TestParse_QualificationSuites65Entries(t *testing.T) { // NFR-2
	t.Parallel()
	template, _ := coderPins(t)
	build := func(n int) string {
		var b strings.Builder
		b.WriteString("qualificationSuites:\n")
		for i := range n {
			b.WriteString(suiteEntry(template, fmt.Sprintf("%064x", i+1)))
		}
		return b.String()
	}
	wantProblem(t, withSuites(t, build(65)), install.CodeSchema, "/qualificationSuites")
	if cfg := mustParse(t, withSuites(t, build(64))); len(cfg.QualificationSuites()) != 64 {
		t.Errorf("64 entries parsed to %d", len(cfg.QualificationSuites()))
	}
}

func TestAdmit_SuiteRevisionOfAnotherTemplateDenied(t *testing.T) { // NFR-2
	t.Parallel()
	valid := validYAML(t)
	cfg := mustParse(t, valid)
	coder, _ := cfg.Role("coder")
	reviewer, _ := cfg.Role("pr-reviewer")
	// The install accepts otherSuite for the PR reviewer's template only.
	doc := withSuites(t, "qualificationSuites:\n"+
		suiteEntry(coder.Profile.Template.Digest, installtest.SuiteRevision)+
		suiteEntry(reviewer.Profile.Template.Digest, otherSuite))
	// A genuine, signed pass over the coder's tuple, from the suite of the other template.
	c, store := configWithRecord(t, doc, recordWith(coder.TupleDigest(), install.ResultPass, otherSuite))
	wantDenied(t, c.Admit(t.Context(), "coder", store), install.ReasonSuiteNotAccepted)
	// The same revision admits the role whose template it is accepted for.
	store = installtest.NewStore()
	c = mustParse(t, strings.Replace(doc, reviewer.Qualification, store.Put(recordWith(reviewer.TupleDigest(), install.ResultPass, otherSuite)), 1))
	if err := c.Admit(t.Context(), "pr-reviewer", store); err != nil {
		t.Errorf("the reviewer, whose template accepts the revision, is denied: %v", err)
	}
}

func TestAdmit_FortyHexSuiteRevisionRefused(t *testing.T) { // NFR-2
	t.Parallel()
	valid := validYAML(t)
	coder, _ := mustParse(t, valid).Role("coder")
	forty := strings.Repeat("5a", 20)
	// The install does not list it (the schema refuses it), and the record check refuses a record that carries it.
	wantProblem(t, withSuites(t, "qualificationSuites:\n"+suiteEntry(coder.Profile.Template.Digest, forty)), install.CodeSchema, "/qualificationSuites/0/revision")
	data := recordWith(coder.TupleDigest(), install.ResultPass, forty)
	c, store := configWithRecord(t, valid, data)
	if err := c.Admit(t.Context(), "coder", store); err == nil {
		t.Error("a record with a 40 hex suite revision admits")
	}
}

func TestParse_HarnessPolicyRequired(t *testing.T) { // NFR-2
	t.Parallel()
	_, policy := coderPins(t)
	valid := validYAML(t)
	t.Run("missing", func(t *testing.T) {
		t.Parallel()
		doc := strings.Replace(valid, `, policy: "`+policy+`"`, "", 1)
		wantProblem(t, doc, install.CodeSchema, "/roles/coder/profile/harness")
	})
	t.Run("not a digest", func(t *testing.T) {
		t.Parallel()
		doc := strings.Replace(valid, `policy: "`+policy+`"`, `policy: "latest"`, 1)
		wantProblem(t, doc, install.CodeSchema, "/roles/coder/profile/harness/policy")
	})
}

func TestToolPermissions_MatchSchemaVocabulary(t *testing.T) { // AGD-1
	t.Parallel()
	var schema map[string]any
	if err := json.Unmarshal(install.SchemaJSON(), &schema); err != nil {
		t.Fatal(err)
	}
	// Find the permission enum: the only enum that lists "pulls:review".
	var found []string
	var walk func(v any)
	walk = func(v any) {
		switch x := v.(type) {
		case map[string]any:
			if enum, ok := x["enum"].([]any); ok {
				var vals []string
				for _, e := range enum {
					s, _ := e.(string)
					vals = append(vals, s)
				}
				if slices.Contains(vals, "pulls:review") {
					found = vals
				}
			}
			for _, c := range x {
				walk(c)
			}
		case []any:
			for _, c := range x {
				walk(c)
			}
		}
	}
	walk(schema)
	if diff := cmp.Diff(slices.Sorted(slices.Values(found)), slices.Sorted(slices.Values(install.ToolPermissions()))); diff != "" {
		t.Errorf("install.ToolPermissions differs from the schema enum (-schema +code):\n%s", diff)
	}
}
