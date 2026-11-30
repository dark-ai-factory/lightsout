// Copyright 2026 The Lightsout Authors
// SPDX-License-Identifier: Apache-2.0

package onboard_test

import (
	"context"
	"errors"
	"fmt"
	"io/fs"
	"os"
	"slices"
	"strconv"
	"strings"
	"testing"
	"testing/fstest"
	"time"

	"github.com/google/go-cmp/cmp"

	"github.com/elliott-davis/lightsout/internal/contract"
	"github.com/elliott-davis/lightsout/internal/forge"
	"github.com/elliott-davis/lightsout/internal/gate"
	"github.com/elliott-davis/lightsout/internal/install"
	"github.com/elliott-davis/lightsout/internal/onboard"
	"github.com/elliott-davis/lightsout/internal/pathglob"
)

const (
	repoID   = forge.RepoID("1467020095")
	commit   = "5f5f5f5f5f5f5f5f5f5f5f5f5f5f5f5f5f5f5f5f"
	pinA     = "aaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaa"
	pinB     = "bbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbb"
	gatesID  = forge.RepoID("4242")
	forkID   = forge.RepoID("9999")
	producer = "github-app:15368"
	gatePath = ".github/workflows/gate.yml"
)

// tree is a TreeReader over a map file system.
type tree struct {
	fsys  fs.FS
	calls int
	err   error
}

func (t *tree) Tree(context.Context, forge.RepoID, string) (fs.FS, error) {
	t.calls++
	return t.fsys, t.err
}

// plainFS hides every optional interface of its file system, such as ReadLinkFS.
type plainFS struct{ inner fs.FS }

func (p plainFS) Open(name string) (fs.File, error) { return p.inner.Open(name) }

// resolver maps owner/name to a repository ID.
type resolver struct {
	ids   map[string]forge.RepoID
	err   error
	calls []string
}

func (r *resolver) RepoID(_ context.Context, name string) (forge.RepoID, error) {
	r.calls = append(r.calls, name)
	if r.err != nil {
		return "", r.err
	}
	if id, ok := r.ids[name]; ok {
		return id, nil
	}
	return "", forge.ErrNotFound
}

func defaultResolver() *resolver {
	return &resolver{ids: map[string]forge.RepoID{"gates-org/gates": gatesID, "fork/gates": forkID}}
}

func gref(check, rev string) contract.GateRef {
	return contract.GateRef{
		ProducerID: producer, WorkflowID: contract.WorkflowID(string(gatesID) + "/" + gatePath), WorkflowRevision: rev, CheckID: check,
	}
}

func file(content string) *fstest.MapFile { return &fstest.MapFile{Data: []byte(content)} }

const codeownersOK = "* @acme/owners\n"

// callerWorkflow is a workflow with one caller job per name, each calling the gates workflow at pinA.
func callerWorkflow(jobs ...string) string {
	var b strings.Builder
	b.WriteString("name: ci\non:\n  pull_request:\n  merge_group:\njobs:\n")
	for _, j := range jobs {
		fmt.Fprintf(&b, "  %s:\n    uses: gates-org/gates/%s@%s\n", j, gatePath, pinA)
	}
	return b.String()
}

func baseTree(workflow string) fstest.MapFS {
	return fstest.MapFS{
		".github/workflows/ci.yml": file(workflow),
		"CODEOWNERS":               file(codeownersOK),
	}
}

func request(t *testing.T, gates ...contract.GateRef) onboard.Request {
	t.Helper()
	data, err := os.ReadFile("../install/testdata/valid.yaml")
	if err != nil {
		t.Fatal(err)
	}
	cfg, err := install.Parse(data)
	if err != nil {
		t.Fatal(err)
	}
	cfg, err = cfg.WithRevision("d4d4d4d4d4d4d4d4d4d4d4d4d4d4d4d4d4d4d4d4")
	if err != nil {
		t.Fatal(err)
	}
	b, err := cfg.Baseline()
	if err != nil {
		t.Fatal(err)
	}
	return onboard.Request{Repo: repoID, SHA: commit, Gates: gates, Baseline: b, Defaults: cfg.Defaults()}
}

func prepare(t *testing.T, fsys fs.FS, rr onboard.RepoResolver, req onboard.Request) (*onboard.Result, error) {
	t.Helper()
	return onboard.Prepare(t.Context(), &tree{fsys: fsys}, rr, req)
}

func mustPrepare(t *testing.T, fsys fs.FS, req onboard.Request) *onboard.Result {
	t.Helper()
	res, err := prepare(t, fsys, defaultResolver(), req)
	if err != nil {
		t.Fatalf("Prepare: %v", err)
	}
	return res
}

func statusOf(res *onboard.Result, job string) onboard.Status {
	for _, m := range res.Mappings {
		if m.Job == job {
			return m.Status
		}
	}
	return "missing"
}

func blockerCodes(res *onboard.Result) []string {
	var out []string
	for _, b := range res.Blockers {
		out = append(out, b.Code)
	}
	return out
}

// draftGates parses a draft and returns its verify gates.
func draftGates(t *testing.T, draft []byte) []contract.Gate {
	t.Helper()
	p, err := contract.NewParser()
	if err != nil {
		t.Fatal(err)
	}
	c, err := p.Parse("", draft)
	if err != nil {
		t.Fatalf("the draft does not parse: %v\n%s", err, draft)
	}
	return c.Gates.Verify
}

