// Copyright 2026 The Lightsout Authors
// SPDX-License-Identifier: Apache-2.0

package intake_test

import (
	"context"
	"errors"
	"slices"
	"strconv"
	"strings"
	"testing"
	"time"

	"github.com/elliott-davis/lightsout/internal/forge"
	"github.com/elliott-davis/lightsout/internal/forge/fake"
	"github.com/elliott-davis/lightsout/internal/intake"
	"github.com/elliott-davis/lightsout/internal/loop"
	"github.com/elliott-davis/lightsout/internal/store"
)

func (r *rig) commentKey(c forge.Comment) store.SubjectKey {
	return store.SubjectKey{Forge: forgeName, Repo: string(c.Repo), Type: "comment", ID: c.ID}
}

func (r *rig) wantDenied(why string, before int, reason string) {
	r.t.Helper()
	got := r.denialReasons()
	if len(got) != before+1 || got[len(got)-1] != reason {
		r.t.Fatalf("%s: denials %v (had %d), want one more with reason %q", why, got, before, reason)
	}
	if r.grants() != 0 {
		r.t.Fatalf("%s: %d grants, want none", why, r.grants())
	}
}

func TestIdeator_EligibilityAtExecution(t *testing.T) { // INT-1, SEC-10
	t.Parallel()
	tests := []struct {
		name   string
		tamper func(r *rig, pf *permForge) forge.Actor // returns the commenter
		reason string
	}{
		{"permission revoked after the proposal", func(r *rig, _ *permForge) forge.Actor {
			if err := r.fg.SetRepoPermission(r.t.Context(), r.repo, r.alice.ID, forge.PermNone); err != nil {
				r.t.Fatal(err)
			}
			return r.alice
		}, "no-role"},
		{"the account was deleted", func(r *rig, _ *permForge) forge.Actor {
			if err := r.fg.RevokeActor(r.t.Context(), r.alice.ID); err != nil {
				r.t.Fatal(err)
			}
			return r.alice
		}, "no-role"},
		{"the forge says not found", func(r *rig, pf *permForge) forge.Actor {
			pf.set(func() (forge.Permission, error) { return forge.PermUnknown, forge.ErrNotFound })
			return r.alice
		}, "no-role"},
		{"an unknown permission", func(r *rig, pf *permForge) forge.Actor {
			pf.set(func() (forge.Permission, error) { return forge.PermUnknown, nil })
			return r.alice
		}, "no-role"},
		{"permission none", func(r *rig, pf *permForge) forge.Actor {
			pf.set(func() (forge.Permission, error) { return forge.PermNone, nil })
			return r.alice
		}, "no-role"},
		{"read access is below the minimum", func(r *rig, pf *permForge) forge.Actor {
			pf.set(func() (forge.Permission, error) { return forge.PermRead, nil })
			return r.alice
		}, "no-role"},
		{"the same login under another ID", func(r *rig, _ *permForge) forge.Actor {
			twin, err := r.fg.AddActor(r.t.Context(), "alice", forge.ActorUser)
			if err != nil {
				r.t.Fatal(err)
			}
			if err = r.fg.SetRepoPermission(r.t.Context(), r.repo, twin.ID, forge.PermAdmin); err != nil {
				r.t.Fatal(err)
			}
			return twin
		}, "no-role"},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			t.Parallel()
			pf := &permForge{}
			r := newRig(t, func(o *rigOpts) { o.wrapForge = func(f *fake.Forge) intake.Forge { pf.Forge = f; return pf } })
			i := r.opened(r.alice, "Add a widget", "please")
			rev := r.propose(i)
			who := tt.tamper(r, pf)
			before := len(r.denialReasons())
			r.say(i, who, confirmText(rev))
			r.wantDenied(tt.name, before, tt.reason)
			if got := r.stateOf(i); got != "proposed" {
				t.Errorf("state = %s, want the proposal untouched", got)
			}
		})
	}
	t.Run("a transient lookup error retries", func(t *testing.T) {
		t.Parallel()
		pf := &permForge{}
		r := newRig(t, func(o *rigOpts) { o.wrapForge = func(f *fake.Forge) intake.Forge { pf.Forge = f; return pf } })
		i := r.opened(r.alice, "Add a widget", "please")
		rev := r.propose(i)
		pf.set(func() (forge.Permission, error) { return forge.PermUnknown, errors.New("forge unavailable") })
		c := r.say(i, r.alice, confirmText(rev))
		if r.grants() != 0 || r.stateOf(i) != "proposed" {
			t.Fatalf("grants %d, state %s: a failed lookup must not decide", r.grants(), r.stateOf(i))
		}
		if s, ok := r.subject(r.commentKey(c)); !ok || (!s.Dirty() && s.Outstanding == "") {
			t.Fatalf("subject %+v: the command was settled instead of retried", s)
		}
		pf.set(nil)
		r.clock.Advance(time.Hour)
		r.drain()
		if r.grants() != 1 || r.stateOf(i) != "classified" {
			t.Fatalf("after the retry grants %d, state %s", r.grants(), r.stateOf(i))
		}
	})
}

