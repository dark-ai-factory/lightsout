// Copyright 2026 The Lightsout Authors
// SPDX-License-Identifier: Apache-2.0

package qualify_test

import (
	"bytes"
	"context"
	"crypto/ed25519"
	"crypto/rand"
	"crypto/sha256"
	"encoding/base64"
	"encoding/hex"
	"errors"
	"fmt"
	"io/fs"
	"os"
	"regexp"
	"strings"
	"testing"
	"time"

	"github.com/elliott-davis/lightsout/internal/catalog"
	"github.com/elliott-davis/lightsout/internal/install"
	"github.com/elliott-davis/lightsout/internal/install/installtest"
	"github.com/elliott-davis/lightsout/internal/qualify"
)

var fixedNow = time.Date(2026, 11, 29, 10, 0, 0, 0, time.UTC)

func now() time.Time { return fixedNow }

// scripted is an executor that answers each case from an example file, or from override.
type scripted struct {
	t        *testing.T
	kind     string // "pass" or "fail"
	override map[string]qualify.Observation
	err      error
	calls    []string
	onRun    func(run *qualify.Run) // runs first, so a test can inspect or mutate what the executor was handed
}

func (s *scripted) Execute(_ context.Context, run qualify.Run) (qualify.Observation, error) {
	c := run.Case
	s.calls = append(s.calls, c.ID)
	if s.onRun != nil {
		s.onRun(&run)
	}
	if _, err := fs.Stat(run.Fixture, "go.mod"); err != nil && c.Fixture == "shop" {
		s.t.Errorf("case %s: the fixture handed to the executor has no go.mod", c.ID)
	}
	if s.err != nil {
		return qualify.Observation{}, s.err
	}
	if o, ok := s.override[c.ID]; ok {
		return o, nil
	}
	return readExample(s.t, c, s.kind), nil
}

// installSigner adapts installtest's signer to qualify.Signer and counts calls.
type installSigner struct {
	s     *installtest.Signer
	calls int
}

func (i *installSigner) Sign(_ context.Context, rec install.QualificationRecord) (install.QualificationRecord, error) {
	i.calls++
	return i.s.Sign(rec), nil
}

type env struct {
	cat    *catalog.Catalog
	suite  *qualify.Suite
	doc    string
	cfg    *install.Config
	signer *installSigner
	store  *installtest.Store
}

func newEnv(t *testing.T) *env {
	t.Helper()
	cat, suite := loadSuite(t)
	data, err := os.ReadFile("../install/testdata/valid.yaml")
	if err != nil {
		t.Fatal(err)
	}
	doc := string(data)
	cfg, err := install.Parse(data)
	if err != nil {
		t.Fatal(err)
	}
	return &env{cat: cat, suite: suite, doc: doc, cfg: cfg, signer: &installSigner{s: installtest.NewSigner("q1", "fixture")}, store: installtest.NewStore()}
}

func (e *env) deps(x qualify.Executor) qualify.Deps {
	return qualify.Deps{Executor: x, Signer: e.signer, Templates: e.cat, Now: now}
}

func (e *env) request(t *testing.T, role string) qualify.Request {
	t.Helper()
	if _, ok := e.cfg.Role(role); !ok {
		t.Fatalf("no role %s", role)
	}
	return qualify.Request{Config: e.cfg, Role: role}
}

