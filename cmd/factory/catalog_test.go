// Copyright 2026 The Lightsout Authors
// SPDX-License-Identifier: Apache-2.0

package main

import (
	"crypto/sha256"
	"encoding/hex"
	"errors"
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"testing"

	"github.com/elliott-davis/lightsout/internal/catalog"
	"github.com/elliott-davis/lightsout/internal/harness"
	"github.com/elliott-davis/lightsout/internal/install"
)

func TestCatalogExport_WritesMirrorBlobs(t *testing.T) { // AGD-1
	t.Parallel()
	dir := t.TempDir()
	out, _, err := runCLIRaw(t, "catalog", "export", "--dir", dir)
	if err != nil {
		t.Fatalf("export: %v", err)
	}
	cat, err := catalog.New()
	if err != nil {
		t.Fatal(err)
	}
	for _, tmpl := range cat.Templates() {
		path := filepath.Join(dir, "sha256", strings.TrimPrefix(tmpl.Digest(), "sha256:"))
		data, err := os.ReadFile(path)
		if err != nil {
			t.Fatalf("blob of %s: %v", tmpl.Name(), err)
		}
		sum := sha256.Sum256(data)
		if "sha256:"+hex.EncodeToString(sum[:]) != tmpl.Digest() {
			t.Errorf("the blob of %s does not hash to its digest", tmpl.Name())
		}
		info, _ := os.Stat(path)
		if info.Mode().Perm() != 0o644 {
			t.Errorf("blob mode = %v, want 0644", info.Mode().Perm())
		}
		want := `- { kind: template, name: "` + tmpl.Name() + `", version: "` + tmpl.Version() + `", digest: "` + tmpl.Digest() + `", size: ` + strconv.Itoa(len(tmpl.Blob())) + ` }`
		if !strings.Contains(out, want+"\n") {
			t.Errorf("output lacks %q:\n%s", want, out)
		}
	}
	if info, err := os.Stat(filepath.Join(dir, "sha256")); err != nil || info.Mode().Perm() != 0o755 {
		t.Errorf("sha256 dir: %v %v", info, err)
	}
	// A second export over the same blobs succeeds; over a different file it refuses.
	if _, _, err := runCLIRaw(t, "catalog", "export", "--dir", dir); err != nil {
		t.Errorf("re-export: %v", err)
	}
	tmpl := cat.Templates()[0]
	victim := filepath.Join(dir, "sha256", strings.TrimPrefix(tmpl.Digest(), "sha256:"))
	if err := os.WriteFile(victim, []byte("tampered"), 0o600); err != nil {
		t.Fatal(err)
	}
	if _, _, err := runCLIRaw(t, "catalog", "export", "--dir", dir); err == nil || !strings.Contains(err.Error(), "refusing") {
		t.Errorf("export over a different blob: %v", err)
	}
	if got, _ := os.ReadFile(victim); string(got) != "tampered" {
		t.Error("export overwrote a different file")
	}
}

