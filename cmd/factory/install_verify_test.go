// Copyright 2026 The Lightsout Authors
// SPDX-License-Identifier: Apache-2.0

package main

import (
	"encoding/json"
	"strconv"
	"strings"
	"testing"

	"github.com/elliott-davis/lightsout/internal/deployment"
	"github.com/elliott-davis/lightsout/internal/deployment/deploymenttest"
)

// verifyArgs returns the arguments of "install <cmd>" for a bundle written to disk.
func verifyArgs(t *testing.T, cmd string, b deploymenttest.Bundle) []string {
	t.Helper()
	return []string{"install", cmd, "--mirror", b.Dir, "--install-revision", deploymenttest.Revision, writeInstall(t, string(b.InstallYAML))}
}

func newBundle(t *testing.T, opts ...deploymenttest.Option) deploymenttest.Bundle {
	t.Helper()
	return deploymenttest.NewBundle(t, []byte(installYAML(t)), opts...)
}

func TestInstallVerify_OK(t *testing.T) { // RUN-1
	t.Parallel()
	out, _, err := runCLI(t, verifyArgs(t, "verify", newBundle(t))...)
	if err != nil {
		t.Fatalf("install verify = %v\n%s", err, out)
	}
	lines := strings.Split(strings.TrimSpace(out), "\n")
	if lines[len(lines)-1] != "ok (offline checks only; cluster preflight not run)" || !strings.Contains(out, "ok admission:coder\n") || strings.Contains(out, "fail ") {
		t.Errorf("stdout:\n%s", out)
	}
}

func TestInstallVerify_ReportsFailures(t *testing.T) { // RUN-1
	t.Parallel()
	b := newBundle(t)
	var fixture deployment.Component
	for _, c := range b.Manifest.Components() {
		if c.Kind == deployment.KindTestFixture {
			fixture = c
		}
	}
	b.DropBlob(t, fixture.Digest)
	out, _, err := runCLI(t, verifyArgs(t, "verify", b)...)
	if err == nil || !strings.Contains(err.Error(), "1 failed check") {
		t.Fatalf("install verify err = %v", err)
	}
	if want := "fail component:" + strconv.Itoa(fixture.Index) + ": not-in-mirror"; !strings.Contains(out, want) {
		t.Errorf("stdout lacks %q:\n%s", want, out)
	}
	if strings.Contains(out, "offline checks only") {
		t.Error("a failed verification printed ok")
	}
}

func TestInstallVerify_RequiresMirrorAndRevision(t *testing.T) { // RUN-1
	t.Parallel()
	b := newBundle(t)
	file := writeInstall(t, string(b.InstallYAML))
	for name, args := range map[string][]string{
		"no mirror":    {"install", "verify", "--install-revision", deploymenttest.Revision, file},
		"no revision":  {"install", "verify", "--mirror", b.Dir, file},
		"no file":      {"install", "verify", "--mirror", b.Dir, "--install-revision", deploymenttest.Revision},
		"bad revision": {"install", "verify", "--mirror", b.Dir, "--install-revision", "main", file},
		"two files":    {"install", "verify", "--mirror", b.Dir, "--install-revision", deploymenttest.Revision, file, file},
	} {
		if _, _, err := runCLI(t, args...); err == nil {
			t.Errorf("%s: no error", name)
		}
	}
}

func TestInstallBOM_WritesBOM(t *testing.T) { // NFR-8
	t.Parallel()
	b := newBundle(t)
	out, _, err := runCLI(t, verifyArgs(t, "bom", b)...)
	if err != nil {
		t.Fatalf("install bom = %v", err)
	}
	if !strings.HasSuffix(out, "}\n") || strings.Count(out, "\n") != 1 {
		t.Errorf("the BOM must be one line with one trailing newline: %.80q", out)
	}
	var doc struct {
		Kind            string `json:"kind"`
		InstallRevision string `json:"installRevision"`
		InstallConfig   string `json:"installConfig"`
		Roles           []struct {
			Role string `json:"role"`
		} `json:"roles"`
	}
	if err := json.Unmarshal([]byte(out), &doc); err != nil {
		t.Fatalf("stdout is not JSON: %v", err)
	}
	if doc.Kind != "BillOfMaterials" || doc.InstallRevision != deploymenttest.Revision || doc.InstallConfig != b.Config.Digest() {
		t.Errorf("BOM header = %+v", doc)
	}
	var roles []string
	for _, r := range doc.Roles {
		roles = append(roles, r.Role)
	}
	if got, want := strings.Join(roles, ","), strings.Join(b.Config.Roles(), ","); got != want {
		t.Errorf("roles = %s, want %s", got, want)
	}
}

func TestInstallBOM_RefusesUnverified(t *testing.T) { // NFR-8
	t.Parallel()
	b := newBundle(t, deploymenttest.WithoutKind(deployment.KindForge))
	out, errOut, err := runCLI(t, verifyArgs(t, "bom", b)...)
	if err == nil {
		t.Fatal("install bom wrote a BOM for an incomplete installation")
	}
	if out != "" {
		t.Errorf("stdout = %.80q, want nothing", out)
	}
	if !strings.Contains(errOut, "fail incomplete:forge") {
		t.Errorf("stderr lacks the report:\n%s", errOut)
	}
}

func TestInstallBOM_RequiresRevision(t *testing.T) { // NFR-8
	t.Parallel()
	b := newBundle(t)
	if _, _, err := runCLI(t, "install", "bom", "--mirror", b.Dir, writeInstall(t, string(b.InstallYAML))); err == nil {
		t.Error("install bom without --install-revision succeeded")
	}
}
