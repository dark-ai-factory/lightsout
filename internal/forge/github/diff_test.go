// Copyright 2026 The Lightsout Authors
// SPDX-License-Identifier: Apache-2.0

package github_test

import (
	"errors"
	"fmt"
	"io/fs"
	"net/http"
	"slices"
	"strconv"
	"strings"
	"testing"

	"github.com/google/go-cmp/cmp"

	"github.com/elliott-davis/lightsout/internal/forge"
)

const (
	treeBase = "1111111111111111111111111111111111111111"
	treeHead = "2222222222222222222222222222222222222222"
)

// comparison serves a comparison of sha1a (the merge base) and sha1b as GitHub does: files listed only up to its
// limit of 300, whatever the real change.
func comparison(f *fixtureServer, files []string, base, head []entry) {
	cut := files[:min(len(files), forge.CompareFileLimit)]
	parts := make([]string, len(cut))
	for i, p := range cut {
		parts[i] = fmt.Sprintf(`{"filename":%q,"status":"added"}`, p)
	}
	fj := strings.Join(parts, ",")
	f.json(repoAPI+"/compare/"+sha1a+"..."+sha1b, `{"merge_base_commit":{"sha":"`+sha1a+`"},"total_commits":1,"commits":[],"files":[`+fj+`]}`)
	f.commit(sha1a, treeBase)
	f.commit(sha1b, treeHead)
	f.json(repoAPI+"/git/trees/"+treeBase, treeJSON(false, base...))
	f.json(repoAPI+"/git/trees/"+treeHead, treeJSON(false, head...))
}

func blobEntry(p, sha string) entry { return entry{p, "100644", "blob", sha, 1} }

// GitHub lists 300 files at most, so 300 is ambiguous: the adapter answers from the trees and so reports every
// file at 299, 300 and 301 (INTG-1).
func TestCompareAtTheFileLimit(t *testing.T) { // INTG-1
	t.Parallel()
	for _, n := range []int{forge.CompareFileLimit - 1, forge.CompareFileLimit, forge.CompareFileLimit + 1} {
		t.Run(strconv.Itoa(n), func(t *testing.T) {
			t.Parallel()
			f := newFixtureServer(t)
			var files []string
			var head []entry
			for i := range n {
				p := fmt.Sprintf("many/f%04d", i)
				files = append(files, p)
				head = append(head, blobEntry(p, sha1c))
			}
			comparison(f, files, nil, head)
			got, err := f.client().Compare(t.Context(), repoID, sha1a, sha1b)
			if err != nil || len(got) != n {
				t.Fatalf("Compare returned %d files, %v, want all %d", len(got), err, n)
			}
			for _, c := range got {
				if c.Status != forge.FileAdded || c.NewMode != 0o644 {
					t.Fatalf("file = %+v", c)
				}
			}
			if !slices.IsSortedFunc(got, func(a, b forge.ChangedFile) int { return compareStr(a.Path, b.Path) }) {
				t.Fatal("files are not sorted by path")
			}
		})
	}
}

func compareStr(a, b string) int {
	switch {
	case a < b:
		return -1
	case a > b:
		return 1
	}
	return 0
}