func TestCatalogExport_PrintsPolicyDigests(t *testing.T) { // NFR-2
	t.Parallel()
	out, _, err := runCLIRaw(t, "catalog", "export", "--dir", t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	for _, k := range []harness.Kind{harness.KindClaudeCode, harness.KindCodex} {
		want := "# harness " + string(k) + " policy " + harness.PolicyDigest(k) + "\n"
		if !strings.Contains(out, want) {
			t.Errorf("output lacks %q", want)
		}
	}
}

func TestCatalogCheck_ReportsProblems(t *testing.T) { // AGD-1
	t.Parallel()
	const revision = "d4d4d4d4d4d4d4d4d4d4d4d4d4d4d4d4d4d4d4d4"
	data, err := os.ReadFile(validInstallPath)
	if err != nil {
		t.Fatal(err)
	}
	doc := string(data)
	out, _, err := runCLIRaw(t, "catalog", "check", "--install", writeInstall(t, doc), "--install-revision", revision)
	if err != nil || strings.TrimSpace(out) != "ok" {
		t.Fatalf("check of the fixture = %q, %v, want ok", out, err)
	}

	cfg, err := install.Parse(data)
	if err != nil {
		t.Fatal(err)
	}
	coder, _ := cfg.Role("coder")
	reviewer, _ := cfg.Role("pr-reviewer")
	// Only the reviewer's own line, not the accepted suite entry of its template.
	at := strings.Index(doc, "\n  pr-reviewer:\n")
	bad := doc[:at] + strings.Replace(doc[at:], reviewer.Profile.Template.Digest, coder.Profile.Template.Digest, 1)
	out, _, err = runCLIRaw(t, "catalog", "check", "--install", writeInstall(t, bad), "--install-revision", revision)
	if err == nil || errors.Is(err, errUsage) {
		t.Fatalf("check of a bad install = %v, want a failure", err)
	}
	for _, want := range []string{"role pr-reviewer: reviewer-template:", "role pr-reviewer: template-role:"} {
		if !strings.Contains(out, want) {
			t.Errorf("output lacks %q:\n%s", want, out)
		}
	}
	if strings.Contains(out, "ok") && !strings.Contains(out, "role ") {
		t.Error("a failing check printed ok")
	}
	if _, _, err := runCLIRaw(t, "catalog", "check", "--install", writeInstall(t, doc), "--install-revision", "short"); err == nil {
		t.Error("a short revision was accepted")
	}
}

func TestCatalogCheck_StaleHarnessPolicyPin(t *testing.T) { // NFR-2, SEC-9
	t.Parallel()
	const revision = "d4d4d4d4d4d4d4d4d4d4d4d4d4d4d4d4d4d4d4d4"
	data, err := os.ReadFile(validInstallPath)
	if err != nil {
		t.Fatal(err)
	}
	cfg, err := install.Parse(data)
	if err != nil {
		t.Fatal(err)
	}
	coder, _ := cfg.Role("coder")
	stale := "sha256:" + strings.Repeat("9", 64)
	// Only the coder's pin is stale: the policy digest is shared by every role of the harness, so replace in its block.
	doc := string(data)
	at := strings.Index(doc, "\n  coder:\n")
	bad := doc[:at] + strings.Replace(doc[at:], coder.Profile.Harness.Policy, stale, 1)
	out, _, err := runCLIRaw(t, "catalog", "check", "--install", writeInstall(t, bad), "--install-revision", revision)
	if err == nil || errors.Is(err, errUsage) {
		t.Fatalf("check of a stale policy pin = %v, want a failure", err)
	}
	if want := "role coder: harness-policy-mismatch:"; !strings.Contains(out, want) {
		t.Errorf("output lacks %q:\n%s", want, out)
	}
	if strings.Contains(out, "role pr-reviewer") {
		t.Errorf("a role with a current pin was reported:\n%s", out)
	}
}

func TestCatalogExport_RefusesPlantedSymlink(t *testing.T) { // AGD-1, SEC-1
	t.Parallel()
	dir := t.TempDir()
	cat, err := catalog.New()
	if err != nil {
		t.Fatal(err)
	}
	if err := os.MkdirAll(filepath.Join(dir, "sha256"), 0o755); err != nil {
		t.Fatal(err)
	}
	tmpl := cat.Templates()[0]
	target := filepath.Join(t.TempDir(), "victim")
	link := filepath.Join(dir, "sha256", strings.TrimPrefix(tmpl.Digest(), "sha256:"))
	if err := os.Symlink(target, link); err != nil {
		t.Skipf("symlinks are not available: %v", err)
	}
	if _, _, err := runCLIRaw(t, "catalog", "export", "--dir", dir); err == nil {
		t.Fatal("export succeeded over a planted symlink")
	}
	if _, err := os.Lstat(target); !errors.Is(err, os.ErrNotExist) {
		t.Errorf("the symlink target was created: %v", err)
	}
}

func TestCatalogCommand_Usage(t *testing.T) { // AGD-1
	t.Parallel()
	for name, args := range map[string][]string{
		"no command":       {"catalog"},
		"unknown command":  {"catalog", "publish"},
		"export no dir":    {"catalog", "export"},
		"export extra arg": {"catalog", "export", "--dir", "x", "y"},
		"check no install": {"catalog", "check", "--install-revision", "d4d4d4d4d4d4d4d4d4d4d4d4d4d4d4d4d4d4d4d4"},
		"check no rev":     {"catalog", "check", "--install", "x"},
	} {
		t.Run(name, func(t *testing.T) {
			t.Parallel()
			_, errOut, err := runCLIRaw(t, args...)
			if !errors.Is(err, errUsage) || !strings.Contains(errOut, "usage:") {
				t.Errorf("err = %v, stderr %q, want a usage error", err, errOut)
			}
		})
	}
	out, _, err := runCLIRaw(t, "catalog", "help")
	if err != nil || !strings.Contains(out, "export") || !strings.Contains(out, "check") {
		t.Errorf("catalog help = %q, %v", out, err)
	}
}

func TestCatalogCheck_ReportsTemplateWithoutAcceptedSuite(t *testing.T) { // AGD-1
	t.Parallel()
	const revision = "d4d4d4d4d4d4d4d4d4d4d4d4d4d4d4d4d4d4d4d4"
	data, err := os.ReadFile(validInstallPath)
	if err != nil {
		t.Fatal(err)
	}
	cfg, err := install.Parse(data)
	if err != nil {
		t.Fatal(err)
	}
	coder, _ := cfg.Role("coder")
	// Drop only the coder's accepted-suite line.
	var kept []string
	for _, l := range strings.Split(string(data), "\n") {
		if strings.HasPrefix(strings.TrimSpace(l), "- { template:") && strings.Contains(l, coder.Profile.Template.Digest) {
			continue
		}
		kept = append(kept, l)
	}
	doc := strings.Join(kept, "\n")
	if doc == string(data) {
		t.Fatal("the fixture has no accepted suite line for the coder's template")
	}
	out, _, err := runCLIRaw(t, "catalog", "check", "--install", writeInstall(t, doc), "--install-revision", revision)
	if err == nil || errors.Is(err, errUsage) {
		t.Fatalf("check of an install without a suite for the coder = %v, want a failure", err)
	}
	if want := "role coder: suite-missing:"; !strings.Contains(out, want) {
		t.Errorf("output lacks %q:\n%s", want, out)
	}
}
