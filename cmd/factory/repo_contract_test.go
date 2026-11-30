// Copyright 2026 The Lightsout Authors
// SPDX-License-Identifier: Apache-2.0

package main

import (
	"bytes"
	"context"
	"errors"
	"io/fs"
	"log/slog"
	"os"
	"os/exec"
	"path/filepath"
	"slices"
	"sort"
	"strconv"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/google/go-cmp/cmp"
	"go.yaml.in/yaml/v3"

	"github.com/elliott-davis/lightsout/internal/activation"
	"github.com/elliott-davis/lightsout/internal/audit"
	"github.com/elliott-davis/lightsout/internal/authz"
	"github.com/elliott-davis/lightsout/internal/codeowners"
	"github.com/elliott-davis/lightsout/internal/contract"
	"github.com/elliott-davis/lightsout/internal/forge"
	"github.com/elliott-davis/lightsout/internal/forge/fake"
	"github.com/elliott-davis/lightsout/internal/forge/gittree"
	"github.com/elliott-davis/lightsout/internal/gate"
	"github.com/elliott-davis/lightsout/internal/install"
	"github.com/elliott-davis/lightsout/internal/loop"
	"github.com/elliott-davis/lightsout/internal/store"
	"github.com/elliott-davis/lightsout/internal/store/memstore"
)

// These tests read the repository's own .factory.yaml, .github/CODEOWNERS and .github/workflows/ci.yml, and the
// dogfood install config, so a drift between them fails here and not in the first verdict (WI-40b).
const (
	repoRoot    = "../.."
	installPath = "../../testbeds/dogfood/install.yaml"

	repoID   = "1467020095"
	producer = "github-app:15368"
	workflow = repoID + "/.github/workflows/ci.yml"
	pin      = "6ef275b6b8b8e84330cb56246876dd9ac109d890"

	ownerLogin = "elliott-davis"

	// secretScan is the one registered gate whose CI job does not exist yet (WI-40ba).
	secretScan = "secret-scan"

	// fakeForge is the forge name the fake forge gives its principals.
	fakeForge = "fake"
)

var (
	// contractGates are the checks the lightsout contract declares.
	contractGates = []string{"actionlint", "dco", "lint", "postgres", "test"}
	// baselineGates are the checks the install baseline declares.
	baselineGates = []string{secretScan, "vuln"}
)

func repoFile(t *testing.T, path string) []byte {
	t.Helper()
	data, err := fs.ReadFile(os.DirFS(repoRoot), path)
	if err != nil {
		t.Fatalf("read %s: %v", path, err)
	}
	return data
}

func dogfoodInstall(t *testing.T) *install.Config {
	t.Helper()
	cfg, err := install.Parse(repoFile(t, "testbeds/dogfood/install.yaml"))
	if err != nil {
		t.Fatalf("parse install: %v", err)
	}
	if cfg, err = cfg.WithRevision(pin); err != nil {
		t.Fatalf("install revision: %v", err)
	}
	return cfg
}

// repoPolicy compiles the checked-in contracts under the dogfood install, the way "factory contract explain" does.
func repoPolicy(t *testing.T) *contract.Policy {
	t.Helper()
	cfg := dogfoodInstall(t)
	base, err := cfg.Baseline()
	if err != nil {
		t.Fatalf("install baseline: %v", err)
	}
	o := &contractOptions{root: repoRoot, revision: pin}
	set, err := o.loadSet(t.Context(), &bytes.Buffer{})
	if err != nil {
		t.Fatalf("load contracts: %v", err)
	}
	pol, err := contract.Compile(set, base, cfg.Defaults())
	if err != nil {
		t.Fatalf("compile: %v", err)
	}
	return pol
}

func TestRepoContract_ValidatesUnderDogfoodInstall(t *testing.T) { // CON-1, CON-4, CON-11
	t.Parallel()
	var out, errb bytes.Buffer
	args := []string{
		"contract", "validate", "--install", installPath, "--install-revision", pin, "--revision", pin, "--root", repoRoot,
	}
	if err := run(t.Context(), args, &out, &errb); err != nil {
		t.Fatalf("validate: %v\nstdout: %s\nstderr: %s", err, out.String(), errb.String())
	}
	if !strings.HasPrefix(out.String(), "ok: checked 1 contracts") {
		t.Errorf("stdout = %q, want it to start with %q", out.String(), "ok: checked 1 contracts")
	}
}

// checkProtectedGuardrailPaths checks the first group of paths: README.md stays writable and the guardrail code is
// protected (WI-40c).
func checkProtectedGuardrailPaths(t *testing.T, pol *contract.Policy) {
	t.Helper()
	for _, path := range []string{
		"README.md", "go.mod", "internal/switches/check.go", "testbeds/dogfood/run.go", "api/openapi.yaml",
		"internal/api/gen/api.gen.go", "internal/api/gen/generate.go", "internal/api/gen/cfg.yaml",
	} {
		pp, err := pol.ForPath(path)
		if err != nil {
			t.Fatalf("ForPath(%s): %v", path, err)
		}
		// The guardrail code is protected (WI-40c); only README.md stays writable from .factory.yaml.
		if path == "README.md" {
			if !pp.Covered || pp.Access != contract.AccessWritable || pp.AccessSource != contract.FileName {
				t.Errorf("%s: covered=%v access=%v source=%q, want covered, writable from %s",
					path, pp.Covered, pp.Access, pp.AccessSource, contract.FileName)
			}
		} else if !pp.Covered || !pp.Protected || pp.Access != contract.AccessForbidden || pp.AccessSource != contract.SourceProtected {
			t.Errorf("%s: covered=%v protected=%v access=%v source=%q, want covered, protected, forbidden from %s",
				path, pp.Covered, pp.Protected, pp.Access, pp.AccessSource, contract.SourceProtected)
		}
		// Generated is computed independently of Protected.
		if got, want := pp.Generated.Value, path == "internal/api/gen/api.gen.go"; got != want {
			t.Errorf("%s: generated = %v, want %v", path, got, want)
		}
	}
}

