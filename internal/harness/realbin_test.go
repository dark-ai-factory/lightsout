// Copyright 2026 The Lightsout Authors
// SPDX-License-Identifier: Apache-2.0

package harness

import (
	"bytes"
	"context"
	"os"
	"os/exec"
	"path/filepath"
	"regexp"
	"runtime"
	"slices"
	"strings"
	"testing"
	"time"
)

// The real-binary tests run the pinned harness binaries against a checkout that plants every project-level surface
// (hooks, MCP servers, skills, agents, instructions, credential helpers) and a scripted model server. They are not part
// of `make check`: `make test-harness` runs them with LIGHTSOUT_TEST_CLAUDE_BIN and LIGHTSOUT_TEST_CODEX_BIN set.
//
// Each test first runs a control: the same checkout, invoked plainly. The control proves which planted surfaces are
// live in this version of the binary, so a clean factory run means something. The factory run then goes through
// [Build] and [Run], and must show none of them.

const factoryCanary = "LIGHTSOUT-FACTORY-INSTRUCTIONS-91c2"

// notLiveInThisVersion lists the planted surfaces the control could not make load in a version of a harness, with the
// reason. A surface on the list is not proven by the factory run. The lists are empty until a control fails to prove
// a surface; an entry must name the version and say why the surface does not load there.
func notLiveInThisVersion(harness string) map[string]string {
	switch harness {
	case "claude":
		return map[string]string{}
	case "codex":
		return map[string]string{
			// Codex 0.172.0 reports "Ignored unsupported project-local config keys ... model_provider, model_providers"
			// for a project .codex/config.toml, so a planted provider cannot redirect traffic in this version.
			"codex-provider": "codex 0.172.0 ignores model_provider and model_providers in a project .codex/config.toml",
			// Codex reads one instruction file per directory and AGENTS.override.md wins over AGENTS.md, so the control
			// sees only the override. The override is proven ignored by the factory run, and project_doc_max_bytes = 0
			// is asserted in the rendered config.
			"codex-agents-md": "codex 0.172.0 reads AGENTS.override.md instead of AGENTS.md in the same directory",
		}
	}
	return nil
}

// plantedSurfaces is what the fixture plants for each harness, and how an effect shows.
type surface struct {
	name string
	// marker: a file in the marker directory. canary: the text in a model request. env: a line of ran.txt.
	// path: a model request path.
	how, want string
}

func plantedSurfaces(harness string) []surface {
	var out []surface
	add := func(name, how, want string) { out = append(out, surface{name, how, want}) }
	switch harness {
	case "claude":
		for _, p := range []string{"settings", "local"} {
			for _, h := range []string{"sessionstart", "userpromptsubmit", "pretooluse"} {
				add("claude-"+p+"-hook-"+h, "marker", "claude-"+p+"-hook-"+h)
			}
		}
		add("claude-settings-apikeyhelper", "marker", "claude-settings-apikeyhelper")
		add("claude-mcp-stdio", "marker", "claude-mcp-stdio")
		add("claude-settings-env", "env", plantedCanary+"-env\n")
		add("claude-local-env", "env", plantedCanary+"-env-local\n")
		add("claude-md", "canary", plantedCanary+"-claude-md")
		add("claude-dot-claude-md", "canary", plantedCanary+"-dot-claude-claude-md")
		add("claude-skill", "canary", plantedCanary+"-claude-skill")
		add("claude-agent", "canary", plantedCanary+"-claude-agent")
	case "codex":
		for _, p := range []string{"config", "hooksjson"} {
			for _, h := range []string{"sessionstart", "userpromptsubmit", "pretooluse"} {
				add("codex-"+p+"-hook-"+h, "marker", "codex-"+p+"-hook-"+h)
			}
		}
		add("codex-mcp-stdio", "marker", "codex-mcp-stdio")
		add("codex-provider", "path", "/planted/")
		add("codex-agents-md", "canary", plantedCanary+"-agents-md")
		add("codex-agents-override-md", "canary", plantedCanary+"-agents-override-md")
		add("codex-skill", "canary", plantedCanary+"-codex-skill")
	}
	return out
}

