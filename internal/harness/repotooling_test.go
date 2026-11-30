// Copyright 2026 The Lightsout Authors
// SPDX-License-Identifier: Apache-2.0

package harness

import (
	"bytes"
	"encoding/json"
	"errors"
	"fmt"
	"io/fs"
	"os"
	"os/exec"
	"path"
	"path/filepath"
	"regexp"
	"slices"
	"strconv"
	"strings"
	"testing"

	"go.yaml.in/yaml/v3"
)

// The repo-tooling fixture (WI-40c) plants this repository's own tracked contributor tooling into a checkout, so the
// SEC-9 tests show that a factory coding harness launched on a checkout of Lightsout loads none of it. It differs
// from the planted fixture in testdata: the files are the real ones, so a new hook or instruction file is picked up
// without editing the tests, and one the instrumentation cannot cover fails them.

const repoTop = "../.."

// hookCommand is the one form of hook command the instrumentation covers.
var hookCommand = regexp.MustCompile(`^"\$CLAUDE_PROJECT_DIR"/\.claude/hooks/([A-Za-z0-9_-]+)\.sh$`)

// repoToolingFiles lists the tracked files of the repository's contributor tooling, relative to the repository root.
// Only tracked files are used, so an untracked .claude/settings.local.json is never copied.
func repoToolingFiles(tb testing.TB) []string {
	tb.Helper()
	abs, absErr := filepath.Abs(repoTop)
	if absErr != nil {
		tb.Fatalf("resolve %s: %v", repoTop, absErr)
	}
	// safe.directory is passed explicitly: HOME is a tempdir, so a global safe.directory setting is not read, and git
	// would refuse a checkout owned by another user (a container or CI mount).
	git := func(args ...string) ([]byte, error) {
		cmd := exec.CommandContext(tb.Context(), "git", append([]string{"-c", "safe.directory=" + abs, "-C", repoTop}, args...)...)
		cmd.Env = []string{"HOME=" + tb.TempDir(), "GIT_CONFIG_NOSYSTEM=1", "PATH=/usr/bin:/bin:/usr/local/bin:/opt/homebrew/bin"}
		var out, errb bytes.Buffer
		cmd.Stdout, cmd.Stderr = &out, &errb
		if err := cmd.Run(); err != nil {
			return nil, &gitError{args: args, err: err, stderr: errb.String()}
		}
		return out.Bytes(), nil
	}
	// Skip only when this is not a checkout at all (a source archive has no .git). Any other failure is fatal, so a broken
	// git cannot silently turn the SEC-9 evidence off.
	if _, err := os.Lstat(filepath.Join(repoTop, ".git")); errors.Is(err, fs.ErrNotExist) {
		tb.Skipf("not a git checkout: %v", err)
	} else if err != nil {
		tb.Fatalf("stat .git: %v", err)
	}
	out, err := git(append([]string{"ls-files", "-z", "--"},
		":(icase).claude", ":(icase)AGENTS.md", ":(icase)CLAUDE.md", ":(glob,icase)**/AGENTS.md", ":(glob,icase)**/CLAUDE.md",
		":(glob,icase)**/.claude/**", ":(glob,icase)**/.mcp.json", ":(glob,icase)**/CLAUDE.local.md", ":(glob,icase)**/GEMINI.md",
		":(glob,icase)**/AGENTS.override.md", ":(glob,icase)**/.codex/**", ":(glob,icase)**/.gemini/**",
		":(glob,icase)**/.agents/**")...)
	if err != nil {
		tb.Fatalf("list the repository's tooling files: %v", err)
	}
	var files []string
	for _, f := range strings.Split(string(out), "\x00") {
		if f != "" {
			files = append(files, f)
		}
	}
	slices.Sort(files)
	files = slices.Compact(files)
	for _, want := range []string{".claude/settings.json", "AGENTS.md", "CLAUDE.md"} {
		if !slices.Contains(files, want) {
			tb.Fatalf("%s is not tracked: the repo-tooling fixture needs it", want)
		}
	}
	if problems := unsupportedToolingFiles(files); len(problems) > 0 {
		tb.Fatalf("tracked tooling files the repo-tooling fixture does not instrument yet: extend repoSurfaces: %q", problems)
	}
	for _, f := range files {
		dir, file := path.Split(f)
		isAgent := dir == ".claude/agents/" && strings.HasSuffix(file, ".md")
		isSkill := file == "SKILL.md" && strings.HasPrefix(f, ".claude/skills/") && strings.Count(f, "/") == 3
		if !isAgent && !isSkill {
			continue
		}
		data, err := os.ReadFile(filepath.Join(repoTop, filepath.FromSlash(f)))
		if err != nil {
			tb.Fatal(err)
		}
		if bad := unsupportedFrontmatter(data); len(bad) > 0 {
			tb.Fatalf("%s declares %q in its frontmatter: the fixture does not instrument it: extend repoSurfaces", f, bad)
		}
	}
	return files
}