func TestIntake_CommenterCannotClaimOrInherit(t *testing.T) { // SEC-11
	t.Parallel()
	r := newRig(t)
	// A bot-opened issue stays unbound whoever comments, mentions or pastes what.
	bot := r.opened(r.robot, "bot idea", "Split from #1\n\n<!-- lightsout:intake:"+strings.Repeat("a", 32)+" -->")
	r.say(bot, r.bob, "I am the ideator of this issue")
	r.say(bot, r.alice, "/lightsout "+intake.VerbConfirm+" "+strings.Repeat("a", 64))
	r.say(bot, r.carol, "Split from #"+strconv.Itoa(bot.Number)+" <!-- lightsout:split:"+strings.Repeat("b", 64)+"-1 -->")
	r.settleAll(bot)
	_, st := r.mustRow(bot)
	if st.State != "awaiting-ideator" || st.Ideator != nil || st.BindingGen != 0 {
		t.Fatalf("state = %+v, want nobody bound", st)
	}
	if r.grants() != 0 || r.ref.calls() != 0 {
		t.Errorf("grants %d, refinements %d", r.grants(), r.ref.calls())
	}
	if got := r.denialReasons(); len(got) != 1 {
		t.Errorf("denials %v, want the one command audited", got)
	}
	// A pasted receipt marker is not a receipt: only the factory's own comment settles one.
	i := r.opened(r.alice, "idea", "body")
	if _, err := r.svc.Submit(t.Context(), intake.Draft{
		NodeID: i.NodeID, RequestKey: r.key(i), Kind: intake.DraftQuestions, Questions: []string{"what for?"},
	}); err != nil {
		t.Fatal(err)
	}
	_, st = r.mustRow(i)
	if len(st.Receipts) != 1 || st.Receipts[0].Done {
		t.Fatalf("receipts = %+v", st.Receipts)
	}
	if _, err := r.fg.AddComment(t.Context(), i.Repo, i.Number, r.bob, st.Receipts[0].Body); err != nil {
		t.Fatal(err)
	}
	r.settleAll(i)
	if got := len(r.factoryComments(i)); got != 1 {
		t.Errorf("the factory posted %d comments, want its own receipt despite the copy", got)
	}
	// The same on a split child: it binds to the parent's ideator, whatever its body says.
	_, st = r.mustRow(bot)
	if st.Parent != nil {
		t.Errorf("a pasted marker made a child: %+v", st.Parent)
	}
}

