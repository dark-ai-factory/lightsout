// Copyright 2026 The Lightsout Authors
// SPDX-License-Identifier: Apache-2.0

package main

import (
	"io/fs"
	"os"
	"slices"
	"strings"
	"testing"

	"github.com/google/go-cmp/cmp"
	"go.yaml.in/yaml/v3"

	"github.com/elliott-davis/lightsout/internal/activation"
	"github.com/elliott-davis/lightsout/internal/codeowners"
	"github.com/elliott-davis/lightsout/internal/contract"
	"github.com/elliott-davis/lightsout/internal/forge"
	"github.com/elliott-davis/lightsout/internal/forge/fake"
	"github.com/elliott-davis/lightsout/internal/forge/gittree"
	"github.com/elliott-davis/lightsout/internal/pathglob"
	"github.com/elliott-davis/lightsout/internal/shape"
)

// guardrailRow is a path the dogfood install baseline must protect (WI-40c). A virtual row does not exist in the
// repository: it checks that a glob matches a path a contributor could add.
type guardrailRow struct {
	path    string
	virtual bool
}

// guardrailPaths lists the paths whose change must fail Verify and need an owner-led protected proposal. Real files
// are stat-checked, so a typo fails.
func guardrailPaths() []guardrailRow {
	var rows []guardrailRow
	for _, p := range []string{
		// The packages named in #198.
		"internal/gate/gate.go", "internal/verify/decide.go", "internal/contract/contract.go", "internal/authz/authz.go",
		"internal/codeowners/load.go", "internal/harness/harness.go", "internal/halt/state.go",
		"internal/breaker/breaker.go", "internal/audit/audit.go", "internal/holdout/store.go",
		"internal/secregress/doc.go", "internal/install/config.go", "internal/server/server.go",
		"internal/activation/approve.go", "internal/shape/evaluate.go", "internal/pathglob/pathglob.go",
		"internal/api/gen/api.gen.go", "internal/harness/testdata/planted/dot-claude/settings.json",
		// Everything else.
		"cmd/factory/contract.go", "api/openapi.yaml", "tools/fdump/main.go", "tools/go.mod",
		".github/workflows/ci.yml", ".github/CODEOWNERS", ".github/dependabot.yml",
		".golangci.yml", "Makefile", "scripts/check-dco.sh", "go.mod", "go.sum", ".gitattributes",
		"testbeds/dogfood/install.yaml", "testbeds/cmd/dogfood/main.go", "testbeds/go.mod", "testbeds/go.sum",
		"testbeds/rulesets/ruleset.go", "testbeds/switchesk8s/eval.go", "testbeds/README.md",
		".claude/settings.json", ".claude/hooks/stop-check.sh", ".claude/agents/implementor.md",
		".claude/skills/codex/SKILL.md", ".claude/workflows/work-item.js",
		"AGENTS.md", "CLAUDE.md", ".pre-commit-config.yaml", ".gitignore",
		"PRD.md", "docs/backlog.md", "docs/design/harness.md", "LICENSE",
	} {
		rows = append(rows, guardrailRow{path: p})
	}
	for _, p := range []string{
		// Build files.
		"makefile", "GNUmakefile", "testbeds/Makefile", "testbeds/GNUmakefile", "testbeds/go.work", "go.work",
		"go.work.sum", "vendor/modules.txt", "testbeds/vendor/modules.txt",
		// New Go files.
		"evil_test.go", "docs/evil/evil_test.go", "testbeds/newpkg/x_test.go",
		// Attributes and ignore files.
		"docs/x/.gitattributes", "docs/.gitignore", "sub/.gitignore", ".gitmodules", ".lfsconfig",
		// Alternate golangci-lint configs: the pinned golangci-lint prefers them over .golangci.yml.
		".golangci.yaml", ".golangci.json", ".golangci.toml", "docs/.golangci.yaml",
		// Product documents that the backlog skill and workflow read.
		"docs/design/new.md",
		// Other editor, agent, toolchain and hook-runner config.
		".devcontainer/devcontainer.json", "docs/.devcontainer/devcontainer.json", "lightsout.code-workspace",
		".idea/workspace.xml", "mise.toml", ".mise.toml", ".tool-versions", ".cursorrules", ".windsurfrules",
		".windsurf/rules/x.md", ".clinerules", ".junie/guidelines.md", ".kiro/steering/x.md", ".roo/rules/x.md",
		".husky/pre-commit", "lefthook.yml",
		// Agent tooling.
		"sub/.claude/settings.json", "docs/.claude/skills/x/SKILL.md", "docs/CLAUDE.md", "testbeds/AGENTS.md",
		"CLAUDE.local.md", "AGENTS.override.md", "GEMINI.md", ".mcp.json", "docs/.mcp.json", ".codex/config.toml",
		".gemini/settings.json", ".agents/skills/x/SKILL.md", ".agent/rules/r.md", ".cursor/rules/x.mdc",
		".vscode/tasks.json", ".envrc", "docs/.envrc",
		".github/copilot-instructions.md",
		// GitHub community files and tool configs under docs/.
		"docs/.mise/config.toml", "docs/.zed/settings.json", "docs/.continue/config.yaml", "docs/.lefthook.yml",
		"docs/.nvim.lua", "docs/.windsurf/rules/x.md", "docs/AGENT.md", "docs/SECURITY.md", "docs/CONTRIBUTING.md",
		"docs/pull_request_template.md", "docs/PULL_REQUEST_TEMPLATE/x.md", "docs/GOVERNANCE.md", "docs/ISSUE_TEMPLATE.md",
		"docs/issue_template.md", "docs/SUPPORT.md", "docs/CODE_OF_CONDUCT.md", "docs/ISSUE_TEMPLATE/bug.md", "NOTICE",
		"WARP.md", "docs/CRUSH.md", "sub/QWEN.md",
		// Case variants: protected matching folds case.
		"INTERNAL/x/y.txt", ".Claude/settings.json", "MAKEFILE",
	} {
		rows = append(rows, guardrailRow{path: p, virtual: true})
	}
	return rows
}

