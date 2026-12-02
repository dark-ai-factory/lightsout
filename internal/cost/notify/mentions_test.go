// Copyright 2026 The Lightsout Authors
// SPDX-License-Identifier: Apache-2.0

package notify

import (
	"context"
	"strings"
	"testing"

	"github.com/elliott-davis/lightsout/internal/activation"
	"github.com/elliott-davis/lightsout/internal/codeowners"
	"github.com/elliott-davis/lightsout/internal/cost/costtest"
	"github.com/elliott-davis/lightsout/internal/forge"
	"github.com/elliott-davis/lightsout/internal/intake"
	"github.com/elliott-davis/lightsout/internal/runrecord"
	"github.com/elliott-davis/lightsout/internal/specplan"
)

func TestNotify_IdeatorMentionFilters(t *testing.T) { // SEC-11
	t.Parallel()
	bot := func(e *env) forge.Actor {
		b, err := e.fk.AddActor(t.Context(), "robot", forge.ActorBot)
		if err != nil {
			t.Fatal(err)
		}
		return b
	}
	tests := []struct {
		name        string
		setup       func(e *env)
		wantMention bool
	}{
		{"valid user is mentioned", func(*env) {}, true},
		{"other forge", func(e *env) {
			e.subjects.subj[e.issue.NodeID] = intake.NoticeSubject{Ideator: &intake.Person{Forge: "gitlab", ID: e.alice.ID}}
		}, false},
		{"bot actor", func(e *env) {
			b := bot(e)
			e.subjects.subj[e.issue.NodeID] = intake.NoticeSubject{Ideator: &intake.Person{Forge: "github", ID: b.ID}}
		}, false},
		{"different actor ID", func(e *env) {
			e.ff.set(func(f *faultForge) {
				f.actorMod = func(a forge.Actor) forge.Actor { a.ID += "-other"; return a }
			})
		}, false},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			t.Parallel()
			e := newEnv(t, false)
			tt.setup(e)
			e.spend(e.issue.NodeID, "s1", runrecord.OutcomeSucceeded, 1500)
			e.mustNotify(e.issue.NodeID, "")
			got := e.notices(e.issue)
			if len(got) != 1 {
				t.Fatalf("comments = %d, want 1", len(got))
			}
			for _, login := range []string{"@alice", "@robot"} {
				if has := strings.Contains(got[0].Body, login); has != (tt.wantMention && login == "@alice") {
					t.Errorf("mentions %s = %v, want %v:\n%s", login, has, tt.wantMention && login == "@alice", got[0].Body)
				}
			}
		})
	}
}

func TestNotify_TeamNoticeMentionsIdeatorAndOwners(t *testing.T) { // COST-1
	t.Parallel()
	e := newEnv(t, false)
	e.plans.set(e.issue.NodeID, planned("rev1", specplan.Estimate{Tokens: 1e9, GPUSeconds: 1e9, CIMinutes: 1e9}))
	e.spendTeam(e.issue.NodeID, "n1", 1200)
	e.mustNotify(e.issue.NodeID, costtest.Team)
	got := e.notices(e.issue)
	if len(got) != 1 {
		t.Fatalf("comments = %d, want 1", len(got))
	}
	body := got[0].Body
	if !strings.Contains(body, "is over its monthly budget") {
		t.Errorf("not a team notice:\n%s", body)
	}
	var cc string
	for _, l := range strings.Split(body, "\n") {
		if strings.HasPrefix(l, "cc ") {
			cc = l
		}
	}
	if want := "cc @alice @acme/core @carol"; cc != want {
		t.Errorf("cc line = %q, want %q", cc, want)
	}
	for _, bad := range []string{"@other/core", "@acme/readonly", "example.com", noOwners} {
		if strings.Contains(body, bad) {
			t.Errorf("team notice contains %q:\n%s", bad, body)
		}
	}
}

func TestNotify_OwnerMentionFilterDeniesMalformedOwners(t *testing.T) { // SEC-1
	t.Parallel()
	tests := []struct {
		name  string
		owner codeowners.Owner
		bad   []string
	}{
		{"user newline", codeowners.Owner{Kind: codeowners.OwnerUser, Login: "x\n@everyone"}, []string{"@x", "@everyone"}},
		{"user leading hyphen", codeowners.Owner{Kind: codeowners.OwnerUser, Login: "-lead"}, []string{"@-lead"}},
		{"user too long", codeowners.Owner{Kind: codeowners.OwnerUser, Login: strings.Repeat("a", 40)}, []string{"@aaaa"}},
		{"org with space", codeowners.Owner{Kind: codeowners.OwnerTeam, Org: "a b", Team: "core"}, []string{"@a b", "@a "}},
		{"org with newline", codeowners.Owner{Kind: codeowners.OwnerTeam, Org: "x\n@everyone", Team: "core"}, []string{"@x", "@everyone"}},
		{"team slug with newline", codeowners.Owner{Kind: codeowners.OwnerTeam, Org: "acme", Team: "t\n@everyone"}, []string{"@acme/t", "@everyone"}},
		{"email", codeowners.Owner{Kind: codeowners.OwnerEmail, Email: "dev@example.com"}, []string{"example.com"}},
		{"invalid kind", codeowners.Owner{Kind: codeowners.OwnerInvalid, Login: "dave"}, []string{"@dave"}},
		{"invalid kind with team fields", codeowners.Owner{Kind: codeowners.OwnerInvalid, Org: "acme", Team: "core"}, []string{"@acme/core"}},
		{"email with team fields", codeowners.Owner{Kind: codeowners.OwnerEmail, Email: "dev@example.com", Org: "acme", Team: "core"}, []string{"@acme/core", "example.com"}},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			t.Parallel()
			t.Run("alone", func(t *testing.T) {
				t.Parallel()
				body := ownerNoticeBody(t, []codeowners.Owner{tt.owner})
				if !strings.Contains(body, "@alice") || !strings.Contains(body, noOwners) {
					t.Errorf("want @alice and the no-owner line:\n%s", body)
				}
				assertNoneOf(t, body, append([]string{"@everyone"}, tt.bad...))
			})
			t.Run("with valid owner", func(t *testing.T) {
				t.Parallel()
				body := ownerNoticeBody(t, []codeowners.Owner{tt.owner, {Kind: codeowners.OwnerUser, Login: "erin"}})
				if !strings.Contains(body, "@erin") || !strings.Contains(body, "@alice") {
					t.Errorf("want @erin and @alice:\n%s", body)
				}
				if strings.Contains(body, noOwners) {
					t.Errorf("body has the no-owner line:\n%s", body)
				}
				assertNoneOf(t, body, append([]string{"@everyone"}, tt.bad...))
			})
		})
	}
}

// ownerNoticeBody posts a feature notice whose code owners are the given literal list and returns its body.
func ownerNoticeBody(t *testing.T, owners []codeowners.Owner) string {
	t.Helper()
	e := newEnv(t, false)
	e.withConfig(func(c *Config) {
		c.Owners = func(context.Context, *activation.Active) MentionVetter { return ownersFake{owners: owners} }
	})
	e.spend(e.issue.NodeID, "s1", runrecord.OutcomeSucceeded, 1500)
	e.mustNotify(e.issue.NodeID, "")
	got := e.notices(e.issue)
	if len(got) != 1 {
		t.Fatalf("comments = %d, want 1", len(got))
	}
	return got[0].Body
}

func assertNoneOf(t *testing.T, body string, bad []string) {
	t.Helper()
	for _, b := range bad {
		if strings.Contains(body, b) {
			t.Errorf("body contains %q:\n%s", b, body)
		}
	}
}