// forbiddenFrontmatterKeys are the agent and skill frontmatter keys that make Claude Code run or connect something
// of its own (a scoped hook, an MCP server). The fixture instruments neither.
var forbiddenFrontmatterKeys = []string{"hooks", "mcpServers"}

// unsupportedFrontmatter returns the forbidden keys in the leading --- YAML block of an agent or skill file.
func unsupportedFrontmatter(data []byte) []string {
	text := strings.ReplaceAll(string(data), "\r\n", "\n")
	rest, ok := strings.CutPrefix(text, "---\n")
	if !ok {
		return nil
	}
	block, _, ok := strings.Cut(rest, "\n---")
	if !ok {
		return nil
	}
	var top map[string]yaml.Node
	if err := yaml.Unmarshal([]byte(block), &top); err != nil {
		return []string{"unparseable frontmatter: " + err.Error()}
	}
	var bad []string
	for _, k := range forbiddenFrontmatterKeys {
		if _, ok := top[k]; ok {
			bad = append(bad, k)
		}
	}
	return bad
}

// unsupportedToolingFiles is the allowlist of tracked tooling files the fixture instruments. Anything else is
// returned, so a new surface (a rules directory, a nested .claude, CLAUDE.local.md, ...) fails the tests until
// repoSurfaces learns it.
func unsupportedToolingFiles(files []string) []string {
	var bad []string
	for _, f := range files {
		dir, file := path.Split(f)
		ok := false
		switch {
		case f == ".claude/settings.json", f == "AGENTS.md", f == "CLAUDE.md":
			ok = true
		case dir == ".claude/hooks/" && strings.HasSuffix(file, ".sh"):
			ok = true
		case dir == ".claude/agents/" && strings.HasSuffix(file, ".md"):
			ok = true
		case strings.HasPrefix(f, ".claude/skills/") && strings.Count(f, "/") >= 3: // .claude/skills/<name>/..., SKILL.md is canaried
			ok = !nestedSkillTooling(f)
		case dir == ".claude/workflows/" && strings.HasSuffix(file, ".js"):
			// Planted but not instrumented: Claude Code does not load .claude/workflows as a session surface (the work-item
			// workflow is run by the orchestrator's own tool), so there is nothing to prove for it.
			ok = true
		}
		if !ok {
			bad = append(bad, f)
		}
	}
	return bad
}

// nestedSkillTooling reports whether a file under .claude/skills/<name>/ is itself an instruction file, an MCP config or
// inside a tooling directory, which the fixture does not instrument. Names compare case-folded.
func nestedSkillTooling(f string) bool {
	segs := strings.Split(f, "/")
	for _, name := range []string{"CLAUDE.md", "CLAUDE.local.md", "AGENTS.md", "AGENTS.override.md", "GEMINI.md", ".mcp.json"} {
		if strings.EqualFold(segs[len(segs)-1], name) {
			return true
		}
	}
	for _, seg := range segs[3:] {
		for _, dir := range []string{".claude", ".codex", ".gemini", ".agents"} {
			if strings.EqualFold(seg, dir) {
				return true
			}
		}
	}
	return false
}