func TestPrepare_MapsPinnedReusableGate(t *testing.T) { // CON-10
	t.Parallel()
	want := gref("caller / lint", pinA)
	req := request(t, want, gref("other / lint", pinA))
	res := mustPrepare(t, baseTree(callerWorkflow("caller")), req)
	if len(res.Blockers) != 0 || res.Contract == nil {
		t.Fatalf("blockers = %v, contract %q", res.Blockers, res.Contract)
	}
	if got := statusOf(res, "caller"); got != onboard.StatusMapped {
		t.Fatalf("status = %s", got)
	}
	gates := draftGates(t, res.Contract)
	if len(gates) != 1 || gates[0].GateRef != want || !gates[0].Mandatory {
		t.Fatalf("draft gates = %+v, want %+v", gates, want)
	}

	// The drafted gate matches what the forge reports for the job, in the real gate evaluation (gates.md): the job
	// key is the caller name and the callee job, the workflow is the callee's repository and path, and the commit the
	// callee ran at is the pin.
	parser, _ := contract.NewParser()
	c, _ := parser.Parse("", res.Contract)
	obl := contract.Obligation{Gate: c.Gates.Verify[0], Owner: contract.OwnerContract, Sources: []string{".factory.yaml"}}
	eff := &contract.Effective{Revision: "pol1", InstallRevision: "inst1", VerifyGates: []contract.Obligation{obl}}
	started := time.Date(2026, 11, 29, 12, 0, 0, 0, time.UTC)
	exec := forge.JobExecution{
		Repo: repoID, CandidateSHA: commit, Event: "merge_group", ProducerAppID: "15368",
		WorkflowRepo: gatesID, WorkflowPath: gatePath, WorkflowCommit: pinA,
		JobKey: "caller / lint", RunID: "run1", RunAttempt: "1", JobID: "job1",
		Started: started, Completed: started.Add(time.Minute), Conclusion: forge.ConclusionSuccess, Provenance: forge.ProvenanceComplete,
	}
	target := gate.Target{Forge: "github", Repo: repoID, PR: 1, HeadSHA: "head", CandidateSHA: commit}
	d := gate.Evaluate(eff, target, gate.Evidence{Executions: []forge.JobExecution{exec}, Complete: true})
	if len(d.Obligations) != 1 || d.Obligations[0].Disposition != gate.Pass {
		t.Fatalf("the drafted gate does not match its execution: %+v", d)
	}
	// And the same job at another workflow commit does not: the pin is real.
	exec.WorkflowCommit = pinB
	d = gate.Evaluate(eff, target, gate.Evidence{Executions: []forge.JobExecution{exec}, Complete: true})
	if d.Obligations[0].Disposition == gate.Pass {
		t.Error("a job that ran another workflow commit matched the pinned gate")
	}
}

const ciShape = `name: ci

on:
  push:
    branches: [main]
  pull_request:
  merge_group:

permissions:
  contents: read

concurrency:
  group: ci-${{ github.ref }}
  cancel-in-progress: true

jobs:
  lint:
    runs-on: ubuntu-latest
    steps:
      - uses: actions/checkout@3d3c42e5aac5ba805825da76410c181273ba90b1
        with:
          persist-credentials: false
      - run: make fmt-check tidy-check lint
  test:
    runs-on: ubuntu-latest
    steps:
      - uses: actions/checkout@3d3c42e5aac5ba805825da76410c181273ba90b1
      - run: make test
  postgres:
    runs-on: ubuntu-latest
    services:
      postgres:
        image: postgres:16-alpine
        env:
          POSTGRES_PASSWORD: lightsout-ci
        options: >-
          --health-cmd "pg_isready -U postgres"
    steps:
      - run: make test-postgres
  actionlint:
    runs-on: ubuntu-latest
    steps:
      - run: make actionlint
`

func TestPrepare_InRepoJobReportedNotDrafted(t *testing.T) { // CON-10
	t.Parallel()
	const rev = "6ef275b6b8b8e84330cb56246876dd9ac109d890"
	var gates []contract.GateRef
	for _, c := range []string{"lint", "test", "postgres", "actionlint"} {
		gates = append(gates, contract.GateRef{ProducerID: producer, WorkflowID: "1467020095/.github/workflows/ci.yml", WorkflowRevision: rev, CheckID: c})
	}
	res := mustPrepare(t, baseTree(ciShape), request(t, gates...))
	for _, job := range []string{"lint", "test", "postgres", "actionlint"} {
		if got := statusOf(res, job); got != onboard.StatusInRepoUnpinned {
			t.Errorf("job %s is %s, want in-repo-unpinned", job, got)
		}
	}
	for _, m := range res.Mappings {
		if len(m.Gates) != 0 || !strings.Contains(m.Reason, "Pinning") {
			t.Errorf("mapping %+v drafts a gate or does not cite the pinning rule", m)
		}
	}
	if res.Contract != nil || !slices.Equal(blockerCodes(res), []string{onboard.BlockerNoGates}) {
		t.Errorf("contract %q, blockers %v, want only no-gates", res.Contract, res.Blockers)
	}
}

func TestPrepare_UnregisteredJobNotDrafted(t *testing.T) { // CON-10, CON-4
	t.Parallel()
	// The caller job calls a real, pinned workflow, but nothing registers a check for it.
	res := mustPrepare(t, baseTree(callerWorkflow("caller")), request(t, gref("someone-else / lint", pinA)))
	if got := statusOf(res, "caller"); got != onboard.StatusUnregistered {
		t.Errorf("status = %s", got)
	}
	if res.Contract != nil || !slices.Contains(blockerCodes(res), onboard.BlockerNoGates) {
		t.Errorf("contract %q, blockers %v", res.Contract, res.Blockers)
	}
	// A repository the resolver does not know is unregistered too, not an error.
	wf := "name: ci\non:\n  merge_group:\njobs:\n  caller:\n    uses: ghost/gates/" + gatePath + "@" + pinA + "\n"
	res = mustPrepare(t, baseTree(wf), request(t, gref("caller / lint", pinA)))
	if got := statusOf(res, "caller"); got != onboard.StatusUnregistered {
		t.Errorf("unknown repository: status = %s", got)
	}
	// A job with steps that no registered gate names is unregistered.
	wf = "name: ci\non:\n  merge_group:\njobs:\n  build:\n    runs-on: x\n    steps:\n      - run: make\n"
	res = mustPrepare(t, baseTree(wf), request(t))
	if got := statusOf(res, "build"); got != onboard.StatusUnregistered {
		t.Errorf("in-repo job: status = %s", got)
	}
}

func TestPrepare_ForkWithSameSHANotMapped(t *testing.T) { // CON-4, SEC-1
	t.Parallel()
	wf := "name: ci\non:\n  merge_group:\njobs:\n" +
		"  fork:\n    uses: fork/gates/" + gatePath + "@" + pinA + "\n" +
		"  real:\n    uses: gates-org/gates/" + gatePath + "@" + pinA + "\n"
	res := mustPrepare(t, baseTree(wf), request(t, gref("real / lint", pinA), gref("fork / lint", pinA)))
	if got := statusOf(res, "fork"); got != onboard.StatusUnregistered {
		t.Errorf("fork job is %s: a fork's workflow at the same SHA resolves to another repository ID and must not map", got)
	}
	if got := statusOf(res, "real"); got != onboard.StatusMapped {
		t.Errorf("real job is %s", got)
	}
	gates := draftGates(t, res.Contract)
	if len(gates) != 1 || gates[0].CheckID != "real / lint" {
		t.Errorf("draft gates = %+v, want only the registered repository's", gates)
	}
}

