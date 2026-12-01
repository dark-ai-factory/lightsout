// Copyright 2026 The Lightsout Authors
// SPDX-License-Identifier: Apache-2.0

package github_test

import (
	"encoding/base64"
	"encoding/json"
	"errors"
	"fmt"
	"io/fs"
	"net/http"
	"strings"
	"testing"

	"github.com/google/go-cmp/cmp"

	"github.com/elliott-davis/lightsout/internal/forge"
	"github.com/elliott-davis/lightsout/internal/forge/github"
	"github.com/elliott-davis/lightsout/internal/forge/gittree"
)

type entry struct {
	path, mode, typ, sha string
	size                 int
}

func (e entry) json() string {
	b, err := json.Marshal(map[string]any{"path": e.path, "mode": e.mode, "type": e.typ, "sha": e.sha, "size": e.size})
	if err != nil {
		panic(err)
	}
	return string(b)
}

func treeJSON(truncated bool, es ...entry) string {
	parts := make([]string, len(es))
	for i, e := range es {
		parts[i] = e.json()
	}
	return fmt.Sprintf(`{"sha":"x","truncated":%t,"tree":[%s]}`, truncated, strings.Join(parts, ","))
}

// commit serves the commit-to-tree step.
func (f *fixtureServer) commit(commit, tree string) {
	f.json(repoAPI+"/git/commits/"+commit, fmt.Sprintf(`{"sha":%q,"tree":{"sha":%q}}`, commit, tree))
}

func (f *fixtureServer) blob(data string) {
	sha := gitBlobSHA(data)
	f.json(repoAPI+"/git/blobs/"+sha, fmt.Sprintf(`{"sha":%q,"size":%d,"encoding":"base64","content":%q}`, sha, len(data), base64.StdEncoding.EncodeToString([]byte(data))))
}

func TestTreeModesAndLazyContent(t *testing.T) { // INTG-1, SEC-1
	t.Parallel()
	f := newFixtureServer(t)
	f.commit(sha1a, "1111111111111111111111111111111111111111")
	f.json(repoAPI+"/git/trees/1111111111111111111111111111111111111111", "tree_recursive.json")
	tree, err := f.client().Tree(t.Context(), repoID, sha1a)
	if err != nil {
		t.Fatal(err)
	}
	// Listing the tree reads no blob.
	for _, p := range f.requests() {
		if strings.Contains(p, "/git/blobs/") {
			t.Fatalf("Tree fetched a blob: %v", f.requests())
		}
	}
	if fi, err := fs.Stat(tree, "bin/run"); err != nil || fi.Mode() != 0o755 || fi.Size() != 4 {
		t.Fatalf("bin/run = %v, %v", fi, err)
	}
	if fi, err := fs.Lstat(tree, "link"); err != nil || fi.Mode()&fs.ModeSymlink == 0 {
		t.Fatalf("link mode = %v, %v, want a symlink (120000)", fi, err)
	}
	if fi, err := fs.Stat(tree, "vendor"); err != nil || fi.Mode()&fs.ModeIrregular == 0 {
		t.Fatalf("vendor mode = %v, %v, want a gitlink (160000)", fi, err)
	}
	if _, err := tree.Open("vendor"); err == nil {
		t.Fatal("a gitlink was opened")
	}
	if _, err := fs.ReadFile(tree, "link"); !errors.Is(err, forge.ErrSymlink) {
		t.Fatalf("ReadFile(symlink) error = %v, want ErrSymlink", err)
	}
}

