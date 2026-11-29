// Copyright 2026 The Lightsout Authors
// SPDX-License-Identifier: Apache-2.0

package fake_test

import (
	"context"
	"errors"
	"fmt"
	"testing"
	"time"

	"github.com/elliott-davis/lightsout/internal/forge"
	"github.com/elliott-davis/lightsout/internal/forge/fake"
	"github.com/elliott-davis/lightsout/internal/forge/forgetest"
	"github.com/elliott-davis/lightsout/internal/forge/gittree"
)

// harness adapts the fake to forgetest.Harness: only Pusher differs, because the fake returns its concrete type.
type harness struct{ *fake.Forge }

func (h harness) Pusher(ctx context.Context, principal forge.Actor, repo forge.RepoID, ref string, policy forge.PushPolicy) (forge.BranchPusher, error) {
	p, err := h.Forge.Pusher(ctx, principal, repo, ref, policy)
	if err != nil {
		return nil, err
	}
	return p, nil
}

// The fake implements every optional interface of the suite, so no subtest is skipped.
var (
	_ forgetest.Editor        = (*fake.Forge)(nil)
	_ forgetest.Identities    = (*fake.Forge)(nil)
	_ forgetest.Permissions   = (*fake.Forge)(nil)
	_ forgetest.TreeSetup     = (*fake.Forge)(nil)
	_ forgetest.QueueSetup    = (*fake.Forge)(nil)
	_ forgetest.FaultInjector = (*fake.Forge)(nil)
	_ forgetest.ForeignJobs   = (*fake.Forge)(nil)
)

func TestConformance(t *testing.T) { // INTG-1
	t.Parallel()
	forgetest.Run(t, func(*testing.T) forgetest.Harness {
		now := time.Date(2026, 1, 1, 0, 0, 0, 0, time.UTC)
		return harness{fake.New(func() time.Time { return now })}
	})
}

// The fake holds every tree, so unlike an adapter it always recovers the full list at and above the forge's file
// limit and never answers ErrIncomplete.
func TestCompareFileLimitIsRecovered(t *testing.T) { // INTG-1
	t.Parallel()
	for _, n := range []int{forge.CompareFileLimit - 1, forge.CompareFileLimit, forge.CompareFileLimit + 1} {
		now := time.Date(2026, 1, 1, 0, 0, 0, 0, time.UTC)
		f := fake.New(func() time.Time { return now })
		repo, err := f.AddRepo(t.Context(), "app", true)
		if err != nil {
			t.Fatal(err)
		}
		base, err := f.ResolveRef(t.Context(), repo, "main")
		if err != nil {
			t.Fatal(err)
		}
		entries := make([]gittree.Entry, 0, n)
		for i := range n {
			entries = append(entries, gittree.Entry{Path: fmt.Sprintf("d/f%04d", i), Mode: gittree.ModeBlob, Data: []byte("x")})
		}
		head, err := f.CommitTree(t.Context(), repo, []string{base}, "many", entries)
		if err != nil {
			t.Fatal(err)
		}
		got, err := f.Compare(t.Context(), repo, base, head)
		if err != nil || len(got) != n {
			t.Fatalf("%d files: got %d files, error %v", n, len(got), err)
		}
	}
}

func TestViaAppIsReported(t *testing.T) { // SEC-10
	t.Parallel()
	now := time.Date(2026, 1, 1, 0, 0, 0, 0, time.UTC)
	f := fake.New(func() time.Time { return now })
	ctx := t.Context()
	repo, _ := f.AddRepo(ctx, "app", true)
	alice, _ := f.AddActor(ctx, "alice", forge.ActorUser)
	issue, err := f.AddIssue(ctx, repo, alice, "t", "b")
	if err != nil {
		t.Fatal(err)
	}
	c, err := f.AddComment(ctx, repo, issue.Number, alice, "hi")
	if err != nil {
		t.Fatal(err)
	}
	if got, _ := f.GetComment(ctx, repo, c.ID); got.ViaApp != "" {
		t.Fatalf("a person's comment has ViaApp %q", got.ViaApp)
	}
	if serr := f.SetCommentViaApp(ctx, repo, c.ID, "4242"); serr != nil {
		t.Fatal(serr)
	}
	got, err := f.GetComment(ctx, repo, c.ID)
	if err != nil || got.ViaApp != "4242" {
		t.Fatalf("GetComment = %+v, %v", got, err)
	}
	if serr := f.SetCommentViaApp(ctx, repo, "nope", "1"); !errors.Is(serr, forge.ErrNotFound) {
		t.Fatalf("error = %v", serr)
	}
}