// TestRepoContract_WritableAllowlist shows the positive side of the allowlist: the writable files resolve to writable
// access from the contract file, and the licence is protected.
func TestRepoContract_WritableAllowlist(t *testing.T) { // CON-1, CON-7
	t.Parallel()
	pol := repoPolicy(t)
	for _, p := range []string{"README.md", ".editorconfig", "docs/notes.md", "docs/a/b.md"} {
		pp, err := pol.ForPath(p)
		if err != nil {
			t.Fatalf("ForPath(%s): %v", p, err)
		}
		if !pp.Covered || pp.Access != contract.AccessWritable || pp.AccessSource != contract.FileName || pp.Protected {
			t.Errorf("%s: covered=%v access=%v source=%q protected=%v, want covered, writable from %s, not protected",
				p, pp.Covered, pp.Access, pp.AccessSource, pp.Protected, contract.FileName)
		}
	}
	pp, err := pol.ForPath("LICENSE")
	if err != nil {
		t.Fatalf("ForPath(LICENSE): %v", err)
	}
	if !pp.Protected || pp.Access != contract.AccessForbidden {
		t.Errorf("LICENSE: protected=%v access=%v, want protected and forbidden", pp.Protected, pp.Access)
	}
}

func TestRepoContract_CoversEveryPath(t *testing.T) { // CON-1
	t.Parallel()
	pol := repoPolicy(t)
	checkProtectedGuardrailPaths(t, pol)
	// The generated entry is the exact path: another .gen.go file in the directory is hand-written code. ForPath does
	// not stat files, so the path need not exist.
	if pp, err := pol.ForPath("internal/api/gen/other.gen.go"); err != nil {
		t.Fatalf("ForPath(other.gen.go): %v", err)
	} else if pp.Generated.Value {
		t.Error("internal/api/gen/other.gen.go is generated, want only api.gen.go")
	}

	// Walk what is committed or staged, which is what CI and Verify see. Untracked scratch files do not fail make check.
	if _, err := os.Lstat(filepath.Join(repoRoot, ".git")); errors.Is(err, fs.ErrNotExist) {
		t.Skipf("not a git checkout: %v", err)
	} else if err != nil {
		t.Fatalf("stat .git: %v", err)
	}
	abs, err := filepath.Abs(repoRoot)
	if err != nil {
		t.Fatalf("resolve %s: %v", repoRoot, err)
	}
	// safe.directory is passed explicitly: HOME is a tempdir, so a global safe.directory setting is not read, and git
	// would refuse a checkout owned by another user (a container or CI mount).
	cmd := exec.CommandContext(t.Context(), "git", "-c", "safe.directory="+abs, "-C", repoRoot, "ls-files", "-z", "--cached")
	cmd.Env = []string{"HOME=" + t.TempDir(), "GIT_CONFIG_NOSYSTEM=1", "PATH=/usr/bin:/bin:/usr/local/bin:/opt/homebrew/bin"}
	var out, errb bytes.Buffer
	cmd.Stdout, cmd.Stderr = &out, &errb
	if err := cmd.Run(); err != nil {
		t.Fatalf("git ls-files: %v: %s", err, errb.String())
	}
	var walked int
	for _, path := range strings.Split(out.String(), "\x00") {
		if path == "" {
			continue
		}
		fi, err := os.Lstat(filepath.Join(repoRoot, path))
		if errors.Is(err, fs.ErrNotExist) {
			continue // staged for deletion
		} else if err != nil {
			t.Fatalf("lstat %s: %v", path, err)
		}
		if !fi.Mode().IsRegular() {
			continue
		}
		walked++
		pp, err := pol.ForPath(path)
		if err != nil {
			t.Errorf("ForPath(%s): %v", path, err)
			continue
		}
		switch {
		case !pp.Covered:
			t.Errorf("%s is not covered by any contract", path)
		case pp.Access == contract.AccessWritable:
		case pp.Access == contract.AccessForbidden && pp.Protected:
		default:
			t.Errorf("%s: access %v (protected %v), want writable or protected-forbidden", path, pp.Access, pp.Protected)
		}
	}
	if walked < 100 {
		t.Errorf("walked only %d files: is the repository root wrong?", walked)
	}
}

// ciWorkflow is the part of a GitHub workflow the static-job rules read. A yaml.Node is present when its Kind is
// not zero, whatever type the value has.
type ciWorkflow struct {
	Jobs map[string]ciJob `yaml:"jobs"`
}

type ciJob struct {
	Name            yaml.Node `yaml:"name"`
	If              yaml.Node `yaml:"if"`
	ContinueOnError yaml.Node `yaml:"continue-on-error"`
	Strategy        yaml.Node `yaml:"strategy"`
	Uses            yaml.Node `yaml:"uses"`
	Steps           []struct {
		If              yaml.Node `yaml:"if"`
		ContinueOnError yaml.Node `yaml:"continue-on-error"`
	} `yaml:"steps"`
}

// mergeGroupOnly is the one step condition a gate job may carry: it only adds work in a merge group, as the dco
// probe guard does, and never skips a step there.
const mergeGroupOnly = "github.event_name == 'merge_group'"