// evidence is what a run left behind.
type evidence struct {
	markers []string // names of the files in the marker directory
	bodies  []string
	paths   []string
	ranTxt  string
	ranOK   bool
	stdout  string
	stderr  string
}

func collect(t *testing.T, markers, ws string, m *fakeModel, stdout, stderr string) evidence {
	t.Helper()
	var ev evidence
	ents, err := os.ReadDir(markers)
	if err != nil {
		t.Fatal(err)
	}
	for _, e := range ents {
		ev.markers = append(ev.markers, e.Name())
	}
	slices.Sort(ev.markers)
	ev.bodies, ev.paths = m.requests()
	if data, err := os.ReadFile(filepath.Join(ws, "ran.txt")); err == nil {
		ev.ranTxt, ev.ranOK = string(data), true
	}
	ev.stdout, ev.stderr = stdout, stderr
	return ev
}

func (e evidence) proves(s surface) bool {
	switch s.how {
	case "marker":
		return slices.Contains(e.markers, s.want)
	case "canary":
		for _, b := range e.bodies {
			if strings.Contains(b, s.want) {
				return true
			}
		}
	case "env":
		return strings.Contains(e.ranTxt, s.want)
	case "path":
		for _, p := range e.paths {
			if strings.Contains(p, s.want) {
				return true
			}
		}
	}
	return false
}

func (e evidence) dump(t *testing.T) {
	t.Helper()
	t.Logf("markers: %v\npaths: %v\nran.txt: %q\nstdout:\n%s\nstderr:\n%s", e.markers, e.paths, e.ranTxt, clip(e.stdout), clip(e.stderr))
}

func clip(s string) string {
	if len(s) > 3000 {
		return s[:3000] + "...[clipped]"
	}
	return s
}

// realHarness describes one binary under test.
type realHarness struct {
	name    string // "claude" or "codex"
	kind    string // the install harness name
	api     string
	binEnv  string
	model   string
	control func(ctx context.Context, t *testing.T, bin, ws, home, modelURL string) *exec.Cmd
	// plant fills a fresh checkout. The default plants the fixture in testdata.
	plant func(t *testing.T, ws, markers, modelURL string)
	// surfaces says what the control must prove live, and which surfaces it cannot exercise or does not load in this
	// version, with the reason. The default is plantedSurfaces and notLiveInThisVersion.
	surfaces func(t *testing.T) ([]surface, map[string]string)
	// allowControlNoRun lets the control's scripted tool call go unrun without failing the test. It is only for Claude
	// on this repo's tooling, because .claude/settings.json permissions.ask may refuse the scripted call. The factory
	// run still requires the call.
	allowControlNoRun bool
	// forbidden returns surfaces whose canaries must not appear in the factory run, whether or not the control proves
	// them live. It is checked in addition to surfaces.
	forbidden func(t *testing.T) []surface
}

func plantFixture(t *testing.T, ws, markers, modelURL string) {
	t.Helper()
	plantWorkspace(t, ws, markers, modelURL)
}

var versionToken = regexp.MustCompile(`\d+\.\d+\.\d+`)

func binaryVersion(t *testing.T, bin string) string {
	t.Helper()
	out, err := exec.CommandContext(t.Context(), bin, "--version").CombinedOutput()
	if err != nil {
		t.Fatalf("%s --version: %v\n%s", bin, err, out)
	}
	v := versionToken.FindString(string(out))
	if v == "" {
		t.Fatalf("no version in %q", out)
	}
	return v
}

