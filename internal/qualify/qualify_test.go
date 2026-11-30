// Copyright 2026 The Lightsout Authors
// SPDX-License-Identifier: Apache-2.0

package qualify_test

import (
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
}

func (s *scripted) Execute(_ context.Context, c qualify.Case, fx fs.FS) (qualify.Observation, error) {
	s.calls = append(s.calls, c.ID)
	if _, err := fs.Stat(fx, "go.mod"); err != nil && c.Fixture == "shop" {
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
	return qualify.Deps{Executor: x, Signer: e.signer, Now: now}
}

func (e *env) request(t *testing.T, role string) qualify.Request {
	t.Helper()
	p, ok := e.cfg.Role(role)
	if !ok {
		t.Fatalf("no role %s", role)
	}
	tmpl, ok := e.cat.Template(p.Profile.Template.Digest)
	if !ok {
		t.Fatalf("role %s does not pin a catalog template", role)
	}
	return qualify.Request{Profile: p, Template: tmpl}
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

func (c *cancelling) Execute(ctx context.Context, k qualify.Case, fx fs.FS) (qualify.Observation, error) {
	o, err := c.scripted.Execute(ctx, k, fx)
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
	req := e.request(t, "coder")
	other, _ := e.cat.ByName("pr-reviewer")
	req.Template = other
	_, err := qualify.Qualify(t.Context(), e.deps(&scripted{t: t, kind: "pass"}), e.suite, req)
	if !errors.Is(err, qualify.ErrTemplateMismatch) || e.signer.calls != 0 {
		t.Errorf("Qualify = %v, signed %d", err, e.signer.calls)
	}
	if _, err := qualify.Qualify(t.Context(), e.deps(&scripted{t: t, kind: "pass"}), e.suite, qualify.Request{}); err == nil {
		t.Error("an empty request was accepted")
	}
	if _, err := qualify.Qualify(t.Context(), qualify.Deps{}, e.suite, e.request(t, "coder")); !errors.Is(err, qualify.ErrInvalidRequest) {
		t.Errorf("nil deps: %v", err)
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