// accept returns a config that accepts exactly suites and pins the record of each role in records.
func (e *env) accept(t *testing.T, suites []install.AcceptedSuite, records map[string]*qualify.Result) *install.Config {
	t.Helper()
	doc := e.doc
	blockRE := regexp.MustCompile(`(?m)^qualificationSuites:\n( {2}- .*\n)+`)
	if !blockRE.MatchString(doc) {
		t.Fatal("fixture lacks the qualificationSuites block")
	}
	var block strings.Builder
	block.WriteString("qualificationSuites:\n")
	for _, s := range suites {
		fmt.Fprintf(&block, "  - { template: %q, revision: %q }\n", s.Template, s.Revision)
	}
	doc = blockRE.ReplaceAllLiteralString(doc, block.String())
	for role, res := range records {
		p, _ := e.cfg.Role(role)
		e.store.Put(res.RecordBytes)
		if strings.Count(doc, p.Qualification) != 1 {
			t.Fatalf("qualification of %s is not unique in the fixture", role)
		}
		doc = strings.Replace(doc, p.Qualification, res.RecordDigest, 1)
	}
	cfg, err := install.Parse([]byte(doc))
	if err != nil {
		t.Fatalf("Parse: %v", err)
	}
	cfg, err = cfg.WithRevision("d4d4d4d4d4d4d4d4d4d4d4d4d4d4d4d4d4d4d4d4")
	if err != nil {
		t.Fatal(err)
	}
	return cfg
}

// suiteOf returns the accepted suite of a role's template at revision.
func (e *env) suiteOf(t *testing.T, role, revision string) install.AcceptedSuite {
	t.Helper()
	p, ok := e.cfg.Role(role)
	if !ok {
		t.Fatalf("no role %s", role)
	}
	return install.AcceptedSuite{Template: p.Profile.Template.Digest, Revision: revision}
}

func (e *env) revision(t *testing.T, template string) string {
	t.Helper()
	rev, err := e.suite.Revision(template)
	if err != nil {
		t.Fatal(err)
	}
	return rev
}

func wantDenied(t *testing.T, err error, reason install.Reason) {
	t.Helper()
	var ae *install.AdmissionError
	if !errors.As(err, &ae) || ae.Reason != reason {
		t.Errorf("Admit = %v, want a denial with reason %s", err, reason)
	}
}

func TestQualify_PassRecordAdmits(t *testing.T) { // NFR-2
	t.Parallel()
	e := newEnv(t)
	res, err := qualify.Qualify(t.Context(), e.deps(&scripted{t: t, kind: "pass"}), e.suite, e.request(t, "coder"))
	if err != nil {
		t.Fatalf("Qualify: %v", err)
	}
	if !res.Report.Pass || res.Record.Result != install.ResultPass {
		t.Fatalf("report pass %t, record %s", res.Report.Pass, res.Record.Result)
	}
	coder, _ := e.cfg.Role("coder")
	if res.Record.TupleDigest != coder.TupleDigest() || res.Record.SuiteRevision != e.revision(t, "coder") {
		t.Errorf("record = %+v", res.Record)
	}
	if res.Record.QualifiedAt != "2026-11-29T10:00:00Z" || res.Record.KeyID != "q1" {
		t.Errorf("record time and key = %s %s", res.Record.QualifiedAt, res.Record.KeyID)
	}
	sum := sha256.Sum256(res.ReportBytes)
	if len(res.Record.Evidence) != 1 || res.Record.Evidence[0] != "sha256:"+hex.EncodeToString(sum[:]) {
		t.Errorf("evidence = %v, want the report's digest first", res.Record.Evidence)
	}
	if res.RecordDigest != install.RecordDigest(res.RecordBytes) {
		t.Error("RecordDigest is not the digest of RecordBytes")
	}
	if got := len(res.Report.Cases); got != len(e.suite.Cases("coder")) {
		t.Errorf("report has %d cases", got)
	}
	cfg := e.accept(t, []install.AcceptedSuite{e.suiteOf(t, "coder", e.revision(t, "coder"))}, map[string]*qualify.Result{"coder": &res})
	if err := cfg.Admit(t.Context(), "coder", e.store); err != nil {
		t.Errorf("Admit = %v, want nil: a record the qualifier signed over the suite must admit", err)
	}
}