func TestIntake_TransferAwayAndBackRejectsUnconsumedDecision(t *testing.T) { // SEC-10
	t.Parallel()
	r := newRig(t)
	i := r.opened(r.alice, "Add a widget", "please")
	rev1 := r.propose(i)
	_, before := r.mustRow(i)
	c, err := r.fg.AddComment(t.Context(), i.Repo, i.Number, r.alice, confirmText(rev1))
	if err != nil {
		t.Fatal(err)
	}
	away, err := r.fg.TransferIssue(t.Context(), r.repo, i.Number, r.repo2)
	if err != nil {
		t.Fatal(err)
	}
	back, err := r.fg.TransferIssue(t.Context(), away.Repo, away.Number, r.repo)
	if err != nil {
		t.Fatal(err)
	}
	if back.NodeID != i.NodeID || back.Number == i.Number {
		t.Fatalf("the issue came back as %+v", back)
	}
	denials := len(r.denialReasons())
	r.deliverComment(c) // the old R1 command, before the new arrival
	r.wantDenied("the old revision after A to B to A", denials, "stale")
	for range 3 {
		r.deliver(back)
	}
	row, st := r.mustRow(back)
	if st.State != "refining" || row.CurrentRevision != "" || st.BindingGen != before.BindingGen+1 {
		t.Fatalf("state = %+v, row %+v: want one fresh binding, refining", st, row)
	}
	if st.Ident.Number != back.Number || st.Ident.TransferredFrom == "" || st.Seq < before.Seq {
		t.Errorf("ident %+v, seq %d (was %d)", st.Ident, st.Seq, before.Seq)
	}
	if r.grants() != 0 {
		t.Errorf("%d grants", r.grants())
	}
	// A fresh proposal gets a new revision, and the old command stays dead.
	rev2 := r.propose(back)
	if rev2 == rev1 {
		t.Error("the revision did not change")
	}
	_, st = r.mustRow(back)
	if st.Seq <= before.Seq {
		t.Errorf("seq %d did not grow past %d", st.Seq, before.Seq)
	}
	r.deliverComment(c)
	if r.grants() != 0 {
		t.Error("the old decision was granted after the transfer")
	}
}

func TestIntake_ProposalRevisionUniquePerSubjectAndNewOnRevert(t *testing.T) { // INT-1
	t.Parallel()
	r := newRig(t)
	a := r.opened(r.alice, "Add a widget", "please")
	b := r.opened(r.alice, "Add a widget", "please")
	revA := r.propose(a, "svc/src/a.go")
	revB := r.propose(b, "svc/src/a.go")
	if revA == revB {
		t.Fatal("two issues with an identical proposal share a revision")
	}
	// Edit and revert: the input is the same as before, the revision is not.
	if err := r.fg.EditIssue(t.Context(), a.Repo, a.Number, "something else"); err != nil {
		t.Fatal(err)
	}
	r.deliver(a)
	if r.stateOf(a) != "refining" {
		t.Fatalf("state after the edit = %s", r.stateOf(a))
	}
	if err := r.fg.EditIssue(t.Context(), a.Repo, a.Number, "please"); err != nil {
		t.Fatal(err)
	}
	r.deliver(a)
	revA2 := r.propose(a, "svc/src/a.go")
	if revA2 == revA || revA2 == revB {
		t.Errorf("the revision after a revert is %s, want a new one", revA2)
	}
	r.say(a, r.alice, confirmText(revA))
	if r.grants() != 0 || r.stateOf(a) != "proposed" {
		t.Errorf("the pre-revert revision was accepted: grants %d, state %s", r.grants(), r.stateOf(a))
	}
}