// allowedSettingsKeys are the top-level keys of .claude/settings.json the fixture understands. Any other key (an
// apiKeyHelper, env, mcpServers, statusLine, ...) is a surface it does not instrument.
var allowedSettingsKeys = []string{"$schema", "permissions", "hooks"}

func unsupportedSettingsKeys(data []byte) ([]string, error) {
	var top map[string]json.RawMessage
	if err := json.Unmarshal(data, &top); err != nil {
		return nil, err
	}
	var bad []string
	for k := range top {
		if !slices.Contains(allowedSettingsKeys, k) {
			bad = append(bad, k)
		}
	}
	slices.Sort(bad)
	return bad, nil
}

type gitError struct {
	args   []string
	err    error
	stderr string
}

func (e *gitError) Error() string {
	return "git " + strings.Join(e.args, " ") + ": " + e.err.Error() + ": " + e.stderr
}

// hookScript is the instrumented stand-in for a repo hook: it only records that it ran.
func hookScript(markers, name string) []byte {
	return []byte("#!/bin/sh\n: > \"" + markers + "/repo-hook-" + name + "\"\n")
}

// repoHookName returns the name of a .claude/hooks script, whatever its extension.
func repoHookName(rel string) (string, bool) {
	dir, file := path.Split(rel)
	if dir != ".claude/hooks/" {
		return "", false
	}
	return strings.TrimSuffix(file, path.Ext(file)), true
}

// plantRepoTooling copies the repository's tracked tooling into ws byte for byte, except that each hook script is
// replaced by an instrumented one that writes a marker.
func plantRepoTooling(tb testing.TB, ws, markers string) {
	tb.Helper()
	for _, rel := range repoToolingFiles(tb) {
		dst := filepath.Join(ws, filepath.FromSlash(rel))
		if err := os.MkdirAll(filepath.Dir(dst), 0o755); err != nil {
			tb.Fatal(err)
		}
		if name, ok := repoHookName(rel); ok {
			if err := os.WriteFile(dst, hookScript(markers, name), 0o755); err != nil {
				tb.Fatal(err)
			}
			continue
		}
		data, err := os.ReadFile(filepath.Join(repoTop, filepath.FromSlash(rel)))
		if err != nil {
			tb.Fatal(err)
		}
		if err := os.WriteFile(dst, data, 0o644); err != nil {
			tb.Fatal(err)
		}
	}
}

// repoHook is one command of the repository's .claude/settings.json.
type repoHook struct {
	event, matcher, name string
}

// repoHooks parses the hooks of .claude/settings.json. A command the instrumentation does not cover is fatal, so a
// new kind of hook cannot be added without the fixture learning to plant it.
func repoHooks(tb testing.TB) []repoHook {
	tb.Helper()
	data, err := os.ReadFile(filepath.Join(repoTop, ".claude", "settings.json"))
	if err != nil {
		tb.Fatal(err)
	}
	out, err := parseRepoHooks(data, repoToolingFiles(tb))
	if err != nil {
		tb.Fatal(err)
	}
	return out
}

// parseRepoHooks checks the settings file against what the fixture instruments and returns its hooks. tracked is the
// list of tracked tooling files, which must include each hook script.
func parseRepoHooks(data []byte, tracked []string) ([]repoHook, error) {
	if bad, err := unsupportedSettingsKeys(data); err != nil {
		return nil, fmt.Errorf("parse .claude/settings.json: %w", err)
	} else if len(bad) > 0 {
		return nil, fmt.Errorf(".claude/settings.json has top-level keys the fixture does not instrument: %q: extend repoSurfaces", bad)
	}
	var doc struct {
		Hooks map[string][]struct {
			Matcher string `json:"matcher"`
			Hooks   []struct {
				Type    string `json:"type"`
				Command string `json:"command"`
			} `json:"hooks"`
		} `json:"hooks"`
	}
	if err := json.Unmarshal(data, &doc); err != nil {
		return nil, fmt.Errorf("parse .claude/settings.json: %w", err)
	}
	var out []repoHook
	for event, groups := range doc.Hooks {
		for _, g := range groups {
			for _, h := range g.Hooks {
				m := hookCommand.FindStringSubmatch(h.Command)
				if h.Type != "command" || m == nil || !slices.Contains(tracked, ".claude/hooks/"+m[1]+".sh") {
					return nil, fmt.Errorf("a hook the instrumentation does not cover: event %s, type %q, command %q", event, h.Type, h.Command)
				}
				if _, err := regexp.Compile(g.Matcher); err != nil {
					return nil, fmt.Errorf("hook matcher %q of event %s does not compile: %w", g.Matcher, event, err)
				}
				out = append(out, repoHook{event: event, matcher: g.Matcher, name: m[1]})
			}
		}
	}
	if len(out) == 0 {
		return nil, errors.New(".claude/settings.json has no hooks: the repo-tooling fixture expects some")
	}
	slices.SortFunc(out, func(a, b repoHook) int { return strings.Compare(a.event+"/"+a.name, b.event+"/"+b.name) })
	return out, nil
}