func TestReadFileFetchesAndVerifiesTheBlob(t *testing.T) { // INTG-1, SEC-1
	t.Parallel()
	content := "* @alice\n"
	good := gitBlobSHA(content)
	mk := func(t *testing.T, serve func(f *fixtureServer)) (*fixtureServer, *github.Client) {
		t.Helper()
		f := newFixtureServer(t)
		f.commit(sha1a, sha1b)
		f.json(repoAPI+"/git/trees/"+sha1b, treeJSON(false,
			entry{".github", "040000", "tree", sha1c, 0},
			entry{".github/CODEOWNERS", "100644", "blob", good, len(content)},
			entry{"link", "120000", "blob", gitBlobSHA("target"), 6},
			entry{"dir", "120000", "blob", gitBlobSHA("real"), 4},
			entry{"real", "040000", "tree", sha1c, 0},
		))
		serve(f)
		c := f.client()
		return f, c
	}
	t.Run("content is read by blob ID", func(t *testing.T) {
		t.Parallel()
		_, c := mk(t, func(f *fixtureServer) { f.blob(content) })
		got, err := c.ReadFile(t.Context(), repoID, sha1a, ".github/CODEOWNERS")
		if err != nil || string(got) != content {
			t.Fatalf("ReadFile = %q, %v", got, err)
		}
	})
	t.Run("content that does not match its ID is refused", func(t *testing.T) {
		t.Parallel()
		_, c := mk(t, func(f *fixtureServer) {
			f.json(repoAPI+"/git/blobs/"+good, fmt.Sprintf(`{"sha":%q,"size":9,"encoding":"base64","content":%q}`, good, base64.StdEncoding.EncodeToString([]byte("* @mallory"))))
		})
		if got, err := c.ReadFile(t.Context(), repoID, sha1a, ".github/CODEOWNERS"); !errors.Is(err, forge.ErrIncomplete) || got != nil {
			t.Fatalf("ReadFile = %q, %v, want ErrIncomplete", got, err)
		}
	})
	t.Run("truncated content is refused", func(t *testing.T) {
		t.Parallel()
		_, c := mk(t, func(f *fixtureServer) {
			f.json(repoAPI+"/git/blobs/"+good, fmt.Sprintf(`{"sha":%q,"size":9,"encoding":"base64","content":%q}`, good, base64.StdEncoding.EncodeToString([]byte("* @ali"))))
		})
		if _, err := c.ReadFile(t.Context(), repoID, sha1a, ".github/CODEOWNERS"); !errors.Is(err, forge.ErrIncomplete) {
			t.Fatalf("error = %v, want ErrIncomplete", err)
		}
	})
	t.Run("a symlink is refused as a file and in a path", func(t *testing.T) {
		t.Parallel()
		_, c := mk(t, func(*fixtureServer) {})
		for _, p := range []string{"link", "dir/x"} {
			if _, err := c.ReadFile(t.Context(), repoID, sha1a, p); !errors.Is(err, forge.ErrSymlink) {
				t.Errorf("ReadFile(%q) error = %v, want ErrSymlink", p, err)
			}
		}
	})
	t.Run("a missing file is not found", func(t *testing.T) {
		t.Parallel()
		_, c := mk(t, func(*fixtureServer) {})
		if _, err := c.ReadFile(t.Context(), repoID, sha1a, "nope"); !errors.Is(err, forge.ErrNotFound) {
			t.Fatalf("error = %v, want ErrNotFound", err)
		}
	})
}

func TestTreeNeedsAFullSHA(t *testing.T) { // INTG-1
	t.Parallel()
	f := newFixtureServer(t)
	c := f.client()
	for _, bad := range []string{sha1a[:7], "main", "refs/heads/main", strings.ToUpper(sha1a), ""} {
		if _, err := c.Tree(t.Context(), repoID, bad); !errors.Is(err, forge.ErrInvalid) {
			t.Errorf("Tree(%q) error = %v, want ErrInvalid", bad, err)
		}
	}
	if got := f.requests(); len(got) != 0 {
		t.Fatalf("requests for a bad SHA: %v", got)
	}
}

func TestInvalidTreeNamesFailTheTree(t *testing.T) { // SEC-1
	t.Parallel()
	for name, e := range map[string]entry{
		"parent traversal":   {"a/../../etc", "100644", "blob", sha1c, 1},
		"dot dot":            {"..", "100644", "blob", sha1c, 1},
		"empty segment":      {"a//b", "100644", "blob", sha1c, 1},
		"control character":  {"a\x01b", "100644", "blob", sha1c, 1},
		"backslash":          {"a\\b", "100644", "blob", sha1c, 1},
		"unknown mode":       {"f", "100664", "blob", sha1c, 1},
		"blob typed as tree": {"f", "100644", "tree", sha1c, 1},
		"bad object id":      {"f", "100644", "blob", "zz", 1},
	} {
		t.Run(name, func(t *testing.T) {
			t.Parallel()
			f := newFixtureServer(t)
			f.commit(sha1a, sha1b)
			f.json(repoAPI+"/git/trees/"+sha1b, treeJSON(false, entry{"ok", "100644", "blob", sha1c, 1}, e))
			tree, err := f.client().Tree(t.Context(), repoID, sha1a)
			if !errors.Is(err, gittree.ErrInvalidEntry) || tree != nil {
				t.Fatalf("Tree = %v, %v, want ErrInvalidEntry and no tree", tree, err)
			}
		})
	}
}

