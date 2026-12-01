// Copyright 2026 The Lightsout Authors
// SPDX-License-Identifier: Apache-2.0

package acceptance_test

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"log/slog"
	"os"
	"regexp"
	"slices"
	"strconv"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/elliott-davis/lightsout/internal/acceptance"
	"github.com/elliott-davis/lightsout/internal/audit"
	"github.com/elliott-davis/lightsout/internal/authz"
	"github.com/elliott-davis/lightsout/internal/forge"
	"github.com/elliott-davis/lightsout/internal/forge/fake"
	"github.com/elliott-davis/lightsout/internal/holdout"
	"github.com/elliott-davis/lightsout/internal/install"
	"github.com/elliott-davis/lightsout/internal/intake"
	"github.com/elliott-davis/lightsout/internal/loop"
	"github.com/elliott-davis/lightsout/internal/store"
)

const (
	clearInstallID = "inst-1" // the install fixture's own ID
	clearInstallR1 = "1111111111111111111111111111111111111111"
	clearInstallR2 = "2222222222222222222222222222222222222222"
)

// installSrc is a switchable acceptance.InstallSource.
type installSrc struct {
	mu  sync.Mutex
	cfg *install.Config
	err error
}

func (s *installSrc) Current(context.Context) (*install.Config, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.cfg, s.err
}

func (s *installSrc) set(cfg *install.Config, err error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.cfg, s.err = cfg, err
}

// clearConfig is the install fixture with the fake forge and the given admins.
func clearConfig(t *testing.T, revision, installID string, admins ...string) *install.Config {
	t.Helper()
	return clearConfigExpiry(t, revision, installID, "expiry: { halt: 3600 }", admins...)
}

// clearConfigExpiry is clearConfig with the install fixture's decision expiry replaced by expiry.
func clearConfigExpiry(t *testing.T, revision, installID, expiry string, admins ...string) *install.Config {
	t.Helper()
	data, err := os.ReadFile("../install/testdata/valid.yaml")
	if err != nil {
		t.Fatal(err)
	}
	doc := string(data)
	var list strings.Builder
	for _, a := range admins {
		list.WriteString("  - { forge: fake, id: \"" + a + "\" }\n")
	}
	for _, rp := range [][2]string{
		{"installation: { id: \"inst-1\", forge: github }", "installation: { id: \"" + installID + "\", forge: fake }"},
		{"members: [{ forge: github, id: \"111\" }, { forge: github, id: \"222\" }]", "members: [{ forge: fake, id: \"111\" }, { forge: fake, id: \"222\" }]"},
		{"admins:\n  - { forge: github, id: \"12345\" }\n", "admins:\n" + list.String()},
		{"github:team:9876", "fake:team:9876"},
		{"expiry: { halt: 3600 }", expiry},
	} {
		if strings.Count(doc, rp[0]) != 1 {
			t.Fatalf("the install fixture changed: %q occurs %d times", rp[0], strings.Count(doc, rp[0]))
		}
		doc = strings.Replace(doc, rp[0], rp[1], 1)
	}
	cfg, err := install.Parse([]byte(doc))
	if err != nil {
		t.Fatalf("parse install fixture: %v", err)
	}
	if cfg, err = cfg.WithRevision(revision); err != nil {
		t.Fatal(err)
	}
	return cfg
}

// clearRig is a rig with the operator's clear wired.
type clearRig struct {
	*rig
	admin, member, bot forge.Actor
	src                *installSrc
	clearer            *acceptance.Clearer
}

func newClearRig(t *testing.T, r *rig) *clearRig {
	t.Helper()
	ctx := t.Context()
	c := &clearRig{rig: r}
	var err error
	if c.admin, err = r.fg.AddActor(ctx, "ops-admin", forge.ActorUser); err != nil {
		t.Fatal(err)
	}
	if c.member, err = r.fg.AddActor(ctx, "plain-member", forge.ActorUser); err != nil {
		t.Fatal(err)
	}
	if c.bot, err = r.fg.AddActor(ctx, "ci-bot", forge.ActorBot); err != nil {
		t.Fatal(err)
	}
	c.src = &installSrc{cfg: clearConfig(t, clearInstallR1, clearInstallID, c.admin.ID)}
	c.clearer, err = acceptance.NewClearer(acceptance.ClearDeps{
		Store: r.st, Plans: r.plans, Intents: r.intents, Install: c.src, Denials: r.audit, Repos: staticRepos{string(r.repo)}, Clock: r.now,
	}, acceptance.ClearConfig{Forge: fake.ForgeName, InstallID: clearInstallID, BuildVersion: "test-build"})
	if err != nil {
		t.Fatal(err)
	}
	return c
}