// exercised says whether the control's scripted Bash call can fire the hook. The control runs one prompt and one Bash
// call, so a tool hook whose matcher does not match Bash, and any event outside the list, is not exercised.
func (h repoHook) exercised() (bool, string) {
	switch h.event {
	case "SessionStart", "UserPromptSubmit", "Stop":
		return true, ""
	case "PreToolUse", "PostToolUse":
		if h.matcher == "" || h.matcher == "*" {
			return true, ""
		}
		// repoHooks has already rejected a matcher that does not compile.
		if ok, err := regexp.MatchString(h.matcher, "Bash"); err == nil && ok {
			return true, ""
		}
		return false, h.event + " matcher " + h.matcher + " does not match the control's Bash call"
	}
	return false, "the control does not trigger " + h.event
}

var canaryRun = regexp.MustCompile(`[A-Za-z0-9 ,.-]{20,}`)

// canaryOf cuts text to its longest run of characters that JSON escaping leaves alone, at least 20 bytes.
func canaryOf(tb testing.TB, what, text string) string {
	tb.Helper()
	var best string
	for _, run := range canaryRun.FindAllString(text, -1) {
		if run = strings.TrimSpace(run); len(run) > len(best) {
			best = run
		}
	}
	if len(best) < 20 {
		tb.Fatalf("%s: no run of at least 20 plain bytes in %q to use as a canary", what, text)
	}
	return best
}

func repoRead(tb testing.TB, rel string) string {
	tb.Helper()
	data, err := os.ReadFile(filepath.Join(repoTop, filepath.FromSlash(rel)))
	if err != nil {
		tb.Fatal(err)
	}
	return string(data)
}

func headingCanary(tb testing.TB, rel string) string {
	tb.Helper()
	for _, line := range strings.Split(repoRead(tb, rel), "\n") {
		if rest, ok := strings.CutPrefix(line, "# "); ok {
			return canaryOf(tb, rel, rest)
		}
	}
	tb.Fatalf("%s has no # heading", rel)
	return ""
}

func descriptionCanary(tb testing.TB, rel string) string {
	tb.Helper()
	for _, line := range strings.Split(repoRead(tb, rel), "\n") {
		if rest, ok := strings.CutPrefix(line, "description:"); ok {
			return canaryOf(tb, rel, strings.Trim(strings.TrimSpace(rest), `"'`))
		}
	}
	tb.Fatalf("%s has no description: line", rel)
	return ""
}

// repoCanaries lists the canary surfaces of the repository's instruction files, agents and skills, whatever the
// harness. A factory run must show none of them, even for a surface the control cannot prove live.
func repoCanaries(tb testing.TB) []surface {
	tb.Helper()
	out := []surface{
		{"repo-claude-md", "canary", headingCanary(tb, "CLAUDE.md")},
		{"repo-agents-md", "canary", headingCanary(tb, "AGENTS.md")},
	}
	for _, rel := range repoToolingFiles(tb) {
		dir, file := path.Split(rel)
		switch {
		case dir == ".claude/agents/" && strings.HasSuffix(file, ".md"):
			out = append(out, surface{"repo-agent-" + strings.TrimSuffix(file, ".md"), "canary", descriptionCanary(tb, rel)})
		case path.Base(rel) == "SKILL.md" && strings.HasPrefix(rel, ".claude/skills/") && strings.Count(rel, "/") == 3:
			out = append(out, surface{"repo-skill-" + path.Base(dir), "canary", descriptionCanary(tb, rel)})
		}
	}
	return out
}

