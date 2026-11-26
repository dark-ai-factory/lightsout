// Copyright 2026 The Lightsout Authors
// SPDX-License-Identifier: Apache-2.0

package deployment_test

import (
	"context"
	"errors"
	"io"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/elliott-davis/lightsout/internal/deployment"
)

func openMirror(t *testing.T, dir string) *deployment.MirrorDir {
	t.Helper()
	m, err := deployment.OpenMirrorDir(dir)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = m.Close() })
	return m
}

func TestMirrorDir_ReadsBlob(t *testing.T) { // RUN-1
	t.Parallel()
	dir := t.TempDir()
	if err := os.MkdirAll(filepath.Join(dir, "sha256"), 0o700); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(dir, "sha256", strings.Repeat("a", 64)), []byte("hello"), 0o600); err != nil {
		t.Fatal(err)
	}
	r, err := openMirror(t, dir).Open(t.Context(), hexd("a"))
	if err != nil {
		t.Fatal(err)
	}
	defer r.Close()
	if data, _ := io.ReadAll(r); string(data) != "hello" {
		t.Errorf("read %q", data)
	}
}

func TestMirrorDir_NotInMirror(t *testing.T) { // RUN-1
	t.Parallel()
	dir := t.TempDir()
	m := openMirror(t, dir)
	if _, err := m.Open(t.Context(), hexd("a")); !errors.Is(err, deployment.ErrNotInMirror) {
		t.Errorf("no sha256 directory: err = %v, want ErrNotInMirror", err)
	}
	if err := os.Mkdir(filepath.Join(dir, "sha256"), 0o700); err != nil {
		t.Fatal(err)
	}
	if _, err := m.Open(t.Context(), hexd("a")); !errors.Is(err, deployment.ErrNotInMirror) {
		t.Errorf("no blob: err = %v, want ErrNotInMirror", err)
	}
}

func TestMirrorDir_RefusesBadDigest(t *testing.T) { // SEC-1
	t.Parallel()
	m := openMirror(t, t.TempDir())
	for _, d := range []string{"", "sha256:abc", "sha256:" + strings.Repeat("A", 64), "../" + strings.Repeat("a", 64), hexd("a") + "/../x", "sha512:" + strings.Repeat("a", 64)} {
		if _, err := m.Open(t.Context(), d); err == nil || errors.Is(err, deployment.ErrNotInMirror) {
			t.Errorf("Open(%q) err = %v, want a refusal that is not ErrNotInMirror", d, err)
		}
	}
}

func TestMirrorDir_RefusesSymlinkedDirectory(t *testing.T) { // SEC-1
	t.Parallel()
	dir, other := t.TempDir(), t.TempDir()
	if err := os.WriteFile(filepath.Join(other, strings.Repeat("a", 64)), []byte("x"), 0o600); err != nil {
		t.Fatal(err)
	}
	if err := os.Symlink(other, filepath.Join(dir, "sha256")); err != nil {
		t.Skipf("no symlinks: %v", err)
	}
	if _, err := openMirror(t, dir).Open(t.Context(), hexd("a")); err == nil || errors.Is(err, deployment.ErrNotInMirror) {
		t.Errorf("err = %v, want a refusal", err)
	}
}

func TestMirrorDir_RefusesSymlinkedBlob(t *testing.T) { // SEC-1
	t.Parallel()
	dir := t.TempDir()
	if err := os.Mkdir(filepath.Join(dir, "sha256"), 0o700); err != nil {
		t.Fatal(err)
	}
	target := filepath.Join(t.TempDir(), "secret")
	if err := os.WriteFile(target, []byte("x"), 0o600); err != nil {
		t.Fatal(err)
	}
	if err := os.Symlink(target, filepath.Join(dir, "sha256", strings.Repeat("a", 64))); err != nil {
		t.Skipf("no symlinks: %v", err)
	}
	if _, err := openMirror(t, dir).Open(t.Context(), hexd("a")); err == nil || errors.Is(err, deployment.ErrNotInMirror) {
		t.Errorf("err = %v, want a refusal", err)
	}
}

func TestMirrorDir_RefusesDirectoryInPlaceOfBlob(t *testing.T) { // SEC-1
	t.Parallel()
	dir := t.TempDir()
	if err := os.MkdirAll(filepath.Join(dir, "sha256", strings.Repeat("a", 64)), 0o700); err != nil {
		t.Fatal(err)
	}
	if _, err := openMirror(t, dir).Open(t.Context(), hexd("a")); err == nil || errors.Is(err, deployment.ErrNotInMirror) {
		t.Errorf("err = %v, want a refusal", err)
	}
}

func TestMirrorDir_RefusesFIFO(t *testing.T) { // SEC-1
	t.Parallel()
	dir := t.TempDir()
	mkfifo(t, dir)
	if _, err := openMirror(t, dir).Open(t.Context(), hexd("a")); err == nil || errors.Is(err, deployment.ErrNotInMirror) {
		t.Errorf("err = %v, want a refusal", err)
	}
}

func TestMirrorDir_Cancelled(t *testing.T) { // RUN-1
	t.Parallel()
	ctx, cancel := context.WithCancel(t.Context())
	cancel()
	if _, err := openMirror(t, t.TempDir()).Open(ctx, hexd("a")); !errors.Is(err, context.Canceled) {
		t.Errorf("err = %v, want context.Canceled", err)
	}
}
