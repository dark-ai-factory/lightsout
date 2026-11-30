// Copyright 2026 The Lightsout Authors
// SPDX-License-Identifier: Apache-2.0

// Package harnesstest gives tests a valid harness task and sandbox layout.
package harnesstest

import (
	"os"
	"path/filepath"
	"testing"

	"github.com/elliott-davis/lightsout/internal/harness"
)

// Task returns a valid task: instructions, a prompt, one MCP server and a source on a factory branch.
func Task() harness.Task {
	return harness.Task{
		Instructions: []byte("Follow the factory instructions.\n"),
		Prompt:       []byte("Implement pull request ui of the plan.\n"),
		MCPServers:   []harness.MCPServer{{Name: "factory", URL: "http://mcp.invalid/factory"}},
		Source: &harness.Source{
			Repo: "123456789", Ref: "lightsout/dark-mode/spec/r1", SHA: "aaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaa",
			Branch: "lightsout/dark-mode/pr/ui",
		},
	}
}

// Sandbox returns a valid layout over fresh temporary directories.
func Sandbox(tb testing.TB) harness.Sandbox {
	tb.Helper()
	dir := tb.TempDir()
	ws := filepath.Join(dir, "workspace")
	if err := os.Mkdir(ws, 0o700); err != nil {
		tb.Fatal(err)
	}
	return harness.Sandbox{
		Root:      filepath.Join(dir, "root"),
		Workspace: ws,
		ModelURL:  "http://model.invalid",
		PATH:      "/usr/local/bin:/usr/bin:/bin",
	}
}

// TaskPtr returns a pointer to a new valid task for a launcher request. It has no instructions: the launcher fills
// them from the role's catalog template and refuses a request that supplies its own.
func TaskPtr() *harness.Task {
	t := Task()
	t.Instructions = nil
	return &t
}
