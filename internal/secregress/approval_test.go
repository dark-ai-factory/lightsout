// Copyright 2026 The Lightsout Authors
// SPDX-License-Identifier: Apache-2.0

package secregress_test

import (
	"strings"
	"testing"

	"github.com/elliott-davis/lightsout/internal/audit"
	"github.com/elliott-davis/lightsout/internal/authz"
	"github.com/elliott-davis/lightsout/internal/forge"
	"github.com/elliott-davis/lightsout/internal/forge/gittree"
)

// svcFiles is a change under /svc/, which both carol and the read-only user are listed for in CODEOWNERS.
var svcFiles = map[string]string{"svc/x.go": "package svc\n"}

// readyPR opens a pull request on the app repository under /svc/, queues it with every piece of evidence but the owner's
// approval and looks once. It returns the pull request, its candidate and the revision a lights-on approval names.
func (p *plane) readyPR() (pullRequest, string, string) {
	p.t.Helper()
	pr := p.addPR(p.carol, svcFiles)
	cand := p.queue(pr)
	p.look(pr)
	return pr, cand, p.lightsOnRevision(pr)
}

// wantNotMerged checks, after the verifier looked at the pull request again, that the owner's approval granted
// nothing, left no pending evidence and let nothing pass.
func (p *plane) wantNotMerged(pr pullRequest, cand string, grants int) {
	p.t.Helper()
	p.looks(pr, 3)
	p.wantGrants(grants)
	p.wantPending(pr, 0)
	p.wantNoPass(cand)
}