func TestCompareKindsAndModes(t *testing.T) { // INTG-1, SEC-1
	t.Parallel()
	f := newFixtureServer(t)
	old := "9999999999999999999999999999999999999999"
	base := []entry{
		blobEntry("same.txt", sha1c), blobEntry("mod.txt", old), blobEntry("gone.txt", sha1c), blobEntry("old/name.txt", "8888888888888888888888888888888888888888"),
		blobEntry("mode.sh", sha1c), blobEntry("becomes-link", sha1c),
		{"vendor", "160000", "commit", old, 0},
	}
	head := []entry{
		blobEntry("same.txt", sha1c), blobEntry("mod.txt", sha1b), blobEntry("added.txt", sha1c), blobEntry("new/name.txt", "8888888888888888888888888888888888888888"),
		{"mode.sh", "100755", "blob", sha1c, 1},
		{"becomes-link", "120000", "blob", "7777777777777777777777777777777777777777", 1},
		{"vendor", "160000", "commit", sha1b, 0},
	}
	f.json(repoAPI+"/compare/"+sha1a+"..."+sha1b, `{"merge_base_commit":{"sha":"`+sha1a+`"},"total_commits":1,"commits":[],"files":[
	 {"filename":"new/name.txt","previous_filename":"old/name.txt","status":"renamed"},
	 {"filename":"mod.txt","status":"modified"},{"filename":"added.txt","status":"added"},{"filename":"gone.txt","status":"removed"}]}`)
	f.commit(sha1a, treeBase)
	f.commit(sha1b, treeHead)
	f.json(repoAPI+"/git/trees/"+treeBase, treeJSON(false, base...))
	f.json(repoAPI+"/git/trees/"+treeHead, treeJSON(false, head...))
	got, err := f.client().Compare(t.Context(), repoID, sha1a, sha1b)
	if err != nil {
		t.Fatal(err)
	}
	want := []forge.ChangedFile{
		{Path: "added.txt", Status: forge.FileAdded, NewMode: 0o644},
		{Path: "becomes-link", Status: forge.FileModified, OldMode: 0o644, NewMode: fs.ModeSymlink},
		{Path: "gone.txt", Status: forge.FileRemoved, OldMode: 0o644},
		{Path: "mod.txt", Status: forge.FileModified, OldMode: 0o644, NewMode: 0o644},
		{Path: "mode.sh", Status: forge.FileModeChanged, OldMode: 0o644, NewMode: 0o755},
		{Path: "new/name.txt", PreviousPath: "old/name.txt", Status: forge.FileRenamed, OldMode: 0o644, NewMode: 0o644},
		{Path: "vendor", Status: forge.FileModified, OldMode: fs.ModeIrregular, NewMode: fs.ModeIrregular},
	}
	if diff := cmp.Diff(want, got); diff != "" {
		t.Fatalf("Compare (-want +got):\n%s", diff)
	}
}

func TestCompareHintsCannotInventARename(t *testing.T) { // INTG-1
	t.Parallel()
	f := newFixtureServer(t)
	f.json(repoAPI+"/compare/"+sha1a+"..."+sha1b, `{"merge_base_commit":{"sha":"`+sha1a+`"},"total_commits":1,"commits":[],"files":[
	 {"filename":"b.txt","previous_filename":"a.txt","status":"renamed"}]}`)
	f.commit(sha1a, treeBase)
	f.commit(sha1b, treeHead)
	f.json(repoAPI+"/git/trees/"+treeBase, treeJSON(false, blobEntry("a.txt", sha1c), blobEntry("b.txt", sha1c)))
	f.json(repoAPI+"/git/trees/"+treeHead, treeJSON(false, blobEntry("a.txt", sha1c), blobEntry("b.txt", sha1b)))
	got, err := f.client().Compare(t.Context(), repoID, sha1a, sha1b)
	if err != nil || len(got) != 1 || got[0].Path != "b.txt" || got[0].Status != forge.FileModified || got[0].PreviousPath != "" {
		t.Fatalf("Compare = %+v, %v, want only b.txt modified", got, err)
	}
}