// blockRev is the revision of the block the row holds.
func (c *clearRig) blockRev() string {
	c.t.Helper()
	v := c.row()
	if v.RunnerBlock == nil {
		c.t.Fatalf("row %+v holds no runner block", v)
	}
	return acceptance.BlockRevision(c.issue.NodeID, c.repo, c.issue.Number, v.RunnerBlock.RunID, v.RunnerBlock.Attempt)
}

// command is the clear command by author naming rev, as the router builds it from the re-read comment.
func (c *clearRig) command(author forge.Actor, rev string, edit bool) loop.IssueCommand {
	c.t.Helper()
	ctx := c.t.Context()
	comment, err := c.fg.AddComment(ctx, c.repo, c.issue.Number, author, "/lightsout "+acceptance.VerbClearRunnerBlock+" "+rev)
	if err != nil {
		c.t.Fatal(err)
	}
	if edit {
		if err = c.fg.EditComment(ctx, c.repo, comment.ID, comment.Body+" "); err != nil {
			c.t.Fatal(err)
		}
		if comment, err = c.fg.GetComment(ctx, c.repo, comment.ID); err != nil {
			c.t.Fatal(err)
		}
	}
	issue, err := c.fg.GetIssue(ctx, c.repo, c.issue.Number)
	if err != nil {
		c.t.Fatal(err)
	}
	loc := authz.Location{
		Scope:   authz.Scope{Kind: authz.ScopeRepo, ID: string(c.repo)},
		Subject: audit.Subject{Kind: audit.SubjectIssue, Repo: string(c.repo), ID: issue.NodeID},
	}
	cmd := loop.Command{Verb: acceptance.VerbClearRunnerBlock, Revision: rev}
	return loop.IssueCommand{Comment: comment, Issue: issue, Command: cmd, Decision: loop.CommentDecision(fake.ForgeName, comment, loc, authz.OpClearRunnerBlock, cmd)}
}

// handle runs the handler and its transaction, as the router does.
func (c *clearRig) handle(cmd loop.IssueCommand) error {
	c.t.Helper()
	fn, err := c.clearer.HandleIssueCommand(c.t.Context(), cmd)
	if err != nil {
		return err
	}
	return c.st.Tx(c.t.Context(), fn)
}

// clear is the admin's clear of the block the row holds.
func (c *clearRig) clear() error {
	c.t.Helper()
	return c.handle(c.command(c.admin, c.blockRev(), false))
}

func (c *clearRig) grants() int {
	n := 0
	es := c.decisions()
	for i := range es {
		if d := es[i].Decision; d != nil && d.Operation == string(authz.OpClearRunnerBlock) && d.Verdict == audit.VerdictGranted {
			n++
		}
	}
	return n
}

func (c *clearRig) denialsFor(reason authz.Reason) int {
	n := 0
	es := c.denials()
	for i := range es {
		if d := es[i].Decision; d != nil && d.Operation == string(authz.OpClearRunnerBlock) && d.Verdict == audit.VerdictDenied && d.Reason == string(reason) {
			n++
		}
	}
	return n
}

func TestClear_AdminClearsRunnerBlock(t *testing.T) { // PIP-15, P6, SEC-10, NFR-5
	t.Parallel()
	r := runnerGoneRig(t, true)
	c := newClearRig(t, r)
	before := r.row()
	cmd := c.command(c.admin, c.blockRev(), false)
	jobs, comments := len(r.disp.all()), len(r.comments())
	// No evidence that a runner works: the operator's word is enough.
	if err := c.handle(cmd); err != nil {
		t.Fatal(err)
	}
	v := r.wantState("waiting")
	if v.WaitReason != "" || v.RunnerBlock != nil || v.RunnerLifts != 0 || v.Repairs != before.Repairs {
		t.Errorf("row = %+v, want a waiting row with no block, the lift count reset and repairs %d kept", v, before.Repairs)
	}
	if v.Lifted == nil || v.Lifted.Kind != "operator-clear" || v.Lifted.BlockRun != before.RunnerBlock.RunID || v.Lifted.Attempted != 1 {
		t.Errorf("lift note = %+v", v.Lifted)
	}
	if len(r.disp.all()) != jobs || len(r.comments()) != comments {
		t.Errorf("%d jobs and %d comments, want %d and %d: the clear has no external effect", len(r.disp.all()), len(r.comments()), jobs, comments)
	}
	if c.grants() != 1 {
		t.Errorf("%d granted decisions, want 1", c.grants())
	}
	var rec map[string]string
	for _, e := range r.acceptanceAudit("waiting") {
		if e.Attrs["basis"] == "runner-lifted" {
			rec = e.Attrs
		}
	}
	for _, k := range []string{"decision_id", "grant_seq", "blocked_run", "repairs", "repairs_attempted", "intent_revision", "plan_revision", "runner_lifts"} {
		if rec[k] == "" {
			t.Errorf("audit record lacks %q: %v", k, rec)
		}
	}
	if view, err := r.plans.Plan(t.Context(), r.issue.NodeID); err != nil || rec["runner_lifts"] != "0" || rec["plan_revision"] != view.Revision {
		t.Errorf("audit record runner_lifts = %q plan_revision = %q, want 0 and the view's %q (%v)", rec["runner_lifts"], rec["plan_revision"], view.Revision, err)
	}
	if rec["from"] != "blocked" || rec["lift"] != "operator-clear" {
		t.Errorf("audit record = %v", rec)
	}
	r.mustReread() // the note settles
	r.mustReread()
	run := r.wantState("running")
	if run.Seq != before.Seq+1 || run.Lifted != nil {
		t.Errorf("row = %+v, want a new run", run)
	}
	body := r.lifted()
	if !strings.Contains(body, "an installation admin cleared the block") || strings.Contains(body, c.admin.Login) {
		t.Errorf("lifted receipt (it must name the kind and never a login):\n%s", body)
	}
}

