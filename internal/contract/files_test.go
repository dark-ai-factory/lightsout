// Copyright 2026 The Lightsout Authors
// SPDX-License-Identifier: Apache-2.0

package contract

import (
	"crypto/sha256"
	"encoding/hex"
	"reflect"
	"slices"
	"testing"
	"testing/fstest"

	"github.com/google/go-cmp/cmp"
)

func sumHex(s string) string {
	h := sha256.Sum256([]byte(s))
	return hex.EncodeToString(h[:])
}

func loadSet(t *testing.T, fsys fstest.MapFS) *Set {
	t.Helper()
	set, err := Load(t.Context(), fsys, newParser(t), rev40)
	if err != nil {
		t.Fatalf("Load: %v", err)
	}
	return set
}

func TestSetFiles_RawBytesDigest(t *testing.T) { // CON-2
	t.Parallel()
	a := head + "lightsOn: true\n"
	b := a + "# reviewer-visible comment\n"
	sa := loadSet(t, fstest.MapFS{"svc/.factory.yaml": file(a)})
	sb := loadSet(t, fstest.MapFS{"svc/.factory.yaml": file(b)})
	ca, _ := sa.Get("svc")
	cb, _ := sb.Get("svc")
	if !reflect.DeepEqual(ca, cb) {
		t.Fatalf("parsed contracts differ:\n%+v\n%+v", ca, cb)
	}
	want := []File{{Path: "svc/.factory.yaml", SHA256: sumHex(a)}}
	if diff := cmp.Diff(want, sa.Files()); diff != "" {
		t.Errorf("Files (-want +got):\n%s", diff)
	}
	if sa.Files()[0].SHA256 == sb.Files()[0].SHA256 {
		t.Error("comment-only edit did not change the digest")
	}
}

func TestSetFiles_SortedCopyAndPaths(t *testing.T) { // CON-2
	t.Parallel()
	set := loadSet(t, fstest.MapFS{
		"z/.factory.yaml":   file(head),
		".factory.yaml":     file(head),
		"a/b/.factory.yaml": file(head),
	})
	got := set.Files()
	var paths []string
	for _, f := range got {
		paths = append(paths, f.Path)
	}
	if want := []string{".factory.yaml", "a/b/.factory.yaml", "z/.factory.yaml"}; !slices.Equal(want, paths) {
		t.Fatalf("paths = %v, want %v", paths, want)
	}
	got[0].Path, got[0].SHA256 = "x", "x"
	if again := set.Files(); again[0].Path != ".factory.yaml" || again[0].SHA256 == "x" {
		t.Errorf("mutating the result changed the Set: %+v", again[0])
	}
}

func TestSetFiles_YmlIsNotAContractFile(t *testing.T) { // CON-2
	t.Parallel()
	fsys := validTree()
	fsys["svc/.factory.yml"] = file(head)
	if ps := loadProblems(t, fsys); len(ps) != 1 || ps[0].Code != CodeMisnamed || ps[0].File != "svc/.factory.yml" {
		t.Errorf("problems = %v", ps)
	}
	for _, f := range loadSet(t, validTree()).Files() {
		if f.SHA256 == "" || len(f.SHA256) != 64 {
			t.Errorf("Load file %+v has no digest", f)
		}
	}
}

func TestNewSet_FilesHaveNoDigest(t *testing.T) { // CON-2
	t.Parallel()
	set, err := NewSet(rev40, &Contract{Dir: "svc"})
	if err != nil {
		t.Fatal(err)
	}
	if diff := cmp.Diff([]File{{Path: "svc/.factory.yaml"}}, set.Files()); diff != "" {
		t.Errorf("Files (-want +got):\n%s", diff)
	}
}

func TestIsContractFileName(t *testing.T) { // CON-6
	t.Parallel()
	tests := []struct {
		name           string
		exact, variant bool
	}{
		{".factory.yaml", true, false},
		{".factory.yml", true, false},
		{".Factory.yaml", false, true},
		{".FACTORY.YML", false, true},
		{".factory.yaml.", false, true},
		{".factory.yaml ", false, true},
		{".factory.yml. .", false, true},
		{".fac\u00adtory.yaml", false, true}, // soft hyphen
		{".factory\u200d.yaml", false, true}, // zero-width joiner
		{".factory.yaml\u0301", false, true}, // combining mark
		{"\ufeff.factory.yaml", false, true}, // BOM
		{".factory.yaml.bak", false, false},
		{"factory.yaml", false, false},
		{".factory.json", false, false},
		{"", false, false},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			t.Parallel()
			exact, variant := IsContractFileName(tt.name)
			if exact != tt.exact || variant != tt.variant {
				t.Errorf("IsContractFileName(%q) = %v, %v; want %v, %v", tt.name, exact, variant, tt.exact, tt.variant)
			}
		})
	}
}

func TestIsContractFileName_NFD(t *testing.T) { // CON-6
	t.Parallel()
	// "e" + combining acute inside the name: cleaning drops the mark.
	exact, variant := IsContractFileName(".factory.yaml" + "\u0308")
	if exact || !variant {
		t.Errorf("got %v, %v", exact, variant)
	}
}

func TestLoad_VariantNamesAreMisnamed(t *testing.T) { // CON-6
	t.Parallel()
	for _, n := range []string{".factory.yaml.", ".factory.yaml ", ".fac\u00adtory.yaml", ".factory\u200d.yml", ".FACTORY.YAML."} {
		t.Run(n, func(t *testing.T) {
			t.Parallel()
			fsys := validTree()
			fsys["svc/"+n] = file(head)
			ps := loadProblems(t, fsys)
			if len(ps) != 1 || ps[0].Code != CodeMisnamed {
				t.Errorf("problems = %v", ps)
			}
		})
	}
}