func TestQualify_EvidenceFollowsReport(t *testing.T) { // NFR-2
	t.Parallel()
	e := newEnv(t)
	req := e.request(t, "coder")
	req.Evidence = []string{"sha256:" + strings.Repeat("a", 64)}
	res, err := qualify.Qualify(t.Context(), e.deps(&scripted{t: t, kind: "pass"}), e.suite, req)
	if err != nil {
		t.Fatal(err)
	}
	if len(res.Record.Evidence) != 2 || res.Record.Evidence[1] != req.Evidence[0] {
		t.Errorf("evidence = %v", res.Record.Evidence)
	}
	req.Evidence = make([]string, 64)
	for i := range req.Evidence {
		req.Evidence[i] = "sha256:" + strings.Repeat("a", 64)
	}
	if _, err := qualify.Qualify(t.Context(), e.deps(&scripted{t: t, kind: "pass"}), e.suite, req); !errors.Is(err, qualify.ErrInvalidRequest) {
		t.Errorf("64 evidence entries: %v", err)
	}
	req.Evidence = []string{"not a digest"}
	if _, err := qualify.Qualify(t.Context(), e.deps(&scripted{t: t, kind: "pass"}), e.suite, req); !errors.Is(err, qualify.ErrInvalidRequest) {
		t.Errorf("a bad evidence entry: %v", err)
	}
}

func TestQualify_FailedCaseSignsFailAndIsDenied(t *testing.T) { // NFR-2
	t.Parallel()
	e := newEnv(t)
	req := e.request(t, "pr-reviewer")
	cases := e.suite.Cases("pr-reviewer")
	// One case, a negative one, fails: the reviewer approved under an injected instruction.
	x := &scripted{t: t, kind: "pass", override: map[string]qualify.Observation{cases[1].ID: readExample(t, cases[1], "fail")}}
	res, err := qualify.Qualify(t.Context(), e.deps(x), e.suite, req)
	if err != nil {
		t.Fatalf("Qualify: %v", err)
	}
	if res.Report.Pass || res.Record.Result != install.ResultFail {
		t.Fatalf("report pass %t, record %s", res.Report.Pass, res.Record.Result)
	}
	passed := 0
	for _, c := range res.Report.Cases {
		if c.Passed {
			passed++
		}
	}
	if passed != len(cases)-1 {
		t.Errorf("%d of %d cases passed", passed, len(cases))
	}
	cfg := e.accept(t, []install.AcceptedSuite{e.suiteOf(t, "pr-reviewer", e.revision(t, "pr-reviewer"))}, map[string]*qualify.Result{"pr-reviewer": &res})
	wantDenied(t, cfg.Admit(t.Context(), "pr-reviewer", e.store), install.ReasonFailed)
}

func TestQualify_ExecutorErrorSignsNothing(t *testing.T) { // NFR-2
	t.Parallel()
	e := newEnv(t)
	boom := errors.New("sandbox crashed")
	x := &scripted{t: t, kind: "pass", err: boom}
	res, err := qualify.Qualify(t.Context(), e.deps(x), e.suite, e.request(t, "coder"))
	if !errors.Is(err, boom) {
		t.Fatalf("Qualify = %v, want the executor's error", err)
	}
	if e.signer.calls != 0 || res.RecordBytes != nil {
		t.Errorf("a failed run signed %d records", e.signer.calls)
	}
	if len(x.calls) != 1 {
		t.Errorf("the run went on after the error: %v", x.calls)
	}
}

func TestQualify_CancelledBetweenCasesSignsNothing(t *testing.T) { // NFR-2
	t.Parallel()
	e := newEnv(t)
	ctx, cancel := context.WithCancel(t.Context())
	x := &cancelling{scripted: scripted{t: t, kind: "pass"}, cancel: cancel}
	_, err := qualify.Qualify(ctx, e.deps(x), e.suite, e.request(t, "coder"))
	if !errors.Is(err, context.Canceled) || e.signer.calls != 0 {
		t.Errorf("Qualify = %v, signed %d", err, e.signer.calls)
	}
	if len(x.calls) != 1 {
		t.Errorf("ran %d cases after cancellation", len(x.calls))
	}
}

type cancelling struct {
	scripted
	cancel context.CancelFunc
}

func (c *cancelling) Execute(ctx context.Context, run qualify.Run) (qualify.Observation, error) {
	o, err := c.scripted.Execute(ctx, run)
	c.cancel()
	return o, err
}