// A parent that adds a symlink or a gitlink beyond the trusted base is refused, as the GitHub pusher does.
func TestPushRefusesSymlinkAndGitlinkParents(t *testing.T) { // SEC-3
	t.Parallel()
	for name, e := range map[string]gittree.Entry{
		"symlink": {Path: "evil", Mode: gittree.ModeSymlink, Data: []byte("/etc/passwd"), Size: 11},
		"gitlink": {Path: "sub", Mode: gittree.ModeGitlink, SHA: "1111111111111111111111111111111111111111"},
	} {
		t.Run(name, func(t *testing.T) {
			t.Parallel()
			now := time.Date(2026, 1, 1, 0, 0, 0, 0, time.UTC)
			f := fake.New(func() time.Time { return now })
			ctx := t.Context()
			repo, _ := f.AddRepo(ctx, "app", true)
			alice, _ := f.AddActor(ctx, "alice", forge.ActorUser)
			base, err := f.ResolveRef(ctx, repo, "main")
			if err != nil {
				t.Fatal(err)
			}
			parent, err := f.CommitTree(ctx, repo, []string{base}, "evil", []gittree.Entry{
				{Path: "ok.txt", Mode: gittree.ModeBlob, Data: []byte("x"), Size: 1}, e,
			})
			if err != nil {
				t.Fatal(err)
			}
			if err = f.AssignChange(ctx, repo, "c1", alice, base); err != nil {
				t.Fatal(err)
			}
			p, err := f.Pusher(ctx, alice, repo, "refs/heads/factory/c1", forge.PushPolicy{Deny: func(string) bool { return false }})
			if err != nil {
				t.Fatal(err)
			}
			_, err = p.Push(ctx, parent, forge.Change{Message: "m", Writes: []forge.FileWrite{{Path: "unrelated.txt", Data: []byte("u")}}})
			if !errors.Is(err, forge.ErrForbidden) || !forge.IsPushRefusal(err) {
				t.Fatalf("err = %v, want a refused ErrForbidden", err)
			}
		})
	}
}

// shaBearingFake builds a repo whose trusted base holds CODEOWNERS with the bytes baseOwners and a caller-supplied
// SHA, and returns what a push test needs.
func shaBearingFake(t *testing.T, baseOwners string) (f *fake.Forge, repo forge.RepoID, alice forge.Actor, base string) {
	t.Helper()
	ctx := t.Context()
	f = fake.New(func() time.Time { return time.Date(2026, 1, 1, 0, 0, 0, 0, time.UTC) })
	repo, _ = f.AddRepo(ctx, "app", true)
	alice, _ = f.AddActor(ctx, "alice", forge.ActorUser)
	main, err := f.ResolveRef(ctx, repo, "main")
	if err != nil {
		t.Fatal(err)
	}
	base, err = f.CommitTree(ctx, repo, []string{main}, "base", []gittree.Entry{
		{Path: "CODEOWNERS", Mode: gittree.ModeBlob, Data: []byte(baseOwners), Size: len(baseOwners), SHA: "1111111111111111111111111111111111111111"},
	})
	if err != nil {
		t.Fatal(err)
	}
	return f, repo, alice, base
}

func denyOwners(p string) bool { return p == "CODEOWNERS" }

// The fake compares the bytes it holds, never a SHA a caller put on an entry (SEC-3).
func TestPushPolicyComparesBytesNotSHAs(t *testing.T) { // SEC-3
	t.Parallel()
	t.Run("same SHA, different bytes", func(t *testing.T) {
		t.Parallel()
		ctx := t.Context()
		f, repo, alice, base := shaBearingFake(t, "* @alice")
		parent, err := f.CommitTree(ctx, repo, []string{base}, "evil", []gittree.Entry{
			{Path: "CODEOWNERS", Mode: gittree.ModeBlob, Data: []byte("* @mallory"), Size: 10, SHA: "1111111111111111111111111111111111111111"},
		})
		if err != nil {
			t.Fatal(err)
		}
		if err = f.AssignChange(ctx, repo, "c1", alice, base); err != nil {
			t.Fatal(err)
		}
		if err = f.SetRef(ctx, repo, "refs/heads/factory/c1", parent); err != nil {
			t.Fatal(err)
		}
		p, err := f.Pusher(ctx, alice, repo, "refs/heads/factory/c1", forge.PushPolicy{Deny: denyOwners})
		if err != nil {
			t.Fatal(err)
		}
		_, err = p.Push(ctx, parent, forge.Change{Message: "m", Writes: []forge.FileWrite{{Path: "unrelated.txt", Data: []byte("u")}}})
		if !errors.Is(err, forge.ErrForbidden) || !forge.IsPushRefusal(err) {
			t.Fatalf("err = %v, want a refused ErrForbidden", err)
		}
		if got, rerr := f.ResolveRef(ctx, repo, "refs/heads/factory/c1"); rerr != nil || got != parent {
			t.Errorf("ref = %q, %v, want it unmoved at %s", got, rerr, parent)
		}
	})
	t.Run("no-op rewrite with a SHA-bearing base", func(t *testing.T) {
		t.Parallel()
		ctx := t.Context()
		f, repo, alice, base := shaBearingFake(t, "* @alice")
		if err := f.AssignChange(ctx, repo, "c2", alice, base); err != nil {
			t.Fatal(err)
		}
		p, err := f.Pusher(ctx, alice, repo, "refs/heads/factory/c2", forge.PushPolicy{Deny: denyOwners})
		if err != nil {
			t.Fatal(err)
		}
		if _, err = p.Push(ctx, base, forge.Change{Message: "m", Writes: []forge.FileWrite{{Path: "CODEOWNERS", Data: []byte("* @alice")}}}); err != nil {
			t.Fatalf("a no-op rewrite: %v", err)
		}
	})
}

