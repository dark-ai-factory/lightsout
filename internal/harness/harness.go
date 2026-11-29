// Copyright 2026 The Lightsout Authors
// SPDX-License-Identifier: Apache-2.0

// Package harness renders and runs the factory's coding harness (SEC-9, AGT-1, RUN-10).
//
// The factory launches Claude Code or Codex against managed repos, which are untrusted: a checkout can plant hooks,
// MCP servers, skills, instruction files and credential helpers. The harness must therefore load only what the
// factory supplies. [Build] renders an admitted role profile, a [Task] and a [Sandbox] layout into a [Bundle]: the
// exact files, arguments and environment of one session, in which every path except the workspace lies under the
// bundle root and the environment is a closed allowlist. [Run] delivers a bundle and starts the harness.
//
// This package imports only the install package and the standard library, so a harness image can embed it without
// the rest of the factory. This repo's own .claude/ and scripts/codex.sh configure agents that develop Lightsout and
// are never used here.
package harness

import (
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"net/url"
	"path/filepath"
	"regexp"
	"slices"
	"strings"
	"unicode/utf8"
)

// Errors. Callers branch on them with errors.Is.
var (
	// ErrUnsupported means the harness name is not one the factory knows how to confine.
	ErrUnsupported = errors.New("harness: unsupported harness")
	// ErrInvalid means a sandbox layout, a task or a bundle is malformed.
	ErrInvalid = errors.New("harness: invalid input")
	// ErrVersionMismatch means the executable the harness would run does not report the pinned version.
	ErrVersionMismatch = errors.New("harness: executable version differs from the pinned version")
	// ErrRefused means [Run] refused to deliver or start a bundle.
	ErrRefused = errors.New("harness: refused")
)

// Policy constants.
const (
	// PolicyVersion names the launch policy that [Build] implements. A change of the rendered flags, files or
	// environment changes [Bundle.PolicyDigest], which later work items bind into the signed qualification tuple.
	PolicyVersion = "lightsout/harness-policy/v1"
	// CredentialPlaceholder is the only credential a harness holds. The egress gateway injects the real one, so a
	// session never sees a provider key (SEC-9).
	CredentialPlaceholder = "lightsout-gateway-injected"
	// GatewayTokenEnv is the environment variable through which Codex reads the placeholder.
	GatewayTokenEnv = "LIGHTSOUT_GATEWAY_TOKEN"

	maxText       = 256 << 10
	maxMCPServers = 16
	maxBranch     = 255
	branchPrefix  = "lightsout/"
)

// Kind is a harness the factory knows how to confine.
type Kind string

// Harness kinds, named as the install profile names them.
const (
	KindClaudeCode Kind = "claude-code"
	KindCodex      Kind = "codex"
)

// Sandbox is the layout of the sandbox the harness runs in.
type Sandbox struct {
	// Root is the directory the factory owns: configuration, HOME, caches and temporary files. It must be empty
	// when [Run] delivers a bundle.
	Root string
	// Workspace is the checkout the harness works in. Nothing the factory trusts lives there.
	Workspace string
	// ModelURL is the base URL of the egress gateway's model route.
	ModelURL string
	// PATH is the executable search path, a colon-separated list of absolute directories outside the workspace.
	PATH string
}

// SandboxLayout is the layout inside the factory's harness image. ModelURL is empty: the deployment supplies it.
func SandboxLayout() Sandbox {
	return Sandbox{Root: "/lightsout/harness", Workspace: "/workspace", PATH: "/usr/local/bin:/usr/bin:/bin"}
}

func invalid(format string, args ...any) error {
	return fmt.Errorf("%w: %s", ErrInvalid, fmt.Sprintf(format, args...))
}

// underOrEqual reports whether p is dir or lies below it. Both are clean absolute paths.
func underOrEqual(p, dir string) bool {
	if p == dir {
		return true
	}
	if !strings.HasSuffix(dir, string(filepath.Separator)) {
		dir += string(filepath.Separator)
	}
	return strings.HasPrefix(p, dir)
}