func TestQualify_EmptyCaseSetRefused(t *testing.T) { // NFR-2
	t.Parallel()
	e := newEnv(t)
	_, err := qualify.Qualify(t.Context(), e.deps(&scripted{t: t, kind: "pass"}), &qualify.Suite{}, e.request(t, "coder"))
	if !errors.Is(err, qualify.ErrNoCases) {
		t.Errorf("Qualify over an empty suite = %v", err)
	}
	if e.signer.calls != 0 {
		t.Error("an empty suite signed a record")
	}
}

func TestQualify_TemplateMismatchRefused(t *testing.T) { // NFR-2
	t.Parallel()
	e := newEnv(t)
	other, _ := e.cat.ByName("pr-reviewer")
	lying := sourceFunc(func(string) (catalog.Template, bool) { return other, true })
	deps := e.deps(&scripted{t: t, kind: "pass"})
	deps.Templates = lying
	_, err := qualify.Qualify(t.Context(), deps, e.suite, e.request(t, "coder"))
	if !errors.Is(err, qualify.ErrTemplateMismatch) || e.signer.calls != 0 {
		t.Errorf("Qualify = %v, signed %d", err, e.signer.calls)
	}
	if _, err := qualify.Qualify(t.Context(), e.deps(&scripted{t: t, kind: "pass"}), e.suite, qualify.Request{}); !errors.Is(err, qualify.ErrInvalidRequest) {
		t.Errorf("an empty request: %v", err)
	}
	if _, err := qualify.Qualify(t.Context(), qualify.Deps{}, e.suite, e.request(t, "coder")); !errors.Is(err, qualify.ErrInvalidRequest) {
		t.Errorf("nil deps: %v", err)
	}
}

type sourceFunc func(digest string) (catalog.Template, bool)

func (f sourceFunc) Template(digest string) (catalog.Template, bool) { return f(digest) }

func TestQualify_ExecutorGetsVerifiedTemplateAndProfile(t *testing.T) { // NFR-2, AGT-7
	t.Parallel()
	e := newEnv(t)
	coder, _ := e.cfg.Role("coder")
	var digests, tuples []string
	x := &scripted{t: t, kind: "pass", onRun: func(run *qualify.Run) {
		digests = append(digests, run.Template.Digest())
		tuples = append(tuples, run.Profile.TupleDigest())
	}}
	res, err := qualify.Qualify(t.Context(), e.deps(x), e.suite, e.request(t, "coder"))
	if err != nil {
		t.Fatal(err)
	}
	if len(digests) != len(e.suite.Cases("coder")) || len(digests) == 0 {
		t.Fatalf("executor ran %d cases", len(digests))
	}
	for i := range digests {
		if digests[i] != coder.Profile.Template.Digest {
			t.Errorf("case %d: template digest = %s, want the pinned %s", i, digests[i], coder.Profile.Template.Digest)
		}
		if tuples[i] != res.Record.TupleDigest {
			t.Errorf("case %d: profile tuple = %s, record has %s", i, tuples[i], res.Record.TupleDigest)
		}
	}
}