// A truncated recursive listing is recovered by walking one level at a time.
func TestTruncatedTreeIsWalked(t *testing.T) { // INTG-1
	t.Parallel()
	f := newFixtureServer(t)
	f.commit(sha1a, sha1b)
	f.on(repoAPI+"/git/trees/"+sha1b, func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Query().Get("recursive") != "" {
			_, _ = w.Write([]byte(treeJSON(true, entry{"partial", "100644", "blob", sha1c, 1})))
			return
		}
		_, _ = w.Write([]byte(treeJSON(false, entry{"top.txt", "100644", "blob", gitBlobSHA("t"), 1}, entry{"sub", "040000", "tree", sha1c, 0})))
	})
	f.json(repoAPI+"/git/trees/"+sha1c, treeJSON(false, entry{"deep.txt", "100644", "blob", gitBlobSHA("d"), 1}, entry{"link", "120000", "blob", gitBlobSHA("x"), 1}))
	f.blob("d")
	tree, err := f.client().Tree(t.Context(), repoID, sha1a)
	if err != nil {
		t.Fatal(err)
	}
	if got, err := fs.ReadFile(tree, "sub/deep.txt"); err != nil || string(got) != "d" {
		t.Fatalf("sub/deep.txt = %q, %v", got, err)
	}
	if _, err := fs.Stat(tree, "partial"); err == nil {
		t.Fatal("an entry of the truncated listing survived into the tree")
	}
	if fi, err := fs.Lstat(tree, "sub/link"); err != nil || fi.Mode()&fs.ModeSymlink == 0 {
		t.Fatalf("sub/link = %v, %v", fi, err)
	}
}

func TestTruncatedTreeThatCannotBeWalkedIsIncomplete(t *testing.T) { // INTG-1
	t.Parallel()
	recursiveTruncated := func(f *fixtureServer, level func(w http.ResponseWriter)) {
		f.commit(sha1a, sha1b)
		f.on(repoAPI+"/git/trees/"+sha1b, func(w http.ResponseWriter, r *http.Request) {
			if r.URL.Query().Get("recursive") != "" {
				_, _ = w.Write([]byte(treeJSON(true)))
				return
			}
			level(w)
		})
	}
	t.Run("a level that is itself truncated", func(t *testing.T) {
		t.Parallel()
		f := newFixtureServer(t)
		recursiveTruncated(f, func(w http.ResponseWriter) {
			_, _ = w.Write([]byte(treeJSON(true, entry{"a", "100644", "blob", sha1c, 1})))
		})
		if tree, err := f.client().Tree(t.Context(), repoID, sha1a); !errors.Is(err, forge.ErrIncomplete) || tree != nil {
			t.Fatalf("Tree = %v, %v, want ErrIncomplete", tree, err)
		}
	})
	t.Run("a walk over the request bound", func(t *testing.T) {
		t.Parallel()
		f := newFixtureServer(t)
		// Every level holds another directory: a self-referential tree would walk forever.
		recursiveTruncated(f, func(w http.ResponseWriter) {
			_, _ = w.Write([]byte(treeJSON(false, entry{"d", "040000", "tree", sha1b, 0})))
		})
		c := f.client(func(c *github.Config) { c.MaxTreeRequests = 5 })
		if tree, err := c.Tree(t.Context(), repoID, sha1a); !errors.Is(err, forge.ErrIncomplete) || tree != nil {
			t.Fatalf("Tree = %v, %v, want ErrIncomplete", tree, err)
		}
	})
	t.Run("a hostile name in a walked level", func(t *testing.T) {
		t.Parallel()
		f := newFixtureServer(t)
		recursiveTruncated(f, func(w http.ResponseWriter) {
			_, _ = w.Write([]byte(treeJSON(false, entry{"a/b", "100644", "blob", sha1c, 1})))
		})
		if tree, err := f.client().Tree(t.Context(), repoID, sha1a); err == nil || tree != nil {
			t.Fatalf("Tree = %v, %v, want an error", tree, err)
		}
	})
}

