// Copyright 2026 The Lightsout Authors
// SPDX-License-Identifier: Apache-2.0

package gittree_test

import (
	"errors"
	"io/fs"
	"sync/atomic"
	"testing"

	"github.com/elliott-davis/lightsout/internal/forge"
	"github.com/elliott-davis/lightsout/internal/forge/gittree"
)

func lazy(p string, mode gittree.EntryMode, sha string, size int) gittree.Entry {
	return gittree.Entry{Path: p, Mode: mode, SHA: sha, Size: size}
}

func TestNewLazyLoadsOnUse(t *testing.T) { // INTG-1
	t.Parallel()
	var loads atomic.Int32
	load := func(sha string, _ int) ([]byte, error) {
		loads.Add(1)
		return []byte(map[string]string{"aa": "hello", "bb": "target", "short": "x"}[sha]), nil
	}
	tree, err := gittree.NewLazy([]gittree.Entry{
		lazy("a.txt", gittree.ModeBlob, "aa", 5), lazy("link", gittree.ModeSymlink, "bb", 6), lazy("short", gittree.ModeBlob, "short", 9), blob("eager", "e"),
	}, gittree.Limits{}, load)
	if err != nil {
		t.Fatal(err)
	}
	if loads.Load() != 0 {
		t.Fatal("construction loaded content")
	}
	if fi, err := fs.Stat(tree, "a.txt"); err != nil || fi.Size() != 5 || loads.Load() != 0 {
		t.Fatalf("Stat = %v, %v (%d loads): the size must be known without loading", fi, err, loads.Load())
	}
	if got, err := fs.ReadFile(tree, "a.txt"); err != nil || string(got) != "hello" {
		t.Fatalf("ReadFile = %q, %v", got, err)
	}
	if got, err := fs.ReadFile(tree, "eager"); err != nil || string(got) != "e" {
		t.Fatalf("eager ReadFile = %q, %v", got, err)
	}
	if target, err := tree.ReadLink("link"); err != nil || target != "target" {
		t.Fatalf("ReadLink = %q, %v", target, err)
	}
	// A load that returns another length than declared is incomplete, never a short file.
	if _, err := fs.ReadFile(tree, "short"); !errors.Is(err, forge.ErrIncomplete) {
		t.Fatalf("ReadFile(short) error = %v, want ErrIncomplete", err)
	}
	if _, err := tree.Open("short"); !errors.Is(err, forge.ErrIncomplete) {
		t.Fatalf("Open(short) error = %v, want ErrIncomplete", err)
	}
}

func TestNewLazyLimitsUseDeclaredSizes(t *testing.T) { // INTG-1
	t.Parallel()
	load := func(string, int) ([]byte, error) { t.Error("loaded"); return nil, nil }
	_, err := gittree.NewLazy([]gittree.Entry{lazy("big", gittree.ModeBlob, "x", 100)}, gittree.Limits{MaxFileBytes: 10}, load)
	if !errors.Is(err, forge.ErrTooLarge) {
		t.Fatalf("oversized lazy file error = %v, want ErrTooLarge", err)
	}
	_, err = gittree.NewLazy([]gittree.Entry{lazy("a", gittree.ModeBlob, "x", 8), lazy("b", gittree.ModeBlob, "y", 8)}, gittree.Limits{MaxTotalBytes: 10}, load)
	if !errors.Is(err, forge.ErrTooLarge) {
		t.Fatalf("lazy total error = %v, want ErrTooLarge", err)
	}
}

func TestNewLazyLoadErrorIsTheReadsError(t *testing.T) { // INTG-1
	t.Parallel()
	boom := errors.New("boom")
	tree, err := gittree.NewLazy([]gittree.Entry{lazy("a", gittree.ModeBlob, "x", 1)}, gittree.Limits{}, func(string, int) ([]byte, error) { return nil, boom })
	if err != nil {
		t.Fatal(err)
	}
	if _, err := fs.ReadFile(tree, "a"); !errors.Is(err, boom) {
		t.Fatalf("error = %v, want the loader's", err)
	}
}

func TestNewLazyNeedsASize(t *testing.T) { // SEC-1
	t.Parallel()
	load := func(string, int) ([]byte, error) { return []byte("x"), nil }
	for name, e := range map[string]gittree.Entry{
		"blob with size 0":    lazy("CODEOWNERS", gittree.ModeBlob, "aa", 0),
		"blob with no size":   {Path: "CODEOWNERS", Mode: gittree.ModeBlob, SHA: "aa"},
		"symlink with size 0": lazy("l", gittree.ModeSymlink, gittree.EmptyBlobSHA, 0),
		"negative size":       lazy("n", gittree.ModeBlob, "aa", -1),
	} {
		if _, err := gittree.NewLazy([]gittree.Entry{e}, gittree.Limits{}, load); !errors.Is(err, gittree.ErrInvalidEntry) {
			t.Errorf("%s: error = %v, want ErrInvalidEntry", name, err)
		}
	}
	tree, err := gittree.NewLazy([]gittree.Entry{lazy("empty", gittree.ModeBlob, gittree.EmptyBlobSHA, 0)}, gittree.Limits{}, func(string, int) ([]byte, error) {
		t.Error("the empty blob was loaded")
		return nil, nil
	})
	if err != nil {
		t.Fatal(err)
	}
	if got, err := fs.ReadFile(tree, "empty"); err != nil || len(got) != 0 {
		t.Fatalf("ReadFile(empty) = %q, %v", got, err)
	}
}
