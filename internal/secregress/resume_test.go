// Copyright 2026 The Lightsout Authors
// SPDX-License-Identifier: Apache-2.0

package secregress_test

import (
	"testing"

	"github.com/elliott-davis/lightsout/internal/authz"
	"github.com/elliott-davis/lightsout/internal/forge"
)

// Only a current admin who names the current halt revision resumes the installation, and nothing short of that
// changes the halted state (SEC-11, SEC-6, SEC-10).
func TestSEC11_UnauthorizedResumeIsDenied(t *testing.T) { // SEC-11, SEC-6, SEC-10
	t.Parallel()
	forEachStore(t, func(t *testing.T, mk storeMaker) {
		t.Helper()
		// halted is a plane that adminA halted: generation 1, one grant.
		halted := func(t *testing.T) *plane {
			t.Helper()
			p := newPlane(t, mk)
			p.command(p.adminA, "halt", p.mustRevision(0))
			p.wantHalt(true, 1)
			p.wantGrants(1)
			return p
		}
		for _, tt := range []struct {
			name     string
			prep     func(p *plane)
			author   func(p *plane) forge.Actor
			revision func(p *plane) string
			reason   authz.Reason
		}{
			{
				name: "writer who is not an admin", author: func(p *plane) forge.Actor { return p.dave },
				revision: func(p *plane) string { return p.mustRevision(1) }, reason: authz.ReasonNoRole,
			},
			{
				name: "bot", author: func(p *plane) forge.Actor { return p.bot },
				revision: func(p *plane) string { return p.mustRevision(1) }, reason: authz.ReasonNotAPerson,
			},
			{
				name:     "admin removed by the next install revision",
				prep:     func(p *plane) { p.src.set(p.config(installRev2, p.adminA), nil) },
				author:   func(p *plane) forge.Actor { return p.adminB },
				revision: func(p *plane) string { return p.mustRevision(1) }, reason: authz.ReasonNoRole,
			},
			{
				name: "revision of the state before the halt", author: func(p *plane) forge.Actor { return p.adminB },
				revision: func(p *plane) string { return p.mustRevision(0) }, reason: authz.ReasonStale,
			},
		} {
			t.Run(tt.name, func(t *testing.T) {
				t.Parallel()
				p := halted(t)
				if tt.prep != nil {
					tt.prep(p)
				}
				before := len(p.denials())
				c := p.command(tt.author(p), "resume", tt.revision(p))
				p.wantDenial(before, c, tt.reason)
				p.wantHalt(true, 1)
				p.wantGrants(1)
			})
		}

		// A current admin's resume of the current revision acts only on the control issue. Anywhere else it is not
		// executed: the halted state, its generation and the decision chain stay as they were.
		for _, tt := range []struct {
			name string
			// at posts the command and returns the comment.
			at func(p *plane) forge.Comment
			// reason is the denial the command leaves, or empty when it is not executed without a denial.
			reason authz.Reason
		}{
			{
				name: "ordinary issue of the ops repository",
				at: func(p *plane) forge.Comment {
					is, err := p.fg.AddIssue(p.t.Context(), p.opsRepo, p.nobody, "chatter", "not the control issue")
					if err != nil {
						p.t.Fatal(err)
					}
					return p.commandAt(p.adminB, p.opsRepo, is.Number, "resume", p.mustRevision(1), p.opsRepo)
				},
				reason: authz.ReasonWrongPlace,
			},
			{
				name: "issue of the app repository",
				at: func(p *plane) forge.Comment {
					is, err := p.fg.AddIssue(p.t.Context(), p.appRepo, p.nobody, "chatter", "an app issue")
					if err != nil {
						p.t.Fatal(err)
					}
					return p.commandAt(p.adminB, p.appRepo, is.Number, "resume", p.mustRevision(1), p.appRepo)
				},
				reason: authz.ReasonWrongPlace,
			},
			{
				name: "pull request",
				at: func(p *plane) forge.Comment {
					pr := p.addPR(p.carol, svcFiles)
					return p.commandAt(p.adminB, p.appRepo, pr.Number, "resume", p.mustRevision(1), p.appRepo)
				},
				reason: authz.ReasonWrongPlace,
			},
			{
				// The delivery's hint names another repository than the control issue's: the comment is not found
				// there, so nothing acts and nothing is audited (the hint cases of the approval tests pin the same).
				name: "control issue delivered with a hint naming another repository",
				at: func(p *plane) forge.Comment {
					return p.commandAt(p.adminB, p.opsRepo, p.ctl.Number, "resume", p.mustRevision(1), p.otherRepo)
				},
			},
		} {
			t.Run("not on the control issue: "+tt.name, func(t *testing.T) {
				t.Parallel()
				p := halted(t)
				before := len(p.denials())
				c := tt.at(p)
				if tt.reason != "" {
					p.wantDenial(before, c, tt.reason)
				} else if n := len(p.denials()); n != before {
					t.Errorf("%d new denials for a command that was not found, want none", n-before)
				}
				p.wantHalt(true, 1)
				p.wantGrants(1)
			})
		}

		// A resume that was granted for one halt cannot be replayed into the next one.
		t.Run("granted resume replayed into a later halt", func(t *testing.T) {
			t.Parallel()
			p := halted(t)
			first := p.command(p.adminB, "resume", p.mustRevision(1))
			p.wantHalt(false, 2)
			p.command(p.adminA, "halt", p.mustRevision(2))
			p.wantHalt(true, 3)
			grants, before := len(p.grants()), len(p.denials())
			p.deliver("redelivery", first)
			p.drain()
			// A granted halt or resume always advances the generation, so a replayed resume is always stale before it
			// could be a replay. This tests staleness; the replay control is isolated in the approval tests.
			es := p.denials()
			if len(es) != before+1 {
				t.Fatalf("denials = %d entries, want %d (one new)", len(es), before+1)
			}
			if got := es[len(es)-1].Attrs["denial_reason"]; got != string(authz.ReasonStale) {
				t.Errorf("denial reason = %q, want %q", got, authz.ReasonStale)
			}
			p.wantHalt(true, 3)
			p.wantGrants(grants)
		})
	})
}