func TestTreeLimitsGiveErrTooLarge(t *testing.T) { // INTG-1
	t.Parallel()
	f := newFixtureServer(t)
	f.commit(sha1a, sha1b)
	f.json(repoAPI+"/git/trees/"+sha1b, treeJSON(false, entry{"big.bin", "100644", "blob", sha1c, 1000}, entry{"small", "100644", "blob", sha1a, 1}))
	c := f.client(func(c *github.Config) { c.TreeLimits = gittree.Limits{MaxFileBytes: 10} })
	if _, err := c.Tree(t.Context(), repoID, sha1a); !errors.Is(err, forge.ErrTooLarge) {
		t.Fatalf("Tree(oversized file) error = %v, want ErrTooLarge, decided without fetching the blob", err)
	}
	c = f.client(func(c *github.Config) { c.TreeLimits = gittree.Limits{MaxEntries: 1} })
	if _, err := c.Tree(t.Context(), repoID, sha1a); !errors.Is(err, forge.ErrTooLarge) {
		t.Fatalf("Tree(too many entries) error = %v, want ErrTooLarge", err)
	}
}

func TestResolveRef(t *testing.T) { // INTG-1
	t.Parallel()
	f := newFixtureServer(t)
	f.json(repoAPI+"/commits/heads/main", `{"sha":"`+sha1a+`"}`)
	f.json(repoAPI+"/commits/heads/feature/x", `{"sha":"`+sha1b+`"}`)
	f.json(repoAPI+"/commits/bad", `{"sha":"abc"}`)
	c := f.client()
	for ref, want := range map[string]string{"refs/heads/main": sha1a, "heads/main": sha1a, "refs/heads/feature/x": sha1b} {
		if got, err := c.ResolveRef(t.Context(), repoID, ref); err != nil || got != want {
			t.Errorf("ResolveRef(%q) = %q, %v, want %s", ref, got, err, want)
		}
	}
	if _, err := c.ResolveRef(t.Context(), repoID, "nope"); !errors.Is(err, forge.ErrNotFound) {
		t.Errorf("ResolveRef(unknown) error = %v, want ErrNotFound", err)
	}
	if _, err := c.ResolveRef(t.Context(), repoID, "bad"); !errors.Is(err, forge.ErrIncomplete) {
		t.Errorf("ResolveRef(short SHA answer) error = %v, want ErrIncomplete", err)
	}
	if _, err := c.ResolveRef(t.Context(), repoID, "refs/heads//x"); !errors.Is(err, forge.ErrInvalid) {
		t.Errorf("ResolveRef(empty segment) error = %v, want ErrInvalid", err)
	}
}