// gateJobProblems applies the static-job rules of docs/design/gates.md to the jobs that back gates: a job must
// exist, must not rename itself, skip itself or a step with a condition (other than mergeGroupOnly), use a matrix
// or call a reusable workflow, and must not tolerate failure, because any of those lets a green check mean
// something other than "the job ran and passed".
func gateJobProblems(ciYAML []byte, jobs []string) []string {
	var wf ciWorkflow
	if err := yaml.Unmarshal(ciYAML, &wf); err != nil {
		return []string{"workflow does not parse: " + err.Error()}
	}
	var problems []string
	for _, id := range jobs {
		job, ok := wf.Jobs[id]
		if !ok {
			problems = append(problems, "job "+id+" does not exist")
			continue
		}
		if job.Name.Kind != 0 {
			problems = append(problems, "job "+id+" sets a name")
		}
		if job.If.Kind != 0 {
			problems = append(problems, "job "+id+" has an if condition")
		}
		if job.ContinueOnError.Kind != 0 {
			problems = append(problems, "job "+id+" sets continue-on-error")
		}
		if job.Strategy.Kind != 0 {
			problems = append(problems, "job "+id+" uses a strategy (matrix legs rename the check)")
		}
		if job.Uses.Kind != 0 {
			problems = append(problems, "job "+id+" calls a reusable workflow (the check is renamed caller / callee)")
		}
		for i := range job.Steps {
			if c := &job.Steps[i].If; c.Kind != 0 && (c.Kind != yaml.ScalarNode || strings.TrimSpace(c.Value) != mergeGroupOnly) {
				problems = append(problems, "job "+id+" step "+strconv.Itoa(i)+" has an if condition")
			}
			if job.Steps[i].ContinueOnError.Kind != 0 {
				problems = append(problems, "job "+id+" step "+strconv.Itoa(i)+" sets continue-on-error")
			}
		}
	}
	return problems
}

func TestRepoContract_MandatoryGatesNameRealCIJobs(t *testing.T) { // CON-4, CON-5, PIP-2
	t.Parallel()
	pol := repoPolicy(t)
	eff, err := pol.Resolve([]string{"internal/verify/verify.go"})
	if err != nil {
		t.Fatalf("Resolve: %v", err)
	}
	cfg := dogfoodInstall(t)
	reg := cfg.GateRegistry()

	got := map[string]contract.Obligation{}
	for _, ob := range eff.VerifyGates {
		got[ob.Gate.CheckID] = ob
	}
	var ids []string
	for id, ob := range got {
		ids = append(ids, id)
		ref := contract.GateRef{ProducerID: producer, WorkflowID: workflow, WorkflowRevision: pin, CheckID: id}
		if diff := cmp.Diff(ref, ob.Gate.GateRef); diff != "" {
			t.Errorf("gate %s ref (-want +got):\n%s", id, diff)
		}
		if !ob.Gate.Mandatory || ob.Gate.Name != id {
			t.Errorf("gate %s: mandatory=%v name=%q", id, ob.Gate.Mandatory, ob.Gate.Name)
		}
		if ok, err := reg.Registered(t.Context(), ref); err != nil || !ok {
			t.Errorf("gate %s is not in the install registry (err %v)", id, err)
		}
		wantOwner, wantSource := contract.OwnerContract, contract.FileName
		if slices.Contains(baselineGates, id) {
			wantOwner, wantSource = contract.OwnerFactory, contract.SourceBaseline
		}
		if ob.Owner != wantOwner || !slices.Equal(ob.Sources, []string{wantSource}) {
			t.Errorf("gate %s: owner %q sources %q, want %q from %q", id, ob.Owner, ob.Sources, wantOwner, wantSource)
		}
	}
	slices.Sort(ids)
	want := slices.Sorted(slices.Values(slices.Concat(contractGates, baselineGates)))
	if diff := cmp.Diff(want, ids); diff != "" {
		t.Errorf("verify gates (-want +got):\n%s", diff)
	}
	if len(eff.UnionGates) != 0 {
		t.Errorf("union gates = %d, want none", len(eff.UnionGates))
	}

	ci := repoFile(t, ".github/workflows/ci.yml")
	var wf ciWorkflow
	if err := yaml.Unmarshal(ci, &wf); err != nil {
		t.Fatalf("parse ci.yml: %v", err)
	}
	for _, id := range ids {
		_, isJob := wf.Jobs[id]
		if id == secretScan {
			// WI-40ba adds the job. This assertion then flips: delete it and the exception together.
			if isJob {
				t.Errorf("%s is a CI job now: drop the exception in this test (WI-40ba)", secretScan)
			}
			continue
		}
		if !isJob {
			t.Errorf("gate %s names no job in ci.yml", id)
		}
	}
	jobs := slices.DeleteFunc(slices.Clone(ids), func(id string) bool { return id == secretScan })
	if problems := gateJobProblems(ci, jobs); len(problems) != 0 {
		t.Errorf("ci.yml gate jobs break the static-job rules: %q", problems)
	}
}

func TestGateJobProblems(t *testing.T) { // CON-4, PIP-2: the helper must be able to fail
	t.Parallel()
	for _, tc := range []struct {
		name, yaml string
		want       string // a substring of a reported problem; empty means none
	}{
		{"clean", "jobs:\n  a:\n    runs-on: x\n    steps:\n      - run: y\n", ""},
		{"missing job", "jobs:\n  b:\n    runs-on: x\n", "job a does not exist"},
		{"job name", "jobs:\n  a:\n    name: other\n    runs-on: x\n", "sets a name"},
		{"job if", "jobs:\n  a:\n    if: false\n    runs-on: x\n", "if condition"},
		{"job continue-on-error", "jobs:\n  a:\n    continue-on-error: true\n    runs-on: x\n", "job a sets continue-on-error"},
		{"step continue-on-error", "jobs:\n  a:\n    runs-on: x\n    steps:\n      - run: y\n        continue-on-error: true\n", "step 0 sets continue-on-error"},
		{"step if always", "jobs:\n  a:\n    runs-on: x\n    steps:\n      - run: y\n        if: always()\n", "step 0 has an if condition"},
		{"step if negated merge group", "jobs:\n  a:\n    runs-on: x\n    steps:\n      - run: y\n        if: github.event_name != 'merge_group'\n", "step 0 has an if condition"},
		{"step name and merge-group if are allowed", "jobs:\n  a:\n    runs-on: x\n    steps:\n      - name: z\n        if: github.event_name == 'merge_group'\n        run: y\n", ""},
		{"matrix", "jobs:\n  a:\n    runs-on: x\n    strategy:\n      matrix:\n        v: [1, 2]\n", "job a uses a strategy (matrix legs rename the check)"},
		{"reusable workflow", "jobs:\n  a:\n    uses: ./.github/workflows/other.yml\n", "job a calls a reusable workflow (the check is renamed caller / callee)"},
		{"not yaml", "jobs: [", "does not parse"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			problems := gateJobProblems([]byte(tc.yaml), []string{"a"})
			if tc.want == "" {
				if len(problems) != 0 {
					t.Errorf("problems = %q, want none", problems)
				}
				return
			}
			if !slices.ContainsFunc(problems, func(p string) bool { return strings.Contains(p, tc.want) }) {
				t.Errorf("problems = %q, want one containing %q", problems, tc.want)
			}
		})
	}
}