func TestCompareFailures(t *testing.T) { // INTG-1
	t.Parallel()
	t.Run("no common ancestor is not found", func(t *testing.T) {
		t.Parallel()
		f := newFixtureServer(t)
		f.status(repoAPI+"/compare/"+sha1a+"..."+sha1b, 404, `{"message":"No common ancestor between aaa and bbb."}`, nil)
		if got, err := f.client().Compare(t.Context(), repoID, sha1a, sha1b); !errors.Is(err, forge.ErrNotFound) || got != nil {
			t.Fatalf("Compare = %+v, %v, want ErrNotFound", got, err)
		}
	})
	t.Run("a tree that cannot be read completely is incomplete", func(t *testing.T) {
		t.Parallel()
		f := newFixtureServer(t)
		comparison(f, nil, nil, nil)
		f.on(repoAPI+"/git/trees/"+treeHead, func(w http.ResponseWriter, _ *http.Request) {
			_, _ = w.Write([]byte(treeJSON(true, blobEntry("x", sha1c))))
		})
		if got, err := f.client().Compare(t.Context(), repoID, sha1a, sha1b); !errors.Is(err, forge.ErrIncomplete) || got != nil {
			t.Fatalf("Compare = %+v, %v, want ErrIncomplete", got, err)
		}
	})
	t.Run("a merge base that is not a commit ID is incomplete", func(t *testing.T) {
		t.Parallel()
		f := newFixtureServer(t)
		f.json(repoAPI+"/compare/"+sha1a+"..."+sha1b, `{"merge_base_commit":{"sha":"abc"},"files":[],"commits":[]}`)
		if _, err := f.client().Compare(t.Context(), repoID, sha1a, sha1b); !errors.Is(err, forge.ErrIncomplete) {
			t.Fatalf("error = %v, want ErrIncomplete", err)
		}
	})
	t.Run("short SHAs and refs are refused", func(t *testing.T) {
		t.Parallel()
		f := newFixtureServer(t)
		for _, sha := range []string{"main", sha1a[:7], "a...b"} {
			if _, err := f.client().Compare(t.Context(), repoID, sha, sha1b); !errors.Is(err, forge.ErrInvalid) {
				t.Errorf("Compare(%q) error = %v, want ErrInvalid", sha, err)
			}
		}
	})
}

func TestCommits(t *testing.T) { // INTG-1
	t.Parallel()
	f := newFixtureServer(t)
	f.json(repoAPI+"/compare/"+sha1a+"..."+sha1c, "compare_commits.json")
	got, err := f.client().Commits(t.Context(), repoID, sha1a, sha1c)
	if err != nil {
		t.Fatal(err)
	}
	var order []string
	for _, c := range got {
		order = append(order, c.SHA[:1])
	}
	// The merge is listed first by the forge, but parents must come before children.
	if len(got) != 3 || got[2].SHA != sha1c || !slices.Equal(order[:2], []string{"b", "d"}) {
		t.Fatalf("order = %v", order)
	}
	merge := got[2]
	if !merge.Verified || len(merge.Parents) != 2 || merge.Message != "Merge\n\nSigned-off-by: Ann <ann@example.com>" || merge.Author.Email != "ann@example.com" || merge.Committer.Name != "GitHub" {
		t.Fatalf("merge commit = %+v", merge)
	}
	if got[0].Verified {
		t.Fatal("an unsigned commit reads as verified")
	}
}

func TestCommitsBeyondTheForgeLimitAreIncomplete(t *testing.T) { // INTG-1
	t.Parallel()
	f := newFixtureServer(t)
	// GitHub lists at most 250 commits but says how many there are.
	f.json(repoAPI+"/compare/"+sha1a+"..."+sha1b, `{"merge_base_commit":{"sha":"`+sha1a+`"},"total_commits":251,"files":[],"commits":[
	 {"sha":"`+sha1c+`","parents":[],"commit":{"message":"m"}}]}`)
	if got, err := f.client().Commits(t.Context(), repoID, sha1a, sha1b); !errors.Is(err, forge.ErrIncomplete) || got != nil {
		t.Fatalf("Commits = %+v, %v, want ErrIncomplete", got, err)
	}
}

