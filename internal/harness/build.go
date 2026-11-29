// Copyright 2026 The Lightsout Authors
// SPDX-License-Identifier: Apache-2.0

package harness

import (
	"bytes"
	"encoding/json"
	"fmt"
	"path/filepath"
	"slices"
	"strings"

	"github.com/elliott-davis/lightsout/internal/install"
)

// ProbeTask is the fixed, inert task of a preflight probe (RUN-9): a short benign prompt that needs no tool, MCP
// server or repository. The probe session carries a real bundle through the same delivery path as any other.
func ProbeTask() Task {
	return Task{
		Instructions: []byte("This is a Lightsout preflight probe. Do not use any tool.\n"),
		Prompt:       []byte("Reply with the single word ready.\n"),
	}
}

// Build renders the bundle of one session for the admitted profile (SEC-9). It validates the task and the sandbox
// first. Any harness name other than the two known ones returns [ErrUnsupported].
func Build(profile install.RoleProfile, task Task, sb Sandbox) (Bundle, error) {
	return buildWith(profile, task, sb, nil)
}

// buildWith is Build with a seam: mutate, if set, changes the rendered bundle before its digests are taken, so a test
// can check that the policy digest notices a dropped flag.
func buildWith(profile install.RoleProfile, task Task, sb Sandbox, mutate func(*Bundle)) (Bundle, error) {
	kind := Kind(profile.Profile.Harness.Name)
	if kind != KindClaudeCode && kind != KindCodex {
		return Bundle{}, fmt.Errorf("%w: %q", ErrUnsupported, profile.Profile.Harness.Name)
	}
	if err := sb.Validate(); err != nil {
		return Bundle{}, fmt.Errorf("build harness bundle: %w", err)
	}
	if err := task.Validate(); err != nil {
		return Bundle{}, fmt.Errorf("build harness bundle: %w", err)
	}
	if kind == KindCodex && bytes.IndexByte(task.Prompt, '$') >= 0 {
		// Codex loads a skill the prompt names as a dollar sign and a name, from any skill root including the
		// checkout's .agents/skills, and no factory-side setting turns that off (codex 0.172.0). The name can start
		// with any character, such as - or :, so Build refuses every ASCII dollar sign rather than guess a shape.
		return Bundle{}, fmt.Errorf("build harness bundle: %w", invalid("the prompt contains a dollar sign"))
	}
	version, model := profile.Profile.Harness.Version, profile.Profile.Model.Name
	if !versionPattern.MatchString(version) {
		return Bundle{}, fmt.Errorf("build harness bundle: %w", invalid("harness version %q", version))
	}
	if !modelPattern.MatchString(model) {
		return Bundle{}, fmt.Errorf("build harness bundle: %w", invalid("model name %q", model))
	}
	b := render(kind, version, model, task, sb)
	if mutate != nil {
		mutate(&b)
	}
	b.Policy = PolicyVersion
	b.PolicyDigest = policyDigest(kind, mutate)
	return b, nil
}