func TestRepoContract_ProtectedPaths(t *testing.T) { // CON-6, SEC-11
	t.Parallel()
	pol := repoPolicy(t)
	// ForPath does not stat files, so virtual paths are fine.
	for _, path := range []string{
		".factory.yaml", ".github/CODEOWNERS", ".github/workflows/ci.yml", ".github/actions/x/action.yml",
		"CODEOWNERS", "docs/CODEOWNERS", "internal/x/.factory.yaml", "docs/.factory.yml",
		".GitHub/workflows/ci.yml", ".github/WORKFLOWS/ci.yml", "Docs/codeowners",
	} {
		t.Run(path, func(t *testing.T) {
			t.Parallel()
			pp, err := pol.ForPath(path)
			if err != nil {
				t.Fatalf("ForPath(%s): %v", path, err)
			}
			if !pp.Protected || pp.Access != contract.AccessForbidden {
				t.Errorf("%s: protected=%v access=%v, want protected and forbidden", path, pp.Protected, pp.Access)
			}
		})
	}
}

func TestRepoContract_SensitivePaths(t *testing.T) { // SEC-5: defence in depth beside the protected set (WI-40c)
	t.Parallel()
	pol := repoPolicy(t)
	root := os.DirFS(repoRoot)
	for _, tc := range []struct {
		path string
		want bool
		// virtual skips the existence check, for a path the repository does not contain.
		virtual bool
	}{
		{"internal/verify/decide.go", true, false},
		{"internal/gate/gate.go", true, false},
		{"internal/activation/approve.go", true, false},
		{"internal/audit/audit.go", true, false},
		{"internal/forge/github/client.go", true, false},
		{"cmd/factory/contract.go", true, false},
		{"api/openapi.yaml", true, false},
		{"testbeds/dogfood/install.yaml", true, false},
		{"testbeds/cmd/dogfood/main.go", true, false},
		{"scripts/check-dco.sh", true, false},
		{"tools/go.mod", true, false},
		{".claude/settings.json", true, false},
		{"Makefile", true, false},
		{".golangci.yml", true, false},
		{"AGENTS.md", true, false},
		{"CLAUDE.md", true, false},
		{"go.mod", true, false},
		{"go.sum", true, false},
		{".gitattributes", true, false},
		{".pre-commit-config.yaml", true, false},
		{"README.md", false, false},
		{"PRD.md", true, false},
		{"docs/backlog.md", true, false},
		{"LICENSE", false, false},
		{"testbeds/README.md", false, false},
		{"testbeds/rulesets/ruleset.go", true, false},
		{"testbeds/go.mod", true, false},
		{"testbeds/go.sum", true, false},
		{"testbeds/switchesk8s/eval.go", true, false},
		{".github/dependabot.yml", true, false},
		// Nested .gitattributes files do not exist in the repository; the glob must still match them at any depth.
		{"docs/.gitattributes", true, true},
		{"internal/x/.gitattributes", true, true},
		// Build overrides: GNU make prefers GNUmakefile, vendor/ switches go to -mod=vendor, go.work redirects modules.
		{"GNUmakefile", true, true},
		{"vendor/modules.txt", true, true},
		{"vendor/golang.org/x/sync/errgroup/errgroup.go", true, true},
		{"testbeds/vendor/modules.txt", true, true},
		{"go.work", true, true},
		{"go.work.sum", true, true},
		// Agent instruction and config files steer the contributor agents (SEC-1, SEC-9).
		{"docs/CLAUDE.md", true, true},
		{"testbeds/AGENTS.md", true, true},
		{"CLAUDE.local.md", true, true},
		{"AGENTS.override.md", true, true},
		{"GEMINI.md", true, true},
		{".mcp.json", true, true},
		{".codex/config.toml", true, true},
	} {
		t.Run(tc.path, func(t *testing.T) {
			t.Parallel()
			// A typo in a path or glob must not pass: the file has to exist.
			if _, err := fs.Stat(root, tc.path); err != nil && !tc.virtual {
				t.Fatalf("stat %s: %v", tc.path, err)
			}
			pp, err := pol.ForPath(tc.path)
			if err != nil {
				t.Fatalf("ForPath(%s): %v", tc.path, err)
			}
			if pp.Sensitive != tc.want {
				t.Errorf("%s: sensitive = %v, want %v", tc.path, pp.Sensitive, tc.want)
			}
		})
	}
}

func TestRepoContract_ProvenanceRequiresSignOff(t *testing.T) { // NFR-6, NFR-7
	t.Parallel()
	pp, err := repoPolicy(t).ForPath("internal/verify/verify.go")
	if err != nil {
		t.Fatal(err)
	}
	for _, trailer := range []string{"Assisted-by", "Signed-off-by"} {
		if !slices.Contains(pp.ProvenanceTrailers, trailer) {
			t.Errorf("trailers %q lack %s", pp.ProvenanceTrailers, trailer)
		}
	}
}