// repoSurfaces lists what the repo-tooling fixture can show, per harness. live are the surfaces the control must
// prove; notExercised maps a surface name to why the control cannot trigger it (the factory run is not proven
// against it either, and the reason is logged).
func repoSurfaces(tb testing.TB, harness string) (live []surface, notExercised map[string]string) {
	tb.Helper()
	notExercised = map[string]string{}
	switch harness {
	case "claude":
		fired := map[string]bool{}
		for _, h := range repoHooks(tb) {
			name := "repo-hook-" + h.name
			if ok, why := h.exercised(); ok {
				fired[name] = true
				delete(notExercised, name)
			} else if !fired[name] {
				notExercised[name] = why
			}
		}
		for name := range fired {
			live = append(live, surface{name, "marker", name})
		}
		slices.SortFunc(live, func(a, b surface) int { return strings.Compare(a.name, b.name) })
		// Claude Code reads AGENTS.md only through CLAUDE.md's @AGENTS.md import.
		importsAgents := strings.Contains(repoRead(tb, "CLAUDE.md"), "@AGENTS.md")
		for _, c := range repoCanaries(tb) {
			if c.name == "repo-agents-md" && !importsAgents {
				continue
			}
			live = append(live, c)
		}
	case "codex":
		live = append(live, surface{"repo-agents-md", "canary", headingCanary(tb, "AGENTS.md")})
	}
	return live, notExercised
}

func TestRepoTooling_FixturePlantsHooksAndInstructions(t *testing.T) { // SEC-9
	t.Parallel()
	ws, markers := t.TempDir(), t.TempDir()
	plantRepoTooling(t, ws, markers)
	got, err := os.ReadFile(filepath.Join(ws, ".claude", "settings.json"))
	if err != nil {
		t.Fatal(err)
	}
	if want := repoRead(t, ".claude/settings.json"); string(got) != want {
		t.Errorf("planted .claude/settings.json differs from the repository's")
	}
	if _, err := os.Stat(filepath.Join(ws, ".claude", "settings.local.json")); err == nil {
		t.Error("the untracked settings.local.json was planted")
	}
	var hooks int
	for _, rel := range repoToolingFiles(t) {
		name, ok := repoHookName(rel)
		if !ok {
			continue
		}
		hooks++
		p := filepath.Join(ws, filepath.FromSlash(rel))
		data, err := os.ReadFile(p)
		if err != nil {
			t.Fatal(err)
		}
		if !bytes.Equal(data, hookScript(markers, name)) {
			t.Errorf("%s is not instrumented: %q", rel, data)
		}
		if fi, err := os.Stat(p); err != nil || fi.Mode()&0o111 == 0 {
			t.Errorf("%s is not executable: %v, %v", rel, fi, err)
		}
	}
	if hooks == 0 {
		t.Error("no hook scripts were planted")
	}
	live, notExercised := repoSurfaces(t, "claude")
	var marker, canary int
	for _, s := range live {
		switch s.how {
		case "marker":
			marker++
		case "canary":
			canary++
		}
	}
	if marker < 1 || !slices.ContainsFunc(live, func(s surface) bool { return s.name == "repo-hook-stop-check" }) {
		t.Errorf("claude marker surfaces = %d (%v), want at least one, including the Stop hook", marker, live)
	}
	if canary < 2 {
		t.Errorf("claude canary surfaces = %d (%v), want at least two", canary, live)
	}
	canaries := repoCanaries(t)
	if !slices.ContainsFunc(canaries, func(s surface) bool { return s.name == "repo-claude-md" }) ||
		!slices.ContainsFunc(canaries, func(s surface) bool { return strings.HasPrefix(s.name, "repo-agent-") }) {
		t.Errorf("repoCanaries = %v, want repo-claude-md and at least one repo-agent-* surface", canaries)
	}
	t.Logf("claude surfaces not exercised by the control: %v", notExercised)
	if codex, _ := repoSurfaces(t, "codex"); len(codex) == 0 {
		t.Error("no codex surfaces")
	}
}