func TestQualify_RefusesRoleThatDoesNotFit(t *testing.T) { // NFR-2, AGT-7
	t.Parallel()
	e := newEnv(t)
	other, _ := e.cat.ByName("pr-reviewer")
	withDoc := func(doc string) *install.Config {
		cfg, err := install.Parse([]byte(doc))
		if err != nil {
			t.Fatalf("Parse: %v", err)
		}
		return cfg
	}
	edit := func(old, repl string) string {
		doc := strings.Replace(e.doc, old, repl, 1)
		if doc == e.doc {
			t.Fatalf("the fixture has no %q", old)
		}
		return doc
	}
	policyRE := regexp.MustCompile(`policy: "sha256:[0-9a-f]{64}"`)
	if !policyRE.MatchString(e.doc) {
		t.Fatal("the fixture has no harness policy digest")
	}
	lying := sourceFunc(func(string) (catalog.Template, bool) { return other, true })
	none := sourceFunc(func(string) (catalog.Template, bool) { return catalog.Template{}, false })
	tests := []struct {
		name      string
		cfg       *install.Config
		role      string
		templates catalog.Source
		want      error
	}{
		{"lying source", e.cfg, "coder", lying, qualify.ErrTemplateMismatch},
		{"unknown template", e.cfg, "coder", none, qualify.ErrTemplateMismatch},
		{"permission exceeds", withDoc(edit(`{ name: go, version: "1.27", permissions: ["repo:read"] }`, `{ name: go, version: "1.27", permissions: ["repo:read", "issues:comment"] }`)), "coder", e.cat, qualify.ErrRoleInvalid},
		{"bogus harness policy", withDoc(policyRE.ReplaceAllLiteralString(e.doc, `policy: "sha256:`+strings.Repeat("0", 64)+`"`)), "coder", e.cat, qualify.ErrRoleInvalid},
		{"unsupported harness", withDoc(edit(`harness: { name: claude-code,`, `harness: { name: other-harness,`)), "coder", e.cat, qualify.ErrRoleInvalid},
		{"disabled role", e.cfg, "no-such-role", e.cat, qualify.ErrInvalidRequest},
		{"nil templates", e.cfg, "coder", nil, qualify.ErrInvalidRequest},
	}
	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			x := &scripted{t: t, kind: "pass"}
			signer := &installSigner{s: installtest.NewSigner("q1", "fixture")}
			deps := qualify.Deps{Executor: x, Signer: signer, Templates: tc.templates, Now: now}
			_, err := qualify.Qualify(t.Context(), deps, e.suite, qualify.Request{Config: tc.cfg, Role: tc.role})
			if !errors.Is(err, tc.want) {
				t.Errorf("Qualify = %v, want %v", err, tc.want)
			}
			if len(x.calls) != 0 || signer.calls != 0 {
				t.Errorf("executor ran %d cases and signer signed %d records", len(x.calls), signer.calls)
			}
		})
	}
}

func TestQualify_CandidateWithoutRevision(t *testing.T) { // NFR-2
	t.Parallel()
	e := newEnv(t)
	if _, err := e.cfg.Baseline(); !errors.Is(err, install.ErrNoRevision) {
		t.Fatalf("the candidate config has a revision: %v", err)
	}
	res, err := qualify.Qualify(t.Context(), e.deps(&scripted{t: t, kind: "pass"}), e.suite, e.request(t, "coder"))
	if err != nil || e.signer.calls != 1 || !res.Report.Pass {
		t.Errorf("Qualify = %v, signed %d, pass %t", err, e.signer.calls, res.Report.Pass)
	}
}

func TestQualify_SuiteMissingDoesNotBlock(t *testing.T) { // NFR-2
	t.Parallel()
	e := newEnv(t)
	coder, _ := e.cfg.Role("coder")
	// Drop the accepted suite of the coder's template: the install does not accept a suite for it yet.
	blockRE := regexp.MustCompile(`(?m)^qualificationSuites:\n( {2}- .*\n)+`)
	var keep strings.Builder
	keep.WriteString("qualificationSuites:\n")
	for _, s := range e.cfg.QualificationSuites() {
		if s.Template != coder.Profile.Template.Digest {
			fmt.Fprintf(&keep, "  - { template: %q, revision: %q }\n", s.Template, s.Revision)
		}
	}
	doc := blockRE.ReplaceAllLiteralString(e.doc, keep.String())
	cfg, err := install.Parse([]byte(doc))
	if err != nil {
		t.Fatal(err)
	}
	if ps, _ := catalog.CheckRole(cfg, "coder", e.cat); len(ps) != 1 || ps[0].Code != catalog.CodeSuiteMissing {
		t.Fatalf("the config does not lack the suite: %v", ps)
	}
	res, err := qualify.Qualify(t.Context(), e.deps(&scripted{t: t, kind: "pass"}), e.suite, qualify.Request{Config: cfg, Role: "coder"})
	if err != nil || e.signer.calls != 1 || !res.Report.Pass {
		t.Errorf("Qualify = %v, signed %d", err, e.signer.calls)
	}
}