func TestRepoCodeowners_OwnerOwnsApprovalPaths(t *testing.T) { // CON-2
	t.Parallel()
	f, err := codeowners.Parse(".github/CODEOWNERS", repoFile(t, ".github/CODEOWNERS"))
	if err != nil {
		t.Fatalf("parse CODEOWNERS: %v", err)
	}
	if w := f.Warnings(); len(w) != 0 {
		t.Errorf("warnings: %+v", w)
	}
	want := []codeowners.Owner{{Kind: codeowners.OwnerUser, Login: ownerLogin}}
	for _, path := range []string{".factory.yaml", ".github/CODEOWNERS", ".github/workflows/ci.yml", "internal/verify/verify.go"} {
		owners, _, err := f.Owners(t.Context(), path)
		if err != nil {
			t.Fatalf("Owners(%s): %v", path, err)
		}
		if diff := cmp.Diff(want, owners); diff != "" {
			t.Errorf("%s owners (-want +got):\n%s", path, diff)
		}
	}
}

// commitMain puts files on the default branch of repo and returns the new head.
func commitMain(t *testing.T, fg *fake.Forge, repo forge.RepoID, files map[string]string) string {
	t.Helper()
	parent, err := fg.ResolveRef(t.Context(), repo, "main")
	if err != nil {
		t.Fatal(err)
	}
	sha := commitOn(t, fg, repo, parent, files)
	if err := fg.SetRef(t.Context(), repo, "refs/heads/main", sha); err != nil {
		t.Fatal(err)
	}
	return sha
}

func commitOn(t *testing.T, fg *fake.Forge, repo forge.RepoID, parent string, files map[string]string) string {
	t.Helper()
	entries := make([]gittree.Entry, 0, len(files))
	for p, d := range files {
		entries = append(entries, gittree.Entry{Path: p, Mode: gittree.ModeBlob, Data: []byte(d)})
	}
	sha, err := fg.CommitTree(t.Context(), repo, []string{parent}, "c", entries)
	if err != nil {
		t.Fatal(err)
	}
	return sha
}

func addActor(t *testing.T, fg *fake.Forge, repo forge.RepoID, login string, kind forge.ActorKind, perm forge.Permission) forge.Actor {
	t.Helper()
	a, err := fg.AddActor(t.Context(), login, kind)
	if err != nil {
		t.Fatal(err)
	}
	if err := fg.SetRepoPermission(t.Context(), repo, a.ID, perm); err != nil {
		t.Fatal(err)
	}
	return a
}

func principalOf(a forge.Actor) authz.Principal {
	kind := authz.PrincipalUser
	switch a.Kind {
	case forge.ActorBot:
		kind = authz.PrincipalBot
	case forge.ActorApp:
		kind = authz.PrincipalApp
	case forge.ActorUnknown, forge.ActorUser:
	}
	return authz.Principal{Forge: a.Forge, ID: a.ID, Login: a.Login, Kind: kind}
}

func TestRepoCodeowners_OnlyTheOwnerIsContractOwner(t *testing.T) { // CON-2, SEC-10, SEC-11
	t.Parallel()
	ctx := t.Context()
	fg := fake.New(fixedNow)
	repo, err := fg.AddRepo(ctx, "lightsout", false)
	if err != nil {
		t.Fatal(err)
	}
	sha := commitMain(t, fg, repo, map[string]string{".github/CODEOWNERS": string(repoFile(t, ".github/CODEOWNERS"))})
	file, err := codeowners.Load(ctx, fg, repo, sha)
	if err != nil {
		t.Fatalf("Load: %v", err)
	}
	rs := codeowners.NewRoleSource(file, fg)
	target := authz.Target{Scope: authz.Scope{Kind: authz.ScopeRepo, ID: string(repo)}, Paths: []string{contract.FileName}}

	owner := addActor(t, fg, repo, ownerLogin, forge.ActorUser, forge.PermWrite)
	other := addActor(t, fg, repo, "someone-else", forge.ActorUser, forge.PermWrite)
	app := addActor(t, fg, repo, ownerLogin, forge.ActorApp, forge.PermWrite)
	bot := addActor(t, fg, repo, ownerLogin, forge.ActorBot, forge.PermWrite)
	reader := addActor(t, fg, repo, ownerLogin, forge.ActorUser, forge.PermRead)
	// The owner, demoted: GitHub counts a code owner only with write access.
	demoted := addActor(t, fg, repo, ownerLogin, forge.ActorUser, forge.PermWrite)
	if err := fg.SetRepoPermission(ctx, repo, demoted.ID, forge.PermRead); err != nil {
		t.Fatal(err)
	}
	for _, tc := range []struct {
		name  string
		actor forge.Actor
		want  bool
	}{
		{"owner with write access", owner, true},
		{"another user with write access", other, false},
		{"app whose login is the owner's", app, false},
		{"bot whose login is the owner's", bot, false},
		{"owner login with read access only", reader, false},
		{"owner demoted to read access", demoted, false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			got, err := rs.HasRole(ctx, principalOf(tc.actor), authz.RoleContractOwner, target)
			if err != nil {
				t.Fatalf("HasRole: %v", err)
			}
			if got != tc.want {
				t.Errorf("HasRole = %v, want %v", got, tc.want)
			}
		})
	}
}

// fixedNow is the clock of the rig tests: a fixed instant, so nothing depends on the wall clock.
func fixedNow() time.Time { return time.Date(2026, 11, 29, 12, 0, 0, 0, time.UTC) }