func TestClear_ResetsTheLiftAllowance(t *testing.T) { // PIP-15, P6
	t.Parallel()
	r := runnerGoneRig(t, false)
	c := newClearRig(t, r)
	for range 2 {
		r.healthy()
		r.mustReread()
		r.mustReread()
		r.mustReread()
		r.killRun()
	}
	if v := r.row(); v.RunnerLifts != 2 {
		t.Fatalf("lifts = %d, want 2", v.RunnerLifts)
	}
	r.healthy()
	r.mustReread()
	if v := r.row(); v.State != "blocked" {
		t.Fatalf("row = %+v, want the block kept with no automatic lift left", v)
	}
	if err := c.clear(); err != nil {
		t.Fatal(err)
	}
	if v := r.wantState("waiting"); v.RunnerLifts != 0 || v.Lifted == nil {
		t.Errorf("row = %+v, want the allowance restored by the clear", v)
	}
	r.mustReread() // the note settles
	r.mustReread()
	r.wantState("running")
}

func TestClear_BeforeResetPass(t *testing.T) { // PIP-15, INT-9, #270
	t.Parallel()
	r := runnerGoneRig(t, true)
	c := newClearRig(t, r)
	r.newIntent(r.runnerGoneCorrection(true)) // the view and the live intent are intent-2; the row is still intent-1
	if err := c.clear(); err != nil {
		t.Fatalf("a clear against a confirmed newer intent was refused: %v", err)
	}
	v := r.wantState("waiting")
	if v.IntentRev != "intent-1" || v.Repairs != 1 {
		t.Errorf("row = %+v, want the older row revision left for the next pass's reset", v)
	}
	r.mustReread() // the reset, then the note settles
	r.mustReread()
	run := r.wantState("running")
	if run.Repairs != 0 || run.Current == nil || run.Current.Record.IntentRevision != "intent-2" || run.IntentRev != "intent-2" {
		t.Errorf("row = %+v, want the reset and a run on intent-2", run)
	}
	if n := r.auditBasis("intent-changed"); n != 1 {
		t.Errorf("%d intent-changed records, want 1", n)
	}
	if body := r.lifted(); !strings.Contains(body, "the repair budget is 0 of") {
		t.Errorf("lifted receipt must state the budget the run starts with:\n%s", body)
	}
}

// goneRig is a feature blocked as runner-unavailable, with no repair spent.
func goneRig(t *testing.T) *rig {
	t.Helper()
	return runnerGoneRig(t, false)
}

// startedRig is a feature with a run in flight and no block.
func startedRig(t *testing.T) *rig {
	t.Helper()
	r := newRig(t)
	r.startedRun()
	return r
}

// clearDenial is one case of the clear command that must be denied and audited.
type clearDenial struct {
	name string
	want authz.Reason
	// setup returns the rig; prep may change the world; the command is then made by who, naming rev.
	setup func(t *testing.T) *rig
	who   func(c *clearRig) forge.Actor
	rev   func(c *clearRig) string
	edit  bool
	prep  func(c *clearRig)
	// mutate changes the command after it is built (what the router would carry); after runs once it is posted.
	mutate func(cmd *loop.IssueCommand)
	after  func(c *clearRig)
}