func TestTreeListingFaults(t *testing.T) { // SEC-1
	t.Parallel()
	t.Run("a duplicate path in a base listing", func(t *testing.T) {
		t.Parallel()
		f := newFixtureServer(t)
		f.commit(sha1a, sha1b)
		f.json(repoAPI+"/git/trees/"+sha1b, treeJSON(false,
			entry{"a", "100644", "blob", sha1c, 1}, entry{"a", "120000", "blob", sha1c, 1}))
		if tree, err := f.client().Tree(t.Context(), repoID, sha1a); !errors.Is(err, forge.ErrIncomplete) || tree != nil {
			t.Fatalf("Tree = %v, %v, want ErrIncomplete", tree, err)
		}
	})
	t.Run("a listing under another tree's ID", func(t *testing.T) {
		t.Parallel()
		f := newFixtureServer(t)
		f.commit(sha1a, sha1b)
		f.on(repoAPI+"/git/trees/"+sha1b, func(w http.ResponseWriter, _ *http.Request) {
			_, _ = w.Write([]byte(`{"sha":"` + sha1c + `","truncated":false,"tree":[]}`))
		})
		if tree, err := f.client().Tree(t.Context(), repoID, sha1a); !errors.Is(err, forge.ErrIncomplete) || tree != nil {
			t.Fatalf("Tree = %v, %v, want ErrIncomplete", tree, err)
		}
	})
	// GitHub always sends both the listing and the truncation flag; a missing one is not an empty tree (SEC-1).
	for name, body := range map[string]string{
		"no tree key":         `{"sha":"` + sha1b + `","truncated":false}`,
		"tree null":           `{"sha":"` + sha1b + `","truncated":false,"tree":null}`,
		"no truncated key":    `{"sha":"` + sha1b + `","tree":[]}`,
		"explicit empty tree": `{"sha":"` + sha1b + `","truncated":false,"tree":[]}`,
	} {
		wantErr := name != "explicit empty tree"
		check := func(t *testing.T, tree fs.FS, err error) {
			t.Helper()
			if wantErr && (!errors.Is(err, forge.ErrIncomplete) || tree != nil) {
				t.Fatalf("Tree = %v, %v, want ErrIncomplete", tree, err)
			}
			if !wantErr && err != nil {
				t.Fatalf("Tree: %v", err)
			}
		}
		t.Run("recursive answer, "+name, func(t *testing.T) {
			t.Parallel()
			f := newFixtureServer(t)
			f.commit(sha1a, sha1b)
			f.on(repoAPI+"/git/trees/"+sha1b, func(w http.ResponseWriter, _ *http.Request) { _, _ = w.Write([]byte(body)) })
			tree, err := f.client().Tree(t.Context(), repoID, sha1a)
			check(t, tree, err)
		})
		t.Run("walked level, "+name, func(t *testing.T) {
			t.Parallel()
			f := newFixtureServer(t)
			f.commit(sha1a, sha1b)
			f.on(repoAPI+"/git/trees/"+sha1b, func(w http.ResponseWriter, r *http.Request) {
				if r.URL.Query().Get("recursive") != "" {
					_, _ = w.Write([]byte(treeJSON(true)))
					return
				}
				_, _ = w.Write([]byte(treeJSON(false, entry{"sub", "040000", "tree", sha1c, 0})))
			})
			f.on(repoAPI+"/git/trees/"+sha1c, func(w http.ResponseWriter, _ *http.Request) {
				_, _ = w.Write([]byte(strings.Replace(body, sha1b, sha1c, 1)))
			})
			tree, err := f.client().Tree(t.Context(), repoID, sha1a)
			check(t, tree, err)
		})
	}
	t.Run("a walked level under another tree's ID", func(t *testing.T) {
		t.Parallel()
		f := newFixtureServer(t)
		f.commit(sha1a, sha1b)
		f.on(repoAPI+"/git/trees/"+sha1b, func(w http.ResponseWriter, r *http.Request) {
			if r.URL.Query().Get("recursive") != "" {
				_, _ = w.Write([]byte(treeJSON(true)))
				return
			}
			_, _ = w.Write([]byte(treeJSON(false, entry{"sub", "040000", "tree", sha1c, 0})))
		})
		f.on(repoAPI+"/git/trees/"+sha1c, func(w http.ResponseWriter, _ *http.Request) {
			_, _ = w.Write([]byte(`{"sha":"` + sha1a + `","truncated":false,"tree":[]}`))
		})
		if tree, err := f.client().Tree(t.Context(), repoID, sha1a); !errors.Is(err, forge.ErrIncomplete) || tree != nil {
			t.Fatalf("Tree = %v, %v, want ErrIncomplete", tree, err)
		}
	})
}

// The shape probe needs the tree to list its links and report gitlink commits (CON-6).
func TestTreeListsLinksAndGitlinkCommits(t *testing.T) { // CON-6, SEC-1
	t.Parallel()
	f := newFixtureServer(t)
	f.commit(sha1a, "1111111111111111111111111111111111111111")
	f.json(repoAPI+"/git/trees/1111111111111111111111111111111111111111", "tree_recursive.json")
	tree, err := f.client().Tree(t.Context(), repoID, sha1a)
	if err != nil {
		t.Fatal(err)
	}
	l, ok := tree.(interface{ Links() []string })
	if !ok {
		t.Fatalf("%T does not implement Links() []string", tree)
	}
	g, ok := tree.(interface {
		GitlinkCommit(name string) (string, error)
	})
	if !ok {
		t.Fatalf("%T does not implement GitlinkCommit", tree)
	}
	if got, err := g.GitlinkCommit("vendor"); err != nil || got != strings.Repeat("7", 40) {
		t.Errorf("GitlinkCommit(vendor) = %q, %v, want %q", got, err, strings.Repeat("7", 40))
	}
	if diff := cmp.Diff([]string{"link", "vendor"}, l.Links()); diff != "" {
		t.Errorf("Links() mismatch (-want +got):\n%s", diff)
	}
}
