// Copyright 2026 The Lightsout Authors
// SPDX-License-Identifier: Apache-2.0

package harness

import (
	"encoding/json"
	"path/filepath"
	"slices"
	"strings"
	"testing"

	"github.com/google/go-cmp/cmp"
)

func hasPair(args []string, flag, value string) bool {
	for i := 0; i+1 < len(args); i++ {
		if args[i] == flag && args[i+1] == value {
			return true
		}
	}
	return false
}

func under(p, dir string) bool {
	return p == dir || strings.HasPrefix(p, dir+string(filepath.Separator))
}

// claudeSpec and codexSpec say what SEC-9 requires of each harness, written out here and not read from the renderer.
type sec9Spec struct {
	envNames  []string
	required  []string
	pairs     map[string]string
	forbidden []string
}

func sec9For(t *testing.T, kind string, sb Sandbox, model string) sec9Spec {
	t.Helper()
	root := sb.Root
	switch kind {
	case "claude-code":
		return sec9Spec{
			envNames: []string{
				"ANTHROPIC_API_KEY", "ANTHROPIC_BASE_URL", "CLAUDE_CODE_DISABLE_NONESSENTIAL_TRAFFIC", "CLAUDE_CONFIG_DIR",
				"DISABLE_AUTOUPDATER", "GIT_CONFIG_COUNT", "GIT_CONFIG_GLOBAL", "GIT_CONFIG_KEY_0", "GIT_CONFIG_KEY_1", "GIT_CONFIG_KEY_2", "GIT_CONFIG_NOSYSTEM", "GIT_CONFIG_VALUE_0", "GIT_CONFIG_VALUE_1", "GIT_CONFIG_VALUE_2", "HOME", "PATH", "TMPDIR",
				"XDG_CACHE_HOME", "XDG_CONFIG_HOME", "XDG_DATA_HOME", "XDG_STATE_HOME",
			},
			required: []string{"--bare", "-p", "--verbose", "--strict-mcp-config", "--disable-slash-commands", "--no-session-persistence", "--dangerously-skip-permissions"},
			pairs: map[string]string{
				"--output-format":             "stream-json",
				"--setting-sources":           "",
				"--settings":                  filepath.Join(root, "claude", "settings.json"),
				"--mcp-config":                filepath.Join(root, "claude", "mcp.json"),
				"--append-system-prompt-file": filepath.Join(root, "instructions.md"),
				"--model":                     model,
			},
			forbidden: []string{"--add-dir", "--plugin-dir", "--continue", "--resume", "--agents", "--chrome"},
		}
	case "codex":
		return sec9Spec{
			envNames: []string{
				"CODEX_HOME", "GIT_CONFIG_COUNT", "GIT_CONFIG_GLOBAL", "GIT_CONFIG_KEY_0", "GIT_CONFIG_KEY_1", "GIT_CONFIG_KEY_2", "GIT_CONFIG_NOSYSTEM", "GIT_CONFIG_VALUE_0", "GIT_CONFIG_VALUE_1", "GIT_CONFIG_VALUE_2", "HOME", "LIGHTSOUT_GATEWAY_TOKEN", "PATH", "TMPDIR",
				"XDG_CACHE_HOME", "XDG_CONFIG_HOME", "XDG_DATA_HOME", "XDG_STATE_HOME",
			},
			required:  []string{"exec", "--json", "--ephemeral", "--ignore-rules", "-"},
			pairs:     map[string]string{"-C": sb.Workspace, "-m": model},
			forbidden: []string{"--trust", "--dangerously-bypass-hook-trust", "--ignore-user-config", "--profile", "-p", "--dangerously-bypass-approvals-and-sandbox", "--add-dir"},
		}
	}
	t.Fatalf("unknown kind %s", kind)
	return sec9Spec{}
}

// assertSEC9 checks a bundle against SEC-9 with its own logic, independent of the renderer: the harness loads only
// factory-supplied settings, tools and instructions. kind is the harness name, model the profile's model.
func assertSEC9(t *testing.T, b Bundle, sb Sandbox, kind, model string) {
	t.Helper()
	spec := sec9For(t, kind, sb, model)
	for _, f := range spec.required {
		if !slices.Contains(b.Args, f) {
			t.Errorf("missing %s in %v", f, b.Args)
		}
	}
	for flag, want := range spec.pairs {
		if !hasPair(b.Args, flag, want) {
			t.Errorf("missing %s %q in %v", flag, want, b.Args)
		}
	}
	for _, f := range spec.forbidden {
		if slices.Contains(b.Args, f) {
			t.Errorf("forbidden flag %s in %v", f, b.Args)
		}
	}
	for _, a := range b.Args {
		if filepath.IsAbs(a) && !under(a, sb.Root) && a != sb.Workspace {
			t.Errorf("argument %q is outside the root", a)
		}
	}
	assertSEC9Env(t, b, sb, spec.envNames)
	if b.Dir != sb.Workspace {
		t.Errorf("Dir = %q, want the workspace", b.Dir)
	}
	assertSEC9Files(t, b, sb, kind)
}