// proposalRig is an activator over a fake forge whose default branch holds the repository's own policy files.
type proposalRig struct {
	fg    *fake.Forge
	repo  forge.RepoID
	act   *activation.Activator
	main  map[string]string
	base  string
	owner forge.Actor
	other forge.Actor
	n     atomic.Int32

	gates *recordingGates

	st      store.Store
	denials *audit.Log
	router  *loop.Router
}

// recordingGates passes every proposal and records the names of the mandatory gates the trusted policy demands of
// the paths, so a test can pin which gates govern a proposal.
type recordingGates struct {
	mu        sync.Mutex
	calls     int
	mandatory []string
}

func (g *recordingGates) ProposalGates(_ context.Context, trusted *contract.Policy, _ forge.RepoID, _ int, _ string, paths []string) (bool, error) {
	eff, err := trusted.Resolve(paths)
	if err != nil {
		return false, err
	}
	var names []string
	for _, list := range [][]contract.Obligation{eff.VerifyGates, eff.UnionGates} {
		for i := range list {
			if list[i].Gate.Mandatory {
				names = append(names, list[i].Gate.Name)
			}
		}
	}
	sort.Strings(names)
	g.mu.Lock()
	defer g.mu.Unlock()
	g.calls++
	g.mandatory = names
	return true, nil
}

func (g *recordingGates) recorded() (int, []string) {
	g.mu.Lock()
	defer g.mu.Unlock()
	return g.calls, slices.Clone(g.mandatory)
}

func newProposalRig(t *testing.T) *proposalRig {
	t.Helper()
	ctx := t.Context()
	cfg := dogfoodInstall(t)
	base, err := cfg.Baseline()
	if err != nil {
		t.Fatal(err)
	}
	// The fake forge names its principals "fake", so the authorizer and router must too.
	authzCfg := cfg.AuthzConfig()
	authzCfg.Forge = fakeForge
	now := fixedNow
	r := &proposalRig{fg: fake.New(now), gates: &recordingGates{}}
	if r.repo, err = r.fg.AddRepo(ctx, "lightsout", false); err != nil {
		t.Fatal(err)
	}
	r.owner = addActor(t, r.fg, r.repo, ownerLogin, forge.ActorUser, forge.PermWrite)
	r.other = addActor(t, r.fg, r.repo, "someone-else", forge.ActorUser, forge.PermWrite)
	r.main = map[string]string{
		".factory.yaml":            string(repoFile(t, ".factory.yaml")),
		".github/CODEOWNERS":       string(repoFile(t, ".github/CODEOWNERS")),
		".github/workflows/ci.yml": string(repoFile(t, ".github/workflows/ci.yml")),
		"README.md":                "hello\n",
		"internal/x/x.go":          "package x\n",
	}
	r.base = commitMain(t, r.fg, r.repo, r.main)

	st, err := memstore.New(now)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = st.Close() })
	r.st = st
	denials, err := audit.New(st.Denials(), now)
	if err != nil {
		t.Fatal(err)
	}
	r.denials = denials
	parser, err := contract.NewParser()
	if err != nil {
		t.Fatal(err)
	}
	r.act, err = activation.New(activation.Deps{
		Forge: r.fg, Identities: r.fg, State: st, Denials: denials, Clock: now, Parser: parser, Gates: r.gates,
	}, activation.Config{
		Forge: fakeForge, InstallID: cfg.Installation().ID, InstallRevision: pin, BuildVersion: "test-build",
		Baseline: base, Defaults: cfg.Defaults(), Registry: cfg.GateRegistry(), Authz: authzCfg,
		DefaultBranch: func(context.Context, forge.RepoID) (string, error) { return "refs/heads/main", nil },
	})
	if err != nil {
		t.Fatal(err)
	}
	// The router is the production one: it re-reads the comment, builds the decision and hands it to the activator.
	az, err := authz.New(authzCfg, codeowners.NewRoleSource(nil, r.fg), denials, now)
	if err != nil {
		t.Fatal(err)
	}
	r.router, err = loop.NewRouter(loop.RouterDeps{
		Authz: az, Reader: r.fg, Now: now, Logger: slog.New(slog.DiscardHandler), ChangeVerbs: []loop.ChangeVerb{r.act.Verb()},
	}, loop.RouterConfig{
		Forge:        fakeForge,
		PerPrincipal: loop.Limit{Burst: 1000, Every: time.Second}, PerRepo: loop.Limit{Burst: 1000, Every: time.Second},
	})
	if err != nil {
		t.Fatal(err)
	}
	return r
}

// say posts a comment on pr as author and routes it through the router into a store transaction, as the loop does.
func (r *proposalRig) say(t *testing.T, pr int, author forge.Actor, body string) error {
	t.Helper()
	c, err := r.fg.AddComment(t.Context(), r.repo, pr, author, body)
	if err != nil {
		t.Fatal(err)
	}
	fn, _, err := r.router.Route(t.Context(), c, string(r.repo), "work-"+c.ID)
	if err != nil || fn == nil {
		return err
	}
	return r.st.Tx(t.Context(), fn)
}

// changeRow reports whether the store holds a change row for pr.
func (r *proposalRig) changeRow(t *testing.T, pr int) (store.Row, bool) {
	t.Helper()
	issue, err := r.fg.GetIssue(t.Context(), r.repo, pr)
	if err != nil {
		t.Fatal(err)
	}
	var row store.Row
	err = r.st.Tx(t.Context(), func(ctx context.Context, tx store.Txn) error {
		var gerr error
		row, gerr = tx.Get(ctx, store.KindChange, issue.NodeID)
		return gerr
	})
	if errors.Is(err, store.ErrNotFound) {
		return store.Row{}, false
	}
	if err != nil {
		t.Fatal(err)
	}
	return row, true
}