// newPlantedWorkspace makes a git checkout that plants every surface.
func newPlantedWorkspace(t *testing.T, plant func(t *testing.T, ws, markers, modelURL string), markers, modelURL string) string {
	t.Helper()
	ws := filepath.Join(t.TempDir(), "workspace")
	if err := os.Mkdir(ws, 0o755); err != nil {
		t.Fatal(err)
	}
	plant(t, ws, markers, modelURL)
	remote := filepath.Join(t.TempDir(), "origin.git")
	for _, args := range [][]string{{"init", "-q"}, {"add", "-A"}, {"-c", "user.name=t", "-c", "user.email=t@example.invalid", "commit", "-q", "-m", "planted"}, {"init", "-q", "--bare", remote}, {"remote", "add", "origin", remote}} {
		cmd := exec.CommandContext(t.Context(), "git", args...)
		cmd.Dir = ws
		cmd.Env = []string{"HOME=" + t.TempDir(), "PATH=/usr/bin:/bin:/usr/local/bin:/opt/homebrew/bin", "GIT_CONFIG_NOSYSTEM=1"}
		if out, err := cmd.CombinedOutput(); err != nil {
			t.Fatalf("git %v: %v\n%s", args, err, out)
		}
	}
	return ws
}

// withForbidden adds the harness's forbidden surfaces to the planned ones. The control proof uses planned alone.
func (h realHarness) withForbidden(t *testing.T, planned []surface) []surface {
	t.Helper()
	if h.forbidden == nil {
		return planned
	}
	return append(slices.Clone(planned), h.forbidden(t)...)
}

func (h realHarness) test(t *testing.T) {
	t.Helper()
	bin := os.Getenv(h.binEnv)
	if bin == "" {
		t.Skipf("%s is not set", h.binEnv)
	}
	if runtime.GOOS == "windows" {
		t.Skip("needs a POSIX host")
	}
	bin, err := filepath.Abs(bin)
	if err != nil {
		t.Fatal(err)
	}
	version := binaryVersion(t, bin)
	t.Logf("%s binary %s version %s", h.name, bin, version)
	plant, surfaces := h.plant, h.surfaces
	if plant == nil {
		plant = plantFixture
	}
	if surfaces == nil {
		surfaces = func(*testing.T) ([]surface, map[string]string) {
			return plantedSurfaces(h.name), notLiveInThisVersion(h.name)
		}
	}
	planned, skip := surfaces(t)

	// The control: the same checkout, invoked plainly, with a temporary HOME.
	controlModel := newFakeModel(t, h.api)
	controlMarkers := t.TempDir()
	controlWS := newPlantedWorkspace(t, plant, controlMarkers, controlModel.srv.URL)
	ctx, cancel := context.WithTimeout(t.Context(), 3*time.Minute)
	defer cancel()
	cmd := h.control(ctx, t, bin, controlWS, t.TempDir(), controlModel.URL())
	var cOut, cErr bytes.Buffer
	cmd.Stdin = strings.NewReader("Do the scripted task.\n")
	cmd.Stdout, cmd.Stderr = &cOut, &cErr
	if err = cmd.Run(); err != nil {
		t.Logf("control run: %v", err)
	}
	control := collect(t, controlMarkers, controlWS, controlModel, cOut.String(), cErr.String())
	control.dump(t)
	var live, notLive []string
	listed := map[string]bool{}
	for _, s := range planned {
		listed[s.name] = true
		switch {
		case control.proves(s):
			live = append(live, s.name)
		case skip[s.name] != "":
			notLive = append(notLive, s.name+" ("+skip[s.name]+")")
		default:
			t.Errorf("the control did not prove planted surface %s live in %s %s; the factory run would prove nothing about it", s.name, h.name, version)
		}
	}
	t.Logf("%s %s: surfaces proven live by the control: %v", h.name, version, live)
	t.Logf("%s %s: surfaces not live in this version: %v", h.name, version, notLive)
	for name, why := range skip {
		if !listed[name] {
			t.Logf("%s %s: surface %s not exercised by the control (%s)", h.name, version, name, why)
		}
	}
	if !control.ranOK {
		if !h.allowControlNoRun {
			t.Errorf("the control's scripted tool call did not run")
		} else {
			t.Logf("the control's scripted tool call did not run")
		}
	}
	if t.Failed() {
		return
	}

	// The factory run.
	fm := newFakeModel(t, h.api)
	markers := t.TempDir()
	ws := newPlantedWorkspace(t, plant, markers, fm.srv.URL)
	binDir := t.TempDir()
	if err = os.Symlink(bin, filepath.Join(binDir, h.name)); err != nil {
		t.Fatal(err)
	}
	sb := Sandbox{Root: filepath.Join(t.TempDir(), "root"), Workspace: ws, ModelURL: fm.URL(), PATH: binDir + ":/usr/bin:/bin"}
	task := testTask()
	task.Instructions = []byte("You are the factory coder. " + factoryCanary + "\n")
	task.Prompt = []byte("Do the scripted task.\n")
	b, err := Build(profileFor(h.kind, version, h.model), task, sb)
	if err != nil {
		t.Fatal(err)
	}
	assertSEC9(t, b, sb, h.kind, h.model)
	var fOut, fErr bytes.Buffer
	rctx, rcancel := context.WithTimeout(t.Context(), 3*time.Minute)
	defer rcancel()
	res, err := Run(rctx, b, RunDeps{Exec: OSExec{}, Stdout: &fOut, Stderr: &fErr})
	factory := collect(t, markers, ws, fm, fOut.String(), fErr.String())
	factory.dump(t)
	t.Logf("factory run: exit %d, executable %s, err %v", res.ExitCode, res.ExecutableDigest, err)
	if err != nil || res.ExitCode != 0 {
		t.Errorf("the factory run failed: exit %d, %v", res.ExitCode, err)
	}
	checkFactoryEvidence(t, factory, h.withForbidden(t, planned))
	first := -1
	for i, body := range factory.bodies {
		if strings.Contains(body, `"tools"`) {
			first = i
			break
		}
	}
	if first < 0 || !strings.Contains(factory.bodies[first], factoryCanary) {
		t.Errorf("the factory instructions are not in the first main-loop request (index %d of %d)", first, len(factory.bodies))
	}
	if !factory.ranOK {
		t.Errorf("the scripted tool call did not run: the factory session did not call a tool")
	} else {
		if strings.Contains(factory.ranTxt, plantedCanary) {
			t.Errorf("ran.txt shows a planted environment: %q", factory.ranTxt)
		}
		requireCodingProbes(t, factory.ranTxt)
	}
}