func clearDenialCases() []clearDenial {
	realRev := func(c *clearRig) string { return c.blockRev() }
	notFeature := func(kind string) func(c *clearRig) {
		return func(c *clearRig) { c.plans.edit(func(v *intake.PlanView) { v.Kind = kind }) }
	}
	return []clearDenial{
		{name: "not an admin", want: authz.ReasonNoRole, setup: goneRig, who: func(c *clearRig) forge.Actor { return c.member }},
		{name: "a bot", want: authz.ReasonNotAPerson, setup: goneRig, who: func(c *clearRig) forge.Actor { return c.bot }},
		{
			name: "an admin removed from the install config", want: authz.ReasonNoRole, setup: goneRig,
			prep: func(c *clearRig) { c.src.set(clearConfig(c.t, clearInstallR2, clearInstallID, "somebody-else"), nil) },
		},
		{
			name: "a repository the install does not manage", want: authz.ReasonNoRole,
			setup: goneRig,
			prep: func(c *clearRig) {
				var err error
				c.clearer, err = acceptance.NewClearer(acceptance.ClearDeps{
					Store: c.st, Plans: c.plans, Intents: c.intents, Install: c.src, Denials: c.audit, Repos: staticRepos{"another-repo"}, Clock: c.now,
				}, acceptance.ClearConfig{Forge: fake.ForgeName, InstallID: clearInstallID, BuildVersion: "test-build"})
				if err != nil {
					c.t.Fatal(err)
				}
			},
		},
		{name: "an edited comment", want: authz.ReasonEdited, setup: goneRig, edit: true},
		{
			name: "another block's revision", want: authz.ReasonStale, setup: goneRig,
			rev: func(c *clearRig) string {
				return acceptance.BlockRevision(c.issue.NodeID, c.repo, c.issue.Number, c.row().RunnerBlock.RunID, 1)
			},
		},
		{
			name: "a revision of another feature", want: authz.ReasonStale, setup: goneRig,
			rev: func(c *clearRig) string {
				return acceptance.BlockRevision("another-node", c.repo, c.issue.Number, c.row().RunnerBlock.RunID, 3)
			},
		},
		{
			// The right block except for the repository.
			name: "a revision of another repository", want: authz.ReasonStale, setup: goneRig,
			rev: func(c *clearRig) string {
				b := c.row().RunnerBlock
				return acceptance.BlockRevision(c.issue.NodeID, "other-repo", c.issue.Number, b.RunID, b.Attempt)
			},
		},
		{name: "a fix plan", want: authz.ReasonStale, setup: goneRig, rev: realRev, prep: notFeature(intake.TypeFix)},
		{name: "a task plan", want: authz.ReasonStale, setup: goneRig, rev: realRev, prep: notFeature(intake.TypeTask)},
		{
			// A blocked runner-unavailable row with no snapshot has no block revision: whatever an admin names is stale.
			name: "a block with no snapshot", want: authz.ReasonStale, setup: goneRig, rev: func(*clearRig) string { return strings.Repeat("d", 64) },
			prep: func(c *clearRig) {
				c.editRow("f:"+c.issue.NodeID, func(m map[string]any) { delete(m, "runner_block") })
			},
		},
		{
			name: "a quoted comment", want: authz.ReasonQuoted, setup: goneRig, rev: realRev,
			mutate: func(cmd *loop.IssueCommand) { cmd.Decision.Integrity = authz.IntegrityQuoted },
		},
		{
			name: "an expired decision", want: authz.ReasonExpired, setup: goneRig, rev: realRev,
			prep: func(c *clearRig) {
				c.src.set(clearConfigExpiry(c.t, clearInstallR1, clearInstallID, "expiry: { clear-runner-block: 60 }", c.admin.ID), nil)
			},
			after: func(c *clearRig) { c.clock.Advance(61 * time.Second) },
		},
		{name: "a repair-cap block", want: authz.ReasonStale, setup: cappedRig, rev: func(*clearRig) string { return strings.Repeat("a", 64) }},
		{name: "no block", want: authz.ReasonStale, setup: startedRig, rev: func(*clearRig) string { return strings.Repeat("b", 64) }},
		{
			name: "a closed issue", want: authz.ReasonStale, setup: goneRig,
			prep: func(c *clearRig) {
				if err := c.fg.SetIssueState(c.t.Context(), c.repo, c.issue.Number, forge.IssueClosed); err != nil {
					c.t.Fatal(err)
				}
			},
		},
		{
			name: "a plan ahead of the live intent", want: authz.ReasonStale, setup: goneRig,
			prep: func(c *clearRig) { c.plans.edit(func(v *intake.PlanView) { v.Intent.Revision = "intent-2" }) },
		},
		{
			name: "a pending live intent", want: authz.ReasonStale, setup: goneRig,
			prep: func(c *clearRig) {
				c.intents.set(holdout.IntentState{Approved: "intent-1", Pending: true, ScenarioIDs: []string{"persist", "toggle"}})
			},
		},
		{
			name: "a plan that does not stand", want: authz.ReasonStale, setup: goneRig,
			prep: func(c *clearRig) { c.plans.mu.Lock(); c.plans.err = intake.ErrStaleDraft; c.plans.mu.Unlock() },
		},
		{
			name: "a plan at another place", want: authz.ReasonStale, setup: goneRig,
			prep: func(c *clearRig) { c.plans.edit(func(v *intake.PlanView) { v.Number += 50 }) },
		},
		{
			name: "a merge without a pass", want: authz.ReasonStale, setup: goneRig,
			prep: func(c *clearRig) { c.mergePR(150, "x", sha4, false); c.mustReread() },
		},
	}
}