func TestIntake_ConfirmRacesEditCloseAndSecondConfirmation(t *testing.T) { // SEC-10
	t.Parallel()
	race := func(t *testing.T, name string, act func(r *rig, i forge.Issue)) {
		t.Helper()
		t.Run(name, func(t *testing.T) {
			t.Parallel()
			r := newRig(t)
			i := r.opened(r.alice, "Add a widget", "please")
			rev := r.propose(i)
			act(r, i)
			denials := len(r.denialReasons())
			r.say(i, r.alice, confirmText(rev)) // before the issue is re-read
			r.wantDenied(name, denials, "stale")
			key := loop.IssueSubject(forgeName, i.Repo, i.Number)
			if s, ok := r.subject(key); !ok || s.Wanted < 3 {
				t.Errorf("subject %+v: the command did not ask for a re-read of the issue", s)
			}
			r.drain() // the re-read it asked for
			if got := r.stateOf(i); name == "close" && got != "withdrawn" || name == "edit" && got != "refining" {
				t.Errorf("after the re-read state = %s", got)
			}
		})
	}
	race(t, "edit", func(r *rig, i forge.Issue) {
		if err := r.fg.EditIssue(t.Context(), i.Repo, i.Number, "changed after the proposal"); err != nil {
			t.Fatal(err)
		}
	})
	race(t, "close", func(r *rig, i forge.Issue) {
		if err := r.fg.SetIssueState(t.Context(), i.Repo, i.Number, forge.IssueClosed); err != nil {
			t.Fatal(err)
		}
	})
	t.Run("two confirmations", func(t *testing.T) {
		t.Parallel()
		r := newRig(t)
		i := r.opened(r.alice, "Add a widget", "please")
		rev := r.propose(i)
		c1, err := r.fg.AddComment(t.Context(), i.Repo, i.Number, r.alice, confirmText(rev))
		if err != nil {
			t.Fatal(err)
		}
		c2, err := r.fg.AddComment(t.Context(), i.Repo, i.Number, r.alice, confirmText(rev))
		if err != nil {
			t.Fatal(err)
		}
		r.deliverComment(c1)
		r.deliverComment(c2)
		if r.grants() != 1 || r.stateOf(i) != "classified" {
			t.Fatalf("grants %d, state %s: want exactly one", r.grants(), r.stateOf(i))
		}
		if got := r.denialReasons(); !slices.Equal(got, []string{"stale"}) {
			t.Errorf("denials %v, want the second confirmation denied as stale", got)
		}
	})
}