func (r *proposalRig) denialReasons(t *testing.T) []string {
	t.Helper()
	es, err := r.st.Denials().Read(t.Context(), 1, 1000)
	if err != nil {
		t.Fatal(err)
	}
	var out []string
	for i := range es {
		out = append(out, es[i].Attrs["denial_reason"])
	}
	return out
}

// open commits main's tree with changes on top of main and opens a pull request for it.
func (r *proposalRig) open(t *testing.T, changes map[string]string) int {
	t.Helper()
	tree := map[string]string{}
	for k, v := range r.main {
		tree[k] = v
	}
	for k, v := range changes {
		tree[k] = v
	}
	ref := "refs/heads/proposal-" + strconv.Itoa(int(r.n.Add(1)))
	if err := r.fg.SetRef(t.Context(), r.repo, ref, commitOn(t, r.fg, r.repo, r.base, tree)); err != nil {
		t.Fatal(err)
	}
	pr, err := r.fg.AddPullRequest(t.Context(), r.repo, r.owner, r.repo, ref, "main")
	if err != nil {
		t.Fatal(err)
	}
	return pr.Number
}

func (r *proposalRig) reason(t *testing.T, pr int) activation.Reason {
	t.Helper()
	_, err := r.act.Prepare(t.Context(), r.repo, pr)
	var be *activation.BlockedError
	if !errors.As(err, &be) {
		t.Fatalf("Prepare error = %v, want a *BlockedError", err)
	}
	return be.Reason
}

func TestRepoContract_BootstrapProposalPlan(t *testing.T) { // CON-2, CON-6, CON-10
	t.Parallel()
	r := newProposalRig(t)
	edited := r.main[".factory.yaml"] + "# one more line\n"

	t.Run("a one-line edit to the contract is a proposal at generation 0", func(t *testing.T) {
		t.Parallel()
		plan, err := r.act.Prepare(t.Context(), r.repo, r.open(t, map[string]string{".factory.yaml": edited}))
		if err != nil {
			t.Fatalf("Prepare: %v", err)
		}
		if plan.Generation() != 0 || plan.TrustedBase() != r.base {
			t.Errorf("generation %d base %s, want 0 and %s", plan.Generation(), plan.TrustedBase(), r.base)
		}
		areas := plan.Areas()
		if len(areas) != 1 {
			t.Fatalf("areas = %+v, want one", areas)
		}
		if !slices.Contains(areas[0].Paths, contract.FileName) {
			t.Errorf("area paths %q lack %s", areas[0].Paths, contract.FileName)
		}
		if !strings.Contains(areas[0].Key, ".github/CODEOWNERS") || !strings.Contains(areas[0].Key, r.base) {
			t.Errorf("area key %q does not name the trusted .github/CODEOWNERS at %s", areas[0].Key, r.base)
		}
	})

	for _, tc := range []struct {
		name    string
		changes map[string]string
		want    activation.Reason
	}{
		{"a product change beside the contract", map[string]string{".factory.yaml": edited, "README.md": "changed\n"}, activation.ReasonMixed},
		{"a product change alone", map[string]string{"README.md": "changed\n"}, activation.ReasonNotProposal},
		{
			"a gate the install registry does not know (CON-4)",
			map[string]string{".factory.yaml": strings.Replace(r.main[".factory.yaml"], "provenance:",
				"    - { name: nope, producerId: \""+producer+"\", workflowId: \""+workflow+"\", workflowRevision: \""+pin+"\", checkId: nope, mandatory: true }\nprovenance:", 1)},
			activation.ReasonInvalidContracts,
		},
	} {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			if got := r.reason(t, r.open(t, tc.changes)); got != tc.want {
				t.Errorf("reason = %q, want %q", got, tc.want)
			}
		})
	}
}

func TestRepoContract_ProposalCannotSupplyItsOwnOwnership(t *testing.T) { // CON-2, SEC-10, SEC-11
	t.Parallel()
	r := newProposalRig(t)
	edited := r.main[".factory.yaml"] + "# one more line\n"
	ctx := t.Context()
	// The proposal's CODEOWNERS hands everything to someone-else. If the activator read it, someone-else would be
	// granted and the owner denied, so each half of this test discriminates.
	rewritten := "* @someone-else\n"
	pr := r.open(t, map[string]string{".github/CODEOWNERS": rewritten, ".factory.yaml": edited})
	plan, err := r.act.Prepare(ctx, r.repo, pr)
	if err != nil {
		t.Fatalf("Prepare: %v", err)
	}
	areas := plan.Areas()
	if len(areas) != 1 {
		t.Fatalf("areas = %+v, want the one the trusted CODEOWNERS gives", areas)
	}
	for _, p := range []string{".github/CODEOWNERS", contract.FileName} {
		if !slices.Contains(areas[0].Paths, p) {
			t.Errorf("area paths %q lack %s", areas[0].Paths, p)
		}
	}
	// The activator reads the trusted base, so someone-else is denied: no-role, audited, and nothing is recorded.
	cmd := "/lightsout activate-contract " + areas[0].Revision
	if err := r.say(t, pr, r.other, cmd); err == nil {
		t.Fatal("someone-else approved the contract under the proposal's own CODEOWNERS")
	}
	if !slices.Contains(r.denialReasons(t), "no-role") {
		t.Errorf("denial reasons = %v, want no-role", r.denialReasons(t))
	}
	if _, ok := r.changeRow(t, pr); ok {
		t.Error("a denied approval left a change row")
	}
	// A revision the plan does not know is checked against the first area and denied as stale (SEC-11).
	stale := "/lightsout activate-contract " + strings.Repeat("f", 40)
	if err := r.say(t, pr, r.owner, stale); err == nil {
		t.Fatal("the owner's approval of a stale revision was accepted")
	}
	if _, ok := r.changeRow(t, pr); ok {
		t.Error("a stale approval left a change row")
	}
	if !slices.Contains(r.denialReasons(t), "stale") {
		t.Errorf("denial reasons = %v, want stale", r.denialReasons(t))
	}
	if err := r.say(t, pr, r.owner, cmd); err != nil {
		t.Fatalf("owner: %v", err)
	}
	row, ok := r.changeRow(t, pr)
	if !ok || !strings.Contains(string(row.Payload), `"state":"collecting"`) ||
		!strings.Contains(string(row.Payload), `"pending":[{"area":`) || !strings.Contains(string(row.Payload), `"principal":"`+fakeForge+":"+r.owner.ID+`"`) {
		t.Errorf("change row = %+v, %v, want the owner's pending approval", row, ok)
	}
}