// makeDenialCommand builds the command of a denial case, applying its mutation and its later step.
func (c *clearRig) makeDenialCommand(tc clearDenial, who forge.Actor, rev string) loop.IssueCommand {
	c.t.Helper()
	cmd := c.command(who, rev, tc.edit)
	if tc.mutate != nil {
		tc.mutate(&cmd)
	}
	if tc.after != nil {
		tc.after(c)
	}
	return cmd
}

func TestClear_Denials(t *testing.T) { // PIP-15, SEC-10, NFR-5, SEC-11
	t.Parallel()
	tests := clearDenialCases()
	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			r := tc.setup(t)
			c := newClearRig(t, r)
			who := c.admin
			if tc.who != nil {
				who = tc.who(c)
			}
			if tc.prep != nil {
				tc.prep(c)
			}
			rev := strings.Repeat("c", 64)
			if tc.rev != nil {
				rev = tc.rev(c)
			} else if v := c.row(); v.RunnerBlock != nil {
				rev = c.blockRev()
			}
			cmd := c.makeDenialCommand(tc, who, rev)
			rowBefore, jobs, comments, grants := r.rowBytes(), len(r.disp.all()), len(r.comments()), c.grants()
			denials := c.denialsFor(tc.want)
			err := c.handle(cmd)
			var de *authz.DeniedError
			if !errors.As(err, &de) || de.Reason != tc.want {
				t.Fatalf("error = %v, want a denial as %s", err, tc.want)
			}
			if n := c.denialsFor(tc.want); n != denials+1 {
				t.Errorf("%d audited %s denials, want %d", n, tc.want, denials+1)
			}
			if !bytes.Equal(rowBefore, r.rowBytes()) {
				t.Error("a denied clear changed the feature row")
			}
			if len(r.disp.all()) != jobs || len(r.comments()) != comments || c.grants() != grants {
				t.Error("a denied clear produced a job, a receipt or a grant")
			}
			if n := r.auditBasis("runner-lifted"); n != 0 {
				t.Errorf("%d runner-lifted records, want none", n)
			}
		})
	}
}

func TestClear_ConfigFailuresAreRetryable(t *testing.T) { // SEC-10
	t.Parallel()
	for name, set := range map[string]func(c *clearRig){
		"unreadable":      func(c *clearRig) { c.src.set(nil, errors.New("the config store is down")) },
		"nil":             func(c *clearRig) { c.src.set(nil, nil) },
		"another install": func(c *clearRig) { c.src.set(clearConfig(c.t, clearInstallR2, "inst-other", c.admin.ID), nil) },
		"an empty config": func(c *clearRig) { c.src.set(&install.Config{}, nil) },
	} {
		t.Run(name, func(t *testing.T) {
			t.Parallel()
			r := runnerGoneRig(t, false)
			c := newClearRig(t, r)
			cmd := c.command(c.admin, c.blockRev(), false)
			set(c)
			rowBefore := r.rowBytes()
			if _, err := c.clearer.HandleIssueCommand(t.Context(), cmd); err == nil {
				t.Fatal("a clear went ahead on a config that is not this installation's")
			}
			if !bytes.Equal(rowBefore, r.rowBytes()) {
				t.Error("the row changed")
			}
		})
	}
}

// TestClear_Replayed: a command that already cleared a block never clears again. authz.ReasonReplayed cannot be reached
// for this verb, because a cleared block revision never stands again: the replay is stale first.
func TestClear_Replayed(t *testing.T) { // SEC-10, NFR-5
	t.Parallel()
	check := func(t *testing.T, r *rig, c *clearRig, cmd loop.IssueCommand, wantState string) {
		t.Helper()
		rowBefore, jobs, comments, grants := r.rowBytes(), len(r.disp.all()), len(r.comments()), c.grants()
		denials := c.denialsFor(authz.ReasonStale)
		err := c.handle(cmd)
		var de *authz.DeniedError
		if !errors.As(err, &de) || de.Reason != authz.ReasonStale {
			t.Fatalf("error = %v, want the replayed command denied as stale", err)
		}
		if n := c.denialsFor(authz.ReasonStale); n != denials+1 {
			t.Errorf("%d audited stale denials, want %d", n, denials+1)
		}
		if v := r.row(); v.State != wantState || v.Lifted != nil && wantState == "blocked" {
			t.Errorf("row = %+v, want state %s untouched", v, wantState)
		}
		if !bytes.Equal(rowBefore, r.rowBytes()) || len(r.disp.all()) != jobs || len(r.comments()) != comments || c.grants() != grants {
			t.Error("a replayed clear changed the row or produced a job, a receipt or a grant")
		}
	}
	t.Run("after a new block", func(t *testing.T) {
		t.Parallel()
		r := runnerGoneRig(t, false)
		c := newClearRig(t, r)
		cmd := c.command(c.admin, c.blockRev(), false)
		if err := c.handle(cmd); err != nil {
			t.Fatal(err)
		}
		r.mustReread()
		r.mustReread()
		r.killRun() // blocked again, with a new revision: the replayed command names the old one
		check(t, r, c, cmd, "blocked")
		if c.grants() != 1 {
			t.Errorf("%d grants, want 1", c.grants())
		}
	})
	t.Run("right after the clear", func(t *testing.T) {
		t.Parallel()
		r := runnerGoneRig(t, false)
		c := newClearRig(t, r)
		cmd := c.command(c.admin, c.blockRev(), false)
		if err := c.handle(cmd); err != nil {
			t.Fatal(err)
		}
		check(t, r, c, cmd, "waiting")
	})
}