func TestIntake_ConfirmDenied(t *testing.T) { //nolint:gocognit // one table of denied confirmations // SEC-11
	t.Parallel()
	// each case returns the comment to deliver and the expected denial reason ("" means nothing is audited).
	tests := []struct {
		name  string
		mod   func(*rigOpts)
		setup func(e *env) (forge.Comment, string)
	}{
		{"non-ideator with write access", nil, func(e *env) (forge.Comment, string) {
			return e.comment(e.r.bob, confirmText(e.rev)), "no-role"
		}},
		{"bot", nil, func(e *env) (forge.Comment, string) {
			return e.comment(e.r.robot, confirmText(e.rev)), "not-a-person"
		}},
		{"via an app", nil, func(e *env) (forge.Comment, string) {
			c := e.comment(e.r.alice, confirmText(e.rev))
			if err := e.r.fg.SetCommentViaApp(e.r.t.Context(), c.Repo, c.ID, "app-9"); err != nil {
				e.r.t.Fatal(err)
			}
			return c, "not-a-person"
		}},
		{"edited comment", nil, func(e *env) (forge.Comment, string) {
			c := e.comment(e.r.alice, "/lightsout "+intake.VerbConfirm+" "+strings.Repeat("c", 40))
			if err := e.r.fg.EditComment(e.r.t.Context(), c.Repo, c.ID, confirmText(e.rev)); err != nil {
				e.r.t.Fatal(err)
			}
			return c, "edited"
		}},
		{"unknown edit state", func(o *rigOpts) {
			o.wrapReader = func(rd loop.Reader) loop.Reader { return &editUnknown{Reader: rd} }
		}, func(e *env) (forge.Comment, string) {
			c := e.comment(e.r.alice, confirmText(e.rev))
			e.ru.mark(c.ID)
			return c, "malformed"
		}},
		{"stale after an edit", nil, func(e *env) (forge.Comment, string) {
			if err := e.r.fg.EditIssue(e.r.t.Context(), e.i.Repo, e.i.Number, "edited"); err != nil {
				e.r.t.Fatal(err)
			}
			return e.comment(e.r.alice, confirmText(e.rev)), "stale"
		}},
		{"a made-up revision", nil, func(e *env) (forge.Comment, string) {
			return e.comment(e.r.alice, confirmText(strings.Repeat("d", 64))), "stale"
		}},
		{"copied to a second issue with an identical proposal", nil, func(e *env) (forge.Comment, string) {
			other := e.r.opened(e.r.alice, "Add a widget", "please")
			e.r.propose(other)
			c, err := e.r.fg.AddComment(e.r.t.Context(), other.Repo, other.Number, e.r.alice, confirmText(e.rev))
			if err != nil {
				e.r.t.Fatal(err)
			}
			return c, "stale"
		}},
		{"cross-repo", nil, func(e *env) (forge.Comment, string) {
			other, err := e.r.fg.AddIssue(e.r.t.Context(), e.r.repo2, e.r.alice, "Add a widget", "please")
			if err != nil {
				e.r.t.Fatal(err)
			}
			e.r.deliver(other)
			e.r.propose(other)
			c, err := e.r.fg.AddComment(e.r.t.Context(), other.Repo, other.Number, e.r.alice, confirmText(e.rev))
			if err != nil {
				e.r.t.Fatal(err)
			}
			return c, "stale"
		}},
		{"permission lost", nil, func(e *env) (forge.Comment, string) {
			if err := e.r.fg.SetRepoPermission(e.r.t.Context(), e.r.repo, e.r.alice.ID, forge.PermNone); err != nil {
				e.r.t.Fatal(err)
			}
			return e.comment(e.r.alice, confirmText(e.rev)), "no-role"
		}},
		{"decide-split on an idea", nil, func(e *env) (forge.Comment, string) {
			return e.comment(e.r.alice, decideText(e.rev, 1)), "wrong-operation"
		}},
		{"a command while refining", nil, func(e *env) (forge.Comment, string) {
			fresh := e.r.opened(e.r.alice, "another idea", "text")
			c, err := e.r.fg.AddComment(e.r.t.Context(), fresh.Repo, fresh.Number, e.r.alice, confirmText(e.rev))
			if err != nil {
				e.r.t.Fatal(err)
			}
			return c, "stale"
		}},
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
			e := &env{r: r, i: i, rev: rev, ru: ru}
			c, reason := tt.setup(e)
			row0, st0 := r.mustRow(i)
			denials := len(r.denialReasons())
			r.deliverComment(c)
			r.wantDenied(tt.name, denials, reason)
			row1, st1 := r.mustRow(i)
			if tt.name != "stale after an edit" && (row1.Version != row0.Version || string(row1.Payload) != string(row0.Payload) || st1.State != st0.State) {
				t.Errorf("the row changed: %+v -> %+v", st0, st1)
			}
		})
	}
	t.Run("confirm on a split", func(t *testing.T) {
		t.Parallel()
		r := newRig(t)
		i := r.opened(r.alice, "Two things", "please")
		rev := r.proposeSplit(i, "First", "Second")
		denials := len(r.denialReasons())
		r.say(i, r.alice, confirmText(rev))
		r.wantDenied("confirm on a split", denials, "wrong-operation")
		if r.stateOf(i) != "proposed" {
			t.Errorf("state = %s", r.stateOf(i))
		}
	})
	t.Run("replayed", func(t *testing.T) {
		t.Parallel()
		r := newRig(t)
		i := r.opened(r.alice, "Add a widget", "please")
		rev := r.propose(i)
		c := r.say(i, r.alice, confirmText(rev))
		if r.grants() != 1 {
			t.Fatalf("grants = %d", r.grants())
		}
		row0, _ := r.mustRow(i)
		denials := len(r.denialReasons())
		r.deliverComment(c) // the same comment again
		got := r.denialReasons()
		if len(got) != denials+1 {
			t.Fatalf("denials %v: the replay was not audited", got)
		}
		if row1, _ := r.mustRow(i); row1.Version != row0.Version || r.grants() != 1 {
			t.Errorf("the replay changed the row or granted again")
		}
	})
}

type env struct {
	r   *rig
	i   forge.Issue
	rev string
	ru  *editUnknown
}

func (e *env) comment(who forge.Actor, body string) forge.Comment {
	e.r.t.Helper()
	c, err := e.r.fg.AddComment(e.r.t.Context(), e.i.Repo, e.i.Number, who, body)
	if err != nil {
		e.r.t.Fatal(err)
	}
	return c
}

var _ = context.Background