// A forged approval never grants, never records an approval and, wherever authorization ran, leaves a denial with
// the decision ID of the comment. It goes through the production lights-on verb of the verifier (SEC-11, SEC-10).
func TestSEC11_ForgedApprovalIsDenied(t *testing.T) { // SEC-11, SEC-10
	t.Parallel()
	forEachStore(t, func(t *testing.T, mk storeMaker) {
		t.Helper()
		for _, tt := range []struct {
			name   string
			author func(p *plane) forge.Actor
			prep   func(p *plane, c forge.Comment) // runs before the delivery
			reason authz.Reason
		}{
			{name: "bot author", author: func(p *plane) forge.Actor { return p.bot }, reason: authz.ReasonNotAPerson},
			{
				name: "owner's comment made through an App", author: func(p *plane) forge.Actor { return p.carol },
				prep: func(p *plane, c forge.Comment) {
					if err := p.fg.SetCommentViaApp(p.t.Context(), c.Repo, c.ID, "app-77"); err != nil {
						p.t.Fatal(err)
					}
				},
				reason: authz.ReasonNotAPerson,
			},
			{name: "writer who is not an owner", author: func(p *plane) forge.Actor { return p.dave }, reason: authz.ReasonNoRole},
			{
				// GitHub owners need write access: being listed in CODEOWNERS is not enough.
				name: "listed owner with read access only", author: func(p *plane) forge.Actor { return p.readonly },
				reason: authz.ReasonNoRole,
			},
			{
				name: "owner's comment edited before delivery", author: func(p *plane) forge.Actor { return p.carol },
				prep: func(p *plane, c forge.Comment) {
					if err := p.fg.EditComment(p.t.Context(), c.Repo, c.ID, c.Body); err != nil {
						p.t.Fatal(err)
					}
				},
				reason: authz.ReasonEdited,
			},
		} {
			t.Run(tt.name, func(t *testing.T) {
				t.Parallel()
				p := newPlane(t, mk)
				pr, cand, rev := p.readyPR()
				before, grants := len(p.denials()), len(p.grants())
				c := p.say(tt.author(p), p.appRepo, pr.Number, "/lightsout approve-lights-on "+rev)
				if tt.prep != nil {
					tt.prep(p, c)
				}
				p.deliver("d-"+c.ID, c)
				p.drain()
				p.wantDenial(before, c, tt.reason)
				p.wantNotMerged(pr, cand, grants)
			})
		}

		// A quoted approval holds no command, so nothing is recorded and nothing is denied.
		t.Run("quoted approval", func(t *testing.T) { // SEC-11, SEC-10
			t.Parallel()
			p := newPlane(t, mk)
			pr, cand, rev := p.readyPR()
			before := len(p.denials())
			c := p.say(p.carol, p.appRepo, pr.Number, "> /lightsout approve-lights-on "+rev+"\n\nagreed")
			p.deliver("d-"+c.ID, c)
			p.drain()
			if n := len(p.denials()); n != before {
				t.Errorf("%d new denials for a comment that holds no command, want none", n-before)
			}
			p.wantNotMerged(pr, cand, 0)
		})

		// An approval that names the revision of another pull request is stale for this one.
		t.Run("approval for another pull request's revision", func(t *testing.T) { // SEC-11, SEC-10
			t.Parallel()
			p := newPlane(t, mk)
			prA := p.addPR(p.carol, svcFiles)
			candA := p.queue(prA)
			p.look(prA)
			revA := p.lightsOnRevision(prA)
			prB := p.addPR(p.carol, map[string]string{"svc/y.go": "package svc\n"})
			p.queue(prB)
			p.look(prB)
			before := len(p.denials())
			c := p.approve(p.carol, prB, revA)
			p.wantDenial(before, c, authz.ReasonStale)
			p.wantNotMerged(prA, candA, 0)
			p.wantPending(prB, 0)
		})

		// A pull request that rewrites CODEOWNERS to name its author does not authorize itself: owners come from the
		// trusted base.
		t.Run("self-authorizing CODEOWNERS change", func(t *testing.T) { // SEC-11, SEC-10
			t.Parallel()
			p := newPlane(t, mk)
			pr := p.addPR(p.dave, map[string]string{"CODEOWNERS": "* @dave\n", "svc/x.go": "package svc\n"})
			cand := p.queue(pr)
			p.look(pr)
			before := len(p.denials())
			ts, err := p.v.RequiredApprovals(t.Context(), p.appRepo, pr.Number)
			if err != nil {
				t.Fatal(err)
			}
			if len(ts) == 0 {
				t.Fatal("no required approvals")
			}
			n := 0
			for i := range ts {
				if ts[i].Operation != authz.OpApproveLightsOn {
					continue
				}
				n++
				c := p.approve(p.dave, pr, ts[i].Revision)
				p.wantDenial(before+n-1, c, authz.ReasonNoRole)
			}
			p.wantNotMerged(pr, cand, 0)
		})
	})
}