func TestClear_RacesPassCommitsOnce(t *testing.T) { // PIP-15, NFR-5
	t.Parallel()
	t.Run("the pass commits first", func(t *testing.T) {
		t.Parallel()
		r := runnerGoneRig(t, false)
		c := newClearRig(t, r)
		r.healthy()
		cmd := c.command(c.admin, c.blockRev(), false)
		fn, err := c.clearer.HandleIssueCommand(t.Context(), cmd) // read before the pass commits
		if err != nil {
			t.Fatal(err)
		}
		r.mustReread() // the automatic lift commits
		if err := r.st.Tx(t.Context(), fn); !errors.Is(err, authz.ErrDenied) {
			t.Fatalf("clear after the lift: %v, want a denial", err)
		}
		if n := r.auditBasis("runner-lifted"); n != 1 {
			t.Errorf("%d runner-lifted records, want exactly 1", n)
		}
		if v := r.row(); v.Lifted == nil || v.Lifted.Kind != "runner-healthy" || c.grants() != 0 {
			t.Errorf("row = %+v, grants %d, want the pass's lift only", v, c.grants())
		}
	})
	t.Run("the clear commits first", func(t *testing.T) {
		t.Parallel()
		r := runnerGoneRig(t, false)
		c := newClearRig(t, r)
		r.healthy()
		pass, err := r.fn() // the pass read the block and decided to lift
		if err != nil {
			t.Fatal(err)
		}
		if err := c.clear(); err != nil {
			t.Fatal(err)
		}
		if err := r.apply(pass); !errors.Is(err, store.ErrConflict) {
			t.Fatalf("stale pass: %v, want a conflict", err)
		}
		if n := r.auditBasis("runner-lifted"); n != 1 {
			t.Errorf("%d runner-lifted records, want exactly 1", n)
		}
		if v := r.row(); v.Lifted == nil || v.Lifted.Kind != "operator-clear" {
			t.Errorf("row = %+v, want the clear's lift", v)
		}
	})
}

func TestNewClearer_RequiresItsDeps(t *testing.T) { // PIP-15
	t.Parallel()
	r := runnerGoneRig(t, false)
	c := newClearRig(t, r)
	good := acceptance.ClearDeps{Store: r.st, Plans: r.plans, Intents: r.intents, Install: c.src, Denials: r.audit, Repos: staticRepos{string(r.repo)}, Clock: r.now}
	cfg := acceptance.ClearConfig{Forge: "fake", InstallID: "inst-1", BuildVersion: "b"}
	for name, mut := range map[string]func(*acceptance.ClearDeps, *acceptance.ClearConfig){
		"store":      func(d *acceptance.ClearDeps, _ *acceptance.ClearConfig) { d.Store = nil },
		"plans":      func(d *acceptance.ClearDeps, _ *acceptance.ClearConfig) { d.Plans = nil },
		"intents":    func(d *acceptance.ClearDeps, _ *acceptance.ClearConfig) { d.Intents = nil },
		"install":    func(d *acceptance.ClearDeps, _ *acceptance.ClearConfig) { d.Install = nil },
		"denials":    func(d *acceptance.ClearDeps, _ *acceptance.ClearConfig) { d.Denials = nil },
		"repos":      func(d *acceptance.ClearDeps, _ *acceptance.ClearConfig) { d.Repos = nil },
		"clock":      func(d *acceptance.ClearDeps, _ *acceptance.ClearConfig) { d.Clock = nil },
		"forge":      func(_ *acceptance.ClearDeps, c *acceptance.ClearConfig) { c.Forge = "" },
		"install ID": func(_ *acceptance.ClearDeps, c *acceptance.ClearConfig) { c.InstallID = "" },
		"build":      func(_ *acceptance.ClearDeps, c *acceptance.ClearConfig) { c.BuildVersion = "" },
	} {
		d, cf := good, cfg
		mut(&d, &cf)
		if _, err := acceptance.NewClearer(d, cf); err == nil {
			t.Errorf("%s: NewClearer accepted a missing or bad value", name)
		}
	}
	cl, err := acceptance.NewClearer(good, cfg)
	if err != nil {
		t.Fatal(err)
	}
	vs := cl.IssueVerbs()
	if len(vs) != 1 || vs[0].Name != acceptance.VerbClearRunnerBlock || vs[0].Operation != authz.OpClearRunnerBlock || vs[0].Control || vs[0].Handler == nil {
		t.Errorf("verbs = %+v, want one non-control verb", vs)
	}
}