func TestPrepare_UnpinnedOrLocalUsesUnsuitable(t *testing.T) { // CON-10
	t.Parallel()
	for name, uses := range map[string]string{
		"branch":            "gates-org/gates/" + gatePath + "@main",
		"tag":               "gates-org/gates/" + gatePath + "@v1",
		"short sha":         "gates-org/gates/" + gatePath + "@" + pinA[:12],
		"uppercase sha":     "gates-org/gates/" + gatePath + "@" + strings.ToUpper(pinA),
		"no ref":            "gates-org/gates/" + gatePath,
		"local":             "./.github/workflows/gate.yml",
		"local with sha":    "./.github/workflows/gate.yml@" + pinA,
		"docker":            "docker://alpine@" + pinA,
		"no workflow path":  "gates-org/gates@" + pinA,
		"empty path":        "gates-org/gates/@" + pinA,
		"parent directory":  "../x/y/z.yml@" + pinA,
		"not a single line": "gates-org/gates/" + gatePath + "@" + pinA + " # note",
	} {
		t.Run(name, func(t *testing.T) {
			t.Parallel()
			wf := "name: ci\non:\n  merge_group:\njobs:\n  caller:\n    uses: " + yamlQuote(uses) + "\n"
			res := mustPrepare(t, baseTree(wf), request(t, gref("caller / lint", pinA)))
			if got := statusOf(res, "caller"); got != onboard.StatusUnsuitable {
				t.Errorf("status = %s, want unsuitable", got)
			}
			if res.Contract != nil {
				t.Error("a draft was made from an unpinned or local uses")
			}
		})
	}
}