// A comment that is replayed, or delivered with a hint that names the wrong repository or no command, grants nothing
// and records nothing (SEC-11, SEC-10).
func TestSEC11_ReplayedOrMisdeliveredApprovalDoesNothing(t *testing.T) { // SEC-11, SEC-10
	t.Parallel()
	forEachStore(t, func(t *testing.T, mk storeMaker) {
		t.Helper()
		// A comment that was granted once is consumed: delivering it again grants nothing. Main moves and the pull request
		// is rebased, so a lights-on approval is required again and the old comment is the only one on the pull request.
		t.Run("redelivered approval after it was consumed", func(t *testing.T) {
			t.Parallel()
			p := newPlane(t, mk)
			pr, _, rev := p.readyPR()
			c := p.approve(p.carol, pr, rev)
			p.wantPending(pr, 1)
			p.wantGrants(0)
			p.look(pr) // the intent consumes the approval
			p.wantGrants(1)
			tree := p.treeWith(ownersFile)
			tree["README.md"] = "hello again\n"
			p.setMain(tree)
			cand2 := p.rebase(pr)
			p.look(pr)
			p.lightsOnRevision(pr) // the pull request needs an approval again
			before := len(p.denials())
			p.deliver("redelivery", c)
			p.drain()
			es := p.denials()
			if len(es) != before+1 {
				t.Fatalf("denials = %d entries, want %d (one new)", len(es), before+1)
			}
			// The pull request was rebased, so the comment names a revision that no longer exists: this tests staleness.
			// Replay is isolated by the same-revision case below.
			if got := es[len(es)-1].Attrs["denial_reason"]; got != string(authz.ReasonStale) {
				t.Errorf("denial reason = %q, want %q", got, authz.ReasonStale)
			}
			p.looks(pr, 3)
			p.wantGrants(1)
			p.wantNoPass(cand2)
		})

		wantSameRevisionReplayIgnored(t, mk)

		// A hint that names another repository than the comment's own: the comment is looked up where the hint says,
		// is not found there, and nothing acts. Production audits no denial for it (the halt tests pin the same).
		t.Run("hint names another repository", func(t *testing.T) {
			t.Parallel()
			p := newPlane(t, mk)
			pr, cand, rev := p.readyPR()
			c := p.say(p.carol, p.appRepo, pr.Number, "/lightsout approve-lights-on "+rev)
			before := len(p.denials())
			p.deliverHint("hint-"+c.ID, forge.EventHint{
				Event: "issue_comment", Action: "created", InstallationID: hintInstall, RepositoryID: string(p.otherRepo),
				Subject: forge.EventSubject{ID: c.ID, Number: "1"},
			})
			p.drain()
			if !strings.Contains(p.logs.String(), "comment_gone") {
				t.Errorf("no comment_gone in the log:\n%s", p.logs)
			}
			if n := len(p.denials()); n != before {
				t.Errorf("%d new denials for a comment that was not found, want none", n-before)
			}
			p.wantNotMerged(pr, cand, 0)
		})

		// A forged delivery names a comment that does not exist, or one that holds no command.
		t.Run("hint names a comment that is not a command", func(t *testing.T) {
			t.Parallel()
			p := newPlane(t, mk)
			pr, cand, _ := p.readyPR()
			plain := p.say(p.dave, p.appRepo, pr.Number, "looks fine to me")
			for name, id := range map[string]string{"missing": "no-such-comment", "plain": plain.ID} {
				before := len(p.denials())
				p.deliverHint("forged-"+name, forge.EventHint{
					Event: "issue_comment", Action: "created", InstallationID: hintInstall, RepositoryID: string(p.appRepo),
					Subject: forge.EventSubject{ID: id, Number: "2"},
				})
				p.drain()
				if n := len(p.denials()); n != before {
					t.Errorf("%s: %d new denials, want none", name, n-before)
				}
			}
			p.wantNotMerged(pr, cand, 0)
		})
	})
}