// A link failure keeps the issue and its key, so a retry finds the issue and links it (INTG-1).
func TestCreateIssueLinkFailureKeepsIssueAndKey(t *testing.T) { // INTG-1
	t.Parallel()
	f := fake.New(func() time.Time { return time.Date(2026, 1, 1, 0, 0, 0, 0, time.UTC) })
	repo, err := f.AddRepo(t.Context(), "app", true)
	if err != nil {
		t.Fatal(err)
	}
	in := forge.NewIssue{Repo: repo, Title: "child", Parent: 99}
	if _, err = f.CreateIssue(t.Context(), in, "child-key"); !errors.Is(err, forge.ErrNotFound) {
		t.Fatalf("CreateIssue(missing parent) error = %v, want ErrNotFound", err)
	}
	got, ok, err := f.FindIssueByKey(t.Context(), repo, "child-key")
	if err != nil || !ok {
		t.Fatalf("FindIssueByKey = %+v, %v, %v, want the issue kept", got, ok, err)
	}
	parent, err := f.CreateIssue(t.Context(), forge.NewIssue{Repo: repo, Title: "parent"}, "parent-key")
	if err != nil {
		t.Fatal(err)
	}
	in.Parent = parent.Number
	linked, err := f.CreateIssue(t.Context(), in, "child-key")
	if err != nil || linked.NodeID != got.NodeID {
		t.Fatalf("retry = %+v, %v, want the same issue", linked, err)
	}
	if now, err := f.GetIssue(t.Context(), repo, got.Number); err != nil || now.Parent != parent.Number {
		t.Fatalf("GetIssue = %+v, %v, want the retry to have linked it", now, err)
	}
}

// A retry that finds its issue in another repo after a transfer, with a Parent, is an error and links nothing (INTG-1).
func TestCreateIssueFoundTransferredWithParentIsNotLinked(t *testing.T) { // INTG-1
	t.Parallel()
	f := fake.New(func() time.Time { return time.Date(2026, 1, 1, 0, 0, 0, 0, time.UTC) })
	repo, err := f.AddRepo(t.Context(), "app", true)
	if err != nil {
		t.Fatal(err)
	}
	other, err := f.AddRepo(t.Context(), "other", true)
	if err != nil {
		t.Fatal(err)
	}
	parent, err := f.CreateIssue(t.Context(), forge.NewIssue{Repo: repo, Title: "parent"}, "parent-key")
	if err != nil {
		t.Fatal(err)
	}
	child, err := f.CreateIssue(t.Context(), forge.NewIssue{Repo: repo, Title: "child"}, "child-key")
	if err != nil {
		t.Fatal(err)
	}
	moved, err := f.TransferIssue(t.Context(), repo, child.Number, other)
	if err != nil {
		t.Fatal(err)
	}
	_, err = f.CreateIssue(t.Context(), forge.NewIssue{Repo: repo, Title: "child", Parent: parent.Number}, "child-key")
	if !errors.Is(err, forge.ErrNotFound) {
		t.Fatalf("CreateIssue(found, transferred, Parent) error = %v, want ErrNotFound", err)
	}
	subs, err := f.ListSubIssues(t.Context(), repo, parent.Number)
	if err != nil || len(subs) != 0 {
		t.Fatalf("ListSubIssues = %+v, %v, want nothing linked", subs, err)
	}
	if got, err := f.GetIssue(t.Context(), other, moved.Number); err != nil || got.Parent != 0 {
		t.Fatalf("moved issue = %+v, %v, want it unlinked", got, err)
	}
}

func TestSetIssueViaApp(t *testing.T) { // SEC-10
	t.Parallel()
	f := fake.New(func() time.Time { return time.Date(2026, 1, 1, 0, 0, 0, 0, time.UTC) })
	repo, err := f.AddRepo(t.Context(), "app", true)
	if err != nil {
		t.Fatal(err)
	}
	i, err := f.CreateIssue(t.Context(), forge.NewIssue{Repo: repo, Title: "t"}, "k")
	if err != nil {
		t.Fatal(err)
	}
	if err = f.SetIssueViaApp(t.Context(), repo, i.Number, "42"); err != nil {
		t.Fatal(err)
	}
	if got, err := f.GetIssue(t.Context(), repo, i.Number); err != nil || got.ViaApp != "42" {
		t.Fatalf("GetIssue = %+v, %v, want ViaApp 42", got, err)
	}
}