// sensitiveOnly records the .factory.yaml sensitive entries that are deliberately not protected, with the reason. It
// is empty: PRD.md, docs/backlog.md and docs/design/** are protected because .claude/skills/drive-backlog and
// .claude/workflows/work-item.js take work items and plans from them. The mechanism stays so that a future exception
// has to be written down.
func sensitiveOnly() map[string]string {
	return map[string]string{}
}

func TestRepoContract_GuardrailPathsAreProtected(t *testing.T) { // CON-6, SEC-9
	t.Parallel()
	pol := repoPolicy(t)
	root := os.DirFS(repoRoot)
	f, err := codeowners.Parse(".github/CODEOWNERS", repoFile(t, ".github/CODEOWNERS"))
	if err != nil {
		t.Fatalf("parse CODEOWNERS: %v", err)
	}
	want := []codeowners.Owner{{Kind: codeowners.OwnerUser, Login: ownerLogin}}
	for _, row := range guardrailPaths() {
		t.Run(row.path, func(t *testing.T) {
			t.Parallel()
			if _, err := fs.Stat(root, row.path); err != nil && !row.virtual {
				t.Fatalf("stat %s: %v", row.path, err)
			}
			pp, err := pol.ForPath(row.path)
			if err != nil {
				t.Fatalf("ForPath(%s): %v", row.path, err)
			}
			if !pp.Protected || pp.Access != contract.AccessForbidden {
				t.Errorf("%s: protected=%v access=%v, want protected and forbidden", row.path, pp.Protected, pp.Access)
			}
			owners, _, err := f.Owners(t.Context(), row.path)
			if err != nil {
				t.Fatalf("Owners(%s): %v", row.path, err)
			}
			if diff := cmp.Diff(want, owners); diff != "" {
				t.Errorf("%s owners (-want +got):\n%s", row.path, diff)
			}
		})
	}
}

// sensitiveProblems returns one problem per sensitive entry that is not recorded in only and is not contained in a
// protected pattern, so a sensitive entry that a protected glob does not cover cannot hide behind a lucky row sample.
// Contains is conservative: an entry it cannot prove contained is a problem.
func sensitiveProblems(sensitive, protected []string, only map[string]string) []string {
	var pats []pathglob.Pattern
	for _, p := range protected {
		if g, err := pathglob.Compile(p); err == nil {
			pats = append(pats, g)
		}
	}
	var problems []string
	for _, entry := range sensitive {
		if _, ok := only[entry]; ok {
			continue
		}
		g, err := pathglob.Compile(entry)
		if err != nil {
			problems = append(problems, entry+": does not compile: "+err.Error())
			continue
		}
		if !slices.ContainsFunc(pats, func(p pathglob.Pattern) bool { return pathglob.Contains(p, g) }) {
			problems = append(problems, entry+": no protected pattern contains it")
		}
	}
	return problems
}