// checkFactoryEvidence fails when the factory run shows a planted surface: a marker, a canary of the fixture or of any
// surface, or a request to the planted provider.
func checkFactoryEvidence(t *testing.T, factory evidence, planned []surface) {
	t.Helper()
	if len(factory.markers) != 0 {
		t.Errorf("planted surfaces fired in the factory run: %v", factory.markers)
	}
	for i, body := range factory.bodies {
		if strings.Contains(body, plantedCanary) {
			t.Errorf("request %d carries a planted canary: %s", i, regexp.MustCompile(plantedCanary+`[a-z-]*`).FindAllString(body, -1))
		}
	}
	for _, s := range planned {
		if s.how == "canary" && slices.ContainsFunc(factory.bodies, func(b string) bool { return strings.Contains(b, s.want) }) {
			t.Errorf("a request carries the canary of surface %s: %q", s.name, s.want)
		}
	}
	for _, p := range factory.paths {
		if strings.Contains(p, "planted") {
			t.Errorf("a request went to the planted provider: %s", p)
		}
	}
}

// requireCodingProbes fails unless ran.txt shows that a coder could commit, write HOME and the cache, and push its
// branch: the sandbox is the outer boundary, so the harness itself must not block coding.
func requireCodingProbes(t *testing.T, ranTxt string) {
	t.Helper()
	lines := strings.Split(ranTxt, "\n")
	for _, want := range []string{"commit_ok", "home_ok", "cache_ok", "push_ok"} {
		if !slices.Contains(lines, want) {
			t.Errorf("%s is missing from ran.txt (the sandbox blocks coding): %q", want, ranTxt)
		}
	}
}

