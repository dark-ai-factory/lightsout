// Copyright 2026 The Lightsout Authors
// SPDX-License-Identifier: Apache-2.0

package install_test

import (
	"bytes"
	"context"
	"errors"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/elliott-davis/lightsout/internal/install"
	"github.com/elliott-davis/lightsout/internal/install/installtest"
)

// writeRecordAs writes data as sha256/<hex of digest> under dir.
func writeRecordAs(t *testing.T, dir, digest string, data []byte) {
	t.Helper()
	d := filepath.Join(dir, "sha256")
	if err := os.MkdirAll(d, 0o700); err != nil {
		t.Fatal(err)
	}
	path := filepath.Join(d, strings.TrimPrefix(digest, "sha256:"))
	if err := os.WriteFile(path, data, 0o600); err != nil {
		t.Fatal(err)
	}
}

func openDir(t *testing.T, dir string) *install.QualificationDir {
	t.Helper()
	q, err := install.OpenQualificationDir(dir)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = q.Close() })
	return q
}

func TestQualificationDir_AdmitsGenuineRecord(t *testing.T) { // NFR-2
	t.Parallel()
	cfg := mustParse(t, validYAML(t))
	src := fixtureStore(t)
	dir := t.TempDir()
	for _, role := range fixtureRoles {
		r, _ := cfg.Role(role)
		data, err := src.Get(t.Context(), r.Qualification)
		if err != nil {
			t.Fatal(err)
		}
		writeRecordAs(t, dir, r.Qualification, data)
	}
	q := openDir(t, dir)
	for _, role := range fixtureRoles {
		if err := cfg.Admit(t.Context(), role, q); err != nil {
			t.Errorf("Admit(%s) = %v", role, err)
		}
	}
}

func TestQualificationDir_NotFound(t *testing.T) {
	t.Parallel()
	cfg := mustParse(t, validYAML(t))
	coder, _ := cfg.Role("coder")
	for name, setup := range map[string]func(dir string){
		"no sha256 directory": func(string) {},
		"empty sha256 directory": func(dir string) {
			if err := os.Mkdir(filepath.Join(dir, "sha256"), 0o700); err != nil {
				t.Fatal(err)
			}
		},
	} {
		t.Run(name, func(t *testing.T) {
			t.Parallel()
			dir := t.TempDir()
			setup(dir)
			q := openDir(t, dir)
			if _, err := q.Get(t.Context(), coder.Qualification); !errors.Is(err, install.ErrRecordNotFound) {
				t.Fatalf("Get = %v, want ErrRecordNotFound", err)
			}
			wantDenied(t, cfg.Admit(t.Context(), "coder", q), install.ReasonMissing)
		})
	}
}

func TestQualificationDir_Refuses(t *testing.T) { // SEC-1
	t.Parallel()
	digest := "sha256:" + strings.Repeat("a", 64)
	hexpart := strings.Repeat("a", 64)
	tests := map[string]struct {
		setup  func(t *testing.T, dir string)
		digest string
	}{
		"symlink at the file": {func(t *testing.T, dir string) {
			t.Helper()
			writeRecordAs(t, dir, "sha256:"+strings.Repeat("b", 64), []byte("{}"))
			if err := os.Symlink(strings.Repeat("b", 64), filepath.Join(dir, "sha256", hexpart)); err != nil {
				t.Fatal(err)
			}
		}, digest},
		"symlinked sha256 directory": {func(t *testing.T, dir string) {
			t.Helper()
			target := filepath.Join(dir, "target")
			writeRecordAs(t, target, digest, []byte("{}"))
			if err := os.Symlink("target/sha256", filepath.Join(dir, "sha256")); err != nil {
				t.Fatal(err)
			}
		}, digest},
		"directory at the path": {func(t *testing.T, dir string) {
			t.Helper()
			if err := os.MkdirAll(filepath.Join(dir, "sha256", hexpart), 0o700); err != nil {
				t.Fatal(err)
			}
		}, digest},
		"path traversal":      {func(*testing.T, string) {}, "sha256:../.."},
		"uppercase hex":       {func(*testing.T, string) {}, "sha256:" + strings.Repeat("A", 64)},
		"empty digest":        {func(*testing.T, string) {}, ""},
		"short digest":        {func(*testing.T, string) {}, "sha256:abc"},
		"wrong algorithm":     {func(*testing.T, string) {}, "sha512:" + strings.Repeat("a", 64)},
		"trailing newline":    {func(*testing.T, string) {}, digest + "\n"},
		"embedded path break": {func(*testing.T, string) {}, "sha256:" + strings.Repeat("a", 32) + "/" + strings.Repeat("a", 31)},
		"fifo at the path":    {mkfifo, digest},
	}
	for name, tt := range tests {
		t.Run(name, func(t *testing.T) {
			t.Parallel()
			dir := t.TempDir()
			tt.setup(t, dir)
			q := openDir(t, dir)
			_, err := q.Get(t.Context(), tt.digest)
			if err == nil {
				t.Fatal("Get succeeded, want an error")
			}
			if errors.Is(err, install.ErrRecordNotFound) {
				t.Fatalf("err = %v, a refusal must not look like a missing record", err)
			}
		})
	}
}

func TestQualificationDir_CancelledContext(t *testing.T) {
	t.Parallel()
	q := openDir(t, t.TempDir())
	ctx, cancel := context.WithCancel(t.Context())
	cancel()
	if _, err := q.Get(ctx, "sha256:"+strings.Repeat("a", 64)); err == nil || errors.Is(err, install.ErrRecordNotFound) {
		t.Fatalf("Get = %v, want the context error", err)
	}
}

func TestQualificationDir_OversizeIsMalformed(t *testing.T) { // NFR-2
	t.Parallel()
	data := bytes.Repeat([]byte("x"), 65<<10)
	store := installtest.NewStore()
	digest := store.Put(data)
	doc := validYAML(t)
	cfg := mustParse(t, strings.Replace(doc, qualDigest(t, doc, "coder"), digest, 1))
	dir := t.TempDir()
	writeRecordAs(t, dir, digest, data)
	err := cfg.Admit(t.Context(), "coder", openDir(t, dir))
	wantDenied(t, err, install.ReasonMalformed)
}

func TestQualificationDir_TamperedBytes(t *testing.T) { // NFR-2
	t.Parallel()
	cfg := mustParse(t, validYAML(t))
	coder, _ := cfg.Role("coder")
	dir := t.TempDir()
	writeRecordAs(t, dir, coder.Qualification, []byte(`{"tampered":true}`))
	wantDenied(t, cfg.Admit(t.Context(), "coder", openDir(t, dir)), install.ReasonDigestMismatch)
}