func cleanAbs(name, p string) error {
	if !filepath.IsAbs(p) || filepath.Clean(p) != p || strings.ContainsRune(p, 0) {
		return invalid("%s %q is not a clean absolute path", name, p)
	}
	return nil
}

// httpURL checks a URL the harness will call: http or https, a host, and no userinfo, query or fragment.
func httpURL(name, raw string, allowQuery bool) error {
	u, err := url.Parse(raw)
	switch {
	case err != nil || raw == "":
		return invalid("%s %q is not a URL", name, raw)
	case u.Scheme != "http" && u.Scheme != "https":
		return invalid("%s %q is not http or https", name, raw)
	case u.Hostname() == "":
		return invalid("%s %q has no host", name, raw)
	case u.User != nil:
		return invalid("%s has userinfo", name)
	case !allowQuery && (u.RawQuery != "" || u.ForceQuery || u.Fragment != "" || strings.Contains(raw, "#")):
		return invalid("%s %q has a query or fragment", name, raw)
	case strings.ContainsAny(raw, " \t\r\n"):
		return invalid("%s %q has whitespace", name, raw)
	}
	return nil
}

// Validate checks the layout.
func (s Sandbox) Validate() error {
	if err := cleanAbs("sandbox root", s.Root); err != nil {
		return err
	}
	if err := cleanAbs("sandbox workspace", s.Workspace); err != nil {
		return err
	}
	if underOrEqual(s.Root, s.Workspace) || underOrEqual(s.Workspace, s.Root) {
		return invalid("sandbox root %q and workspace %q must be disjoint", s.Root, s.Workspace)
	}
	if err := httpURL("model URL", s.ModelURL, false); err != nil {
		return err
	}
	if s.PATH == "" {
		return invalid("empty PATH")
	}
	for _, e := range filepath.SplitList(s.PATH) {
		if err := cleanAbs("PATH entry", e); err != nil {
			return err
		}
		if underOrEqual(e, s.Workspace) {
			return invalid("PATH entry %q is inside the workspace", e)
		}
	}
	return nil
}

// MCPServer is an MCP server the factory gives the harness: a streamable-HTTP endpoint, never a command.
type MCPServer struct {
	Name string
	URL  string
}

// Source says what the workspace holds and where the harness pushes.
type Source struct {
	Repo   string `json:"repo"`
	Ref    string `json:"ref"`
	SHA    string `json:"sha"`
	Branch string `json:"branch"`
}

// Task is what one session does.
type Task struct {
	// Instructions are the factory's system instructions for the role.
	Instructions []byte
	// Prompt is the task, delivered on stdin.
	Prompt     []byte
	MCPServers []MCPServer
	Source     *Source
}

var (
	mcpNamePattern = regexp.MustCompile(`^[a-z0-9_-]{1,64}$`)
	shaPattern     = regexp.MustCompile(`^([0-9a-f]{40}|[0-9a-f]{64})$`)
	refPattern     = regexp.MustCompile(`^[A-Za-z0-9._/-]{1,255}$`)
	modelPattern   = regexp.MustCompile(`^[A-Za-z0-9][A-Za-z0-9._:/@-]{0,127}$`)
	versionPattern = regexp.MustCompile(`^[A-Za-z0-9][A-Za-z0-9._+-]{0,63}$`)
)

func validText(name string, b []byte, nonEmpty bool) error {
	switch {
	case len(b) > maxText:
		return invalid("%s is %d bytes, the limit is %d", name, len(b), maxText)
	case nonEmpty && len(b) == 0:
		return invalid("%s is empty", name)
	case !utf8.Valid(b):
		return invalid("%s is not valid UTF-8", name)
	case slices.Contains(b, 0):
		return invalid("%s contains a NUL byte", name)
	}
	return nil
}

func validRef(s string) bool {
	return refPattern.MatchString(s) && !strings.Contains(s, "..") && !strings.HasSuffix(s, "/") &&
		!strings.HasSuffix(s, ".lock") && !strings.HasPrefix(s, "/") && !strings.HasPrefix(s, "-") && !strings.Contains(s, "//")
}