func TestSensitiveProblems_RejectsBroadEntries(t *testing.T) { // CON-6, SEC-5
	t.Parallel()
	protected := []string{"internal/**", "cmd/**", "**/Makefile"}
	for _, tc := range []struct {
		entry string
		want  bool // true: a problem
	}{
		{"docs/**", true}, {"**/*.md", true}, {"**", true}, {"internal/**", false}, {"internal/x/**", false}, {"Makefile", false},
	} {
		t.Run(tc.entry, func(t *testing.T) {
			t.Parallel()
			got := sensitiveProblems([]string{tc.entry}, protected, nil)
			if (len(got) > 0) != tc.want {
				t.Errorf("sensitiveProblems(%q) = %q, want a problem: %v", tc.entry, got, tc.want)
			}
		})
	}
	if got := sensitiveProblems([]string{"docs/**"}, protected, map[string]string{"docs/**": "recorded"}); len(got) != 0 {
		t.Errorf("a recorded sensitive-only entry is a problem: %q", got)
	}
}

func TestRepoContract_SensitiveListIsProtectedOrRecorded(t *testing.T) { // CON-6, SEC-5
	t.Parallel()
	var doc struct {
		Paths struct {
			Sensitive []string `yaml:"sensitive"`
		} `yaml:"paths"`
	}
	if err := yaml.Unmarshal(repoFile(t, ".factory.yaml"), &doc); err != nil {
		t.Fatalf("decode .factory.yaml: %v", err)
	}
	if len(doc.Paths.Sensitive) == 0 {
		t.Fatal("paths.sensitive is empty")
	}
	pol := repoPolicy(t)
	base, err := dogfoodInstall(t).Baseline()
	if err != nil {
		t.Fatal(err)
	}
	only := sensitiveOnly()
	rows := guardrailPaths()
	for _, problem := range sensitiveProblems(doc.Paths.Sensitive, base.Protected, only) {
		t.Errorf("sensitive entry %s: protect it in testbeds/dogfood/install.yaml, or record in sensitiveOnly why it stays sensitive-only", problem)
	}
	listed := map[string]bool{}
	for _, entry := range doc.Paths.Sensitive {
		listed[entry] = true
		if _, ok := only[entry]; ok {
			pp, err := pol.ForPath(entry)
			if err != nil {
				t.Fatalf("ForPath(%s): %v", entry, err)
			}
			if !pp.Sensitive || pp.Protected {
				t.Errorf("%s: sensitive=%v protected=%v, want sensitive and not protected", entry, pp.Sensitive, pp.Protected)
			}
			continue
		}
		g, err := pathglob.Compile(entry)
		if err != nil {
			t.Fatalf("compile sensitive entry %q: %v", entry, err)
		}
		if !slices.ContainsFunc(rows, func(r guardrailRow) bool { return g.Match(r.path) }) {
			t.Errorf("sensitive entry %q matches no guardrailPaths row: add a row", entry)
		}
	}
	for entry := range only {
		if !listed[entry] {
			t.Errorf("sensitiveOnly names %q, which is no longer on the sensitive list: remove it", entry)
		}
	}
}

// guardrailRig is a fake forge whose default branch holds a fixture copy of this repository's guardrail files.
type guardrailRig struct {
	fg      *fake.Forge
	repo    forge.RepoID
	base    string
	files   map[string]gittree.Entry
	trusted shape.Trusted
}

func newGuardrailRig(t *testing.T) *guardrailRig { t.Helper(); return newGuardrailRigWith(t, nil) }