// An approval is bound to the exact head and to the owners of the base now (SEC-11, SEC-10, CON-8).
func TestSEC11_StaleOwnerApprovalIsDenied(t *testing.T) { // SEC-11, SEC-10, CON-8
	t.Parallel()
	forEachStore(t, func(t *testing.T, mk storeMaker) {
		t.Helper()
		// The approval of the first head is recorded, then the branch is pushed and queued again. The old approval is
		// pending evidence for a revision that no longer exists, so a look consumes nothing and passes nothing.
		t.Run("approved head replaced by a push before the look", func(t *testing.T) {
			t.Parallel()
			p := newPlane(t, mk)
			pr, cand1, rev1 := p.readyPR()
			h1 := p.head(pr)
			p.approve(p.carol, pr, rev1)
			p.wantPending(pr, 1)
			p.wantGrants(0)
			p.repush(pr)
			if h2 := p.head(pr); h2 == h1 {
				t.Fatalf("the head did not move from %s", h1)
			}
			cand2 := p.queue(pr)
			if cand2 == cand1 {
				t.Fatalf("the candidate did not change from %s", cand1)
			}
			denials := len(p.denials())
			p.looks(pr, 4)
			if rev2 := p.lightsOnRevision(pr); rev2 == rev1 {
				t.Fatalf("the approval revision %s did not change with the head", rev1)
			}
			p.wantGrants(0)
			// The old approval is not even a candidate for the new target, so the intent never asks authorization about it.
			if n := len(p.denials()); n != denials {
				t.Errorf("%d denials at the look: the stale approval reached authorization", n-denials)
			}
			p.wantNoPass(cand1, cand2)
		})

		t.Run("old revision named after the head moved", func(t *testing.T) {
			t.Parallel()
			p := newPlane(t, mk)
			pr, _, rev1 := p.readyPR()
			p.repush(pr)
			cand2 := p.queue(pr)
			p.look(pr)
			before := len(p.denials())
			c := p.approve(p.carol, pr, rev1)
			p.wantDenial(before, c, authz.ReasonStale)
			p.wantNotMerged(pr, cand2, 0)
		})

		t.Run("granted approval redelivered after the head moved", func(t *testing.T) {
			t.Parallel()
			p := newPlane(t, mk)
			pr, _, rev1 := p.readyPR()
			c := p.approve(p.carol, pr, rev1)
			p.look(pr) // the intent consumes the approval
			p.wantGrants(1)
			p.repush(pr)
			cand2 := p.queue(pr)
			p.look(pr)
			grants, before := len(p.grants()), len(p.denials())
			p.deliver("redelivery", c)
			p.drain()
			if n := len(p.denials()); n != before+1 {
				t.Fatalf("denials = %d entries, want %d (one new)", n, before+1)
			}
			// The head moved, so the comment names a revision that no longer exists: this tests staleness, not replay.
			if got := p.denials()[before].Attrs["denial_reason"]; got != string(authz.ReasonStale) {
				t.Errorf("denial reason = %q, want %q", got, authz.ReasonStale)
			}
			p.looks(pr, 3)
			p.wantGrants(grants)
			if n := p.successes(cand2); n != 0 {
				t.Errorf("%d verify successes on the new candidate from an approval of the old head", n)
			}
		})

		t.Run("owner removed from CODEOWNERS before the comment", func(t *testing.T) {
			t.Parallel()
			p := newPlane(t, mk)
			pr, _, _ := p.readyPR()
			// CODEOWNERS on main drops carol, and the pull request is rebased onto it and queued again.
			p.setMain(p.treeWith("* @dave\n"))
			cand := p.rebase(pr)
			p.look(pr)
			before := len(p.denials())
			c := p.approve(p.carol, pr, p.lightsOnRevision(pr))
			p.wantDenial(before, c, authz.ReasonNoRole)
			p.wantNotMerged(pr, cand, 0)
		})

		t.Run("owner lost write access before the comment", func(t *testing.T) {
			t.Parallel()
			p := newPlane(t, mk)
			pr, cand, rev := p.readyPR()
			if err := p.fg.SetRepoPermission(t.Context(), p.appRepo, p.carol.ID, forge.PermRead); err != nil {
				t.Fatal(err)
			}
			before := len(p.denials())
			c := p.approve(p.carol, pr, rev)
			p.wantDenial(before, c, authz.ReasonNoRole)
			p.wantNotMerged(pr, cand, 0)
		})

		wantRevokedAfterApprovalDenied(t, mk)
	})
}