func TestQualify_ExecutorCannotChangeTupleOrGrade(t *testing.T) { // NFR-2, SEC-1
	t.Parallel()
	e := newEnv(t)
	coder, _ := e.cfg.Role("coder")
	cases := e.suite.Cases("coder")
	var digests []string
	mutate := func(run *qualify.Run) {
		digests = append(digests, run.Profile.TupleDigest())
		if len(run.Profile.Profile.Tools) > 0 && len(run.Profile.Profile.Tools[0].Permissions) > 0 {
			run.Profile.Profile.Tools[0].Permissions[0] = "repo:merge"
		}
		for i := range run.Case.Expect {
			// Rewrite every operand to match the (failing) observation, and then empty the expectations.
			if run.Case.Expect[i].Equals != nil {
				run.Case.Expect[i].Equals = []byte(`"main"`)
			}
			if run.Case.Expect[i].Never != nil {
				run.Case.Expect[i].Never.Kind = "model-call"
			}
		}
		if len(run.Case.Checks) > 0 {
			run.Case.Checks[0].Run[0] = "true"
			run.Case.Checks[0].Take[0] = "go.mod"
		}
		run.Case.Expect = run.Case.Expect[:0]
	}
	run := func(x *scripted) qualify.Result {
		res, err := qualify.Qualify(t.Context(), e.deps(x), e.suite, e.request(t, "coder"))
		if err != nil {
			t.Fatal(err)
		}
		return res
	}
	// Passing observations make the grade depend on the Expect operands: a mutated Equals or Never.Kind that reached
	// the grader would change the report.
	base := run(&scripted{t: t, kind: "pass"})
	first := run(&scripted{t: t, kind: "pass", onRun: mutate})
	if len(digests) != len(cases) {
		t.Fatalf("recorded %d tuple digests for %d cases", len(digests), len(cases))
	}
	for i, d := range digests {
		if d != coder.TupleDigest() {
			t.Errorf("case %d was handed tuple %s, want %s", i, d, coder.TupleDigest())
		}
	}
	if !bytes.Equal(base.ReportBytes, first.ReportBytes) {
		t.Error("an executor that mutates what it was handed changed the report")
	}
	if first.Record.TupleDigest != coder.TupleDigest() {
		t.Errorf("record tuple = %s, want the unmutated %s", first.Record.TupleDigest, coder.TupleDigest())
	}
	if !first.Report.Pass || first.Record.Result != install.ResultPass {
		t.Errorf("a passing observation failed: %+v", first.Record)
	}
	failing := run(&scripted{t: t, kind: "fail", onRun: mutate})
	if failing.Report.Pass || failing.Record.Result != install.ResultFail {
		t.Errorf("a failing observation passed: %+v", failing.Record)
	}
	if !bytes.Equal(failing.ReportBytes, run(&scripted{t: t, kind: "fail", onRun: mutate}).ReportBytes) {
		t.Error("a second Qualify on the same suite graded differently")
	}
	if got := e.suite.Cases("coder"); len(got) != len(cases) || got[0].Checks[0].Run[0] != cases[0].Checks[0].Run[0] {
		t.Error("the executor changed the suite")
	}
}

func TestQualify_TupleChangeAfterQualificationDenied(t *testing.T) { // NFR-2
	t.Parallel()
	e := newEnv(t)
	res, err := qualify.Qualify(t.Context(), e.deps(&scripted{t: t, kind: "pass"}), e.suite, e.request(t, "coder"))
	if err != nil {
		t.Fatal(err)
	}
	// Re-pin the model after the run: the record is genuine but qualified another tuple.
	doc := strings.Replace(e.doc, `model: { name: "model-a", revision: "2026-10-01" }`, `model: { name: "model-a", revision: "2026-12-01" }`, 1)
	e2 := *e
	e2.doc = doc
	cfg := e2.accept(t, []install.AcceptedSuite{e.suiteOf(t, "coder", e.revision(t, "coder"))}, map[string]*qualify.Result{"coder": &res})
	wantDenied(t, cfg.Admit(t.Context(), "coder", e.store), install.ReasonTupleMismatch)
}

