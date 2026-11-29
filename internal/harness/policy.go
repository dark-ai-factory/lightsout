// Copyright 2026 The Lightsout Authors
// SPDX-License-Identifier: Apache-2.0

package harness

import "strings"

// canonicalSandbox and canonicalTask are the inputs of the policy digest. They are fixed, so the digest depends on
// the launch policy alone: not on the task, the sandbox layout of a deployment or the model.
func canonicalSandbox() Sandbox {
	return Sandbox{Root: "/lightsout/harness", Workspace: "/workspace", ModelURL: "http://model.invalid", PATH: "/bin"}
}

// canonicalTask exercises every rendering branch: an MCP server, instructions and a source. The prompt stays "-",
// which has no ASCII dollar sign, so Codex accepts it.
func canonicalTask() Task {
	return Task{
		Instructions: []byte("policy instructions\n"),
		Prompt:       []byte("-"),
		MCPServers:   []MCPServer{{Name: "policy", URL: "http://mcp.invalid/policy"}},
		Source: &Source{
			Repo: "policy/repo", Ref: "lightsout/policy/spec/r1", SHA: strings.Repeat("0", 40), Branch: "lightsout/policy/pr/x",
		},
	}
}

// policyDigest is the digest of the canonical bundle of kind, with its policy fields zeroed. It is pure: it renders
// and hashes, and touches nothing else. mutate is the test seam of [buildWith].
func policyDigest(kind Kind, mutate func(*Bundle)) string {
	b := render(kind, "0", "policy-model", canonicalTask(), canonicalSandbox())
	if mutate != nil {
		mutate(&b)
	}
	b.Policy, b.PolicyDigest = "", ""
	return b.Digest()
}

// PolicyDigest is the digest of the launch policy of a harness kind. Two sessions of the same kind under the same
// factory version have the same PolicyDigest whatever their tasks and models, so a qualification can bind it (WI-32).
// It is empty for an unknown kind.
func PolicyDigest(kind Kind) string {
	if kind != KindClaudeCode && kind != KindCodex {
		return ""
	}
	return policyDigest(kind, nil)
}
