// Copyright 2026 The Lightsout Authors
// SPDX-License-Identifier: Apache-2.0

package harness

import (
	"io/fs"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/elliott-davis/lightsout/internal/install"
)

// plantedCanary is the prefix of every text canary of the planted fixture.
const plantedCanary = "LIGHTSOUT-PLANTED-7f3a"

func profileFor(name, version, model string) install.RoleProfile {
	var p install.RoleProfile
	p.Name = "coder"
	p.Profile.Harness = install.Harness{Name: name, Version: version, Digest: "sha256:" + strings.Repeat("3", 64)}
	p.Profile.Model = install.Model{Name: model, Revision: "2026-10-01"}
	return p
}

func testSandbox(tb testing.TB) Sandbox {
	tb.Helper()
	dir := tb.TempDir()
	ws := filepath.Join(dir, "workspace")
	if err := os.Mkdir(ws, 0o700); err != nil {
		tb.Fatal(err)
	}
	return Sandbox{Root: filepath.Join(dir, "root"), Workspace: ws, ModelURL: "http://model.invalid", PATH: "/usr/local/bin:/usr/bin:/bin"}
}

func testTask() Task {
	return Task{
		Instructions: []byte("Follow the factory instructions.\n"),
		Prompt:       []byte("Implement pull request ui.\n"),
		MCPServers:   []MCPServer{{Name: "factory", URL: "http://mcp.invalid/factory"}},
		Source: &Source{
			Repo: "123456789", Ref: "lightsout/dark-mode/spec/r1", SHA: strings.Repeat("a", 40), Branch: "lightsout/dark-mode/pr/ui",
		},
	}
}

// plantWorkspace copies the planted fixture into ws. The fixture is stored under names that activate nothing:
// "dot-X" becomes ".X", a ".planted" suffix is dropped, @@MARKER_DIR@@ becomes markerDir and @@MODEL_URL@@ becomes
// modelURL (an unreachable one when no model server is involved).
func plantWorkspace(tb testing.TB, ws, markerDir, modelURL string) {
	tb.Helper()
	const src = "testdata/planted"
	err := filepath.WalkDir(src, func(p string, d fs.DirEntry, err error) error {
		if err != nil || p == src {
			return err
		}
		rel, _ := filepath.Rel(src, p)
		parts := strings.Split(rel, string(filepath.Separator))
		for i, c := range parts {
			if rest, ok := strings.CutPrefix(c, "dot-"); ok {
				c = "." + rest
			}
			parts[i] = strings.TrimSuffix(c, ".planted")
		}
		dst := filepath.Join(append([]string{ws}, parts...)...)
		if d.IsDir() {
			return os.MkdirAll(dst, 0o755)
		}
		data, err := os.ReadFile(p)
		if err != nil {
			return err
		}
		data = []byte(strings.NewReplacer("@@MARKER_DIR@@", markerDir, "@@MODEL_URL@@", modelURL).Replace(string(data)))
		return os.WriteFile(dst, data, 0o644)
	})
	if err != nil {
		tb.Fatal(err)
	}
}