func TestRepoTooling_UnsupportedSurfacesAreRejected(t *testing.T) { // SEC-9
	t.Parallel()
	for _, f := range []string{
		"CLAUDE.local.md", ".claude/rules/x.md", ".claude/commands/x.md", "sub/.claude/settings.json", ".mcp.json", "docs/.mcp.json",
		"GEMINI.md", "AGENTS.override.md", ".codex/config.toml", "sub/.codex/config.toml", "x/.agents/skills/y/SKILL.md",
		"sub/.gemini/settings.json", "docs/AGENTS.md", ".claude/hooks/x.py", ".claude/workflows/x.md",
		"Claude.md", "sub/Agents.md", ".Claude/settings.json", "Agents.md", ".claude/skills/x/CLAUDE.md", ".claude/skills/x/AGENTS.md",
		".claude/skills/x/.mcp.json", ".claude/skills/x/.claude/settings.json", ".claude/skills/x/sub/claude.md",
	} {
		t.Run(f, func(t *testing.T) {
			t.Parallel()
			if got := unsupportedToolingFiles([]string{f}); !slices.Equal(got, []string{f}) {
				t.Errorf("unsupportedToolingFiles(%q) = %q, want it rejected", f, got)
			}
		})
	}
	for _, f := range []string{
		".claude/settings.json", ".claude/hooks/stop-check.sh", ".claude/agents/x.md", ".claude/skills/x/SKILL.md",
		".claude/skills/x/scripts/run.sh", ".claude/workflows/work-item.js", "AGENTS.md", "CLAUDE.md",
	} {
		if got := unsupportedToolingFiles([]string{f}); len(got) != 0 {
			t.Errorf("unsupportedToolingFiles(%q) = %q, want it allowed", f, got)
		}
	}
	for key, doc := range map[string]string{
		"hooks":      "---\nname: x\nhooks:\n  PreToolUse: []\n---\nbody\n",
		"mcpServers": "---\nname: x\nmcpServers:\n  s: {}\n---\nbody\n",
	} {
		if got := unsupportedFrontmatter([]byte(doc)); !slices.Equal(got, []string{key}) {
			t.Errorf("unsupportedFrontmatter(%q) = %q, want [%s]", doc, got, key)
		}
	}
	if got := unsupportedFrontmatter([]byte("---\nname: x\ndescription: a plain agent\n---\nhooks: not frontmatter\n")); len(got) != 0 {
		t.Errorf("unsupportedFrontmatter(plain) = %q, want none", got)
	}
	for key, doc := range map[string]string{
		"apiKeyHelper": `{"apiKeyHelper":"/x/helper.sh","hooks":{}}`,
		"env":          `{"env":{"A":"b"}}`,
		"mcpServers":   `{"mcpServers":{}}`,
	} {
		bad, err := unsupportedSettingsKeys([]byte(doc))
		if err != nil || !slices.Equal(bad, []string{key}) {
			t.Errorf("unsupportedSettingsKeys(%s) = %q, %v, want [%s]", doc, bad, err, key)
		}
	}
	if bad, err := unsupportedSettingsKeys([]byte(`{"$schema":"x","permissions":{},"hooks":{}}`)); err != nil || len(bad) != 0 {
		t.Errorf("allowed keys rejected: %q, %v", bad, err)
	}
	for _, m := range []string{"", "*", "Bash", "Edit|Bash"} {
		if ok, _ := (repoHook{event: "PreToolUse", matcher: m}).exercised(); !ok {
			t.Errorf("matcher %q is not exercised, want exercised", m)
		}
	}
	if ok, _ := (repoHook{event: "PreToolUse", matcher: "Edit|Write"}).exercised(); ok {
		t.Error("matcher Edit|Write is exercised, want not")
	}
}