// comment ids and the revision in the blocked receipt.
var clearCommand = regexp.MustCompile("(?m)^/lightsout clear-runner-block ([0-9a-f]{64})$")

// drain steps the loop until it has no work.
func drain(t *testing.T, lp *loop.Loop) {
	t.Helper()
	for {
		n, err := lp.Step(t.Context())
		if err != nil {
			t.Fatal(err)
		}
		if n == 0 {
			return
		}
	}
}

// driveToRunning runs the open-set poll and then the loop, up to a small bound, until the feature is running.
func driveToRunning(t *testing.T, r *rig, svc *acceptance.Service, lp *loop.Loop) {
	t.Helper()
	for range 5 {
		if err := svc.Task().Run(t.Context()); err != nil {
			t.Fatal(err)
		}
		drain(t, lp)
		if r.row().State == "running" {
			return
		}
	}
}

func TestClear_ThroughRouter(t *testing.T) { // PIP-15, SEC-10, SEC-6
	t.Parallel()
	r := runnerGoneRig(t, true)
	c := newClearRig(t, r)
	log := slog.New(slog.NewJSONHandler(r.logs, &slog.HandlerOptions{Level: slog.LevelDebug}))
	const installation = "gh-inst-9"
	scope, err := loop.NewStaticScope(fake.ForgeName, []string{installation}, []string{string(r.repo)})
	if err != nil {
		t.Fatal(err)
	}
	routerAuthz, err := authz.New(authz.Config{Forge: fake.ForgeName, InstallID: clearInstallID}, noRoles{}, r.audit, r.now)
	if err != nil {
		t.Fatal(err)
	}
	router, err := loop.NewRouter(loop.RouterDeps{
		Authz: routerAuthz, Reader: r.fg, Now: r.now, Logger: log, IssueVerbs: c.clearer.IssueVerbs(),
	}, loop.RouterConfig{Forge: fake.ForgeName, PerPrincipal: loop.Limit{Burst: 1000, Every: time.Second}, PerRepo: loop.Limit{Burst: 1000, Every: time.Second}})
	if err != nil {
		t.Fatal(err)
	}
	// The poll names its subjects with the service's forge, which must be the loop's, as in production.
	cfg := r.cfg
	cfg.Forge = fake.ForgeName
	svc, err := acceptance.New(r.deps, cfg)
	if err != nil {
		t.Fatal(err)
	}
	ev, err := loop.NewEvents(loop.EventsDeps{Store: r.st, Scope: scope, Reader: r.fg, Commands: router, Logger: log, Acceptance: svc},
		loop.EventsConfig{Forge: fake.ForgeName, InstallationID: installation})
	if err != nil {
		t.Fatal(err)
	}
	lp, err := loop.New(loop.Deps{
		Store: r.st, Now: r.now, Logger: log, Handlers: ev.Handlers(),
		Sleep:  func(ctx context.Context, _ time.Duration) error { return ctx.Err() },
		Jitter: func() float64 { return 0 },
	}, loop.Config{Owner: "w1", MaxAttempts: 4, BackoffBase: time.Second, BackoffMax: time.Second})
	if err != nil {
		t.Fatal(err)
	}
	seq := 0
	say := func(author forge.Actor, body string) {
		t.Helper()
		cm, err := r.fg.AddComment(t.Context(), r.repo, r.issue.Number, author, body)
		if err != nil {
			t.Fatal(err)
		}
		seq++
		hint, err := json.Marshal(forge.EventHint{
			Event: "issue_comment", Action: "created", InstallationID: installation, RepositoryID: string(r.repo),
			Subject: forge.EventSubject{ID: cm.ID, Number: strconv.Itoa(cm.Issue)},
		})
		if err != nil {
			t.Fatal(err)
		}
		name := "d" + strconv.Itoa(seq)
		payload := `{"v":1,"forge":"` + fake.ForgeName + `","delivery_id":"` + name + `","hint":` + string(hint) + `}`
		if err := r.st.Tx(t.Context(), func(ctx context.Context, tx store.Txn) error {
			return tx.Enqueue(ctx, store.WorkItem{Key: "delivery/" + fake.ForgeName + "/sha256-" + name, Kind: loop.KindForgeEvent, Payload: []byte(payload)})
		}); err != nil {
			t.Fatal(err)
		}
		for range 100 {
			n, err := lp.Step(t.Context())
			if err != nil {
				t.Fatal(err)
			}
			if n == 0 {
				return
			}
		}
		t.Fatal("the loop did not settle")
	}
	// The revision comes from the blocked receipt, as an operator would copy it.
	var rev string
	for _, cm := range r.comments() {
		if m := clearCommand.FindStringSubmatch(cm.Body); m != nil {
			rev = m[1]
		}
	}
	if rev == "" {
		t.Fatal("the blocked receipt carries no clear command")
	}
	say(c.member, "/lightsout clear-runner-block "+rev)
	r.wantState("blocked")
	if c.denialsFor(authz.ReasonNoRole) != 1 {
		t.Errorf("%d no-role denials, want 1", c.denialsFor(authz.ReasonNoRole))
	}
	say(c.admin, "/lightsout clear-runner-block "+rev)
	// The open-set poll wakes the subject whose time has come (the settle pass sets it to now); the loop runs the pass.
	driveToRunning(t, r, svc, lp)
	if v := r.wantState("running"); v.Lifted != nil || v.Current == nil {
		t.Errorf("row = %+v, want the open-set poll and the loop to have driven the clear to a new run", v)
	}
	if n := r.receipts("lifted"); n != 1 || c.grants() != 1 {
		t.Errorf("%d lifted receipts and %d grants, want 1 each", n, c.grants())
	}
}