func yamlQuote(s string) string {
	return `"` + strings.ReplaceAll(strings.ReplaceAll(s, `\`, `\\`), `"`, `\"`) + `"`
}

func TestPrepare_UnsuitableJobs(t *testing.T) { // CON-10
	t.Parallel()
	call := "    uses: gates-org/gates/" + gatePath + "@" + pinA + "\n"
	tests := map[string]struct {
		job    string
		reason string
	}{
		"expression name":        {"  j:\n    name: lint ${{ matrix.os }}\n" + call, "name-not-static"},
		"name not a string":      {"  j:\n    name: 42\n" + call, "name-not-static"},
		"empty name":             {"  j:\n    name: \"\"\n" + call, "name-not-static"},
		"matrix":                 {"  j:\n    strategy:\n      matrix:\n        os: [a, b]\n" + call, "matrix-needs-owner-mapping"},
		"job if":                 {"  j:\n    if: github.event_name == 'push'\n" + call, "job-if"},
		"job continue-on-error":  {"  j:\n    continue-on-error: true\n" + call, "continue-on-error"},
		"caller with":            {"  j:\n" + call + "    with:\n      flavor: fast\n", "caller-inputs"},
		"caller secrets":         {"  j:\n" + call + "    secrets: inherit\n", "caller-inputs"},
		"step continue-on-error": {"  j:\n    runs-on: x\n    steps:\n      - run: a\n      - run: b\n        continue-on-error: true\n", "continue-on-error"},
	}
	for name, tt := range tests {
		t.Run(name, func(t *testing.T) {
			t.Parallel()
			res := mustPrepare(t, baseTree("name: ci\non:\n  merge_group:\njobs:\n"+tt.job), request(t, gref("j / lint", pinA)))
			if got := statusOf(res, "j"); got != onboard.StatusUnsuitable {
				t.Fatalf("status = %s, want unsuitable", got)
			}
			if res.Mappings[0].Reason != tt.reason {
				t.Errorf("reason = %q, want %q", res.Mappings[0].Reason, tt.reason)
			}
			if res.Contract != nil {
				t.Error("an unsuitable job was drafted")
			}
		})
	}
}

func TestPrepare_AmbiguousCheckIDs(t *testing.T) { // CON-10
	t.Parallel()
	other := gref("caller / lint", pinA)
	other.ProducerID = "github-app:99999"
	res := mustPrepare(t, baseTree(callerWorkflow("caller")), request(t, gref("caller / lint", pinA), other))
	if got := statusOf(res, "caller"); got != onboard.StatusAmbiguous {
		t.Errorf("status = %s, want ambiguous", got)
	}
	if res.Contract != nil || len(res.Mappings[0].Gates) != 0 {
		t.Error("an ambiguous job was drafted")
	}
	// Two different checks of one caller are not ambiguous: both are drafted.
	res = mustPrepare(t, baseTree(callerWorkflow("caller")), request(t, gref("caller / lint", pinA), gref("caller / unit", pinA)))
	if got := statusOf(res, "caller"); got != onboard.StatusMapped || len(draftGates(t, res.Contract)) != 2 {
		t.Errorf("two checks of one caller: status %s", got)
	}
}

func TestPrepare_CodeownersParseErrorBlocks(t *testing.T) { // CON-10
	t.Parallel()
	fsys := baseTree(callerWorkflow("caller"))
	fsys["CODEOWNERS"] = file("* @@@@\n/x [y @owner\n")
	res := mustPrepare(t, fsys, request(t, gref("caller / lint", pinA)))
	if res.Contract != nil || !slices.Contains(blockerCodes(res), onboard.BlockerCodeownersInvalid) {
		t.Errorf("contract %q, blockers %v", res.Contract, res.Blockers)
	}
	for _, b := range res.Blockers {
		if strings.ContainsAny(b.Detail, "\n\r") {
			t.Errorf("blocker detail %q has a line break", b.Detail)
		}
	}
	// A CODEOWNERS that is a symlink is an error, not a blocker.
	fsys["CODEOWNERS"] = &fstest.MapFile{Mode: fs.ModeSymlink, Data: []byte("elsewhere")}
	if _, err := prepare(t, fsys, defaultResolver(), request(t, gref("caller / lint", pinA))); !errors.Is(err, forge.ErrSymlink) {
		t.Errorf("symlinked CODEOWNERS: %v", err)
	}
}

func TestPrepare_NoOwnerBlocks(t *testing.T) { // CON-10
	t.Parallel()
	for name, mutate := range map[string]func(fstest.MapFS){
		"no CODEOWNERS":         func(m fstest.MapFS) { delete(m, "CODEOWNERS") },
		"does not own the file": func(m fstest.MapFS) { m["CODEOWNERS"] = file("/docs/ @acme/docs\n") },
		"ownerless rule":        func(m fstest.MapFS) { m["CODEOWNERS"] = file("* @acme/owners\n/.factory.yaml\n") },
	} {
		t.Run(name, func(t *testing.T) {
			t.Parallel()
			fsys := baseTree(callerWorkflow("caller"))
			mutate(fsys)
			res := mustPrepare(t, fsys, request(t, gref("caller / lint", pinA)))
			if res.Contract != nil || !slices.Equal(blockerCodes(res), []string{onboard.BlockerNoOwners}) {
				t.Errorf("contract %q, blockers %v", res.Contract, res.Blockers)
			}
		})
	}
	res := mustPrepare(t, baseTree(callerWorkflow("caller")), request(t, gref("caller / lint", pinA)))
	if len(res.Owners) != 1 || res.Owners[0].String() != "@acme/owners" {
		t.Errorf("owners = %v", res.Owners)
	}
}

func TestPrepare_ExistingContractBlocks(t *testing.T) { // CON-10
	t.Parallel()
	fsys := baseTree(callerWorkflow("caller"))
	fsys[".factory.yaml"] = file("apiVersion: factory/v1alpha1\nkind: Contract\n")
	res := mustPrepare(t, fsys, request(t, gref("caller / lint", pinA)))
	if res.Contract != nil || !slices.Equal(blockerCodes(res), []string{onboard.BlockerContractExists}) {
		t.Errorf("contract %q, blockers %v", res.Contract, res.Blockers)
	}
	if got := statusOf(res, "caller"); got != onboard.StatusMapped {
		t.Errorf("the mappings are still reported: %s", got)
	}
}

func TestPrepare_DraftParsesAndCompiles(t *testing.T) { // CON-10
	t.Parallel()
	req := request(t, gref("b / lint", pinA), gref("a / lint", pinA), gref("a / unit", pinA))
	fsys := baseTree(callerWorkflow("b", "a"))
	res := mustPrepare(t, fsys, req)
	if res.Contract == nil {
		t.Fatalf("no draft: %v", res.Blockers)
	}
	text := string(res.Contract)
	if !strings.HasPrefix(text, "# Draft contract proposed by the Lightsout contract onboarder (CON-10).\n") || !strings.Contains(text, "sponsor") {
		t.Errorf("the draft lacks its header:\n%s", text)
	}
	gates := draftGates(t, res.Contract)
	var checks []string
	for _, g := range gates {
		checks = append(checks, g.CheckID)
		if !g.Mandatory || g.WorkflowRevision != pinA {
			t.Errorf("gate %+v", g)
		}
	}
	if diff := cmp.Diff([]string{"a / lint", "a / unit", "b / lint"}, checks); diff != "" {
		t.Errorf("gates are not sorted (-want +got):\n%s", diff)
	}
	names := map[string]bool{}
	for _, g := range gates {
		if names[g.Name] {
			t.Errorf("name %q is used twice", g.Name)
		}
		names[g.Name] = true
	}
	// Deterministic, and independent of the registry's order.
	again := mustPrepare(t, fsys, request(t, gref("a / unit", pinA), gref("a / lint", pinA), gref("b / lint", pinA)))
	if string(again.Contract) != text {
		t.Error("the draft depends on the order of the registry")
	}
	// A baseline the contract cannot satisfy makes the self-check fail: an error, never a draft.
	bad := req
	bad.Baseline.PRReviewer = "ghost-reviewer"
	if res, err := prepare(t, fsys, defaultResolver(), bad); err == nil || res != nil {
		t.Errorf("a draft that fails the compile was returned: %v, %v", res, err)
	}
}

func TestPrepare_GeneratedFromGitattributes(t *testing.T) { // CON-10
	t.Parallel()
	fsys := baseTree(callerWorkflow("caller"))
	fsys[".gitattributes"] = file(strings.Join([]string{
		"# generated code",
		"*.pb.go linguist-generated",
		"gen/** linguist-generated=true",
		"api/** text linguist-generated eol=lf",
		"lib[1].go linguist-generated",
		"/abs.go linguist-generated",
		"plain.txt text",
		"*.pb.go linguist-generated",
		"",
	}, "\n"))
	res := mustPrepare(t, fsys, request(t, gref("caller / lint", pinA)))
	if diff := cmp.Diff([]string{"**/*.pb.go", "gen/**", "api/**", "abs.go"}, res.Generated); diff != "" {
		t.Errorf("Generated (-want +got):\n%s", diff)
	}
	if diff := cmp.Diff([]string{"lib[1].go"}, res.Skipped); diff != "" {
		t.Errorf("Skipped (-want +got):\n%s", diff)
	}
	p, _ := contract.NewParser()
	c, err := p.Parse("", res.Contract)
	if err != nil {
		t.Fatal(err)
	}
	if c.Paths.Generated == nil || !slices.Equal(*c.Paths.Generated, res.Generated) {
		t.Errorf("the draft's generated paths = %v", c.Paths.Generated)
	}
	if c.Paths.Writable == nil || len(*c.Paths.Writable) != 0 {
		t.Error("the draft makes something writable: that is the owner's decision")
	}
	// An oversize file is read only to 64 KiB: a pattern past it is not read.
	big := strings.Repeat("x\n", 40<<10) + "late/** linguist-generated\n"
	fsys[".gitattributes"] = file(big)
	res = mustPrepare(t, fsys, request(t, gref("caller / lint", pinA)))
	if len(res.Generated) != 0 {
		t.Errorf("a pattern after the 64 KiB limit was read: %v", res.Generated)
	}
	// No file, no generated paths.
	delete(fsys, ".gitattributes")
	res = mustPrepare(t, fsys, request(t, gref("caller / lint", pinA)))
	if len(res.Generated) != 0 || len(res.Skipped) != 0 {
		t.Errorf("without .gitattributes: %v %v", res.Generated, res.Skipped)
	}
}

func TestPrepare_GitattributesUnsetDraftsNoGeneratedPaths(t *testing.T) { // CON-10
	t.Parallel()
	tests := map[string]struct {
		attrs   string
		skipped []string
	}{
		"a broad pattern and a carve-out": {"** linguist-generated\ncmd/** -linguist-generated\n", []string{"**", "cmd/**"}},
		"the carve-out comes first":       {"cmd/** -linguist-generated\n** linguist-generated\n", []string{"cmd/**", "**"}},
		"bang form":                       {"gen/** linguist-generated\ngen/keep/** !linguist-generated\n", []string{"gen/**", "gen/keep/**"}},
		"false form":                      {"gen/** linguist-generated=true\ngen/keep.go linguist-generated=false\n", []string{"gen/**", "gen/keep.go"}},
		"unset alone":                     {"vendor/** -linguist-generated\n", []string{"vendor/**"}},
		"set and unset on one line":       {"x/** linguist-generated -linguist-generated\n", []string{"x/**"}},
	}
	for name, tt := range tests {
		t.Run(name, func(t *testing.T) {
			t.Parallel()
			fsys := baseTree(callerWorkflow("caller"))
			fsys[".gitattributes"] = file(tt.attrs + "plain.txt text\n")
			res := mustPrepare(t, fsys, request(t, gref("caller / lint", pinA)))
			if len(res.Generated) != 0 {
				t.Errorf("Generated = %v, want none when linguist-generated is unset somewhere", res.Generated)
			}
			if len(res.Skipped) != len(tt.skipped) {
				t.Fatalf("Skipped = %q, want the patterns %q", res.Skipped, tt.skipped)
			}
			for i, p := range tt.skipped {
				if !strings.HasPrefix(res.Skipped[i], p+" (") || strings.ContainsAny(res.Skipped[i], "\n\r") {
					t.Errorf("Skipped[%d] = %q, want the pattern %q and an escaped reason", i, res.Skipped[i], p)
				}
			}
			// The draft itself is still made: gates do not depend on generated paths.
			if res.Contract == nil || len(draftGates(t, res.Contract)) != 1 {
				t.Errorf("no draft: %v", res.Blockers)
			}
			p, _ := contract.NewParser()
			if c, err := p.Parse("", res.Contract); err != nil || (c.Paths.Generated != nil && len(*c.Paths.Generated) != 0) {
				t.Errorf("the draft has generated paths: %v %v", c.Paths.Generated, err)
			}
		})
	}
}

func TestPrepare_GitattributesPatternsAreAnyDepthUnlessAnchored(t *testing.T) { // CON-10
	t.Parallel()
	fsys := baseTree(callerWorkflow("caller"))
	fsys[".gitattributes"] = file("*.go linguist-generated\n/root.go linguist-generated\nsub/*.pb linguist-generated\n")
	res := mustPrepare(t, fsys, request(t, gref("caller / lint", pinA)))
	if diff := cmp.Diff([]string{"**/*.go", "root.go", "sub/*.pb"}, res.Generated); diff != "" {
		t.Fatalf("Generated (-want +got):\n%s", diff)
	}
	if len(res.Skipped) != 0 {
		t.Errorf("Skipped = %q", res.Skipped)
	}
	anyDepth, err := pathglob.Compile(res.Generated[0])
	if err != nil {
		t.Fatal(err)
	}
	for path, want := range map[string]bool{"a/b/x.go": true, "x.go": true, "a/x.txt": false} {
		if got := anyDepth.Match(path); got != want {
			t.Errorf("%s matches %q = %t, want %t", res.Generated[0], path, got, want)
		}
	}
	anchored, err := pathglob.Compile(res.Generated[1])
	if err != nil {
		t.Fatal(err)
	}
	if !anchored.Match("root.go") || anchored.Match("a/root.go") {
		t.Errorf("%s does not anchor at the root", res.Generated[1])
	}
}

func TestPrepare_RevisionComesFromRegistryOnly(t *testing.T) { // CON-4, SEC-1
	t.Parallel()
	// The workflow claims other values in places a careless reader might take them from.
	wf := "# workflowRevision: " + pinB + "\nname: ci\non:\n  merge_group:\njobs:\n" +
		"  caller:\n    uses: gates-org/gates/" + gatePath + "@" + pinA + "\n" +
		"    # with:\n    #   workflowRevision: " + pinB + "\n    #   producerId: github-app:1\n    #   workflowId: 1/evil.yml\n"
	res := mustPrepare(t, baseTree(wf), request(t, gref("caller / lint", pinA), gref("caller / lint", pinB)))
	gates := draftGates(t, res.Contract)
	if len(gates) != 1 || gates[0].GateRef != gref("caller / lint", pinA) {
		t.Errorf("draft gates = %+v, want the registry's entry at the pin", gates)
	}
	if strings.Contains(string(res.Contract), pinB) || strings.Contains(string(res.Contract), "evil") {
		t.Errorf("the draft carries a value of the tree:\n%s", res.Contract)
	}
	// A pin the registry has no entry for is unregistered, and the reason counts revisions without naming them.
	wf = "name: ci\non:\n  merge_group:\njobs:\n  caller:\n    uses: gates-org/gates/" + gatePath + "@" + strings.Repeat("c", 40) + "\n"
	res = mustPrepare(t, baseTree(wf), request(t, gref("caller / lint", pinA), gref("caller / lint", pinB)))
	if got := statusOf(res, "caller"); got != onboard.StatusUnregistered {
		t.Fatalf("status = %s", got)
	}
	reason := res.Mappings[0].Reason
	if !strings.Contains(reason, "2 other registered revision(s)") || strings.Contains(reason, pinA) || strings.Contains(reason, pinB) {
		t.Errorf("reason = %q", reason)
	}
}

func TestPrepare_HostileJobNameCannotInjectYAML(t *testing.T) { // SEC-1
	t.Parallel()
	hostile := []string{
		"\"lint\\nmandatory: false\"",
		"\"x\\n    - name: injected\\n      mandatory: false\"",
		"\"a: b # - {\"",
		"\"- {name: z}\"",
		"\"caller / lint\\n\"",
	}
	var b strings.Builder
	b.WriteString("name: ci\non:\n  merge_group:\njobs:\n  caller:\n    uses: gates-org/gates/" + gatePath + "@" + pinA + "\n")
	for i, h := range hostile {
		fmt.Fprintf(&b, "  %s:\n    uses: gates-org/gates/%s@%s\n", h, gatePath, pinA)
		fmt.Fprintf(&b, "  named%d:\n    name: %s\n    uses: gates-org/gates/%s@%s\n", i, h, gatePath, pinA)
	}
	res := mustPrepare(t, baseTree(b.String()), request(t, gref("caller / lint", pinA)))
	gates := draftGates(t, res.Contract)
	if len(gates) != 1 || gates[0].GateRef != gref("caller / lint", pinA) || !gates[0].Mandatory {
		t.Errorf("draft gates = %+v, want exactly the registered one", gates)
	}
	for _, m := range res.Mappings {
		if strings.ContainsAny(m.Job+m.Reason+m.Uses, "\n\r") || strings.Contains(m.Job, "#") {
			t.Errorf("mapping %+v is not escaped", m)
		}
	}
	if strings.Count(string(res.Contract), "\n") > 20 {
		t.Errorf("the draft grew with the hostile names:\n%s", res.Contract)
	}
}

func TestPrepare_SymlinkedWorkflowRefused(t *testing.T) { // SEC-1
	t.Parallel()
	link := &fstest.MapFile{Mode: fs.ModeSymlink, Data: []byte("../../elsewhere.yml")}
	tests := map[string]fstest.MapFS{
		"workflow file":      {".github/workflows/ci.yml": link, "CODEOWNERS": file(codeownersOK)},
		"workflows dir":      {".github/workflows": link, "CODEOWNERS": file(codeownersOK)},
		"github dir":         {".github": link, "CODEOWNERS": file(codeownersOK)},
		"gitattributes file": {".gitattributes": link, ".github/workflows/ci.yml": file(callerWorkflow("caller")), "CODEOWNERS": file(codeownersOK)},
	}
	for name, fsys := range tests {
		t.Run(name, func(t *testing.T) {
			t.Parallel()
			res, err := prepare(t, fsys, defaultResolver(), request(t, gref("caller / lint", pinA)))
			if !errors.Is(err, forge.ErrSymlink) || res != nil {
				t.Errorf("Prepare = %v, %v, want forge.ErrSymlink", res, err)
			}
		})
	}
}

func TestPrepare_BoundsWorkflows(t *testing.T) { // SEC-1
	t.Parallel()
	req := request(t, gref("caller / lint", pinA))
	t.Run("count", func(t *testing.T) {
		t.Parallel()
		fsys := baseTree(callerWorkflow("caller"))
		for i := range 65 {
			fsys[fmt.Sprintf(".github/workflows/w%02d.yml", i)] = file("name: x\njobs: {}\n")
		}
		if _, err := prepare(t, fsys, defaultResolver(), req); !errors.Is(err, forge.ErrTooLarge) {
			t.Errorf("65 workflows: %v", err)
		}
		for name := range fsys {
			if strings.HasPrefix(name, ".github/workflows/w") && name > ".github/workflows/w62.yml" {
				delete(fsys, name)
			}
		}
		delete(fsys, ".github/workflows/w00.yml") // leaves 63 and ci.yml: 64
		if _, err := prepare(t, fsys, defaultResolver(), req); err != nil {
			t.Errorf("64 workflows: %v", err)
		}
	})
	t.Run("size", func(t *testing.T) {
		t.Parallel()
		fsys := baseTree("name: x\n# " + strings.Repeat("a", 512<<10))
		if _, err := prepare(t, fsys, defaultResolver(), req); !errors.Is(err, forge.ErrTooLarge) {
			t.Errorf("an oversize workflow: %v", err)
		}
	})
	t.Run("deep nesting is unparseable, not an error", func(t *testing.T) {
		t.Parallel()
		deep := "name: x\njobs:\n  j: " + strings.Repeat("[", 100) + strings.Repeat("]", 100) + "\n"
		res, err := prepare(t, baseTree(deep), defaultResolver(), req)
		if err != nil {
			t.Fatal(err)
		}
		if len(res.Mappings) != 1 || res.Mappings[0].Status != onboard.StatusUnparseable {
			t.Errorf("mappings = %+v", res.Mappings)
		}
	})
	t.Run("unsafe yaml", func(t *testing.T) {
		t.Parallel()
		res, err := prepare(t, baseTree("a: &x [1]\nb: *x\n"), defaultResolver(), req)
		if err != nil || len(res.Mappings) != 1 || res.Mappings[0].Status != onboard.StatusUnparseable {
			t.Errorf("anchors and aliases: %v, %+v", err, res)
		}
	})
	t.Run("no ReadLinkFS", func(t *testing.T) {
		t.Parallel()
		_, err := prepare(t, plainFS{inner: baseTree(callerWorkflow("caller"))}, defaultResolver(), req)
		if !errors.Is(err, forge.ErrUnsupported) {
			t.Errorf("a tree that cannot report symlinks: %v", err)
		}
	})
}

func TestPrepare_RejectsShortSHA(t *testing.T) {
	t.Parallel()
	for name, sha := range map[string]string{"short": commit[:12], "empty": "", "uppercase": strings.ToUpper(commit), "not hex": strings.Repeat("g", 40), "branch": "main"} {
		t.Run(name, func(t *testing.T) {
			t.Parallel()
			tr := &tree{fsys: baseTree("name: x\n")}
			req := request(t)
			req.SHA = sha
			res, err := onboard.Prepare(t.Context(), tr, defaultResolver(), req)
			if !errors.Is(err, forge.ErrInvalid) || res != nil {
				t.Errorf("Prepare = %v, %v, want forge.ErrInvalid", res, err)
			}
			if tr.calls != 0 {
				t.Error("the tree was read before the SHA was checked")
			}
		})
	}
}

func TestPrepare_ResolverAndTreeErrors(t *testing.T) { // SEC-1
	t.Parallel()
	boom := errors.New("forge is down")
	rr := &resolver{err: boom}
	if _, err := prepare(t, baseTree(callerWorkflow("caller")), rr, request(t, gref("caller / lint", pinA))); !errors.Is(err, boom) {
		t.Errorf("a resolver failure: %v", err)
	}
	if _, err := onboard.Prepare(t.Context(), &tree{err: boom}, defaultResolver(), request(t)); !errors.Is(err, boom) {
		t.Errorf("a tree failure: %v", err)
	}
	ctx, cancel := context.WithCancel(t.Context())
	cancel()
	if _, err := onboard.Prepare(ctx, &tree{fsys: baseTree("name: x\n")}, defaultResolver(), request(t)); !errors.Is(err, context.Canceled) {
		t.Errorf("a cancelled context: %v", err)
	}
	if _, err := onboard.Prepare(t.Context(), nil, defaultResolver(), request(t)); err == nil {
		t.Error("a nil tree reader was accepted")
	}
	// The resolver is asked once per repository, whatever the number of jobs, and never for an in-repo job.
	rr = defaultResolver()
	if _, err := prepare(t, baseTree(callerWorkflow("a", "b", "c")), rr, request(t, gref("a / lint", pinA))); err != nil {
		t.Fatal(err)
	}
	if !slices.Equal(rr.calls, []string{"gates-org/gates"}) {
		t.Errorf("resolver calls = %v", rr.calls)
	}
}

func TestPrepare_RequiresMergeGroupTrigger(t *testing.T) { // CON-10
	t.Parallel()
	const jobs = "jobs:\n  caller:\n    uses: gates-org/gates/" + gatePath + "@" + pinA + "\n"
	tests := map[string]struct {
		on     string
		mapped bool
	}{
		"pull_request only":                   {"on:\n  pull_request:\n", false},
		"pull_request as a string":            {"on: pull_request\n", false},
		"push only":                           {"on:\n  push:\n    branches: [main]\n", false},
		"schedule":                            {"on:\n  schedule:\n    - cron: '0 0 * * *'\n", false},
		"workflow_dispatch":                   {"on: workflow_dispatch\n", false},
		"list without merge_group":            {"on: [push, pull_request]\n", false},
		"no on at all":                        {"", false},
		"merge_group as a string":             {"on: merge_group\n", true},
		"list form":                           {"on: [pull_request, merge_group]\n", true},
		"map form":                            {"on:\n  pull_request:\n  merge_group:\n", true},
		"map form with the default types":     {"on:\n  merge_group:\n    types: [checks_requested]\n", true},
		"map form with types as a string":     {"on:\n  merge_group:\n    types: checks_requested\n", true},
		"merge_group with empty settings":     {"on:\n  merge_group: {}\n", true},
		"merge_group with another types":      {"on:\n  merge_group:\n    types: [destroyed]\n", false},
		"merge_group with extra types":        {"on:\n  merge_group:\n    types: [checks_requested, destroyed]\n", false},
		"merge_group with empty types":        {"on:\n  merge_group:\n    types: []\n", false},
		"merge_group as a number":             {"on:\n  merge_group: 3\n", false},
		"merge_group named only in a comment": {"on:\n  pull_request:\n# merge_group:\n", false},
	}
	for name, tt := range tests {
		t.Run(name, func(t *testing.T) {
			t.Parallel()
			res := mustPrepare(t, baseTree("name: ci\n"+tt.on+jobs), request(t, gref("caller / lint", pinA)))
			got := statusOf(res, "caller")
			if tt.mapped {
				if got != onboard.StatusMapped || res.Contract == nil {
					t.Errorf("status = %s, blockers %v, want mapped", got, blockerCodes(res))
				}
				return
			}
			if got != onboard.StatusUnsuitable || res.Mappings[0].Reason != "not-triggered-on-merge-group" {
				t.Errorf("status = %s reason %q, want unsuitable not-triggered-on-merge-group", got, res.Mappings[0].Reason)
			}
			if res.Contract != nil || !slices.Contains(blockerCodes(res), onboard.BlockerNoGates) {
				t.Errorf("a job that does not run in the merge queue was drafted: %q %v", res.Contract, res.Blockers)
			}
		})
	}
}

func TestPrepare_MergeGroupIsPerWorkflow(t *testing.T) { // CON-10
	t.Parallel()
	fsys := baseTree(callerWorkflow("queued"))
	fsys[".github/workflows/pr.yml"] = file("name: pr\non: pull_request\njobs:\n  prjob:\n    uses: gates-org/gates/" + gatePath + "@" + pinA + "\n  other:\n    runs-on: x\n    steps:\n      - run: a\n")
	res := mustPrepare(t, fsys, request(t, gref("queued / lint", pinA), gref("prjob / lint", pinA)))
	if got := statusOf(res, "queued"); got != onboard.StatusMapped {
		t.Errorf("queued = %s", got)
	}
	for _, job := range []string{"prjob", "other"} {
		if got := statusOf(res, job); got != onboard.StatusUnsuitable {
			t.Errorf("%s = %s, want unsuitable: its workflow does not run in the merge queue", job, got)
		}
	}
	if gates := draftGates(t, res.Contract); len(gates) != 1 || gates[0].CheckID != "queued / lint" {
		t.Errorf("draft gates = %+v", gates)
	}
}

func TestPrepare_DuplicateCheckNamesAreUnsuitable(t *testing.T) { // CON-10, CON-4
	t.Parallel()
	use := "    uses: gates-org/gates/" + gatePath + "@" + pinA + "\n"
	t.Run("two jobs with one name in a file", func(t *testing.T) {
		t.Parallel()
		wf := "name: ci\non: merge_group\njobs:\n  a:\n    name: caller\n" + use + "  b:\n    name: caller\n" + use + "  c:\n" + use
		res := mustPrepare(t, baseTree(wf), request(t, gref("caller / lint", pinA), gref("c / lint", pinA)))
		for _, job := range []string{"a", "b"} {
			if got := statusOf(res, job); got != onboard.StatusUnsuitable {
				t.Errorf("job %s = %s, want unsuitable", job, got)
			}
		}
		for _, m := range res.Mappings {
			if (m.Job == "a" || m.Job == "b") && m.Reason != "duplicate-check-name" {
				t.Errorf("job %s reason %q", m.Job, m.Reason)
			}
		}
		if got := statusOf(res, "c"); got != onboard.StatusMapped {
			t.Errorf("the job with its own name = %s, want mapped", got)
		}
		if gates := draftGates(t, res.Contract); len(gates) != 1 || gates[0].CheckID != "c / lint" {
			t.Errorf("the draft has gates %+v: a duplicate name was merged into one gate", gates)
		}
	})
	t.Run("a name equal to another job's key", func(t *testing.T) {
		t.Parallel()
		wf := "name: ci\non: merge_group\njobs:\n  caller:\n" + use + "  other:\n    name: caller\n" + use
		res := mustPrepare(t, baseTree(wf), request(t, gref("caller / lint", pinA)))
		if statusOf(res, "caller") != onboard.StatusUnsuitable || statusOf(res, "other") != onboard.StatusUnsuitable || res.Contract != nil {
			t.Errorf("mappings = %+v, contract %q", res.Mappings, res.Contract)
		}
	})
	t.Run("one name in two workflows", func(t *testing.T) {
		t.Parallel()
		fsys := baseTree(callerWorkflow("caller"))
		fsys[".github/workflows/second.yml"] = file(callerWorkflow("caller"))
		res := mustPrepare(t, fsys, request(t, gref("caller / lint", pinA)))
		if len(res.Mappings) != 2 || res.Mappings[0].Status != onboard.StatusUnsuitable || res.Mappings[1].Status != onboard.StatusUnsuitable || res.Contract != nil {
			t.Errorf("mappings = %+v, contract %q", res.Mappings, res.Contract)
		}
	})
}

// countingResolver counts the lookups it is asked for. Every name is a repository.
type countingResolver struct{ calls int }

func (r *countingResolver) RepoID(context.Context, string) (forge.RepoID, error) {
	r.calls++
	return forge.RepoID(strconv.Itoa(1000 + r.calls)), nil
}

func TestPrepare_BoundsRepositoryLookups(t *testing.T) { // SEC-1
	t.Parallel()
	var b strings.Builder
	b.WriteString("name: ci\non: merge_group\njobs:\n")
	const n = 100
	for i := range n {
		fmt.Fprintf(&b, "  j%03d:\n    uses: org%03d/gates/%s@%s\n", i, i, gatePath, pinA)
	}
	rr := &countingResolver{}
	res, err := prepare(t, baseTree(b.String()), rr, request(t))
	if err != nil {
		t.Fatalf("Prepare: %v", err)
	}
	if rr.calls > 64 || rr.calls == 0 {
		t.Errorf("the resolver was called %d times for %d distinct repositories, want at most 64", rr.calls, n)
	}
	var capped int
	for _, m := range res.Mappings {
		if m.Status == onboard.StatusUnsuitable && m.Reason == "too-many-repositories" {
			capped++
		}
	}
	if want := n - rr.calls; capped != want {
		t.Errorf("%d jobs are too-many-repositories, want %d", capped, want)
	}
	// The same repository named again does not count again.
	var same strings.Builder
	same.WriteString("name: ci\non: merge_group\njobs:\n")
	for i := range n {
		fmt.Fprintf(&same, "  j%03d:\n    uses: org/gates/%s@%s\n", i, gatePath, pinA)
	}
	rr = &countingResolver{}
	if _, err := prepare(t, baseTree(same.String()), rr, request(t)); err != nil || rr.calls != 1 {
		t.Errorf("one repository named %d times: %d lookups, %v", n, rr.calls, err)
	}
}

func TestPrepare_MergeGroupBranchFilterIsNotMapped(t *testing.T) { // CON-10
	t.Parallel()
	for name, filter := range map[string]string{
		"branches":        "    branches: [release/**]\n",
		"branches-ignore": "    branches-ignore: [main]\n",
	} {
		t.Run(name, func(t *testing.T) {
			t.Parallel()
			wf := "name: ci\non:\n  merge_group:\n" + filter + "jobs:\n  caller:\n    uses: gates-org/gates/" + gatePath + "@" + pinA + "\n"
			res := mustPrepare(t, baseTree(wf), request(t, gref("caller / lint", pinA)))
			if got := statusOf(res, "caller"); got != onboard.StatusUnsuitable {
				t.Fatalf("status = %s, want unsuitable", got)
			}
			if got := res.Mappings[0].Reason; got != "not-triggered-on-merge-group" {
				t.Errorf("reason = %q", got)
			}
			if res.Contract != nil {
				t.Error("a draft was made from a workflow with a merge_group branch filter")
			}
		})
	}
}

func TestPrepare_UsesNameIsValidatedBeforeResolving(t *testing.T) { // SEC-1, CON-10
	t.Parallel()
	for name, uses := range map[string]string{
		"fragment in repo":       "trusted/gates#/.github/workflows/g.yml@" + pinA,
		"dot dot repo":           "trusted/../.github/workflows/g.yml@" + pinA,
		"dot repo":               "trusted/./.github/workflows/g.yml@" + pinA,
		"space in owner":         "own er/repo/.github/workflows/g.yml@" + pinA,
		"query in repo":          "owner/repo?x/.github/workflows/g.yml@" + pinA,
		"underscore owner":       "own_er/repo/.github/workflows/g.yml@" + pinA,
		"dot dot in path":        "owner/repo/.github/workflows/../x.yml@" + pinA,
		"outside workflows":      "owner/repo/other/g.yml@" + pinA,
		"empty segment":          "owner/repo/.github/workflows//g.yml@" + pinA,
		"percent in path":        "owner/repo/.github/workflows/g%2e.yml@" + pinA,
		"fragment in path":       "owner/repo/.github/workflows/g.yml#x@" + pinA,
		"leading hyphen owner":   "-owner/repo/.github/workflows/g.yml@" + pinA,
		"owner over 39 chars":    strings.Repeat("a", 40) + "/repo/.github/workflows/g.yml@" + pinA,
		"repo over 100 chars":    "owner/" + strings.Repeat("r", 101) + "/.github/workflows/g.yml@" + pinA,
		"space in workflow path": "owner/repo/.github/workflows/g x.yml@" + pinA,
	} {
		t.Run(name, func(t *testing.T) {
			t.Parallel()
			wf := "name: ci\non:\n  merge_group:\njobs:\n  caller:\n    uses: " + yamlQuote(uses) + "\n"
			rr := defaultResolver()
			res, err := prepare(t, baseTree(wf), rr, request(t, gref("caller / lint", pinA)))
			if err != nil {
				t.Fatalf("Prepare: %v", err)
			}
			if got := statusOf(res, "caller"); got != onboard.StatusUnsuitable {
				t.Errorf("status = %s, want unsuitable", got)
			}
			if len(rr.calls) != 0 {
				t.Errorf("the resolver was called with %q for an invalid uses", rr.calls)
			}
		})
	}
}