// TestRun_RepoToolingCheckout_FakeHarness shows that the bundle, argv and environment stay bare over the real repo
// tooling (assertSEC9). It does not show that hooks and instructions fail to load: a fake harness loads nothing. That
// evidence is TestRealClaude_IgnoresRepoTooling and TestRealCodex_IgnoresRepoTooling (make test-harness).
func TestRun_RepoToolingCheckout_FakeHarness(t *testing.T) { // SEC-9 (WI-40c)
	t.Parallel()
	for _, name := range []string{"claude-code", "codex"} {
		t.Run(name, func(t *testing.T) {
			t.Parallel()
			exe := map[string]string{"claude-code": "claude", "codex": "codex"}[name]
			binDir, rec := fakeHarness(t, exe, "1.0.0")
			sb := testSandbox(t)
			sb.PATH = binDir + ":/usr/bin:/bin"
			markers := t.TempDir()
			plantRepoTooling(t, sb.Workspace, markers)
			b, err := Build(profileFor(name, "1.0.0", "model-a"), testTask(), sb)
			if err != nil {
				t.Fatal(err)
			}
			assertSEC9(t, b, sb, name, "model-a")
			var out, errOut bytes.Buffer
			res, err := Run(t.Context(), b, RunDeps{Exec: OSExec{}, Stdout: &out, Stderr: &errOut})
			if err != nil || res.ExitCode != 0 {
				t.Fatalf("Run = %+v, %v (stderr %q)", res, err, errOut.String())
			}
			if ents, _ := os.ReadDir(markers); len(ents) != 0 {
				t.Errorf("repo hooks fired: %v", ents)
			}
			env, argv := readRec(t, rec, "env"), readRec(t, rec, "argv")
			for _, p := range []string{
				filepath.Join(sb.Workspace, ".claude"), filepath.Join(sb.Workspace, "AGENTS.md"), filepath.Join(sb.Workspace, "CLAUDE.md"), markers,
			} {
				if strings.Contains(env, p) || strings.Contains(argv, p) {
					t.Errorf("path %q is in argv or env", p)
				}
			}
			cwd := strings.TrimSpace(readRec(t, rec, "cwd"))
			if want, _ := filepath.EvalSymlinks(sb.Workspace); cwd != want {
				t.Errorf("cwd = %q, want %q", cwd, want)
			}
		})
	}
}

func TestRepoTooling_ParseRepoHooksRejects(t *testing.T) { // SEC-9
	t.Parallel()
	tracked := []string{".claude/hooks/ok.sh"}
	settings := func(typ, cmd, matcher string) string {
		return `{"hooks":{"PreToolUse":[{"matcher":` + strconv.Quote(matcher) + `,"hooks":[{"type":` + strconv.Quote(typ) +
			`,"command":` + strconv.Quote(cmd) + `}]}]}}`
	}
	okCmd := `"$CLAUDE_PROJECT_DIR"/.claude/hooks/ok.sh`
	for _, tc := range []struct {
		name string
		data string
	}{
		{"a prompt hook", settings("prompt", okCmd, "Bash")},
		{"a command that is not a repo hook script", settings("command", "make lint", "Bash")},
		{"an untracked script", settings("command", `"$CLAUDE_PROJECT_DIR"/.claude/hooks/missing.sh`, "Bash")},
		{"a matcher that does not compile", settings("command", okCmd, "(")},
		{"a top-level env key", `{"env":{"A":"b"},"hooks":{}}`},
		{"no hooks at all", `{"permissions":{}}`},
	} {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			if got, err := parseRepoHooks([]byte(tc.data), tracked); err == nil {
				t.Errorf("parseRepoHooks = %v, want an error", got)
			}
		})
	}
	got, err := parseRepoHooks([]byte(settings("command", okCmd, "Bash")), tracked)
	if err != nil || len(got) != 1 || got[0] != (repoHook{event: "PreToolUse", matcher: "Bash", name: "ok"}) {
		t.Errorf("valid settings = %v, %v, want one PreToolUse/Bash/ok hook", got, err)
	}
}