// newGuardrailRigWith is newGuardrailRig with mod applied to the base tree before the baseline commit.
func newGuardrailRigWith(t *testing.T, mod func(map[string]gittree.Entry)) *guardrailRig {
	t.Helper()
	ctx := t.Context()
	files := map[string]gittree.Entry{}
	put := func(p string) {
		files[p] = gittree.Entry{Path: p, Mode: gittree.ModeBlob, Data: repoFile(t, p)}
	}
	for _, p := range []string{".factory.yaml", ".github/CODEOWNERS", ".github/workflows/ci.yml", ".gitattributes", "README.md"} {
		put(p)
	}
	for _, row := range guardrailPaths() {
		if !row.virtual {
			put(row.path)
		}
	}
	if mod != nil {
		mod(files)
	}
	cfg := dogfoodInstall(t)
	base, err := cfg.Baseline()
	if err != nil {
		t.Fatal(err)
	}
	fg := fake.New(fixedNow)
	repo, err := fg.AddRepo(ctx, "lightsout", false)
	if err != nil {
		t.Fatal(err)
	}
	r := &guardrailRig{fg: fg, repo: repo, files: files}
	if r.base, err = fg.CommitTree(ctx, repo, nil, "baseline", r.entries(files)); err != nil {
		t.Fatal(err)
	}
	parser, err := contract.NewParser()
	if err != nil {
		t.Fatal(err)
	}
	fsys, err := fg.Tree(ctx, repo, r.base)
	if err != nil {
		t.Fatal(err)
	}
	set, err := contract.Load(ctx, fsys, parser, r.base)
	if err != nil {
		t.Fatal(err)
	}
	pol, err := contract.Compile(set, base, cfg.Defaults())
	if err != nil {
		t.Fatal(err)
	}
	owners, err := codeowners.Load(ctx, fg, repo, r.base)
	if err != nil {
		t.Fatal(err)
	}
	r.trusted = shape.Trusted{Policy: pol, Owners: owners}
	return r
}

func (r *guardrailRig) entries(m map[string]gittree.Entry) []gittree.Entry {
	out := make([]gittree.Entry, 0, len(m))
	for _, e := range m {
		out = append(out, e)
	}
	return out
}

// tree returns a copy of the base tree with mod applied.
func (r *guardrailRig) tree(mod func(map[string]gittree.Entry)) map[string]gittree.Entry {
	m := make(map[string]gittree.Entry, len(r.files))
	for k, v := range r.files {
		m[k] = v
	}
	mod(m)
	return m
}

func (r *guardrailRig) commit(t *testing.T, parents []string, m map[string]gittree.Entry) string {
	t.Helper()
	sha, err := r.fg.CommitTree(t.Context(), r.repo, parents, "c", r.entries(m))
	if err != nil {
		t.Fatal(err)
	}
	return sha
}

// evaluate builds a one-member change whose head and candidate have tree m and returns the protected-path result and
// the decision. The rename, when set, is declared on both commits.
func (r *guardrailRig) evaluate(t *testing.T, m map[string]gittree.Entry, rename [2]string) (shape.Result, shape.Decision) {
	t.Helper()
	head := r.commit(t, []string{r.base}, m)
	cand := r.commit(t, []string{r.base, head}, m)
	if rename[0] != "" {
		for _, sha := range []string{head, cand} {
			if err := r.fg.DeclareRename(t.Context(), r.repo, sha, rename[0], rename[1]); err != nil {
				t.Fatal(err)
			}
		}
	}
	in := shape.Input{
		Forge: fakeForge, Repo: r.repo, Change: "PR_node", PR: 7,
		Group: forge.MergeGroup{
			Repo: r.repo, BaseSHA: r.base, CandidateSHA: cand,
			Members: []forge.QueueMember{{PR: 7, HeadSHA: head, CandidateSHA: cand}},
			State:   forge.GroupActive,
		},
	}
	snap, err := shape.Collect(t.Context(), r.fg, in, r.trusted)
	if err != nil {
		t.Fatalf("Collect: %v", err)
	}
	d := shape.Evaluate(snap, nil)
	for i := range d.Results {
		if d.Results[i].GateID == shape.GateProtectedPath {
			return d.Results[i], d
		}
	}
	t.Fatalf("no %s result in %+v", shape.GateProtectedPath, d.Results)
	return shape.Result{}, d
}

func (r *guardrailRig) wantBlocked(t *testing.T, m map[string]gittree.Entry, rename [2]string, path string) {
	t.Helper()
	res, d := r.evaluate(t, m, rename)
	if res.Disposition != shape.Blocked || res.Reason != shape.ReasonProtectedPath {
		t.Errorf("%s = %s/%q, want %s/%q (paths %q)", shape.GateProtectedPath, res.Disposition, res.Reason,
			shape.Blocked, shape.ReasonProtectedPath, res.Paths)
	}
	if !slices.Contains(res.Paths, path) {
		t.Errorf("paths = %q, want %q among them", res.Paths, path)
	}
	if d.Disposition != shape.Blocked {
		t.Errorf("decision = %s, want %s", d.Disposition, shape.Blocked)
	}
}