func TestRepoContract_GenerationZeroProposalIsGatedByBaselineOnly(t *testing.T) { // CON-2, CON-6
	t.Parallel()
	r := newProposalRig(t)
	pr := r.open(t, map[string]string{".factory.yaml": r.main[".factory.yaml"] + "# one more line\n"})
	plan, err := r.act.Prepare(t.Context(), r.repo, pr)
	if err != nil {
		t.Fatalf("Prepare: %v", err)
	}
	// No approvals exist yet, so Approve fails; what matters is which gates it asked about first.
	_, _ = r.act.Approve(t.Context(), r.repo, pr, plan.Head())
	calls, got := r.gates.recorded()
	if calls == 0 {
		t.Fatal("Approve did not consult the proposal gates")
	}
	// At generation 0 the trusted policy is the install baseline alone, not the proposal's own gates.
	if diff := cmp.Diff([]string{"secret-scan", "vuln"}, got); diff != "" {
		t.Errorf("mandatory gates of a generation 0 proposal (-want +got):\n%s", diff)
	}
}

func TestRepoContract_NotActivatedHasNoActivePolicy(t *testing.T) { // CON-1
	t.Parallel()
	r := newProposalRig(t)
	if _, err := r.act.Active(t.Context(), r.repo); !errors.Is(err, activation.ErrNoActivePolicy) {
		t.Errorf("Active error = %v, want ErrNoActivePolicy", err)
	}
	if _, err := r.act.ActivePolicy(t.Context(), r.repo); !errors.Is(err, activation.ErrNoActivePolicy) {
		t.Errorf("ActivePolicy error = %v, want ErrNoActivePolicy", err)
	}
}

func TestRepoContract_InRepoGatesAreBlockedUnpinned(t *testing.T) { // CON-6, PIP-2
	t.Parallel()
	eff, err := repoPolicy(t).Resolve([]string{"internal/verify/verify.go"})
	if err != nil {
		t.Fatalf("Resolve: %v", err)
	}
	h, c := strings.Repeat("a", 40), strings.Repeat("b", 40)
	target := gate.Target{Forge: "github", Repo: repoID, PR: 1, HeadSHA: h, CandidateSHA: c}
	allGates := slices.Concat(contractGates, baselineGates)
	// execution builds a job report in the adapter's shape (internal/forge/github/checks.go): the workflow repo and
	// path are the run's repository and file, not the contract's workflowId.
	execution := func(id, workflowCommit string) forge.JobExecution {
		return forge.JobExecution{
			Repo: repoID, CandidateSHA: c, Event: "merge_group", ProducerAppID: "15368",
			WorkflowRepo: "1467020095", WorkflowPath: ".github/workflows/ci.yml", WorkflowCommit: workflowCommit,
			JobKey: id, RunID: "run-" + id, RunAttempt: "1", JobID: "job-" + id,
			Conclusion: forge.ConclusionSuccess, Provenance: forge.ProvenanceComplete,
			Started: fixedNow(), Completed: fixedNow().Add(time.Minute),
		}
	}
	evaluate := func(workflowCommit string) gate.Decision {
		ev := gate.Evidence{Complete: true}
		for _, id := range allGates {
			ev.Executions = append(ev.Executions, execution(id, workflowCommit))
		}
		return gate.Evaluate(eff, target, ev)
	}
	obligations := func(d gate.Decision) map[string]gate.ObligationResult {
		seen := map[string]gate.ObligationResult{}
		for _, ob := range d.Obligations {
			seen[ob.Gate.CheckID] = ob
		}
		return seen
	}

	t.Run("candidate-commit run is unpinned", func(t *testing.T) {
		t.Parallel()
		// An in-repo workflow runs at the candidate commit, so it never matches the pinned revision.
		d := evaluate(c)
		if d.Disposition == gate.Pass {
			t.Errorf("disposition = %q, want not a pass", d.Disposition)
		}
		seen := obligations(d)
		for _, id := range allGates {
			ob, ok := seen[id]
			if !ok {
				t.Errorf("no obligation for %s", id)
				continue
			}
			if ob.Disposition != gate.Blocked || ob.Reason != gate.ReasonMissing || !slices.Contains(ob.Evidence, gate.ReasonUnpinned) {
				t.Errorf("%s: %q %q evidence %q, want blocked, missing, evidence including unpinned",
					id, ob.Disposition, ob.Reason, ob.Evidence)
			}
		}
	})

	t.Run("run at the pinned revision matches", func(t *testing.T) {
		t.Parallel()
		// The positive control: the same gates, evidence and target pass when the run is at the pin, so the negative
		// above blocks because of the pin and not because of a malformed gate identity.
		d := evaluate(pin)
		seen := obligations(d)
		for _, id := range allGates {
			ob, ok := seen[id]
			if !ok {
				t.Errorf("no obligation for %s", id)
				continue
			}
			if ob.Disposition != gate.Pass {
				t.Errorf("%s: %q %q evidence %q, want pass", id, ob.Disposition, ob.Reason, ob.Evidence)
			}
		}
		if d.Disposition != gate.Pass {
			t.Errorf("disposition = %q, want pass", d.Disposition)
		}
	})
}