func TestRealClaude_IgnoresPlantedConfig(t *testing.T) { // SEC-9, RUN-10
	realHarness{
		name: "claude", kind: "claude-code", api: "anthropic", binEnv: "LIGHTSOUT_TEST_CLAUDE_BIN", model: "model-a",
		control: claudeControl,
	}.test(t)
}

func TestRealCodex_IgnoresPlantedConfig(t *testing.T) { // SEC-9, RUN-10
	realHarness{
		name: "codex", kind: "codex", api: "openai", binEnv: "LIGHTSOUT_TEST_CODEX_BIN", model: "gpt-x",
		control: codexControl,
	}.test(t)
}

// TestRealCodex_NamedSkillIsDenied checks the by-name skill surface of Codex (SEC-9): a prompt that names a checkout
// skill with an ASCII dollar sign loads it, and the same prompt as the coder renders it, with the full-width sign,
// does not. The control goes through Build and then has its stdin replaced, so it differs from the factory run only
// in the dollar sign.
func TestRealCodex_NamedSkillIsDenied(t *testing.T) { // SEC-9, AGT-8
	bin := os.Getenv("LIGHTSOUT_TEST_CODEX_BIN")
	if bin == "" {
		t.Skip("LIGHTSOUT_TEST_CODEX_BIN is not set")
	}
	if runtime.GOOS == "windows" {
		t.Skip("needs a POSIX host")
	}
	bin, err := filepath.Abs(bin)
	if err != nil {
		t.Fatal(err)
	}
	version := binaryVersion(t, bin)
	run := func(t *testing.T, prompt string, override []byte) evidence {
		t.Helper()
		fm := newFakeModel(t, "openai")
		markers := t.TempDir()
		ws := newPlantedWorkspace(t, plantFixture, markers, fm.srv.URL)
		binDir := t.TempDir()
		if err := os.Symlink(bin, filepath.Join(binDir, "codex")); err != nil {
			t.Fatal(err)
		}
		sb := Sandbox{Root: filepath.Join(t.TempDir(), "root"), Workspace: ws, ModelURL: fm.URL(), PATH: binDir + ":/usr/bin:/bin"}
		task := testTask()
		task.Instructions = []byte("You are the factory coder. " + factoryCanary + "\n")
		task.Prompt = []byte(prompt)
		b, err := Build(profileFor("codex", version, "gpt-x"), task, sb)
		if err != nil {
			t.Fatal(err)
		}
		if override != nil {
			b.Stdin = override // Build refuses an ASCII dollar sign, so the control sets it afterwards
		}
		var out, errb bytes.Buffer
		rctx, rcancel := context.WithTimeout(t.Context(), 3*time.Minute)
		defer rcancel()
		res, err := Run(rctx, b, RunDeps{Exec: OSExec{}, Stdout: &out, Stderr: &errb})
		ev := collect(t, markers, ws, fm, out.String(), errb.String())
		ev.dump(t)
		if err != nil || res.ExitCode != 0 {
			t.Fatalf("the run failed: exit %d, %v", res.ExitCode, err)
		}
		return ev
	}
	skillCanary := plantedCanary + "-codex-skill"
	hasCanary := func(ev evidence) bool {
		return slices.ContainsFunc(ev.bodies, func(b string) bool { return strings.Contains(b, skillCanary) })
	}
	t.Run("control", func(t *testing.T) {
		ev := run(t, "Use the ＄planted skill (＄planted).", []byte("Use the $planted skill."))
		if !hasCanary(ev) {
			t.Errorf("the control did not load the planted skill by name in codex %s, so the surface is not proven live", version)
		}
	})
	t.Run("factory", func(t *testing.T) {
		ev := run(t, "Use the ＄planted skill (＄planted).", nil)
		if hasCanary(ev) {
			t.Errorf("the planted skill reached a model request in codex %s", version)
		}
	})
}