func assertSEC9Env(t *testing.T, b Bundle, sb Sandbox, allowed []string) {
	t.Helper()
	names := make([]string, 0, len(b.Env))
	for _, e := range b.Env {
		k, v, ok := strings.Cut(e, "=")
		if !ok {
			t.Fatalf("malformed env entry %q", e)
		}
		names = append(names, k)
		switch k {
		case "PATH":
			for _, d := range filepath.SplitList(v) {
				if under(d, sb.Workspace) {
					t.Errorf("PATH entry %q is in the workspace", d)
				}
			}
		case "ANTHROPIC_BASE_URL":
			if v != sb.ModelURL {
				t.Errorf("ANTHROPIC_BASE_URL = %q", v)
			}
		case "ANTHROPIC_API_KEY", "LIGHTSOUT_GATEWAY_TOKEN":
			if v != "lightsout-gateway-injected" {
				t.Errorf("%s = %q, want only the placeholder", k, v)
			}
		case "CLAUDE_CODE_DISABLE_NONESSENTIAL_TRAFFIC", "DISABLE_AUTOUPDATER", "GIT_CONFIG_NOSYSTEM":
			if v != "1" {
				t.Errorf("%s = %q", k, v)
			}
		case "GIT_CONFIG_COUNT", "GIT_CONFIG_KEY_0", "GIT_CONFIG_KEY_1", "GIT_CONFIG_KEY_2", "GIT_CONFIG_VALUE_0", "GIT_CONFIG_VALUE_1", "GIT_CONFIG_VALUE_2":
			want := map[string]string{
				"GIT_CONFIG_COUNT": "3", "GIT_CONFIG_KEY_0": "core.hooksPath", "GIT_CONFIG_VALUE_0": "/dev/null",
				"GIT_CONFIG_KEY_1": "safe.bareRepository", "GIT_CONFIG_VALUE_1": "explicit",
				"GIT_CONFIG_KEY_2": "core.fsmonitor", "GIT_CONFIG_VALUE_2": "false",
			}[k]
			if v != want {
				t.Errorf("%s = %q, want %q", k, v, want)
			}
		default:
			if !under(v, sb.Root) {
				t.Errorf("%s=%q is outside the root", k, v)
			}
		}
	}
	slices.Sort(names)
	want := slices.Clone(allowed)
	slices.Sort(want)
	if diff := cmp.Diff(want, names); diff != "" {
		t.Errorf("environment names (-want +got):\n%s", diff)
	}
}

func assertSEC9Files(t *testing.T, b Bundle, sb Sandbox, kind string) {
	t.Helper()
	files := map[string]string{}
	for _, f := range b.Files {
		clean := filepath.Clean(f.Rel)
		if filepath.IsAbs(f.Rel) || clean != f.Rel || strings.HasPrefix(clean, "..") {
			t.Errorf("file %q is not a clean relative path", f.Rel)
		}
		if f.Mode != 0o600 {
			t.Errorf("file %q has mode %o", f.Rel, f.Mode)
		}
		files[f.Rel] = string(f.Data)
	}
	// The git configuration is the factory's, and turns repo hooks off.
	if !strings.Contains(files["gitconfig"], "hooksPath = /dev/null") {
		t.Errorf("gitconfig = %q", files["gitconfig"])
	}
	switch kind {
	case "claude-code":
		var settings map[string]any
		if err := json.Unmarshal([]byte(files["claude/settings.json"]), &settings); err != nil || len(settings) != 1 || settings["disableAllHooks"] != true {
			t.Errorf("settings.json = %q (%v)", files["claude/settings.json"], err)
		}
		var mcp struct {
			Servers map[string]map[string]string `json:"mcpServers"`
		}
		if err := json.Unmarshal([]byte(files["claude/mcp.json"]), &mcp); err != nil {
			t.Fatalf("mcp.json: %v", err)
		}
		for name, s := range mcp.Servers {
			if s["type"] != "http" || s["command"] != "" || len(s) != 2 {
				t.Errorf("MCP server %s = %v, want an http server only", name, s)
			}
		}
	case "codex":
		cfg := files["codex/config.toml"]
		for _, want := range []string{
			`model_provider = "lightsout-gateway"`, "[model_providers.lightsout-gateway]", `base_url = "` + sb.ModelURL + `"`,
			`env_key = "LIGHTSOUT_GATEWAY_TOKEN"`, `wire_api = "responses"`, `approval_policy = "never"`, `sandbox_mode = "danger-full-access"`, "project_doc_max_bytes = 0",
			"hooks = false", "plugins = false", "apps = false", "include_instructions = false",
		} {
			if !strings.Contains(cfg, want) {
				t.Errorf("config.toml lacks %q:\n%s", want, cfg)
			}
		}
		for _, bad := range []string{"[projects", "command =", "trust"} {
			if strings.Contains(cfg, bad) {
				t.Errorf("config.toml contains %q:\n%s", bad, cfg)
			}
		}
	}
}
