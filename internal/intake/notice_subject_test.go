// Copyright 2026 The Lightsout Authors
// SPDX-License-Identifier: Apache-2.0

package intake_test

import (
	"errors"
	"testing"

	"github.com/google/go-cmp/cmp"

	"github.com/elliott-davis/lightsout/internal/forge"
	"github.com/elliott-davis/lightsout/internal/intake"
	"github.com/elliott-davis/lightsout/internal/store"
)

func TestNoticeSubject_BeforeAndAfterPlanning(t *testing.T) { // COST-1
	t.Parallel()
	r := newRig(t)
	i := r.typedIssue(intake.TypeFeature)
	got, err := r.svc.NoticeSubject(t.Context(), i)
	if err != nil {
		t.Fatal(err)
	}
	if !got.Current || got.Ideator == nil || got.Ideator.ID != r.alice.ID || got.Ideator.Forge == "" {
		t.Fatalf("Ideator = %+v, want alice %q", got.Ideator, r.alice.ID)
	}
	if diff := cmp.Diff([]string{"svc/src/a.go"}, got.Paths); diff != "" {
		t.Errorf("Paths before any feature row (-want +got):\n%s", diff)
	}
	j, _ := r.featurePlanned()
	after, err := r.svc.NoticeSubject(t.Context(), j)
	if err != nil {
		t.Fatal(err)
	}
	if after.Ideator == nil || len(after.Paths) == 0 {
		t.Errorf("after planning: %+v", after)
	}
}

func TestNoticeSubject_CopyAndNotFound(t *testing.T) { // COST-1
	t.Parallel()
	r := newRig(t)
	i := r.typedIssue(intake.TypeFeature)
	first, err := r.svc.NoticeSubject(t.Context(), i)
	if err != nil {
		t.Fatal(err)
	}
	first.Ideator.ID = "mutated"
	first.Paths[0] = "mutated"
	again, err := r.svc.NoticeSubject(t.Context(), i)
	if err != nil {
		t.Fatal(err)
	}
	if again.Ideator.ID == "mutated" || again.Paths[0] == "mutated" {
		t.Errorf("mutating a result changed the row: %+v", again)
	}
	if _, err := r.svc.NoticeSubject(t.Context(), forge.Issue{NodeID: "I_missing"}); !errors.Is(err, store.ErrNotFound) {
		t.Errorf("missing issue: err = %v, want store.ErrNotFound", err)
	}
}

func TestNoticeSubject_TransferredIssueIsEmpty(t *testing.T) { // COST-1, SEC-10
	t.Parallel()
	r := newRig(t)
	i := r.typedIssue(intake.TypeFeature)
	moved := i
	moved.Repo, moved.Number, moved.TransferredFrom = "other-repo", 7, i.Repo
	got, err := r.svc.NoticeSubject(t.Context(), moved)
	if err != nil {
		t.Fatal(err)
	}
	if got.Current || got.Ideator != nil || len(got.Paths) != 0 {
		t.Errorf("a row of repo %s answered for an issue now in %s: %+v", i.Repo, moved.Repo, got)
	}
	live, err := r.svc.NoticeSubject(t.Context(), i)
	if err != nil || !live.Current || live.Ideator == nil {
		t.Errorf("the issue where it lives: %+v, %v", live, err)
	}
}