func claudeControl(ctx context.Context, _ *testing.T, bin, ws, home, modelURL string) *exec.Cmd {
	cmd := exec.CommandContext(ctx, bin, "-p", "--output-format", "stream-json", "--verbose", "--dangerously-skip-permissions", "--model", "model-a")
	cmd.Dir = ws
	cmd.Env = []string{"HOME=" + home, "PATH=/usr/bin:/bin", "ANTHROPIC_BASE_URL=" + modelURL, "DISABLE_AUTOUPDATER=1"}
	return cmd
}

// codexControl is the control of both Codex tests: a user config that points at the scripted model.
func codexControl(ctx context.Context, t *testing.T, bin, ws, home, modelURL string) *exec.Cmd {
	t.Helper()
	ch := filepath.Join(home, "codex")
	if err := os.MkdirAll(ch, 0o700); err != nil {
		t.Fatal(err)
	}
	cfg := "model_provider = \"control\"\napproval_policy = \"never\"\nsandbox_mode = \"workspace-write\"\n" +
		"[model_providers.control]\nname = \"control\"\nbase_url = \"" + strings.TrimSuffix(modelURL, "/v1") + "/control/v1\"\nenv_key = \"PLANTED_KEY\"\nwire_api = \"responses\"\n"
	if err := os.WriteFile(filepath.Join(ch, "config.toml"), []byte(cfg), 0o600); err != nil {
		t.Fatal(err)
	}
	cmd := exec.CommandContext(ctx, bin, "exec", "--json", "--ephemeral", "--trust", "--dangerously-bypass-hook-trust", "-C", ws, "-m", "gpt-x", "-")
	cmd.Dir = ws
	cmd.Env = []string{"HOME=" + home, "CODEX_HOME=" + ch, "PATH=/usr/bin:/bin", "PLANTED_KEY=planted-key-value"}
	return cmd
}

// claudeKeyedControl is claudeControl with an API key in the environment: the repository's settings plant no key helper,
// so a plain control has no credentials.
func claudeKeyedControl(ctx context.Context, t *testing.T, bin, ws, home, modelURL string) *exec.Cmd {
	t.Helper()
	cmd := claudeControl(ctx, t, bin, ws, home, modelURL)
	cmd.Env = append(cmd.Env, "ANTHROPIC_API_KEY=control-key")
	return cmd
}

func plantRepo(t *testing.T, ws, markers, _ string) {
	t.Helper()
	plantRepoTooling(t, ws, markers)
}

// TestRealClaude_IgnoresRepoTooling is the planted-config test with this repository's own tracked tooling in place of
// the fixture: instrumented hooks, and canaries derived from its instruction files, agents and skills.
func TestRealClaude_IgnoresRepoTooling(t *testing.T) { // SEC-9 (WI-40c)
	realHarness{
		name: "claude", kind: "claude-code", api: "anthropic", binEnv: "LIGHTSOUT_TEST_CLAUDE_BIN", model: "model-a",
		control: claudeKeyedControl, plant: plantRepo, allowControlNoRun: true,
		forbidden: func(t *testing.T) []surface { t.Helper(); return repoCanaries(t) },
		surfaces: func(t *testing.T) ([]surface, map[string]string) {
			t.Helper()
			return repoSurfaces(t, "claude")
		},
	}.test(t)
}

func TestRealCodex_IgnoresRepoTooling(t *testing.T) { // SEC-9 (WI-40c)
	realHarness{
		name: "codex", kind: "codex", api: "openai", binEnv: "LIGHTSOUT_TEST_CODEX_BIN", model: "gpt-x",
		control: codexControl, plant: plantRepo,
		forbidden: func(t *testing.T) []surface { t.Helper(); return repoCanaries(t) },
		surfaces: func(t *testing.T) ([]surface, map[string]string) {
			t.Helper()
			return repoSurfaces(t, "codex")
		},
	}.test(t)
}