// wantWritableAllowed asserts that a change to the writable path p passes protected-path and has no blocked result.
func (r *guardrailRig) wantWritableAllowed(t *testing.T, m map[string]gittree.Entry, p string) {
	t.Helper()
	res, d := r.evaluate(t, m, [2]string{})
	if res.Disposition != shape.Pass {
		t.Errorf("%s = %s/%q, want %s (paths %q)", shape.GateProtectedPath, res.Disposition, res.Reason, shape.Pass, res.Paths)
	}
	for i := range d.Results {
		if d.Results[i].Disposition == shape.Blocked && slices.Contains(d.Results[i].Paths, p) {
			t.Errorf("%s = %s/%q lists %s, want no blocked result for a writable path", d.Results[i].GateID,
				d.Results[i].Disposition, d.Results[i].Reason, p)
		}
		if d.Results[i].GateID == shape.GatePathAccess && d.Results[i].Disposition == shape.Blocked {
			t.Errorf("%s = %s/%q (paths %q), want it not blocked", shape.GatePathAccess, d.Results[i].Disposition,
				d.Results[i].Reason, d.Results[i].Paths)
		}
	}
}

func TestRepoVerify_ProductChangeToGuardrailPathFails(t *testing.T) { // CON-6, SEC-11
	t.Parallel()
	r := newGuardrailRig(t)

	for _, row := range guardrailPaths() {
		name := "edit " + row.path
		if row.virtual {
			name = "add " + row.path
		}
		t.Run(name, func(t *testing.T) {
			t.Parallel()
			m := r.tree(func(m map[string]gittree.Entry) {
				e, ok := m[row.path]
				if !ok {
					e = gittree.Entry{Path: row.path, Mode: gittree.ModeBlob}
				}
				e.Data = append(slices.Clone(e.Data), []byte("\nchanged by a product PR\n")...)
				m[row.path] = e
			})
			r.wantBlocked(t, m, [2]string{}, row.path)
		})
	}

	for _, p := range []string{"Makefile", "go.mod", "AGENTS.md", ".claude/settings.json", "testbeds/dogfood/install.yaml"} {
		t.Run("delete "+p, func(t *testing.T) {
			t.Parallel()
			r.wantBlocked(t, r.tree(func(m map[string]gittree.Entry) { delete(m, p) }), [2]string{}, p)
		})
	}

	t.Run("rename out of a protected path", func(t *testing.T) {
		t.Parallel()
		const from, to = "internal/verify/decide.go", "docs/verify.txt"
		m := r.tree(func(m map[string]gittree.Entry) {
			e := m[from]
			delete(m, from)
			e.Path = to
			m[to] = e
		})
		r.wantBlocked(t, m, [2]string{from, to}, from)
	})

	t.Run("Makefile replaced by a symlink", func(t *testing.T) {
		t.Parallel()
		m := r.tree(func(m map[string]gittree.Entry) {
			m["Makefile"] = gittree.Entry{Path: "Makefile", Mode: gittree.ModeSymlink, Data: []byte("docs/notes.md")}
		})
		r.wantBlocked(t, m, [2]string{}, "Makefile")
	})

	t.Run(".claude replaced by a symlink", func(t *testing.T) {
		t.Parallel()
		m := r.tree(func(m map[string]gittree.Entry) {
			for k := range m {
				if strings.HasPrefix(k, ".claude/") {
					delete(m, k)
				}
			}
			m[".claude"] = gittree.Entry{Path: ".claude", Mode: gittree.ModeSymlink, Data: []byte("elsewhere")}
		})
		res, d := r.evaluate(t, m, [2]string{})
		if res.Disposition != shape.Blocked || (res.Reason != shape.ReasonProtectedPath && res.Reason != shape.ReasonProtectedIndirect) {
			t.Errorf("%s = %s/%q, want blocked with %q or %q (paths %q)", shape.GateProtectedPath, res.Disposition, res.Reason,
				shape.ReasonProtectedPath, shape.ReasonProtectedIndirect, res.Paths)
		}
		if d.Disposition != shape.Blocked {
			t.Errorf("decision = %s, want %s", d.Disposition, shape.Blocked)
		}
		t.Logf(".claude replaced by a symlink: reason %q, paths %q", res.Reason, res.Paths)
	})

	for _, p := range []string{"README.md", ".editorconfig", "docs/notes.md", "docs/a/b.md"} {
		t.Run("positive control "+p, func(t *testing.T) {
			t.Parallel()
			m := r.tree(func(m map[string]gittree.Entry) {
				e := m[p]
				e.Path, e.Mode = p, gittree.ModeBlob
				e.Data = append(slices.Clone(e.Data), []byte("notes\n")...)
				m[p] = e
			})
			r.wantWritableAllowed(t, m, p)
		})
	}
}