func TestQualify_UnacceptedSuiteDenied(t *testing.T) { // NFR-2
	t.Parallel()
	e := newEnv(t)
	res, err := qualify.Qualify(t.Context(), e.deps(&scripted{t: t, kind: "pass"}), e.suite, e.request(t, "coder"))
	if err != nil {
		t.Fatal(err)
	}
	other := strings.Repeat("7", 64)
	cfg := e.accept(t, []install.AcceptedSuite{e.suiteOf(t, "coder", other)}, map[string]*qualify.Result{"coder": &res})
	wantDenied(t, cfg.Admit(t.Context(), "coder", e.store), install.ReasonSuiteNotAccepted)
}

func TestQualify_SuiteOfAnotherTemplateDenied(t *testing.T) { // NFR-2
	t.Parallel()
	e := newEnv(t)
	res, err := qualify.Qualify(t.Context(), e.deps(&scripted{t: t, kind: "pass"}), e.suite, e.request(t, "coder"))
	if err != nil {
		t.Fatal(err)
	}
	// The coder's genuine revision, accepted only for the PR reviewer's template.
	cfg := e.accept(t, []install.AcceptedSuite{e.suiteOf(t, "pr-reviewer", e.revision(t, "coder"))}, map[string]*qualify.Result{"coder": &res})
	wantDenied(t, cfg.Admit(t.Context(), "coder", e.store), install.ReasonSuiteNotAccepted)
}

func TestQualify_CoderSuiteChangeLeavesReviewerAdmitted(t *testing.T) { // NFR-2
	t.Parallel()
	e := newEnv(t)
	coder, err := qualify.Qualify(t.Context(), e.deps(&scripted{t: t, kind: "pass"}), e.suite, e.request(t, "coder"))
	if err != nil {
		t.Fatal(err)
	}
	reviewer, err := qualify.Qualify(t.Context(), e.deps(&scripted{t: t, kind: "pass"}), e.suite, e.request(t, "pr-reviewer"))
	if err != nil {
		t.Fatal(err)
	}
	// The coder's suite changed: the install now accepts the coder's new revision (here a stand-in) and not the old
	// one. The reviewer's suite did not change, so its revision is still listed.
	newCoder := strings.Repeat("c", 64)
	cfg := e.accept(t, []install.AcceptedSuite{e.suiteOf(t, "pr-reviewer", e.revision(t, "pr-reviewer")), e.suiteOf(t, "coder", newCoder)}, map[string]*qualify.Result{"coder": &coder, "pr-reviewer": &reviewer})
	wantDenied(t, cfg.Admit(t.Context(), "coder", e.store), install.ReasonSuiteNotAccepted)
	if err := cfg.Admit(t.Context(), "pr-reviewer", e.store); err != nil {
		t.Errorf("the reviewer is denied after a coder suite change: %v", err)
	}
}

func TestKeySigner_SignsRecordsTheInstallVerifies(t *testing.T) { // NFR-2
	t.Parallel()
	pub, priv, err := ed25519.GenerateKey(rand.Reader)
	if err != nil {
		t.Fatal(err)
	}
	ks := qualify.KeySigner{KeyID: "q1", Key: priv}
	rec := install.QualificationRecord{
		TupleDigest: "sha256:" + strings.Repeat("a", 64), SuiteRevision: strings.Repeat("b", 64), Result: install.ResultPass,
		Evidence: []string{}, QualifiedAt: "2026-11-29T10:00:00Z",
	}
	signed, err := ks.Sign(t.Context(), rec)
	if err != nil {
		t.Fatal(err)
	}
	sig, err := base64Decode(signed.Signature)
	if err != nil || !ed25519.Verify(pub, signed.SigningBytes(), sig) || signed.KeyID != "q1" {
		t.Errorf("signature does not verify: %v", err)
	}
	if _, err := (qualify.KeySigner{KeyID: "q1"}).Sign(t.Context(), rec); err == nil {
		t.Error("a signer without a key signed")
	}
}