// noRoles grants no role: the router's own authorizer, which the issue verbs do not use.
type noRoles struct{}

func (noRoles) HasRole(context.Context, authz.Principal, authz.Role, authz.Target) (bool, error) {
	return false, nil
}

func TestClear_CorrelatedOutageCascade(t *testing.T) { // PIP-15, P6
	t.Parallel()
	// Two features, blocked by one outage, share the runner pool's evidence.
	shared := &fakeHealth{}
	share := func(d *acceptance.Deps) { d.RunnerHealth = shared }
	a, b := runnerGoneRigWith(t, false, share), runnerGoneRigWith(t, false, share)
	ca := newClearRig(t, a)
	for range 4 { // several rechecks with no evidence: both hold, and nothing is spent
		a.clock.Advance(acceptance.DefaultRunnerRecheck)
		b.clock.Advance(acceptance.DefaultRunnerRecheck)
		a.mustReread()
		b.mustReread()
		a.wantBlockHeld(len(a.disp.all()))
		b.wantBlockHeld(len(b.disp.all()))
	}
	// The operator clears A. Its run reaches a runner, which records an outcome: the evidence B was waiting for.
	if err := ca.clear(); err != nil {
		t.Fatal(err)
	}
	a.mustReread()
	a.mustReread()
	a.wantState("running")
	shared.set(a.now().Add(time.Second))
	a.finishRun(allPass())
	b.clock.Advance(acceptance.DefaultRunnerRecheck)
	b.mustReread()
	if v := b.wantState("waiting"); v.RunnerLifts != 1 || v.Lifted == nil || v.Lifted.Kind != "runner-healthy" {
		t.Errorf("B = %+v, want lifted at its recheck by A's evidence", v)
	}
}

// TestClear_UnparsableSnapshotTimeStillClears // PIP-15, P6: a snapshot whose time does not parse takes the row off
// the poll, but the block revision does not depend on it, so an admin can still clear it.
func TestClear_UnparsableSnapshotTimeStillClears(t *testing.T) {
	t.Parallel()
	r := runnerGoneRig(t, false)
	c := newClearRig(t, r)
	c.editRow("f:"+r.issue.NodeID, func(m map[string]any) {
		blk, ok := m["runner_block"].(map[string]any)
		if !ok {
			t.Fatal("row has no runner_block object")
		}
		blk["at"] = "garbage"
	})
	lifts := r.row().RunnerLifts
	r.healthy()
	r.mustReread()
	v := r.wantState("blocked")
	if v.WaitReason != "runner-unavailable" || v.RunnerLifts != lifts {
		t.Errorf("row = %+v, want the block kept with the lifts unchanged", v)
	}
	if slices.Contains(r.openSet(), r.issue.Number) {
		t.Errorf("open set = %v, want #%d off the poll", r.openSet(), r.issue.Number)
	}
	if err := c.clear(); err != nil {
		t.Fatalf("clear: %v", err)
	}
	if v = r.wantState("waiting"); v.Lifted == nil || v.Lifted.Kind != "operator-clear" {
		t.Errorf("row = %+v, want an operator-clear note", v)
	}
	if c.grants() != 1 {
		t.Errorf("%d granted decisions, want 1", c.grants())
	}
	jobs := len(r.disp.all())
	for range 3 {
		r.mustReread()
		if r.receipts("lifted") == 1 && len(r.disp.all()) > jobs {
			break
		}
	}
	if n := r.receipts("lifted"); n != 1 {
		t.Errorf("%d lifted receipts, want 1", n)
	}
	r.wantState("running")
	if len(r.disp.all()) != jobs+1 {
		t.Errorf("%d jobs, want %d", len(r.disp.all()), jobs+1)
	}
}