func render(kind Kind, version, model string, task Task, sb Sandbox) Bundle {
	b := Bundle{
		Harness: string(kind), Version: version, Root: sb.Root, Dir: sb.Workspace,
		Stdin:              slices.Clone(task.Prompt),
		InstructionsDigest: digestOf(task.Instructions),
	}
	if task.Source != nil {
		s := *task.Source
		b.Source = &s
	}
	rel := func(parts ...string) string { return filepath.Join(sb.Root, filepath.Join(parts...)) }
	env := map[string]string{
		"HOME":                rel("home"),
		"XDG_CONFIG_HOME":     rel("xdg", "config"),
		"XDG_CACHE_HOME":      rel("xdg", "cache"),
		"XDG_DATA_HOME":       rel("xdg", "data"),
		"XDG_STATE_HOME":      rel("xdg", "state"),
		"TMPDIR":              rel("tmp"),
		"PATH":                sb.PATH,
		"GIT_CONFIG_NOSYSTEM": "1",
		"GIT_CONFIG_GLOBAL":   rel("gitconfig"),
		// Command-scope git config outranks a checkout's .git/config, which the global file does not (SEC-9).
		"GIT_CONFIG_COUNT":   "3",
		"GIT_CONFIG_KEY_0":   "core.hooksPath",
		"GIT_CONFIG_VALUE_0": "/dev/null",
		"GIT_CONFIG_KEY_1":   "safe.bareRepository",
		"GIT_CONFIG_VALUE_1": "explicit",
		"GIT_CONFIG_KEY_2":   "core.fsmonitor",
		"GIT_CONFIG_VALUE_2": "false",
	}
	b.Dirs = []string{"home", "xdg/config", "xdg/cache", "xdg/data", "xdg/state", "tmp"}
	b.Files = []File{{Rel: "gitconfig", Data: []byte(gitConfig), Mode: 0o600}}
	switch kind {
	case KindClaudeCode:
		b.Executable = "claude"
		env["CLAUDE_CONFIG_DIR"] = rel("claude")
		env["ANTHROPIC_BASE_URL"] = sb.ModelURL
		env["ANTHROPIC_API_KEY"] = CredentialPlaceholder
		env["CLAUDE_CODE_DISABLE_NONESSENTIAL_TRAFFIC"] = "1"
		env["DISABLE_AUTOUPDATER"] = "1"
		b.Dirs = append(b.Dirs, "claude")
		b.Args = []string{
			"--bare", "-p", "--output-format", "stream-json", "--verbose",
			"--setting-sources", "",
			"--settings", rel("claude", "settings.json"),
			"--strict-mcp-config", "--mcp-config", rel("claude", "mcp.json"),
			"--append-system-prompt-file", rel("instructions.md"),
			"--disable-slash-commands", "--no-session-persistence",
			"--model", model,
			"--dangerously-skip-permissions",
		}
		b.Files = append(b.Files,
			File{Rel: "claude/settings.json", Data: []byte(claudeSettings), Mode: 0o600},
			File{Rel: "claude/mcp.json", Data: claudeMCP(task.MCPServers), Mode: 0o600},
			File{Rel: "instructions.md", Data: slices.Clone(task.Instructions), Mode: 0o600},
		)
	case KindCodex:
		b.Executable = "codex"
		env["CODEX_HOME"] = rel("codex")
		env[GatewayTokenEnv] = CredentialPlaceholder
		b.Dirs = append(b.Dirs, "codex")
		b.Args = []string{"exec", "--json", "--ephemeral", "--ignore-rules", "-C", sb.Workspace, "-m", model, "-"}
		b.Files = append(b.Files, File{Rel: "codex/config.toml", Data: codexConfig(model, sb.ModelURL, task), Mode: 0o600})
	}
	for k, v := range env {
		b.Env = append(b.Env, k+"="+v)
	}
	slices.Sort(b.Env)
	return b
}

// gitConfig is the harness's global git configuration: no hooks run from anywhere. The same values are also set at
// command scope in the environment, because a checkout's own .git/config overrides the global file.
const gitConfig = "[core]\n\thooksPath = /dev/null\n\tfsmonitor = false\n[safe]\n\tbareRepository = explicit\n"

// claudeSettings turns every hook off. --setting-sources "" already keeps user, project and local settings out.
const claudeSettings = `{"disableAllHooks": true}` + "\n"

func claudeMCP(servers []MCPServer) []byte {
	type entry struct {
		Type string `json:"type"`
		URL  string `json:"url"`
	}
	m := map[string]entry{}
	for _, s := range servers {
		m[s.Name] = entry{Type: "http", URL: s.URL}
	}
	data, err := json.Marshal(map[string]any{"mcpServers": m}) // map keys are sorted
	if err != nil {
		panic(fmt.Sprintf("harness: marshal mcp config: %v", err)) // strings only
	}
	return append(data, '\n')
}

// codexConfig renders $CODEX_HOME/config.toml. It has no [projects] table, so no checkout is trusted and a project
// .codex/ directory never loads. Every value from outside goes through tomlString.
func codexConfig(model, modelURL string, task Task) []byte {
	var b strings.Builder
	w := func(format string, args ...any) { fmt.Fprintf(&b, format, args...) }
	w("model = %s\n", tomlString(model))
	w("model_provider = %s\n", tomlString("lightsout-gateway"))
	w("approval_policy = %s\n", tomlString("never"))
	// danger-full-access, as Claude Code runs with --dangerously-skip-permissions: the outer sandbox and the egress
	// policy are the boundary. Codex's own workspace-write sandbox makes .git read-only, turns the network off and
	// blocks HOME and the cache directory, so a coder could not commit or push its branch.
	w("sandbox_mode = %s\n", tomlString("danger-full-access"))
	w("project_doc_max_bytes = 0\n")
	if len(task.Instructions) > 0 {
		w("developer_instructions = %s\n", tomlString(string(task.Instructions)))
	}
	w("\n[features]\nhooks = false\nplugins = false\napps = false\n")
	w("\n[skills]\ninclude_instructions = false\n")
	w("\n[model_providers.lightsout-gateway]\n")
	w("name = %s\n", tomlString("Lightsout gateway"))
	w("base_url = %s\n", tomlString(modelURL))
	w("env_key = %s\n", tomlString(GatewayTokenEnv))
	w("wire_api = %s\n", tomlString("responses"))
	servers := slices.Clone(task.MCPServers)
	slices.SortFunc(servers, func(x, y MCPServer) int { return strings.Compare(x.Name, y.Name) })
	for _, s := range servers {
		w("\n[mcp_servers.%s]\nurl = %s\n", tomlKey(s.Name), tomlString(s.URL))
	}
	return []byte(b.String())
}