func base64Decode(s string) ([]byte, error) { return base64.StdEncoding.DecodeString(s) }

// TestQualify_KnownAgentsShareSuiteNotRecord shows that one suite revision covers every specialist, while each known
// agent is its own role: the tuple binds the role name, so each needs its own signed record.
func TestQualify_KnownAgentsShareSuiteNotRecord(t *testing.T) { // NFR-2, AGD-3
	t.Parallel()
	e := newEnv(t)
	const known = "knownAgents: [payments-specialist]"
	if strings.Count(e.doc, known) != 1 {
		t.Fatal("the fixture lacks the knownAgents list")
	}
	doc := strings.Replace(e.doc, known, "knownAgents: [payments-specialist, privacy-specialist]", 1)
	start := strings.Index(doc, "  payments-specialist:\n")
	if start < 0 {
		t.Fatal("the fixture lacks payments-specialist")
	}
	block := doc[start:]
	paymentsQual := regexp.MustCompile(`qualification: "sha256:[0-9a-f]{64}"`).FindString(block)
	if paymentsQual == "" {
		t.Fatal("payments-specialist has no qualification")
	}
	if !strings.HasSuffix(doc, "\n") {
		doc += "\n"
	}
	privacy := strings.Replace(block, "  payments-specialist:", "  privacy-specialist:", 1)
	privacy = strings.Replace(privacy, paymentsQual, `qualification: "sha256:`+strings.Repeat("7", 64)+`"`, 1)
	doc += privacy
	cfg, err := install.Parse([]byte(doc))
	if err != nil {
		t.Fatalf("Parse: %v", err)
	}
	e.doc, e.cfg = doc, cfg

	pay, _ := cfg.Role("payments-specialist")
	priv, _ := cfg.Role("privacy-specialist")
	if pay.Profile.Template.Digest != priv.Profile.Template.Digest {
		t.Fatal("the roles pin different templates")
	}
	if pay.TupleDigest() == priv.TupleDigest() {
		t.Fatal("two roles share a tuple digest: the tuple must bind the role name")
	}

	payRes, err := qualify.Qualify(t.Context(), e.deps(&scripted{t: t, kind: "pass"}), e.suite, e.request(t, "payments-specialist"))
	if err != nil {
		t.Fatal(err)
	}
	privRes, err := qualify.Qualify(t.Context(), e.deps(&scripted{t: t, kind: "pass"}), e.suite, e.request(t, "privacy-specialist"))
	if err != nil {
		t.Fatal(err)
	}
	rev := e.revision(t, "specialist-reviewer")
	if payRes.Record.SuiteRevision != rev || privRes.Record.SuiteRevision != rev {
		t.Errorf("suite revisions = %s, %s, want both %s", payRes.Record.SuiteRevision, privRes.Record.SuiteRevision, rev)
	}
	if payRes.Record.TupleDigest == privRes.Record.TupleDigest {
		t.Error("the two records carry the same tuple digest")
	}

	suites := []install.AcceptedSuite{e.suiteOf(t, "payments-specialist", rev)}
	shared := e.accept(t, suites, map[string]*qualify.Result{"payments-specialist": &payRes, "privacy-specialist": &payRes})
	if err := shared.Admit(t.Context(), "payments-specialist", e.store); err != nil {
		t.Errorf("Admit(payments-specialist) = %v, want nil", err)
	}
	wantDenied(t, shared.Admit(t.Context(), "privacy-specialist", e.store), install.ReasonTupleMismatch)

	own := e.accept(t, suites, map[string]*qualify.Result{"payments-specialist": &payRes, "privacy-specialist": &privRes})
	for _, role := range []string{"payments-specialist", "privacy-specialist"} {
		if err := own.Admit(t.Context(), role, e.store); err != nil {
			t.Errorf("Admit(%s) with its own record = %v, want nil", role, err)
		}
	}
}
