// Copyright 2026 The Lightsout Authors
// SPDX-License-Identifier: Apache-2.0

package intake_test

import (
	"strings"
	"testing"
	"time"

	"github.com/elliott-davis/lightsout/internal/forge"
	"github.com/elliott-davis/lightsout/internal/loop"
)

// A command is an instruction and a comment is conversation, and the two never mix: a comment that holds a command
// does not count as the ideator's input, and a comment that does not hold one cannot be taken for a command (SEC-1,
// SEC-10).
func TestIssueVerb_CommandAndConversationStayDistinct(t *testing.T) { //nolint:gocognit // one table of comments and what each must do // SEC-1, SEC-10
	t.Parallel()
	tests := []struct {
		name       string
		mod        func(*rigOpts)
		post       func(r *rig, i forge.Issue, rev string, ru *editUnknown) forge.Comment
		wantState  string
		wantDenial string // "" for none
		refineMore int
		wantGrants int
	}{
		{name: "a quoted command is conversation", post: func(r *rig, i forge.Issue, rev string, _ *editUnknown) forge.Comment {
			return mustComment(r, i, r.alice, "> "+confirmText(rev))
		}, wantState: "refining", refineMore: 1},
		{name: "a fenced command is conversation", post: func(r *rig, i forge.Issue, rev string, _ *editUnknown) forge.Comment {
			return mustComment(r, i, r.alice, "```\n"+confirmText(rev)+"\n```")
		}, wantState: "refining", refineMore: 1},
		{name: "a command after text is conversation", post: func(r *rig, i forge.Issue, rev string, _ *editUnknown) forge.Comment {
			return mustComment(r, i, r.alice, "LGTM\n"+confirmText(rev))
		}, wantState: "refining", refineMore: 1},
		{name: "an edited command is denied and is not conversation", post: func(r *rig, i forge.Issue, rev string, _ *editUnknown) forge.Comment {
			c := mustComment(r, i, r.alice, confirmText(rev))
			if err := r.fg.EditComment(t.Context(), c.Repo, c.ID, confirmText(rev)+" "); err != nil {
				t.Fatal(err)
			}
			return c
		}, wantState: "proposed", wantDenial: "edited"},
		{name: "an unknown edit state is denied", mod: func(o *rigOpts) {
			o.wrapReader = func(rd loop.Reader) loop.Reader { return &editUnknown{Reader: rd} }
		}, post: func(r *rig, i forge.Issue, rev string, ru *editUnknown) forge.Comment {
			c := mustComment(r, i, r.alice, confirmText(rev))
			ru.mark(c.ID)
			return c
		}, wantState: "proposed", wantDenial: "malformed"},
		{name: "a command through an app is denied", post: func(r *rig, i forge.Issue, rev string, _ *editUnknown) forge.Comment {
			c := mustComment(r, i, r.alice, confirmText(rev))
			if err := r.fg.SetCommentViaApp(t.Context(), c.Repo, c.ID, "app-9"); err != nil {
				t.Fatal(err)
			}
			return c
		}, wantState: "proposed", wantDenial: "not-a-person"},
		{name: "a malformed command is neither", post: func(r *rig, i forge.Issue, _ string, _ *editUnknown) forge.Comment {
			return mustComment(r, i, r.alice, "/lightsout confirm-classification nothex")
		}, wantState: "proposed"},
		{name: "an unknown verb is neither", post: func(r *rig, i forge.Issue, rev string, _ *editUnknown) forge.Comment {
			return mustComment(r, i, r.alice, "/lightsout approve "+rev)
		}, wantState: "proposed"},
		{name: "the factory's own comment is not input", post: func(r *rig, i forge.Issue, _ string, _ *editUnknown) forge.Comment {
			c, err := r.fg.CreateComment(t.Context(), i.Repo, i.Number, "some factory text")
			if err != nil {
				t.Fatal(err)
			}
			return c
		}, wantState: "proposed"},
		{name: "another person's comment is not input", post: func(r *rig, i forge.Issue, _ string, _ *editUnknown) forge.Comment {
			return mustComment(r, i, r.bob, "I think we should do this")
		}, wantState: "proposed"},
		{name: "a comment through an app is not input", post: func(r *rig, i forge.Issue, _ string, _ *editUnknown) forge.Comment {
			c := mustComment(r, i, r.alice, "from an integration")
			if err := r.fg.SetCommentViaApp(t.Context(), c.Repo, c.ID, "app-9"); err != nil {
				t.Fatal(err)
			}
			return c
		}, wantState: "proposed"},
		{name: "the ideator's reply is input", post: func(r *rig, i forge.Issue, _ string, _ *editUnknown) forge.Comment {
			return mustComment(r, i, r.alice, "one more thing")
		}, wantState: "refining", refineMore: 1},
		{name: "a valid command is granted and is not input", post: func(r *rig, i forge.Issue, rev string, _ *editUnknown) forge.Comment {
			return mustComment(r, i, r.alice, confirmText(rev))
		}, wantState: "classified", wantGrants: 1},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			t.Parallel()
			var ru *editUnknown
			r := newRig(t, func(o *rigOpts) {
				if tt.mod != nil {
					tt.mod(o)
					prev := o.wrapReader
					o.wrapReader = func(rd loop.Reader) loop.Reader {
						w := prev(rd)
						ru, _ = w.(*editUnknown)
						return w
					}
				}
			})
			i := r.opened(r.alice, "Add a widget", "please")
			rev := r.propose(i)
			_, before := r.mustRow(i)
			refinements, denials := r.ref.calls(), len(r.denialReasons())
			c := tt.post(r, i, rev, ru)
			r.deliverComment(c)
			r.settleAll(i)
			_, st := r.mustRow(i)
			if st.State != tt.wantState {
				t.Errorf("state = %s, want %s", st.State, tt.wantState)
			}
			if got := r.ref.calls() - refinements; got != tt.refineMore {
				t.Errorf("%d refinements, want %d", got, tt.refineMore)
			}
			if r.grants() != tt.wantGrants {
				t.Errorf("grants = %d, want %d", r.grants(), tt.wantGrants)
			}
			got := r.denialReasons()
			switch {
			case tt.wantDenial == "" && len(got) != denials:
				t.Errorf("denials %v, want none new", got)
			case tt.wantDenial != "" && (len(got) != denials+1 || got[len(got)-1] != tt.wantDenial):
				t.Errorf("denials %v, want one new %q", got, tt.wantDenial)
			}
			if tt.wantState == "classified" && st.InputDigest != before.InputDigest {
				t.Error("a granted command changed the input digest: it was counted as conversation")
			}
		})
	}
	t.Run("a rate-limited command is neither", func(t *testing.T) {
		t.Parallel()
		r := newRig(t, func(o *rigOpts) {
			o.router.PerPrincipal = loop.Limit{Burst: 1, Every: 24 * time.Hour}
			o.router.MaxDeferral = time.Nanosecond
		})
		i := r.opened(r.alice, "Add a widget", "please")
		rev := r.propose(i)
		r.say(i, r.alice, confirmText(strings.Repeat("e", 64))) // spends the one token: denied as stale
		denials := len(r.denialReasons())
		refinements := r.ref.calls()
		r.say(i, r.alice, confirmText(rev))
		r.settleAll(i)
		if r.grants() != 0 || len(r.denialReasons()) != denials || r.ref.calls() != refinements || r.stateOf(i) != "proposed" {
			t.Errorf("grants %d, denials %v, refinements %d, state %s", r.grants(), r.denialReasons(), r.ref.calls(), r.stateOf(i))
		}
	})
	t.Run("deleting the only ideator reply makes the next confirm stale", func(t *testing.T) {
		t.Parallel()
		r := newRig(t)
		i := r.opened(r.alice, "Add a widget", "please")
		reply := r.say(i, r.alice, "some detail the proposal depends on")
		rev := r.propose(i)
		if err := r.fg.DeleteComment(t.Context(), reply.Repo, reply.ID); err != nil {
			t.Fatal(err)
		}
		denials := len(r.denialReasons())
		r.say(i, r.alice, confirmText(rev)) // before the issue is re-read
		r.wantDenied("confirm after the reply was deleted", denials, "stale")
		r.settleAll(i)
		if got := r.stateOf(i); got != "refining" {
			t.Errorf("state = %s, want refining", got)
		}
	})
}

func mustComment(r *rig, i forge.Issue, who forge.Actor, body string) forge.Comment {
	r.t.Helper()
	c, err := r.fg.AddComment(r.t.Context(), i.Repo, i.Number, who, body)
	if err != nil {
		r.t.Fatal(err)
	}
	return c
}