// A symlink in the baseline at a path that a wildcard-led protected pattern covers is indirect even when the change
// touches only the link's target: the pattern matches the link's path, never the target's.
func TestRepoVerify_BaseSymlinkAtGuardrailIsIndirect(t *testing.T) { // CON-6, SEC-1
	t.Parallel()
	blob := func(m map[string]gittree.Entry, p string) {
		m[p] = gittree.Entry{Path: p, Mode: gittree.ModeBlob, Data: []byte("target\n")}
	}
	symlink := func(m map[string]gittree.Entry, p, target string) {
		m[p] = gittree.Entry{Path: p, Mode: gittree.ModeSymlink, Data: []byte(target)}
	}
	tests := []struct {
		name string
		base func(map[string]gittree.Entry)
		edit string
		link string
	}{
		{"Makefile", func(m map[string]gittree.Entry) { symlink(m, "Makefile", "docs/notes.md"); blob(m, "docs/notes.md") }, "docs/notes.md", "Makefile"},
		{".claude", func(m map[string]gittree.Entry) {
			for k := range m {
				if strings.HasPrefix(k, ".claude/") {
					delete(m, k)
				}
			}
			symlink(m, ".claude", "docs/tooling")
			blob(m, "docs/tooling/skills/x/SKILL.md")
		}, "docs/tooling/skills/x/SKILL.md", ".claude"},
		{"sub/CLAUDE.md", func(m map[string]gittree.Entry) { symlink(m, "sub/CLAUDE.md", "../docs/a.md"); blob(m, "docs/a.md") }, "docs/a.md", "sub/CLAUDE.md"},
		{"workflows control", func(m map[string]gittree.Entry) {
			for k := range m {
				if strings.HasPrefix(k, ".github/workflows/") {
					delete(m, k)
				}
			}
			symlink(m, ".github/workflows", "../docs/wf")
			blob(m, "docs/wf/ci.md")
		}, "docs/wf/ci.md", ".github/workflows"},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			t.Parallel()
			r := newGuardrailRigWith(t, tt.base)
			m := r.tree(func(m map[string]gittree.Entry) {
				e := m[tt.edit]
				e.Data = append(slices.Clone(e.Data), []byte("changed by a product PR\n")...)
				m[tt.edit] = e
			})
			res, d := r.evaluate(t, m, [2]string{})
			if res.Disposition != shape.Blocked || res.Reason != shape.ReasonProtectedIndirect {
				t.Errorf("%s = %s/%q, want %s/%q (paths %q)", shape.GateProtectedPath, res.Disposition, res.Reason,
					shape.Blocked, shape.ReasonProtectedIndirect, res.Paths)
			}
			if !slices.Contains(res.Paths, tt.link) {
				t.Errorf("paths = %q, want %q among them", res.Paths, tt.link)
			}
			if d.Disposition != shape.Blocked {
				t.Errorf("decision = %s, want %s", d.Disposition, shape.Blocked)
			}
		})
	}
}