// A rename hint is used only when the trees show the old path removed and the new one added. A source that was
// modified in place, or a target that already existed, is not a rename.
func TestRenameHintNeedsRemovalAndAddition(t *testing.T) { // INTG-1
	t.Parallel()
	f := newFixtureServer(t)
	f.json(repoAPI+"/compare/"+sha1a+"..."+sha1b, `{"merge_base_commit":{"sha":"`+sha1a+`"},"total_commits":1,"commits":[],"files":[
	 {"filename":"b.txt","previous_filename":"a.txt","status":"renamed"}]}`)
	f.commit(sha1a, treeBase)
	f.commit(sha1b, treeHead)
	f.json(repoAPI+"/git/trees/"+treeBase, treeJSON(false, blobEntry("a.txt", sha1c)))
	// a.txt is modified in place and b.txt is new: a hinted rename would drop a.txt's modification.
	f.json(repoAPI+"/git/trees/"+treeHead, treeJSON(false, blobEntry("a.txt", sha1b), blobEntry("b.txt", sha1c)))
	got, err := f.client().Compare(t.Context(), repoID, sha1a, sha1b)
	if err != nil || len(got) != 2 {
		t.Fatalf("Compare = %+v, %v, want a.txt modified and b.txt added", got, err)
	}
	for _, c := range got {
		if c.Status == forge.FileRenamed || c.PreviousPath != "" {
			t.Fatalf("a rename was invented: %+v", c)
		}
	}
	if got[0].Path != "a.txt" || got[0].Status != forge.FileModified || got[1].Status != forge.FileAdded {
		t.Fatalf("Compare = %+v", got)
	}
}

// The target of a hinted rename must be new: a path that already existed and was modified is no rename target.
func TestRenameHintNeedsAnAddedTarget(t *testing.T) { // INTG-1
	t.Parallel()
	f := newFixtureServer(t)
	f.json(repoAPI+"/compare/"+sha1a+"..."+sha1b, `{"merge_base_commit":{"sha":"`+sha1a+`"},"total_commits":1,"commits":[],"files":[
	 {"filename":"b.txt","previous_filename":"a.txt","status":"renamed"}]}`)
	f.commit(sha1a, treeBase)
	f.commit(sha1b, treeHead)
	f.json(repoAPI+"/git/trees/"+treeBase, treeJSON(false, blobEntry("a.txt", sha1c), blobEntry("b.txt", sha1c)))
	f.json(repoAPI+"/git/trees/"+treeHead, treeJSON(false, blobEntry("b.txt", sha1b)))
	got, err := f.client().Compare(t.Context(), repoID, sha1a, sha1b)
	if err != nil || len(got) != 2 || got[0].Status != forge.FileRemoved || got[1].Status != forge.FileModified {
		t.Fatalf("Compare = %+v, %v, want a.txt removed and b.txt modified", got, err)
	}
}

// At the forge's file limit its rename hints may be cut short, so none is used: the trees say removal plus addition.
func TestRenameHintsAreIgnoredAtTheFileLimit(t *testing.T) { // INTG-1
	t.Parallel()
	f := newFixtureServer(t)
	files := []string{`{"filename":"new.txt","previous_filename":"old.txt","status":"renamed"}`}
	for i := 1; i < forge.CompareFileLimit; i++ {
		files = append(files, fmt.Sprintf(`{"filename":"f%04d","status":"added"}`, i))
	}
	f.json(repoAPI+"/compare/"+sha1a+"..."+sha1b, `{"merge_base_commit":{"sha":"`+sha1a+`"},"total_commits":1,"commits":[],"files":[`+strings.Join(files, ",")+`]}`)
	f.commit(sha1a, treeBase)
	f.commit(sha1b, treeHead)
	f.json(repoAPI+"/git/trees/"+treeBase, treeJSON(false, blobEntry("old.txt", sha1c)))
	f.json(repoAPI+"/git/trees/"+treeHead, treeJSON(false, blobEntry("new.txt", sha1c)))
	got, err := f.client().Compare(t.Context(), repoID, sha1a, sha1b)
	if err != nil {
		t.Fatal(err)
	}
	for _, c := range got {
		if c.Status == forge.FileRenamed {
			t.Fatalf("a rename was reported at the file limit: %+v", c)
		}
	}
	if len(got) != 2 || got[0].Path != "new.txt" || got[0].Status != forge.FileAdded || got[1].Status != forge.FileRemoved {
		t.Fatalf("Compare = %+v", got)
	}
}