// Validate checks the task.
func (t Task) Validate() error {
	if err := validText("instructions", t.Instructions, false); err != nil {
		return err
	}
	if err := validText("prompt", t.Prompt, true); err != nil {
		return err
	}
	if len(t.MCPServers) > maxMCPServers {
		return invalid("%d MCP servers, the limit is %d", len(t.MCPServers), maxMCPServers)
	}
	seen := map[string]bool{}
	for _, m := range t.MCPServers {
		if !mcpNamePattern.MatchString(m.Name) {
			return invalid("MCP server name %q", m.Name)
		}
		if seen[m.Name] {
			return invalid("duplicate MCP server %q", m.Name)
		}
		seen[m.Name] = true
		if err := httpURL("MCP server URL", m.URL, true); err != nil {
			return err
		}
	}
	if s := t.Source; s != nil {
		switch {
		case s.Repo == "" || len(s.Repo) > 256 || strings.ContainsFunc(s.Repo, func(r rune) bool { return r < 0x21 || r > 0x7e }):
			return invalid("source repo %q", s.Repo)
		case !strings.HasPrefix(s.Branch, branchPrefix) || len(s.Branch) > maxBranch || !validRef(s.Branch):
			return invalid("source branch %q is not a %s branch", s.Branch, branchPrefix+"*")
		case (s.Ref == "") != (s.SHA == ""):
			return invalid("source ref and sha are given together")
		case s.Ref != "" && !validRef(s.Ref):
			return invalid("source ref %q", s.Ref)
		case s.SHA != "" && !shaPattern.MatchString(s.SHA):
			return invalid("source sha %q", s.SHA)
		}
	}
	return nil
}

// File is a file the factory writes under the bundle root before the harness starts.
type File struct {
	// Rel is the path relative to the bundle root.
	Rel  string `json:"rel"`
	Data []byte `json:"data"`
	// Mode is 0600, or 0700 for an executable.
	Mode uint32 `json:"mode"`
}

// Bundle is everything one harness session starts with. It is a pure value: [Build] makes it and [Run] delivers it.
type Bundle struct {
	// Policy is [PolicyVersion]. PolicyDigest is the digest of the policy of Harness: the bundle of a canonical task
	// in a canonical sandbox. It does not change with the task, the sandbox or the model.
	Policy       string `json:"policy"`
	PolicyDigest string `json:"policy_digest"`
	Harness      string `json:"harness"`
	Version      string `json:"version"`
	// Executable is a bare name, resolved only against the PATH in Env.
	Executable string   `json:"executable"`
	Args       []string `json:"args"`
	// Env is the complete environment, KEY=VALUE, sorted. Nothing is inherited.
	Env []string `json:"env"`
	// Root is the directory Files and Dirs are written under, and Dir the working directory.
	Root string `json:"root"`
	Dir  string `json:"dir"`
	// Dirs are the directories under Root to create, relative to it.
	Dirs  []string `json:"dirs"`
	Files []File   `json:"files"`
	Stdin []byte   `json:"stdin"`
	// Source is copied from the task.
	Source *Source `json:"source"`
	// InstructionsDigest is the sha256 of the task's instructions.
	InstructionsDigest string `json:"instructions_digest"`
}

// Digest is the digest of the bundle: sha256 over canonical JSON, with Files and Env sorted.
func (b Bundle) Digest() string {
	c := b
	c.Env = slices.Clone(b.Env)
	slices.Sort(c.Env)
	c.Files = slices.Clone(b.Files)
	slices.SortFunc(c.Files, func(x, y File) int { return strings.Compare(x.Rel, y.Rel) })
	c.Dirs = slices.Clone(b.Dirs)
	slices.Sort(c.Dirs)
	data, err := json.Marshal(c)
	if err != nil {
		panic(fmt.Sprintf("harness: marshal bundle: %v", err)) // a Bundle holds only strings, bytes and slices
	}
	return digestOf(data)
}

func digestOf(data []byte) string {
	sum := sha256.Sum256(data)
	return "sha256:" + hex.EncodeToString(sum[:])
}
