// Copyright 2026 The Lightsout Authors
// SPDX-License-Identifier: Apache-2.0

package codeowners_test

import (
	"errors"
	"testing"

	"github.com/google/go-cmp/cmp"

	"github.com/elliott-davis/lightsout/internal/codeowners"
	"github.com/elliott-davis/lightsout/internal/forge"
)

func ownerStrings(os []codeowners.Owner) []string {
	var out []string
	for _, o := range os {
		out = append(out, o.String())
	}
	return out
}

func TestMentionableOwners(t *testing.T) { // COST-1, SEC-11
	t.Parallel()
	ctx := t.Context()
	w := newWorld(ctx, t)
	for _, team := range []string{"core", "readonly", "hidden"} {
		if err := w.fk.AddTeamMember(ctx, "acme", team, w.alice.ID); err != nil {
			t.Fatal(err)
		}
	}
	if err := w.fk.AddTeamMember(ctx, "other", "core", w.alice.ID); err != nil {
		t.Fatal(err)
	}
	for team, perm := range map[string]forge.Permission{"core": forge.PermWrite, "readonly": forge.PermRead, "hidden": forge.PermAdmin} {
		if err := w.fk.SetTeamRepoPermission(ctx, w.repo, "acme", team, perm); err != nil {
			t.Fatal(err)
		}
	}
	if err := w.fk.SetTeamRepoPermission(ctx, w.repo, "other", "core", forge.PermAdmin); err != nil {
		t.Fatal(err)
	}
	if err := w.fk.SetTeam(ctx, "acme", "hidden", forge.PrivacySecret); err != nil {
		t.Fatal(err)
	}
	rs := w.source(t, `/svc/ @bob @Acme/Core @other/core @acme/readonly @acme/hidden @acme/ghost dev@example.com
/web/ @alice @bob
`)
	got, err := rs.MentionableOwners(ctx, []string{"svc/a.go", "web/b.go", "svc/c.go", "svc/a.go"})
	if err != nil {
		t.Fatal(err)
	}
	// Foreign org, read-only, secret and unknown teams and the email are dropped; the rest is sorted and deduplicated.
	want := []string{"@acme/core", "@alice", "@bob"}
	if diff := cmp.Diff(want, ownerStrings(got)); diff != "" {
		t.Errorf("owners (-want +got):\n%s", diff)
	}
	if got, err := rs.MentionableOwners(ctx, []string{"unowned/x.go"}); err != nil || len(got) != 0 {
		t.Errorf("unowned path: %v, %v", got, err)
	}
}

func TestMentionableOwners_Errors(t *testing.T) { // COST-1
	t.Parallel()
	ctx := t.Context()
	w := newWorld(ctx, t)
	const text = "/svc/ @acme/core\n"
	boom := errors.New("boom")
	if err := w.fk.SetTeam(ctx, "acme", "core", forge.PrivacyVisible); err != nil {
		t.Fatal(err)
	}
	for name, ids := range map[string]*failingIDs{
		"GetTeam":            {IdentityReader: w.fk, getTeamErr: boom},
		"TeamRepoPermission": {IdentityReader: w.fk, teamPermErr: boom},
		"GetRepo":            {IdentityReader: w.fk, repoErr: boom},
	} {
		rs := codeowners.NewRoleSource(w.load(ctx, t, text), ids)
		if got, err := rs.MentionableOwners(ctx, []string{"svc/a.go"}); !errors.Is(err, boom) || got != nil {
			t.Errorf("%s: (%v, %v), want the lookup error", name, got, err)
		}
	}
	rs := w.source(t, text)
	if _, err := rs.MentionableOwners(ctx, []string{"../escape"}); err == nil {
		t.Error("an invalid path was accepted")
	}
}