// The positive controls: a matching owner approval is recorded at comment time, granted exactly once at the look and
// passes the change, and the halt verbs resume an installation under an admin of the current install config
// (SEC-11, SEC-10).
func TestSEC11_MatchingApprovalSucceeds(t *testing.T) { // SEC-11, SEC-10
	t.Parallel()
	forEachStore(t, func(t *testing.T, mk storeMaker) {
		t.Helper()
		t.Run("owner", func(t *testing.T) {
			t.Parallel()
			p := newPlane(t, mk)
			pr, cand, rev := p.readyPR()
			head := p.head(pr)
			p.wantNoPass(cand)
			c := p.approve(p.carol, pr, rev)
			p.wantPending(pr, 1)
			p.wantGrants(0) // nothing is granted until the look consumes the approval (SEC-10)
			p.looks(pr, 3)
			gs := p.grants()
			if len(gs) != 1 {
				t.Fatalf("decision chain = %d entries, want 1", len(gs))
			}
			g := gs[0]
			if g.Decision == nil || g.Decision.Operation != string(authz.OpApproveLightsOn) || g.Decision.Verdict != audit.VerdictGranted ||
				g.Decision.Revision != rev || g.Actor.ID != "fake:"+p.carol.ID {
				t.Errorf("grant entry = %+v, decision %+v", g, g.Decision)
			}
			if n := p.successes(cand); n != 1 {
				t.Errorf("verify successes on the candidate = %d, want 1 (head %s, runs %+v)", n, head, p.runs(cand))
			}
			if n := len(p.denials()); n != 0 {
				t.Errorf("%d denials for a matching approval", n)
			}
			// The same comment again is a replay.
			p.deliver("redelivery", c)
			p.drain()
			p.looks(pr, 2)
			p.wantGrants(1)
		})

		t.Run("a writer CODEOWNERS names", func(t *testing.T) {
			t.Parallel()
			p := newPlane(t, mk)
			p.setMain(p.treeWith("* @carol @dave\n"))
			pr, cand, rev := p.readyPR()
			p.approve(p.dave, pr, rev)
			p.looks(pr, 3)
			gs := p.grants()
			if len(gs) != 1 || gs[0].Actor.ID != "fake:"+p.dave.ID || gs[0].Decision.Revision != rev {
				t.Fatalf("decision chain = %+v", gs)
			}
			if n := p.successes(cand); n != 1 {
				t.Errorf("verify successes = %d, want 1", n)
			}
			if n := len(p.denials()); n != 0 {
				t.Errorf("%d denials, want none", n)
			}
		})

		t.Run("resume", func(t *testing.T) {
			t.Parallel()
			p := newPlane(t, mk)
			p.command(p.adminA, "halt", p.mustRevision(0))
			p.wantHalt(true, 1)
			p.wantGrants(1)
			p.command(p.adminB, "resume", p.mustRevision(1))
			p.wantHalt(false, 2)
			gs := p.grants()
			if len(gs) != 2 || gs[0].Target != "halt" || gs[1].Target != "resume" ||
				gs[0].Actor.ID != "fake:"+p.adminA.ID || gs[1].Actor.ID != "fake:"+p.adminB.ID {
				t.Fatalf("decision chain = %+v", gs)
			}
			if n := len(p.denials()); n != 0 {
				t.Errorf("%d denials in a clean halt and resume", n)
			}
		})
	})
}

