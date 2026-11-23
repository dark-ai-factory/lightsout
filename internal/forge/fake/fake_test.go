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