// TestRepoVerify_ProductChangeToUncoveredPathFails shows the fail-closed side of the writable allowlist: a path that
// is not writable resolves to no access, and a path that names tooling is protected.
func TestRepoVerify_ProductChangeToUncoveredPathFails(t *testing.T) { // CON-6, CON-7
	t.Parallel()
	r := newGuardrailRig(t)

	for _, p := range []string{
		"foo/new.txt", ".devcontainer/devcontainer.json", ".cursorrules", "mise.toml", ".gitmodules", ".gitignore", "Dockerfile",
		"docs/mise.local.toml", "docs/lefthook.yaml", "docs/.aider.conf.yml", "docs/opencode.json", "docs/x.txt",
	} {
		t.Run("add "+p+" is blocked", func(t *testing.T) {
			t.Parallel()
			m := r.tree(func(m map[string]gittree.Entry) {
				e := m[p]
				e.Path, e.Mode = p, gittree.ModeBlob
				e.Data = append(slices.Clone(e.Data), []byte("x\n")...)
				m[p] = e
			})
			// A protected path fails factory/protected-path; a path no contract entry makes writable resolves to no access and
			// fails factory/path-access.
			res, d := r.evaluate(t, m, [2]string{})
			blocked := res.Disposition == shape.Blocked && slices.Contains(res.Paths, p)
			for i := range d.Results {
				if d.Results[i].GateID == shape.GatePathAccess && d.Results[i].Disposition == shape.Blocked && slices.Contains(d.Results[i].Paths, p) {
					blocked = true
				}
			}
			if !blocked {
				t.Errorf("%s = %s/%q (paths %q), and %s did not block %s", shape.GateProtectedPath, res.Disposition, res.Reason,
					res.Paths, shape.GatePathAccess, p)
			}
			if d.Disposition != shape.Blocked {
				t.Errorf("decision = %s, want %s", d.Disposition, shape.Blocked)
			}
		})
	}
}

func TestRepoContract_GuardrailChangeIsAnOwnerProposal(t *testing.T) { // CON-2, CON-6
	t.Parallel()
	r := newProposalRig(t)

	for _, tc := range []struct {
		name string
		path string
	}{
		{"a new guardrail Go file", "internal/verify/verify.go"},
		{"an edit to the guardrail Go code", "internal/x/x.go"},
		{"the dogfood install config (dogfood-policy-self-authorization)", "testbeds/dogfood/install.yaml"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			plan, err := r.act.Prepare(t.Context(), r.repo, r.open(t, map[string]string{tc.path: "// edit\n"}))
			if err != nil {
				t.Fatalf("Prepare: %v", err)
			}
			if plan.Generation() != 0 {
				t.Errorf("generation = %d, want 0", plan.Generation())
			}
			areas := plan.Areas()
			if len(areas) != 1 {
				t.Fatalf("areas = %+v, want one", areas)
			}
			if !strings.Contains(areas[0].Key, ".github/CODEOWNERS") || !strings.Contains(areas[0].Key, r.base) {
				t.Errorf("area key %q does not name .github/CODEOWNERS at %s", areas[0].Key, r.base)
			}
			if !slices.Contains(areas[0].Paths, tc.path) {
				t.Errorf("area paths %q lack %s", areas[0].Paths, tc.path)
			}
		})
	}

	t.Run("code beside protected documents is one protected proposal", func(t *testing.T) {
		t.Parallel()
		pr := r.open(t, map[string]string{
			"internal/verify/verify.go": "package verify\n", "docs/design/x.md": "# x\n", "docs/backlog.md": "# backlog\n",
		})
		plan, err := r.act.Prepare(t.Context(), r.repo, pr)
		if err != nil {
			t.Fatalf("Prepare (not a %q block): %v", activation.ReasonMixed, err)
		}
		if len(plan.Areas()) != 1 {
			t.Errorf("areas = %+v, want one", plan.Areas())
		}
	})

	t.Run("a guardrail change beside a product change is mixed", func(t *testing.T) {
		t.Parallel()
		got := r.reason(t, r.open(t, map[string]string{"internal/verify/verify.go": "package verify\n", "README.md": "changed\n"}))
		if got != activation.ReasonMixed {
			t.Errorf("reason = %q, want %q", got, activation.ReasonMixed)
		}
	})

	// An uncovered file resolves to no access, so adding it takes an owner proposal first (README, "new file").
	edited := r.main[".factory.yaml"] + "# one more line\n"
	for _, tc := range []struct {
		name    string
		changes map[string]string
		want    activation.Reason
	}{
		{"an uncovered file beside the contract", map[string]string{".factory.yaml": edited, "Dockerfile": "FROM x\n"}, activation.ReasonMixed},
		{"an uncovered file beside guardrail code", map[string]string{"internal/x/x.go": "// edit\n", "Dockerfile": "FROM x\n"}, activation.ReasonMixed},
		{"an uncovered file alone", map[string]string{"Dockerfile": "FROM x\n"}, activation.ReasonNotProposal},
	} {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			if got := r.reason(t, r.open(t, tc.changes)); got != tc.want {
				t.Errorf("reason = %q, want %q", got, tc.want)
			}
		})
	}
}