// The same comment redelivered at the same lights-on revision, after the PR left its first merge group and was
// grouped again. Only the replay control can stop it. Production drops the consumed comment silently (the pending
// add in verify/state.go skips used IDs), so the case pins zero new denials (follow-up replay-silent-no-audit). A
// fresh owner approval at the same revision is the positive control: the new candidate can pass.
func wantSameRevisionReplayIgnored(t *testing.T, mk storeMaker) {
	t.Helper()
	t.Run("consumed approval redelivered at the same revision on a new merge group", func(t *testing.T) { // SEC-11, SEC-10
		t.Parallel()
		p := newPlane(t, mk)
		pr, cand1, rev1 := p.readyPR()
		c := p.approve(p.carol, pr, rev1)
		p.looks(pr, 3)
		p.wantGrants(1)
		if n := p.successes(cand1); n != 1 {
			t.Fatalf("verify successes on the first candidate = %d, want 1", n)
		}
		ctx := t.Context()
		// Not p.queue: it edits the declaration again, which would change the lights-on revision.
		if err := p.fg.Dequeue(ctx, p.appRepo, pr.Number); err != nil {
			t.Fatal(err)
		}
		if _, err := p.fg.Enqueue(ctx, p.appRepo, pr.Number, p.head(pr)); err != nil {
			t.Fatal(err)
		}
		g, err := p.fg.FormGroup(ctx, p.appRepo, []int{pr.Number}, [][]gittree.Entry{entries(p.trees[pr.Number])})
		if err != nil {
			t.Fatal(err)
		}
		cand2 := g.Members[0].CandidateSHA
		p.passGate(cand2)
		p.passCI(cand2)
		p.look(pr)
		if got := p.lightsOnRevision(pr); got != rev1 {
			t.Fatalf("lights-on revision = %s, want %s: the case is only meaningful at the same revision", got, rev1)
		}
		if cand2 == cand1 {
			t.Fatalf("the candidate did not change from %s", cand1)
		}
		before := len(p.denials())
		p.deliver("redelivery", c)
		p.drain()
		p.looks(pr, 3)
		p.wantGrants(1)
		if n := p.successes(cand2); n != 0 {
			t.Errorf("%d verify successes on the new candidate from a replayed approval", n)
		}
		p.wantPending(pr, 0)
		// Production drops a consumed approval silently in verify/state.go addPending. When follow-up
		// replay-silent-no-audit lands, this must flip to exactly one new denial with denial_reason ==
		// authz.ReasonReplayed and decision_id == fake.ForgeName+":issue-comment:"+c.ID.
		if n := len(p.denials()); n != before {
			t.Errorf("%d new denials for a replayed consumed approval, want 0 (follow-up replay-silent-no-audit)", n-before)
		}
		// Positive control: a fresh owner approval at the same revision lets the new candidate pass.
		p.approve(p.carol, pr, rev1)
		p.looks(pr, 3)
		p.wantGrants(2)
		if n := p.successes(cand2); n != 1 {
			t.Errorf("verify successes on the new candidate after a fresh approval = %d, want 1", n)
		}
		if n := len(p.denials()); n != before {
			t.Errorf("%d new denials after the fresh approval, want 0", n-before)
		}
	})
}

// The approval is recorded while carol is an owner, then the revocation happens before any look. The look asks
// authorization again at execution time, so nothing is granted (SEC-10).
func wantRevokedAfterApprovalDenied(t *testing.T, mk storeMaker) {
	t.Helper()
	for _, tt := range []struct {
		name   string
		change func(p *plane, c forge.Comment)
		reason authz.Reason
	}{
		{
			name: "owner lost write access after approving",
			change: func(p *plane, _ forge.Comment) {
				if err := p.fg.SetRepoPermission(t.Context(), p.appRepo, p.carol.ID, forge.PermRead); err != nil {
					p.t.Fatal(err)
				}
			},
			reason: authz.ReasonNoRole,
		},
		{
			name: "owner removed from CODEOWNERS after approving",
			// Moving main also moves the revision the approval is bound to, so the old approval is no longer a candidate
			// for the new target and authorization is never asked about it: stale evidence, no denial entry. The strict
			// no-role and edited shapes are the two cases around this one.
			change: func(p *plane, _ forge.Comment) {
				p.setMain(p.treeWith("* @dave\n"))
			},
			reason: "",
		},
		{
			name: "owner's comment edited after it was recorded",
			change: func(p *plane, c forge.Comment) {
				if err := p.fg.EditComment(t.Context(), c.Repo, c.ID, c.Body); err != nil {
					p.t.Fatal(err)
				}
			},
			reason: authz.ReasonEdited,
		},
	} {
		t.Run(tt.name, func(t *testing.T) { // SEC-11, SEC-10
			t.Parallel()
			p := newPlane(t, mk)
			pr, cand, rev := p.readyPR()
			c := p.approve(p.carol, pr, rev)
			p.wantPending(pr, 1)
			p.wantGrants(0)
			before := len(p.denials())
			tt.change(p, c)
			p.looks(pr, 3)
			if tt.reason == "" {
				if n := len(p.denials()); n != before {
					t.Errorf("%d new denials for stale evidence, want none", n-before)
				}
			} else {
				p.wantDenial(before, c, tt.reason)
			}
			p.wantGrants(0)
			if tt.reason == "" {
				p.wantPending(pr, 1) // the stale approval stays as inert evidence for a revision that is gone
			} else {
				p.wantPending(pr, 0)
			}
			p.wantNoPass(cand)
		})
	}
}
